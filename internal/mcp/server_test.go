package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/daemon"
	"github.com/kvanzuijlen/fleet/internal/fleet"
)

type handlerRT struct{ h http.Handler }

func (rt handlerRT) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rt.h.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func withMockTransport(t *testing.T, h http.Handler) {
	t.Helper()
	orig := http.DefaultTransport
	http.DefaultTransport = handlerRT{h: h}
	t.Cleanup(func() { http.DefaultTransport = orig })
}

func TestMCPServerWithSamplingZeroAPIKeys(t *testing.T) {
	// Ensure no external API keys are set.
	t.Setenv("JEV_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")

	// Wire a second simulated Linux node handler so routing has 2 online candidates.
	remoteCfg := config.Default()
	remoteCfg.NodeName = "linux-worker"
	remoteCfg.Daemon.Token = "mcp-test-tok"
	remoteCfg.Daemon.WorkRoot = t.TempDir()
	remoteSrv := daemon.NewServer(remoteCfg)
	withMockTransport(t, remoteSrv.Handler())

	cfg := config.Default()
	cfg.NodeName = "macbook"
	cfg.Daemon.WorkRoot = t.TempDir()
	cfg.Router.Mode = "auto"
	cfg.Peers = []config.PeerConfig{
		{Name: "linux-worker", Transport: "lan", Address: "http://linux-worker.local:7420", Token: "mcp-test-tok"},
	}

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	srv := NewServer(cfg, c2sR, s2cW)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(ctx)
	}()

	reader := bufio.NewScanner(s2cR)
	reader.Buffer(make([]byte, 64*1024), 4*1024*1024)

	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = c2sW.Write(append(b, '\n'))
	}
	readMsg := func() rpcMessage {
		if !reader.Scan() {
			t.Fatalf("unexpected EOF reading MCP message: %v", reader.Err())
		}
		var m rpcMessage
		if err := json.Unmarshal(reader.Bytes(), &m); err != nil {
			t.Fatalf("unmarshal MCP message: %v", err)
		}
		return m
	}

	// 1. Initialize advertising `sampling` capability (like Antigravity / MCP sampling clients).
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"sampling": map[string]any{}},
			"clientInfo":      map[string]string{"name": "test-client", "version": "1.0"},
		},
	})
	initResp := readMsg()
	if initResp.Error != nil {
		t.Fatalf("initialize error: %+v", initResp.Error)
	}

	// 2. Verify tools/list returns all fleet tools including sync_transcripts and sync_setup.
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	listResp := readMsg()
	for _, wantTool := range []string{"list_devices", "route_preview", "run_command", "sync_workspace", "ensure_environment", "sync_transcripts", "sync_setup"} {
		if !strings.Contains(string(listResp.Result), wantTool) {
			t.Fatalf("tools/list missing expected tool %q: %s", wantTool, string(listResp.Result))
		}
	}

	// 3. Call route_preview with an ambiguous task -> server must send `sampling/createMessage` back!
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "route_preview",
			"arguments": map[string]any{
				"task": "run heavy integration benchmark",
			},
		},
	})

	// Expect server->client sampling/createMessage request first.
	sampleReq := readMsg()
	if sampleReq.Method != "sampling/createMessage" {
		t.Fatalf("expected sampling/createMessage from server, got method=%q result=%s", sampleReq.Method, string(sampleReq.Result))
	}

	// Simulated MCP host answers using its own model (zero API keys in fleet!).
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      sampleReq.ID,
		"result": map[string]any{
			"role":  "assistant",
			"model": "gemini-flash-host",
			"content": map[string]string{
				"type": "text",
				"text": `{"target_node":"linux-worker","confidence":0.95,"reason":"host model picked linux-worker","needs_sync":true,"needs_env":false}`,
			},
		},
	})

	// Now read the tool response for id=3.
	routeResp := readMsg()
	if routeResp.Error != nil {
		t.Fatalf("route_preview error: %+v", routeResp.Error)
	}
	if !strings.Contains(string(routeResp.Result), "linux-worker") || !strings.Contains(string(routeResp.Result), "mcp-sampling") {
		t.Fatalf("expected mcp-sampling decision for linux-worker, got: %s", string(routeResp.Result))
	}

	_ = c2sW.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("MCP server did not exit cleanly")
	}
}

