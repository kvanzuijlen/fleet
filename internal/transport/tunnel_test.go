package transport

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
)

func TestParsePortMapping(t *testing.T) {
	pm, err := ParsePortMapping("3000")
	if err != nil || pm.LocalPort != 3000 || pm.RemotePort != 3000 {
		t.Fatalf("ParsePortMapping(3000) = %+v, %v", pm, err)
	}
	pm, err = ParsePortMapping("8080:3000")
	if err != nil || pm.LocalPort != 8080 || pm.RemotePort != 3000 {
		t.Fatalf("ParsePortMapping(8080:3000) = %+v, %v", pm, err)
	}
	if _, err := ParsePortMapping("99999"); err == nil {
		t.Fatalf("expected error for out-of-range port")
	}
}

func TestUpgradeTunnelConnOverPipe(t *testing.T) {
	clientRaw, serverRaw := net.Pipe()
	defer clientRaw.Close()
	defer serverRaw.Close()

	// Simulated server side answering HTTP 101 Switching Protocols + echoing payload.
	go func() {
		br := bufio.NewReader(serverRaw)
		req, err := http.ReadRequest(br)
		if err != nil {
			t.Errorf("server ReadRequest: %v", err)
			return
		}
		if req.URL.Path != "/v1/tunnel" || req.URL.Query().Get("port") != "3000" {
			t.Errorf("unexpected tunnel URL: %s", req.URL.String())
			return
		}
		if req.Header.Get("Authorization") != "Bearer tok123" || !strings.EqualFold(req.Header.Get("Upgrade"), "fleet-tcp") {
			t.Errorf("missing expected upgrade/auth headers: %+v", req.Header)
			return
		}
		_, _ = io.WriteString(serverRaw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: fleet-tcp\r\n\r\n")
		// Echo back whatever arrives over the upgraded stream.
		buf := make([]byte, 64)
		n, _ := serverRaw.Read(buf)
		_, _ = serverRaw.Write([]byte("echo:" + string(buf[:n])))
	}()

	upgraded, err := UpgradeTunnelConn(clientRaw, "trycoo:7420", "tok123", 3000)
	if err != nil {
		t.Fatalf("UpgradeTunnelConn: %v", err)
	}
	if _, err := io.WriteString(upgraded, "ping-tunnel"); err != nil {
		t.Fatalf("write upgraded: %v", err)
	}
	reply := make([]byte, 64)
	n, err := upgraded.Read(reply)
	if err != nil {
		t.Fatalf("read upgraded: %v", err)
	}
	if string(reply[:n]) != "echo:ping-tunnel" {
		t.Fatalf("got %q, want echo:ping-tunnel", string(reply[:n]))
	}
}

func TestExtractIrohTicket(t *testing.T) {
	line := "To connect, run: dumbpipe connect-tcp nodeaa234567234567234567234567234567 --addr 127.0.0.1:7420"
	got := ExtractIrohTicket(line)
	if got != "nodeaa234567234567234567234567234567" {
		t.Fatalf("ExtractIrohTicket = %q", got)
	}
}
