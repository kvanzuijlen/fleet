package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/fleet"
	"github.com/kvanzuijlen/fleet/internal/release"
	"github.com/kvanzuijlen/fleet/internal/router"
	"github.com/kvanzuijlen/fleet/internal/transport"
)

func TestHandleAPIUpgradeValidationAndManagedSkip(t *testing.T) {
	peerCfg := config.Default()
	peerCfg.NodeName = "docker-peer"
	peerCfg.Daemon.Token = "tok"
	peerSrv := NewServer(peerCfg)
	defer func() { _ = peerSrv.Close() }()
	peerSrv.manifestOverride = func(context.Context) fleet.CapabilityManifest {
		return fleet.CapabilityManifest{
			Name:           "docker-peer",
			OS:             "linux",
			Arch:           "amd64",
			Version:        "v0.1.0",
			ManagedRuntime: "docker",
		}
	}

	hubCfg := config.Default()
	hubCfg.NodeName = "hub"
	hubCfg.Daemon.Token = "tok"
	hubCfg.Daemon.Ingress = true
	hubCfg.Peers = []config.PeerConfig{
		{Name: "docker-peer", Transport: "lan", Address: "http://docker-peer.mock:7420", Token: "tok"},
	}
	hubSrv := NewServer(hubCfg)
	lan := transport.NewLAN()
	lan.SetHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			peerSrv.Handler().ServeHTTP(rec, r)
			return rec.Result(), nil
		}),
	})
	tm := transport.NewManager()
	tm.Register(transport.NewLocal(hubCfg.Daemon.WorkRoot, hubCfg.Tags))
	tm.Register(lan)
	hubSrv.SetTransportManager(tm)
	defer func() { _ = hubSrv.Close() }()

	// Cross-origin POST must be rejected with 403.
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7420/api/upgrade", bytes.NewBufferString(`{"host":"docker-peer"}`))
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin POST /api/upgrade, got %d", rec.Code)
	}

	// Missing host returns 400.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7420/api/upgrade", bytes.NewBufferString(`{}`))
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing host, got %d", rec.Code)
	}

	// Managed Docker peer returns 200 with status="skipped".
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7420/api/upgrade", bytes.NewBufferString(`{"host":"docker-peer"}`))
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for managed peer skip, got %d: %s", rec.Code, rec.Body.String())
	}
	var res PeerUpgradeResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if res.Status != "skipped" {
		t.Fatalf("expected status=skipped for managed docker peer, got %+v", res)
	}
}

func TestDashboardEmbeddedAssets(t *testing.T) {
	cfg := config.Default()
	cfg.NodeName = "hub"
	cfg.Daemon.Token = "tok"
	cfg.Daemon.Ingress = true
	srv := NewServer(cfg)
	defer func() { _ = srv.Close() }()

	checks := []struct {
		path        string
		contentType string
		contains    string
	}{
		{"/", "text/html", "./ui/style.css"},
		{"/ui/style.css", "text/css", ".top-app-bar"},
		{"/ui/app.js", "application/javascript", "setHubOffline"},
		{"/ui/logo.svg", "image/svg+xml", "#EC4899"},
	}
	for _, tc := range checks {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7420"+tc.path, nil)
		req.RemoteAddr = "127.0.0.1:54321"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: expected 200, got %d", tc.path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, tc.contentType) {
			t.Fatalf("GET %s: Content-Type = %q, want %q", tc.path, ct, tc.contentType)
		}
		if !strings.Contains(rec.Body.String(), tc.contains) {
			t.Fatalf("GET %s: expected body to contain %q", tc.path, tc.contains)
		}
	}
}

func TestSetupPeersMergeHotReloadsDashboard(t *testing.T) {
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.json")
	cfg := config.Default()
	cfg.NodeName = "hassio"
	cfg.Daemon.Token = "tok"
	cfg.Daemon.Ingress = true
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(cfg)
	srv.SetConfigPath(cfgPath)
	tm := transport.NewManager()
	tm.Register(transport.NewLocal(cfg.Daemon.WorkRoot, cfg.Tags))
	lan := transport.NewLAN()
	lan.SetHTTPClient(&http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
		}),
	})
	tm.Register(lan)
	srv.SetTransportManager(tm)
	defer func() { _ = srv.Close() }()

	// Merge a new peer via POST /v1/setup/peers/merge (no daemon restart).
	mergeBody := `{"peers":[{"name":"pi","transport":"lan","address":"http://192.168.178.3:7420","tags":["linux","pi"]}]}`
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7420/v1/setup/peers/merge", bytes.NewBufferString(mergeBody))
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/setup/peers/merge: got %d: %s", rec.Code, rec.Body.String())
	}

	// GET /api/status must immediately include the newly merged peer without restart.
	stReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7420/api/status", nil)
	stReq.RemoteAddr = "127.0.0.1:54321"
	stRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(stRec, stReq)
	if stRec.Code != http.StatusOK {
		t.Fatalf("GET /api/status: got %d: %s", stRec.Code, stRec.Body.String())
	}
	var st dashboardStatus
	if err := json.Unmarshal(stRec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode /api/status: %v", err)
	}
	foundPi := false
	for _, d := range st.Devices {
		if d.Name == "pi" {
			foundPi = true
		}
	}
	if !foundPi {
		t.Fatalf("expected /api/status to include hot-reloaded peer 'pi', got devices: %+v", st.Devices)
	}
}

