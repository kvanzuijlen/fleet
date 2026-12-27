package router

import (
	"context"
	"fmt"
)

// SamplingFunc delegates a fast structured routing prompt to the connected MCP host
// (such as Antigravity or Claude Code) via MCP `sampling/createMessage` with zero API keys.
type SamplingFunc func(ctx context.Context, systemPrompt, userPrompt string) (string, error)

// SamplingBackend routes commands using the MCP host client's own model.
type SamplingBackend struct {
	fn SamplingFunc
}

// NewSamplingBackend wraps a SamplingFunc as a router Backend.
func NewSamplingBackend(fn SamplingFunc) *SamplingBackend {
	return &SamplingBackend{fn: fn}
}

func (s *SamplingBackend) Name() string                   { return "mcp-sampling" }
func (s *SamplingBackend) Available(context.Context) bool { return s.fn != nil }

func (s *SamplingBackend) Route(ctx context.Context, req Request) (Decision, error) {
	if s.fn == nil {
		return Decision{}, fmt.Errorf("mcp sampling not available")
	}
	sysPrompt, userPrompt := BuildRoutingPrompt(req)
	raw, err := s.fn(ctx, sysPrompt, userPrompt)
	if err != nil {
		return Decision{}, fmt.Errorf("mcp sampling: %w", err)
	}
	return ParseModelDecision(raw, "mcp-sampling")
}
