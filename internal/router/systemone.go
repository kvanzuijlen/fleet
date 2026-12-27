package router

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/kvanzuijlen/fleet/internal/config"
)

const (
	defaultJevEndpoint       = "https://api.typesafe.ai/v1/systemone"
	defaultLocalSystemOneURL = "http://127.0.0.1:8000/v1/systemone"
	defaultOllamaSystemOne   = "http://127.0.0.1:11434/v1/systemone"
)

type systemOneDialect string

const (
	dialectCriteria systemOneDialect = "criteria" // Jev, Strands Decider, Kev: choice.criteria + noul.instructions
	dialectLaya     systemOneDialect = "laya"     // Laya: choice.options + noul.statement (host info in state)
	dialectClef     systemOneDialect = "clef"     // Clef / Clef-Flash: choice.options + noul.instructions (host info in state)
)

// SystemOneBackend routes tasks using any `/v1/systemone`-compatible non-generative
// decision engine: TypeSafe AI Jev, Strands Decider (Gemma 4), Kev, Laya (ModernBERT),
// and Cloudflare Clef / Clef-Flash (local or Workers AI).
type SystemOneBackend struct {
	name       string
	dialect    systemOneDialect
	endpoint   string
	model      string
	apiKey     string
	requireKey bool
	client     *http.Client
}

// NewJevBackend creates a TypeSafe AI Jev backend (cloud by default, keyless if pointed at localhost).
func NewJevBackend(cfg config.RouterConfig) *SystemOneBackend {
	ep := defaultJevEndpoint
	isExplicit := cfg.Provider == "jev" || cfg.Mode == "jev" || cfg.Provider == "typesafe" || cfg.Mode == "typesafe"
	if cfg.Endpoint != "" && (isExplicit || strings.Contains(cfg.Endpoint, "typesafe") || strings.Contains(cfg.Endpoint, "systemone")) {
		ep = cfg.Endpoint
	}
	model := "jev-latest"
	if cfg.Model != "" && (isExplicit || strings.Contains(strings.ToLower(cfg.Model), "jev")) {
		model = cfg.Model
	}
	return &SystemOneBackend{
		name:       "jev",
		dialect:    dialectCriteria,
		endpoint:   ep,
		model:      model,
		apiKey:     cfg.ResolveAPIKey("JEV_API_KEY"),
		requireKey: !isLocalEndpoint(ep),
		client:     &http.Client{Timeout: 8 * time.Second},
	}
}

// NewStrandsBackend creates a local Strands Decider (`strands-decider serve`) backend.
func NewStrandsBackend(cfg config.RouterConfig) *SystemOneBackend {
	return NewKevBackend("strands-decider", cfg)
}

// NewKevBackend creates a local Kev or generic `/v1/systemone` backend.
func NewKevBackend(name string, cfg config.RouterConfig) *SystemOneBackend {
	ep := defaultLocalSystemOneURL
	if cfg.Endpoint != "" {
		ep = ensureSystemOnePath(cfg.Endpoint)
	}
	return &SystemOneBackend{
		name:       name,
		dialect:    dialectCriteria,
		endpoint:   ep,
		model:      cfg.Model,
		apiKey:     cfg.ResolveAPIKey("SYSTEMONE_API_KEY"),
		requireKey: false,
		client:     &http.Client{Timeout: 20 * time.Second},
	}
}

// NewLayaBackend creates a local Laya (`laya-serve`) ModernBERT System One backend.
func NewLayaBackend(cfg config.RouterConfig) *SystemOneBackend {
	ep := defaultLocalSystemOneURL
	if cfg.Endpoint != "" {
		ep = ensureSystemOnePath(cfg.Endpoint)
	}
	model := cfg.Model
	if model == "" {
		model = "english"
	}
	return &SystemOneBackend{
		name:       "laya",
		dialect:    dialectLaya,
		endpoint:   ep,
		model:      model,
		apiKey:     cfg.ResolveAPIKey("LAYA_API_KEY"),
		requireKey: false,
		client:     &http.Client{Timeout: 5 * time.Second},
	}
}

