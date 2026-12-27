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

const defaultGeminiBaseURL = "https://generativelanguage.googleapis.com/v1beta"

// GeminiBackend calls Gemini Flash via the native generateContent API with JSON output.
type GeminiBackend struct {
	baseURL string
	model   string
	apiKey  string
	client  *http.Client
}

// NewGeminiBackend creates a Gemini Flash routing backend.
func NewGeminiBackend(cfg config.RouterConfig) *GeminiBackend {
	base := defaultGeminiBaseURL
	if cfg.Endpoint != "" && (cfg.Provider == "gemini" || cfg.Mode == "gemini") {
		base = strings.TrimRight(cfg.Endpoint, "/")
	}
	model := "gemini-2.5-flash"
	if cfg.Model != "" && (cfg.Provider == "gemini" || cfg.Mode == "gemini") {
		model = cfg.Model
	}
	key := cfg.ResolveAPIKey("GEMINI_API_KEY")
	if key == "" {
		key = cfg.ResolveAPIKey("GOOGLE_API_KEY")
	}
	return &GeminiBackend{
		baseURL: base,
		model:   model,
		apiKey:  key,
		client:  &http.Client{Timeout: 10 * time.Second},
	}
}

func (g *GeminiBackend) Name() string                   { return "gemini" }
func (g *GeminiBackend) Available(context.Context) bool { return g.apiKey != "" }

func (g *GeminiBackend) Route(ctx context.Context, req Request) (Decision, error) {
	sysPrompt, userPrompt := BuildRoutingPrompt(req)

	payload := map[string]any{
		"systemInstruction": map[string]any{
			"parts": []map[string]string{{"text": sysPrompt}},
		},
		"contents": []map[string]any{
			{
				"role":  "user",
				"parts": []map[string]string{{"text": userPrompt}},
			},
		},
		"generationConfig": map[string]any{
			"temperature":      0,
			"responseMimeType": "application/json",
		},
	}
	endpoint := fmt.Sprintf("%s/models/%s:generateContent", g.baseURL, g.model)
	respBytes, err := postJSON(ctx, g.client, endpoint, map[string]string{
		"x-goog-api-key": g.apiKey,
	}, payload, "gemini")
	if err != nil {
		return Decision{}, err
	}

	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return Decision{}, fmt.Errorf("decode gemini response: %w", err)
	}
	if len(parsed.Candidates) == 0 || len(parsed.Candidates[0].Content.Parts) == 0 {
		return Decision{}, fmt.Errorf("gemini returned empty candidates")
	}
	return ParseModelDecision(parsed.Candidates[0].Content.Parts[0].Text, "gemini:"+g.model)
}
