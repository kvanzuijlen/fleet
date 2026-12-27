package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/fleet"
)

func TestCobraInterspersedFlagsOnBootstrap(t *testing.T) {
	root := newRootCmd()
	bootCmd, _, err := root.Find([]string{"bootstrap"})
	if err != nil {
		t.Fatalf("find bootstrap: %v", err)
	}
	if err := bootCmd.ParseFlags([]string{"trycoo", "--transport", "tailscale", "--tags", "linux,n100", "--systemd=false"}); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	pos := bootCmd.Flags().Args()
	if len(pos) != 1 || pos[0] != "trycoo" {
		t.Fatalf("pos = %v, want [trycoo]", pos)
	}
	if got, _ := bootCmd.Flags().GetString("transport"); got != "tailscale" {
		t.Errorf("transport = %q, want tailscale", got)
	}
	if got, _ := bootCmd.Flags().GetString("tags"); got != "linux,n100" {
		t.Errorf("tags = %q, want linux,n100", got)
	}
	if got, _ := bootCmd.Flags().GetBool("systemd"); got {
		t.Errorf("systemd = true, want false")
	}
}

func TestCobraRunPassesCommandFlagsUnparsed(t *testing.T) {
	// Case 1: without "--", flags after the command name must stay with the command.
	root1 := newRootCmd()
	run1, _, err := root1.Find([]string{"run"})
	if err != nil {
		t.Fatal(err)
	}
	if err := run1.ParseFlags([]string{"--host", "trycoo", "-p", "3000", "uname", "-a", "--kernel-release"}); err != nil {
		t.Fatalf("ParseFlags without --: %v", err)
	}
	if got, _ := run1.Flags().GetString("host"); got != "trycoo" {
		t.Errorf("host = %q, want trycoo", got)
	}
	pos1 := run1.Flags().Args()
	if strings.Join(pos1, " ") != "uname -a --kernel-release" {
		t.Fatalf("pos1 = %v, want [uname -a --kernel-release]", pos1)
	}

	// Case 2: with explicit "--", even flags matching fleet's own flags pass through untouched.
	root2 := newRootCmd()
	run2, _, err := root2.Find([]string{"run"})
	if err != nil {
		t.Fatal(err)
	}
	if err := run2.ParseFlags([]string{"--host", "trycoo", "--", "pytest", "--host", "ignored"}); err != nil {
		t.Fatalf("ParseFlags with --: %v", err)
	}
	if got, _ := run2.Flags().GetString("host"); got != "trycoo" {
		t.Errorf("host = %q, want trycoo", got)
	}
	pos2 := run2.Flags().Args()
	if strings.Join(pos2, " ") != "pytest --host ignored" {
		t.Fatalf("pos2 = %v, want [pytest --host ignored]", pos2)
	}
}

func runComplete(t *testing.T, args ...string) string {
	t.Helper()
	root := newRootCmd()
	var out, errBuf bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errBuf)
	root.SetArgs(append([]string{"__complete"}, args...))
	if err := root.Execute(); err != nil {
		t.Fatalf("__complete %v failed: %v (stderr: %s)", args, err, errBuf.String())
	}
	return out.String()
}