func TestMCPServerClientDelegatedFallbackWithoutSampling(t *testing.T) {
	t.Setenv("JEV_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")

	// Mock a simple /v1/manifest peer.
	withMockTransport(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/manifest" {
			_ = json.NewEncoder(w).Encode(fleet.CapabilityManifest{
				Name: "linux-box", OS: "linux", Arch: "amd64", Tools: []string{"docker", "go"},
			})
			return
		}
		http.NotFound(w, r)
	}))

	cfg := config.Default()
	cfg.NodeName = "macbook"
	cfg.Daemon.WorkRoot = t.TempDir()
	cfg.Router.Mode = "rules" // simulates no local/cloud model configured
	cfg.Peers = []config.PeerConfig{
		{Name: "linux-box", Transport: "lan", Address: "http://linux-box.local:7420"},
	}

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	srv := NewServer(cfg, c2sR, s2cW)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	reader := bufio.NewScanner(s2cR)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = c2sW.Write(append(b, '\n'))
	}
	readMsg := func() rpcMessage {
		if !reader.Scan() {
			t.Fatalf("unexpected EOF: %v", reader.Err())
		}
		var m rpcMessage
		_ = json.Unmarshal(reader.Bytes(), &m)
		return m
	}

	// Initialize WITHOUT sampling capability.
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"capabilities": map[string]any{}},
	})
	_ = readMsg()

	// Ambiguous route_preview should return needs_host_selection + candidates!
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "route_preview",
			"arguments": map[string]any{"task": "run unit tests"},
		},
	})
	resp := readMsg()
	if !strings.Contains(string(resp.Result), "needs_host_selection") || !strings.Contains(string(resp.Result), "linux-box") {
		t.Fatalf("expected needs_host_selection with candidates, got: %s", string(resp.Result))
	}

	// Explicit run_command on local node executes directly.
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "run_command",
			"arguments": map[string]any{
				"host":    "macbook",
				"command": "echo hello-from-mcp",
			},
		},
	})
	runResp := readMsg()
	if !strings.Contains(string(runResp.Result), "hello-from-mcp") {
		t.Fatalf("expected hello-from-mcp in run_command output, got: %s", string(runResp.Result))
	}

	_ = c2sW.Close()
}

func TestMCPServerProfilesHostFilteringAndEnvVars(t *testing.T) {
	withMockTransport(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/manifest" {
			name := strings.TrimSuffix(r.Host, ".local:7420")
			_ = json.NewEncoder(w).Encode(fleet.CapabilityManifest{
				Name: name, OS: "linux", Arch: "amd64", Tools: []string{"docker"},
			})
			return
		}
		http.NotFound(w, r)
	}))

	cfg := config.Default()
	cfg.NodeName = "byk-mac"
	cfg.Daemon.WorkRoot = t.TempDir()
	cfg.Peers = []config.PeerConfig{
		{Name: "trycoo", Transport: "lan", Address: "http://trycoo.local:7420", Tags: []string{"linux", "work"}},
		{Name: "hobby-pi", Transport: "lan", Address: "http://hobby-pi.local:7420", Tags: []string{"linux", "personal"}},
	}
	cfg.Profiles = map[string]config.ProfileConfig{
		"work": {
			AllowHosts: []string{"trycoo"},
			Context:    "Work gVisor environment",
			Env:        map[string]string{"FLEET_ENV_SCOPE": "work"},
		},
		"personal": {
			AllowHosts: []string{"hobby-pi"},
			Context:    "Personal hobby environment",
		},
	}

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	srv, err := NewServerWithOptions(cfg, Options{
		Profile: "work",
		Overlay: config.ProfileConfig{
			DenyHosts: []string{"hobby-pi"},
			Env:       map[string]string{"EXTRA_ARG": "from-mcp-flag"},
		},
	}, c2sR, s2cW)
	if err != nil {
		t.Fatalf("NewServerWithOptions: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	reader := bufio.NewScanner(s2cR)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = c2sW.Write(append(b, '\n'))
	}
	readMsg := func() rpcMessage {
		if !reader.Scan() {
			t.Fatalf("unexpected EOF: %v", reader.Err())
		}
		var m rpcMessage
		_ = json.Unmarshal(reader.Bytes(), &m)
		return m
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"capabilities": map[string]any{}}})
	_ = readMsg()

	// list_devices in work profile should expose trycoo + active_profile=work, and hide hobby-pi.
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "list_devices", "arguments": map[string]any{}}})
	listResp := readMsg()
	listText := string(listResp.Result)
	if !strings.Contains(listText, "trycoo") || strings.Contains(listText, "hobby-pi") || !strings.Contains(listText, "Work gVisor environment") {
		t.Fatalf("unexpected scoped list_devices output: %s", listText)
	}

	// run_command should receive merged profile + server-flag + per-call env vars.
	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "run_command",
			"arguments": map[string]any{
				"host":    "byk-mac",
				"command": `echo "$FLEET_ENV_SCOPE|$EXTRA_ARG|$PER_CALL"`,
				"env":     map[string]string{"PER_CALL": "ok"},
			},
		},
	})
	runResp := readMsg()
	if !strings.Contains(string(runResp.Result), "work|from-mcp-flag|ok") {
		t.Fatalf("expected merged env vars in output, got: %s", string(runResp.Result))
	}

	_ = c2sW.Close()
}

