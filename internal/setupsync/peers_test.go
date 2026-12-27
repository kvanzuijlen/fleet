package setupsync

import (
	"path/filepath"
	"testing"

	"github.com/kvanzuijlen/fleet/internal/config"
)

func TestPeersExportAndMeshMerge(t *testing.T) {
	dirMac := t.TempDir()
	cfgMacPath := filepath.Join(dirMac, "config.json")
	cfgMac := config.Default()
	cfgMac.NodeName = "byk-mac"
	cfgMac.Daemon.Token = "super-secret-token"
	cfgMac.Peers = []config.PeerConfig{
		{
			Name:              "trycoo",
			Transport:         "lan",
			Address:           "http://192.168.178.5:7420",
			FallbackTransport: "tsnet",
			FallbackAddress:   "http://trycoo-fleet:7420",
			SSHTarget:         "trycoo-local-alias",
			Token:             "super-secret-token",
			Tags:              []string{"linux", "homelab"},
			OSHint:            "linux",
		},
		{
			Name:              "pi",
			Transport:         "lan",
			Address:           "http://192.168.178.3:7420",
			FallbackTransport: "tsnet",
			FallbackAddress:   "http://pi-fleet:7420",
			SSHTarget:         "pi-local-alias",
			Token:             "super-secret-token",
			Tags:              []string{"linux", "homelab", "personal"},
			OSHint:            "linux",
		},
	}
	if err := config.Save(cfgMacPath, cfgMac); err != nil {
		t.Fatal(err)
	}

	// 1. ExportPeers must strip tokens and host-local SSHTarget aliases.
	exp, err := ExportPeers("byk-mac", cfgMacPath)
	if err != nil {
		t.Fatalf("ExportPeers: %v", err)
	}
	if len(exp.Peers) != 2 {
		t.Fatalf("expected 2 exported peers, got %d", len(exp.Peers))
	}
	for _, p := range exp.Peers {
		if p.Token != "" || p.SSHTarget != "" {
			t.Fatalf("exported peer leaked token or ssh_target: %+v", p)
		}
	}

	// 2. Merging into trycoo skips 'trycoo' (self) and adds 'pi' into trycoo's peers.json!
	dirTrycoo := t.TempDir()
	cfgTrycooPath := filepath.Join(dirTrycoo, "config.json")
	cfgTrycoo := config.Default()
	cfgTrycoo.NodeName = "trycoo"
	cfgTrycoo.Daemon.Token = "super-secret-token"
	if err := config.Save(cfgTrycooPath, cfgTrycoo); err != nil {
		t.Fatal(err)
	}

	rep, err := MergePeersFile("trycoo", cfgTrycooPath, exp.Peers, false)
	if err != nil {
		t.Fatalf("MergePeersFile: %v", err)
	}
	if !rep.SkippedSelf || len(rep.Added) != 1 || rep.Added[0] != "pi" {
		t.Fatalf("unexpected trycoo merge report: %+v", rep)
	}

	reloaded, err := config.Load(cfgTrycooPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Peers) != 1 || reloaded.Peers[0].Name != "pi" || reloaded.Peers[0].FallbackAddress != "http://pi-fleet:7420" {
		t.Fatalf("unexpected trycoo loaded peers: %+v", reloaded.Peers)
	}

	// 3. Re-merging is idempotent (Unchanged).
	rep2, err := MergePeersFile("trycoo", cfgTrycooPath, exp.Peers, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep2.Added) != 0 || len(rep2.Updated) != 0 || len(rep2.Unchanged) != 1 {
		t.Fatalf("expected idempotent unchanged merge, got %+v", rep2)
	}
}

func TestBuildSelfPeer(t *testing.T) {
	cfg := config.Default()
	cfg.NodeName = "mac-studio"
	cfg.Tags = []string{"apple", "laptop"}
	cfg.Daemon.ListenAddr = "0.0.0.0:7420"
	cfg.Daemon.TSNet.Enabled = true
	cfg.Daemon.TSNet.Hostname = "mac-studio-fleet"
	cfg.Daemon.TSNet.Port = 7420

	// Even in a sandboxed environment without LAN interfaces, tsnet fallback produces a valid peer.
	p, ok := BuildSelfPeer(cfg, nil)
	if !ok {
		t.Fatalf("expected BuildSelfPeer to succeed when tsnet is enabled")
	}
	if p.Name != "mac-studio" || p.Token != "" {
		t.Fatalf("unexpected self peer: %+v", p)
	}
	if p.Transport == "lan" {
		if p.FallbackTransport != "tsnet" || p.FallbackAddress != "http://mac-studio-fleet:7420" {
			t.Fatalf("expected tsnet fallback on lan self peer, got %+v", p)
		}
	} else if p.Transport != "tsnet" || p.Address != "http://mac-studio-fleet:7420" {
		t.Fatalf("expected tsnet primary self peer, got %+v", p)
	}
}
