package mcp

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/daemon"
	"github.com/kvanzuijlen/fleet/internal/fleet"
	"github.com/kvanzuijlen/fleet/internal/router"
	"github.com/kvanzuijlen/fleet/internal/setupsync"
	fleetsync "github.com/kvanzuijlen/fleet/internal/sync"
	"github.com/kvanzuijlen/fleet/internal/transport"
	"github.com/kvanzuijlen/fleet/internal/version"
)

const (
	protocolVersion    = "2024-11-05"
	maxRPCMessageBytes = 16 * 1024 * 1024
)

// Options configures server-level profile scoping, host filtering, default routing context,
// and default ephemeral env vars passed via `fleet mcp` CLI flags or `FLEET_*` env vars.
type Options struct {
	ConfigPath       string               // optional path to config.json for automatic hot-reload when peers/tags/profiles change
	Profile          string               // optional named profile from config.Profiles (e.g. "work", "personal")
	Overlay          config.ProfileConfig // additional CLI/env overrides (allow_hosts, deny_hosts, allow_tags, context, env, etc.)
	TransportManager *transport.Manager   // optional externally owned transport manager shared across requests
}

// Server implements a bidirectional stdio JSON-RPC 2.0 MCP server for `fleet`.
// When the connected MCP client (e.g. Antigravity or Claude Code) supports `sampling`,
// `fleet` uses `sampling/createMessage` for zero-API-key host routing; otherwise it
// gracefully falls back to deterministic rules + client-delegated host selection.
type fileSig struct {
	exists  bool
	modTime time.Time
	size    int64
}

func configFileSigs(cfgPath string) [4]fileSig {
	paths := [4]string{
		cfgPath,
		config.ProfilesPath(cfgPath),
		config.PeersPath(cfgPath),
		config.SecretsPath(cfgPath),
	}
	var sigs [4]fileSig
	for i, p := range paths {
		if st, err := os.Stat(p); err == nil {
			sigs[i] = fileSig{exists: true, modTime: st.ModTime(), size: st.Size()}
		}
	}
	return sigs
}

type Server struct {
	cfgMu     sync.RWMutex
	rawCfg    *config.Config
	opts      Options
	baseCfg   *config.Config
	basePrf   config.ProfileConfig
	cfgSigs   [4]fileSig
	sharedTM  *transport.Manager
	ownsTM    bool
	localJobs *daemon.JobManager
	in        io.Reader
	out       io.Writer
	writeMu   sync.Mutex

	supportsSampling atomic.Bool
	allowAsyncNotify atomic.Bool
	nextReqID        atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]chan rpcMessage

	watchMu     sync.Mutex
	watchCtx    context.Context
	watchCancel context.CancelFunc
	watchWG     sync.WaitGroup
	watchedJobs map[string]struct{}
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func scopeConfig(cfg *config.Config, profile string, overlay config.ProfileConfig) (*config.Config, config.ProfileConfig, error) {
	scopedCfg := cfg.Clone()
	var prf config.ProfileConfig
	if profile != "" {
		var err error
		scopedCfg, prf, err = cfg.ApplyProfile(profile)
		if err != nil {
			return nil, config.ProfileConfig{}, err
		}
	}
	scopedCfg = scopedCfg.ApplyOverlay(overlay)
	return scopedCfg, mergeProfiles(prf, overlay), nil
}

// NewServer creates an MCP server wired to r (stdin) and w (stdout) with default options.
func NewServer(cfg *config.Config, r io.Reader, w io.Writer) *Server {
	s, _ := NewServerWithOptions(cfg, Options{}, r, w)
	return s
}

// NewServerWithOptions creates an MCP server with profile/CLI/env scoping options.
func NewServerWithOptions(cfg *config.Config, opts Options, r io.Reader, w io.Writer) (*Server, error) {
	baseCfg, mergedPrf, err := scopeConfig(cfg, opts.Profile, opts.Overlay)
	if err != nil {
		return nil, err
	}

	var sigs [4]fileSig
	if opts.ConfigPath != "" {
		sigs = configFileSigs(opts.ConfigPath)
	}

	tm := opts.TransportManager
	ownsTM := false
	if tm == nil {
		tm = daemon.NewTransportManager(baseCfg)
		ownsTM = true
	}

	return &Server{
		rawCfg:      cfg,
		opts:        opts,
		baseCfg:     baseCfg,
		basePrf:     mergedPrf,
		cfgSigs:     sigs,
		sharedTM:    tm,
		ownsTM:      ownsTM,
		localJobs:   daemon.NewJobManager(baseCfg.NodeName),
		in:          r,
		out:         w,
		pending:     make(map[string]chan rpcMessage),
		watchedJobs: make(map[string]struct{}),
	}, nil
}

// Close releases any stateful transports and cancels local background jobs owned by this MCP server.
func (s *Server) Close() error {
	s.watchMu.Lock()
	cancel := s.watchCancel
	s.watchCancel = nil
	s.watchMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.watchWG.Wait()
	if s.localJobs != nil {
		s.localJobs.Close()
	}
	if s.ownsTM && s.sharedTM != nil {
		return s.sharedTM.Close()
	}
	return nil
}

// maybeReloadConfig checks if config.json or its sibling profiles.json, peers.json, or secrets.env
// changed on disk and hot-reloads them without requiring an MCP server restart.
func (s *Server) maybeReloadConfig() {
	if s.opts.ConfigPath == "" {
		return
	}
	cur := configFileSigs(s.opts.ConfigPath)
	if !cur[0].exists {
		return
	}

	s.cfgMu.RLock()
	unchanged := cur == s.cfgSigs
	s.cfgMu.RUnlock()
	if unchanged {
		return
	}

	fresh, err := config.Load(s.opts.ConfigPath)
	if err != nil {
		return
	}
	baseCfg, mergedPrf, err := scopeConfig(fresh, s.opts.Profile, s.opts.Overlay)
	if err != nil {
		return
	}

	s.cfgMu.Lock()
	s.rawCfg = fresh
	s.baseCfg = baseCfg
	s.basePrf = mergedPrf
	s.cfgSigs = cur
	if s.sharedTM != nil {
		s.sharedTM.Register(transport.NewLocal(baseCfg.Daemon.WorkRoot, baseCfg.Tags))
	}
	s.cfgMu.Unlock()
}

