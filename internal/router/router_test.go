package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/fleet"
)

type handlerRoundTripper struct {
	h http.Handler
}

func (rt handlerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rt.h.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func withMockHTTPHandler(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	orig := http.DefaultTransport
	http.DefaultTransport = handlerRoundTripper{h: h}
	t.Cleanup(func() { http.DefaultTransport = orig })
}

func testFleetNodes() []fleet.Node {
	return []fleet.Node{
		{
			Name:      "macbook",
			Transport: "local",
			Local:     true,
			Online:    true,
			Manifest: fleet.CapabilityManifest{
				Name:  "macbook",
				OS:    "darwin",
				Arch:  "arm64",
				GPUs:  []fleet.GPUInfo{{Vendor: "apple", Model: "Apple M3 Max", Runtime: "metal"}},
				Tools: []string{"xcodebuild", "xcrun", "swift", "brew", "go", "git"},
				Tags:  []string{"apple", "laptop"},
			},
		},
		{
			Name:      "linux-gpu",
			Transport: "lan",
			Address:   "http://192.168.1.50:7420",
			Local:     false,
			Online:    true,
			Manifest: fleet.CapabilityManifest{
				Name:  "linux-gpu",
				OS:    "linux",
				Arch:  "amd64",
				GPUs:  []fleet.GPUInfo{{Vendor: "nvidia", Model: "NVIDIA RTX 4090", VRAMMB: 24576, Runtime: "cuda"}},
				Tools: []string{"docker", "systemctl", "nvidia-smi", "python3", "uv", "go", "git"},
				Tags:  []string{"gpu", "homelab"},
			},
		},
	}
}

func TestDeterministicRules(t *testing.T) {
	hr := New(config.RouterConfig{
		Mode: "rules",
		Rules: []config.RoutingRule{
			{Name: "rust-build", MatchRegex: `cargo\s+build`, TargetHost: "linux-gpu"},
		},
	}, Options{})

	cases := []struct {
		name    string
		req     Request
		want    string
		wantSrc string
	}{
		{
			name:    "explicit host",
			req:     Request{Command: "echo hi", PreferredHost: "linux-gpu", Nodes: testFleetNodes()},
			want:    "linux-gpu",
			wantSrc: "explicit",
		},
		{
			name:    "at-host prefix",
			req:     Request{Command: "@linux-gpu uname -a", Nodes: testFleetNodes()},
			want:    "linux-gpu",
			wantSrc: "explicit",
		},
		{
			name:    "xcodebuild routes to mac",
			req:     Request{Command: "xcodebuild -scheme MyApp test", Nodes: testFleetNodes()},
			want:    "macbook",
			wantSrc: "rules",
		},
		{
			name:    "cuda routes to nvidia linux",
			req:     Request{Task: "run torch.cuda benchmark", Nodes: testFleetNodes()},
			want:    "linux-gpu",
			wantSrc: "rules",
		},
		{
			name:    "systemd routes to linux",
			req:     Request{Command: "systemctl status docker", Nodes: testFleetNodes()},
			want:    "linux-gpu",
			wantSrc: "rules",
		},
		{
			name:    "docker routes to host with docker",
			req:     Request{Command: "docker compose up -d", Nodes: testFleetNodes()},
			want:    "linux-gpu",
			wantSrc: "rules",
		},
		{
			name:    "custom regex rule",
			req:     Request{Command: "cargo build --release", Nodes: testFleetNodes()},
			want:    "linux-gpu",
			wantSrc: "rules",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := hr.Route(context.Background(), tc.req)
			if err != nil {
				t.Fatalf("Route error: %v", err)
			}
			if dec.TargetNode != tc.want {
				t.Errorf("TargetNode = %q, want %q (reason: %s)", dec.TargetNode, tc.want, dec.Reason)
			}
			if dec.Source != tc.wantSrc {
				t.Errorf("Source = %q, want %q", dec.Source, tc.wantSrc)
			}
		})
	}
}

func TestMCPSamplingZeroKeyRouting(t *testing.T) {
	called := false
	hr := New(config.RouterConfig{Mode: "auto"}, Options{
		SamplingFunc: func(_ context.Context, sysPrompt, userPrompt string) (string, error) {
			called = true
			return `{"target_node":"linux-gpu","confidence":0.93,"reason":"heavy python ML training fits linux-gpu","needs_sync":true,"needs_env":true}`, nil
		},
	})

	dec, err := hr.Route(context.Background(), Request{
		Task:         "fine-tune our PyTorch classifier on the dataset",
		ProjectFiles: []string{"pyproject.toml", "uv.lock"},
		Nodes:        testFleetNodes(),
	})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if !called {
		t.Fatalf("expected MCP sampling function to be called")
	}
	if dec.TargetNode != "linux-gpu" || dec.Source != "mcp-sampling" || !dec.NeedsSync || !dec.NeedsEnv {
		t.Fatalf("unexpected decision: %+v", dec)
	}
}

