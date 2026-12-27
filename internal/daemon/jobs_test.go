package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/fleet"
	"github.com/kvanzuijlen/fleet/internal/router"
	"github.com/kvanzuijlen/fleet/internal/transport"
)

func TestJobEndpointsStartDetachStatusListAndCancel(t *testing.T) {
	cfg := config.Default()
	cfg.NodeName = "worker-1"
	cfg.Daemon.Token = "job-secret"
	cfg.Daemon.WorkRoot = t.TempDir()

	srv := NewServer(cfg)
	defer func() { _ = srv.Close() }()

	lan := transport.NewLAN()
	lan.SetHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, r)
			return rec.Result(), nil
		}),
	})
	peer := fleet.Node{
		Name:      "worker-1",
		Transport: "lan",
		Address:   "http://worker-1.mock:7420",
		Token:     "job-secret",
	}

	// 1. Fast command finishes within WaitSec and applies CR output folding + remote_cwd.
	remoteDir := t.TempDir()
	fast, err := lan.StartJob(context.Background(), peer, fleet.JobStartRequest{
		ExecRequest: fleet.ExecRequest{
			RemoteCWD: remoteDir,
			Command:   `printf 'step 1\rstep 2\n' && pwd`,
			Shell:     true,
		},
		WaitSec:    5,
		FoldOutput: true,
	})
	if err != nil {
		t.Fatalf("StartJob fast: %v", err)
	}
	if fast.Status != fleet.JobCompleted || fast.Detached || fast.ExitCode != 0 {
		t.Fatalf("unexpected fast job: %+v", fast)
	}
	if strings.Contains(fast.Stdout, "step 1") || !strings.Contains(fast.Stdout, "step 2") {
		t.Fatalf("expected CR folding in stdout, got %q", fast.Stdout)
	}
	realDir, _ := filepath.EvalSymlinks(remoteDir)
	if !strings.Contains(fast.Stdout, filepath.Base(realDir)) {
		t.Fatalf("expected pwd inside %s, got %q", remoteDir, fast.Stdout)
	}

	// 2. Non-existent remote_cwd returns an error instead of creating directories.
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := lan.StartJob(context.Background(), peer, fleet.JobStartRequest{
		ExecRequest: fleet.ExecRequest{
			RemoteCWD: missingDir,
			Command:   "pwd",
			Shell:     true,
		},
	}); err == nil {
		t.Fatalf("expected error for non-existent remote_cwd")
	}
	if _, statErr := os.Stat(missingDir); !os.IsNotExist(statErr) {
		t.Fatalf("remote_cwd must not auto-create missing directory")
	}

	// 3. Long command auto-detaches, appears in ListJobs, can be inspected, and can be cancelled.
	detached, err := lan.StartJob(context.Background(), peer, fleet.JobStartRequest{
		ExecRequest: fleet.ExecRequest{
			Command: `echo "started"; sleep 30`,
			Shell:   true,
		},
		WaitSec:    1,
		FoldOutput: true,
	})
	if err != nil {
		t.Fatalf("StartJob detached: %v", err)
	}
	if detached.Status != fleet.JobRunning || !detached.Detached {
		t.Fatalf("expected detached running job, got %+v", detached)
	}

	list, err := lan.ListJobs(context.Background(), peer)
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if len(list) < 2 {
		t.Fatalf("expected at least 2 jobs in list, got %d", len(list))
	}

	snap, err := lan.GetJob(context.Background(), peer, detached.ID, fleet.OutputOptions{FoldProgress: true, TailLines: 20})
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if snap.ID != detached.ID || !strings.Contains(snap.Stdout, "started") {
		t.Fatalf("unexpected GetJob snapshot: %+v", snap)
	}

	cancelled, err := lan.CancelJob(context.Background(), peer, detached.ID)
	if err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	if cancelled.Status != fleet.JobCancelled {
		t.Fatalf("expected cancelled status, got %+v", cancelled)
	}

	// 4. Event-driven GET /v1/jobs/{id}/wait wakes up immediately when job completes,
	//    returns detached running snapshot when wait_sec elapses, and 404 for unknown job IDs.
	shortAsync, err := lan.StartJob(context.Background(), peer, fleet.JobStartRequest{
		ExecRequest: fleet.ExecRequest{
			Command: `sleep 0.15; echo "waited-ok"`,
			Shell:   true,
		},
		WaitSec:    0,
		FoldOutput: true,
	})
	if err != nil {
		t.Fatalf("StartJob shortAsync: %v", err)
	}
	if shortAsync.Status != fleet.JobRunning {
		t.Fatalf("expected running job, got %+v", shortAsync)
	}

	waitStart := time.Now()
	waited, err := lan.WaitJob(context.Background(), peer, shortAsync.ID, 10, fleet.OutputOptions{FoldProgress: true, TailLines: 20})
	if err != nil {
		t.Fatalf("WaitJob: %v", err)
	}
	if waited.Status != fleet.JobCompleted || waited.Detached || !strings.Contains(waited.Stdout, "waited-ok") {
		t.Fatalf("unexpected WaitJob result: %+v", waited)
	}
	if time.Since(waitStart) > 3*time.Second {
		t.Fatalf("WaitJob did not wake up immediately on completion: took %s", time.Since(waitStart))
	}

	longAsync, err := lan.StartJob(context.Background(), peer, fleet.JobStartRequest{
		ExecRequest: fleet.ExecRequest{
			Command: `echo "still-going"; sleep 30`,
			Shell:   true,
		},
		WaitSec: 0,
	})
	if err != nil {
		t.Fatalf("StartJob longAsync: %v", err)
	}
	defer func() { _, _ = lan.CancelJob(context.Background(), peer, longAsync.ID) }()

	bounded, err := lan.WaitJob(context.Background(), peer, longAsync.ID, 1, fleet.OutputOptions{FoldProgress: true})
	if err != nil {
		t.Fatalf("WaitJob bounded: %v", err)
	}
	if bounded.Status != fleet.JobRunning || !bounded.Detached {
		t.Fatalf("expected bounded running/detached snapshot, got %+v", bounded)
	}

	if _, err := lan.WaitJob(context.Background(), peer, "job-does-not-exist", 1, fleet.OutputOptions{}); err == nil {
		t.Fatalf("expected error waiting on non-existent job")
	}
}

