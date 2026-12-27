package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/fleet"
)

// Request provides everything a router backend needs to select the best host.
type Request struct {
	Task                  string       `json:"task,omitempty"`
	Command               string       `json:"command,omitempty"`
	Context               string       `json:"context,omitempty"` // profile or workspace-level routing context (e.g. work vs personal)
	WorkspaceDir          string       `json:"workspace_dir,omitempty"`
	ProjectFiles          []string     `json:"project_files,omitempty"`
	PreferredHost         string       `json:"preferred_host,omitempty"` // explicit override or "auto"
	Nodes                 []fleet.Node `json:"nodes"`
	AllowClientDelegation bool         `json:"-"` // true when invoked via MCP without sampling/API keys
}

// CandidateSummary is a compact description of a registered host for routing or client selection.
type CandidateSummary struct {
	Name      string   `json:"name"`
	OS        string   `json:"os"`
	Arch      string   `json:"arch"`
	Local     bool     `json:"local,omitempty"`
	Transport string   `json:"transport"`
	GPUs      []string `json:"gpus,omitempty"`
	Tools     []string `json:"tools,omitempty"`
	Tags      []string `json:"tags,omitempty"`
}

// Decision is the structured output of the hybrid router.
type Decision struct {
	TargetNode         string             `json:"target_node"`
	Source             string             `json:"source"` // routing strategy or backend identifier
	Confidence         float64            `json:"confidence"`
	Reason             string             `json:"reason"`
	NeedsSync          bool               `json:"needs_sync"`
	NeedsEnv           bool               `json:"needs_env"`
	NeedsHostSelection bool               `json:"needs_host_selection,omitempty"`
	Candidates         []CandidateSummary `json:"candidates,omitempty"`
}

// Backend is implemented by every host routing strategy.
type Backend interface {
	Name() string
	Available(ctx context.Context) bool
	Route(ctx context.Context, req Request) (Decision, error)
}

// HybridRouter orchestrates Stage 1 deterministic rules followed by Stage 2 AI routing.
type HybridRouter struct {
	cfg        config.RouterConfig
	rules      *RulesBackend
	sampling   *SamplingBackend
	configured Backend
	fallbacks  []Backend
}

// Options configures optional hooks (such as MCP sampling) when constructing a HybridRouter.
type Options struct {
	SamplingFunc SamplingFunc
}

// New builds a HybridRouter from config and optional MCP sampling hook.
func New(cfg config.RouterConfig, opts Options) *HybridRouter {
	h := &HybridRouter{
		cfg:   cfg,
		rules: NewRulesBackend(cfg.Rules),
	}
	if opts.SamplingFunc != nil {
		h.sampling = NewSamplingBackend(opts.SamplingFunc)
	}

	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if provider == "" && cfg.Mode != "" && cfg.Mode != "auto" && cfg.Mode != "rules" && cfg.Mode != "mcp-sampling" {
		provider = strings.ToLower(strings.TrimSpace(cfg.Mode))
	}
	if provider != "" {
		h.configured = buildProvider(provider, cfg)
	}

	h.fallbacks = []Backend{
		NewJevBackend(cfg),
		NewGeminiBackend(cfg),
		NewAnthropicBackend(cfg),
		NewOpenAICompatBackend("openai", cfg, "https://api.openai.com/v1", "gpt-4o-mini", "OPENAI_API_KEY", true),
		NewSystemOneAutoBackend(),
		NewOllamaAutoBackend(cfg),
	}
	return h
}

func buildProvider(provider string, cfg config.RouterConfig) Backend {
	switch provider {
	case "jev", "typesafe":
		return NewJevBackend(cfg)
	case "strands", "strands-decider":
		return NewStrandsBackend(cfg)
	case "kev", "systemone":
		return NewKevBackend(provider, cfg)
	case "laya":
		return NewLayaBackend(cfg)
	case "clef", "clef-flash":
		return NewClefBackend(cfg)
	case "ollama", "gemma4", "gemma", "mlx", "llama.cpp", "local":
		ep := cfg.Endpoint
		if ep == "" {
			ep = "http://127.0.0.1:11434/v1"
		}
		model := cfg.Model
		if model == "" {
			model = "gemma4"
		}
		return NewOpenAICompatBackend("ollama", cfg, ep, model, "", false)
	case "openai":
		return NewOpenAICompatBackend("openai", cfg, "https://api.openai.com/v1", "gpt-4o-mini", "OPENAI_API_KEY", true)
	case "openai-compat", "openrouter":
		ep := cfg.Endpoint
		if ep == "" {
			ep = "https://openrouter.ai/api/v1"
		}
		model := cfg.Model
		if model == "" {
			model = "google/gemini-2.5-flash"
		}
		return NewOpenAICompatBackend("openai-compat", cfg, ep, model, "OPENAI_API_KEY", false)
	case "gemini", "google":
		return NewGeminiBackend(cfg)
	case "anthropic", "claude":
		return NewAnthropicBackend(cfg)
	default:
		return nil
	}
}

