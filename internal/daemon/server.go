package daemon

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	stdsync "sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/env"
	"github.com/kvanzuijlen/fleet/internal/fleet"
	"github.com/kvanzuijlen/fleet/internal/probe"
	"github.com/kvanzuijlen/fleet/internal/release"
	"github.com/kvanzuijlen/fleet/internal/router"
	"github.com/kvanzuijlen/fleet/internal/setupsync"
	"github.com/kvanzuijlen/fleet/internal/sync"
	"github.com/kvanzuijlen/fleet/internal/transcripts"
	"github.com/kvanzuijlen/fleet/internal/transport"
)

const (
	maxRPCJSONBytes       int64  = 4 * 1024 * 1024
	maxSyncPushBodyBytes  int64  = 256 * 1024 * 1024
	maxUpgradeBinaryBytes uint64 = 128 * 1024 * 1024
	diskSafetyMarginBytes uint64 = 4 * 1024 * 1024
)

var validWorkspaceIDRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// Server exposes a fleet node's worker RPC API, Streamable HTTP MCP endpoint, and optional HA Ingress UI.
type Server struct {
	cfg                   *config.Config
	configPath            string
	allowUnauthenticated  bool
	manifestOverride      func(ctx context.Context) fleet.CapabilityManifest // optional test hook
	exePathOverride       string                                             // optional test hook for /v1/upgrade target path
	skipUpgradeSelfCheck  bool                                               // optional test hook to skip `<tmp> version` check on synthetic payloads
	availDiskOverride     *uint64                                            // optional test hook to simulate low disk space
	releaseClientOverride *release.Client                                    // optional test hook for /v1/upgrade/pull
	setupPathsOverride    *setupsync.ClientPaths                             // optional test hook for /v1/setup/mcp*
	restartFn             func(exePath string)                               // called after /v1/upgrade replaces the binary
	mcpHandler            http.Handler                                       // optional Streamable HTTP /mcp handler

	upgradeMu     stdsync.Mutex
	cfgMu         stdsync.RWMutex
	tmMu          stdsync.Mutex
	sharedTM      *transport.Manager
	tsnetStatusFn atomic.Pointer[transport.TSNetStatusFunc]
	irohStatus    atomic.Pointer[fleet.IrohStatus]

	lastSyncMu      stdsync.RWMutex
	lastSyncAt      *time.Time
	lastSyncRes     []transcripts.PeerSyncResult
	lastManifestsMu stdsync.RWMutex
	lastManifests   map[string]fleet.CapabilityManifest
	jobs            *JobManager
	mux             *http.ServeMux
}

// NewServer creates a fleet worker HTTP Server.
func NewServer(cfg *config.Config) *Server {
	s := &Server{
		cfg:  cfg,
		jobs: NewJobManager(cfg.NodeName),
		mux:  http.NewServeMux(),
	}
	s.routes()
	return s
}

// SetConfigPath records the config.json path used to locate sibling profiles.json.
func (s *Server) SetConfigPath(path string) {
	s.configPath = path
}

func (s *Server) effectiveConfigPath() string {
	if strings.TrimSpace(s.configPath) != "" {
		return s.configPath
	}
	return config.DefaultConfigPath()
}

// SetAllowUnauthenticated explicitly opts into running without a daemon.token (e.g. --insecure-no-auth).
func (s *Server) SetAllowUnauthenticated(allow bool) {
	s.allowUnauthenticated = allow
}

// SetTransportManager attaches a shared long-lived transport manager (owned by the caller).
func (s *Server) SetTransportManager(tm *transport.Manager) {
	s.tmMu.Lock()
	s.sharedTM = tm
	s.tmMu.Unlock()
}

func (s *Server) orchestrator() *Orchestrator {
	s.cfgMu.RLock()
	cfgCopy := *s.cfg
	cfgCopy.Peers = slices.Clone(s.cfg.Peers)
	cfgCopy.Profiles = maps.Clone(s.cfg.Profiles)
	s.cfgMu.RUnlock()

	s.tmMu.Lock()
	if s.sharedTM == nil {
		s.sharedTM = NewTransportManager(&cfgCopy)
	}
	tm := s.sharedTM
	s.tmMu.Unlock()
	orch := NewOrchestratorWithManager(&cfgCopy, tm, router.Options{})
	orch.LocalJobs = s.jobs
	return orch
}