// NewClefBackend creates a Cloudflare Clef / Clef-Flash backend supporting both
// Cloudflare Workers AI REST (`CLOUDFLARE_ACCOUNT_ID` + `CLOUDFLARE_API_TOKEN`)
// and local `/v1/systemone` endpoints (e.g. Ollama v0.35+ or local glue server).
func NewClefBackend(cfg config.RouterConfig) *SystemOneBackend {
	model := cfg.Model
	if model == "" {
		model = "clef-flash"
	}
	apiKey := cfg.ResolveAPIKey("CLOUDFLARE_API_TOKEN")
	acctID := strings.TrimSpace(os.Getenv("CLOUDFLARE_ACCOUNT_ID"))

	ep := cfg.Endpoint
	requireKey := false
	switch {
	case ep != "":
		if !strings.Contains(ep, "/ai/run/") {
			ep = ensureSystemOnePath(ep)
		}
		requireKey = !isLocalEndpoint(ep)
	case acctID != "" && apiKey != "":
		cfModel := model
		if !strings.HasPrefix(cfModel, "@cf/") {
			cfModel = "@cf/cloudflare/" + cfModel
		}
		ep = fmt.Sprintf("https://api.cloudflare.com/client/v4/accounts/%s/ai/run/%s", acctID, cfModel)
		requireKey = true
	default:
		ep = defaultOllamaSystemOne
		requireKey = false
	}

	return &SystemOneBackend{
		name:       "clef",
		dialect:    dialectClef,
		endpoint:   ep,
		model:      model,
		apiKey:     apiKey,
		requireKey: requireKey,
		client:     &http.Client{Timeout: 8 * time.Second},
	}
}

func (s *SystemOneBackend) Name() string { return s.name }

func (s *SystemOneBackend) Available(_ context.Context) bool {
	if s.endpoint == "" {
		return false
	}
	if s.requireKey && s.apiKey == "" {
		return false
	}
	return true
}

type systemOneRequest struct {
	Model     string                       `json:"model,omitempty"`
	State     any                          `json:"state"`
	Questions map[string]systemOneQuestion `json:"questions"`
}

type systemOneQuestion struct {
	Type         string            `json:"type"` // choice, noul, score
	Instructions string            `json:"instructions,omitempty"`
	Statement    string            `json:"statement,omitempty"` // Laya noul field
	Criteria     map[string]string `json:"criteria,omitempty"`  // Jev / Strands / Kev
	Options      []string          `json:"options,omitempty"`   // Laya / Clef
}