func TestStreamableHTTPMCPHandler(t *testing.T) {
	cfg := config.Default()
	cfg.NodeName = "ha-fleet"
	cfg.Daemon.WorkRoot = t.TempDir()

	h, err := NewHTTPHandler(cfg, Options{})
	if err != nil {
		t.Fatalf("NewHTTPHandler: %v", err)
	}

	// 1. POST initialize -> 200 JSON-RPC
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"capabilities":{}}}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"serverInfo"`) {
		t.Fatalf("initialize HTTP failed: %d %s", rec.Code, rec.Body.String())
	}

	// 2. Notification -> 202 Accepted
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202", rec2.Code)
	}

	// 3. tools/list -> contains sync_transcripts & run_command
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	h.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK || !strings.Contains(rec3.Body.String(), "sync_transcripts") {
		t.Fatalf("tools/list HTTP failed: %d %s", rec3.Code, rec3.Body.String())
	}
}

func TestMCPServerHotReloadsConfig(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfg := config.Default()
	cfg.NodeName = "byk-mac"
	cfg.Tags = []string{"apple"}
	cfg.Daemon.WorkRoot = t.TempDir()
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	srv, err := NewServerWithOptions(cfg, Options{ConfigPath: cfgPath}, c2sR, s2cW)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	reader := bufio.NewScanner(s2cR)
	reader.Buffer(make([]byte, 64*1024), 4*1024*1024)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = c2sW.Write(append(b, '\n'))
	}
	readMsg := func() rpcMessage {
		if !reader.Scan() {
			t.Fatalf("unexpected EOF: %v", reader.Err())
		}
		var m rpcMessage
		if err := json.Unmarshal(reader.Bytes(), &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return m
	}

	decodeListDevices := func(raw json.RawMessage) struct {
		Devices []fleet.Node `json:"devices"`
	} {
		t.Helper()
		var wrapper struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &wrapper); err != nil || len(wrapper.Content) == 0 {
			t.Fatalf("decode tool wrapper: %v (%s)", err, string(raw))
		}
		var payload struct {
			Devices []fleet.Node `json:"devices"`
		}
		if err := json.Unmarshal([]byte(wrapper.Content[0].Text), &payload); err != nil {
			t.Fatalf("decode list_devices payload: %v (%s)", err, wrapper.Content[0].Text)
		}
		return payload
	}

	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": "list_devices", "arguments": map[string]any{}},
	})
	d1 := decodeListDevices(readMsg().Result)
	for _, dev := range d1.Devices {
		if dev.Name == "pi" || dev.Manifest.HasTag("work") {
			t.Fatalf("unexpected pi/work before config update: %+v", d1.Devices)
		}
	}

	// Mutate config.json on disk (add pi peer + work tag) without restarting MCP server.
	time.Sleep(15 * time.Millisecond)
	cfg.Tags = []string{"apple", "work"}
	cfg.Peers = append(cfg.Peers, config.PeerConfig{
		Name:      "pi",
		Transport: "lan",
		Address:   "http://192.168.178.3:7420",
		Tags:      []string{"linux", "pi", "homelab"},
	})
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	send(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params":  map[string]any{"name": "list_devices", "arguments": map[string]any{}},
	})
	d2 := decodeListDevices(readMsg().Result)
	hasPi, hasWork := false, false
	for _, dev := range d2.Devices {
		if dev.Name == "pi" {
			hasPi = true
		}
		if dev.Manifest.HasTag("work") {
			hasWork = true
		}
	}
	if !hasPi || !hasWork {
		t.Fatalf("expected hot-reloaded pi peer and work tag, got: %+v", d2.Devices)
	}
	_ = c2sW.Close()
}

func TestMCPPinnedProfileIsolationAndHTTPErrorPaths(t *testing.T) {
	cfg := config.Default()
	cfg.NodeName = "mac"
	cfg.Daemon.WorkRoot = t.TempDir()
	cfg.Peers = []config.PeerConfig{
		{Name: "work-box", Transport: "lan", Address: "http://work:7420"},
		{Name: "personal-box", Transport: "lan", Address: "http://personal:7420"},
	}
	cfg.Profiles = map[string]config.ProfileConfig{
		"work":     {AllowHosts: []string{"work-box"}},
		"personal": {AllowHosts: []string{"personal-box"}},
	}

	// Pinned server MUST reject per-call profile switch to "personal".
	srv, err := NewServerWithOptions(cfg, Options{Profile: "work"}, strings.NewReader(""), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if _, _, _, _, err := srv.resolveScope("personal"); err == nil {
		t.Fatalf("expected pinned profile server to reject switching to personal")
	}

	// HTTP handler edge cases: GET, DELETE, 405, invalid JSON, unknown profile, unknown tool, malformed args.
	h, err := NewHTTPHandler(cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}

	recGet := httptest.NewRecorder()
	h.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/mcp", nil))
	if recGet.Code != http.StatusOK || !strings.Contains(recGet.Body.String(), "streamable-http") {
		t.Fatalf("GET /mcp = %d %s", recGet.Code, recGet.Body.String())
	}

	recDel := httptest.NewRecorder()
	h.ServeHTTP(recDel, httptest.NewRequest(http.MethodDelete, "/mcp", nil))
	if recDel.Code != http.StatusNoContent {
		t.Fatalf("DELETE /mcp = %d, want 204", recDel.Code)
	}

	recPut := httptest.NewRecorder()
	h.ServeHTTP(recPut, httptest.NewRequest(http.MethodPut, "/mcp", nil))
	if recPut.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT /mcp = %d, want 405", recPut.Code)
	}

	recBadJSON := httptest.NewRecorder()
	h.ServeHTTP(recBadJSON, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{broken`)))
	if recBadJSON.Code != http.StatusBadRequest || !strings.Contains(recBadJSON.Body.String(), "-32700") {
		t.Fatalf("invalid JSON = %d %s", recBadJSON.Code, recBadJSON.Body.String())
	}

	recBadPrf := httptest.NewRecorder()
	reqBadPrf := httptest.NewRequest(http.MethodPost, "/mcp?profile=does-not-exist", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	h.ServeHTTP(recBadPrf, reqBadPrf)
	if recBadPrf.Code != http.StatusBadRequest || !strings.Contains(recBadPrf.Body.String(), "-32602") {
		t.Fatalf("invalid profile = %d %s", recBadPrf.Code, recBadPrf.Body.String())
	}

	recUnknownTool := httptest.NewRecorder()
	h.ServeHTTP(recUnknownTool, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"nope","arguments":{}}}`)))
	if !strings.Contains(recUnknownTool.Body.String(), "-32602") {
		t.Fatalf("unknown tool = %s", recUnknownTool.Body.String())
	}

	recBadArgs := httptest.NewRecorder()
	h.ServeHTTP(recBadArgs, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sync_transcripts","arguments":{"dry_run":"not-a-bool"}}}`)))
	if !strings.Contains(recBadArgs.Body.String(), `"isError":true`) {
		t.Fatalf("malformed tool args should return isError:true, got %s", recBadArgs.Body.String())
	}

	// Disallowed host in sync_workspace & ensure_environment.
	for _, tool := range []string{"sync_workspace", "ensure_environment"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"`+tool+`","arguments":{"host":"ghost"}}}`))
		h.ServeHTTP(rec, req)
		if !strings.Contains(rec.Body.String(), `"isError":true`) {
			t.Fatalf("%s ghost host expected isError:true, got %s", tool, rec.Body.String())
		}
	}
}

func TestMCPRunCommandRemoteCWDAsyncJobsAndFanOut(t *testing.T) {
	cfg := config.Default()
	cfg.NodeName = "local-mac"
	cfg.Tags = []string{"apple", "homelab"}
	cfg.Daemon.WorkRoot = t.TempDir()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	srv, err := NewServerWithOptions(cfg, Options{}, inR, outW)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	dec := json.NewDecoder(outR)
	var notifications []rpcMessage
	call := func(id int, method string, params any) rpcMessage {
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		_, _ = inW.Write(append(raw, '\n'))
		for {
			var resp rpcMessage
			if err := dec.Decode(&resp); err != nil {
				t.Fatalf("decode resp %d: %v", id, err)
			}
			if len(resp.ID) == 0 && resp.Method != "" {
				notifications = append(notifications, resp)
				continue
			}
			return resp
		}
	}

	// 1. initialize advertises resources capability, tools/list attaches MCP App UI metadata,
	//    and resources/list + resources/read serve the bundled terminal.html MCP App.
	initResp := call(100, "initialize", map[string]any{"capabilities": map[string]any{}})
	if !strings.Contains(string(initResp.Result), `"resources"`) {
		t.Fatalf("initialize missing resources capability: %s", string(initResp.Result))
	}

	listResp := call(1, "tools/list", nil)
	if !strings.Contains(string(listResp.Result), `"manage_jobs"`) ||
		!strings.Contains(string(listResp.Result), `"open_fleet_devices"`) ||
		!strings.Contains(string(listResp.Result), `"open_fleet_jobs"`) ||
		!strings.Contains(string(listResp.Result), `"remote_cwd"`) ||
		!strings.Contains(string(listResp.Result), `"detach_after_sec"`) ||
		!strings.Contains(string(listResp.Result), terminalAppURI) ||
		!strings.Contains(string(listResp.Result), devicesAppURI) ||
		!strings.Contains(string(listResp.Result), jobsAppURI) ||
		!strings.Contains(string(listResp.Result), `"aux_pane"`) ||
		!strings.Contains(string(listResp.Result), `"global"`) {
		t.Fatalf("tools/list missing new capabilities or MCP App URIs: %s", string(listResp.Result))
	}

	// list_devices and manage_jobs are inline MCP Apps (no entrypoints),
	// while open_fleet_devices and open_fleet_jobs carry aux_pane + global entrypoints.
	var toolsListParsed struct {
		Tools []struct {
			Name string         `json:"name"`
			Meta map[string]any `json:"_meta"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(listResp.Result, &toolsListParsed); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	for _, tl := range toolsListParsed.Tools {
		switch tl.Name {
		case "list_devices", "manage_jobs":
			if _, hasAGY := tl.Meta["com.google.antigravity/ui"]; hasAGY {
				t.Errorf("%s should render inline without entrypoints, got _meta=%+v", tl.Name, tl.Meta)
			}
		case "open_fleet_devices", "open_fleet_jobs":
			if _, hasAGY := tl.Meta["com.google.antigravity/ui"]; !hasAGY {
				t.Errorf("%s missing com.google.antigravity/ui entrypoints, got _meta=%+v", tl.Name, tl.Meta)
			}
		}
	}

	resListResp := call(101, "resources/list", nil)
	for _, wantURI := range []string{terminalAppURI, devicesAppURI, jobsAppURI} {
		if !strings.Contains(string(resListResp.Result), wantURI) || !strings.Contains(string(resListResp.Result), terminalAppMIME) {
			t.Fatalf("resources/list missing %s MCP App: %s", wantURI, string(resListResp.Result))
		}
	}
	for i, uri := range []string{terminalAppURI, devicesAppURI, jobsAppURI} {
		resReadResp := call(102+i, "resources/read", map[string]any{"uri": uri})
		var readParsed struct {
			Contents []struct {
				URI      string `json:"uri"`
				MimeType string `json:"mimeType"`
				Text     string `json:"text"`
			} `json:"contents"`
		}
		if err := json.Unmarshal(resReadResp.Result, &readParsed); err != nil || len(readParsed.Contents) != 1 ||
			readParsed.Contents[0].URI != uri ||
			readParsed.Contents[0].MimeType != terminalAppMIME || !strings.Contains(readParsed.Contents[0].Text, "<!doctype html>") {
			t.Fatalf("resources/read(%s) returned invalid MCP App HTML: %s", uri, string(resReadResp.Result))
		}
	}

	// list_devices returns both JSON text content and structuredContent(kind="devices").
	devResp := call(106, "tools/call", map[string]any{
		"name":      "list_devices",
		"arguments": map[string]any{},
	})
	var devEnvelope struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent struct {
			Kind    string       `json:"kind"`
			Devices []fleet.Node `json:"devices"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(devResp.Result, &devEnvelope); err != nil {
		t.Fatalf("unmarshal list_devices result: %v (%s)", err, string(devResp.Result))
	}
	if devEnvelope.StructuredContent.Kind != "devices" || len(devEnvelope.StructuredContent.Devices) == 0 {
		t.Fatalf("unexpected list_devices structuredContent: %+v", devEnvelope.StructuredContent)
	}

	// 2. run_command with remote_cwd + CR progress folding -> clean unescaped plain text + structuredContent.
	targetDir := t.TempDir()
	runResp := call(2, "tools/call", map[string]any{
		"name": "run_command",
		"arguments": map[string]any{
			"host":       "local-mac",
			"remote_cwd": targetDir,
			"command":    `printf 'old\rfinal-line\nline-two\n' && pwd`,
		},
	})
	var runEnvelope struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent struct {
			Kind     string `json:"kind"`
			Decision struct {
				NeedsSync bool `json:"needs_sync"`
			} `json:"decision"`
		} `json:"structuredContent"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(runResp.Result, &runEnvelope); err != nil || runEnvelope.IsError || len(runEnvelope.Content) == 0 {
		t.Fatalf("run_command failed: %s", string(runResp.Result))
	}
	plainText := runEnvelope.Content[0].Text
	if !strings.Contains(plainText, "final-line\nline-two") || strings.Contains(plainText, "old\r") {
		t.Fatalf("expected clean unescaped multi-line output, got:\n%s", plainText)
	}
	if !strings.Contains(plainText, "sync=false env=false") || runEnvelope.StructuredContent.Kind != "run" || runEnvelope.StructuredContent.Decision.NeedsSync {
		t.Fatalf("expected plain-text header + structuredContent(kind=run, needs_sync=false), got text=%q sc=%+v", plainText, runEnvelope.StructuredContent)
	}

	// 3. run_command async -> manage_jobs list, status, cancel (extracting job ID from structuredContent).
	asyncResp := call(3, "tools/call", map[string]any{
		"name": "run_command",
		"arguments": map[string]any{
			"host":    "local-mac",
			"no_sync": true,
			"async":   true,
			"command": "echo job-marker; sleep 20",
		},
	})
	var asyncWrap struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent struct {
			Kind string `json:"kind"`
			Job  *struct {
				ID string `json:"id"`
			} `json:"job"`
		} `json:"structuredContent"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(asyncResp.Result, &asyncWrap); err != nil || asyncWrap.IsError || len(asyncWrap.Content) == 0 ||
		asyncWrap.StructuredContent.Job == nil || asyncWrap.StructuredContent.Job.ID == "" {
		t.Fatalf("async run_command unexpected: %s", string(asyncResp.Result))
	}
	jobID := asyncWrap.StructuredContent.Job.ID
	if !strings.Contains(asyncWrap.Content[0].Text, "job_id="+jobID) {
		t.Fatalf("expected readable job_id in text output: %s", asyncWrap.Content[0].Text)
	}

	listJobsResp := call(4, "tools/call", map[string]any{
		"name":      "manage_jobs",
		"arguments": map[string]any{"action": "list", "host": "all"},
	})
	if !strings.Contains(string(listJobsResp.Result), jobID) || !strings.Contains(string(listJobsResp.Result), `"jobs_list"`) {
		t.Fatalf("manage_jobs list missing %s or structured kind: %s", jobID, string(listJobsResp.Result))
	}

	cancelResp := call(5, "tools/call", map[string]any{
		"name":      "manage_jobs",
		"arguments": map[string]any{"action": "cancel", "host": "local-mac", "job_id": jobID},
	})
	if !strings.Contains(string(cancelResp.Result), "status=cancelled") || !strings.Contains(string(cancelResp.Result), `"cancelled"`) {
		t.Fatalf("expected cancelled status: %s", string(cancelResp.Result))
	}

	// 4. Async short job -> manage_jobs action='wait' wakes up immediately AND server pushes notifications/message.
	shortAsyncResp := call(6, "tools/call", map[string]any{
		"name": "run_command",
		"arguments": map[string]any{
			"host":    "local-mac",
			"no_sync": true,
			"async":   true,
			"command": "sleep 0.15; echo async-wait-done",
		},
	})
	var shortWrap struct {
		StructuredContent struct {
			Job *struct {
				ID string `json:"id"`
			} `json:"job"`
		} `json:"structuredContent"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(shortAsyncResp.Result, &shortWrap); err != nil || shortWrap.IsError || shortWrap.StructuredContent.Job == nil || shortWrap.StructuredContent.Job.ID == "" {
		t.Fatalf("short async run_command unexpected: %s", string(shortAsyncResp.Result))
	}
	shortJobID := shortWrap.StructuredContent.Job.ID

	waitStart := time.Now()
	waitResp := call(7, "tools/call", map[string]any{
		"name": "manage_jobs",
		"arguments": map[string]any{
			"action":   "wait",
			"host":     "local-mac",
			"job_id":   shortJobID,
			"wait_sec": 10,
		},
	})
	if time.Since(waitStart) > 3*time.Second {
		t.Fatalf("manage_jobs wait took too long: %s", time.Since(waitStart))
	}
	if !strings.Contains(string(waitResp.Result), "async-wait-done") || !strings.Contains(string(waitResp.Result), "status=completed") {
		t.Fatalf("unexpected manage_jobs wait output: %s", string(waitResp.Result))
	}

	// 5. Tag fan-out via run_command (and verify format="json" opt-in).
	fanResp := call(8, "tools/call", map[string]any{
		"name": "run_command",
		"arguments": map[string]any{
			"tags":    []string{"homelab"},
			"no_sync": true,
			"command": "echo fanout-ok",
		},
	})
	if !strings.Contains(string(fanResp.Result), "fanout-ok") || !strings.Contains(string(fanResp.Result), `"fanout"`) {
		t.Fatalf("fan-out response missing output or structured kind: %s", string(fanResp.Result))
	}
	jsonOptResp := call(103, "tools/call", map[string]any{
		"name": "run_command",
		"arguments": map[string]any{
			"host":    "local-mac",
			"no_sync": true,
			"format":  "json",
			"command": "echo json-opt-in",
		},
	})
	if !strings.Contains(string(jsonOptResp.Result), `\"stdout\": \"json-opt-in`) {
		t.Fatalf("expected JSON text content when format=json, got: %s", string(jsonOptResp.Result))
	}

	// Drain any remaining notifications before shutdown and confirm job_completed notification arrived.
	hasCompletedNotify := func() bool {
		for _, n := range notifications {
			if n.Method == "notifications/message" && strings.Contains(string(n.Params), shortJobID) && strings.Contains(string(n.Params), `"job_completed"`) {
				return true
			}
		}
		return false
	}
	deadline := time.Now().Add(2 * time.Second)
	for !hasCompletedNotify() && time.Now().Before(deadline) {
		// Trigger a lightweight ping so any pending notification written ahead of it is drained by call().
		_ = call(9, "ping", nil)
		if !hasCompletedNotify() {
			time.Sleep(25 * time.Millisecond)
		}
	}
	if !hasCompletedNotify() {
		t.Fatalf("expected notifications/message for completed job %s, got notifications: %+v", shortJobID, notifications)
	}

	_ = inW.Close()
}