func TestClientDelegationWhenNoSamplingOrKeys(t *testing.T) {
	// Ensure no env keys leak into this test.
	t.Setenv("JEV_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")

	hr := New(config.RouterConfig{
		Mode:     "auto",
		Endpoint: "http://127.0.0.1:1",
	}, Options{})
	hr.fallbacks = nil

	dec, err := hr.Route(context.Background(), Request{
		Task:                  "run our integration test suite",
		AllowClientDelegation: true,
		Nodes:                 testFleetNodes(),
	})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if !dec.NeedsHostSelection || dec.Source != "needs-host-selection" {
		t.Fatalf("expected needs-host-selection, got %+v", dec)
	}
	if len(dec.Candidates) != 2 {
		t.Fatalf("expected 2 candidates, got %d", len(dec.Candidates))
	}
}

func TestJevBackendMock(t *testing.T) {
	withMockHTTPHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-jev-key" {
			t.Errorf("missing bearer token: %q", r.Header.Get("Authorization"))
		}
		var req systemOneRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode jev req: %v", err)
		}
		if req.Questions["target_host"].Type != "choice" {
			t.Errorf("expected target_host choice question, got %+v", req.Questions["target_host"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": {
				"target_host": {"choice": "linux-gpu", "confidence": 0.94},
				"needs_sync": {"probability": 0.91},
				"needs_env": {"probability": 0.88}
			}
		}`))
	})

	cfg := config.RouterConfig{
		Mode:     "jev",
		Provider: "jev",
		Endpoint: "http://mock.jev/v1/systemone",
		APIKey:   "test-jev-key",
	}
	hr := New(cfg, Options{})
	dec, err := hr.Route(context.Background(), Request{
		Task:  "run heavy parallel fuzz tests",
		Nodes: testFleetNodes(),
	})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if dec.TargetNode != "linux-gpu" || dec.Source != "jev" || !dec.NeedsSync || !dec.NeedsEnv {
		t.Fatalf("unexpected jev decision: %+v", dec)
	}
}

func TestStrandsDeciderKeylessLocalMock(t *testing.T) {
	withMockHTTPHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/systemone" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "" {
			t.Errorf("expected keyless request for local strands-decider, got auth=%q", r.Header.Get("Authorization"))
		}
		var req systemOneRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode strands req: %v", err)
		}
		if req.Model != "" {
			t.Errorf("expected empty model for strands-decider when unset, got %q", req.Model)
		}
		if len(req.Questions["target_host"].Criteria) != 2 {
			t.Errorf("expected 2 host criteria, got %+v", req.Questions["target_host"].Criteria)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"results": {
				"target_host": {"choice": "linux-gpu", "confidence": 0.42, "probabilities": {"macbook": 0.29, "linux-gpu": 0.71}},
				"needs_sync": {"probability": 0.92},
				"needs_env": {"probability": 0.30}
			}
		}`))
	})

	hr := New(config.RouterConfig{
		Mode:     "strands-decider",
		Endpoint: "http://127.0.0.1:8000",
	}, Options{})
	dec, err := hr.Route(context.Background(), Request{
		Task:  "run background python scraper",
		Nodes: testFleetNodes(),
	})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if dec.TargetNode != "linux-gpu" || dec.Source != "strands-decider" || !dec.NeedsSync || dec.NeedsEnv {
		t.Fatalf("unexpected strands-decider decision: %+v", dec)
	}
}

