package daemon

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

const (
	LaunchdLabel       = "dev.fleetmcp.daemon"
	SystemdServiceName = "fleet.service"
)

// ServiceInstallOptions configures the installed local background daemon service.
type ServiceInstallOptions struct {
	BinaryPath      string
	ConfigPath      string
	ListenAddr      string
	AdvertiseAddr   string
	EnableTSNet     bool
	TSControlURL    string
	EnableIroh      bool
	EnableIngress   bool
	SyncTranscripts string
	Role            string
}

// ServiceStatus describes the current state of the local background fleet daemon service.
type ServiceStatus struct {
	Manager     string `json:"manager"` // "launchd" or "systemd-user"
	ServiceName string `json:"service_name"`
	UnitPath    string `json:"unit_path"`
	LogPath     string `json:"log_path,omitempty"`
	Installed   bool   `json:"installed"`
	Running     bool   `json:"running"`
	Enabled     bool   `json:"enabled,omitempty"`
	PID         int    `json:"pid,omitempty"`
	State       string `json:"state"`
	Detail      string `json:"detail,omitempty"`
}

// CommandRunner executes local service-manager commands (mockable in tests).
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
}

type execCommandRunner struct{}

func (execCommandRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

// ServiceManager installs, uninstalls, and inspects the local user-level fleet daemon service
// (launchd LaunchAgent on macOS, systemd --user on Linux).
type ServiceManager struct {
	GOOS    string
	HomeDir string
	UID     int
	User    string
	Runner  CommandRunner
}

// NewServiceManager creates a ServiceManager targeting the current host user.
func NewServiceManager() (*ServiceManager, error) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return nil, fmt.Errorf("resolve user home directory: %w", err)
	}
	return &ServiceManager{
		GOOS:    runtime.GOOS,
		HomeDir: home,
		UID:     os.Getuid(),
		User:    os.Getenv("USER"),
		Runner:  execCommandRunner{},
	}, nil
}

func (m *ServiceManager) runner() CommandRunner {
	if m.Runner != nil {
		return m.Runner
	}
	return execCommandRunner{}
}

func (m *ServiceManager) unitPath() (string, error) {
	switch m.GOOS {
	case "darwin":
		return filepath.Join(m.HomeDir, "Library", "LaunchAgents", LaunchdLabel+".plist"), nil
	case "linux":
		return filepath.Join(m.HomeDir, ".config", "systemd", "user", SystemdServiceName), nil
	default:
		return "", fmt.Errorf("local daemon service management is not supported on %s (supported: darwin, linux)", m.GOOS)
	}
}

func (m *ServiceManager) logPath() string {
	return filepath.Join(m.HomeDir, ".cache", "fleet", "daemon.log")
}

// BuildDaemonArgs builds the CLI argument list passed to `fleet` inside the service unit.
func BuildDaemonArgs(opts ServiceInstallOptions) []string {
	args := []string{}
	if cfg := strings.TrimSpace(opts.ConfigPath); cfg != "" {
		args = append(args, "--config", cfg)
	}
	args = append(args, "daemon")
	if v := strings.TrimSpace(opts.ListenAddr); v != "" {
		args = append(args, "--listen", v)
	}
	if v := strings.TrimSpace(opts.AdvertiseAddr); v != "" {
		args = append(args, "--advertise", v)
	}
	if opts.EnableTSNet {
		args = append(args, "--tsnet")
	}
	if v := strings.TrimSpace(opts.TSControlURL); v != "" {
		args = append(args, "--tsnet-control-url", v)
	}
	if opts.EnableIroh {
		args = append(args, "--iroh")
	}
	if opts.EnableIngress {
		args = append(args, "--ingress")
	}
	if v := strings.TrimSpace(opts.SyncTranscripts); v != "" {
		args = append(args, "--sync-transcripts", v)
	}
	if v := strings.TrimSpace(opts.Role); v != "" {
		args = append(args, "--role", v)
	}
	return args
}