func TestOrchestratorFanOutNoSyncAndAutoDetach(t *testing.T) {
	// Spin up two in-memory peer daemons tagged "homelab".
	mkServer := func(name string, tags []string) *Server {
		c := config.Default()
		c.NodeName = name
		c.Tags = tags
		c.Daemon.Token = "tok"
		c.Daemon.WorkRoot = t.TempDir()
		return NewServer(c)
	}
	srvA := mkServer("node-a", []string{"linux", "homelab"})
	defer func() { _ = srvA.Close() }()
	srvB := mkServer("node-b", []string{"linux", "homelab"})
	defer func() { _ = srvB.Close() }()

	cfg := config.Default()
	cfg.NodeName = "mac-local"
	cfg.Tags = []string{"apple", "work"}
	cfg.Daemon.Token = "tok"
	cfg.Peers = []config.PeerConfig{
		{Name: "node-a", Transport: "lan", Address: "http://node-a.mock:7420", Token: "tok", Tags: []string{"linux", "homelab"}},
		{Name: "node-b", Transport: "lan", Address: "http://node-b.mock:7420", Token: "tok", Tags: []string{"linux", "homelab"}},
	}

	lan := transport.NewLAN()
	lan.SetHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			switch r.URL.Host {
			case "node-a.mock:7420":
				srvA.Handler().ServeHTTP(rec, r)
			case "node-b.mock:7420":
				srvB.Handler().ServeHTTP(rec, r)
			default:
				http.NotFound(rec, r)
			}
			return rec.Result(), nil
		}),
	})
	tm := transport.NewManager()
	tm.Register(transport.NewLocal(t.TempDir(), cfg.Tags))
	tm.Register(lan)

	orch := NewOrchestratorWithManager(cfg, tm, router.Options{})
	orch.LocalJobs = NewJobManager(cfg.NodeName)
	defer orch.LocalJobs.Close()
	orch.Refresh(context.Background())

	// 1. NoSync / RemoteCWD must clear Decision.NeedsSync and WorkspaceID.
	dirA := t.TempDir()
	res, err := orch.Run(context.Background(), RunOptions{
		Command:       "pwd",
		PreferredHost: "node-a",
		RemoteCWD:     dirA,
		NoEnv:         true,
	})
	if err != nil {
		t.Fatalf("Run with RemoteCWD: %v", err)
	}
	if res.Decision.NeedsSync || res.Decision.NeedsEnv || res.WorkspaceID != "" {
		t.Fatalf("expected NeedsSync=false, NeedsEnv=false, WorkspaceID=\"\", got decision=%+v wsID=%q", res.Decision, res.WorkspaceID)
	}

	// 2. Tag fan-out ("homelab") runs concurrently on node-a and node-b, excluding mac-local.
	fanRes, err := orch.RunFanOut(context.Background(), RunOptions{
		Command:    "echo hello-homelab",
		NoSync:     true,
		NoEnv:      true,
		FoldOutput: true,
	}, nil, []string{"homelab"})
	if err != nil {
		t.Fatalf("RunFanOut: %v", err)
	}
	if len(fanRes) != 2 {
		t.Fatalf("expected 2 homelab hosts, got %d: %+v", len(fanRes), fanRes)
	}
	for _, fr := range fanRes {
		if fr.Error != "" || fr.Result == nil || fr.Result.ExecResult == nil || !strings.Contains(fr.Result.ExecResult.Stdout, "hello-homelab") {
			t.Fatalf("unexpected fan-out entry: %+v", fr)
		}
	}

	// 3. Async job on node-a via Orchestrator.Run + ListJobs + CancelJob.
	asyncRes, err := orch.Run(context.Background(), RunOptions{
		Command:       "sleep 20",
		PreferredHost: "node-a",
		NoSync:        true,
		NoEnv:         true,
		Async:         true,
	})
	if err != nil {
		t.Fatalf("Run async: %v", err)
	}
	if asyncRes.Job == nil || asyncRes.Job.Status != fleet.JobRunning {
		t.Fatalf("expected running async job, got %+v", asyncRes.Job)
	}
	jobs, err := orch.ListJobs(context.Background(), "all")
	if err != nil || len(jobs) == 0 {
		t.Fatalf("ListJobs all: jobs=%v err=%v", jobs, err)
	}
	if _, err := orch.CancelJob(context.Background(), "node-a", asyncRes.Job.ID); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	// Give cancellation a moment to settle for -race cleanliness.
	time.Sleep(20 * time.Millisecond)
}

