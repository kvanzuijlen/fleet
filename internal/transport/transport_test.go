package transport

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kvanzuijlen/fleet/internal/fleet"
)

type closableDummyTransport struct {
	*Local
	closed bool
}

func (c *closableDummyTransport) Close() error {
	c.closed = true
	return nil
}

func TestManagerRegisterGetClose(t *testing.T) {
	mgr := NewManager()
	if _, err := mgr.Get("missing"); err == nil {
		t.Fatalf("expected error for unregistered transport")
	}
	d := &closableDummyTransport{Local: NewLocal(t.TempDir(), nil)}
	mgr.Register(d)
	got, err := mgr.Get("local")
	if err != nil || got != d {
		t.Fatalf("Get(local) = %v, %v", got, err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("Manager.Close: %v", err)
	}
	if !d.closed {
		t.Errorf("expected Manager.Close to invoke transport Close()")
	}
}

func TestExecLocalStreamTimeoutAndEnvValidation(t *testing.T) {
	t.Run("rejects invalid env key", func(t *testing.T) {
		_, err := ExecLocal(context.Background(), "local", t.TempDir(), fleet.ExecRequest{
			Command: "echo hi",
			Env:     map[string]string{"BAD;KEY": "val"},
		})
		if err == nil {
			t.Fatalf("expected error for invalid env key")
		}
	})

	t.Run("timeout returns error and kills process group", func(t *testing.T) {
		res, err := ExecLocal(context.Background(), "local", t.TempDir(), fleet.ExecRequest{
			Command:    "sleep 30",
			Shell:      true,
			TimeoutSec: 1,
		})
		if err == nil {
			t.Fatalf("expected timeout error, got nil (res=%+v)", res)
		}
		if res.ExitCode == 0 {
			t.Errorf("expected non-zero exit code on timeout")
		}
	})

	t.Run("cappedBuffer truncates above limit", func(t *testing.T) {
		cb := newCappedBuffer(16)
		_, _ = cb.WriteString("0123456789abcdefZZZZ")
		got := cb.String()
		if !strings.HasPrefix(got, "0123456789abcdef") || !strings.Contains(got, "truncated") {
			t.Fatalf("unexpected cappedBuffer output: %q", got)
		}
	})
}

func TestSSHTransportWithFakeBinary(t *testing.T) {
	dir := t.TempDir()
	fakeSSH := filepath.Join(dir, "fake-ssh.sh")
	script := `#!/bin/sh
# Strip SSH options until --
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--" ]; then
    shift
    break
  fi
  shift
done
TARGET="$1"
shift
REMOTE_CMD="$*"
case "$REMOTE_CMD" in
  *"OS=\$(uname"*)
    printf 'OS=Linux\nARCH=x86_64\nHOST=fake-box\nCORES=4\nTOOLS= go git docker\nGPU=NVIDIA RTX 4090, 24564\n'
    exit 0
    ;;
  *"python3 -"*)
    echo "python3: command not found" >&2
    exit 127
    ;;
  *"tar -czf -"*)
    printf 'fake-tar-bytes'
    exit 0
    ;;
  *"FAIL_CONN"*)
    echo "ssh: connect to host failed" >&2
    exit 255
    ;;
  *)
    printf 'target=%s cmd=%s\n' "$TARGET" "$REMOTE_CMD"
    exit 0
    ;;
esac
`
	if err := os.WriteFile(fakeSSH, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	tr := &SSH{SSHBinary: fakeSSH}
	node := fleet.Node{Name: "box", Transport: "ssh", Address: "box-alias"}

	m, err := tr.Probe(context.Background(), node)
	if err != nil {
		t.Fatalf("SSH.Probe: %v", err)
	}
	if m.OS != "linux" || m.Arch != "amd64" || m.CPUCores != 4 || len(m.GPUs) != 1 || m.GPUs[0].VRAMMB != 24564 {
		t.Fatalf("unexpected probe manifest: %+v", m)
	}

	// ExecStream rejects invalid env key.
	if _, err := tr.ExecStream(context.Background(), node, fleet.ExecRequest{
		Command: "echo hi",
		Env:     map[string]string{"A=$(id)": "1"},
	}, nil, nil); err == nil {
		t.Fatalf("expected invalid env key error")
	}

	// ExecStream returns transport error on SSH exit 255.
	if _, err := tr.ExecStream(context.Background(), node, fleet.ExecRequest{
		Command: "FAIL_CONN",
	}, nil, nil); err == nil {
		t.Fatalf("expected error on SSH exit 255")
	}

	// GetSyncManifest falls back cleanly when python3 is missing.
	sm, err := tr.GetSyncManifest(context.Background(), node, "ws1")
	if err != nil || sm.WorkspaceID != "ws1" || len(sm.Files) != 0 {
		t.Fatalf("GetSyncManifest fallback = %+v, %v", sm, err)
	}

	// PushArchive rejects traversal in deletePaths.
	if err := tr.PushArchive(context.Background(), node, "ws1", nil, []string{"../evil"}); err == nil {
		t.Fatalf("expected error on traversal deletePath")
	}

	// PullArchive rejects traversal and succeeds for safe paths.
	if _, err := tr.PullArchive(context.Background(), node, "ws1", []string{"../evil"}); err == nil {
		t.Fatalf("expected error on traversal pull path")
	}
	data, err := tr.PullArchive(context.Background(), node, "ws1", []string{"main.go"})
	if err != nil || string(data) != "fake-tar-bytes" {
		t.Fatalf("PullArchive = %q, %v", string(data), err)
	}

	// quoteRemoteHomePath does not allow command substitution.
	q := quoteRemoteHomePath("$HOME/$(id)")
	if !strings.Contains(q, `'$(id)'`) {
		t.Fatalf("quoteRemoteHomePath did not single-quote suffix: %s", q)
	}
}

func TestIrohTransportAndListenerWithFakeDumbpipe(t *testing.T) {
	dir := t.TempDir()
	fakeDP := filepath.Join(dir, "fake-dumbpipe.sh")
	// Fake dumbpipe supports `listen-tcp` (prints ticket and sleeps) and `connect-tcp --addr host:port <ticket>`
	// (binds a loopback TCP listener using python3 or nc if available; we use Go's own test server via a small script).
	script := `#!/bin/sh
if [ "$1" = "listen-tcp" ]; then
  echo "To connect run: dumbpipe connect-tcp nodeaa234567234567234567234567234567"
  sleep 30
  exit 0
fi
if [ "$1" = "fail-fast" ]; then
  echo "boom-stderr" >&2
  exit 1
fi
exit 1
`
	if err := os.WriteFile(fakeDP, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ticket, stop, err := StartIrohListener(ctx, fakeDP, "127.0.0.1:7420")
	if err != nil {
		t.Fatalf("StartIrohListener: %v", err)
	}
	if ticket != "nodeaa234567234567234567234567234567" {
		t.Fatalf("unexpected ticket %q", ticket)
	}
	stop()

	// Fast-crash listener returns error immediately (well under 10s) with stderr.
	failDP := filepath.Join(dir, "fail-dumbpipe.sh")
	if err := os.WriteFile(failDP, []byte("#!/bin/sh\necho 'failed to bind' >&2\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, _, err = StartIrohListener(ctx, failDP, "127.0.0.1:7420")
	if err == nil || !strings.Contains(err.Error(), "failed to bind") {
		t.Fatalf("expected stderr in fast-crash error, got %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("fast-crash StartIrohListener stalled for %s", time.Since(start))
	}

	// Close prevents new tunnels from starting.
	ir := NewIroh()
	ir.DumbpipeBinary = fakeDP
	if err := ir.Close(); err != nil {
		t.Fatalf("Iroh.Close: %v", err)
	}
	if _, err := ir.ensureTunnel(ctx, "nodeaa234567234567234567234567234567"); err == nil {
		t.Fatalf("expected error after Close")
	}
}

func TestPortForwarderEndToEndAndTunnelValidation(t *testing.T) {
	// Test DialHTTPTunnelWithDialer + UpgradeTunnelConn + SpliceContext end-to-end using in-memory net.Pipe
	// (no loopback port binding required, works in hermetic/sandboxed CI environments).
	t.Run("DialHTTPTunnelWithDialer and SpliceContext echo", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		customDial := func(_ context.Context, _, addr string) (net.Conn, error) {
			if addr != "remote-host:7420" {
				return nil, fmt.Errorf("unexpected dial addr %q", addr)
			}
			cSide, sSide := net.Pipe()
			go func() {
				defer sSide.Close()
				br := bufio.NewReader(sSide)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				if req.Header.Get("Authorization") != "Bearer tok-e2e" {
					_, _ = io.WriteString(sSide, "HTTP/1.1 401 Unauthorized\r\nContent-Length: 12\r\n\r\nunauthorized")
					return
				}
				if !strings.EqualFold(req.Header.Get("Upgrade"), "fleet-tcp") {
					_, _ = io.WriteString(sSide, "HTTP/1.1 426 Upgrade Required\r\nContent-Length: 7\r\n\r\nupgrade")
					return
				}
				_, _ = io.WriteString(sSide, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: fleet-tcp\r\n\r\n")
				// Echo server over an in-memory pipe spliced with NewBufferedConn.
				echoA, echoB := net.Pipe()
				go func() {
					defer echoB.Close()
					_, _ = io.Copy(echoB, echoB)
				}()
				SpliceContext(ctx, NewBufferedConn(sSide, br), echoA)
			}()
			return cSide, nil
		}

		// Valid token succeeds and echoes traffic.
		node := fleet.Node{Name: "remote", Transport: "lan", Address: "http://remote-host:7420", Token: "tok-e2e"}
		conn, err := DialHTTPTunnelWithDialer(ctx, node, 3000, customDial)
		if err != nil {
			t.Fatalf("DialHTTPTunnelWithDialer: %v", err)
		}
		if _, err := io.WriteString(conn, "hello-forward"); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 32)
		n, err := conn.Read(buf)
		if err != nil || string(buf[:n]) != "hello-forward" {
			t.Fatalf("echo got %q, %v", string(buf[:n]), err)
		}
		cancel()
		_ = conn.Close()

		// Bad token returns 401 rejection.
		badNode := fleet.Node{Name: "remote", Transport: "lan", Address: "http://remote-host:7420", Token: "wrong"}
		if _, err := DialHTTPTunnelWithDialer(context.Background(), badNode, 3000, customDial); err == nil || !strings.Contains(err.Error(), "401") {
			t.Fatalf("expected 401 rejection, got %v", err)
		}
	})

	// Test UpgradeTunnelConn CRLF rejection & coalesced post-101 bytes.
	t.Run("CRLF rejected and coalesced bytes preserved", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()
		if _, err := UpgradeTunnelConn(c1, "bad\r\nhost", "tok", 80); err == nil {
			t.Fatalf("expected CRLF host error")
		}
		if _, err := UpgradeTunnelConn(c1, "good:7420", "bad\ntok", 80); err == nil {
			t.Fatalf("expected CRLF token error")
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			br := bufio.NewReader(c2)
			_, _ = http.ReadRequest(br)
			// Write 101 response AND immediate payload in one write so bufio.Reader buffers it.
			_, _ = io.WriteString(c2, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: fleet-tcp\r\n\r\nCOALESCED")
		}()
		up, err := UpgradeTunnelConn(c1, "good:7420", "tok", 80)
		if err != nil {
			t.Fatalf("UpgradeTunnelConn: %v", err)
		}
		got := make([]byte, 9)
		if _, err := io.ReadFull(up, got); err != nil {
			t.Fatalf("read coalesced: %v", err)
		}
		if string(got) != "COALESCED" {
			t.Fatalf("got %q, want COALESCED", string(got))
		}
		wg.Wait()
	})
}

func TestValidateControlURLAndHeadscaleAuthRe(t *testing.T) {
	valid := map[string]string{
		"":                                  "",
		"   ":                               "",
		"https://headscale.example.com":     "https://headscale.example.com",
		"https://headscale.example.com/":    "https://headscale.example.com",
		"http://192.168.1.10:8080/":         "http://192.168.1.10:8080",
		"https://hs.internal:8443/subpath/": "https://hs.internal:8443/subpath",
	}
	for in, want := range valid {
		got, err := ValidateControlURL(in)
		if err != nil {
			t.Fatalf("ValidateControlURL(%q) unexpected error: %v", in, err)
		}
		if got != want {
			t.Fatalf("ValidateControlURL(%q) = %q, want %q", in, got, want)
		}
	}

	invalid := []string{
		"headscale.example.com",
		"ftp://headscale.example.com",
		"https://",
		"https://headscale.example.com\nX-Injected: 1",
	}
	for _, in := range invalid {
		if _, err := ValidateControlURL(in); err == nil {
			t.Fatalf("ValidateControlURL(%q) expected error, got nil", in)
		}
	}

	authCases := map[string]string{
		"To authenticate, visit: https://login.tailscale.com/a/abc123def":                "https://login.tailscale.com/a/abc123def",
		"To authenticate, visit: https://headscale.example.com/register/mkey:0123456789": "https://headscale.example.com/register/mkey:0123456789",
		"Visit http://10.0.0.5:8080/register/nodekey:deadbeef to register":               "http://10.0.0.5:8080/register/nodekey:deadbeef",
		"no auth url here https://example.com/docs":                                      "",
	}
	for logLine, want := range authCases {
		got := TSNetAuthURLRe.FindString(logLine)
		if got != want {
			t.Fatalf("TSNetAuthURLRe(%q) = %q, want %q", logLine, got, want)
		}
	}
}
