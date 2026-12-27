package transport

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kvanzuijlen/fleet/internal/fleet"
)

// PortMapping maps a local loopback port to a remote loopback port on a target fleet node.
type PortMapping struct {
	LocalPort  int
	RemotePort int
}

// ParsePortMapping parses "3000" (local 3000 -> remote 3000) or "8080:3000" (local 8080 -> remote 3000).
func ParsePortMapping(spec string) (PortMapping, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return PortMapping{}, fmt.Errorf("empty port mapping")
	}
	if localStr, remoteStr, ok := strings.Cut(spec, ":"); ok {
		lp, err1 := strconv.Atoi(strings.TrimSpace(localStr))
		rp, err2 := strconv.Atoi(strings.TrimSpace(remoteStr))
		if err1 != nil || err2 != nil || lp < 1 || lp > 65535 || rp < 1 || rp > 65535 {
			return PortMapping{}, fmt.Errorf("invalid port mapping %q (expected local:remote in 1..65535)", spec)
		}
		return PortMapping{LocalPort: lp, RemotePort: rp}, nil
	}
	p, err := strconv.Atoi(spec)
	if err != nil || p < 1 || p > 65535 {
		return PortMapping{}, fmt.Errorf("invalid port %q (expected 1..65535)", spec)
	}
	return PortMapping{LocalPort: p, RemotePort: p}, nil
}

// bufferedConn ensures bytes already buffered by bufio.Reader during HTTP hijacking/upgrading are read first.
type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) {
	return b.r.Read(p)
}

func (b *bufferedConn) CloseWrite() error {
	if cw, ok := b.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return b.Close()
}

// NewBufferedConn wraps conn so any bytes already buffered in br are drained before reading conn.
func NewBufferedConn(conn net.Conn, br *bufio.Reader) net.Conn {
	if br == nil || br.Buffered() == 0 {
		return conn
	}
	return &bufferedConn{
		Conn: conn,
		r:    io.MultiReader(io.LimitReader(br, int64(br.Buffered())), conn),
	}
}