func (s *SystemOneBackend) Route(ctx context.Context, req Request) (Decision, error) {
	summaries := SummarizeNodes(req.Nodes)
	criteria := make(map[string]string, len(summaries))
	options := make([]string, 0, len(summaries))
	for _, c := range summaries {
		options = append(options, c.Name)
		var parts []string
		parts = append(parts, fmt.Sprintf("%s/%s", c.OS, c.Arch))
		if c.Local {
			parts = append(parts, "local machine (zero sync overhead)")
		}
		if len(c.GPUs) > 0 {
			parts = append(parts, "GPUs: "+strings.Join(c.GPUs, ", "))
		}
		if len(c.Tools) > 0 {
			parts = append(parts, "tools: "+strings.Join(c.Tools, ", "))
		}
		if len(c.Tags) > 0 {
			parts = append(parts, "tags: "+strings.Join(c.Tags, ", "))
		}
		criteria[c.Name] = strings.Join(parts, "; ")
	}

	var payload systemOneRequest
	if s.model != "" && !strings.Contains(s.endpoint, "/ai/run/") {
		payload.Model = s.model
	}

	stateObj := map[string]any{
		"task":          req.Task,
		"command":       req.Command,
		"project_files": req.ProjectFiles,
	}
	if req.Context != "" {
		stateObj["context"] = req.Context
	}

	switch s.dialect {
	case dialectLaya:
		stateObj["devices"] = criteria
		payload.State = stateObj
		payload.Questions = map[string]systemOneQuestion{
			"target_host": {
				Type:         "choice",
				Instructions: "Choose the best device from devices for this task/command. Prefer the local machine if equally capable.",
				Options:      options,
			},
			"needs_sync": {
				Type:      "noul",
				Statement: "The task reads, edits, builds, or tests files from the current project workspace.",
			},
			"needs_env": {
				Type:      "noul",
				Statement: "The task needs project dependencies or toolchains (mise, uv, npm, go, cargo, nix) materialized.",
			},
		}

	case dialectClef:
		stateObj["devices"] = criteria
		stateBytes, _ := json.Marshal(stateObj)
		payload.State = string(stateBytes)
		payload.Questions = map[string]systemOneQuestion{
			"target_host": {
				Type:         "choice",
				Instructions: "Pick the single best device from devices to run this task or command. Prefer local if equally capable.",
				Options:      options,
			},
			"needs_sync": {
				Type:         "noul",
				Instructions: "Does this task read, edit, build, or test files from the current workspace directory?",
			},
			"needs_env": {
				Type:         "noul",
				Instructions: "Does this task need project dependencies or toolchains (mise, uv, npm, go, cargo, nix) materialized?",
			},
		}

	default: // dialectCriteria: Jev, Strands Decider, Kev
		stateBytes, _ := json.Marshal(stateObj)
		payload.State = string(stateBytes)
		payload.Questions = map[string]systemOneQuestion{
			"target_host": {
				Type:         "choice",
				Instructions: "Pick the single best device to run this task or command. Prefer local if equally capable.",
				Criteria:     criteria,
			},
			"needs_sync": {
				Type:         "noul",
				Instructions: "The task reads, edits, builds, or tests files from the current workspace directory.",
			},
			"needs_env": {
				Type:         "noul",
				Instructions: "The task needs project dependencies or toolchains (mise, uv, npm, go, cargo, nix) materialized.",
			},
		}
	}

	var headers map[string]string
	if s.apiKey != "" {
		headers = map[string]string{"Authorization": "Bearer " + s.apiKey}
	}
	respBytes, err := postJSON(ctx, s.client, s.endpoint, headers, payload, s.name)
	if err != nil {
		return Decision{}, err
	}

	source := s.name
	if s.model != "" && s.name != "jev" {
		source = s.name + ":" + s.model
	}
	return parseSystemOneResponse(respBytes, source)
}

// SystemOneAutoBackend probes localhost:8000 (/health or /ping) for a running local
// Strands Decider, Kev, or Laya server so mode=auto can use it with zero configuration.
type SystemOneAutoBackend struct {
	baseHost    string
	probeClient *http.Client
	routeClient *http.Client
}

// NewSystemOneAutoBackend creates a fast probe for a local System One server on port 8000.
func NewSystemOneAutoBackend() *SystemOneAutoBackend {
	return &SystemOneAutoBackend{
		baseHost:    "http://127.0.0.1:8000",
		probeClient: &http.Client{Timeout: 250 * time.Millisecond},
		routeClient: &http.Client{Timeout: 8 * time.Second},
	}
}

func (a *SystemOneAutoBackend) Name() string { return "systemone-auto" }

func (a *SystemOneAutoBackend) Available(ctx context.Context) bool {
	for _, p := range []string{"/health", "/ping"} {
		tctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		req, err := http.NewRequestWithContext(tctx, http.MethodGet, a.baseHost+p, nil)
		if err != nil {
			cancel()
			continue
		}
		resp, err := a.probeClient.Do(req)
		cancel()
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return true
			}
		}
	}
	return false
}