func TestMultiWayProfilesJSONSync(t *testing.T) {
	localDir := t.TempDir()
	localCfgPath := filepath.Join(localDir, "config.json")
	peerDir := t.TempDir()
	peerCfgPath := filepath.Join(peerDir, "config.json")

	peerCfg := config.Default()
	peerCfg.NodeName = "linux-peer"
	peerCfg.Daemon.Token = "tok"
	peerCfg.Daemon.WorkRoot = t.TempDir()
	if err := config.Save(peerCfgPath, peerCfg); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveProfiles(config.ProfilesPath(peerCfgPath), map[string]config.ProfileConfig{
		"homelab": {AllowTags: []string{"homelab"}, Context: "homelab peer profile"},
	}); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(peerCfg)
	srv.SetConfigPath(peerCfgPath)
	defer func() { _ = srv.Close() }()

	localCfg := config.Default()
	localCfg.NodeName = "local-mac"
	localCfg.Daemon.Token = "tok"
	localCfg.Peers = []config.PeerConfig{
		{Name: "linux-peer", Transport: "lan", Address: "http://linux-peer.mock:7420", Token: "tok", Tags: []string{"linux"}},
		{Name: "pi-peer", Transport: "lan", Address: "http://pi-peer.mock:7420", Token: "tok", Tags: []string{"arm64"}},
	}
	if err := config.Save(localCfgPath, localCfg); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveProfiles(config.ProfilesPath(localCfgPath), map[string]config.ProfileConfig{
		"work": {AllowHosts: []string{"linux-peer"}, Context: "work profile"},
	}); err != nil {
		t.Fatal(err)
	}

	lan := transport.NewLAN()
	lan.SetHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			if r.URL.Host == "linux-peer.mock:7420" {
				srv.Handler().ServeHTTP(rec, r)
			} else {
				http.NotFound(rec, r)
			}
			return rec.Result(), nil
		}),
	})
	tm := transport.NewManager()
	tm.Register(transport.NewLocal(t.TempDir(), nil))
	tm.Register(lan)

	// Verify ?secrets=true is forbidden when AllowSecretExport is false.
	if _, err := lan.ExportSetupProfiles(context.Background(), fleet.Node{
		Name:      "linux-peer",
		Transport: "lan",
		Address:   "http://linux-peer.mock:7420",
		Token:     "tok",
	}, true); err == nil {
		t.Fatalf("expected 403 when exporting unredacted profile secrets by default")
	}

	orch := NewOrchestratorWithManager(localCfg, tm, router.Options{})
	orch.Refresh(context.Background())

	res, err := orch.SyncSetup(context.Background(), SetupSyncOptions{
		Clients:         []string{"claude"},
		TargetHost:      "linux-peer",
		ConfigPath:      localCfgPath,
		IncludeMCP:      false,
		IncludeSkills:   false,
		IncludeProfiles: true,
		IncludePeers:    true,
	})
	if err != nil {
		t.Fatalf("SyncSetup profiles+peers: %v", err)
	}
	if res.LocalProfiles == nil || len(res.LocalProfiles.Added) != 1 || res.LocalProfiles.Added[0] != "homelab" {
		t.Fatalf("expected local profiles.json to gain 'homelab', got %+v", res.LocalProfiles)
	}
	if len(res.PeerProfiles) != 1 || len(res.PeerProfiles[0].Added) != 1 || res.PeerProfiles[0].Added[0] != "work" {
		t.Fatalf("expected peer profiles.json to gain 'work', got %+v", res.PeerProfiles)
	}
	if len(res.PeerPeers) != 1 || !res.PeerPeers[0].SkippedSelf || !slices.Contains(res.PeerPeers[0].Added, "pi-peer") {
		t.Fatalf("expected linux-peer peers.json to skip self and add pi-peer (plus local-mac when routable), got %+v", res.PeerPeers)
	}

	// Both hosts now load both profiles, and linux-peer now knows about pi-peer (and local-mac if routable)!
	reloadedLocal, err := config.Load(localCfgPath)
	if err != nil || len(reloadedLocal.Profiles) != 2 {
		t.Fatalf("local config.Load expected 2 merged profiles, got %v (err=%v)", reloadedLocal.Profiles, err)
	}
	reloadedPeer, err := config.Load(peerCfgPath)
	if err != nil || len(reloadedPeer.Profiles) != 2 {
		t.Fatalf("peer config.Load expected 2 merged profiles, got %v (err=%v)", reloadedPeer.Profiles, err)
	}
	hasPiPeer := false
	for _, p := range reloadedPeer.Peers {
		if p.Name == "pi-peer" {
			hasPiPeer = true
		}
	}
	if !hasPiPeer {
		t.Fatalf("peer config.Load expected synced peer pi-peer, got %+v", reloadedPeer.Peers)
	}
}

