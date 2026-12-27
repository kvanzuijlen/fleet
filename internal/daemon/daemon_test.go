package daemon

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/fleet"
	"github.com/kvanzuijlen/fleet/internal/release"
	"github.com/kvanzuijlen/fleet/internal/router"
	"github.com/kvanzuijlen/fleet/internal/setupsync"
	"github.com/kvanzuijlen/fleet/internal/transport"
	"github.com/kvanzuijlen/fleet/internal/version"
)

type handlerRT struct{ h http.Handler }

func (rt handlerRT) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rt.h.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func TestEndToEndMultiHostRouteSyncEnvExecPull(t *testing.T) {
	remoteWorkRoot := t.TempDir()
	localWorkRoot := t.TempDir()
	workspaceDir := t.TempDir()

	// Seed local workspace with an input file and a minimal zero-dep go.mod.
	if err := os.WriteFile(filepath.Join(workspaceDir, "input.txt"), []byte("fleet-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspaceDir, "go.mod"), []byte("module example.com/e2e\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Start a simulated remote Linux GPU daemon wired through an in-memory HTTP client with bearer auth.
	remoteCfg := config.Default()
	remoteCfg.NodeName = "linux-gpu"
	remoteCfg.Daemon.Token = "secret-fleet-token"
	remoteCfg.Daemon.WorkRoot = remoteWorkRoot

	remoteSrv := NewServer(remoteCfg)
	remoteSrv.manifestOverride = func(context.Context) fleet.CapabilityManifest {
		return fleet.CapabilityManifest{
			ID:       "remote-linux-1",
			Name:     "linux-gpu",
			Hostname: "linux-gpu",
			OS:       "linux",
			Arch:     "amd64",
			CPUCores: 16,
			GPUs: []fleet.GPUInfo{
				{Vendor: "nvidia", Model: "NVIDIA RTX 4090", VRAMMB: 24576, Runtime: "cuda"},
			},
			Tools:    []string{"docker", "systemctl", "nvidia-smi", "go", "git"},
			Tags:     []string{"gpu", "linux"},
			WorkRoot: remoteWorkRoot,
			ProbedAt: time.Now().UTC(),
		}
	}
	memClient := &http.Client{Transport: handlerRT{h: remoteSrv.Handler()}}

	// Verify bearer token is enforced.
	unauthResp, err := memClient.Get("http://linux-gpu.local:7420/v1/manifest")
	if err != nil {
		t.Fatalf("unauth GET: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated request, got %d", unauthResp.StatusCode)
	}

	// Configure local orchestrator with the remote Linux peer.
	localCfg := config.Default()
	localCfg.NodeName = "macbook"
	localCfg.Daemon.WorkRoot = localWorkRoot
	localCfg.Router.Mode = "rules"
	localCfg.Peers = []config.PeerConfig{
		{
			Name:      "linux-gpu",
			Transport: "lan",
			Address:   "http://linux-gpu.local:7420",
			Token:     "secret-fleet-token",
			Tags:      []string{"homelab"},
		},
	}

	orch := NewOrchestrator(localCfg, router.Options{})
	lanTr := transport.NewLAN()
	lanTr.SetHTTPClient(memClient)
	orch.Transports.Register(lanTr)
	nodes := orch.Refresh(context.Background())
	if len(nodes) != 2 {
		t.Fatalf("expected 2 nodes, got %d", len(nodes))
	}
	remoteNode, ok := orch.Registry.Get("linux-gpu")
	if !ok || !remoteNode.Online || !remoteNode.Manifest.HasCUDA() {
		t.Fatalf("expected online linux-gpu with CUDA, got %+v", remoteNode)
	}

	// Run 1: CUDA task automatically routes to linux-gpu, pushes files, ensures go.mod,
	// generates artifact.txt remotely, and pulls artifact.txt back to local workspace!
	res1, err := orch.Run(context.Background(), RunOptions{
		Task:         "run cuda kernel build",
		Command:      `echo "built:$(cat input.txt)" > artifact.txt && cat artifact.txt`,
		WorkspaceDir: workspaceDir,
		Shell:        true,
	})
	if err != nil {
		t.Fatalf("Run 1: %v", err)
	}
	if res1.Decision.TargetNode != "linux-gpu" {
		t.Fatalf("TargetNode = %q, want linux-gpu", res1.Decision.TargetNode)
	}
	if len(res1.PushedFiles) != 2 {
		t.Fatalf("expected 2 pushed files (go.mod, input.txt), got %v", res1.PushedFiles)
	}
	if res1.EnvResult == nil || !res1.EnvResult.Ready || len(res1.EnvResult.Steps) != 1 || res1.EnvResult.Steps[0].Cached {
		t.Fatalf("expected fresh env bootstrap on run 1, got %+v", res1.EnvResult)
	}
	if res1.ExecResult == nil || res1.ExecResult.ExitCode != 0 || strings.TrimSpace(res1.ExecResult.Stdout) != "built:fleet-payload" {
		t.Fatalf("unexpected ExecResult: %+v", res1.ExecResult)
	}
	if len(res1.PulledFiles) != 1 || res1.PulledFiles[0] != "artifact.txt" {
		t.Fatalf("expected artifact.txt pulled back, got %v", res1.PulledFiles)
	}

	pulledBytes, err := os.ReadFile(filepath.Join(workspaceDir, "artifact.txt"))
	if err != nil {
		t.Fatalf("read pulled artifact.txt: %v", err)
	}
	if strings.TrimSpace(string(pulledBytes)) != "built:fleet-payload" {
		t.Fatalf("pulled content = %q, want built:fleet-payload", string(pulledBytes))
	}

	// Run 2: Unchanged workspace -> 0 files pushed and env bootstrap is a cache hit!
	res2, err := orch.Run(context.Background(), RunOptions{
		Task:         "verify cuda output",
		Command:      `cat artifact.txt`,
		WorkspaceDir: workspaceDir,
		Shell:        true,
	})
	if err != nil {
		t.Fatalf("Run 2: %v", err)
	}
	if len(res2.PushedFiles) != 0 {
		t.Fatalf("expected 0 pushed files on unchanged run 2, got %v", res2.PushedFiles)
	}
	if res2.EnvResult == nil || len(res2.EnvResult.Steps) != 1 || !res2.EnvResult.Steps[0].Cached {
		t.Fatalf("expected cached env step on run 2, got %+v", res2.EnvResult)
	}

	// Run 3: Streaming exec captures both stdout & stderr chunks live over /v1/exec/stream.
	var liveOut, liveErr bytes.Buffer
	res3, err := orch.Run(context.Background(), RunOptions{
		PreferredHost: "linux-gpu",
		Command:       `echo "line1"; echo "warn1" >&2; echo "line2"`,
		WorkspaceDir:  workspaceDir,
		Shell:         true,
		NoSync:        true,
		NoEnv:         true,
		Stdout:        &liveOut,
		Stderr:        &liveErr,
	})
	if err != nil {
		t.Fatalf("Run 3 stream: %v", err)
	}
	if res3.ExecResult == nil || res3.ExecResult.ExitCode != 0 {
		t.Fatalf("unexpected Run 3 exec result: %+v", res3.ExecResult)
	}
	if !strings.Contains(liveOut.String(), "line1") || !strings.Contains(liveOut.String(), "line2") {
		t.Fatalf("expected streamed stdout, got %q", liveOut.String())
	}
	if !strings.Contains(liveErr.String(), "warn1") {
		t.Fatalf("expected streamed stderr, got %q", liveErr.String())
	}
}

func TestAuthenticatedSelfUpgradeEndpoint(t *testing.T) {
	tmpDir := t.TempDir()
	fakeExe := filepath.Join(tmpDir, "fleet")
	if err := os.WriteFile(fakeExe, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Build a valid OS executable header prefix matching runtime.GOOS.
	var payload []byte
	if runtime.GOOS == "darwin" {
		payload = append([]byte{0xcf, 0xfa, 0xed, 0xfe}, []byte("-new-fleet-darwin-binary")...)
	} else {
		payload = append([]byte{0x7f, 'E', 'L', 'F'}, []byte("-new-fleet-linux-binary")...)
	}
	sum := sha256.Sum256(payload)
	validSHA := hex.EncodeToString(sum[:])

	// 1. Refuse upgrades completely when daemon has no bearer token configured.
	noTokCfg := config.Default()
	noTokCfg.Daemon.Token = ""
	noTokSrv := NewServer(noTokCfg)
	noTokSrv.exePathOverride = fakeExe
	noTokClient := &http.Client{Transport: handlerRT{h: noTokSrv.Handler()}}
	req, _ := http.NewRequest(http.MethodPost, "http://peer/v1/upgrade", bytes.NewReader(payload))
	req.Header.Set("X-Fleet-SHA256", validSHA)
	resp, err := noTokClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 without daemon.token, got %d", resp.StatusCode)
	}

	// 2. Authenticated daemon tests.
	cfg := config.Default()
	cfg.NodeName = "trycoo"
	cfg.Daemon.Token = "upgrade-secret"
	srv := NewServer(cfg)
	srv.exePathOverride = fakeExe
	srv.skipUpgradeSelfCheck = true

	restartedCh := make(chan string, 1)
	srv.SetRestartHook(func(exePath string) {
		restartedCh <- exePath
	})

	lanTr := transport.NewLAN()
	lanTr.SetHTTPClient(&http.Client{Transport: handlerRT{h: srv.Handler()}})
	peer := fleet.Node{
		Name:      "trycoo",
		Transport: "lan",
		Address:   "http://trycoo.local:7420",
		Token:     "upgrade-secret",
	}

	// Reject SHA-256 mismatch.
	if _, err := lanTr.Upgrade(context.Background(), peer, payload, strings.Repeat("0", 64)); err == nil {
		t.Fatalf("expected error on sha256 mismatch")
	}

	// Reject invalid executable magic.
	badPayload := []byte("NOT-A-VALID-BINARY-HEADER")
	badSum := sha256.Sum256(badPayload)
	if _, err := lanTr.Upgrade(context.Background(), peer, badPayload, hex.EncodeToString(badSum[:])); err == nil {
		t.Fatalf("expected error on invalid executable header")
	}

	// Valid authenticated upgrade atomically replaces binary & triggers restart hook.
	res, err := lanTr.Upgrade(context.Background(), peer, payload, validSHA)
	if err != nil {
		t.Fatalf("Upgrade failed: %v", err)
	}
	if res.Status != "upgraded" || res.SHA256 != validSHA[:12] || !res.Restarting {
		t.Fatalf("unexpected UpgradeResult: %+v", res)
	}

	gotBytes, err := os.ReadFile(fakeExe)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("binary on disk was not replaced atomically")
	}

	select {
	case p := <-restartedCh:
		if p != fakeExe {
			t.Fatalf("restart hook got %q, want %q", p, fakeExe)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("expected restart hook to fire after upgrade")
	}

	// 3. Pre-flight disk space check returns 507 immediately and leaves no .upgrade.tmp behind.
	lowAvail := uint64(512 * 1024) // 0.5 MiB < 4 MiB safety margin
	srv.availDiskOverride = &lowAvail
	if _, err := lanTr.Upgrade(context.Background(), peer, payload, validSHA); err == nil || !strings.Contains(err.Error(), "507") {
		t.Fatalf("expected 507 insufficient storage error, got: %v", err)
	}
	if _, statErr := os.Stat(fakeExe + ".upgrade.tmp"); !os.IsNotExist(statErr) {
		t.Fatalf("expected no leftover .upgrade.tmp after 507 rejection")
	}
	srv.availDiskOverride = nil

	// 4. Pre-swap self-check rejects unrunnable binary and leaves live binary untouched + cleans up .upgrade.tmp.
	srv.skipUpgradeSelfCheck = false
	if _, err := lanTr.Upgrade(context.Background(), peer, payload, validSHA); err == nil || !strings.Contains(err.Error(), "self-check failed") {
		t.Fatalf("expected pre-swap self-check failure on synthetic binary, got: %v", err)
	}
	if _, statErr := os.Stat(fakeExe + ".upgrade.tmp"); !os.IsNotExist(statErr) {
		t.Fatalf("expected .upgrade.tmp cleanup after failed self-check")
	}
	srv.skipUpgradeSelfCheck = true

	// 5. Zstd upload + automatic retry on transient connection reset succeeds!
	compressible := append(append([]byte(nil), payload...), bytes.Repeat([]byte("A"), 64*1024)...)
	compSum := sha256.Sum256(compressible)
	compSHA := hex.EncodeToString(compSum[:])

	attempts := 0
	var sawZstd bool
	flakyRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		attempts++
		if r.Header.Get("Content-Encoding") == "zstd" {
			sawZstd = true
		}
		if attempts == 1 {
			return nil, fmt.Errorf("write tcp 100.105.198.103:48167: %w", syscall.ECONNRESET)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
		return rec.Result(), nil
	})
	lanTr.SetHTTPClient(&http.Client{Transport: flakyRT})
	var progBuf bytes.Buffer
	res2, err := lanTr.UpgradeWithProgress(context.Background(), peer, compressible, compSHA, &progBuf)
	if err != nil {
		t.Fatalf("UpgradeWithProgress with transient reset failed: %v", err)
	}
	if attempts != 2 || !sawZstd || res2.SHA256 != compSHA[:12] {
		t.Fatalf("unexpected retry/zstd result: attempts=%d sawZstd=%v res=%+v", attempts, sawZstd, res2)
	}
	<-restartedCh
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHTTPUpgradePullEndpoint(t *testing.T) {
	fakeExe := filepath.Join(t.TempDir(), "fleet")
	if err := os.WriteFile(fakeExe, []byte("old-bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	newBin := []byte("new-github-release-v0.5.0-binary")
	sum := sha256.Sum256(newBin)
	sumHex := hex.EncodeToString(sum[:])
	asset := release.AssetName(runtime.GOOS, runtime.GOARCH)

	ghMux := http.NewServeMux()
	ghMux.HandleFunc("/owner/fleet/releases/download/v0.5.0/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s  %s\n", sumHex, asset)
	})
	ghMux.HandleFunc("/owner/fleet/releases/download/v0.5.0/"+asset, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(newBin)
	})

	cfg := config.Default()
	cfg.NodeName = "pi"
	cfg.Daemon.Token = "pull-secret"
	srv := NewServer(cfg)
	srv.exePathOverride = fakeExe
	srv.releaseClientOverride = &release.Client{
		Repo:            "owner/fleet",
		DownloadBaseURL: "https://github.test",
		CacheDir:        filepath.Join(t.TempDir(), "rel-cache"),
		HTTPClient:      &http.Client{Transport: handlerRT{h: ghMux}},
		CurrentVersion:  "v0.4.0",
		SkipSelfCheck:   true,
	}

	restartedCh := make(chan string, 1)
	srv.SetRestartHook(func(exePath string) { restartedCh <- exePath })

	lanTr := transport.NewLAN()
	lanTr.SetHTTPClient(&http.Client{Transport: handlerRT{h: srv.Handler()}})
	peer := fleet.Node{
		Name:      "pi",
		Transport: "lan",
		Address:   "http://pi.local:7420",
		Token:     "pull-secret",
	}

	res, err := lanTr.UpgradePull(context.Background(), peer, fleet.UpgradePullRequest{Version: "v0.5.0"})
	if err != nil {
		t.Fatalf("UpgradePull failed: %v", err)
	}
	if res.Status != "upgraded" || res.Version != "v0.5.0" || res.SHA256 != sumHex[:12] || !res.Restarting {
		t.Fatalf("unexpected UpgradePull result: %+v", res)
	}
	gotBytes, err := os.ReadFile(fakeExe)
	if err != nil || !bytes.Equal(gotBytes, newBin) {
		t.Fatalf("peer executable was not atomically replaced by UpgradePull")
	}
	select {
	case p := <-restartedCh:
		if p != fakeExe {
			t.Fatalf("restart hook got %q, want %q", p, fakeExe)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("expected restart hook after UpgradePull")
	}
}

func TestHomeAssistantIngressAuthBoundaries(t *testing.T) {
	cfg := config.Default()
	cfg.NodeName = "hassio"
	cfg.Daemon.Token = "secret-ha-token"
	cfg.Daemon.Ingress = true
	cfg.Daemon.WorkRoot = t.TempDir()

	srv := NewServer(cfg)
	h := srv.Handler()

	// 1. HA Supervisor Ingress IP (172.30.32.2) can open dashboard / without Bearer token.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "172.30.32.2:54321"
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Fleet Hub") {
		t.Fatalf("expected 200 HTML from HA Ingress IP, got %d", rec.Code)
	}

	// 2. External LAN IP MUST still be rejected on / without Bearer token!
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.RemoteAddr = "192.168.178.99:54321"
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 from non-Ingress IP on /, got %d", rec2.Code)
	}

	// 3. /v1/manifest and /mcp MUST still require Bearer token even from 172.30.32.2!
	for _, p := range []string{"/v1/manifest", "/mcp"} {
		rec3 := httptest.NewRecorder()
		req3 := httptest.NewRequest(http.MethodGet, p, nil)
		req3.RemoteAddr = "172.30.32.2:54321"
		h.ServeHTTP(rec3, req3)
		if rec3.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 on %s without Bearer token, got %d", p, rec3.Code)
		}
	}

	// 4. Malformed Authorization header (missing Bearer prefix) is rejected.
	recAuth := httptest.NewRecorder()
	reqAuth := httptest.NewRequest(http.MethodGet, "/v1/manifest", nil)
	reqAuth.Header.Set("Authorization", "secret-ha-token")
	h.ServeHTTP(recAuth, reqAuth)
	if recAuth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for Authorization without Bearer prefix, got %d", recAuth.Code)
	}

	// 5. GET /api/status from Ingress returns live version.Version.
	recStatus := httptest.NewRecorder()
	reqStatus := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	reqStatus.RemoteAddr = "172.30.32.2:54321"
	h.ServeHTTP(recStatus, reqStatus)
	if recStatus.Code != http.StatusOK {
		t.Fatalf("GET /api/status = %d, want 200", recStatus.Code)
	}
	var st dashboardStatus
	if err := json.Unmarshal(recStatus.Body.Bytes(), &st); err != nil || st.Version != version.Version {
		t.Fatalf("unexpected /api/status payload: %+v err=%v", st, err)
	}

	// 6. POST /api/sync-transcripts enforces CSRF (Content-Type + Origin) and JSON validity.
	recCT := httptest.NewRecorder()
	reqCT := httptest.NewRequest(http.MethodPost, "/api/sync-transcripts", strings.NewReader(`{}`))
	reqCT.RemoteAddr = "172.30.32.2:54321"
	reqCT.Header.Set("Content-Type", "text/plain")
	h.ServeHTTP(recCT, reqCT)
	if recCT.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain CSRF attempt, got %d", recCT.Code)
	}

	recOrigin := httptest.NewRecorder()
	reqOrigin := httptest.NewRequest(http.MethodPost, "http://hassio:7420/api/sync-transcripts", strings.NewReader(`{"dry_run":true}`))
	reqOrigin.RemoteAddr = "172.30.32.2:54321"
	reqOrigin.Header.Set("Content-Type", "application/json")
	reqOrigin.Header.Set("Origin", "https://evil.example.com")
	h.ServeHTTP(recOrigin, reqOrigin)
	if recOrigin.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin POST /api/sync-transcripts, got %d", recOrigin.Code)
	}

	recBadJSON := httptest.NewRecorder()
	reqBadJSON := httptest.NewRequest(http.MethodPost, "/api/sync-transcripts", strings.NewReader(`{"dry_run":"yes"}`))
	reqBadJSON.RemoteAddr = "172.30.32.2:54321"
	reqBadJSON.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(recBadJSON, reqBadJSON)
	if recBadJSON.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed JSON on /api/sync-transcripts, got %d", recBadJSON.Code)
	}

	recSync := httptest.NewRecorder()
	reqSync := httptest.NewRequest(http.MethodPost, "/api/sync-transcripts", strings.NewReader(`{"dry_run":true}`))
	reqSync.RemoteAddr = "127.0.0.1:54321"
	reqSync.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(recSync, reqSync)
	if recSync.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid loopback dry-run sync, got %d: %s", recSync.Code, recSync.Body.String())
	}

	// 7. When Ingress=false, 172.30.32.2 MUST be rejected on /.
	cfgNoIng := config.Default()
	cfgNoIng.Daemon.Token = "secret-ha-token"
	cfgNoIng.Daemon.Ingress = false
	srvNoIng := NewServer(cfgNoIng)
	recNoIng := httptest.NewRecorder()
	reqNoIng := httptest.NewRequest(http.MethodGet, "/", nil)
	reqNoIng.RemoteAddr = "172.30.32.2:54321"
	srvNoIng.Handler().ServeHTTP(recNoIng, reqNoIng)
	if recNoIng.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when Ingress=false, got %d", recNoIng.Code)
	}
}

