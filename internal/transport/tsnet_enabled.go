//go:build tsnet

package transport

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/fleet"
	"tailscale.com/tsnet"
)

// TSNetBuilt reports whether this binary includes embedded Tailscale (tsnet).
const TSNetBuilt = true

// TSNet is an embedded Tailscale client transport that lazily boots a lightweight
// in-process tsnet.Server on first use — allowing `fleet` to reach remote Tailnet peers
// even when the Tailscale app/daemon is stopped on both machines.
type TSNet struct {
	httpDelegate

	cfg      config.TSNetConfig
	nodeName string

	startMu sync.Mutex // serializes lazy tsnet.Server boot against the shared stateDir
	mu      sync.Mutex
	srv     *tsnet.Server
	lan     *LAN
}

// NewTSNet creates a lazy-initialized embedded Tailscale client transport.
func NewTSNet(cfg config.TSNetConfig, localNodeName string) *TSNet {
	t := &TSNet{
		cfg:      cfg,
		nodeName: localNodeName,
	}
	t.httpDelegate = httpDelegate{
		resolve: func(ctx context.Context, node fleet.Node) (*LAN, fleet.Node, error) {
			_, lan, err := t.ensureStarted(ctx, nil)
			if err != nil {
				return nil, fleet.Node{}, err
			}
			return lan, node, nil
		},
	}
	return t
}

func (t *TSNet) Name() string { return "tsnet" }

func (t *TSNet) Close() error {
	t.startMu.Lock()
	defer t.startMu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.srv != nil {
		err := t.srv.Close()
		t.srv = nil
		t.lan = nil
		return err
	}
	return nil
}

func (t *TSNet) ensureStarted(ctx context.Context, logOut io.Writer) (*tsnet.Server, *LAN, error) {
	t.mu.Lock()
	if t.srv != nil && t.lan != nil {
		srv, lan := t.srv, t.lan
		t.mu.Unlock()
		return srv, lan, nil
	}
	t.mu.Unlock()

	t.startMu.Lock()
	defer t.startMu.Unlock()

	t.mu.Lock()
	if t.srv != nil && t.lan != nil {
		srv, lan := t.srv, t.lan
		t.mu.Unlock()
		return srv, lan, nil
	}
	t.mu.Unlock()

	hostname := strings.TrimSpace(t.cfg.Hostname)
	if hostname == "" {
		base := strings.TrimSpace(t.nodeName)
		if base == "" {
			base = "fleet"
		}
		hostname = SanitizeTSHostname(base + "-client")
	}
	stateDir := strings.TrimSpace(t.cfg.StateDir)
	if stateDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil, fmt.Errorf("resolve home dir for tsnet state: %w", err)
		}
		stateDir = filepath.Join(home, ".config", "fleet", "tsnet", hostname)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("create tsnet state dir: %w", err)
	}

	authEnv := strings.TrimSpace(t.cfg.AuthKeyEnv)
	if authEnv == "" {
		authEnv = "TS_AUTHKEY"
	}
	controlURL, err := resolveTSNetControlURL(t.cfg)
	if err != nil {
		return nil, nil, err
	}

	srv := &tsnet.Server{
		Hostname:   hostname,
		Dir:        stateDir,
		AuthKey:    strings.TrimSpace(os.Getenv(authEnv)),
		ControlURL: controlURL,
	}
	if logOut != nil {
		srv.UserLogf = func(format string, args ...any) {
			fmt.Fprintf(logOut, "[tsnet] "+format+"\n", args...)
		}
	} else {
		srv.Logf = func(string, ...any) {}
		srv.UserLogf = func(format string, args ...any) {
			if strings.Contains(format, "http") || strings.Contains(format, "Auth") {
				fmt.Fprintf(os.Stderr, "[tsnet] "+format+"\n", args...)
			}
		}
	}

	upCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := srv.Up(upCtx); err != nil {
		_ = srv.Close()
		return nil, nil, fmt.Errorf("embedded tsnet startup (%s): %w (run `fleet tsnet-login` once or set TS_AUTHKEY)", hostname, err)
	}

	httpClient := srv.HTTPClient()
	lan := NewLAN()
	lan.name = "tsnet"
	lan.SetHTTPClient(httpClient)

	t.mu.Lock()
	t.srv = srv
	t.lan = lan
	t.mu.Unlock()
	return srv, lan, nil
}