func TestDashboardStatusIncludesLatestReleaseAndLocalManagedSkip(t *testing.T) {
	cfg := config.Default()
	cfg.NodeName = "hassio"
	cfg.Daemon.Token = "tok"
	cfg.Daemon.Ingress = true
	cfg.Daemon.DisableSelfUpgrade = true

	srv := NewServer(cfg)
	defer func() { _ = srv.Close() }()

	// Inject a mock GitHub Releases client returning v0.2.0.
	rc := &release.Client{
		Repo:           "kvanzuijlen/fleet",
		APIBaseURL:     "http://api.mock",
		CacheDir:       t.TempDir(),
		CurrentVersion: "v0.1.0",
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_, _ = rec.WriteString(`{"tag_name":"v0.2.0","html_url":"https://github.com/kvanzuijlen/fleet/releases/tag/v0.2.0"}`)
				return rec.Result(), nil
			}),
		},
	}
	srv.releaseClientOverride = rc

	stReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7420/api/status", nil)
	stReq.RemoteAddr = "127.0.0.1:54321"
	stRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(stRec, stReq)
	if stRec.Code != http.StatusOK {
		t.Fatalf("GET /api/status: got %d: %s", stRec.Code, stRec.Body.String())
	}
	var st dashboardStatus
	if err := json.Unmarshal(stRec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode /api/status: %v", err)
	}
	if st.LatestVersion != "v0.2.0" || st.ReleaseURL != "https://github.com/kvanzuijlen/fleet/releases/tag/v0.2.0" {
		t.Fatalf("expected latest release v0.2.0 in /api/status, got %+v", st)
	}

	// Managed local host returns status=skipped on POST /api/upgrade.
	upReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7420/api/upgrade", bytes.NewBufferString(`{"host":"hassio"}`))
	upReq.RemoteAddr = "127.0.0.1:54321"
	upReq.Header.Set("Content-Type", "application/json")
	upRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusOK {
		t.Fatalf("POST /api/upgrade for managed local host: got %d: %s", upRec.Code, upRec.Body.String())
	}
	var upRes PeerUpgradeResult
	if err := json.Unmarshal(upRec.Body.Bytes(), &upRes); err != nil {
		t.Fatalf("decode /api/upgrade: %v", err)
	}
	if upRes.Status != "skipped" {
		t.Fatalf("expected managed local host upgrade to skip, got %+v", upRes)
	}
}

type blockingProbeTransport struct {
	name string
}

func (b *blockingProbeTransport) Name() string { return b.name }
func (b *blockingProbeTransport) Probe(ctx context.Context, _ fleet.Node) (fleet.CapabilityManifest, error) {
	<-ctx.Done()
	return fleet.CapabilityManifest{}, ctx.Err()
}
func (b *blockingProbeTransport) Exec(context.Context, fleet.Node, fleet.ExecRequest) (fleet.ExecResult, error) {
	return fleet.ExecResult{}, nil
}
func (b *blockingProbeTransport) EnsureEnv(context.Context, fleet.Node, string) (fleet.EnvEnsureResult, error) {
	return fleet.EnvEnsureResult{}, nil
}
func (b *blockingProbeTransport) GetSyncManifest(context.Context, fleet.Node, string) (fleet.SyncManifest, error) {
	return fleet.SyncManifest{}, nil
}
func (b *blockingProbeTransport) PushArchive(context.Context, fleet.Node, string, []byte, []string) error {
	return nil
}
func (b *blockingProbeTransport) PullArchive(context.Context, fleet.Node, string, []string) ([]byte, error) {
	return nil, nil
}

func TestRefreshWithOptionsBoundsSleepingPeerProbe(t *testing.T) {
	cfg := config.Default()
	cfg.NodeName = "hassio"
	cfg.Peers = []config.PeerConfig{
		{
			Name:              "byk-mac",
			Transport:         "lan",
			Address:           "http://192.0.2.1:7420",
			FallbackTransport: "tsnet",
			FallbackAddress:   "http://byk-mac-fleet:7420",
			OSHint:            "darwin",
			ArchHint:          "arm64",
		},
	}
	tm := transport.NewManager()
	tm.Register(transport.NewLocal(cfg.Daemon.WorkRoot, cfg.Tags))
	tm.Register(&blockingProbeTransport{name: "lan"})
	tm.Register(&blockingProbeTransport{name: "tsnet"})

	orch := NewOrchestratorWithManager(cfg, tm, router.Options{})
	start := time.Now()
	nodes := orch.RefreshWithOptions(context.Background(), RefreshOptions{
		PrimaryTimeout:  80 * time.Millisecond,
		FallbackTimeout: 100 * time.Millisecond,
		SkipTSNetRetry:  true,
	})
	elapsed := time.Since(start)
	if elapsed > 1*time.Second {
		t.Fatalf("RefreshWithOptions took too long for sleeping peer: %v", elapsed)
	}
	var foundMac, foundHub bool
	for _, n := range nodes {
		if n.Name == "byk-mac" {
			foundMac = true
			if n.Online {
				t.Fatalf("expected sleeping peer byk-mac to be offline")
			}
			if n.Manifest.OS != "darwin" || n.Manifest.Arch != "arm64" {
				t.Fatalf("expected offline peer hints preserved, got %+v", n.Manifest)
			}
		}
		if n.Name == "hassio" && n.Online {
			foundHub = true
		}
	}
	if !foundMac || !foundHub {
		t.Fatalf("unexpected nodes: %+v", nodes)
	}
}
