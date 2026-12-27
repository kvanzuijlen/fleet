package bootstrap

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/fleet"
)

type fakeSSH struct {
	probeOut        string
	uploadedBin     []byte
	uploadedCfg     []byte
	uploadedSecrets []byte
	uploadedUnit    []byte
	scripts         []string
}

func (f *fakeSSH) Run(_ context.Context, _ string, script string, stdin []byte) (string, string, error) {
	f.scripts = append(f.scripts, script)
	switch {
	case strings.Contains(script, "HAS_SYSTEMD="):
		return f.probeOut, "", nil
	case strings.Contains(script, "fleet.tmp"):
		f.uploadedBin = append([]byte(nil), stdin...)
		return "", "", nil
	case strings.Contains(script, "config.json"):
		f.uploadedCfg = append([]byte(nil), stdin...)
		return "", "", nil
	case strings.Contains(script, "secrets.env"):
		f.uploadedSecrets = append([]byte(nil), stdin...)
		return "", "", nil
	case strings.Contains(script, "fleet.service"):
		f.uploadedUnit = append([]byte(nil), stdin...)
		return "", "", nil
	case strings.Contains(script, "journalctl") || strings.Contains(script, "daemon.log"):
		return "[tsnet] To authenticate, visit: https://login.tailscale.com/a/1234567890abcdef\n", "", nil
	default:
		return "", "", nil
	}
}

func TestBootstrapLinuxSystemdFlow(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.json")
	fakeBin := filepath.Join(tmpDir, "fleet-linux-amd64")
	if err := os.WriteFile(fakeBin, []byte("ELF-FAKE-BINARY"), 0o755); err != nil {
		t.Fatal(err)
	}

	sshMock := &fakeSSH{
		probeOut: "OS=linux\nARCH=x86_64\nHOST=gpu-rig\nLAN_IP=192.168.1.50\nTS_IP=100.64.0.10\nHAS_SYSTEMD=1\n",
	}

	verified := false
	b := &Bootstrapper{
		SSH:  sshMock,
		Logf: func(string, ...any) {},
		BuildBinary: func(context.Context, string, string) (string, func(), error) {
			return fakeBin, func() {}, nil
		},
		VerifyFn: func(_ context.Context, peer fleet.Node) (fleet.CapabilityManifest, error) {
			verified = true
			if peer.Address != "http://192.168.1.50:7420" {
				t.Errorf("unexpected peer address %q", peer.Address)
			}
			if peer.Token == "" {
				t.Errorf("expected generated shared token")
			}
			return fleet.CapabilityManifest{Name: peer.Name, OS: "linux", Arch: "amd64"}, nil
		},
	}

	res, err := b.Run(context.Background(), Options{
		SSHTarget:  "ubuntu@gpu-rig",
		Transport:  "lan",
		Port:       7420,
		Tags:       []string{"gpu"},
		UseSystemd: true,
		ConfigPath: cfgPath,
	})
	if err != nil {
		t.Fatalf("Bootstrap Run: %v", err)
	}

	if res.NodeName != "gpu-rig" || res.RemoteOS != "linux" || res.RemoteArch != "amd64" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.ServiceMode != "systemd-user" {
		t.Fatalf("ServiceMode = %q, want systemd-user", res.ServiceMode)
	}
	if !res.Verified || !verified {
		t.Fatalf("expected verification to succeed")
	}
	if string(sshMock.uploadedBin) != "ELF-FAKE-BINARY" {
		t.Fatalf("binary was not uploaded properly")
	}
	if !strings.Contains(string(sshMock.uploadedUnit), "ExecStart=%h/.local/bin/fleet daemon --listen 0.0.0.0:7420") {
		t.Fatalf("unexpected systemd unit:\n%s", string(sshMock.uploadedUnit))
	}

	// Verify shared token is written to remote secrets.env (not plaintext in config.json).
	localCfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var remoteCfg config.Config
	if err := json.Unmarshal(sshMock.uploadedCfg, &remoteCfg); err != nil {
		t.Fatalf("unmarshal remote config: %v", err)
	}
	if remoteCfg.Daemon.Token != "" {
		t.Fatalf("expected remote config.json to omit plaintext token, got %q", remoteCfg.Daemon.Token)
	}
	if localCfg.Daemon.Token == "" || !strings.Contains(string(sshMock.uploadedSecrets), "FLEET_DAEMON_TOKEN="+localCfg.Daemon.Token) {
		t.Fatalf("remote secrets.env missing shared token: local=%q secrets=%q", localCfg.Daemon.Token, string(sshMock.uploadedSecrets))
	}
	if len(localCfg.Peers) != 1 || localCfg.Peers[0].Address != "http://192.168.1.50:7420" {
		t.Fatalf("peer not registered in local config: %+v", localCfg.Peers)
	}
}