func TestLayaModernBERTMock(t *testing.T) {
	withMockHTTPHandler(t, func(w http.ResponseWriter, r *http.Request) {
		var req systemOneRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode laya req: %v", err)
		}
		if req.Model != "english" {
			t.Errorf("expected default laya model=english, got %q", req.Model)
		}
		if len(req.Questions["target_host"].Options) != 2 {
			t.Errorf("expected options slice for laya, got %+v", req.Questions["target_host"])
		}
		if req.Questions["needs_sync"].Statement == "" {
			t.Errorf("expected noul statement field for laya")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"target_host": {"choice": "macbook", "confidence": 0.90},
			"needs_sync": {"value": false},
			"needs_env": {"value": false}
		}`))
	})

	hr := New(config.RouterConfig{
		Mode:     "laya",
		Endpoint: "http://127.0.0.1:8000",
	}, Options{})
	dec, err := hr.Route(context.Background(), Request{
		Task:  "compile local swift script",
		Nodes: testFleetNodes(),
	})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if dec.TargetNode != "macbook" || dec.Source != "laya:english" {
		t.Fatalf("unexpected laya decision: %+v", dec)
	}
}

func TestClefFlashCloudflareAndLocalMock(t *testing.T) {
	t.Run("cloudflare workers ai", func(t *testing.T) {
		t.Setenv("CLOUDFLARE_ACCOUNT_ID", "acct123")
		t.Setenv("CLOUDFLARE_API_TOKEN", "cf-tok")

		withMockHTTPHandler(t, func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/accounts/acct123/ai/run/@cf/cloudflare/clef-flash") {
				t.Errorf("unexpected Cloudflare path %q", r.URL.Path)
			}
			if r.Header.Get("Authorization") != "Bearer cf-tok" {
				t.Errorf("missing Cloudflare bearer token")
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"success": true,
				"result": {
					"answers": {
						"target_host": {"choice": "linux-gpu", "confidence": 0.93},
						"needs_sync": {"probability": 0.85},
						"needs_env": {"probability": 0.80}
					}
				}
			}`))
		})

		hr := New(config.RouterConfig{Mode: "clef-flash"}, Options{})
		dec, err := hr.Route(context.Background(), Request{
			Task:  "run heavy python batch job",
			Nodes: testFleetNodes(),
		})
		if err != nil {
			t.Fatalf("Route: %v", err)
		}
		if dec.TargetNode != "linux-gpu" || dec.Source != "clef:clef-flash" || !dec.NeedsSync || !dec.NeedsEnv {
			t.Fatalf("unexpected clef-flash CF decision: %+v", dec)
		}
	})

	t.Run("local systemone", func(t *testing.T) {
		t.Setenv("CLOUDFLARE_ACCOUNT_ID", "")
		t.Setenv("CLOUDFLARE_API_TOKEN", "")

		withMockHTTPHandler(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/systemone" {
				t.Errorf("unexpected local clef path %q", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"answers": {
					"target_host": {"choice": "linux-gpu", "confidence": 0.89},
					"needs_sync": {"probability": 0.77},
					"needs_env": {"probability": 0.65}
				}
			}`))
		})

		hr := New(config.RouterConfig{
			Mode:     "clef-flash",
			Endpoint: "http://127.0.0.1:11434",
		}, Options{})
		dec, err := hr.Route(context.Background(), Request{
			Task:  "run linux batch inference",
			Nodes: testFleetNodes(),
		})
		if err != nil {
			t.Fatalf("Route: %v", err)
		}
		if dec.TargetNode != "linux-gpu" || dec.Source != "clef:clef-flash" {
			t.Fatalf("unexpected local clef-flash decision: %+v", dec)
		}
	})
}

func TestOpenAICompatGemma4Mock(t *testing.T) {
	withMockHTTPHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"choices": [{
				"message": {
					"content": "{\"target_node\":\"macbook\",\"confidence\":0.91,\"reason\":\"local go build is fastest on macbook\",\"needs_sync\":false,\"needs_env\":false}"
				}
			}]
		}`))
	})

	cfg := config.RouterConfig{
		Mode:     "ollama",
		Provider: "ollama",
		Model:    "gemma4",
		Endpoint: "http://mock.ollama/v1",
	}
	hr := New(cfg, Options{})
	dec, err := hr.Route(context.Background(), Request{
		Task:  "compile our go cli tool",
		Nodes: testFleetNodes(),
	})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if dec.TargetNode != "macbook" || dec.Source != "ollama:gemma4" {
		t.Fatalf("unexpected ollama/gemma4 decision: %+v", dec)
	}
}

func TestGeminiFlashMock(t *testing.T) {
	withMockHTTPHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "test-gemini-key" {
			t.Errorf("missing gemini api key header")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates": [{
				"content": {
					"parts": [{
						"text": "{\"target_node\":\"linux-gpu\",\"confidence\":0.95,\"reason\":\"Linux container build\",\"needs_sync\":true,\"needs_env\":true}"
					}]
				}
			}]
		}`))
	})

	cfg := config.RouterConfig{
		Mode:     "gemini",
		Provider: "gemini",
		Model:    "gemini-2.5-flash",
		Endpoint: "http://mock.gemini/v1beta",
		APIKey:   "test-gemini-key",
	}
	hr := New(cfg, Options{})
	dec, err := hr.Route(context.Background(), Request{
		Task:  "compile linux amd64 release binary with cgo",
		Nodes: testFleetNodes(),
	})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if dec.TargetNode != "linux-gpu" || dec.Source != "gemini:gemini-2.5-flash" {
		t.Fatalf("unexpected gemini decision: %+v", dec)
	}
}

func TestAnthropicHaikuMock(t *testing.T) {
	withMockHTTPHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "test-claude-key" {
			t.Errorf("missing anthropic api key header")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"content": [{
				"type": "tool_use",
				"name": "route_host",
				"input": {
					"target_node": "linux-gpu",
					"confidence": 0.92,
					"reason": "best fit for linux python pipeline",
					"needs_sync": true,
					"needs_env": true
				}
			}]
		}`))
	})

	cfg := config.RouterConfig{
		Mode:     "anthropic",
		Provider: "anthropic",
		Model:    "claude-3-5-haiku-latest",
		Endpoint: "http://mock.anthropic/v1/messages",
		APIKey:   "test-claude-key",
	}
	hr := New(cfg, Options{})
	dec, err := hr.Route(context.Background(), Request{
		Task:  "run full python ETL pipeline",
		Nodes: testFleetNodes(),
	})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if dec.TargetNode != "linux-gpu" || dec.Source != "anthropic:claude-3-5-haiku-latest" {
		t.Fatalf("unexpected anthropic decision: %+v", dec)
	}
}