func (s *Server) reloadPeersAndProfiles() {
	cfgPath := s.effectiveConfigPath()
	extPeers, pErr := config.LoadPeers(config.PeersPath(cfgPath))
	extProfiles, prErr := config.LoadProfiles(config.ProfilesPath(cfgPath))
	secrets, _ := config.LoadSecrets(config.SecretsPath(cfgPath))

	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if pErr == nil && len(extPeers) > 0 {
		for _, p := range extPeers {
			if p.Name == "" || p.Name == s.cfg.NodeName {
				continue
			}
			if tok := strings.TrimSpace(secrets[config.PeerTokenEnvKey(p.Name)]); tok != "" {
				p.Token = tok
			}
			s.cfg.UpsertPeer(p)
		}
	}
	if prErr == nil && len(extProfiles) > 0 {
		if s.cfg.Profiles == nil {
			s.cfg.Profiles = make(map[string]config.ProfileConfig, len(extProfiles))
		}
		maps.Copy(s.cfg.Profiles, extProfiles)
	}
}

// Close releases any transports and cancels running background jobs managed by the server.
func (s *Server) Close() error {
	if s.jobs != nil {
		s.jobs.Close()
	}
	s.tmMu.Lock()
	tm := s.sharedTM
	s.sharedTM = nil
	s.tmMu.Unlock()
	if tm != nil {
		return tm.Close()
	}
	return nil
}

// SetMCPHandler mounts an MCP Streamable HTTP handler at /mcp.
func (s *Server) SetMCPHandler(h http.Handler) {
	s.mcpHandler = h
}

// SetRestartHook registers a graceful shutdown + re-exec callback triggered after POST /v1/upgrade.
func (s *Server) SetRestartHook(fn func(exePath string)) {
	s.restartFn = fn
}

// SetTSNetStatusFunc registers the embedded tsnet status provider for GET /v1/tsnet/status.
func (s *Server) SetTSNetStatusFunc(fn transport.TSNetStatusFunc) {
	if fn == nil {
		s.tsnetStatusFn.Store(nil)
		return
	}
	s.tsnetStatusFn.Store(&fn)
}

// SetIrohStatus updates the live Iroh P2P ticket/error exposed at GET /v1/iroh/status.
func (s *Server) SetIrohStatus(st fleet.IrohStatus) {
	s.irohStatus.Store(&st)
}

// Handler returns the HTTP handler wrapped with bearer-token authentication.
func (s *Server) Handler() http.Handler {
	return s.authMiddleware(s.mux)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /{$}", s.handleDashboardHTML)
	s.mux.HandleFunc("GET /ui/style.css", s.handleDashboardCSS)
	s.mux.HandleFunc("GET /ui/app.js", s.handleDashboardJS)
	s.mux.HandleFunc("GET /ui/logo.svg", s.handleDashboardLogo)
	s.mux.HandleFunc("GET /api/status", s.handleAPIStatus)
	s.mux.HandleFunc("POST /api/sync-transcripts", s.handleAPISyncTranscripts)
	s.mux.HandleFunc("POST /api/upgrade", s.handleAPIUpgrade)
	s.mux.HandleFunc("GET /api/jobs/log", s.handleAPIJobLog)
	s.mux.HandleFunc("POST /api/jobs/cancel", s.handleAPIJobCancel)
	s.mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if s.mcpHandler == nil {
			http.Error(w, "MCP HTTP handler not mounted", http.StatusNotFound)
			return
		}
		s.mcpHandler.ServeHTTP(w, r)
	})
	s.mux.HandleFunc("/v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /v1/manifest", s.handleManifest)
	s.mux.HandleFunc("POST /v1/exec", s.handleExec)
	s.mux.HandleFunc("POST /v1/exec/stream", s.handleExecStream)
	s.mux.HandleFunc("POST /v1/jobs", s.handleJobStart)
	s.mux.HandleFunc("GET /v1/jobs", s.handleJobList)
	s.mux.HandleFunc("GET /v1/jobs/{id}", s.handleJobGet)
	s.mux.HandleFunc("GET /v1/jobs/{id}/wait", s.handleJobWait)
	s.mux.HandleFunc("DELETE /v1/jobs/{id}", s.handleJobCancel)
	s.mux.HandleFunc("POST /v1/tunnel", s.handleTunnel)
	s.mux.HandleFunc("GET /v1/sync/manifest", s.handleSyncManifest)
	s.mux.HandleFunc("POST /v1/sync/push", s.handleSyncPush)
	s.mux.HandleFunc("POST /v1/sync/pull", s.handleSyncPull)
	s.mux.HandleFunc("POST /v1/env/ensure", s.handleEnvEnsure)
	s.mux.HandleFunc("POST /v1/upgrade", s.handleUpgrade)
	s.mux.HandleFunc("POST /v1/upgrade/pull", s.handleUpgradePull)
	s.mux.HandleFunc("GET /v1/tsnet/status", s.handleTSNetStatus)
	s.mux.HandleFunc("GET /v1/iroh/status", s.handleIrohStatus)
	s.mux.HandleFunc("GET /v1/setup/mcp", s.handleSetupMCPExport)
	s.mux.HandleFunc("POST /v1/setup/mcp/merge", s.handleSetupMCPMerge)
	s.mux.HandleFunc("GET /v1/setup/profiles", s.handleSetupProfilesExport)
	s.mux.HandleFunc("POST /v1/setup/profiles/merge", s.handleSetupProfilesMerge)
	s.mux.HandleFunc("GET /v1/setup/peers", s.handleSetupPeersExport)
	s.mux.HandleFunc("POST /v1/setup/peers/merge", s.handleSetupPeersMerge)
}