func TestBootstrapTailscaleNohupFallback(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.json")
	fakeBin := filepath.Join(tmpDir, "fleet-linux-arm64")
	if err := os.WriteFile(fakeBin, []byte("ELF-ARM64"), 0o755); err != nil {
		t.Fatal(err)
	}

	sshMock := &fakeSSH{
		probeOut: "OS=linux\nARCH=aarch64\nHOST=pi5\nLAN_IP=192.168.1.99\nTS_IP=100.88.1.5\nHAS_SYSTEMD=0\n",
	}

	b := &Bootstrapper{
		SSH:  sshMock,
		Logf: func(string, ...any) {},
		BuildBinary: func(_ context.Context, goos, goarch string) (string, func(), error) {
			if goos != "linux" || goarch != "arm64" {
				t.Errorf("expected linux/arm64, got %s/%s", goos, goarch)
			}
			return fakeBin, func() {}, nil
		},
	}

	res, err := b.Run(context.Background(), Options{
		SSHTarget:  "pi5",
		Transport:  "tailscale",
		Port:       7420,
		UseSystemd: true,
		SkipVerify: true,
		ConfigPath: cfgPath,
	})
	if err != nil {
		t.Fatalf("Bootstrap Run: %v", err)
	}
	if res.Address != "http://100.88.1.5:7420" {
		t.Fatalf("Address = %q, want tailscale IP http://100.88.1.5:7420", res.Address)
	}
	if res.ServiceMode != "nohup" {
		t.Fatalf("ServiceMode = %q, want nohup when HAS_SYSTEMD=0", res.ServiceMode)
	}
}

func TestBootstrapTSNetAutoFailover(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.json")
	fakeBin := filepath.Join(tmpDir, "fleet-linux-amd64")
	if err := os.WriteFile(fakeBin, []byte("ELF-TSNET"), 0o755); err != nil {
		t.Fatal(err)
	}

	sshMock := &fakeSSH{
		probeOut: "OS=linux\nARCH=x86_64\nHOST=trycoo\nLAN_IP=192.168.178.5\nTS_IP=\nHAS_SYSTEMD=1\n",
	}

	b := &Bootstrapper{
		SSH:  sshMock,
		Logf: func(string, ...any) {},
		BuildBinary: func(context.Context, string, string) (string, func(), error) {
			return fakeBin, func() {}, nil
		},
	}

	res, err := b.Run(context.Background(), Options{
		SSHTarget:   "trycoo",
		Transport:   "lan",
		EnableTSNet: true,
		TSAuthKey:   "tskey-auth-test123",
		Port:        7420,
		Tags:        []string{"linux", "n100"},
		UseSystemd:  true,
		SkipVerify:  true,
		ConfigPath:  cfgPath,
	})
	if err != nil {
		t.Fatalf("Bootstrap --tsnet: %v", err)
	}

	if res.Transport != "lan" || res.Address != "http://192.168.178.5:7420" {
		t.Fatalf("unexpected primary: %s %s", res.Transport, res.Address)
	}
	if res.FallbackTransport != "tsnet" || res.FallbackAddress != "http://trycoo-fleet:7420" {
		t.Fatalf("unexpected fallback: %s %s", res.FallbackTransport, res.FallbackAddress)
	}
	if !res.TSNetEnabled || !res.TSNetAuthKeySent {
		t.Fatalf("expected TSNetEnabled & TSNetAuthKeySent: %+v", res)
	}

	var remoteCfg config.Config
	if err := json.Unmarshal(sshMock.uploadedCfg, &remoteCfg); err != nil {
		t.Fatalf("unmarshal remote cfg: %v", err)
	}
	if !remoteCfg.Daemon.TSNet.Enabled || remoteCfg.Daemon.TSNet.Hostname != "trycoo-fleet" {
		t.Fatalf("remote tsnet config not enabled: %+v", remoteCfg.Daemon.TSNet)
	}

	localCfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(localCfg.Peers) != 1 || localCfg.Peers[0].FallbackTransport != "tsnet" || localCfg.Peers[0].FallbackAddress != "http://trycoo-fleet:7420" {
		t.Fatalf("local peer missing fallback: %+v", localCfg.Peers)
	}

	// Without TS_AUTHKEY, bootstrap should immediately capture and return the interactive login URL.
	resNoKey, err := b.Run(context.Background(), Options{
		SSHTarget:   "trycoo",
		Transport:   "lan",
		EnableTSNet: true,
		Port:        7420,
		UseSystemd:  true,
		SkipVerify:  true,
		ConfigPath:  cfgPath,
	})
	if err != nil {
		t.Fatalf("Bootstrap --tsnet without key: %v", err)
	}
	if resNoKey.TSNetAuthURL != "https://login.tailscale.com/a/1234567890abcdef" {
		t.Fatalf("TSNetAuthURL = %q, want captured login URL", resNoKey.TSNetAuthURL)
	}
}