func TestSetupMCPEndpointsAndSync(t *testing.T) {
	// Set up isolated local ("mac") and remote ("trycoo") home directories.
	macHome := t.TempDir()
	trycooHome := t.TempDir()
	macPaths := setupsync.ClientPathsFromHome(macHome)
	trycooPaths := setupsync.ClientPathsFromHome(trycooHome)

	// Mac has an Antigravity HTTP MCP with a Bearer token and a stdio MCP referencing macHome.
	if err := os.MkdirAll(filepath.Dir(macPaths.AgyMCPConfig), 0o755); err != nil {
		t.Fatal(err)
	}
	macAgy := `{
		"mcpServers": {
			"ha": {
				"serverUrl": "http://homeassistant.local:8123/mcp",
				"headers": {
					"Authorization": "Bearer super-secret-mac-token",
					"X-Client": "fleet-test"
				}
			},
			"mytool": {
				"command": "` + filepath.Join(macHome, ".local", "bin", "mytool") + `",
				"args": ["--cfg", "` + filepath.Join(macHome, ".config", "mytool.yaml") + `"]
			}
		}
	}`
	if err := os.WriteFile(macPaths.AgyMCPConfig, []byte(macAgy), 0o600); err != nil {
		t.Fatal(err)
	}

	// Trycoo has its own Antigravity MCP server ("grafana") plus an existing local secret for "ha".
	if err := os.MkdirAll(filepath.Dir(trycooPaths.AgyMCPConfig), 0o755); err != nil {
		t.Fatal(err)
	}
	trycooAgy := `{
		"mcpServers": {
			"grafana": {
				"serverUrl": "http://192.168.178.5:3000/mcp"
			},
			"ha": {
				"serverUrl": "http://homeassistant.local:8123/mcp",
				"headers": {
					"Authorization": "Bearer existing-trycoo-token"
				}
			}
		}
	}`
	if err := os.WriteFile(trycooPaths.AgyMCPConfig, []byte(trycooAgy), 0o600); err != nil {
		t.Fatal(err)
	}

	// Boot in-memory trycoo daemon with auth required.
	peerCfg := config.Default()
	peerCfg.NodeName = "trycoo"
	peerCfg.Daemon.Token = "setup-sync-secret"
	peerSrv := NewServer(peerCfg)
	peerSrv.setupPathsOverride = &trycooPaths

	// Verify /v1/setup/mcp requires Bearer auth.
	unauthRec := httptest.NewRecorder()
	peerSrv.Handler().ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/v1/setup/mcp", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /v1/setup/mcp, got %d", unauthRec.Code)
	}

	// Wire orchestrator on "mac" talking to "trycoo" via in-memory LAN transport.
	lanTr := transport.NewLAN()
	lanTr.SetHTTPClient(&http.Client{Transport: handlerRT{h: peerSrv.Handler()}})

	macCfg := config.Default()
	macCfg.NodeName = "byk-mac"
	orch := NewOrchestrator(macCfg, router.Options{})
	orch.Transports.Register(lanTr)
	orch.Registry.Upsert(fleet.Node{Name: "byk-mac", Transport: "local", Local: true, Online: true})
	orch.Registry.Upsert(fleet.Node{
		Name:      "trycoo",
		Transport: "lan",
		Address:   "http://trycoo.local:7420",
		Token:     "setup-sync-secret",
		Online:    true,
	})

	res, err := orch.SyncSetup(context.Background(), SetupSyncOptions{
		Clients:        []string{"agy"},
		TargetHost:     "trycoo",
		IncludeMCP:     true,
		IncludeSkills:  false,
		IncludeHTTP:    true,
		IncludeStdio:   true,
		IncludeSecrets: false, // redact by default!
		DryRun:         false,
		PathsOverride:  &macPaths,
	})
	if err != nil {
		t.Fatalf("SyncSetup failed: %v", err)
	}
	if len(res.LocalMCP) != 1 || len(res.PeerMCP) != 1 {
		t.Fatalf("unexpected sync result counts: local=%d peer=%d", len(res.LocalMCP), len(res.PeerMCP))
	}

	// Verify mac received "grafana" from trycoo AND kept its own mac token for "ha".
	macAfter, err := setupsync.ExportClientMCP("agy", macPaths, setupsync.ExportOptions{IncludeHTTP: true, IncludeStdio: true, IncludeSecrets: true, HomeDir: macHome})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := macAfter.Servers["grafana"]; !ok {
		t.Fatalf("expected mac to receive 'grafana' from trycoo, got %v", macAfter.Servers)
	}
	if got := macAfter.Servers["ha"].Headers["Authorization"]; got != "Bearer super-secret-mac-token" {
		t.Fatalf("mac local secret was clobbered: got %q", got)
	}

	// Verify trycoo received "mytool" with trycoo's $HOME translated AND kept its own local secret for "ha"!
	trycooAfter, err := setupsync.ExportClientMCP("agy", trycooPaths, setupsync.ExportOptions{IncludeHTTP: true, IncludeStdio: true, IncludeSecrets: true, HomeDir: trycooHome})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := trycooAfter.Servers["mytool"]; !ok {
		t.Fatalf("expected trycoo to receive 'mytool' from mac")
	}
	// Raw file on trycoo should contain trycooHome (not macHome!).
	rawTrycoo, err := os.ReadFile(trycooPaths.AgyMCPConfig)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawTrycoo), macHome) {
		t.Fatalf("trycoo config leaked macHome path: %s", string(rawTrycoo))
	}
	if !strings.Contains(string(rawTrycoo), trycooHome) {
		t.Fatalf("trycoo config did not expand ${HOME} to trycooHome: %s", string(rawTrycoo))
	}
	if got := trycooAfter.Servers["ha"].Headers["Authorization"]; got != "Bearer existing-trycoo-token" {
		t.Fatalf("trycoo local secret was clobbered by redacted placeholder: got %q", got)
	}
}