// Login interactively authenticates the local embedded tsnet client identity and prints the auth URL to out.
func (t *TSNet) Login(ctx context.Context, out io.Writer) (string, error) {
	if out == nil {
		out = os.Stderr
	}
	srv, _, err := t.ensureStarted(ctx, out)
	if err != nil {
		return "", err
	}
	st, err := srv.Up(ctx)
	if err != nil {
		return "", err
	}
	var ip string
	if st != nil && len(st.TailscaleIPs) > 0 {
		ip = st.TailscaleIPs[0].String()
	}
	return ip, nil
}

// DialContext opens a TCP connection over the embedded Tailscale mesh (used by port forwarding).
func (t *TSNet) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	srv, _, err := t.ensureStarted(ctx, nil)
	if err != nil {
		return nil, err
	}
	return srv.Dial(ctx, network, addr)
}

// TunnelEndpoint returns the node paired with the embedded tsnet dialer for TCP port forwarding.
func (t *TSNet) TunnelEndpoint(_ context.Context, node fleet.Node) (fleet.Node, func(ctx context.Context, network, addr string) (net.Conn, error), error) {
	return node, t.DialContext, nil
}

// TSNetStatusFunc queries the live status of an embedded tsnet listener.
type TSNetStatusFunc func(ctx context.Context) fleet.TSNetStatus

// StartTSNetListener boots an embedded Tailscale node directly inside `fleet daemon`
// (no host Tailscale or Docker container required) and returns a Tailnet TCP listener,
// a Tailnet-routed HTTP client, and a live status query function.
func StartTSNetListener(_ context.Context, cfg config.TSNetConfig, defaultHostname string, logOut io.Writer) (net.Listener, *http.Client, TSNetStatusFunc, func() error, error) {
	hostname := strings.TrimSpace(cfg.Hostname)
	if hostname == "" {
		hostname = SanitizeTSHostname(defaultHostname + "-fleet")
	}
	if hostname == "" {
		hostname = "fleet-node"
	}
	stateDir := strings.TrimSpace(cfg.StateDir)
	if stateDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("resolve home dir for tsnet state: %w", err)
		}
		stateDir = filepath.Join(home, ".config", "fleet", "tsnet", hostname)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("create tsnet state dir: %w", err)
	}
	authEnv := strings.TrimSpace(cfg.AuthKeyEnv)
	if authEnv == "" {
		authEnv = "TS_AUTHKEY"
	}
	port := cfg.Port
	if port <= 0 {
		port = 7420
	}

	controlURL, err := resolveTSNetControlURL(cfg)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	var lastAuthURL atomic.Pointer[string]

	srv := &tsnet.Server{
		Hostname:   hostname,
		Dir:        stateDir,
		AuthKey:    strings.TrimSpace(os.Getenv(authEnv)),
		ControlURL: controlURL,
	}
	srv.Logf = func(string, ...any) {}
	if logOut == nil {
		logOut = os.Stderr
	}
	srv.UserLogf = func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		if u := TSNetAuthURLRe.FindString(msg); u != "" {
			uCopy := u
			lastAuthURL.Store(&uCopy)
		}
		fmt.Fprintf(logOut, "[tsnet] %s\n", msg)
	}

	ln, err := srv.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		_ = srv.Close()
		return nil, nil, nil, nil, fmt.Errorf("tsnet listen :%d: %w", port, err)
	}

	statusFn := func(ctx context.Context) fleet.TSNetStatus {
		out := fleet.TSNetStatus{
			Enabled:    true,
			Hostname:   hostname,
			ControlURL: controlURL,
		}
		var captured string
		if p := lastAuthURL.Load(); p != nil {
			captured = *p
		}

		lc, err := srv.LocalClient()
		if err == nil {
			sctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			st, stErr := lc.Status(sctx)
			cancel()
			if stErr == nil && st != nil {
				out.BackendState = st.BackendState
				if st.AuthURL != "" {
					out.AuthURL = st.AuthURL
				}
				if len(st.TailscaleIPs) > 0 {
					out.TailscaleIP = st.TailscaleIPs[0].String()
				}
			}
		}
		if out.AuthURL == "" && out.BackendState != "Running" && captured != "" {
			out.AuthURL = captured
		}
		return out
	}

	return ln, srv.HTTPClient(), statusFn, srv.Close, nil
}

func resolveTSNetControlURL(cfg config.TSNetConfig) (string, error) {
	raw := strings.TrimSpace(cfg.ControlURL)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("FLEET_TSNET_CONTROL_URL"))
	}
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("TS_CONTROL_URL"))
	}
	return ValidateControlURL(raw)
}