// UpgradeTunnelConn performs the client side of the `POST /v1/tunnel?port=<remotePort>` HTTP 101 upgrade
// over an existing raw connection.
func UpgradeTunnelConn(conn net.Conn, hostHeader, token string, remotePort int) (net.Conn, error) {
	if strings.ContainsAny(hostHeader, "\r\n") {
		return nil, fmt.Errorf("invalid tunnel host header")
	}
	if strings.ContainsAny(token, "\r\n") {
		return nil, fmt.Errorf("invalid tunnel auth token")
	}

	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	defer func() { _ = conn.SetDeadline(time.Time{}) }()

	var req strings.Builder
	fmt.Fprintf(&req, "POST /v1/tunnel?port=%d HTTP/1.1\r\n", remotePort)
	fmt.Fprintf(&req, "Host: %s\r\n", hostHeader)
	req.WriteString("Connection: Upgrade\r\n")
	req.WriteString("Upgrade: fleet-tcp\r\n")
	if token != "" {
		fmt.Fprintf(&req, "Authorization: Bearer %s\r\n", token)
	}
	req.WriteString("\r\n")

	if _, err := io.WriteString(conn, req.String()); err != nil {
		return nil, fmt.Errorf("write tunnel upgrade request: %w", err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodPost})
	if err != nil {
		return nil, fmt.Errorf("read tunnel upgrade response: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		_ = resp.Body.Close()
		return nil, fmt.Errorf("tunnel upgrade rejected (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return NewBufferedConn(conn, br), nil
}

// DialHTTPTunnelWithDialer opens a bidirectional TCP tunnel using an optional custom dialer (e.g. tsnet.DialContext).
func DialHTTPTunnelWithDialer(ctx context.Context, node fleet.Node, remotePort int, customDial func(ctx context.Context, network, addr string) (net.Conn, error)) (net.Conn, error) {
	base := normalizeBaseURL(node.Address)
	u, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("parse node address %q: %w", node.Address, err)
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	hostPort := net.JoinHostPort(host, port)

	var conn net.Conn
	if customDial != nil {
		conn, err = customDial(ctx, "tcp", hostPort)
		if err == nil && u.Scheme == "https" {
			tlsConn := tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
			if hsErr := tlsConn.HandshakeContext(ctx); hsErr != nil {
				_ = conn.Close()
				return nil, fmt.Errorf("tls handshake %s: %w", hostPort, hsErr)
			}
			conn = tlsConn
		}
	} else {
		dialer := &net.Dialer{Timeout: 8 * time.Second}
		if u.Scheme == "https" {
			tlsDialer := &tls.Dialer{
				NetDialer: dialer,
				Config:    &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12},
			}
			conn, err = tlsDialer.DialContext(ctx, "tcp", hostPort)
		} else {
			conn, err = dialer.DialContext(ctx, "tcp", hostPort)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", hostPort, err)
	}

	upgraded, err := UpgradeTunnelConn(conn, u.Host, node.Token, remotePort)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return upgraded, nil
}

// Splice copies data bidirectionally between a and b until both directions close.
func Splice(a, b net.Conn) {
	SpliceContext(context.Background(), a, b)
}

// SpliceContext copies data bidirectionally between a and b until both directions close or ctx is cancelled.
func SpliceContext(ctx context.Context, a, b net.Conn) {
	stopCancel := context.AfterFunc(ctx, func() {
		_ = a.Close()
		_ = b.Close()
	})
	defer stopCancel()

	closeWriteOrAll := func(c net.Conn) {
		if cw, ok := c.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
			return
		}
		_ = c.Close()
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(a, b)
		closeWriteOrAll(a)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(b, a)
		closeWriteOrAll(b)
	}()
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}

// DialerTransport is optionally implemented by transports that provide custom TCP dialing (e.g. tsnet).
type DialerTransport interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

// StartPortForwarder starts local loopback listeners forwarding each PortMapping to node.
// Call the returned stop function to shut down all listeners and active connections cleanly.
func StartPortForwarder(ctx context.Context, node fleet.Node, mappings []PortMapping) (func(), error) {
	return StartPortForwarderWithDialer(ctx, node, mappings, nil)
}

// StartPortForwarderWithDialer starts local loopback listeners forwarding each PortMapping to node
// using an optional custom dialer (such as embedded tsnet).
func StartPortForwarderWithDialer(ctx context.Context, node fleet.Node, mappings []PortMapping, customDial func(ctx context.Context, network, addr string) (net.Conn, error)) (func(), error) {
	if len(mappings) == 0 || node.Local {
		return func() {}, nil
	}

	fctx, cancel := context.WithCancel(ctx)

	if node.Transport == "ssh" {
		args := []string{
			"-N",
			"-o", "BatchMode=yes",
			"-o", "ExitOnForwardFailure=yes",
			"-o", "ServerAliveInterval=15",
			"-o", "ServerAliveCountMax=3",
		}
		for _, m := range mappings {
			args = append(args, "-L", fmt.Sprintf("127.0.0.1:%d:127.0.0.1:%d", m.LocalPort, m.RemotePort))
		}
		args = append(args, "--", node.Address)
		cmd := exec.CommandContext(fctx, "ssh", args...)
		if err := cmd.Start(); err != nil {
			cancel()
			return nil, fmt.Errorf("start ssh port forward: %w", err)
		}
		return func() {
			cancel()
			_ = cmd.Wait()
		}, nil
	}

	var listeners []net.Listener
	for _, m := range mappings {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", m.LocalPort))
		if err != nil {
			cancel()
			for _, prev := range listeners {
				_ = prev.Close()
			}
			return nil, fmt.Errorf("listen 127.0.0.1:%d: %w", m.LocalPort, err)
		}
		listeners = append(listeners, ln)

		go func(l net.Listener, remotePort int) {
			for {
				localConn, err := l.Accept()
				if err != nil {
					return
				}
				go func(lc net.Conn) {
					remoteConn, err := DialHTTPTunnelWithDialer(fctx, node, remotePort, customDial)
					if err != nil {
						_ = lc.Close()
						return
					}
					SpliceContext(fctx, lc, remoteConn)
				}(localConn)
			}
		}(ln, m.RemotePort)
	}

	return func() {
		cancel()
		for _, l := range listeners {
			_ = l.Close()
		}
	}, nil
}