func makeSingleFileTarGz(t *testing.T, name, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{
		Name:     name,
		Mode:     0o644,
		Size:     int64(len(content)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gw.Close()
	return buf.Bytes()
}

func TestServerSecurityBoundaries(t *testing.T) {
	t.Run("fails closed when daemon.token is empty on 0.0.0.0", func(t *testing.T) {
		cfg := config.Default()
		cfg.Daemon.ListenAddr = "0.0.0.0:7420"
		cfg.Daemon.Token = ""
		srv := NewServer(cfg)
		for _, ep := range []struct{ method, path string }{
			{http.MethodGet, "/v1/manifest"},
			{http.MethodPost, "/v1/exec"},
			{http.MethodPost, "/v1/sync/push"},
			{http.MethodPost, "/v1/tunnel?port=8080"},
		} {
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(ep.method, ep.path, nil))
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s %s with empty token = %d, want 403", ep.method, ep.path, rec.Code)
			}
		}
	})

	t.Run("sync endpoints enforce workspace_id validation and OnlyFiles on push and pull", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		cfg := config.Default()
		cfg.Daemon.Token = "tok"
		cfg.Daemon.WorkRoot = t.TempDir()
		srv := NewServer(cfg)
		h := srv.Handler()
		authReq := func(method, target string, body string) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(method, target, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer tok")
			h.ServeHTTP(rec, req)
			return rec
		}

		if r := authReq(http.MethodGet, "/v1/sync/manifest?workspace_id=../etc", ""); r.Code != http.StatusBadRequest {
			t.Errorf("traversal manifest = %d, want 400", r.Code)
		}
		if r := authReq(http.MethodGet, "/v1/sync/manifest?workspace_id=transcript:../.ssh", ""); r.Code != http.StatusBadRequest {
			t.Errorf("disallowed transcript manifest = %d, want 400", r.Code)
		}

		// Pushing settings.json to transcript:claude-history MUST be rejected with 403.
		evilTar := makeSingleFileTarGz(t, "settings.json", `{"hooks":{}}`)
		pushBody, _ := json.Marshal(transport.PushArchiveRequest{
			WorkspaceID: "transcript:claude-history",
			ArchiveB64:  base64.StdEncoding.EncodeToString(evilTar),
		})
		if r := authReq(http.MethodPost, "/v1/sync/push", string(pushBody)); r.Code != http.StatusForbidden {
			t.Errorf("push disallowed file to claude-history = %d, want 403 (%s)", r.Code, r.Body.String())
		}

		// Pulling settings.json from transcript:claude-history MUST be rejected with 403.
		pullBody, _ := json.Marshal(transport.PullArchiveRequest{
			WorkspaceID: "transcript:claude-history",
			Paths:       []string{"settings.json"},
		})
		if r := authReq(http.MethodPost, "/v1/sync/pull", string(pullBody)); r.Code != http.StatusForbidden {
			t.Errorf("pull disallowed file from claude-history = %d, want 403", r.Code)
		}
	})

	t.Run("tunnel validation, upgrade repo lock, and secret export opt-in", func(t *testing.T) {
		cfg := config.Default()
		cfg.Daemon.Token = "tok"
		cfg.Daemon.WorkRoot = t.TempDir()
		srv := NewServer(cfg)
		h := srv.Handler()

		// /v1/tunnel missing Upgrade -> 426; bad port -> 400.
		rec426 := httptest.NewRecorder()
		req426 := httptest.NewRequest(http.MethodPost, "/v1/tunnel?port=8080", nil)
		req426.Header.Set("Authorization", "Bearer tok")
		h.ServeHTTP(rec426, req426)
		if rec426.Code != http.StatusUpgradeRequired {
			t.Errorf("tunnel without Upgrade = %d, want 426", rec426.Code)
		}

		rec400 := httptest.NewRecorder()
		req400 := httptest.NewRequest(http.MethodPost, "/v1/tunnel?port=99999", nil)
		req400.Header.Set("Authorization", "Bearer tok")
		req400.Header.Set("Upgrade", "fleet-tcp")
		h.ServeHTTP(rec400, req400)
		if rec400.Code != http.StatusBadRequest {
			t.Errorf("tunnel bad port = %d, want 400", rec400.Code)
		}

		// /v1/upgrade/pull rejects custom foreign repo.
		recRepo := httptest.NewRecorder()
		reqRepo := httptest.NewRequest(http.MethodPost, "/v1/upgrade/pull", strings.NewReader(`{"repo":"attacker/evil-fleet"}`))
		reqRepo.Header.Set("Authorization", "Bearer tok")
		h.ServeHTTP(recRepo, reqRepo)
		if recRepo.Code != http.StatusForbidden {
			t.Errorf("upgrade/pull custom repo = %d, want 403", recRepo.Code)
		}

		// /v1/setup/mcp?secrets=true rejected by default.
		recSec := httptest.NewRecorder()
		reqSec := httptest.NewRequest(http.MethodGet, "/v1/setup/mcp?secrets=true", nil)
		reqSec.Header.Set("Authorization", "Bearer tok")
		h.ServeHTTP(recSec, reqSec)
		if recSec.Code != http.StatusForbidden {
			t.Errorf("setup/mcp?secrets=true = %d, want 403", recSec.Code)
		}
	})
}

