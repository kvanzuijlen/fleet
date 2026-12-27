package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kvanzuijlen/fleet/internal/config"
)

// OpenAICompatBackend calls any OpenAI-compatible Chat Completions endpoint:
// local Ollama (Gemma 4, Qwen, Llama), llama.cpp server, MLX-LM server, OpenAI, or OpenRouter.
type OpenAICompatBackend struct {
	name       string
	baseURL    string
	model      string
	apiKey     string
	requireKey bool
	client     *http.Client
}

// NewOpenAICompatBackend constructs an OpenAI-compatible routing backend.
func NewOpenAICompatBackend(name string, cfg config.RouterConfig, defaultBaseURL, defaultModel, defaultKeyEnv string, requireKey bool) *OpenAICompatBackend {
	base := defaultBaseURL
	if cfg.Endpoint != "" && (cfg.Provider == name || cfg.Mode == name) {
		base = cfg.Endpoint
	}
	model := defaultModel
	if cfg.Model != "" && (cfg.Provider == name || cfg.Mode == name) {
		model = cfg.Model
	}
	return &OpenAICompatBackend{
		name:       name,
		baseURL:    strings.TrimRight(base, "/"),
		model:      model,
		apiKey:     cfg.ResolveAPIKey(defaultKeyEnv),
		requireKey: requireKey,
		client:     &http.Client{Timeout: 15 * time.Second},
	}
}

func (o *OpenAICompatBackend) Name() string { return o.name }

func (o *OpenAICompatBackend) Available(_ context.Context) bool {
	if o.requireKey && o.apiKey == "" {
		return false
	}
	return o.baseURL != "" && o.model != ""
}

func (o *OpenAICompatBackend) Route(ctx context.Context, req Request) (Decision, error) {
	sysPrompt, userPrompt := BuildRoutingPrompt(req)

	payload := map[string]any{
		"model": o.model,
		"messages": []map[string]string{
			{"role": "system", "content": sysPrompt},
			{"role": "user", "content": userPrompt},
		},
		"temperature": 0,
		"response_format": map[string]string{
			"type": "json_object",
		},
	}
	var headers map[string]string
	if o.apiKey != "" {
		headers = map[string]string{"Authorization": "Bearer " + o.apiKey}
	}
	respBytes, err := postJSON(ctx, o.client, o.baseURL+"/chat/completions", headers, payload, o.name)
	if err != nil {
		return Decision{}, err
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return Decision{}, fmt.Errorf("decode %s response: %w", o.name, err)
	}
	if len(parsed.Choices) == 0 {
		return Decision{}, fmt.Errorf("%s returned empty choices", o.name)
	}
	return ParseModelDecision(parsed.Choices[0].Message.Content, o.name+":"+o.model)
}

// OllamaAutoBackend auto-detects a locally running Ollama server (preferring Gemma 4,
// then Qwen/Llama small models) with zero configuration or API keys.
type OllamaAutoBackend struct {
	baseHost    string // e.g. http://127.0.0.1:11434
	mu          sync.Mutex
	model       string
	probeClient *http.Client
	routeClient *http.Client
}

// NewOllamaAutoBackend constructs a zero-config local Ollama probe targeting Gemma 4 first.
func NewOllamaAutoBackend(cfg config.RouterConfig) *OllamaAutoBackend {
	host := "http://127.0.0.1:11434"
	if cfg.Endpoint != "" && strings.Contains(cfg.Endpoint, "11434") {
		host = strings.TrimSuffix(strings.TrimRight(cfg.Endpoint, "/"), "/v1")
	}
	return &OllamaAutoBackend{
		baseHost:    host,
		model:       cfg.Model,
		probeClient: &http.Client{Timeout: 350 * time.Millisecond},
		routeClient: &http.Client{Timeout: 20 * time.Second},
	}
}

func (o *OllamaAutoBackend) Name() string { return "ollama-auto" }

func (o *OllamaAutoBackend) Available(ctx context.Context) bool {
	model, ok := o.detectModel(ctx)
	if !ok {
		return false
	}
	o.mu.Lock()
	o.model = model
	o.mu.Unlock()
	return true
}

func (o *OllamaAutoBackend) Route(ctx context.Context, req Request) (Decision, error) {
	o.mu.Lock()
	model := o.model
	o.mu.Unlock()

	if model == "" {
		m, ok := o.detectModel(ctx)
		if !ok {
			return Decision{}, fmt.Errorf("ollama not reachable or no models installed")
		}
		o.mu.Lock()
		o.model = m
		o.mu.Unlock()
		model = m
	}
	inner := &OpenAICompatBackend{
		name:    "ollama",
		baseURL: o.baseHost + "/v1",
		model:   model,
		client:  o.routeClient,
	}
	return inner.Route(ctx, req)
}

func (o *OllamaAutoBackend) detectModel(ctx context.Context) (string, bool) {
	tctx, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(tctx, http.MethodGet, o.baseHost+"/api/tags", nil)
	if err != nil {
		return "", false
	}
	resp, err := o.probeClient.Do(req)
	if err != nil {
		return "", false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	var tags struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2*1024*1024)).Decode(&tags); err != nil || len(tags.Models) == 0 {
		return "", false
	}

	o.mu.Lock()
	configuredModel := o.model
	o.mu.Unlock()

	if configuredModel != "" {
		for _, m := range tags.Models {
			if m.Name == configuredModel || strings.HasPrefix(m.Name, configuredModel+":") {
				return m.Name, true
			}
		}
	}
	preferred := []string{"gemma4", "gemma3", "gemma", "qwen3", "qwen2.5", "llama3", "phi"}
	for _, pref := range preferred {
		for _, m := range tags.Models {
			if strings.Contains(strings.ToLower(m.Name), pref) {
				return m.Name, true
			}
		}
	}
	return tags.Models[0].Name, true
}