func TestDynamicHostAndProfileCompletions(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfg := config.Default()
	cfg.NodeName = "byk-mac"
	cfg.Tags = []string{"apple", "laptop", "work"}
	cfg.Peers = []config.PeerConfig{
		{Name: "trycoo", Transport: "lan", Address: "http://192.168.178.5:7420", OSHint: "linux", Tags: []string{"linux", "n100", "homelab"}},
		{Name: "pi", Transport: "lan", Address: "http://192.168.178.3:7420", OSHint: "linux", Tags: []string{"linux", "pi", "homelab", "personal"}},
	}
	cfg.Profiles = map[string]config.ProfileConfig{
		"work":     {AllowHosts: []string{"trycoo"}, Context: "gVisor Linux kernel work"},
		"personal": {AllowTags: []string{"homelab"}, DefaultHost: "pi"},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	// 1. `fleet run --host <TAB>` -> auto, byk-mac, trycoo, pi
	hostOut := runComplete(t, "--config", cfgPath, "run", "--host", "")
	for _, want := range []string{"auto\t", "byk-mac\t", "trycoo\t", "pi\t"} {
		if !strings.Contains(hostOut, want) {
			t.Errorf("run --host completion missing %q:\n%s", want, hostOut)
		}
	}

	// 2. `fleet devices --profile <TAB>` -> personal, work
	profOut := runComplete(t, "--config", cfgPath, "devices", "--profile", "")
	for _, want := range []string{"personal\t", "work\t"} {
		if !strings.Contains(profOut, want) {
			t.Errorf("devices --profile completion missing %q:\n%s", want, profOut)
		}
	}

	// 3. `fleet upgrade <TAB>` -> trycoo, pi (remote peers only, not local byk-mac)
	upOut := runComplete(t, "--config", cfgPath, "upgrade", "")
	if !strings.Contains(upOut, "trycoo\t") || !strings.Contains(upOut, "pi\t") {
		t.Errorf("upgrade completion missing remote peers:\n%s", upOut)
	}
	if strings.Contains(upOut, "byk-mac\t") {
		t.Errorf("upgrade completion should not include local host:\n%s", upOut)
	}

	// 4. `fleet upgrade trycoo <TAB>` -> deduplicates trycoo, offers pi
	upOut2 := runComplete(t, "--config", cfgPath, "upgrade", "trycoo", "")
	if strings.Contains(upOut2, "trycoo\t") || !strings.Contains(upOut2, "pi\t") {
		t.Errorf("upgrade second-arg completion unexpected:\n%s", upOut2)
	}

	// 5. `fleet setup sync --clients agy,<TAB>` -> agy,claude, agy,codex
	cliOut := runComplete(t, "--config", cfgPath, "setup", "sync", "--clients", "agy,")
	if !strings.Contains(cliOut, "agy,claude") || !strings.Contains(cliOut, "agy,codex") {
		t.Errorf("setup --clients CSV completion unexpected:\n%s", cliOut)
	}

	// 6. `fleet completion zsh` generates zsh completion script
	root := newRootCmd()
	var zshOut bytes.Buffer
	root.SetOut(&zshOut)
	root.SetArgs([]string{"completion", "zsh"})
	if err := root.Execute(); err != nil {
		t.Fatalf("completion zsh failed: %v", err)
	}
	if !strings.Contains(zshOut.String(), "#compdef fleet") {
		t.Fatalf("expected #compdef fleet in zsh completion output")
	}
}

func TestInitAndJoinCommands(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")

	// 1. fleet init generates a token and saves config.
	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"--config", cfgPath, "init", "--name", "dev-mac", "--tags", "apple,work"})
	if err := root.Execute(); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NodeName != "dev-mac" || cfg.Daemon.Token == "" || len(cfg.Tags) != 2 {
		t.Fatalf("unexpected init config: %+v", cfg)
	}

	// 2. fleet join with URI lacking userinfo must NOT panic (regression for nil u.User).
	root2 := newRootCmd()
	root2.SetOut(&bytes.Buffer{})
	root2.SetArgs([]string{"--config", cfgPath, "join", "fleet://192.168.1.50:7420?name=box&transport=lan", "--token", "fallback-tok"})
	if err := root2.Execute(); err != nil {
		t.Fatalf("join without userinfo failed: %v", err)
	}
	cfg, err = config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Peers) != 1 || cfg.Peers[0].Name != "box" || cfg.Peers[0].Token != "fallback-tok" {
		t.Fatalf("unexpected peer after join: %+v", cfg.Peers)
	}

	// 3. fleet join with userinfo token overrides --token.
	root3 := newRootCmd()
	root3.SetOut(&bytes.Buffer{})
	root3.SetArgs([]string{"--config", cfgPath, "join", "fleet://uri-tok@10.0.0.5:7420?name=gpu&transport=lan"})
	if err := root3.Execute(); err != nil {
		t.Fatalf("join with userinfo failed: %v", err)
	}
	cfg, err = config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Peers) != 2 || cfg.Peers[1].Token != "uri-tok" || cfg.Peers[1].Address != "http://10.0.0.5:7420" {
		t.Fatalf("unexpected second peer: %+v", cfg.Peers)
	}

	// 4. fleet join supports --fallback-transport and --fallback-address.
	root4 := newRootCmd()
	root4.SetOut(&bytes.Buffer{})
	root4.SetArgs([]string{
		"--config", cfgPath, "join", "hassio", "http://192.168.178.4:7420",
		"--fallback-transport", "tsnet",
		"--fallback-address", "http://hassio-fleet:7420",
		"--tags", "linux,homelab",
	})
	if err := root4.Execute(); err != nil {
		t.Fatalf("join with fallback failed: %v", err)
	}
	cfg, err = config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Peers) != 3 || cfg.Peers[2].FallbackTransport != "tsnet" || cfg.Peers[2].FallbackAddress != "http://hassio-fleet:7420" {
		t.Fatalf("unexpected third peer with fallback: %+v", cfg.Peers)
	}
}