// IsLoopbackListenAddr reports whether listenAddr binds strictly to a loopback interface.
func IsLoopbackListenAddr(listenAddr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(listenAddr))
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/health" {
			next.ServeHTTP(w, r)
			return
		}
		// When Home Assistant Ingress mode is enabled, allow HA Supervisor Ingress or loopback
		// to access the dashboard UI routes without a Bearer token. /v1/* and /mcp always require Bearer auth.
		if s.cfg.Daemon.Ingress && isIngressUIPath(r.URL.Path) && isAllowedIngressRemote(r.RemoteAddr) {
			next.ServeHTTP(w, r)
			return
		}
		tok := strings.TrimSpace(s.cfg.Daemon.Token)
		if tok == "" {
			// Fail closed unless explicitly opted in or bound exclusively to loopback.
			if !s.allowUnauthenticated && !IsLoopbackListenAddr(s.cfg.Daemon.ListenAddr) {
				http.Error(w, "daemon.token authentication is not configured; run `fleet init` or pass --insecure-no-auth", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		authHdr := r.Header.Get("Authorization")
		got, hasBearer := strings.CutPrefix(authHdr, "Bearer ")
		if !hasBearer || subtle.ConstantTimeCompare([]byte(got), []byte(tok)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    "ok",
		"node_name": s.cfg.NodeName,
	})
}

func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	var m fleet.CapabilityManifest
	if s.manifestOverride != nil {
		m = s.manifestOverride(r.Context())
	} else {
		m = probe.Local(r.Context(), s.cfg.NodeName, s.cfg.Tags, s.cfg.Daemon.WorkRoot)
	}
	if m.ManagedRuntime == "" && s.cfg.Daemon.DisableSelfUpgrade {
		m.ManagedRuntime = "managed"
	}
	if role := strings.ToLower(strings.TrimSpace(s.cfg.Daemon.Role)); role != "" {
		m.Role = role
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) resolveExecWorkDir(req fleet.ExecRequest) (string, error) {
	if strings.TrimSpace(req.RemoteCWD) != "" {
		return transport.ResolveExistingDir(req.RemoteCWD)
	}
	if req.WorkspaceID != "" {
		return s.workspaceDir(req.WorkspaceID)
	}
	return "", nil
}

func (s *Server) decodeExecRequest(w http.ResponseWriter, r *http.Request) (fleet.ExecRequest, string, bool) {
	var req fleet.ExecRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxRPCJSONBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid exec request: "+err.Error(), http.StatusBadRequest)
		return req, "", false
	}
	workDir, err := s.resolveExecWorkDir(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return req, "", false
	}
	return req, workDir, true
}

func (s *Server) handleJobStart(w http.ResponseWriter, r *http.Request) {
	var req fleet.JobStartRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxRPCJSONBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid job request: "+err.Error(), http.StatusBadRequest)
		return
	}
	workDir, err := s.resolveExecWorkDir(req.ExecRequest)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	started, err := s.jobs.Start(req.ExecRequest, workDir)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	outOpts := fleet.OutputOptions{
		FoldProgress: req.FoldOutput,
		TailLines:    req.TailLines,
		MaxBytes:     req.MaxOutputBytes,
	}
	info, _, waitErr := s.jobs.WaitOrDetach(r.Context(), started.ID, time.Duration(req.WaitSec)*time.Second, outOpts)
	if waitErr != nil && r.Context().Err() != nil {
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleJobList(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.jobs.List())
}

func parseJobOutputQuery(r *http.Request) fleet.OutputOptions {
	q := r.URL.Query()
	outOpts := fleet.OutputOptions{
		FoldProgress: q.Get("fold_output") == "true" || q.Get("fold_output") == "1",
	}
	if v, err := strconv.Atoi(q.Get("tail")); err == nil && v > 0 {
		outOpts.TailLines = v
	}
	if v, err := strconv.Atoi(q.Get("max_bytes")); err == nil && v > 0 {
		outOpts.MaxBytes = v
	}
	return outOpts
}

