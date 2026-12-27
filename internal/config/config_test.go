package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	cfg := Default()
	cfg.NodeName = "mac-studio"
	cfg.Tags = []string{"apple", "dev"}
	tok, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	cfg.Daemon.Token = tok
	cfg.UpsertPeer(PeerConfig{
		Name:      "linux-gpu",
		Transport: "lan",
		Address:   "http://192.168.1.50:7420",
		Tags:      []string{"gpu"},
	})
	cfg.UpsertPeer(PeerConfig{
		Name:      "linux-gpu",
		Transport: "ssh",
		Address:   "linux-gpu",
		Tags:      []string{"gpu", "cuda"},
	})

	if len(cfg.Peers) != 1 {
		t.Fatalf("expected 1 peer after upsert, got %d", len(cfg.Peers))
	}

	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.NodeName != "mac-studio" {
		t.Errorf("NodeName = %q, want mac-studio", loaded.NodeName)
	}
	if loaded.Daemon.Token != tok {
		t.Errorf("Token mismatch")
	}
	if len(loaded.Peers) != 1 || loaded.Peers[0].Transport != "ssh" {
		t.Errorf("Peers mismatch: %+v", loaded.Peers)
	}

	// Verify config.json itself contains no plaintext token and peers live in peers.json.
	rawCfg, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawCfg), tok) {
		t.Fatalf("config.json must not contain plaintext daemon token; expected it in secrets.env")
	}
	rawSec, err := os.ReadFile(SecretsPath(path))
	if err != nil || !strings.Contains(string(rawSec), "FLEET_DAEMON_TOKEN="+tok) {
		t.Fatalf("expected FLEET_DAEMON_TOKEN in secrets.env, got err=%v content=%q", err, string(rawSec))
	}
	rawPeers, err := os.ReadFile(PeersPath(path))
	if err != nil || !strings.Contains(string(rawPeers), "linux-gpu") {
		t.Fatalf("expected linux-gpu in peers.json, got err=%v content=%q", err, string(rawPeers))
	}
}

func TestSplitFilesSelfSkipAndCustomPeerToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	cfg := Default()
	cfg.NodeName = "trycoo"
	cfg.Daemon.Token = "shared-daemon-token"
	cfg.Router.APIKey = "router-secret-key"
	cfg.Peers = []PeerConfig{
		{Name: "pi", Transport: "lan", Address: "http://192.168.1.3:7420", Token: "shared-daemon-token", Tags: []string{"homelab"}},
		{Name: "special-box", Transport: "lan", Address: "http://10.0.0.9:7420", Token: "custom-peer-tok"},
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}

	// Inject a self-entry into peers.json (as happens during mesh sync) and verify Load skips it.
	if err := SavePeers(PeersPath(path), append(cfg.Peers, PeerConfig{Name: "trycoo", Transport: "lan", Address: "http://192.168.1.5:7420"})); err != nil {
		t.Fatal(err)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Daemon.Token != "shared-daemon-token" || loaded.Router.APIKey != "router-secret-key" {
		t.Fatalf("secrets did not round-trip: token=%q key=%q", loaded.Daemon.Token, loaded.Router.APIKey)
	}
	if len(loaded.Peers) != 2 {
		t.Fatalf("expected self peer 'trycoo' filtered out, got %+v", loaded.Peers)
	}
	for _, p := range loaded.Peers {
		if p.Name == "trycoo" {
			t.Fatalf("self node should not appear in loaded.Peers")
		}
		if p.Name == "special-box" && p.Token != "custom-peer-tok" {
			t.Fatalf("expected custom peer token restored from secrets.env, got %q", p.Token)
		}
	}
}

func TestResolveAPIKey(t *testing.T) {
	t.Setenv("CUSTOM_ROUTER_KEY", "from-custom-env")
	t.Setenv("DEFAULT_ROUTER_KEY", "from-default-env")

	r := RouterConfig{APIKey: "inline-key", APIKeyEnv: "CUSTOM_ROUTER_KEY"}
	if got := r.ResolveAPIKey("DEFAULT_ROUTER_KEY"); got != "inline-key" {
		t.Errorf("got %q, want inline-key", got)
	}

	r.APIKey = ""
	if got := r.ResolveAPIKey("DEFAULT_ROUTER_KEY"); got != "from-custom-env" {
		t.Errorf("got %q, want from-custom-env", got)
	}

	r.APIKeyEnv = ""
	if got := r.ResolveAPIKey("DEFAULT_ROUTER_KEY"); got != "from-default-env" {
		t.Errorf("got %q, want from-default-env", got)
	}
}

