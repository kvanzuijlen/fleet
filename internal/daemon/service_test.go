package daemon

import (
	"context"
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeServiceRunner struct {
	calls   [][]string
	outputs map[string]string
	errs    map[string]error
}

func (f *fakeServiceRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	call := append([]string{name}, args...)
	f.calls = append(f.calls, call)
	key := strings.Join(call, " ")
	if err, ok := f.errs[key]; ok {
		return f.outputs[key], err
	}
	if out, ok := f.outputs[key]; ok {
		return out, nil
	}
	return "", nil
}

func TestServiceManagerDarwinLaunchdLifecycle(t *testing.T) {
	home := t.TempDir()
	runner := &fakeServiceRunner{
		outputs: map[string]string{
			"launchctl print gui/501/" + LaunchdLabel: "gui/501/dev.fleetmcp.daemon = {\n\tstate = running\n\tpid = 4242\n}\n",
		},
	}
	mgr := &ServiceManager{
		GOOS:    "darwin",
		HomeDir: home,
		UID:     501,
		User:    "alice",
		Runner:  runner,
	}

	// Not installed initially.
	st0, err := mgr.Status(context.Background())
	if err != nil {
		t.Fatalf("Status before install: %v", err)
	}
	if st0.Installed || st0.Running || st0.Manager != "launchd" {
		t.Fatalf("unexpected initial status: %+v", st0)
	}

	// Install with flags including special characters.
	st, err := mgr.Install(context.Background(), ServiceInstallOptions{
		BinaryPath:      "/Users/alice/.local/bin/fleet",
		ListenAddr:      "0.0.0.0:7420",
		EnableTSNet:     true,
		SyncTranscripts: "5m",
		Role:            "worker",
	})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if !st.Installed || !st.Running || st.PID != 4242 || st.State != "running" {
		t.Fatalf("unexpected status after install: %+v", st)
	}

	// Verify generated plist is valid XML and contains expected arguments.
	plistPath := filepath.Join(home, "Library", "LaunchAgents", LaunchdLabel+".plist")
	raw, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	var doc any
	if err := xml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("plist is invalid XML: %v\n%s", err, raw)
	}
	body := string(raw)
	for _, want := range []string{
		LaunchdLabel,
		"/Users/alice/.local/bin/fleet",
		"<string>daemon</string>",
		"<string>--listen</string>",
		"<string>0.0.0.0:7420</string>",
		"<string>--tsnet</string>",
		"<string>--sync-transcripts</string>",
		"<string>5m</string>",
		"/opt/homebrew/bin",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("plist missing %q:\n%s", want, body)
		}
	}

	// Uninstall removes plist and calls bootout.
	ust, err := mgr.Uninstall(context.Background())
	if err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if ust.Installed || ust.Running || ust.State != "uninstalled" {
		t.Fatalf("unexpected uninstall status: %+v", ust)
	}
	if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
		t.Fatalf("plist should be removed after uninstall")
	}
}

func TestServiceManagerLinuxSystemdLifecycle(t *testing.T) {
	home := t.TempDir()
	showKey := "systemctl --user show " + SystemdServiceName + " --property=ActiveState,SubState,MainPID,UnitFileState"
	runner := &fakeServiceRunner{
		outputs: map[string]string{
			showKey: "ActiveState=active\nSubState=running\nMainPID=8123\nUnitFileState=enabled\n",
		},
	}
	mgr := &ServiceManager{
		GOOS:    "linux",
		HomeDir: home,
		UID:     1000,
		User:    "bob",
		Runner:  runner,
	}

	st, err := mgr.Install(context.Background(), ServiceInstallOptions{
		BinaryPath:    "/home/bob/.local/bin/fleet",
		ListenAddr:    "0.0.0.0:7420",
		AdvertiseAddr: "http://192.168.1.5:7420",
		EnableTSNet:   true,
	})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if !st.Installed || !st.Running || !st.Enabled || st.PID != 8123 || st.State != "active (running)" {
		t.Fatalf("unexpected status after install: %+v", st)
	}

	unitPath := filepath.Join(home, ".config", "systemd", "user", SystemdServiceName)
	raw, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatalf("read unit: %v", err)
	}
	body := string(raw)
	for _, want := range []string{
		"ExecStart=/home/bob/.local/bin/fleet daemon --listen 0.0.0.0:7420 --advertise http://192.168.1.5:7420 --tsnet",
		"EnvironmentFile=-%h/.config/fleet/tsnet.env",
		"Restart=always",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("unit missing %q:\n%s", want, body)
		}
	}

	if _, err := mgr.Uninstall(context.Background()); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if _, err := os.Stat(unitPath); !os.IsNotExist(err) {
		t.Fatalf("unit file should be removed after uninstall")
	}
}