func (s *Server) handleJobGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	info, ok := s.jobs.Get(id, parseJobOutputQuery(r))
	if !ok {
		http.Error(w, fmt.Sprintf("job %q not found", id), http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleJobWait(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	waitSec := 60
	if raw := strings.TrimSpace(r.URL.Query().Get("wait_sec")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			http.Error(w, "invalid wait_sec (must be >= 0)", http.StatusBadRequest)
			return
		}
		waitSec = min(v, 300)
	}
	info, _, err := s.jobs.WaitOrDetach(r.Context(), id, time.Duration(waitSec)*time.Second, parseJobOutputQuery(r))
	if err != nil {
		if errors.Is(err, ErrJobNotFound) {
			http.Error(w, fmt.Sprintf("job %q not found", id), http.StatusNotFound)
			return
		}
		if r.Context().Err() != nil {
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleJobCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	info, err := s.jobs.Cancel(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	req, workDir, ok := s.decodeExecRequest(w, r)
	if !ok {
		return
	}
	res, err := transport.ExecLocal(r.Context(), s.cfg.NodeName, workDir, req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

type ndjsonStreamWriter struct {
	mu      *stdsync.Mutex
	w       http.ResponseWriter
	flusher http.Flusher
	kind    string
}

func (n *ndjsonStreamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	ev := fleet.StreamEvent{
		Type: n.kind,
		Data: string(p),
	}
	data, err := json.Marshal(ev)
	if err != nil {
		return 0, err
	}
	data = append(data, '\n')
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, err := n.w.Write(data); err != nil {
		return 0, err
	}
	if n.flusher != nil {
		n.flusher.Flush()
	}
	return len(p), nil
}

func (s *Server) handleExecStream(w http.ResponseWriter, r *http.Request) {
	req, workDir, ok := s.decodeExecRequest(w, r)
	if !ok {
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}

	var mu stdsync.Mutex
	outW := &ndjsonStreamWriter{mu: &mu, w: w, flusher: flusher, kind: "stdout"}
	errW := &ndjsonStreamWriter{mu: &mu, w: w, flusher: flusher, kind: "stderr"}

	res, err := transport.ExecLocalStream(r.Context(), s.cfg.NodeName, workDir, req, outW, errW)

	finalEv := fleet.StreamEvent{
		Type:       "exit",
		ExitCode:   res.ExitCode,
		DurationMS: res.DurationMS,
	}
	if err != nil {
		finalEv = fleet.StreamEvent{
			Type:  "error",
			Error: err.Error(),
		}
	}
	if data, mErr := json.Marshal(finalEv); mErr == nil {
		mu.Lock()
		_, _ = w.Write(append(data, '\n'))
		if flusher != nil {
			flusher.Flush()
		}
		mu.Unlock()
	}
}

type syncTarget struct {
	dir          string
	isTranscript bool
	source       transcripts.Source
}

func (s *Server) resolveSyncTarget(wsID string) (syncTarget, error) {
	if src, trDir, isTr, err := transcripts.LookupByWorkspaceID(wsID); isTr {
		if err != nil {
			return syncTarget{}, err
		}
		return syncTarget{dir: trDir, isTranscript: true, source: src}, nil
	}
	dir, err := s.workspaceDir(wsID)
	if err != nil {
		return syncTarget{}, err
	}
	return syncTarget{dir: dir}, nil
}

func (s *Server) handleSyncManifest(w http.ResponseWriter, r *http.Request) {
	wsID := r.URL.Query().Get("workspace_id")
	target, err := s.resolveSyncTarget(wsID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var m fleet.SyncManifest
	if target.isTranscript {
		m, err = transcripts.ScanSourceDir(target.source, target.dir)
	} else {
		m, err = sync.Scan(target.dir, wsID, sync.Options{
			ExtraIgnores:     s.cfg.Sync.ExtraIgnores,
			MaxFileSizeBytes: s.cfg.Sync.MaxFileSizeMB * 1024 * 1024,
		})
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) handleSyncPush(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxSyncPushBodyBytes)
	var req transport.PushArchiveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid push request: "+err.Error(), http.StatusBadRequest)
		return
	}
	target, err := s.resolveSyncTarget(req.WorkspaceID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	deletePaths := req.DeletePaths
	var unpackOpts sync.UnpackOptions
	if target.isTranscript {
		// Defense-in-depth: transcript sync is strictly additive, enforces OnlyFiles allowlists,
		// and protects live WAL-mode SQLite databases from sidecars or active overwrites.
		deletePaths = nil
		unpackOpts.AllowedPaths = target.source.AllowedPathSet()
		unpackOpts.SafeSQLite = true
	}
	var archive []byte
	if req.ArchiveB64 != "" {
		archive, err = base64.StdEncoding.DecodeString(req.ArchiveB64)
		if err != nil {
			http.Error(w, "invalid archive_b64: "+err.Error(), http.StatusBadRequest)
			return
		}
	}
	if err := sync.UnpackTarGzWithOptions(target.dir, archive, deletePaths, unpackOpts); err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not in allowlist") || strings.Contains(err.Error(), "unsafe path") || strings.Contains(err.Error(), "symlink") {
			status = http.StatusForbidden
		}
		http.Error(w, err.Error(), status)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleSyncPull(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRPCJSONBytes)
	var req transport.PullArchiveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid pull request: "+err.Error(), http.StatusBadRequest)
		return
	}
	target, err := s.resolveSyncTarget(req.WorkspaceID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if target.isTranscript {
		if allowed := target.source.AllowedPathSet(); len(allowed) > 0 {
			for _, p := range req.Paths {
				if !allowed[filepath.ToSlash(p)] {
					http.Error(w, fmt.Sprintf("path %q not allowed for transcript source %q", p, target.source.ID), http.StatusForbidden)
					return
				}
			}
		}
	}
	archive, err := sync.PackTarGzWithOptions(target.dir, req.Paths, sync.PackOptions{
		SafeSQLite: target.isTranscript,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, transport.PullArchiveResponse{
		ArchiveB64: base64.StdEncoding.EncodeToString(archive),
	})
}

func (s *Server) handleEnvEnsure(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRPCJSONBytes)
	var req transport.EnsureEnvRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid env ensure request: "+err.Error(), http.StatusBadRequest)
		return
	}
	dir, err := s.workspaceDir(req.WorkspaceID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	res, err := env.Ensure(r.Context(), s.cfg.NodeName, req.WorkspaceID, dir)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleTunnel(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "fleet-tcp") {
		http.Error(w, "expected Upgrade: fleet-tcp", http.StatusUpgradeRequired)
		return
	}
	port, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("port")))
	if err != nil || port < 1 || port > 65535 {
		http.Error(w, "invalid port (must be 1..65535)", http.StatusBadRequest)
		return
	}

	// Only dial loopback on this host so the daemon can never act as an open proxy.
	targetConn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 5*time.Second)
	if err != nil {
		http.Error(w, fmt.Sprintf("dial local port %d: %v", port, err), http.StatusBadGateway)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = targetConn.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	clientConn, bufRW, err := hj.Hijack()
	if err != nil {
		_ = targetConn.Close()
		return
	}

	_, _ = bufRW.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: fleet-tcp\r\n\r\n")
	if err := bufRW.Flush(); err != nil {
		_ = clientConn.Close()
		_ = targetConn.Close()
		return
	}

	transport.Splice(transport.NewBufferedConn(clientConn, bufRW.Reader), targetConn)
}

func (s *Server) handleUpgrade(w http.ResponseWriter, r *http.Request) {
	// Never allow unauthenticated remote binary replacement.
	if strings.TrimSpace(s.cfg.Daemon.Token) == "" {
		http.Error(w, "remote upgrade requires daemon.token authentication to be configured", http.StatusForbidden)
		return
	}
	expectedSHA := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Fleet-SHA256")))
	if len(expectedSHA) != 64 {
		http.Error(w, "missing or invalid X-Fleet-SHA256 header (expected 64-char hex SHA-256)", http.StatusBadRequest)
		return
	}

	s.upgradeMu.Lock()
	defer s.upgradeMu.Unlock()

	exePath, err := release.ResolveExePath(s.exePathOverride)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var expectedSize uint64
	if raw := strings.TrimSpace(r.Header.Get("X-Fleet-Uncompressed-Size")); raw != "" {
		if n, err := strconv.ParseUint(raw, 10, 64); err == nil {
			expectedSize = n
		}
	} else if r.ContentLength > 0 {
		expectedSize = uint64(r.ContentLength)
	}
	if expectedSize > maxUpgradeBinaryBytes {
		http.Error(w, "uploaded binary exceeds 128 MiB limit", http.StatusRequestEntityTooLarge)
		return
	}
	if expectedSize > 0 {
		var avail uint64
		var ok bool
		if s.availDiskOverride != nil {
			avail, ok = *s.availDiskOverride, true
		} else {
			avail, ok = availableDiskBytes(filepath.Dir(exePath))
		}
		if ok && avail < expectedSize+diskSafetyMarginBytes {
			http.Error(w, fmt.Sprintf("insufficient disk space in %s: %.1f MiB available, need %.1f MiB",
				filepath.Dir(exePath), float64(avail)/(1024*1024), float64(expectedSize+diskSafetyMarginBytes)/(1024*1024)),
				http.StatusInsufficientStorage)
			return
		}
	}

	var bodyReader io.Reader = r.Body
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Encoding")), "zstd") {
		zr, err := zstd.NewReader(r.Body)
		if err != nil {
			http.Error(w, "invalid zstd stream: "+err.Error(), http.StatusBadRequest)
			return
		}
		defer zr.Close()
		bodyReader = zr
	}

	tmpFile, err := os.CreateTemp(filepath.Dir(exePath), ".upgrade-*.tmp")
	if err != nil {
		http.Error(w, "create staged binary: "+err.Error(), http.StatusInternalServerError)
		return
	}
	tmpPath := tmpFile.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmpFile.Chmod(0o755); err != nil {
		_ = tmpFile.Close()
		http.Error(w, "chmod staged binary: "+err.Error(), http.StatusInternalServerError)
		return
	}

	hasher := sha256.New()
	var magicBuf [4]byte
	var totalBytes int64
	buf := make([]byte, 64*1024)
	limited := io.LimitReader(bodyReader, int64(maxUpgradeBinaryBytes)+1)
	for {
		n, rErr := limited.Read(buf)
		if n > 0 {
			if totalBytes < 4 {
				need := min(int(4-totalBytes), n)
				copy(magicBuf[totalBytes:], buf[:need])
			}
			totalBytes += int64(n)
			if uint64(totalBytes) > maxUpgradeBinaryBytes {
				_ = tmpFile.Close()
				http.Error(w, "uploaded binary exceeds 128 MiB limit", http.StatusRequestEntityTooLarge)
				return
			}
			_, _ = hasher.Write(buf[:n])
			if _, wErr := tmpFile.Write(buf[:n]); wErr != nil {
				_ = tmpFile.Close()
				http.Error(w, "write staged binary: "+wErr.Error(), http.StatusInternalServerError)
				return
			}
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			_ = tmpFile.Close()
			http.Error(w, "read binary body: "+rErr.Error(), http.StatusBadRequest)
			return
		}
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		http.Error(w, "sync staged binary: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := tmpFile.Close(); err != nil {
		http.Error(w, "close staged binary: "+err.Error(), http.StatusInternalServerError)
		return
	}

	if totalBytes < 4 {
		http.Error(w, "uploaded binary too small", http.StatusBadRequest)
		return
	}

	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(actualSHA), []byte(expectedSHA)) != 1 {
		http.Error(w, fmt.Sprintf("sha256 mismatch: expected %s, got %s", expectedSHA, actualSHA), http.StatusBadRequest)
		return
	}

	if !hasValidExecutableMagic(runtime.GOOS, magicBuf[:]) {
		http.Error(w, fmt.Sprintf("uploaded binary does not match %s executable format", runtime.GOOS), http.StatusBadRequest)
		return
	}

	if !s.skipUpgradeSelfCheck {
		if err := release.VerifyBinarySelfCheck(r.Context(), tmpPath); err != nil {
			http.Error(w, fmt.Sprintf("staged binary self-check failed: %v", err), http.StatusBadRequest)
			return
		}
	}

	if err := os.Rename(tmpPath, exePath); err != nil {
		http.Error(w, "replace binary: "+err.Error(), http.StatusInternalServerError)
		return
	}
	keepTmp = true

	writeJSON(w, http.StatusOK, fleet.UpgradeResult{
		Status:     "upgraded",
		NodeName:   s.cfg.NodeName,
		SHA256:     actualSHA[:12],
		Restarting: true,
	})
	s.triggerRestart(w, exePath)
}

func (s *Server) handleUpgradePull(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(s.cfg.Daemon.Token) == "" {
		http.Error(w, "remote upgrade requires daemon.token authentication to be configured", http.StatusForbidden)
		return
	}
	var req fleet.UpgradePullRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil && err != io.EOF {
		http.Error(w, "invalid upgrade pull request: "+err.Error(), http.StatusBadRequest)
		return
	}

	s.upgradeMu.Lock()
	defer s.upgradeMu.Unlock()

	rc := s.releaseClientOverride
	if rc == nil {
		rc = release.NewClient()
	}
	// Reject arbitrary third-party repositories so callers cannot hijack release pulls or exfiltrate GITHUB_TOKEN.
	if reqRepo := strings.Trim(strings.TrimSpace(req.Repo), "/"); reqRepo != "" && !strings.EqualFold(reqRepo, strings.Trim(rc.Repo, "/")) {
		http.Error(w, fmt.Sprintf("custom release repo %q is not allowed (configured: %s)", reqRepo, rc.Repo), http.StatusForbidden)
		return
	}
	if ver := strings.TrimSpace(req.Version); ver != "" {
		if err := release.ValidateTag(ver); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	exePath, err := release.ResolveExePath(s.exePathOverride)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	res, err := rc.SelfUpgrade(r.Context(), release.SelfUpgradeOptions{
		TargetVersion: strings.TrimSpace(req.Version),
		TargetExePath: exePath,
		Force:         req.Force,
	})
	if err != nil {
		http.Error(w, "peer download upgrade failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	if res.AlreadyUpToDate {
		writeJSON(w, http.StatusOK, fleet.UpgradeResult{
			Status:     "up-to-date",
			NodeName:   s.cfg.NodeName,
			Version:    res.TargetVersion,
			Restarting: false,
		})
		return
	}

	writeJSON(w, http.StatusOK, fleet.UpgradeResult{
		Status:     "upgraded",
		NodeName:   s.cfg.NodeName,
		Version:    res.TargetVersion,
		SHA256:     res.SHA256,
		Restarting: true,
	})
	s.triggerRestart(w, exePath)
}

func (s *Server) triggerRestart(w http.ResponseWriter, exePath string) {
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	go func(path string) {
		time.Sleep(150 * time.Millisecond)
		if s.restartFn != nil {
			s.restartFn(path)
			return
		}
		if err := syscall.Exec(path, os.Args, os.Environ()); err != nil {
			fmt.Fprintf(os.Stderr, "[fleet] fatal: re-exec %s failed after upgrade: %v\n", path, err)
			os.Exit(1)
		}
	}(exePath)
}

func (s *Server) handleTSNetStatus(w http.ResponseWriter, r *http.Request) {
	fnPtr := s.tsnetStatusFn.Load()
	if fnPtr == nil || *fnPtr == nil {
		writeJSON(w, http.StatusOK, fleet.TSNetStatus{
			Enabled:      s.cfg.Daemon.TSNet.Enabled,
			BackendState: "Starting",
		})
		return
	}
	writeJSON(w, http.StatusOK, (*fnPtr)(r.Context()))
}

func (s *Server) handleIrohStatus(w http.ResponseWriter, _ *http.Request) {
	var st fleet.IrohStatus
	if p := s.irohStatus.Load(); p != nil {
		st = *p
	}
	if !st.Enabled && s.cfg.Daemon.Iroh.Enabled {
		st.Enabled = true
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) setupPaths() (setupsync.ClientPaths, error) {
	if s.setupPathsOverride != nil {
		return *s.setupPathsOverride, nil
	}
	return setupsync.DefaultClientPaths()
}

func parseBoolParam(raw string, def bool) bool {
	if strings.TrimSpace(raw) == "" {
		return def
	}
	b, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return def
	}
	return b
}

func (s *Server) handleSetupMCPExport(w http.ResponseWriter, r *http.Request) {
	var rawClients []string
	if c := strings.TrimSpace(r.URL.Query().Get("clients")); c != "" {
		rawClients = strings.Split(c, ",")
	}
	clients, err := setupsync.NormalizeClientNames(rawClients)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	includeSecrets := parseBoolParam(r.URL.Query().Get("secrets"), false)
	if includeSecrets && !s.cfg.Daemon.AllowSecretExport {
		http.Error(w, "unredacted secret export is disabled on this daemon (set daemon.allow_secret_export=true to opt in)", http.StatusForbidden)
		return
	}
	paths, err := s.setupPaths()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	opts := setupsync.ExportOptions{
		IncludeHTTP:    parseBoolParam(r.URL.Query().Get("http"), true),
		IncludeStdio:   parseBoolParam(r.URL.Query().Get("stdio"), true),
		IncludeSecrets: includeSecrets,
		HomeDir:        paths.HomeDir,
	}
	out := setupsync.HostMCPExport{
		NodeName: s.cfg.NodeName,
		OS:       runtime.GOOS,
		Clients:  make(map[string]setupsync.ClientSnapshot, len(clients)),
	}
	for _, c := range clients {
		snap, err := setupsync.ExportClientMCP(c, paths, opts)
		if err != nil {
			http.Error(w, fmt.Sprintf("export %s MCP config: %v", c, err), http.StatusInternalServerError)
			return
		}
		out.Clients[c] = snap
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSetupProfilesExport(w http.ResponseWriter, r *http.Request) {
	includeSecrets := parseBoolParam(r.URL.Query().Get("secrets"), false)
	if includeSecrets && !s.cfg.Daemon.AllowSecretExport {
		http.Error(w, "unredacted secret export is disabled on this daemon (set daemon.allow_secret_export=true to opt in)", http.StatusForbidden)
		return
	}
	exp, err := setupsync.ExportProfiles(s.cfg.NodeName, s.effectiveConfigPath(), includeSecrets)
	if err != nil {
		http.Error(w, fmt.Sprintf("export profiles: %v", err), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, exp)
}

func (s *Server) handleSetupProfilesMerge(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRPCJSONBytes)
	var req setupsync.MergeProfilesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid profiles merge request: "+err.Error(), http.StatusBadRequest)
		return
	}
	rep, err := setupsync.MergeProfilesFile(s.cfg.NodeName, s.effectiveConfigPath(), req.Profiles, req.DryRun)
	if err != nil {
		http.Error(w, fmt.Sprintf("merge profiles: %v", err), http.StatusInternalServerError)
		return
	}
	if !req.DryRun {
		s.reloadPeersAndProfiles()
	}
	writeJSON(w, http.StatusOK, rep)
}

func (s *Server) handleSetupPeersExport(w http.ResponseWriter, _ *http.Request) {
	exp, err := setupsync.ExportPeers(s.cfg.NodeName, s.effectiveConfigPath())
	if err != nil {
		http.Error(w, fmt.Sprintf("export peers: %v", err), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, exp)
}

func (s *Server) handleSetupPeersMerge(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRPCJSONBytes)
	var req setupsync.MergePeersRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid peers merge request: "+err.Error(), http.StatusBadRequest)
		return
	}
	rep, err := setupsync.MergePeersFile(s.cfg.NodeName, s.effectiveConfigPath(), req.Peers, req.DryRun)
	if err != nil {
		http.Error(w, fmt.Sprintf("merge peers: %v", err), http.StatusInternalServerError)
		return
	}
	if !req.DryRun {
		s.reloadPeersAndProfiles()
	}
	writeJSON(w, http.StatusOK, rep)
}

func (s *Server) handleSetupMCPMerge(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRPCJSONBytes)
	var req setupsync.MergeMCPRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid merge request: "+err.Error(), http.StatusBadRequest)
		return
	}
	paths, err := s.setupPaths()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	names := slices.Sorted(maps.Keys(req.Clients))
	norm, err := setupsync.NormalizeClientNames(names)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	byNorm := make(map[string]map[string]setupsync.PortableMCPServer, len(norm))
	for rawName, servers := range req.Clients {
		n, err := setupsync.NormalizeClientNames([]string{rawName})
		if err == nil && len(n) == 1 {
			byNorm[n[0]] = servers
		}
	}

	resp := setupsync.MergeMCPResponse{
		NodeName: s.cfg.NodeName,
	}
	for _, c := range norm {
		mr, err := setupsync.MergeClientMCP(c, byNorm[c], paths, req.DryRun)
		if err != nil {
			mr.Error = err.Error()
		}
		resp.Reports = append(resp.Reports, mr)
	}
	writeJSON(w, http.StatusOK, resp)
}

func hasValidExecutableMagic(goos string, data []byte) bool {
	if len(data) < 4 {
		return false
	}
	switch goos {
	case "linux":
		return data[0] == 0x7f && data[1] == 'E' && data[2] == 'L' && data[3] == 'F'
	case "darwin":
		m := [4]byte{data[0], data[1], data[2], data[3]}
		return m == [4]byte{0xcf, 0xfa, 0xed, 0xfe} ||
			m == [4]byte{0xfe, 0xed, 0xfa, 0xcf} ||
			m == [4]byte{0xce, 0xfa, 0xed, 0xfe} ||
			m == [4]byte{0xfe, 0xed, 0xfa, 0xce} ||
			m == [4]byte{0xca, 0xfe, 0xba, 0xbe} ||
			m == [4]byte{0xbe, 0xba, 0xfe, 0xca}
	default:
		return true
	}
}

func (s *Server) workspaceDir(wsID string) (string, error) {
	if !validWorkspaceIDRe.MatchString(wsID) || strings.Contains(wsID, "..") {
		return "", fmt.Errorf("invalid workspace_id %q", wsID)
	}
	return filepath.Join(s.cfg.Daemon.WorkRoot, wsID), nil
}

// StartLANBeacon periodically broadcasts this node's presence on the local subnet via UDP.
func (s *Server) StartLANBeacon(ctx context.Context, advertiseAddr string) {
	if !s.cfg.Daemon.LANDiscovery {
		return
	}
	port := s.cfg.Daemon.LANPort
	if port <= 0 {
		port = 7421
	}
	go func() {
		m := probe.Local(ctx, s.cfg.NodeName, s.cfg.Tags, s.cfg.Daemon.WorkRoot)
		beacon := transport.LANBeacon{
			NodeName: s.cfg.NodeName,
			Address:  advertiseAddr,
			OS:       m.OS,
			Arch:     m.Arch,
		}
		payload, _ := json.Marshal(beacon)

		var conn *net.UDPConn
		backoff := 2 * time.Second
		for conn == nil {
			var err error
			conn, err = net.DialUDP("udp4", nil, &net.UDPAddr{
				IP:   net.IPv4bcast,
				Port: port,
			})
			if err != nil {
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
					backoff = min(backoff*2, 30*time.Second)
				}
			}
		}
		defer func() { _ = conn.Close() }()

		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			_, _ = conn.Write(payload)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