func TestHubAndContainerRoleFiltering(t *testing.T) {
	// Verify CapabilityManifest helper semantics.
	haHub := fleet.CapabilityManifest{Name: "ha-hub", OS: "linux", Arch: "amd64", ManagedRuntime: "home-assistant", Role: "hub", Tools: []string{"systemctl"}}
	dockerWorker := fleet.CapabilityManifest{Name: "docker-ci", OS: "linux", Arch: "amd64", ManagedRuntime: "docker", Role: "worker", Tools: []string{"systemctl"}}
	bareLinux := fleet.CapabilityManifest{Name: "linux-box", OS: "linux", Arch: "amd64", Role: "worker", Tools: []string{"systemctl"}}

	if !haHub.IsHub() || haHub.IsContainerWorker() || haHub.SkipsTranscriptAutoSync() || !haHub.SkipsDesktopSetupSync() {
		t.Fatalf("unexpected ha-hub flags: hub=%v container=%v skipTr=%v skipSetup=%v",
			haHub.IsHub(), haHub.IsContainerWorker(), haHub.SkipsTranscriptAutoSync(), haHub.SkipsDesktopSetupSync())
	}
	if dockerWorker.IsHub() || !dockerWorker.IsContainerWorker() || !dockerWorker.SkipsTranscriptAutoSync() || !dockerWorker.SkipsDesktopSetupSync() {
		t.Fatalf("unexpected docker-worker flags: hub=%v container=%v skipTr=%v skipSetup=%v",
			dockerWorker.IsHub(), dockerWorker.IsContainerWorker(), dockerWorker.SkipsTranscriptAutoSync(), dockerWorker.SkipsDesktopSetupSync())
	}
	if bareLinux.IsHub() || bareLinux.IsContainerWorker() || bareLinux.SkipsTranscriptAutoSync() || bareLinux.SkipsDesktopSetupSync() {
		t.Fatalf("unexpected bare-linux flags")
	}

	// Build an orchestrator with local mac + ha-hub + docker-ci + bare linux-box.
	cfg := config.Default()
	cfg.NodeName = "local-mac"
	cfg.Router.Mode = "rules"
	tm := transport.NewManager()
	tm.Register(transport.NewLocal(t.TempDir(), nil))
	orch := NewOrchestratorWithManager(cfg, tm, router.Options{})
	orch.Registry.Upsert(fleet.Node{Name: "local-mac", Local: true, Online: true, Transport: "local", Manifest: fleet.CapabilityManifest{Name: "local-mac", OS: "darwin", Arch: "arm64", Role: "worker"}})
	orch.Registry.Upsert(fleet.Node{Name: "ha-hub", Online: true, Transport: "lan", Manifest: fleet.CapabilityManifest{Name: "ha-hub", OS: "linux", Arch: "amd64", ManagedRuntime: "home-assistant", Role: "hub", Tags: []string{"homelab"}, Tools: []string{"systemctl"}}})
	orch.Registry.Upsert(fleet.Node{Name: "docker-ci", Online: true, Transport: "lan", Manifest: fleet.CapabilityManifest{Name: "docker-ci", OS: "linux", Arch: "amd64", ManagedRuntime: "docker", Role: "worker", Tags: []string{"homelab"}, Tools: []string{"systemctl"}}})

	// 1. Auto-routing for a Linux command skips ha-hub and picks docker-ci.
	dec, err := orch.RoutePreview(context.Background(), RunOptions{Command: "systemctl status docker"})
	if err != nil {
		t.Fatalf("RoutePreview: %v", err)
	}
	if dec.TargetNode != "docker-ci" {
		t.Fatalf("expected auto-route to skip ha-hub and pick docker-ci, got %q (%s)", dec.TargetNode, dec.Reason)
	}

	// 2. Explicit PreferredHost still allows targeting ha-hub directly.
	decExplicit, err := orch.RoutePreview(context.Background(), RunOptions{Command: "uptime", PreferredHost: "ha-hub"})
	if err != nil || decExplicit.TargetNode != "ha-hub" {
		t.Fatalf("explicit host ha-hub failed: dec=%+v err=%v", decExplicit, err)
	}

	// 3. Tag fan-out ("homelab") skips ha-hub and keeps docker-ci; explicit hosts=["ha-hub"] still works.
	targets, err := orch.ResolveFanOutTargets(nil, []string{"homelab"})
	if err != nil {
		t.Fatalf("ResolveFanOutTargets tags: %v", err)
	}
	if len(targets) != 1 || targets[0].Name != "docker-ci" {
		t.Fatalf("expected tag fan-out to skip ha-hub and return [docker-ci], got %+v", targets)
	}
	explicitTargets, err := orch.ResolveFanOutTargets([]string{"ha-hub"}, nil)
	if err != nil || len(explicitTargets) != 1 || explicitTargets[0].Name != "ha-hub" {
		t.Fatalf("explicit fan-out to ha-hub failed: %+v err=%v", explicitTargets, err)
	}
}
