package router

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/kvanzuijlen/fleet/internal/config"
)

const defaultAnthropicEndpoint = "https://api.anthropic.com/v1/messages"

// AnthropicBackend calls Claude Haiku via the Anthropic Messages API using forced tool-use JSON.
type AnthropicBackend struct {
	endpoint string
	model    string
	apiKey   string
	client   *http.Client
}

// NewAnthropicBackend creates a Claude Haiku routing backend.
func NewAnthropicBackend(cfg config.RouterConfig) *AnthropicBackend {
	ep := defaultAnthropicEndpoint
	if cfg.Endpoint != "" && (cfg.Provider == "anthropic" || cfg.Mode == "anthropic") {
		ep = cfg.Endpoint
	}
	model := "claude-3-5-haiku-latest"
	if cfg.Model != "" && (cfg.Provider == "anthropic" || cfg.Mode == "anthropic") {
		model = cfg.Model
	}
	return &AnthropicBackend{
		endpoint: ep,
		model:    model,
		apiKey:   cfg.ResolveAPIKey("ANTHROPIC_API_KEY"),
		client:   &http.Client{Timeout: 10 * time.Second},
	}
}

func (a *AnthropicBackend) Name() string                   { return "anthropic" }
func (a *AnthropicBackend) Available(context.Context) bool { return a.apiKey != "" }

func (a *AnthropicBackend) Route(ctx context.Context, req Request) (Decision, error) {
	sysPrompt, userPrompt := BuildRoutingPrompt(req)

	payload := map[string]any{
		"model":       a.model,
		"max_tokens":  256,
		"temperature": 0,
		"system":      sysPrompt,
		"messages": []map[string]string{
			{"role": "user", "content": userPrompt},
		},
		"tools": []map[string]any{
			{
				"name":        "route_host",
				"description": "Select the target device host and sync options.",
				"input_schema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"target_node": map[string]string{"type": "string"},
						"confidence":  map[string]string{"type": "number"},
						"reason":      map[string]string{"type": "string"},
						"needs_sync":  map[string]string{"type": "boolean"},
						"needs_env":   map[string]string{"type": "boolean"},
					},
					"required": []string{"target_node", "confidence", "reason", "needs_sync", "needs_env"},
				},
			},
		},
		"tool_choice": map[string]string{
			"type": "tool",
			"name": "route_host",
		},
	}
	respBytes, err := postJSON(ctx, a.client, a.endpoint, map[string]string{
		"x-api-key":         a.apiKey,
		"anthropic-version": "2023-06-01",
	}, payload, "anthropic")
	if err != nil {
		return Decision{}, err
	}

	var parsed struct {
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return Decision{}, fmt.Errorf("decode anthropic response: %w", err)
	}
	for _, block := range parsed.Content {
		if block.Type == "tool_use" && len(block.Input) > 0 {
			return ParseModelDecision(string(block.Input), "anthropic:"+a.model)
		}
		if block.Type == "text" && strings.TrimSpace(block.Text) != "" {
			return ParseModelDecision(block.Text, "anthropic:"+a.model)
		}
	}
	return Decision{}, fmt.Errorf("anthropic response contained no routing tool_use or text")
}