// resolveScope computes the effective Config, ProfileConfig, active profile name, and available
// profile names for a tool call. If the server is pinned to a profile via Options.Profile,
// callers cannot switch to a different profile.
func (s *Server) resolveScope(callProfile string) (*config.Config, config.ProfileConfig, string, []string, error) {
	s.maybeReloadConfig()

	s.cfgMu.RLock()
	rawCfg := s.rawCfg
	baseCfg := s.baseCfg
	basePrf := s.basePrf
	availProfiles := slices.Sorted(maps.Keys(rawCfg.Profiles))
	s.cfgMu.RUnlock()

	callProfile = strings.TrimSpace(callProfile)
	if callProfile == "" || callProfile == s.opts.Profile {
		return baseCfg, basePrf, s.opts.Profile, availProfiles, nil
	}
	if s.opts.Profile != "" {
		return nil, config.ProfileConfig{}, "", availProfiles, fmt.Errorf("MCP server is pinned to profile %q and cannot switch to %q", s.opts.Profile, callProfile)
	}
	cfg, merged, err := scopeConfig(rawCfg, callProfile, s.opts.Overlay)
	if err != nil {
		return nil, config.ProfileConfig{}, "", availProfiles, err
	}
	return cfg, merged, callProfile, availProfiles, nil
}

func (s *Server) newOrchestrator(cfg *config.Config) *daemon.Orchestrator {
	var rOpts router.Options
	if s.supportsSampling.Load() {
		rOpts.SamplingFunc = s.requestSampling
	}
	orch := daemon.NewOrchestratorWithManager(cfg, s.sharedTM, rOpts)
	orch.LocalJobs = s.localJobs
	return orch
}

// Serve runs the stdio JSON-RPC loop until EOF or ctx cancellation.
func (s *Server) Serve(ctx context.Context) error {
	watchCtx, watchCancel := context.WithCancel(ctx)
	s.watchMu.Lock()
	s.watchCtx = watchCtx
	s.watchCancel = watchCancel
	s.watchMu.Unlock()
	s.allowAsyncNotify.Store(true)

	defer func() {
		s.allowAsyncNotify.Store(false)
		watchCancel()
		s.watchWG.Wait()
		_ = s.Close()
	}()

	lines := make(chan string)
	scanErr := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(s.in)
		scanner.Buffer(make([]byte, 64*1024), maxRPCMessageBytes)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				scanErr <- nil
				return
			}
		}
		scanErr <- scanner.Err()
		close(lines)
	}()

	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		select {
		case <-ctx.Done():
			return nil
		case raw, ok := <-lines:
			if !ok {
				return <-scanErr
			}
			line := strings.TrimSpace(raw)
			if line == "" {
				continue
			}
			var msg rpcMessage
			if err := json.Unmarshal([]byte(line), &msg); err != nil {
				s.sendError(nil, -32700, "parse error: "+err.Error())
				continue
			}

			// Incoming response to one of our server-to-client requests (e.g. sampling/createMessage).
			if msg.Method == "" && len(msg.ID) > 0 {
				key := normalizeID(msg.ID)
				s.pendingMu.Lock()
				ch, ok := s.pending[key]
				if ok {
					delete(s.pending, key)
				}
				s.pendingMu.Unlock()
				if ok {
					ch <- msg
				}
				continue
			}

			// Handle client request concurrently so server->client sampling calls don't deadlock.
			wg.Add(1)
			go func(m rpcMessage) {
				defer wg.Done()
				s.handleIncoming(ctx, m)
			}(msg)
		}
	}
}

func (s *Server) handleIncoming(ctx context.Context, msg rpcMessage) {
	switch msg.Method {
	case "initialize":
		s.handleInitialize(msg)
	case "notifications/initialized":
	case "ping":
		s.sendResult(msg.ID, map[string]any{})
	case "tools/list":
		s.handleToolsList(msg)
	case "tools/call":
		s.handleToolsCall(ctx, msg)
	case "resources/list":
		s.handleResourcesList(msg)
	case "resources/read":
		s.handleResourcesRead(msg)
	default:
		if len(msg.ID) > 0 {
			s.sendError(msg.ID, -32601, fmt.Sprintf("method not found: %s", msg.Method))
		}
	}
}

func (s *Server) handleResourcesList(msg rpcMessage) {
	uiMeta := map[string]any{
		"ui": map[string]any{
			"prefersBorder": false,
		},
	}
	s.sendResult(msg.ID, map[string]any{
		"resources": []map[string]any{
			{
				"uri":         terminalAppURI,
				"name":        "Fleet Terminal",
				"description": "Interactive terminal output viewer for fleet command execution",
				"mimeType":    terminalAppMIME,
				"_meta":       uiMeta,
			},
			{
				"uri":         devicesAppURI,
				"name":        "Fleet Devices",
				"description": "Interactive device fleet status, load, GPU, profile switcher, and host selector",
				"mimeType":    terminalAppMIME,
				"_meta":       uiMeta,
			},
			{
				"uri":         jobsAppURI,
				"name":        "Fleet Jobs",
				"description": "Interactive background job monitor with live filtering, auto-refresh, log inspection, and cancellation",
				"mimeType":    terminalAppMIME,
				"_meta":       uiMeta,
			},
		},
	})
}

func (s *Server) handleResourcesRead(msg rpcMessage) {
	var params struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		s.sendError(msg.ID, -32602, "invalid resources/read params")
		return
	}
	uri := strings.TrimSpace(params.URI)
	if !isAppResourceURI(uri) {
		s.sendError(msg.ID, -32602, fmt.Sprintf("unknown resource URI: %s", params.URI))
		return
	}
	html, err := readTerminalAppHTML()
	if err != nil {
		s.sendError(msg.ID, -32603, fmt.Sprintf("read fleet app HTML: %v", err))
		return
	}
	s.sendResult(msg.ID, map[string]any{
		"contents": []map[string]any{
			{
				"uri":      uri,
				"mimeType": terminalAppMIME,
				"text":     html,
				"_meta": map[string]any{
					"ui": map[string]any{
						"prefersBorder": false,
					},
				},
			},
		},
	})
}

func (s *Server) handleInitialize(msg rpcMessage) {
	var params struct {
		Capabilities struct {
			Sampling json.RawMessage `json:"sampling"`
		} `json:"capabilities"`
	}
	if len(msg.Params) > 0 {
		_ = json.Unmarshal(msg.Params, &params)
	}

	hasSampling := len(params.Capabilities.Sampling) > 0 && string(params.Capabilities.Sampling) != "null"
	s.supportsSampling.Store(hasSampling)

	s.sendResult(msg.ID, map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities": map[string]any{
			"tools":     map[string]any{},
			"resources": map[string]any{},
			"logging":   map[string]any{},
		},
		"serverInfo": map[string]any{
			"name":    "fleet",
			"version": version.Version,
		},
	})
}