// Route selects the best target host for req.
func (h *HybridRouter) Route(ctx context.Context, req Request) (Decision, error) {
	online := onlineNodes(req.Nodes)
	if len(online) == 0 {
		return Decision{}, fmt.Errorf("no online nodes available in fleet")
	}
	req.Nodes = online

	if dec, ok := matchExplicit(req); ok {
		return dec, nil
	}

	if len(online) == 1 {
		n := online[0]
		return Decision{
			TargetNode: n.Name,
			Source:     "single-node",
			Confidence: 1.0,
			Reason:     fmt.Sprintf("only online node in fleet (%s/%s)", n.Manifest.OS, n.Manifest.Arch),
			NeedsSync:  !n.Local,
			NeedsEnv:   !n.Local && len(req.ProjectFiles) > 0,
		}, nil
	}

	if dec, err := h.rules.Route(ctx, req); err == nil && dec.TargetNode != "" {
		return dec, nil
	}

	mode := strings.ToLower(strings.TrimSpace(h.cfg.Mode))
	if mode == "" {
		mode = "auto"
	}

	if mode == "rules" {
		return fallbackOrDelegate(req, "no deterministic rule matched (router.mode=rules)"), nil
	}

	minConf := h.cfg.MinConfidence
	if minConf <= 0 {
		minConf = 0.55
	}

	var chain []Backend
	switch mode {
	case "mcp-sampling":
		if h.sampling != nil {
			chain = append(chain, h.sampling)
		}
	case "auto":
		// Prefer MCP sampling first when available so Antigravity/Claude Code need zero API keys!
		if h.sampling != nil {
			chain = append(chain, h.sampling)
		}
		if h.configured != nil {
			chain = append(chain, h.configured)
		}
		chain = append(chain, h.fallbacks...)
	default:
		if h.configured != nil {
			chain = append(chain, h.configured)
		}
	}

	var lastErr error
	seen := make(map[string]bool)
	for _, b := range chain {
		if b == nil || seen[b.Name()] {
			continue
		}
		seen[b.Name()] = true
		if !b.Available(ctx) {
			continue
		}
		dec, err := b.Route(ctx, req)
		if err != nil {
			lastErr = err
			continue
		}
		target, ok := findNode(online, dec.TargetNode)
		if !ok {
			lastErr = fmt.Errorf("backend %s returned unknown node %q", b.Name(), dec.TargetNode)
			continue
		}
		if dec.Confidence > 0 && dec.Confidence < minConf {
			lastErr = fmt.Errorf("backend %s confidence %.2f below threshold %.2f", b.Name(), dec.Confidence, minConf)
			continue
		}
		if target.Local {
			dec.NeedsSync = false
			dec.NeedsEnv = false
		}
		return dec, nil
	}

	reason := "no AI routing backend configured or available"
	if lastErr != nil {
		reason = fmt.Sprintf("AI routing fallback (%v)", lastErr)
	}
	return fallbackOrDelegate(req, reason), nil
}

func fallbackOrDelegate(req Request, reason string) Decision {
	candidates := SummarizeNodes(req.Nodes)
	if req.AllowClientDelegation {
		return Decision{
			Source:             "needs-host-selection",
			Confidence:         0,
			Reason:             reason + "; returning candidate hosts for MCP host agent selection",
			NeedsHostSelection: true,
			Candidates:         candidates,
		}
	}
	for _, n := range req.Nodes {
		if n.Local {
			return Decision{
				TargetNode: n.Name,
				Source:     "fallback-local",
				Confidence: 0.4,
				Reason:     reason + "; defaulting to local node",
				NeedsSync:  false,
				NeedsEnv:   false,
				Candidates: candidates,
			}
		}
	}
	first := req.Nodes[0]
	return Decision{
		TargetNode: first.Name,
		Source:     "fallback-first",
		Confidence: 0.4,
		Reason:     reason + "; defaulting to first online node",
		NeedsSync:  !first.Local,
		NeedsEnv:   !first.Local && len(req.ProjectFiles) > 0,
		Candidates: candidates,
	}
}