// RenderLaunchdPlist renders a macOS launchd LaunchAgent plist for `fleet daemon`.
func RenderLaunchdPlist(homeDir, logPath string, opts ServiceInstallOptions) (string, error) {
	bin := strings.TrimSpace(opts.BinaryPath)
	if bin == "" {
		return "", errors.New("binary path is required")
	}
	argv := append([]string{bin}, BuildDaemonArgs(opts)...)
	var argLines strings.Builder
	for _, a := range argv {
		argLines.WriteString("\t\t<string>")
		argLines.WriteString(xmlEscape(a))
		argLines.WriteString("</string>\n")
	}
	pathEnv := strings.Join([]string{
		filepath.Join(homeDir, ".local", "share", "mise", "shims"),
		filepath.Join(homeDir, ".local", "bin"),
		filepath.Join(homeDir, ".cargo", "bin"),
		filepath.Join(homeDir, "go", "bin"),
		"/opt/homebrew/bin",
		"/opt/homebrew/sbin",
		"/usr/local/go/bin",
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
	}, ":")

	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
%s	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key>
		<string>%s</string>
		<key>HOME</key>
		<string>%s</string>
	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>StandardErrorPath</key>
	<string>%s</string>
</dict>
</plist>
`, xmlEscape(LaunchdLabel), argLines.String(), xmlEscape(pathEnv), xmlEscape(homeDir), xmlEscape(logPath), xmlEscape(logPath)), nil
}

// RenderLocalSystemdUnit renders a Linux systemd --user unit file for `fleet daemon`.
func RenderLocalSystemdUnit(opts ServiceInstallOptions) (string, error) {
	bin := strings.TrimSpace(opts.BinaryPath)
	if bin == "" {
		return "", errors.New("binary path is required")
	}
	argv := append([]string{bin}, BuildDaemonArgs(opts)...)
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = systemdQuoteArg(a)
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
`, strings.Join(quoted, " ")), nil
}

// Install writes the user service unit/plist and starts (or restarts) the fleet daemon.
func (m *ServiceManager) Install(ctx context.Context, opts ServiceInstallOptions) (ServiceStatus, error) {
	unitPath, err := m.unitPath()
	if err != nil {
		return ServiceStatus{}, err
	}
	if strings.TrimSpace(opts.BinaryPath) == "" {
		exe, err := os.Executable()
		if err != nil {
			return ServiceStatus{}, fmt.Errorf("resolve current fleet binary: %w", err)
		}
		opts.BinaryPath = exe
	}
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o750); err != nil {
		return ServiceStatus{}, fmt.Errorf("create service directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(m.logPath()), 0o750); err != nil {
		return ServiceStatus{}, fmt.Errorf("create fleet cache directory: %w", err)
	}

	switch m.GOOS {
	case "darwin":
		plist, err := RenderLaunchdPlist(m.HomeDir, m.logPath(), opts)
		if err != nil {
			return ServiceStatus{}, err
		}
		if err := writeServiceFileAtomic(unitPath, []byte(plist), 0o644); err != nil {
			return ServiceStatus{}, fmt.Errorf("write launchd plist: %w", err)
		}
		domain := fmt.Sprintf("gui/%d", m.UID)
		target := fmt.Sprintf("%s/%s", domain, LaunchdLabel)
		// Best-effort unload any prior definition before bootstrapping the updated plist.
		_, _ = m.runner().Run(ctx, "launchctl", "bootout", domain, unitPath)
		if out, err := m.runner().Run(ctx, "launchctl", "bootstrap", domain, unitPath); err != nil {
			return ServiceStatus{}, fmt.Errorf("launchctl bootstrap failed: %w: %s", err, strings.TrimSpace(out))
		}
		if out, err := m.runner().Run(ctx, "launchctl", "kickstart", "-k", target); err != nil {
			return ServiceStatus{}, fmt.Errorf("launchctl kickstart failed: %w: %s", err, strings.TrimSpace(out))
		}
		return m.Status(ctx)

	case "linux":
		unit, err := RenderLocalSystemdUnit(opts)
		if err != nil {
			return ServiceStatus{}, err
		}
		if err := writeServiceFileAtomic(unitPath, []byte(unit), 0o644); err != nil {
			return ServiceStatus{}, fmt.Errorf("write systemd unit: %w", err)
		}
		if out, err := m.runner().Run(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
			return ServiceStatus{}, fmt.Errorf("systemctl --user daemon-reload failed: %w: %s", err, strings.TrimSpace(out))
		}
		if out, err := m.runner().Run(ctx, "systemctl", "--user", "enable", SystemdServiceName); err != nil {
			return ServiceStatus{}, fmt.Errorf("systemctl --user enable failed: %w: %s", err, strings.TrimSpace(out))
		}
		if out, err := m.runner().Run(ctx, "systemctl", "--user", "restart", SystemdServiceName); err != nil {
			return ServiceStatus{}, fmt.Errorf("systemctl --user restart failed: %w: %s", err, strings.TrimSpace(out))
		}
		if u := strings.TrimSpace(m.User); u != "" {
			_, _ = m.runner().Run(ctx, "loginctl", "enable-linger", u)
		}
		return m.Status(ctx)

	default:
		return ServiceStatus{}, fmt.Errorf("local daemon service management is not supported on %s", m.GOOS)
	}
}