func (s *Server) handleToolsList(msg rpcMessage) {
	tools := []map[string]any{
		{
			"name":        "list_devices",
			"description": "List fleet devices visible in the active profile (OS, arch, GPUs, installed tools, tags, transport, online status), along with active/available profiles and routing context.",
			"_meta": map[string]any{
				"ui": map[string]any{
					"resourceUri": devicesAppURI,
				},
			},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"profile": map[string]string{"type": "string", "description": "Optional named profile from ~/.config/fleet/config.json (e.g. 'work' or 'personal')."},
				},
			},
		},
		{
			"name":        "open_fleet_devices",
			"description": "Open the live auto-refreshing Fleet Devices dashboard in the side pane or sidebar.",
			"_meta": map[string]any{
				"ui": map[string]any{
					"resourceUri": devicesAppURI,
				},
				"com.google.antigravity/ui": map[string]any{
					"entrypoints": []map[string]any{
						{"type": "aux_pane", "title": "Fleet Devices"},
						{"type": "global", "title": "Fleet Devices"},
					},
				},
			},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"profile": map[string]string{"type": "string", "description": "Optional named profile from ~/.config/fleet/config.json (e.g. 'work' or 'personal')."},
				},
			},
		},
		{
			"name":        "route_preview",
			"description": "Preview which fleet host would be chosen for a task or command without executing it. Uses deterministic rules and (when available) MCP sampling, local System One (Strands Decider/Laya/Kev), or configured fast router models.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task":          map[string]string{"type": "string", "description": "Natural-language description of what you want to do."},
					"command":       map[string]string{"type": "string", "description": "Shell command to evaluate."},
					"context":       map[string]string{"type": "string", "description": "Optional extra routing context (appended to any profile context)."},
					"profile":       map[string]string{"type": "string", "description": "Optional named profile (e.g. 'work', 'personal')."},
					"workspace_dir": map[string]string{"type": "string", "description": "Local workspace directory path (defaults to profile workspace_dir or cwd)."},
					"host":          map[string]string{"type": "string", "description": "Optional host override or 'auto'."},
				},
			},
		},
		{
			"name":        "run_command",
			"description": "Run a shell command on the best matching host, an explicit host, or concurrently across multiple hosts/tags. Supports remote_cwd for host ops, automatic workspace sync, declarative environments, progress-bar output folding, and auto-detaching background jobs (use manage_jobs with action='wait'|'status'|'cancel' to wait for, inspect, or cancel detached jobs; stdio sessions also emit notifications/message when detached jobs finish).",
			"_meta": map[string]any{
				"ui": map[string]any{
					"resourceUri": terminalAppURI,
				},
			},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command":          map[string]string{"type": "string", "description": "Single-line shell command to execute. For multi-step commands, prefer 'commands' (string array) instead of chaining with ';' or escaped newlines."},
					"commands":         map[string]any{"type": "array", "items": map[string]string{"type": "string"}, "description": "Preferred for multi-step commands: ordered list of shell command lines joined with newlines (keeps tool arguments readable without escaped newlines or semicolons). Provide either 'command' or 'commands'."},
					"task":             map[string]string{"type": "string", "description": "Optional intent description to help route to the best host."},
					"context":          map[string]string{"type": "string", "description": "Optional extra routing context when host is 'auto'/omitted (omit when targeting an explicit host)."},
					"profile":          map[string]string{"type": "string", "description": "Optional named profile (e.g. 'work', 'personal')."},
					"workspace_dir":    map[string]string{"type": "string", "description": "Local workspace directory to sync/run in."},
					"remote_cwd":       map[string]string{"type": "string", "description": "Existing working directory path on the target host (implies no_sync=true; use relative paths in commands)."},
					"host":             map[string]string{"type": "string", "description": "Single target device name or 'auto' (default)."},
					"hosts":            map[string]any{"type": "array", "items": map[string]string{"type": "string"}, "description": "Optional list of target host names (or ['all']) to run the command concurrently across multiple hosts."},
					"tags":             map[string]any{"type": "array", "items": map[string]string{"type": "string"}, "description": "Optional required tags (e.g. ['homelab']) to fan out concurrently across all matching online hosts."},
					"env":              map[string]any{"type": "object", "additionalProperties": map[string]string{"type": "string"}, "description": "Optional ephemeral KEY=VALUE environment variables injected in memory for this command only."},
					"env_file":         map[string]string{"type": "string", "description": "Optional local .env file path to forward ephemerally in memory."},
					"no_sync":          map[string]string{"type": "boolean", "description": "Skip pushing/pulling workspace files (already implied when remote_cwd is set)."},
					"no_env":           map[string]string{"type": "boolean", "description": "Skip automatic declarative environment bootstrap."},
					"timeout_sec":      map[string]string{"type": "integer", "description": "Command timeout in seconds (default 600)."},
					"async":            map[string]string{"type": "boolean", "description": "Start as a background job and return immediately with job.id."},
					"detach_after_sec": map[string]string{"type": "integer", "description": "Wait up to N seconds before auto-detaching into a background job (default 120; set 0 to disable auto-detach)."},
					"fold_output":      map[string]string{"type": "boolean", "description": "Collapse carriage-return progress bars and repeated Docker pull lines (default true)."},
					"tail_lines":       map[string]string{"type": "integer", "description": "Optional line limit keeping only the last N lines of stdout/stderr."},
					"max_output_bytes": map[string]string{"type": "integer", "description": "Maximum tail bytes returned per stream (default 65536; set 0 for uncapped)."},
					"format":           map[string]string{"type": "string", "description": "Text content format: 'text' (default, clean unescaped stdout/stderr) or 'json'."},
				},
			},
		},
		{
			"name":        "manage_jobs",
			"description": "List, inspect logs/status of, event-driven wait for, or cancel background/auto-detached jobs running on fleet hosts.",
			"_meta": map[string]any{
				"ui": map[string]any{
					"resourceUri": jobsAppURI,
				},
			},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":           map[string]string{"type": "string", "description": "'list' (default), 'status', 'wait' (blocks event-driven until job exits or wait_sec elapses), or 'cancel'."},
					"host":             map[string]string{"type": "string", "description": "Target host name (or 'all' for action='list')."},
					"job_id":           map[string]string{"type": "string", "description": "Job ID (required for 'status', 'wait', and 'cancel')."},
					"wait_sec":         map[string]string{"type": "integer", "description": "Maximum seconds to wait for action='wait' (default 60, max 150)."},
					"tail_lines":       map[string]string{"type": "integer", "description": "Optional line limit for returned stdout/stderr (default 120 for status/wait)."},
					"fold_output":      map[string]string{"type": "boolean", "description": "Collapse carriage-return progress bars and repeated lines (default true)."},
					"max_output_bytes": map[string]string{"type": "integer", "description": "Maximum tail bytes returned per stream (default 65536)."},
					"format":           map[string]string{"type": "string", "description": "Text content format: 'text' (default, clean unescaped output) or 'json'."},
					"profile":          map[string]string{"type": "string", "description": "Optional named profile."},
				},
			},
		},
		{
			"name":        "open_fleet_jobs",
			"description": "Open the live auto-refreshing Fleet Jobs monitor in the side pane or sidebar.",
			"_meta": map[string]any{
				"ui": map[string]any{
					"resourceUri": jobsAppURI,
				},
				"com.google.antigravity/ui": map[string]any{
					"entrypoints": []map[string]any{
						{"type": "aux_pane", "title": "Fleet Jobs"},
						{"type": "global", "title": "Fleet Jobs"},
					},
				},
			},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host":    map[string]string{"type": "string", "description": "Optional host filter (defaults to 'all')."},
					"profile": map[string]string{"type": "string", "description": "Optional named profile."},
				},
			},
		},
		{
			"name":        "sync_workspace",
			"description": "Push local workspace file changes (respecting .gitignore and excluding .env secrets) to a target fleet host.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host":          map[string]string{"type": "string", "description": "Target device name."},
					"profile":       map[string]string{"type": "string", "description": "Optional named profile."},
					"workspace_dir": map[string]string{"type": "string", "description": "Local workspace directory path."},
				},
				"required": []string{"host"},
			},
		},
		{
			"name":        "ensure_environment",
			"description": "Materialize declarative project toolchains and dependencies (mise, devbox, nix, devcontainer, uv, pnpm, bun, npm, go, cargo) on a target fleet host.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host":          map[string]string{"type": "string", "description": "Target device name."},
					"profile":       map[string]string{"type": "string", "description": "Optional named profile."},
					"workspace_dir": map[string]string{"type": "string", "description": "Local workspace directory path."},
				},
				"required": []string{"host"},
			},
		},
		{
			"name":        "sync_transcripts",
			"description": "Bidirectionally merge AI session transcripts (Claude Code, Antigravity/Agy/IDE, Codex CLI) across online fleet hosts using additive newest/largest-wins sync (never deletes files).",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"sources": map[string]string{"type": "string", "description": "Comma-separated transcript groups or IDs: 'all' (default), 'claude', 'antigravity', 'codex'."},
					"host":    map[string]string{"type": "string", "description": "Target peer name or 'all' (default)."},
					"dry_run": map[string]string{"type": "boolean", "description": "If true, report what would be pushed/pulled without transferring files."},
					"profile": map[string]string{"type": "string", "description": "Optional named profile to scope target hosts."},
				},
			},
		},
		{
			"name":        "sync_setup",
			"description": "Sync Fleet peer mesh (peers.json) and routing profiles (profiles.json) across hosts by default, with opt-in sync for third-party AI client MCP server configs (include_mcp=true) and skills/rules (include_skills=true), or local cross-client bridging (action='bridge').",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":           map[string]string{"type": "string", "description": "'sync' (default, multi-way fleet sync), 'status' (dry-run preview), or 'bridge' (local cross-client sync, e.g. agy <-> claude)."},
					"clients":          map[string]string{"type": "string", "description": "Comma-separated clients when include_mcp=true or action='bridge': 'agy,claude,codex' (default for sync/status) or 'agy,claude' (default for bridge)."},
					"host":             map[string]string{"type": "string", "description": "Target peer name or 'all' (default). Ignored for action='bridge'."},
					"include_mcp":      map[string]string{"type": "boolean", "description": "Opt-in: sync third-party AI client MCP server configs (default false for sync/status)."},
					"include_skills":   map[string]string{"type": "boolean", "description": "Opt-in: sync AI client skills & rules (~/.agents/skills, ~/.claude/skills, ~/.claude/CLAUDE.md, ~/.gemini/config/skills; default false for sync/status, true for bridge)."},
					"include_profiles": map[string]string{"type": "boolean", "description": "Sync portable fleet profiles via standalone profiles.json (default true)."},
					"include_peers":    map[string]string{"type": "boolean", "description": "Sync token-free fleet peer mesh via standalone peers.json (default true)."},
					"http_only":        map[string]string{"type": "boolean", "description": "Only sync HTTP/URL MCP servers, skipping stdio servers (default false)."},
					"include_secrets":  map[string]string{"type": "boolean", "description": "Opt-in: copy inline tokens/API keys instead of redacting to __FLEET_REDACTED__ (default false)."},
					"bridge_clients":   map[string]string{"type": "boolean", "description": "When action='sync'|'status', also bridge MCPs & skills locally across selected clients first (default false)."},
					"dry_run":          map[string]string{"type": "boolean", "description": "Preview changes without writing any files."},
					"profile":          map[string]string{"type": "string", "description": "Optional named profile to scope target hosts."},
				},
			},
		},
	}
	s.sendResult(msg.ID, map[string]any{"tools": tools})
}