// SummarizeNodes converts fleet nodes into concise candidate summaries.
func SummarizeNodes(nodes []fleet.Node) []CandidateSummary {
	out := make([]CandidateSummary, 0, len(nodes))
	for _, n := range nodes {
		var gpus []string
		for _, g := range n.Manifest.GPUs {
			label := g.Model
			if g.Runtime != "" {
				label += " (" + g.Runtime + ")"
			}
			gpus = append(gpus, label)
		}
		out = append(out, CandidateSummary{
			Name:      n.Name,
			OS:        n.Manifest.OS,
			Arch:      n.Manifest.Arch,
			Local:     n.Local,
			Transport: n.Transport,
			GPUs:      gpus,
			Tools:     n.Manifest.Tools,
			Tags:      n.Manifest.Tags,
		})
	}
	return out
}

// BuildRoutingPrompt produces the shared concise system + user prompt for generative routing backends.
func BuildRoutingPrompt(req Request) (systemPrompt, userPrompt string) {
	systemPrompt = `You are a fast device-fleet command router. Choose the single best host from the candidate devices for the user's command or task.
Respond ONLY with a valid JSON object matching:
{"target_node":"<exact node name>","confidence":0.0-1.0,"reason":"<short reason>","needs_sync":true|false,"needs_env":true|false}
Rules:
- Use macOS/darwin nodes for Xcode, iOS/macOS builds, AppleScript, Metal/MLX.
- Use Linux nodes for systemd, apt, eBPF, Linux-native builds, or Docker if only Linux has it.
- Use nodes with NVIDIA/CUDA GPUs for CUDA/PyTorch GPU/vLLM workloads.
- Prefer the local node when multiple nodes are equally capable so we avoid unnecessary sync overhead.
- Set needs_sync=true if the task operates on project workspace files on a remote node.
- Set needs_env=true if the task needs project dependencies/toolchains materialized on a remote node.`

	payload := struct {
		Task         string             `json:"task,omitempty"`
		Command      string             `json:"command,omitempty"`
		Context      string             `json:"context,omitempty"`
		ProjectFiles []string           `json:"project_files,omitempty"`
		Candidates   []CandidateSummary `json:"candidates"`
	}{
		Task:         req.Task,
		Command:      req.Command,
		Context:      req.Context,
		ProjectFiles: req.ProjectFiles,
		Candidates:   SummarizeNodes(req.Nodes),
	}
	data, _ := json.MarshalIndent(payload, "", "  ")
	userPrompt = string(data)
	return systemPrompt, userPrompt
}

// ParseModelDecision parses a JSON routing decision from model output (tolerating code fences).
func ParseModelDecision(raw, source string) (Decision, error) {
	cleaned := strings.TrimSpace(raw)
	if idx := strings.Index(cleaned, "{"); idx >= 0 {
		if end := strings.LastIndex(cleaned, "}"); end > idx {
			cleaned = cleaned[idx : end+1]
		}
	}
	var parsed struct {
		TargetNode string  `json:"target_node"`
		Confidence float64 `json:"confidence"`
		Reason     string  `json:"reason"`
		NeedsSync  bool    `json:"needs_sync"`
		NeedsEnv   bool    `json:"needs_env"`
	}
	if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil {
		return Decision{}, fmt.Errorf("parse %s routing JSON: %w (raw: %q)", source, err, raw)
	}
	if strings.TrimSpace(parsed.TargetNode) == "" {
		return Decision{}, fmt.Errorf("%s routing JSON missing target_node", source)
	}
	if parsed.Confidence == 0 {
		parsed.Confidence = 0.8
	}
	return Decision{
		TargetNode: strings.TrimSpace(parsed.TargetNode),
		Source:     source,
		Confidence: parsed.Confidence,
		Reason:     strings.TrimSpace(parsed.Reason),
		NeedsSync:  parsed.NeedsSync,
		NeedsEnv:   parsed.NeedsEnv,
	}, nil
}

func onlineNodes(nodes []fleet.Node) []fleet.Node {
	var out []fleet.Node
	for _, n := range nodes {
		if n.Online {
			out = append(out, n)
		}
	}
	return out
}

func postJSON(ctx context.Context, client *http.Client, endpoint string, headers map[string]string, payload any, label string) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("%s request: %w", label, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s status %d: %s", label, resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	return respBytes, nil
}

func findNode(nodes []fleet.Node, name string) (fleet.Node, bool) {
	for _, n := range nodes {
		if n.Name == name {
			return n, true
		}
	}
	return fleet.Node{}, false
}