// Uninstall stops, disables, and removes the user-level fleet daemon service.
func (m *ServiceManager) Uninstall(ctx context.Context) (ServiceStatus, error) {
	unitPath, err := m.unitPath()
	if err != nil {
		return ServiceStatus{}, err
	}
	switch m.GOOS {
	case "darwin":
		domain := fmt.Sprintf("gui/%d", m.UID)
		_, _ = m.runner().Run(ctx, "launchctl", "bootout", domain, unitPath)
		if err := os.Remove(unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return ServiceStatus{}, fmt.Errorf("remove launchd plist: %w", err)
		}
		return ServiceStatus{
			Manager:     "launchd",
			ServiceName: LaunchdLabel,
			UnitPath:    unitPath,
			LogPath:     m.logPath(),
			Installed:   false,
			Running:     false,
			State:       "uninstalled",
		}, nil

	case "linux":
		_, _ = m.runner().Run(ctx, "systemctl", "--user", "disable", "--now", SystemdServiceName)
		if err := os.Remove(unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return ServiceStatus{}, fmt.Errorf("remove systemd unit: %w", err)
		}
		_, _ = m.runner().Run(ctx, "systemctl", "--user", "daemon-reload")
		return ServiceStatus{
			Manager:     "systemd-user",
			ServiceName: SystemdServiceName,
			UnitPath:    unitPath,
			Installed:   false,
			Running:     false,
			State:       "uninstalled",
		}, nil

	default:
		return ServiceStatus{}, fmt.Errorf("local daemon service management is not supported on %s", m.GOOS)
	}
}

// Status reports whether the user-level fleet daemon service is installed and running.
func (m *ServiceManager) Status(ctx context.Context) (ServiceStatus, error) {
	unitPath, err := m.unitPath()
	if err != nil {
		return ServiceStatus{}, err
	}
	_, statErr := os.Stat(unitPath)
	installed := statErr == nil

	switch m.GOOS {
	case "darwin":
		st := ServiceStatus{
			Manager:     "launchd",
			ServiceName: LaunchdLabel,
			UnitPath:    unitPath,
			LogPath:     m.logPath(),
			Installed:   installed,
			Enabled:     installed,
			State:       "not installed",
		}
		if !installed {
			return st, nil
		}
		target := fmt.Sprintf("gui/%d/%s", m.UID, LaunchdLabel)
		if out, runErr := m.runner().Run(ctx, "launchctl", "print", target); runErr == nil {
			st.State, st.Running, st.PID = parseLaunchctlPrint(out)
		} else {
			st.State = "stopped"
			st.Detail = strings.TrimSpace(out)
		}
		return st, nil

	case "linux":
		st := ServiceStatus{
			Manager:     "systemd-user",
			ServiceName: SystemdServiceName,
			UnitPath:    unitPath,
			Installed:   installed,
			State:       "not installed",
		}
		if !installed {
			return st, nil
		}
		if out, runErr := m.runner().Run(ctx, "systemctl", "--user", "show", SystemdServiceName, "--property=ActiveState,SubState,MainPID,UnitFileState"); runErr == nil {
			parseSystemdShow(out, &st)
		} else {
			st.State = "unknown"
			st.Detail = strings.TrimSpace(out)
		}
		return st, nil

	default:
		return ServiceStatus{}, fmt.Errorf("local daemon service management is not supported on %s", m.GOOS)
	}
}

func parseLaunchctlPrint(out string) (state string, running bool, pid int) {
	state = "loaded"
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if v, ok := strings.CutPrefix(line, "state = "); ok {
			state = strings.TrimSpace(v)
			if state == "running" {
				running = true
			}
		} else if v, ok := strings.CutPrefix(line, "pid = "); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				pid = n
			}
		}
	}
	if pid > 0 && state == "loaded" {
		state = "running"
		running = true
	}
	return state, running, pid
}

func parseSystemdShow(out string, st *ServiceStatus) {
	var active, sub string
	for _, raw := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(raw), "=")
		if !ok {
			continue
		}
		switch k {
		case "ActiveState":
			active = v
		case "SubState":
			sub = v
		case "MainPID":
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				st.PID = n
			}
		case "UnitFileState":
			st.Enabled = (v == "enabled" || v == "static")
		}
	}
	st.Running = (active == "active")
	switch {
	case active != "" && sub != "":
		st.State = fmt.Sprintf("%s (%s)", active, sub)
	case active != "":
		st.State = active
	default:
		st.State = "unknown"
	}
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func systemdQuoteArg(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n\"'\\") {
		return s
	}
	escaped := strings.ReplaceAll(s, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

func writeServiceFileAtomic(dst string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(dst), ".fleet-svc-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() { _ = os.Remove(tmp) }
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		cleanup()
		return err
	}
	return nil
}