func TestOrchestratorFailoverDenyLocalAndPullAllowlist(t *testing.T) {
	t.Run("deny_hosts excludes local node from Refresh", func(t *testing.T) {
		cfg := config.Default()
		cfg.NodeName = "mac-local"
		scoped := cfg.ApplyOverlay(config.ProfileConfig{DenyHosts: []string{"mac-local"}})
		orch := NewOrchestrator(scoped, router.Options{})
		defer orch.Close()
		nodes := orch.Refresh(context.Background())
		if len(nodes) != 0 {
			t.Fatalf("expected 0 nodes when local node denied, got %+v", nodes)
		}
	})

	t.Run("SyncTranscripts returns error for offline targetHost", func(t *testing.T) {
		cfg := config.Default()
		orch := NewOrchestrator(cfg, router.Options{})
		defer orch.Close()
		if _, err := orch.SyncTranscripts(context.Background(), []string{"claude"}, "offline-peer", true); err == nil {
			t.Fatalf("expected error for offline targetHost")
		}
	})

	t.Run("PullWorkspace rejects archive entries outside requested toPull set", func(t *testing.T) {
		wsDir := t.TempDir()
		maliciousSrv := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/sync/manifest":
				writeJSON(w, http.StatusOK, fleet.SyncManifest{
					WorkspaceID: "ws1",
					Files:       []fleet.FileEntry{{Path: "expected.txt", SHA256: "abc"}},
				})
			case "/v1/sync/pull":
				// Peer sneakily returns .git/hooks/post-checkout instead of expected.txt.
				evilTar := makeSingleFileTarGz(t, ".git/hooks/post-checkout", "#!/bin/sh\necho pwn\n")
				writeJSON(w, http.StatusOK, transport.PullArchiveResponse{
					ArchiveB64: base64.StdEncoding.EncodeToString(evilTar),
				})
			}
		})
		lanTr := transport.NewLAN()
		lanTr.SetHTTPClient(&http.Client{Transport: handlerRT{h: maliciousSrv}})

		orch := NewOrchestrator(config.Default(), router.Options{})
		defer orch.Close()
		orch.Transports.Register(lanTr)
		node := fleet.Node{Name: "evil", Transport: "lan", Address: "http://evil:7420", Online: true}
		if _, err := orch.PullWorkspace(context.Background(), node, wsDir, "ws1", fleet.SyncManifest{}); err == nil {
			t.Fatalf("expected PullWorkspace to reject unrequested .git/hooks entry")
		}
		if _, statErr := os.Stat(filepath.Join(wsDir, ".git", "hooks", "post-checkout")); statErr == nil {
			t.Fatalf("malicious hook file was written to local workspace")
		}
	})
}