func TestBootstrapIrohAutoFailover(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.json")
	fakeBin := filepath.Join(tmpDir, "fleet-linux-amd64")
	if err := os.WriteFile(fakeBin, []byte("ELF-IROH"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Fail early when dumbpipe is not installed on the remote host.
	noDumbpipeSSH := &fakeSSH{
		probeOut: "OS=linux\nARCH=x86_64\nHOST=linux-box\nLAN_IP=192.168.1.50\nTS_IP=\nHAS_SYSTEMD=1\nHAS_DUMBPIPE=0\n",
	}
	bMissing := &Bootstrapper{
		SSH:  noDumbpipeSSH,
		Logf: func(string, ...any) {},
		BuildBinary: func(context.Context, string, string) (string, func(), error) {
			return fakeBin, func() {}, nil
		},
	}
	if _, err := bMissing.Run(context.Background(), Options{
		SSHTarget:  "linux-box",
		EnableIroh: true,
		ConfigPath: cfgPath,
	}); err == nil || !strings.Contains(err.Error(), "dumbpipe") {
		t.Fatalf("expected missing dumbpipe error, got: %v", err)
	}

	// 2. With dumbpipe installed, --iroh enables remote daemon.iroh and registers LAN primary + Iroh fallback.
	const fakeTicket = "nodeaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sshMock := &fakeSSH{
		probeOut: "OS=linux\nARCH=x86_64\nHOST=linux-box\nLAN_IP=192.168.1.50\nTS_IP=\nHAS_SYSTEMD=1\nHAS_DUMBPIPE=1\n",
	}
	b := &Bootstrapper{
		SSH:  sshMock,
		Logf: func(string, ...any) {},
		BuildBinary: func(context.Context, string, string) (string, func(), error) {
			return fakeBin, func() {}, nil
		},
		IrohStatusFn: func(context.Context, fleet.Node) (fleet.IrohStatus, error) {
			return fleet.IrohStatus{Enabled: true, Ticket: fakeTicket}, nil
		},
	}

	res, err := b.Run(context.Background(), Options{
		SSHTarget:  "linux-box",
		Transport:  "lan",
		EnableIroh: true,
		Port:       7420,
		Tags:       []string{"linux"},
		UseSystemd: true,
		SkipVerify: true,
		ConfigPath: cfgPath,
	})
	if err != nil {
		t.Fatalf("Bootstrap --iroh failed: %v", err)
	}
	if res.Transport != "lan" || res.Address != "http://192.168.1.50:7420" {
		t.Fatalf("unexpected primary: %s %s", res.Transport, res.Address)
	}
	if res.FallbackTransport != "iroh" || res.FallbackAddress != fakeTicket || res.IrohTicket != fakeTicket {
		t.Fatalf("unexpected iroh fallback: %+v", res)
	}

	var remoteCfg config.Config
	if err := json.Unmarshal(sshMock.uploadedCfg, &remoteCfg); err != nil {
		t.Fatalf("unmarshal remote cfg: %v", err)
	}
	if !remoteCfg.Daemon.Iroh.Enabled {
		t.Fatalf("expected remote daemon.iroh.enabled=true")
	}

	// 3. --transport iroh registers the live ticket as the primary transport.
	resPrimary, err := b.Run(context.Background(), Options{
		SSHTarget:  "linux-box",
		Transport:  "iroh",
		Port:       7420,
		UseSystemd: true,
		SkipVerify: true,
		ConfigPath: cfgPath,
	})
	if err != nil {
		t.Fatalf("Bootstrap --transport iroh failed: %v", err)
	}
	if resPrimary.Transport != "iroh" || resPrimary.Address != fakeTicket {
		t.Fatalf("expected primary iroh transport with ticket, got %s %s", resPrimary.Transport, resPrimary.Address)
	}
}

func TestBootstrapSecurityValidations(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.json")
	fakeBin := filepath.Join(tmpDir, "fleet-linux-amd64")
	if err := os.WriteFile(fakeBin, []byte("ELF"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Path traversal in targetOS / targetArch must be rejected.
	if _, _, err := ResolveOrBuildBinaryForVersion(context.Background(), "../../etc", "amd64", ""); err == nil {
		t.Fatalf("expected error for traversal targetOS")
	}
	if _, _, err := ResolveOrBuildBinaryForVersion(context.Background(), "linux", "../evil", ""); err == nil {
		t.Fatalf("expected error for traversal targetArch")
	}

	sshMock := &fakeSSH{
		probeOut: "OS=linux\nARCH=x86_64\nHOST=box\nLAN_IP=192.168.1.50\nTS_IP=\nHAS_SYSTEMD=0\n",
	}
	b := &Bootstrapper{
		SSH:  sshMock,
		Logf: func(string, ...any) {},
		BuildBinary: func(context.Context, string, string) (string, func(), error) {
			return fakeBin, func() {}, nil
		},
	}

	// 2. Reject newline injection in TSAuthKey (prevents tsnet.env directive injection).
	if _, err := b.Run(context.Background(), Options{
		SSHTarget:   "box",
		EnableTSNet: true,
		TSAuthKey:   "tskey-abc\nPATH=/tmp/evil",
		ConfigPath:  cfgPath,
	}); err == nil || !strings.Contains(err.Error(), "newline") {
		t.Fatalf("expected newline rejection for TSAuthKey, got %v", err)
	}

	// 3. Reject newline injection in Address (prevents systemd unit ExecStart injection).
	if _, err := b.Run(context.Background(), Options{
		SSHTarget:  "box",
		Address:    "http://192.168.1.50:7420\nExecStartPre=/bin/sh -c evil",
		ConfigPath: cfgPath,
	}); err == nil || !strings.Contains(err.Error(), "newline") {
		t.Fatalf("expected newline rejection for Address, got %v", err)
	}

	// 4. Verify nohup script uses [f]leet bracket pattern and atomic config temp write.
	if _, err := b.Run(context.Background(), Options{
		SSHTarget:  "box",
		UseSystemd: false,
		SkipVerify: true,
		ConfigPath: cfgPath,
	}); err != nil {
		t.Fatalf("nohup bootstrap failed: %v", err)
	}
	allScripts := strings.Join(sshMock.scripts, "\n")
	if !strings.Contains(allScripts, "[f]leet daemon") {
		t.Fatalf("expected bracketed [f]leet daemon in pkill script")
	}
	if !strings.Contains(allScripts, "config.json.tmp.$$") {
		t.Fatalf("expected atomic temp-file write for remote config.json")
	}

	// 5. Headscale control_url propagates to remote and local config and invalid schemes fail.
	if _, err := b.Run(context.Background(), Options{
		SSHTarget:       "box",
		TSNetControlURL: "ftp://bad.example.com",
		ConfigPath:      cfgPath,
	}); err == nil {
		t.Fatalf("expected invalid control_url scheme to be rejected")
	}
	resHS, err := b.Run(context.Background(), Options{
		SSHTarget:       "box",
		TSNetControlURL: "https://headscale.example.com/",
		UseSystemd:      false,
		SkipVerify:      true,
		ConfigPath:      cfgPath,
	})
	if err != nil {
		t.Fatalf("Headscale bootstrap failed: %v", err)
	}
	if !resHS.TSNetEnabled {
		t.Fatalf("expected TSNetControlURL to auto-enable TSNet")
	}
	var remoteHS config.Config
	if err := json.Unmarshal(sshMock.uploadedCfg, &remoteHS); err != nil {
		t.Fatal(err)
	}
	if remoteHS.Daemon.TSNet.ControlURL != "https://headscale.example.com" {
		t.Fatalf("remote ControlURL = %q, want https://headscale.example.com", remoteHS.Daemon.TSNet.ControlURL)
	}
	localHS, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if localHS.Daemon.TSNet.ControlURL != "https://headscale.example.com" {
		t.Fatalf("local ControlURL = %q, want https://headscale.example.com", localHS.Daemon.TSNet.ControlURL)
	}
	if got := ExtractTailscaleAuthURL("visit https://headscale.example.com/register/nodekey:abc123 to auth"); got != "https://headscale.example.com/register/nodekey:abc123" {
		t.Fatalf("ExtractTailscaleAuthURL Headscale = %q", got)
	}
}