func (a *SystemOneAutoBackend) Route(ctx context.Context, req Request) (Decision, error) {
	inner := &SystemOneBackend{
		name:     "systemone-local",
		dialect:  dialectCriteria,
		endpoint: a.baseHost + "/v1/systemone",
		client:   a.routeClient,
	}
	return inner.Route(ctx, req)
}

func parseSystemOneResponse(data []byte, source string) (Decision, error) {
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return Decision{}, fmt.Errorf("decode %s response: %w", source, err)
	}

	// Unwrap nested envelopes: Cloudflare Workers AI uses {"result": {...}},
	// Jev/Kev/Strands/Laya may wrap under "answers", "results", "output", or "questions".
	answers := raw
	for range 2 {
		unwrapped := false
		for _, key := range []string{"result", "answers", "results", "output", "questions"} {
			if nested, ok := answers[key].(map[string]any); ok {
				answers = nested
				unwrapped = true
				break
			}
		}
		if !unwrapped {
			break
		}
	}

	target, conf, err := extractSystemOneChoice(answers["target_host"])
	if err != nil {
		return Decision{}, fmt.Errorf("%s: %w", source, err)
	}

	needsSync := extractSystemOneNoul(answers["needs_sync"], true)
	needsEnv := extractSystemOneNoul(answers["needs_env"], true)

	return Decision{
		TargetNode: target,
		Source:     source,
		Confidence: conf,
		Reason:     fmt.Sprintf("%s selected %s (confidence %.0f%%)", source, target, conf*100),
		NeedsSync:  needsSync,
		NeedsEnv:   needsEnv,
	}, nil
}

func extractSystemOneChoice(v any) (string, float64, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return "", 0, fmt.Errorf("response missing target_host choice object")
	}

	var choice string
	for _, k := range []string{"choice", "answer", "selected", "value", "label", "top"} {
		if s, ok := m[k].(string); ok && s != "" {
			choice = s
			break
		}
	}

	// Prefer the winning option's actual probability from `probabilities`/`scores` over
	// top-level `confidence` (which in Strands Decider / Jev is the margin p1 - p2 rather than p1).
	var conf float64
	for _, mapKey := range []string{"probabilities", "scores", "choices", "options", "distribution"} {
		if probs, ok := m[mapKey].(map[string]any); ok {
			if choice != "" {
				if pv, ok := probs[choice].(float64); ok && pv > 0 {
					conf = pv
				}
			}
			bestK := ""
			bestV := -1.0
			for k, pv := range probs {
				if f, ok := pv.(float64); ok && f > bestV {
					bestV = f
					bestK = k
				}
			}
			if choice == "" && bestK != "" {
				choice = bestK
			}
			if conf == 0 && bestV > 0 {
				conf = bestV
			}
		}
	}

	if conf == 0 {
		for _, k := range []string{"probability", "confidence", "score"} {
			if f, ok := m[k].(float64); ok && f > 0 {
				conf = f
				break
			}
		}
	}

	if choice == "" {
		return "", 0, fmt.Errorf("target_host did not include a selected choice")
	}
	if conf == 0 {
		conf = 0.85
	}
	return choice, conf, nil
}

func extractSystemOneNoul(v any, defaultVal bool) bool {
	switch tv := v.(type) {
	case bool:
		return tv
	case float64:
		return tv >= 0.5
	case map[string]any:
		if b, ok := tv["value"].(bool); ok {
			return b
		}
		if b, ok := tv["answer"].(bool); ok {
			return b
		}
		for _, k := range []string{"probability", "score", "yes", "true", "confidence"} {
			if f, ok := tv[k].(float64); ok {
				return f >= 0.5
			}
		}
	}
	return defaultVal
}

func ensureSystemOnePath(ep string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(ep), "/")
	if strings.HasSuffix(trimmed, "/v1/systemone") || strings.HasSuffix(trimmed, "/v1/decisions") {
		return trimmed
	}
	return trimmed + "/v1/systemone"
}

func isLocalEndpoint(ep string) bool {
	u, err := url.Parse(strings.TrimSpace(ep))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}