func TestDaemonFailsClosedWithoutTokenOnNonLoopback(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfg := config.Default()
	cfg.Daemon.ListenAddr = "0.0.0.0:7420"
	cfg.Daemon.Token = ""
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	root := newRootCmd()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"--config", cfgPath, "daemon"})
	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), "daemon.token") {
		t.Fatalf("expected daemon to refuse empty token on 0.0.0.0:7420, got: %v", err)
	}

	if !isLoopbackListenAddr("127.0.0.1:7420") || !isLoopbackListenAddr("[::1]:7420") || !isLoopbackListenAddr("localhost:7420") {
		t.Fatalf("expected loopback addresses to be recognized")
	}
	if isLoopbackListenAddr("0.0.0.0:7420") || isLoopbackListenAddr(":7420") || isLoopbackListenAddr("192.168.1.5:7420") {
		t.Fatalf("expected non-loopback addresses to return false")
	}
}

func TestInstallMCPDryRunAndCompleteSSHHosts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "config"), []byte("Host gpu-box *.wild pi\n  User ubuntu\n# comment\nHost !negated dev-srv\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hosts, _ := completeSSHHosts(nil, nil, "")
	joined := strings.Join(hosts, "\n")
	for _, want := range []string{"gpu-box\t", "pi\t", "dev-srv\t"} {
		if !strings.Contains(joined, want) {
			t.Errorf("completeSSHHosts missing %q in:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "*.wild") || strings.Contains(joined, "!negated") {
		t.Errorf("completeSSHHosts should skip wildcards/negations:\n%s", joined)
	}

	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"install-mcp", "--client", "claude", "--dry-run"})
	if err := root.Execute(); err != nil {
		t.Fatalf("install-mcp --dry-run failed: %v", err)
	}
	if !strings.Contains(out.String(), "would install") {
		t.Fatalf("expected dry-run output to mention would install, got:\n%s", out.String())
	}
}

func TestFormatDeviceVersion(t *testing.T) {
	// Release peer older than local release -> outdated.
	got, out := formatDeviceVersion(fleet.CapabilityManifest{Version: "v0.1.0"}, false, true, "v0.2.0", "v0.2.0", "", "")
	if got != "v0.1.0 (outdated)" || !out {
		t.Fatalf("release outdated: got %q, outdated=%v", got, out)
	}

	// Dev build with commit shows commit, and matching build date is not outdated.
	got, out = formatDeviceVersion(fleet.CapabilityManifest{Version: "dev", Commit: "abc1234", BuildDate: "2026-12-22T15:00:00Z"}, false, true, "", "dev", "abc1234", "2026-12-22T15:00:20Z")
	if got != "dev (abc1234)" || out {
		t.Fatalf("dev matching build: got %q, outdated=%v", got, out)
	}

	// Dev peer with older build date (>1m behind local) is flagged outdated.
	got, out = formatDeviceVersion(fleet.CapabilityManifest{Version: "dev", BuildDate: "2026-12-21T10:00:00Z"}, false, true, "", "dev", "", "2026-12-22T15:00:00Z")
	if got != "dev (2026-12-21 10:00) (outdated)" || !out {
		t.Fatalf("dev older build: got %q, outdated=%v", got, out)
	}

	// Pre-metadata peer (dev without build_date) behind a dated local dev build -> outdated.
	got, out = formatDeviceVersion(fleet.CapabilityManifest{Version: "dev"}, false, true, "", "dev", "", "2026-12-22T15:00:00Z")
	if got != "dev (outdated)" || !out {
		t.Fatalf("dev pre-metadata peer: got %q, outdated=%v", got, out)
	}

	// Managed peer (e.g. Home Assistant) still shows (outdated) badge, but does not trigger `fleet upgrade` nudge.
	got, out = formatDeviceVersion(fleet.CapabilityManifest{Version: "v0.1.0", ManagedRuntime: "home-assistant"}, false, true, "v0.2.0", "v0.2.0", "", "")
	if got != "v0.1.0 (outdated)" || out {
		t.Fatalf("managed peer: got %q, upgradeNudge=%v", got, out)
	}

	// Offline peer returns empty string.
	got, out = formatDeviceVersion(fleet.CapabilityManifest{Version: "v0.1.0"}, false, false, "v0.2.0", "v0.2.0", "", "")
	if got != "" || out {
		t.Fatalf("offline peer: got %q, outdated=%v", got, out)
	}
}