func TestApplyProfileAndOverlay(t *testing.T) {
	cfg := Default()
	cfg.NodeName = "byk-mac"
	cfg.Peers = []PeerConfig{
		{Name: "trycoo", Transport: "lan", Address: "http://192.168.178.5:7420", Tags: []string{"linux", "n100", "work"}},
		{Name: "gaming-pc", Transport: "lan", Address: "http://192.168.178.99:7420", Tags: []string{"linux", "gpu", "personal"}},
	}
	cfg.Profiles = map[string]ProfileConfig{
		"work": {
			AllowHosts: []string{"trycoo"},
			Context:    "Work gVisor/Linux repo",
			Rules:      []RoutingRule{{Name: "runsc", MatchRegex: `\brunsc\b`, TargetHost: "trycoo"}},
		},
		"personal": {
			AllowTags: []string{"personal"},
			Context:   "Personal hobby projects",
		},
	}

	workCfg, workPrf, err := cfg.ApplyProfile("work")
	if err != nil {
		t.Fatalf("ApplyProfile(work): %v", err)
	}
	if len(workCfg.Peers) != 1 || workCfg.Peers[0].Name != "trycoo" {
		t.Fatalf("work peers = %+v, want [trycoo]", workCfg.Peers)
	}
	if workPrf.Context != "Work gVisor/Linux repo" || len(workCfg.Router.Rules) != 1 {
		t.Fatalf("unexpected work profile overlay: %+v", workCfg.Router.Rules)
	}

	persCfg, _, err := cfg.ApplyProfile("personal")
	if err != nil {
		t.Fatalf("ApplyProfile(personal): %v", err)
	}
	if len(persCfg.Peers) != 1 || persCfg.Peers[0].Name != "gaming-pc" {
		t.Fatalf("personal peers = %+v, want [gaming-pc]", persCfg.Peers)
	}

	if len(cfg.Peers) != 2 {
		t.Fatalf("original cfg peers mutated: %d", len(cfg.Peers))
	}
}

func TestLoadEdgeCasesAndProfileIsolation(t *testing.T) {
	t.Run("missing file returns defaults", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "does-not-exist.json")
		cfg, err := Load(p)
		if err != nil {
			t.Fatalf("Load missing: %v", err)
		}
		if cfg.Daemon.ListenAddr == "" || cfg.Router.Mode != "auto" {
			t.Fatalf("unexpected default config: %+v", cfg)
		}
	})

	t.Run("FLEET_CONFIG env override", func(t *testing.T) {
		want := filepath.Join(t.TempDir(), "custom.json")
		t.Setenv("FLEET_CONFIG", want)
		if got := DefaultConfigPath(); got != want {
			t.Fatalf("DefaultConfigPath = %q, want %q", got, want)
		}
	})

	t.Run("invalid JSON fails", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "bad.json")
		if err := os.WriteFile(p, []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil {
			t.Fatalf("expected error on corrupt JSON")
		}
	})

	t.Run("unknown profile errors", func(t *testing.T) {
		cfg := Default()
		if _, _, err := cfg.ApplyProfile("nonexistent"); err == nil {
			t.Fatalf("expected error for unknown profile")
		}
	})

	t.Run("deny_hosts excludes local node and ForwardDotEnv overrides", func(t *testing.T) {
		cfg := Default()
		cfg.NodeName = "mac-local"
		cfg.Peers = []PeerConfig{
			{Name: "peer-a", Transport: "lan", Address: "http://10.0.0.2:7420"},
			{Name: "peer-b", Transport: "lan", Address: "http://10.0.0.3:7420"},
		}
		yes := true
		scoped := cfg.ApplyOverlay(ProfileConfig{
			DenyHosts:     []string{"mac-local", "peer-b"},
			ForwardDotEnv: &yes,
		})
		if !scoped.LocalDenied {
			t.Errorf("expected LocalDenied=true when NodeName is in DenyHosts")
		}
		if !scoped.Sync.ForwardDotEnv {
			t.Errorf("expected ForwardDotEnv=true")
		}
		if len(scoped.Peers) != 1 || scoped.Peers[0].Name != "peer-a" {
			t.Errorf("peers = %+v, want [peer-a]", scoped.Peers)
		}
		if cfg.LocalDenied || cfg.Sync.ForwardDotEnv {
			t.Errorf("original config was mutated")
		}
	})
}
