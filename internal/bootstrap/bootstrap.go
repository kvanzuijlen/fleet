package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/fleet"
	"github.com/kvanzuijlen/fleet/internal/release"
	"github.com/kvanzuijlen/fleet/internal/transport"
	"github.com/kvanzuijlen/fleet/internal/version"
)

// Options controls `fleet bootstrap`.
type Options struct {
	SSHTarget       string   // SSH host alias or user@host
	NodeName        string   // optional peer name (defaults to host part of SSHTarget)
	Transport       string   // "lan" (default), "tailscale", "tsnet", or "iroh"
	EnableTSNet     bool     // enable embedded tsnet on remote daemon + register LAN->tsnet auto-failover
	EnableIroh      bool     // enable pure-P2P Iroh (dumbpipe) on remote daemon + register LAN->iroh auto-failover
	TSNetHost       string   // optional Tailnet hostname for embedded tsnet (defaults to "<name>-fleet")
	TSNetControlURL string   // optional self-hosted Headscale control server URL (e.g. https://headscale.example.com)
	TSAuthKey       string   // optional Tailscale/Headscale auth key (defaults to TS_AUTHKEY env var)
	Port            int      // default 7420
	Address         string   // optional explicit http://ip:port override
	Tags            []string // tags for the remote node
	UseSystemd      bool     // install systemd --user unit on Linux when available
	BinaryPath      string   // optional explicit path to target binary
	TargetVersion   string   // optional GitHub release tag to deploy
	Repo            string   // optional GitHub owner/repo override for TargetVersion
	ConfigPath      string   // local fleet config path
	SSHBinary       string   // defaults to "ssh"
	SkipVerify      bool     // skip live HTTP probe after starting daemon
}

// RemoteInfo holds probed metadata from the target host over SSH.
type RemoteInfo struct {
	OS          string
	Arch        string
	Hostname    string
	LANIP       string
	TailscaleIP string
	HasSystemd  bool
	HasDumbpipe bool
}

// Result summarizes what bootstrap installed and verified.
type Result struct {
	NodeName          string
	Transport         string
	Address           string
	FallbackTransport string
	FallbackAddress   string
	RemoteOS          string
	RemoteArch        string
	BinaryUsed        string
	ServiceMode       string // "systemd-user" or "nohup"
	TSNetEnabled      bool
	TSNetControlURL   string // Headscale / custom control server URL when configured
	TSNetAuthKeySent  bool
	TSNetAuthURL      string // interactive Tailscale login URL when node needs login
	TSNetIP           string // assigned Tailscale IP once BackendState == "Running"
	IrohEnabled       bool
	IrohTicket        string // live Iroh node ticket when --iroh is enabled
	Verified          bool
	VerifyErr         string
	Manifest          *fleet.CapabilityManifest
}

// SSHRunner abstracts remote command execution for testability.
type SSHRunner interface {
	Run(ctx context.Context, target, script string, stdin []byte) (stdout, stderr string, err error)
}

type execSSHRunner struct {
	bin string
}

func (e execSSHRunner) Run(ctx context.Context, target, script string, stdin []byte) (string, string, error) {
	bin := e.bin
	if bin == "" {
		bin = "ssh"
	}
	cmd := exec.CommandContext(ctx, bin,
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"--", target, script,
	)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return out.String(), errBuf.String(), err
}

// Bootstrapper orchestrates zero-touch daemon deployment to an SSH-reachable host.
type Bootstrapper struct {
	SSH           SSHRunner
	VerifyFn      func(ctx context.Context, peer fleet.Node) (fleet.CapabilityManifest, error)
	TSNetStatusFn func(ctx context.Context, peer fleet.Node) (fleet.TSNetStatus, error)
	IrohStatusFn  func(ctx context.Context, peer fleet.Node) (fleet.IrohStatus, error)
	Logf          func(format string, args ...any)
	BuildBinary   func(ctx context.Context, targetOS, targetArch string) (string, func(), error)
}

// New creates a production Bootstrapper.
func New(sshBin string, logf func(string, ...any)) *Bootstrapper {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	b := &Bootstrapper{
		SSH:  execSSHRunner{bin: sshBin},
		Logf: logf,
	}
	b.VerifyFn = func(ctx context.Context, peer fleet.Node) (fleet.CapabilityManifest, error) {
		var tr transport.Transport
		if peer.Transport == "tailscale" {
			tr = transport.NewTailscale()
		} else {
			tr = transport.NewLAN()
		}
		return tr.Probe(ctx, peer)
	}
	b.TSNetStatusFn = func(ctx context.Context, peer fleet.Node) (fleet.TSNetStatus, error) {
		return transport.NewLAN().TSNetStatus(ctx, peer)
	}
	b.IrohStatusFn = func(ctx context.Context, peer fleet.Node) (fleet.IrohStatus, error) {
		return transport.NewLAN().IrohStatus(ctx, peer)
	}
	b.BuildBinary = ResolveOrBuildBinary
	return b
}