func TestMCPRunCommandNonZeroExitNotToolError(t *testing.T) {
	withMockTransport(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/manifest":
			_ = json.NewEncoder(w).Encode(fleet.CapabilityManifest{
				Name: "broken-peer", OS: "linux", Arch: "amd64",
			})
		default:
			http.Error(w, "daemon exec unavailable", http.StatusInternalServerError)
		}
	}))

	cfg := config.Default()
	cfg.NodeName = "local-mac"
	cfg.Tags = []string{"homelab"}
	cfg.Daemon.WorkRoot = t.TempDir()
	cfg.Peers = []config.PeerConfig{
		{Name: "broken-peer", Transport: "lan", Address: "http://broken-peer.local:7420", Tags: []string{"broken"}},
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	srv, err := NewServerWithOptions(cfg, Options{}, inR, outW)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	dec := json.NewDecoder(outR)
	call := func(id int, method string, params any) rpcMessage {
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		_, _ = inW.Write(append(raw, '\n'))
		for {
			var resp rpcMessage
			if err := dec.Decode(&resp); err != nil {
				t.Fatalf("decode resp %d: %v", id, err)
			}
			if len(resp.ID) == 0 && resp.Method != "" {
				continue
			}
			return resp
		}
	}

	_ = call(1, "initialize", map[string]any{"capabilities": map[string]any{}})

	// 1. Single-host command exiting non-zero must return isError: false with exit_code & output intact
	//    so MCP App hosts render ui://fleet/terminal.html instead of hiding output behind an error card.
	nonZeroResp := call(2, "tools/call", map[string]any{
		"name": "run_command",
		"arguments": map[string]any{
			"host":    "local-mac",
			"no_sync": true,
			"command": "echo partial-stdout; echo some-stderr >&2; exit 7",
		},
	})
	var runEnv struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent struct {
			Kind       string `json:"kind"`
			ExecResult *struct {
				ExitCode int    `json:"exit_code"`
				Stdout   string `json:"stdout"`
				Stderr   string `json:"stderr"`
			} `json:"exec_result"`
		} `json:"structuredContent"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(nonZeroResp.Result, &runEnv); err != nil {
		t.Fatalf("unmarshal non-zero run_command: %v (%s)", err, string(nonZeroResp.Result))
	}
	if runEnv.IsError {
		t.Fatalf("expected isError:false for non-zero exit command so terminal MCP App mounts, got: %s", string(nonZeroResp.Result))
	}
	if runEnv.StructuredContent.Kind != "run" || runEnv.StructuredContent.ExecResult == nil || runEnv.StructuredContent.ExecResult.ExitCode != 7 {
		t.Fatalf("unexpected structuredContent for exit 7: %+v", runEnv.StructuredContent)
	}
	if len(runEnv.Content) == 0 || !strings.Contains(runEnv.Content[0].Text, "exit=7") ||
		!strings.Contains(runEnv.Content[0].Text, "partial-stdout") ||
		!strings.Contains(runEnv.Content[0].Text, "some-stderr") {
		t.Fatalf("missing exit code or output in text content: %+v", runEnv.Content)
	}

	// 2. Fan-out command exiting non-zero must also return isError: false.
	fanNonZero := call(3, "tools/call", map[string]any{
		"name": "run_command",
		"arguments": map[string]any{
			"tags":    []string{"homelab"},
			"no_sync": true,
			"command": "echo fan-partial; exit 3",
		},
	})
	var fanEnv struct {
		StructuredContent struct {
			Kind string `json:"kind"`
		} `json:"structuredContent"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(fanNonZero.Result, &fanEnv); err != nil {
		t.Fatalf("unmarshal fan-out non-zero: %v (%s)", err, string(fanNonZero.Result))
	}
	if fanEnv.IsError || fanEnv.StructuredContent.Kind != "fanout" {
		t.Fatalf("expected isError:false and kind=fanout for non-zero fan-out, got: %s", string(fanNonZero.Result))
	}

	// 3. Single-host transport/daemon failure must still return isError: true.
	errResp := call(4, "tools/call", map[string]any{
		"name": "run_command",
		"arguments": map[string]any{
			"host":    "broken-peer",
			"no_sync": true,
			"command": "echo hi",
		},
	})
	if !strings.Contains(string(errResp.Result), `"isError":true`) {
		t.Fatalf("expected isError:true for daemon transport failure, got: %s", string(errResp.Result))
	}

	// 4. Fan-out where every target fails transport must return isError: true,
	//    while partial fan-out (one executed, one transport error) returns isError: false.
	fanAllErr := call(5, "tools/call", map[string]any{
		"name": "run_command",
		"arguments": map[string]any{
			"hosts":   []string{"broken-peer"},
			"no_sync": true,
			"command": "echo hi",
		},
	})
	if !strings.Contains(string(fanAllErr.Result), `"isError":true`) {
		t.Fatalf("expected isError:true when all fan-out targets fail transport, got: %s", string(fanAllErr.Result))
	}

	fanPartial := call(6, "tools/call", map[string]any{
		"name": "run_command",
		"arguments": map[string]any{
			"hosts":   []string{"local-mac", "broken-peer"},
			"no_sync": true,
			"command": "echo partial-ok; exit 2",
		},
	})
	if !strings.Contains(string(fanPartial.Result), `"isError":false`) || !strings.Contains(string(fanPartial.Result), "partial-ok") {
		t.Fatalf("expected isError:false for partial fan-out so terminal tabs render, got: %s", string(fanPartial.Result))
	}

	// 5. Multi-line `commands` array joins lines with '\n' and rejects missing or conflicting args.
	multiResp := call(7, "tools/call", map[string]any{
		"name": "run_command",
		"arguments": map[string]any{
			"host":     "local-mac",
			"no_sync":  true,
			"commands": []string{"echo line-one", "echo line-two"},
		},
	})
	var multiEnv struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent struct {
			Command string `json:"command"`
		} `json:"structuredContent"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(multiResp.Result, &multiEnv); err != nil {
		t.Fatalf("unmarshal multi-line commands: %v (%s)", err, string(multiResp.Result))
	}
	if multiEnv.IsError || multiEnv.StructuredContent.Command != "echo line-one\necho line-two" ||
		len(multiEnv.Content) == 0 || !strings.Contains(multiEnv.Content[0].Text, "line-one\nline-two") {
		t.Fatalf("unexpected multi-line commands result: %s", string(multiResp.Result))
	}

	bothResp := call(8, "tools/call", map[string]any{
		"name": "run_command",
		"arguments": map[string]any{
			"host":     "local-mac",
			"command":  "echo a",
			"commands": []string{"echo b"},
		},
	})
	if !strings.Contains(string(bothResp.Result), `"isError":true`) {
		t.Fatalf("expected isError:true when both command and commands are provided, got: %s", string(bothResp.Result))
	}

	emptyResp := call(9, "tools/call", map[string]any{
		"name": "run_command",
		"arguments": map[string]any{
			"host":     "local-mac",
			"commands": []string{"   "},
		},
	})
	if !strings.Contains(string(emptyResp.Result), `"isError":true`) {
		t.Fatalf("expected isError:true when commands is effectively empty, got: %s", string(emptyResp.Result))
	}

	_ = inW.Close()
}