func TestRouterEdgeCasesAndValidation(t *testing.T) {
	t.Run("zero online nodes returns error", func(t *testing.T) {
		hr := New(config.RouterConfig{Mode: "rules"}, Options{})
		nodes := testFleetNodes()
		for i := range nodes {
			nodes[i].Online = false
		}
		if _, err := hr.Route(context.Background(), Request{Command: "ls", Nodes: nodes}); err == nil {
			t.Fatalf("expected error with zero online nodes")
		}
	})

	t.Run("MatchFile custom rule routes to target", func(t *testing.T) {
		hr := New(config.RouterConfig{
			Mode: "rules",
			Rules: []config.RoutingRule{
				{Name: "k8s", MatchFile: "Chart.yaml", TargetHost: "linux-gpu"},
			},
		}, Options{})
		dec, err := hr.Route(context.Background(), Request{
			Task:         "deploy chart",
			ProjectFiles: []string{"helm/Chart.yaml"},
			Nodes:        testFleetNodes(),
		})
		if err != nil || dec.TargetNode != "linux-gpu" || dec.Source != "rules" {
			t.Fatalf("unexpected decision: %+v err=%v", dec, err)
		}
	})

	t.Run("unknown node and low confidence fall back cleanly", func(t *testing.T) {
		hr := New(config.RouterConfig{Mode: "auto", MinConfidence: 0.7}, Options{
			SamplingFunc: func(context.Context, string, string) (string, error) {
				return `{"target_node":"ghost-node","confidence":0.95}`, nil
			},
		})
		hr.fallbacks = nil
		dec, err := hr.Route(context.Background(), Request{
			Task:  "ambiguous task",
			Nodes: testFleetNodes(),
		})
		if err != nil || dec.Source != "fallback-local" || dec.TargetNode != "macbook" {
			t.Fatalf("expected fallback-local on unknown node, got %+v err=%v", dec, err)
		}

		// Low confidence with no local node falls back to fallback-first.
		hrLow := New(config.RouterConfig{Mode: "auto", MinConfidence: 0.8}, Options{
			SamplingFunc: func(context.Context, string, string) (string, error) {
				return `{"target_node":"linux-gpu","confidence":0.4}`, nil
			},
		})
		hrLow.fallbacks = nil
		remoteOnly := testFleetNodes()
		remoteOnly[0].Local = false
		dec2, err := hrLow.Route(context.Background(), Request{
			Task:  "ambiguous task",
			Nodes: remoteOnly,
		})
		if err != nil || dec2.Source != "fallback-first" {
			t.Fatalf("expected fallback-first, got %+v err=%v", dec2, err)
		}
	})

	t.Run("ParseModelDecision handles markdown fences and errors", func(t *testing.T) {
		raw := "```json\n{\"target_node\":\"macbook\",\"confidence\":0.9,\"reason\":\"ok\"}\n```"
		dec, err := ParseModelDecision(raw, "test")
		if err != nil || dec.TargetNode != "macbook" {
			t.Fatalf("ParseModelDecision fenced = %+v, %v", dec, err)
		}
		if _, err := ParseModelDecision("not json", "test"); err == nil {
			t.Fatalf("expected error on invalid JSON")
		}
		if _, err := ParseModelDecision(`{"confidence":0.9}`, "test"); err == nil {
			t.Fatalf("expected error on missing target_node")
		}
	})

	t.Run("isLocalEndpoint rejects lookalike hosts", func(t *testing.T) {
		if !isLocalEndpoint("http://127.0.0.1:8000/v1/systemone") || !isLocalEndpoint("http://localhost:8000") || !isLocalEndpoint("http://[::1]:8000") {
			t.Errorf("expected loopback endpoints to be local")
		}
		if isLocalEndpoint("https://localhost.evil.com/v1/systemone") || isLocalEndpoint("http://mock.example.com/v1/systemone") {
			t.Errorf("expected non-loopback hostnames not to be treated as local")
		}
	})
}