func decodeToolArgs(raw json.RawMessage, dst any) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func resolveAbsDir(explicit, profileDir string) (string, error) {
	dir := cmp.Or(strings.TrimSpace(explicit), strings.TrimSpace(profileDir))
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}
		dir = wd
	}
	return filepath.Abs(dir)
}

func (s *Server) handleToolsCall(ctx context.Context, msg rpcMessage) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      struct {
			ProgressToken json.RawMessage `json:"progressToken"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		s.sendError(msg.ID, -32602, "invalid tools/call params")
		return
	}

	switch params.Name {
	case "list_devices", "open_fleet_devices":
		autoRefresh := params.Name == "open_fleet_devices"
		var args struct {
			Profile string `json:"profile"`
		}
		if err := decodeToolArgs(params.Arguments, &args); err != nil {
			s.sendToolText(msg.ID, "invalid "+params.Name+" arguments: "+err.Error(), true)
			return
		}
		cfg, prf, activeProfile, availProfiles, err := s.resolveScope(args.Profile)
		if err != nil {
			s.sendToolText(msg.ID, params.Name+" error: "+err.Error(), true)
			return
		}
		orch := s.newOrchestrator(cfg)
		nodes := orch.Refresh(ctx)
		samplingUsed := s.supportsSampling.Load()
		payload := map[string]any{
			"devices":            nodes,
			"active_profile":     activeProfile,
			"available_profiles": availProfiles,
			"context":            prf.Context,
			"default_host":       prf.DefaultHost,
			"mcp_sampling_used":  samplingUsed,
		}
		data, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			s.sendToolText(msg.ID, "marshal error: "+err.Error(), true)
			return
		}
		structured := buildDevicesStructured(nodes, activeProfile, availProfiles, s.opts.Profile != "", prf.Context, prf.DefaultHost, samplingUsed, autoRefresh)
		s.sendToolResult(msg.ID, string(data), structured, false)

	case "route_preview":
		var args struct {
			Task         string `json:"task"`
			Command      string `json:"command"`
			Context      string `json:"context"`
			Profile      string `json:"profile"`
			WorkspaceDir string `json:"workspace_dir"`
			Host         string `json:"host"`
		}
		if err := decodeToolArgs(params.Arguments, &args); err != nil {
			s.sendToolText(msg.ID, "invalid route_preview arguments: "+err.Error(), true)
			return
		}
		cfg, prf, _, _, err := s.resolveScope(args.Profile)
		if err != nil {
			s.sendToolText(msg.ID, "route_preview error: "+err.Error(), true)
			return
		}
		orch := s.newOrchestrator(cfg)
		orch.Refresh(ctx)

		wsDir := cmp.Or(strings.TrimSpace(args.WorkspaceDir), strings.TrimSpace(prf.WorkspaceDir))
		prefHost := cmp.Or(strings.TrimSpace(args.Host), strings.TrimSpace(prf.DefaultHost))
		dec, err := orch.RoutePreview(ctx, daemon.RunOptions{
			Task:                  args.Task,
			Command:               args.Command,
			Context:               joinContext(prf.Context, args.Context),
			WorkspaceDir:          wsDir,
			PreferredHost:         prefHost,
			AllowClientDelegation: true,
		})
		if err != nil {
			s.sendToolText(msg.ID, "route_preview error: "+err.Error(), true)
			return
		}
		s.sendToolJSON(msg.ID, dec, false)

	case "run_command":
		var args struct {
			Command        string            `json:"command"`
			Commands       []string          `json:"commands"`
			Task           string            `json:"task"`
			Context        string            `json:"context"`
			Profile        string            `json:"profile"`
			WorkspaceDir   string            `json:"workspace_dir"`
			RemoteCWD      string            `json:"remote_cwd"`
			Host           string            `json:"host"`
			Hosts          []string          `json:"hosts"`
			Tags           []string          `json:"tags"`
			Env            map[string]string `json:"env"`
			EnvFile        string            `json:"env_file"`
			NoSync         bool              `json:"no_sync"`
			NoEnv          bool              `json:"no_env"`
			TimeoutSec     int               `json:"timeout_sec"`
			Async          bool              `json:"async"`
			DetachAfterSec *int              `json:"detach_after_sec"`
			FoldOutput     *bool             `json:"fold_output"`
			TailLines      int               `json:"tail_lines"`
			MaxOutputBytes *int              `json:"max_output_bytes"`
			Format         string            `json:"format"`
		}
		if err := decodeToolArgs(params.Arguments, &args); err != nil {
			s.sendToolText(msg.ID, "invalid run_command arguments: "+err.Error(), true)
			return
		}
		cmdStr, err := resolveRunCommand(args.Command, args.Commands)
		if err != nil {
			s.sendToolText(msg.ID, err.Error(), true)
			return
		}
		cfg, prf, _, _, err := s.resolveScope(args.Profile)
		if err != nil {
			s.sendToolText(msg.ID, "run_command error: "+err.Error(), true)
			return
		}
		orch := s.newOrchestrator(cfg)
		orch.Refresh(ctx)

		wsDir := cmp.Or(strings.TrimSpace(args.WorkspaceDir), strings.TrimSpace(prf.WorkspaceDir))
		prefHost := cmp.Or(strings.TrimSpace(args.Host), strings.TrimSpace(prf.DefaultHost))
		mergedEnv := mergeEnvMaps(prf.Env, args.Env)

		detachAfter := 120
		if args.DetachAfterSec != nil {
			detachAfter = *args.DetachAfterSec
		}
		if args.TimeoutSec > 0 && args.TimeoutSec < detachAfter {
			detachAfter = 0
		}
		foldOutput := true
		if args.FoldOutput != nil {
			foldOutput = *args.FoldOutput
		}
		maxOutBytes := 64 * 1024
		if args.MaxOutputBytes != nil {
			maxOutBytes = *args.MaxOutputBytes
		}

		runOpts := daemon.RunOptions{
			Command:               cmdStr,
			Task:                  args.Task,
			Context:               joinContext(prf.Context, args.Context),
			WorkspaceDir:          wsDir,
			RemoteCWD:             strings.TrimSpace(args.RemoteCWD),
			PreferredHost:         prefHost,
			Shell:                 true,
			Env:                   mergedEnv,
			EnvFile:               args.EnvFile,
			NoSync:                args.NoSync,
			NoEnv:                 args.NoEnv,
			TimeoutSec:            args.TimeoutSec,
			Async:                 args.Async,
			DetachAfterSec:        detachAfter,
			FoldOutput:            foldOutput,
			TailLines:             args.TailLines,
			MaxOutputBytes:        maxOutBytes,
			AllowClientDelegation: true,
		}

		if len(args.Hosts) > 0 || len(args.Tags) > 0 {
			fanRes, err := orch.RunFanOut(ctx, runOpts, args.Hosts, args.Tags)
			if err != nil {
				s.sendToolText(msg.ID, "run_command fan-out error: "+err.Error(), true)
				return
			}
			allTransportErr := len(fanRes) > 0
			for _, fr := range fanRes {
				if fr.Result != nil && fr.Result.Job != nil && fr.Result.Job.Status == fleet.JobRunning {
					s.watchJobCompletion(cfg, fr.Result.Job.NodeName, fr.Result.Job.ID)
				}
				if fr.Error == "" {
					allTransportErr = false
				}
			}
			structured := buildFanOutStructured(cmdStr, strings.TrimSpace(args.RemoteCWD), fanRes)
			if strings.EqualFold(strings.TrimSpace(args.Format), "json") {
				data, _ := json.MarshalIndent(map[string]any{"results": fanRes}, "", "  ")
				s.sendToolResult(msg.ID, string(data), structured, allTransportErr)
			} else {
				s.sendToolResult(msg.ID, formatFanOutText(fanRes), structured, allTransportErr)
			}
			return
		}

		res, err := orch.Run(ctx, runOpts)
		if err != nil {
			s.sendToolText(msg.ID, "run_command error: "+err.Error(), true)
			return
		}
		if res.Job != nil && res.Job.Status == fleet.JobRunning {
			s.watchJobCompletion(cfg, res.Job.NodeName, res.Job.ID)
		}
		// Return isError: false whenever the remote command actually executed so MCP App
		// hosts (e.g. Antigravity) mount ui://fleet/terminal.html and display the non-zero
		// exit badge + stdout/stderr instead of replacing the card with a generic tool error.
		structured := buildRunStructured(cmdStr, strings.TrimSpace(args.RemoteCWD), &res)
		if strings.EqualFold(strings.TrimSpace(args.Format), "json") {
			data, _ := json.MarshalIndent(res, "", "  ")
			s.sendToolResult(msg.ID, string(data), structured, false)
		} else {
			s.sendToolResult(msg.ID, formatRunResultText(&res), structured, false)
		}

	case "manage_jobs", "open_fleet_jobs":
		autoRefresh := params.Name == "open_fleet_jobs"
		var args struct {
			Action         string `json:"action"`
			Host           string `json:"host"`
			JobID          string `json:"job_id"`
			WaitSec        *int   `json:"wait_sec"`
			TailLines      *int   `json:"tail_lines"`
			FoldOutput     *bool  `json:"fold_output"`
			MaxOutputBytes *int   `json:"max_output_bytes"`
			Format         string `json:"format"`
			Profile        string `json:"profile"`
		}
		if err := decodeToolArgs(params.Arguments, &args); err != nil {
			s.sendToolText(msg.ID, "invalid "+params.Name+" arguments: "+err.Error(), true)
			return
		}
		cfg, _, activeProfile, _, err := s.resolveScope(args.Profile)
		if err != nil {
			s.sendToolText(msg.ID, params.Name+" error: "+err.Error(), true)
			return
		}
		orch := s.newOrchestrator(cfg)
		orch.Refresh(ctx)

		asJSON := strings.EqualFold(strings.TrimSpace(args.Format), "json")
		action := strings.ToLower(strings.TrimSpace(args.Action))
		if action == "" || params.Name == "open_fleet_jobs" {
			action = "list"
		}
		switch action {
		case "list":
			jobs, err := orch.ListJobs(ctx, args.Host)
			if err != nil {
				s.sendToolText(msg.ID, "manage_jobs list error: "+err.Error(), true)
				return
			}
			structured := buildJobsListStructured(jobs, args.Host, activeProfile, autoRefresh)
			if asJSON {
				data, _ := json.MarshalIndent(map[string]any{"jobs": jobs}, "", "  ")
				s.sendToolResult(msg.ID, string(data), structured, false)
			} else {
				s.sendToolResult(msg.ID, formatJobsListText(jobs), structured, false)
			}
		case "status", "wait":
			if strings.TrimSpace(args.Host) == "" || strings.TrimSpace(args.JobID) == "" {
				s.sendToolText(msg.ID, fmt.Sprintf("manage_jobs %s requires both 'host' and 'job_id'", action), true)
				return
			}
			tailLines := 120
			if args.TailLines != nil {
				tailLines = *args.TailLines
			}
			foldOut := true
			if args.FoldOutput != nil {
				foldOut = *args.FoldOutput
			}
			maxBytes := 64 * 1024
			if args.MaxOutputBytes != nil {
				maxBytes = *args.MaxOutputBytes
			}
			outOpts := fleet.OutputOptions{
				FoldProgress: foldOut,
				TailLines:    tailLines,
				MaxBytes:     maxBytes,
			}

			var (
				info fleet.JobInfo
				err  error
			)
			if action == "status" {
				info, err = orch.GetJob(ctx, args.Host, args.JobID, outOpts)
			} else {
				waitSec := 60
				if args.WaitSec != nil {
					waitSec = *args.WaitSec
				}
				if waitSec < 0 {
					waitSec = 0
				}
				if waitSec > 150 {
					waitSec = 150
				}
				stopProgress := s.startProgressHeartbeat(ctx, params.Meta.ProgressToken, waitSec, fmt.Sprintf("Waiting for job %s on %s", args.JobID, args.Host))
				info, err = orch.WaitJob(ctx, args.Host, args.JobID, waitSec, outOpts)
				stopProgress()
				if err == nil && info.Status == fleet.JobRunning {
					s.watchJobCompletion(cfg, info.NodeName, info.ID)
				}
			}
			if err != nil {
				s.sendToolText(msg.ID, fmt.Sprintf("manage_jobs %s error: %v", action, err), true)
				return
			}
			structured := buildJobStructured(action, info)
			if asJSON {
				data, _ := json.MarshalIndent(info, "", "  ")
				s.sendToolResult(msg.ID, string(data), structured, false)
			} else {
				s.sendToolResult(msg.ID, formatJobInfoText(info), structured, false)
			}
		case "cancel":
			if strings.TrimSpace(args.Host) == "" || strings.TrimSpace(args.JobID) == "" {
				s.sendToolText(msg.ID, "manage_jobs cancel requires both 'host' and 'job_id'", true)
				return
			}
			info, err := orch.CancelJob(ctx, args.Host, args.JobID)
			if err != nil {
				s.sendToolText(msg.ID, "manage_jobs cancel error: "+err.Error(), true)
				return
			}
			structured := buildJobStructured("cancel", info)
			if asJSON {
				data, _ := json.MarshalIndent(info, "", "  ")
				s.sendToolResult(msg.ID, string(data), structured, false)
			} else {
				s.sendToolResult(msg.ID, formatJobInfoText(info), structured, false)
			}
		default:
			s.sendToolText(msg.ID, fmt.Sprintf("unknown manage_jobs action %q (expected 'list', 'status', 'wait', or 'cancel')", args.Action), true)
		}

	case "sync_workspace":
		var args struct {
			Host         string `json:"host"`
			Profile      string `json:"profile"`
			WorkspaceDir string `json:"workspace_dir"`
		}
		if err := decodeToolArgs(params.Arguments, &args); err != nil {
			s.sendToolText(msg.ID, "invalid sync_workspace arguments: "+err.Error(), true)
			return
		}
		cfg, prf, _, _, err := s.resolveScope(args.Profile)
		if err != nil {
			s.sendToolText(msg.ID, "sync_workspace error: "+err.Error(), true)
			return
		}
		orch := s.newOrchestrator(cfg)
		orch.Refresh(ctx)
		node, ok := orch.Registry.Get(args.Host)
		if !ok {
			s.sendToolText(msg.ID, fmt.Sprintf("unknown or disallowed host %q", args.Host), true)
			return
		}
		absDir, err := resolveAbsDir(args.WorkspaceDir, prf.WorkspaceDir)
		if err != nil {
			s.sendToolText(msg.ID, "sync_workspace error: "+err.Error(), true)
			return
		}
		wsID := fleetsync.WorkspaceID(absDir)
		pushed, _, err := orch.PushWorkspace(ctx, node, absDir, wsID, fleetsync.Options{
			ExtraIgnores:     cfg.Sync.ExtraIgnores,
			MaxFileSizeBytes: cfg.Sync.MaxFileSizeMB * 1024 * 1024,
		})
		if err != nil {
			s.sendToolText(msg.ID, "sync_workspace error: "+err.Error(), true)
			return
		}
		s.sendToolJSON(msg.ID, map[string]any{
			"host":         node.Name,
			"workspace_id": wsID,
			"pushed_files": pushed,
		}, false)

	case "ensure_environment":
		var args struct {
			Host         string `json:"host"`
			Profile      string `json:"profile"`
			WorkspaceDir string `json:"workspace_dir"`
		}
		if err := decodeToolArgs(params.Arguments, &args); err != nil {
			s.sendToolText(msg.ID, "invalid ensure_environment arguments: "+err.Error(), true)
			return
		}
		cfg, prf, _, _, err := s.resolveScope(args.Profile)
		if err != nil {
			s.sendToolText(msg.ID, "ensure_environment error: "+err.Error(), true)
			return
		}
		orch := s.newOrchestrator(cfg)
		orch.Refresh(ctx)
		node, ok := orch.Registry.Get(args.Host)
		if !ok {
			s.sendToolText(msg.ID, fmt.Sprintf("unknown or disallowed host %q", args.Host), true)
			return
		}
		tr, err := orch.Transports.Get(node.Transport)
		if err != nil {
			s.sendToolText(msg.ID, err.Error(), true)
			return
		}
		absDir, err := resolveAbsDir(args.WorkspaceDir, prf.WorkspaceDir)
		if err != nil {
			s.sendToolText(msg.ID, "ensure_environment error: "+err.Error(), true)
			return
		}
		wsID := fleetsync.WorkspaceID(absDir)
		res, err := tr.EnsureEnv(ctx, node, wsID)
		if err != nil {
			s.sendToolText(msg.ID, "ensure_environment error: "+err.Error(), true)
			return
		}
		s.sendToolJSON(msg.ID, res, !res.Ready)

	case "sync_transcripts":
		var args struct {
			Sources string `json:"sources"`
			Host    string `json:"host"`
			DryRun  bool   `json:"dry_run"`
			Profile string `json:"profile"`
		}
		if err := decodeToolArgs(params.Arguments, &args); err != nil {
			s.sendToolText(msg.ID, "invalid sync_transcripts arguments: "+err.Error(), true)
			return
		}
		cfg, _, _, _, err := s.resolveScope(args.Profile)
		if err != nil {
			s.sendToolText(msg.ID, "sync_transcripts error: "+err.Error(), true)
			return
		}
		srcList := splitCSV(args.Sources)
		if len(srcList) == 0 && len(cfg.Transcripts.Sources) > 0 {
			srcList = cfg.Transcripts.Sources
		}
		orch := s.newOrchestrator(cfg)
		orch.Refresh(ctx)
		results, err := orch.SyncTranscripts(ctx, srcList, args.Host, args.DryRun)
		if err != nil {
			s.sendToolText(msg.ID, "sync_transcripts error: "+err.Error(), true)
			return
		}
		s.sendToolJSON(msg.ID, map[string]any{
			"dry_run": args.DryRun,
			"peers":   results,
		}, false)

	case "sync_setup":
		var args struct {
			Action          string `json:"action"`
			Clients         string `json:"clients"`
			Host            string `json:"host"`
			IncludeMCP      *bool  `json:"include_mcp"`
			IncludeSkills   *bool  `json:"include_skills"`
			IncludeProfiles *bool  `json:"include_profiles"`
			IncludePeers    *bool  `json:"include_peers"`
			HTTPOnly        bool   `json:"http_only"`
			IncludeSecrets  bool   `json:"include_secrets"`
			BridgeClients   bool   `json:"bridge_clients"`
			DryRun          bool   `json:"dry_run"`
			Profile         string `json:"profile"`
		}
		if err := decodeToolArgs(params.Arguments, &args); err != nil {
			s.sendToolText(msg.ID, "invalid sync_setup arguments: "+err.Error(), true)
			return
		}
		action := strings.ToLower(strings.TrimSpace(args.Action))
		if action == "" {
			action = "sync"
		}
		if action == "status" {
			args.DryRun = true
		}
		includeMCP := false
		if args.IncludeMCP != nil {
			includeMCP = *args.IncludeMCP
		}
		includeSkills := action == "bridge"
		if args.IncludeSkills != nil {
			includeSkills = *args.IncludeSkills
		}
		includeProfiles := true
		if args.IncludeProfiles != nil {
			includeProfiles = *args.IncludeProfiles
		}
		includePeers := true
		if args.IncludePeers != nil {
			includePeers = *args.IncludePeers
		}

		clientList := splitCSV(args.Clients)

		cfg, _, _, _, err := s.resolveScope(args.Profile)
		if err != nil {
			s.sendToolText(msg.ID, "sync_setup error: "+err.Error(), true)
			return
		}
		orch := s.newOrchestrator(cfg)

		if action == "bridge" {
			if len(clientList) == 0 {
				clientList = []string{"agy", "claude"}
			}
			rep, err := orch.BridgeLocalSetup(clientList, setupsync.ExportOptions{
				IncludeHTTP:    true,
				IncludeStdio:   !args.HTTPOnly,
				IncludeSecrets: args.IncludeSecrets,
			}, includeSkills, args.DryRun)
			if err != nil {
				s.sendToolText(msg.ID, "sync_setup bridge error: "+err.Error(), true)
				return
			}
			s.sendToolJSON(msg.ID, rep, false)
			return
		}

		orch.Refresh(ctx)
		res, err := orch.SyncSetup(ctx, daemon.SetupSyncOptions{
			Clients:         clientList,
			TargetHost:      args.Host,
			ConfigPath:      s.opts.ConfigPath,
			IncludeMCP:      includeMCP,
			IncludeSkills:   includeSkills,
			IncludeProfiles: includeProfiles,
			IncludePeers:    includePeers,
			IncludeHTTP:     true,
			IncludeStdio:    !args.HTTPOnly,
			IncludeSecrets:  args.IncludeSecrets,
			BridgeClients:   args.BridgeClients,
			DryRun:          args.DryRun,
		})
		if err != nil {
			s.sendToolText(msg.ID, "sync_setup error: "+err.Error(), true)
			return
		}
		s.sendToolJSON(msg.ID, res, false)

	default:
		s.sendError(msg.ID, -32602, fmt.Sprintf("unknown tool: %s", params.Name))
	}
}

// requestSampling sends an MCP `sampling/createMessage` JSON-RPC request back to the host client.
func (s *Server) requestSampling(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	reqID := fmt.Sprintf("fleet-sample-%d", s.nextReqID.Add(1))
	idRaw, _ := json.Marshal(reqID)
	key := normalizeID(idRaw)

	ch := make(chan rpcMessage, 1)
	s.pendingMu.Lock()
	s.pending[key] = ch
	s.pendingMu.Unlock()
	defer func() {
		s.pendingMu.Lock()
		delete(s.pending, key)
		s.pendingMu.Unlock()
	}()

	params, _ := json.Marshal(map[string]any{
		"systemPrompt": systemPrompt,
		"messages": []map[string]any{
			{
				"role": "user",
				"content": map[string]string{
					"type": "text",
					"text": userPrompt,
				},
			},
		},
		"modelPreferences": map[string]any{
			"hints": []map[string]string{
				{"name": "flash"},
				{"name": "haiku"},
				{"name": "mini"},
				{"name": "gemma"},
			},
			"speedPriority":        1.0,
			"costPriority":         1.0,
			"intelligencePriority": 0.3,
		},
		"maxTokens": 256,
	})

	if err := s.writeMessage(rpcMessage{
		JSONRPC: "2.0",
		ID:      idRaw,
		Method:  "sampling/createMessage",
		Params:  params,
	}); err != nil {
		return "", err
	}

	tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return "", fmt.Errorf("sampling error %d: %s", resp.Error.Code, resp.Error.Message)
		}
		var parsed struct {
			Content struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(resp.Result, &parsed); err != nil {
			return "", fmt.Errorf("decode sampling result: %w", err)
		}
		return parsed.Content.Text, nil
	case <-tctx.Done():
		return "", fmt.Errorf("sampling/createMessage timed out: %w", tctx.Err())
	}
}

func (s *Server) sendToolJSON(id json.RawMessage, payload any, isError bool) {
	data, _ := json.MarshalIndent(payload, "", "  ")
	s.sendToolText(id, string(data), isError)
}

func (s *Server) sendToolText(id json.RawMessage, text string, isError bool) {
	s.sendToolResult(id, text, nil, isError)
}

func (s *Server) sendToolResult(id json.RawMessage, text string, structured any, isError bool) {
	res := map[string]any{
		"content": []map[string]string{
			{"type": "text", "text": text},
		},
		"isError": isError,
	}
	if structured != nil {
		res["structuredContent"] = structured
	}
	s.sendResult(id, res)
}

func (s *Server) sendResult(id json.RawMessage, result any) {
	raw, _ := json.Marshal(result)
	_ = s.writeMessage(rpcMessage{
		JSONRPC: "2.0",
		ID:      id,
		Result:  raw,
	})
}

func (s *Server) sendError(id json.RawMessage, code int, message string) {
	_ = s.writeMessage(rpcMessage{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcError{Code: code, Message: message},
	})
}

func (s *Server) sendNotification(method string, params any) {
	if !s.allowAsyncNotify.Load() {
		return
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return
	}
	_ = s.writeMessage(rpcMessage{
		JSONRPC: "2.0",
		Method:  method,
		Params:  raw,
	})
}

func (s *Server) startProgressHeartbeat(ctx context.Context, rawToken json.RawMessage, totalSec int, label string) func() {
	trimmed := strings.TrimSpace(string(rawToken))
	if trimmed == "" || trimmed == "null" || !s.allowAsyncNotify.Load() {
		return func() {}
	}
	var token any
	if err := json.Unmarshal(rawToken, &token); err != nil || token == nil {
		return func() {}
	}

	done := make(chan struct{})
	var stopOnce sync.Once
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		started := time.Now()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				elapsed := int(time.Since(started).Seconds())
				payload := map[string]any{
					"progressToken": token,
					"progress":      elapsed,
					"message":       fmt.Sprintf("%s (%ds elapsed)", label, elapsed),
				}
				if totalSec > 0 {
					payload["total"] = totalSec
				}
				s.sendNotification("notifications/progress", payload)
			}
		}
	}()
	return func() {
		stopOnce.Do(func() { close(done) })
	}
}

// watchJobCompletion waits event-driven on a detached background job and pushes an MCP
// `notifications/message` the instant it completes (active only in long-lived Serve sessions).
func (s *Server) watchJobCompletion(cfg *config.Config, host, jobID string) {
	if !s.allowAsyncNotify.Load() || strings.TrimSpace(host) == "" || strings.TrimSpace(jobID) == "" {
		return
	}
	key := host + "\x00" + jobID
	s.watchMu.Lock()
	watchCtx := s.watchCtx
	if watchCtx == nil || watchCtx.Err() != nil {
		s.watchMu.Unlock()
		return
	}
	if _, exists := s.watchedJobs[key]; exists {
		s.watchMu.Unlock()
		return
	}
	s.watchedJobs[key] = struct{}{}
	s.watchWG.Add(1)
	s.watchMu.Unlock()

	cfgCopy := cfg.Clone()
	go func() {
		defer s.watchWG.Done()
		defer func() {
			s.watchMu.Lock()
			delete(s.watchedJobs, key)
			s.watchMu.Unlock()
		}()

		orch := s.newOrchestrator(cfgCopy)
		orch.Refresh(watchCtx)

		deadline := time.Now().Add(24 * time.Hour)
		outOpts := fleet.OutputOptions{
			FoldProgress: true,
			TailLines:    40,
			MaxBytes:     16 * 1024,
		}
		for time.Now().Before(deadline) {
			if watchCtx.Err() != nil {
				return
			}
			info, err := orch.WaitJob(watchCtx, host, jobID, 60, outOpts)
			if err != nil {
				return
			}
			if info.Status != fleet.JobRunning {
				level := "info"
				if info.Status == fleet.JobFailed {
					level = "warning"
				}
				s.sendNotification("notifications/message", map[string]any{
					"level":  level,
					"logger": "fleet.jobs",
					"data": map[string]any{
						"event":       "job_completed",
						"job_id":      info.ID,
						"node_name":   info.NodeName,
						"status":      info.Status,
						"exit_code":   info.ExitCode,
						"duration_ms": info.DurationMS,
						"command":     info.Command,
						"error":       info.Error,
						"stdout":      info.Stdout,
						"stderr":      info.Stderr,
					},
				})
				return
			}
		}
	}()
}

func (s *Server) writeMessage(msg rpcMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.out.Write(data)
	return err
}

func normalizeID(raw json.RawMessage) string {
	return strings.TrimSpace(string(raw))
}

func resolveRunCommand(single string, lines []string) (string, error) {
	hasSingle := strings.TrimSpace(single) != ""
	cleaned := make([]string, 0, len(lines))
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			cleaned = append(cleaned, l)
		}
	}
	if hasSingle && len(cleaned) > 0 {
		return "", errors.New("provide either 'command' or 'commands', not both")
	}
	if len(cleaned) > 0 {
		return strings.Join(cleaned, "\n"), nil
	}
	if hasSingle {
		return single, nil
	}
	return "", errors.New("either 'command' or 'commands' argument is required")
}

func splitCSV(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func mergeProfiles(base, over config.ProfileConfig) config.ProfileConfig {
	out := base
	if len(over.AllowHosts) > 0 {
		out.AllowHosts = over.AllowHosts
	}
	if len(over.DenyHosts) > 0 {
		out.DenyHosts = slices.Concat(base.DenyHosts, over.DenyHosts)
	}
	if len(over.AllowTags) > 0 {
		out.AllowTags = over.AllowTags
	}
	if over.DefaultHost != "" {
		out.DefaultHost = over.DefaultHost
	}
	out.Context = joinContext(base.Context, over.Context)
	if over.WorkspaceDir != "" {
		out.WorkspaceDir = over.WorkspaceDir
	}
	if over.RouterMode != "" {
		out.RouterMode = over.RouterMode
	}
	if over.RouterModel != "" {
		out.RouterModel = over.RouterModel
	}
	if over.RouterEndpoint != "" {
		out.RouterEndpoint = over.RouterEndpoint
	}
	if len(over.ForwardEnv) > 0 {
		out.ForwardEnv = slices.Concat(base.ForwardEnv, over.ForwardEnv)
	}
	if over.ForwardDotEnv != nil {
		out.ForwardDotEnv = over.ForwardDotEnv
	}
	out.Env = mergeEnvMaps(base.Env, over.Env)
	return out
}

func joinContext(a, b string) string {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "\n" + b
	}
}

func mergeEnvMaps(layers ...map[string]string) map[string]string {
	var out map[string]string
	for _, m := range layers {
		if len(m) == 0 {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(m))
		}
		maps.Copy(out, m)
	}
	return out
}