// Run executes the bootstrap pipeline: probes the remote host over SSH, uploads the matching
// binary and config, starts the daemon, saves the peer locally, and verifies reachability.
func (b *Bootstrapper) Run(ctx context.Context, opts Options) (*Result, error) {
	if strings.TrimSpace(opts.SSHTarget) == "" {
		return nil, fmt.Errorf("ssh target is required")
	}
	if opts.Port <= 0 {
		opts.Port = 7420
	}
	if opts.Transport == "" {
		opts.Transport = "lan"
	}
	if opts.Transport == "tsnet" || strings.TrimSpace(opts.TSNetControlURL) != "" {
		opts.EnableTSNet = true
	}
	if opts.Transport == "iroh" {
		opts.EnableIroh = true
	}
	if opts.Transport != "lan" && opts.Transport != "tailscale" && opts.Transport != "tsnet" && opts.Transport != "iroh" {
		return nil, fmt.Errorf("bootstrap transport must be 'lan', 'tailscale', 'tsnet', or 'iroh', got %q", opts.Transport)
	}
	if opts.NodeName == "" {
		opts.NodeName = defaultNodeName(opts.SSHTarget)
	}
	if opts.EnableTSNet && opts.TSNetHost == "" {
		opts.TSNetHost = transport.SanitizeTSHostname(opts.NodeName + "-fleet")
	}
	if opts.EnableTSNet && opts.TSAuthKey == "" {
		opts.TSAuthKey = strings.TrimSpace(os.Getenv("TS_AUTHKEY"))
	}
	if strings.ContainsAny(opts.TSAuthKey, "\r\n") {
		return nil, fmt.Errorf("TS_AUTHKEY must not contain newline characters")
	}

	// 1. Load local config and ensure a shared fleet token exists.
	localCfg, err := config.Load(opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	if localCfg.Daemon.Token == "" {
		tok, err := config.GenerateToken()
		if err != nil {
			return nil, fmt.Errorf("generate fleet token: %w", err)
		}
		localCfg.Daemon.Token = tok
	}
	if opts.EnableTSNet {
		rawControlURL := strings.TrimSpace(opts.TSNetControlURL)
		if rawControlURL == "" {
			rawControlURL = strings.TrimSpace(localCfg.Daemon.TSNet.ControlURL)
		}
		if rawControlURL == "" {
			rawControlURL = strings.TrimSpace(os.Getenv("FLEET_TSNET_CONTROL_URL"))
		}
		if rawControlURL == "" {
			rawControlURL = strings.TrimSpace(os.Getenv("TS_CONTROL_URL"))
		}
		validControlURL, err := transport.ValidateControlURL(rawControlURL)
		if err != nil {
			return nil, err
		}
		opts.TSNetControlURL = validControlURL
		if validControlURL != "" && localCfg.Daemon.TSNet.ControlURL == "" {
			localCfg.Daemon.TSNet.ControlURL = validControlURL
		}
	}

	// 2. Probe remote OS/arch/IP/systemd over SSH.
	b.Logf("Probing %s over SSH...", opts.SSHTarget)
	info, err := b.probeRemote(ctx, opts.SSHTarget)
	if err != nil {
		return nil, err
	}
	b.Logf("Detected %s (%s/%s, lan=%s, tailscale=%s, systemd=%v, dumbpipe=%v)",
		info.Hostname, info.OS, info.Arch, info.LANIP, info.TailscaleIP, info.HasSystemd, info.HasDumbpipe)

	if opts.EnableIroh && !info.HasDumbpipe {
		return nil, fmt.Errorf("requested --iroh on %q, but `dumbpipe` was not found there (install on remote first: `curl -sL https://www.dumbpipe.dev/install.sh | sh` or `cargo install dumbpipe`)", opts.SSHTarget)
	}

	addr, err := resolvePeerAddress(ctx, opts, info)
	if err != nil {
		return nil, err
	}
	if strings.ContainsAny(addr, "\r\n") {
		return nil, fmt.Errorf("peer address %q must not contain newline characters", addr)
	}

	// 3. Resolve matching binary.
	binPath := opts.BinaryPath
	cleanup := func() {}
	if binPath == "" {
		b.Logf("Resolving fleet binary for %s/%s...", info.OS, info.Arch)
		if opts.TargetVersion != "" || opts.Repo != "" {
			binPath, cleanup, err = ResolveOrBuildBinaryForRelease(ctx, info.OS, info.Arch, opts.TargetVersion, opts.Repo)
		} else {
			binPath, cleanup, err = b.BuildBinary(ctx, info.OS, info.Arch)
		}
		if err != nil {
			return nil, err
		}
	}
	defer cleanup()

	// 4 & 5. Upload binary, write remote config, and write tsnet.env if needed.
	remoteCfg, authKeySent, err := b.uploadAndConfigure(ctx, opts, info, binPath, localCfg.Daemon.Token)
	if err != nil {
		return nil, err
	}

	// 6. Start or restart fleet daemon on remote host.
	serviceMode, err := b.startRemoteDaemon(ctx, opts, info, addr)
	if err != nil {
		return nil, err
	}

	// 7. Save peer in local config (with automatic LAN -> tsnet failover when --tsnet is enabled).
	primaryTr := opts.Transport
	primaryAddr := addr
	fallbackTr := ""
	fallbackAddr := ""
	if opts.EnableTSNet {
		tsAddr := fmt.Sprintf("http://%s:%d", opts.TSNetHost, opts.Port)
		if opts.Transport == "tsnet" {
			primaryTr = "tsnet"
			primaryAddr = tsAddr
		} else {
			fallbackTr = "tsnet"
			fallbackAddr = tsAddr
		}
	}

	peerCfg := config.PeerConfig{
		Name:              opts.NodeName,
		Transport:         primaryTr,
		Address:           primaryAddr,
		FallbackTransport: fallbackTr,
		FallbackAddress:   fallbackAddr,
		SSHTarget:         opts.SSHTarget,
		Token:             localCfg.Daemon.Token,
		Tags:              remoteCfg.Tags,
		OSHint:            info.OS,
		ArchHint:          info.Arch,
	}
	localCfg.UpsertPeer(peerCfg)
	if err := config.Save(opts.ConfigPath, localCfg); err != nil {
		return nil, fmt.Errorf("save local config: %w", err)
	}

	res := &Result{
		NodeName:          opts.NodeName,
		Transport:         primaryTr,
		Address:           primaryAddr,
		FallbackTransport: fallbackTr,
		FallbackAddress:   fallbackAddr,
		RemoteOS:          info.OS,
		RemoteArch:        info.Arch,
		BinaryUsed:        binPath,
		ServiceMode:       serviceMode,
		TSNetEnabled:      opts.EnableTSNet,
		TSNetControlURL:   opts.TSNetControlURL,
		TSNetAuthKeySent:  authKeySent,
		IrohEnabled:       opts.EnableIroh,
	}

	// 8. Verify live daemon reachability with short retry window (via LAN/Tailscale HTTP when available).
	lanProbeAddr := addr
	if lanProbeAddr == "" && info.LANIP != "" {
		lanProbeAddr = fmt.Sprintf("http://%s:%d", info.LANIP, opts.Port)
	}
	if !opts.SkipVerify && primaryTr != "iroh" && primaryAddr != "" && b.VerifyFn != nil {
		b.Logf("Verifying daemon at %s...", primaryAddr)
		peerNode := fleet.Node{
			Name:      opts.NodeName,
			Transport: primaryTr,
			Address:   primaryAddr,
			Token:     localCfg.Daemon.Token,
		}
		var lastErr error
	verifyLoop:
		for range 5 {
			m, err := b.VerifyFn(ctx, peerNode)
			if err == nil {
				res.Verified = true
				res.Manifest = &m
				lastErr = nil
				break
			}
			lastErr = err
			select {
			case <-ctx.Done():
				lastErr = ctx.Err()
				break verifyLoop
			case <-time.After(600 * time.Millisecond):
			}
		}
		if lastErr != nil {
			res.VerifyErr = lastErr.Error()
		}
	}

	// 9. When --tsnet was enabled, poll remote GET /v1/tsnet/status (with SSH log fallback).
	if opts.EnableTSNet {
		b.Logf("Waiting for embedded tsnet status / login link...")
		peerNode := fleet.Node{
			Name:      opts.NodeName,
			Transport: primaryTr,
			Address:   primaryAddr,
			Token:     localCfg.Daemon.Token,
		}
		authURL, tsIP := b.waitForTSNetInfo(ctx, peerNode, opts.SSHTarget, serviceMode, res.Verified)
		res.TSNetAuthURL = authURL
		res.TSNetIP = tsIP
	}

	// 10. When --iroh was enabled, poll GET /v1/iroh/status (with SSH log fallback) for the live ticket.
	if opts.EnableIroh {
		b.Logf("Waiting for Iroh P2P node ticket...")
		statusNode := fleet.Node{
			Name:      opts.NodeName,
			Transport: "lan",
			Address:   lanProbeAddr,
			Token:     localCfg.Daemon.Token,
		}
		ticket := b.waitForIrohTicket(ctx, statusNode, opts.SSHTarget, serviceMode, lanProbeAddr != "")
		res.IrohTicket = ticket
		if ticket != "" {
			if opts.Transport == "iroh" {
				peerCfg.Transport = "iroh"
				peerCfg.Address = ticket
				res.Transport = "iroh"
				res.Address = ticket
			} else if peerCfg.FallbackTransport == "" {
				peerCfg.FallbackTransport = "iroh"
				peerCfg.FallbackAddress = ticket
				res.FallbackTransport = "iroh"
				res.FallbackAddress = ticket
			}
			localCfg.UpsertPeer(peerCfg)
			if err := config.Save(opts.ConfigPath, localCfg); err != nil {
				return nil, fmt.Errorf("save local config with iroh ticket: %w", err)
			}
		}
	}

	return res, nil
}

func (b *Bootstrapper) uploadAndConfigure(ctx context.Context, opts Options, info RemoteInfo, binPath, sharedToken string) (*config.Config, bool, error) {
	binBytes, err := os.ReadFile(binPath)
	if err != nil {
		return nil, false, fmt.Errorf("read binary %s: %w", binPath, err)
	}

	b.Logf("Uploading %s (%.1f MiB) to %s:~/.local/bin/fleet...", filepath.Base(binPath), float64(len(binBytes))/(1024*1024), opts.SSHTarget)
	uploadScript := `mkdir -p "$HOME/.local/bin" "$HOME/.config/fleet" "$HOME/.cache/fleet" && cat > "$HOME/.local/bin/fleet.tmp.$$" && chmod 755 "$HOME/.local/bin/fleet.tmp.$$" && mv -f "$HOME/.local/bin/fleet.tmp.$$" "$HOME/.local/bin/fleet"`
	if _, stderr, err := b.SSH.Run(ctx, opts.SSHTarget, uploadScript, binBytes); err != nil {
		return nil, false, fmt.Errorf("upload fleet binary: %w: %s", err, strings.TrimSpace(stderr))
	}

	remoteCfg := config.Default()
	remoteCfg.NodeName = opts.NodeName
	remoteCfg.Tags = append([]string(nil), opts.Tags...)
	if !slices.Contains(remoteCfg.Tags, info.OS) && info.OS != "" {
		remoteCfg.Tags = append(remoteCfg.Tags, info.OS)
	}
	remoteCfg.Daemon.ListenAddr = fmt.Sprintf("0.0.0.0:%d", opts.Port)
	remoteCfg.Daemon.Token = "" // stored in ~/.config/fleet/secrets.env (0600) so config.json stays secret-free
	remoteCfg.Daemon.WorkRoot = ""
	if opts.EnableTSNet {
		remoteCfg.Daemon.TSNet = config.TSNetConfig{
			Enabled:    true,
			Hostname:   opts.TSNetHost,
			AuthKeyEnv: "TS_AUTHKEY",
			Port:       opts.Port,
			ControlURL: opts.TSNetControlURL,
		}
	}
	if opts.EnableIroh {
		remoteCfg.Daemon.Iroh = config.IrohConfig{
			Enabled: true,
		}
	}

	cfgBytes, err := json.MarshalIndent(remoteCfg, "", "  ")
	if err != nil {
		return nil, false, err
	}
	cfgBytes = append(cfgBytes, '\n')

	b.Logf("Writing remote config ~/.config/fleet/config.json and secrets.env (0600)...")
	cfgScript := `umask 077 && mkdir -p "$HOME/.config/fleet" && cat > "$HOME/.config/fleet/config.json.tmp.$$" && mv -f "$HOME/.config/fleet/config.json.tmp.$$" "$HOME/.config/fleet/config.json"`
	if _, stderr, err := b.SSH.Run(ctx, opts.SSHTarget, cfgScript, cfgBytes); err != nil {
		return nil, false, fmt.Errorf("write remote config: %w: %s", err, strings.TrimSpace(stderr))
	}

	secBody := fmt.Sprintf("# Managed by fleet — keep private (0600, never commit or sync)\nFLEET_DAEMON_TOKEN=%s\n", sharedToken)
	secScript := `umask 077 && mkdir -p "$HOME/.config/fleet" && cat > "$HOME/.config/fleet/secrets.env.tmp.$$" && mv -f "$HOME/.config/fleet/secrets.env.tmp.$$" "$HOME/.config/fleet/secrets.env"`
	if _, stderr, err := b.SSH.Run(ctx, opts.SSHTarget, secScript, []byte(secBody)); err != nil {
		return nil, false, fmt.Errorf("write remote secrets.env: %w: %s", err, strings.TrimSpace(stderr))
	}

	authKeySent := false
	if opts.EnableTSNet && opts.TSAuthKey != "" {
		b.Logf("Writing TS_AUTHKEY to remote ~/.config/fleet/tsnet.env (0600)...")
		envBody := fmt.Sprintf("TS_AUTHKEY=%s\n", opts.TSAuthKey)
		envScript := `umask 077 && mkdir -p "$HOME/.config/fleet" && cat > "$HOME/.config/fleet/tsnet.env.tmp.$$" && mv -f "$HOME/.config/fleet/tsnet.env.tmp.$$" "$HOME/.config/fleet/tsnet.env"`
		if _, stderr, err := b.SSH.Run(ctx, opts.SSHTarget, envScript, []byte(envBody)); err != nil {
			return nil, false, fmt.Errorf("write remote tsnet.env: %w: %s", err, strings.TrimSpace(stderr))
		}
		authKeySent = true
	}
	return remoteCfg, authKeySent, nil
}

func (b *Bootstrapper) startRemoteDaemon(ctx context.Context, opts Options, info RemoteInfo, addr string) (string, error) {
	if opts.UseSystemd && info.OS == "linux" && info.HasSystemd {
		b.Logf("Installing & starting systemd --user service (fleet.service)...")
		unit := RenderSystemdUnit(opts.Port, addr)
		systemdScript := `mkdir -p "$HOME/.config/systemd/user" && cat > "$HOME/.config/systemd/user/fleet.service.tmp.$$" && mv -f "$HOME/.config/systemd/user/fleet.service.tmp.$$" "$HOME/.config/systemd/user/fleet.service" && systemctl --user daemon-reload && systemctl --user enable fleet.service && systemctl --user restart fleet.service && (loginctl enable-linger "$USER" >/dev/null 2>&1 || true)`
		if _, stderr, err := b.SSH.Run(ctx, opts.SSHTarget, systemdScript, []byte(unit)); err != nil {
			b.Logf("systemd --user failed (%s); falling back to background nohup daemon...", strings.TrimSpace(stderr))
		} else {
			return "systemd-user", nil
		}
	}

	b.Logf("Starting remote fleet daemon in background (nohup)...")
	advFlag := ""
	if addr != "" {
		advFlag = fmt.Sprintf(" --advertise %s", transport.ShellQuote(addr))
	}
	// Bracket [f] avoids pkill -f matching the SSH shell running this script.
	nohupScript := fmt.Sprintf(`pkill -f "$HOME/.local/bin/[f]leet daemon" >/dev/null 2>&1 || true
umask 077
mkdir -p "$HOME/.cache/fleet"
nohup "$HOME/.local/bin/fleet" daemon --listen 0.0.0.0:%d%s </dev/null >"$HOME/.cache/fleet/daemon.log" 2>&1 &
sleep 0.3`, opts.Port, advFlag)
	if _, stderr, err := b.SSH.Run(ctx, opts.SSHTarget, nohupScript, nil); err != nil {
		return "", fmt.Errorf("start remote daemon: %w: %s", err, strings.TrimSpace(stderr))
	}
	return "nohup", nil
}

// ExtractTailscaleAuthURL returns the last Tailscale login URL found in daemon log text.
func ExtractTailscaleAuthURL(logText string) string {
	matches := transport.TSNetAuthURLRe.FindAllString(logText, -1)
	if len(matches) == 0 {
		return ""
	}
	return matches[len(matches)-1]
}

func (b *Bootstrapper) pollRemoteLogs(ctx context.Context, sshTarget, serviceMode string, attempts int, interval time.Duration, extract func(string) string) string {
	script := `tail -n 60 "$HOME/.cache/fleet/daemon.log" 2>/dev/null || true`
	if serviceMode == "systemd-user" {
		script = `journalctl --user -u fleet -n 50 --no-pager 2>/dev/null || true`
	}
	for range attempts {
		out, _, err := b.SSH.Run(ctx, sshTarget, script, nil)
		if err == nil {
			if val := extract(out); val != "" {
				return val
			}
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(interval):
		}
	}
	return ""
}

func (b *Bootstrapper) waitForTSNetInfo(ctx context.Context, peer fleet.Node, sshTarget, serviceMode string, httpVerified bool) (authURL, tsIP string) {
	if httpVerified && b.TSNetStatusFn != nil {
		for range 25 {
			st, err := b.TSNetStatusFn(ctx, peer)
			if err == nil {
				if st.AuthURL != "" {
					return st.AuthURL, ""
				}
				if st.BackendState == "Running" {
					return "", st.TailscaleIP
				}
			}
			select {
			case <-ctx.Done():
				return "", ""
			case <-time.After(600 * time.Millisecond):
			}
		}
	}
	return b.pollRemoteLogs(ctx, sshTarget, serviceMode, 15, 700*time.Millisecond, ExtractTailscaleAuthURL), ""
}

func (b *Bootstrapper) waitForIrohTicket(ctx context.Context, peer fleet.Node, sshTarget, serviceMode string, httpReachable bool) string {
	if httpReachable && b.IrohStatusFn != nil {
		for range 15 {
			st, err := b.IrohStatusFn(ctx, peer)
			if err == nil && st.Ticket != "" {
				return st.Ticket
			}
			select {
			case <-ctx.Done():
				return ""
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	return b.pollRemoteLogs(ctx, sshTarget, serviceMode, 12, 600*time.Millisecond, transport.ExtractIrohTicket)
}

func (b *Bootstrapper) probeRemote(ctx context.Context, target string) (RemoteInfo, error) {
	script := `
export PATH="$PATH:/usr/local/bin:/usr/sbin:/sbin"
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m)
HOST=$(hostname)
LAN_IP=""
if command -v ip >/dev/null 2>&1; then
  LAN_IP=$(ip route get 1.1.1.1 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i=="src"){print $(i+1); exit}}')
fi
if [ -z "$LAN_IP" ] && command -v hostname >/dev/null 2>&1; then
  LAN_IP=$(hostname -I 2>/dev/null | awk '{print $1}')
fi
if [ -z "$LAN_IP" ] && command -v ipconfig >/dev/null 2>&1; then
  LAN_IP=$(ipconfig getifaddr en0 2>/dev/null || ipconfig getifaddr en1 2>/dev/null || true)
fi
TS_IP=""
if command -v tailscale >/dev/null 2>&1; then
  TS_IP=$(tailscale ip -4 2>/dev/null | head -n 1)
fi
if [ -z "$TS_IP" ] && command -v ip >/dev/null 2>&1; then
  TS_IP=$(ip -4 -o addr show tailscale0 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | head -n 1)
fi
if [ -z "$TS_IP" ] && command -v docker >/dev/null 2>&1; then
  TS_CID=$(docker ps --format '{{.ID}} {{.Image}} {{.Names}}' 2>/dev/null | grep -i tailscale | awk '{print $1}' | head -n 1)
  if [ -n "$TS_CID" ]; then
    TS_IP=$(docker exec "$TS_CID" tailscale ip -4 2>/dev/null | head -n 1)
  fi
fi
HAS_SYSTEMD=0
if command -v systemctl >/dev/null 2>&1 && systemctl --user status >/dev/null 2>&1; then
  HAS_SYSTEMD=1
fi
HAS_DUMBPIPE=0
if PATH="$HOME/.local/bin:$HOME/.cargo/bin:$PATH" command -v dumbpipe >/dev/null 2>&1; then
  HAS_DUMBPIPE=1
fi
printf 'OS=%s\nARCH=%s\nHOST=%s\nLAN_IP=%s\nTS_IP=%s\nHAS_SYSTEMD=%s\nHAS_DUMBPIPE=%s\n' "$OS" "$ARCH" "$HOST" "$LAN_IP" "$TS_IP" "$HAS_SYSTEMD" "$HAS_DUMBPIPE"
`
	out, stderr, err := b.SSH.Run(ctx, target, script, nil)
	if err != nil {
		return RemoteInfo{}, fmt.Errorf("ssh probe %s: %w: %s", target, err, strings.TrimSpace(stderr))
	}
	var info RemoteInfo
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "OS":
			info.OS = transport.NormalizeOS(v)
		case "ARCH":
			info.Arch = transport.NormalizeArch(v)
		case "HOST":
			info.Hostname = v
		case "LAN_IP":
			info.LANIP = v
		case "TS_IP":
			info.TailscaleIP = v
		case "HAS_SYSTEMD":
			info.HasSystemd = (v == "1")
		case "HAS_DUMBPIPE":
			info.HasDumbpipe = (v == "1")
		}
	}
	if info.OS == "" || info.Arch == "" {
		return RemoteInfo{}, fmt.Errorf("failed to determine remote OS/arch from %s (got %q)", target, out)
	}
	return info, nil
}

// RenderSystemdUnit returns the systemd --user unit file for running `fleet daemon`.
func RenderSystemdUnit(port int, advertiseAddr string) string {
	execStart := fmt.Sprintf("%%h/.local/bin/fleet daemon --listen 0.0.0.0:%d", port)
	if advertiseAddr != "" {
		execStart += fmt.Sprintf(" --advertise %s", advertiseAddr)
	}
	return fmt.Sprintf(`[Unit]
Description=fleet cross-host AI device daemon
After=network-online.target

[Service]
Type=simple
Environment=PATH=%%h/.local/share/mise/shims:%%h/.local/bin:%%h/.cargo/bin:%%h/go/bin:/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin
EnvironmentFile=-%%h/.config/fleet/tsnet.env
ExecStart=%s
Restart=always
RestartSec=2

[Install]
WantedBy=default.target
`, execStart)
}

func resolvePeerAddress(ctx context.Context, opts Options, info RemoteInfo) (string, error) {
	if strings.TrimSpace(opts.Address) != "" {
		addr := strings.TrimSpace(opts.Address)
		if !strings.HasPrefix(addr, "http://") && !strings.HasPrefix(addr, "https://") {
			addr = "http://" + addr
		}
		return addr, nil
	}
	if opts.Transport == "tsnet" {
		host := opts.TSNetHost
		if host == "" {
			host = transport.SanitizeTSHostname(opts.NodeName + "-fleet")
		}
		return fmt.Sprintf("http://%s:%d", host, opts.Port), nil
	}
	if opts.Transport == "iroh" {
		if info.LANIP != "" {
			return fmt.Sprintf("http://%s:%d", info.LANIP, opts.Port), nil
		}
		return "", nil
	}
	if opts.Transport == "tailscale" {
		if info.TailscaleIP != "" {
			return fmt.Sprintf("http://%s:%d", info.TailscaleIP, opts.Port), nil
		}
		// Fallback: query local `tailscale status --json` for a peer matching node/hostname/ssh target.
		if peers, err := transport.DiscoverTailscalePeers(ctx); err == nil {
			wantNames := []string{
				strings.ToLower(opts.NodeName),
				strings.ToLower(info.Hostname),
				strings.ToLower(defaultNodeName(opts.SSHTarget)),
			}
			for _, p := range peers {
				if p.IP == "" {
					continue
				}
				ph := strings.ToLower(p.HostName)
				pd := strings.ToLower(p.DNSName)
				for _, w := range wantNames {
					if w != "" && (ph == w || pd == w || strings.HasPrefix(pd, w+".")) {
						return fmt.Sprintf("http://%s:%d", p.IP, opts.Port), nil
					}
				}
			}
		}
		return "", fmt.Errorf("requested --transport tailscale, but no Tailscale IPv4 address was detected on %q (is tailscale running there? Or pass --address http://<ts-ip>:%d or --transport lan)", opts.SSHTarget, opts.Port)
	}

	var host string
	switch {
	case info.LANIP != "":
		host = info.LANIP
	case info.TailscaleIP != "":
		host = info.TailscaleIP
	default:
		host = defaultNodeName(opts.SSHTarget)
	}
	return fmt.Sprintf("http://%s:%d", host, opts.Port), nil
}

// ResolveOrBuildBinary locates a fleet binary matching the running version for targetOS/targetArch:
//  1. Same OS/arch -> current executable.
//  2. Local prebuilt sibling `fleet-<os>-<arch>` (for dev builds or offline setups).
//  3. Tagged release build (version.IsRelease()) -> downloads & SHA-256 verifies the exact same
//     release tag from GitHub Releases (cached under ~/.cache/fleet/releases/<version>/).
//  4. Local `go build` cross-compile fallback when inside the source repository.
func ResolveOrBuildBinary(ctx context.Context, targetOS, targetArch string) (string, func(), error) {
	return ResolveOrBuildBinaryForRelease(ctx, targetOS, targetArch, "", "")
}

// ResolveOrBuildBinaryForVersion resolves a binary for targetOS/targetArch, preferring a specific
// GitHub Release tag when explicitTag != "" (or when the running binary is a tagged release).
func ResolveOrBuildBinaryForVersion(ctx context.Context, targetOS, targetArch, explicitTag string) (string, func(), error) {
	return ResolveOrBuildBinaryForRelease(ctx, targetOS, targetArch, explicitTag, "")
}

// ResolveOrBuildBinaryForRelease resolves a binary for targetOS/targetArch with optional release tag and repo override.
func ResolveOrBuildBinaryForRelease(ctx context.Context, targetOS, targetArch, explicitTag, repo string) (string, func(), error) {
	noop := func() {}
	targetOS = transport.NormalizeOS(targetOS)
	targetArch = transport.NormalizeArch(targetArch)
	if err := release.ValidateTargetOSArch(targetOS, targetArch); err != nil {
		return "", noop, err
	}
	explicitTag = strings.TrimSpace(explicitTag)
	repo = strings.TrimSpace(repo)

	newReleaseClient := func() *release.Client {
		rc := release.NewClient()
		if repo != "" {
			rc.Repo = repo
		}
		return rc
	}

	// 0. If caller explicitly requested a release tag (e.g. `fleet upgrade --version v0.3.0`), download it from GitHub.
	if explicitTag != "" {
		rc := newReleaseClient()
		p, _, err := rc.DownloadBinary(ctx, explicitTag, targetOS, targetArch)
		if err != nil {
			return "", noop, fmt.Errorf("download release %s for %s/%s: %w", explicitTag, targetOS, targetArch, err)
		}
		return p, noop, nil
	}

	// 1. Same OS/arch as current binary -> upload ourselves!
	if targetOS == runtime.GOOS && targetArch == runtime.GOARCH {
		if exe, err := os.Executable(); err == nil {
			if st, err := os.Stat(exe); err == nil && st.Mode().IsRegular() {
				return exe, noop, nil
			}
		}
	}

	// 2. Look for prebuilt sibling binary `fleet-<os>-<arch>` next to executable (resolving symlinks!) or in ./bin/.
	name := fmt.Sprintf("fleet-%s-%s", targetOS, targetArch)
	var searchDirs []string
	if exe, err := os.Executable(); err == nil {
		searchDirs = append(searchDirs, filepath.Dir(exe))
		if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != exe {
			searchDirs = append(searchDirs, filepath.Dir(resolved))
		}
	}
	if wd, err := os.Getwd(); err == nil {
		searchDirs = append(searchDirs, wd, filepath.Join(wd, "bin"))
	}
	for _, dir := range searchDirs {
		cand := filepath.Join(dir, name)
		if st, err := os.Stat(cand); err == nil && st.Mode().IsRegular() {
			return cand, noop, nil
		}
	}

	// 3. When running a tagged GitHub release (e.g. v0.3.0), download the exact matching release asset.
	var ghErr error
	if version.IsRelease() {
		rc := newReleaseClient()
		if p, _, err := rc.DownloadBinary(ctx, version.Version, targetOS, targetArch); err == nil {
			return p, noop, nil
		} else {
			ghErr = err
		}
	}

	// 4. Auto cross-compile if `go` and the `cmd/fleet` source tree are nearby.
	var buildErr error
	if _, err := exec.LookPath("go"); err == nil {
		if srcRoot := findSourceRoot(searchDirs); srcRoot != "" {
			tmpDir, err := os.MkdirTemp("", "fleet-bootstrap-*")
			if err != nil {
				return "", noop, err
			}
			outPath := filepath.Join(tmpDir, name)
			buildArgs := []string{"build", "-ldflags=-s -w"}
			if transport.TSNetBuilt {
				buildArgs = append(buildArgs, "-tags", "tsnet")
			}
			buildArgs = append(buildArgs, "-o", outPath, "./cmd/fleet")
			cmd := exec.CommandContext(ctx, "go", buildArgs...)
			cmd.Dir = srcRoot
			cmd.Env = append(os.Environ(),
				"GOOS="+targetOS,
				"GOARCH="+targetArch,
				"CGO_ENABLED=0",
			)
			var errBuf bytes.Buffer
			cmd.Stderr = &errBuf
			if err := cmd.Run(); err == nil {
				return outPath, func() { _ = os.RemoveAll(tmpDir) }, nil
			} else {
				buildErr = fmt.Errorf("cross-compile %s/%s: %w: %s", targetOS, targetArch, err, strings.TrimSpace(errBuf.String()))
			}
			_ = os.RemoveAll(tmpDir)
		}
	}

	if buildErr != nil {
		return "", noop, buildErr
	}
	if ghErr != nil {
		return "", noop, fmt.Errorf("download GitHub release %s for %s/%s failed (%w) and no local binary/source found",
			version.Version, targetOS, targetArch, ghErr)
	}
	return "", noop, fmt.Errorf("no binary found for %s/%s; pass --binary or build with: GOOS=%s GOARCH=%s CGO_ENABLED=0 go build -o bin/%s ./cmd/fleet",
		targetOS, targetArch, targetOS, targetArch, name)
}

func findSourceRoot(dirs []string) string {
	for _, d := range dirs {
		cur := d
		for range 4 {
			if _, err := os.Stat(filepath.Join(cur, "go.mod")); err == nil {
				if _, err := os.Stat(filepath.Join(cur, "cmd", "fleet", "main.go")); err == nil {
					return cur
				}
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	return ""
}

func defaultNodeName(sshTarget string) string {
	s := strings.TrimSpace(sshTarget)
	if idx := strings.LastIndex(s, "@"); idx >= 0 {
		s = s[idx+1:]
	}
	if idx := strings.Index(s, ":"); idx >= 0 {
		s = s[:idx]
	}
	return s
}
