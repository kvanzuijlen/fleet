package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/kvanzuijlen/fleet/internal/fleet"
	"github.com/kvanzuijlen/fleet/internal/setupsync"
)

const maxCaptureBytes = 16 * 1024 * 1024

var (
	envKeyRe       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	TSNetAuthURLRe = regexp.MustCompile(`https://login\.tailscale\.com/[^\s"'<>]+|https?://[^\s"'<>]+/register/[^\s"'<>]+`)
)

// ValidateControlURL validates an optional Headscale / custom Tailscale control server URL.
func ValidateControlURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if strings.ContainsAny(raw, "\r\n") {
		return "", fmt.Errorf("control_url must not contain newline characters")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid control_url %q: %w", raw, err)
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", fmt.Errorf("invalid control_url %q: must be an http:// or https:// URL with a host", raw)
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// Transport is the pluggable communication layer between fleet nodes.
// Implementations cover local, LAN (UDP broadcast + HTTP), SSH, Tailscale, embedded tsnet, and iroh P2P.
type Transport interface {
	Name() string
	Probe(ctx context.Context, node fleet.Node) (fleet.CapabilityManifest, error)
	Exec(ctx context.Context, node fleet.Node, req fleet.ExecRequest) (fleet.ExecResult, error)
	GetSyncManifest(ctx context.Context, node fleet.Node, workspaceID string) (fleet.SyncManifest, error)
	PushArchive(ctx context.Context, node fleet.Node, workspaceID string, tarGz []byte, deletePaths []string) error
	PullArchive(ctx context.Context, node fleet.Node, workspaceID string, paths []string) ([]byte, error)
	EnsureEnv(ctx context.Context, node fleet.Node, workspaceID string) (fleet.EnvEnsureResult, error)
}

// StreamingTransport is optionally implemented by transports that stream stdout/stderr live.
type StreamingTransport interface {
	ExecStream(ctx context.Context, node fleet.Node, req fleet.ExecRequest, stdout, stderr io.Writer) (fleet.ExecResult, error)
}

// UpgradableTransport is implemented by daemon-backed transports (lan, tailscale, tsnet, iroh)
// that support SSH-free binary upgrades via POST /v1/upgrade.
type UpgradableTransport interface {
	Upgrade(ctx context.Context, node fleet.Node, binBytes []byte, sha256Hex string) (fleet.UpgradeResult, error)
}

// ProgressUpgradableTransport is optionally implemented by transports that can stream live upload progress.
type ProgressUpgradableTransport interface {
	UpgradeWithProgress(ctx context.Context, node fleet.Node, binBytes []byte, sha256Hex string, progress io.Writer) (fleet.UpgradeResult, error)
}

// PullUpgradableTransport is implemented by daemon-backed transports that support peer-side
// release downloads via POST /v1/upgrade/pull (`fleet upgrade --peer-download`).
type PullUpgradableTransport interface {
	UpgradePull(ctx context.Context, node fleet.Node, req fleet.UpgradePullRequest) (fleet.UpgradeResult, error)
}

// SetupTransport is implemented by daemon-backed transports (lan, tailscale, tsnet, iroh)
// that support opt-in MCP configuration syncing via /v1/setup/mcp endpoints.
type SetupTransport interface {
	ExportSetupMCP(ctx context.Context, node fleet.Node, clients []string, opts setupsync.ExportOptions) (setupsync.HostMCPExport, error)
	MergeSetupMCP(ctx context.Context, node fleet.Node, req setupsync.MergeMCPRequest) (setupsync.MergeMCPResponse, error)
}

// ForwardingTransport is optionally implemented by transports that resolve custom tunnel endpoints
// or custom dialers for TCP port forwarding (such as embedded tsnet and Iroh P2P).
type ForwardingTransport interface {
	TunnelEndpoint(ctx context.Context, node fleet.Node) (fleet.Node, func(ctx context.Context, network, addr string) (net.Conn, error), error)
}

// ProfileSyncTransport is implemented by daemon-backed transports that support syncing
// standalone profiles.json across fleet hosts via /v1/setup/profiles*.
type ProfileSyncTransport interface {
	ExportSetupProfiles(ctx context.Context, node fleet.Node, includeSecrets bool) (setupsync.HostProfilesExport, error)
	MergeSetupProfiles(ctx context.Context, node fleet.Node, req setupsync.MergeProfilesRequest) (setupsync.ProfileMergeReport, error)
}

// PeerSyncTransport is implemented by daemon-backed transports that support syncing
// standalone token-free peers.json across fleet hosts via /v1/setup/peers*.
type PeerSyncTransport interface {
	ExportSetupPeers(ctx context.Context, node fleet.Node) (setupsync.HostPeersExport, error)
	MergeSetupPeers(ctx context.Context, node fleet.Node, req setupsync.MergePeersRequest) (setupsync.PeerMergeReport, error)
}

// JobTransport is implemented by daemon-backed transports (lan, tailscale, tsnet, iroh)
// that support background / auto-detaching jobs via /v1/jobs.
type JobTransport interface {
	StartJob(ctx context.Context, node fleet.Node, req fleet.JobStartRequest) (fleet.JobInfo, error)
	GetJob(ctx context.Context, node fleet.Node, jobID string, outOpts fleet.OutputOptions) (fleet.JobInfo, error)
	WaitJob(ctx context.Context, node fleet.Node, jobID string, waitSec int, outOpts fleet.OutputOptions) (fleet.JobInfo, error)
	ListJobs(ctx context.Context, node fleet.Node) ([]fleet.JobInfo, error)
	CancelJob(ctx context.Context, node fleet.Node, jobID string) (fleet.JobInfo, error)
}

// ResolveExistingDir expands a leading "~" or "~/" against the current user's home directory,
// validates the path contains no NUL bytes, and confirms it refers to an existing directory.
func ResolveExistingDir(dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", nil
	}
	if strings.ContainsRune(dir, '\x00') {
		return "", fmt.Errorf("invalid directory path containing NUL byte")
	}
	if dir == "~" || strings.HasPrefix(dir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand home directory for %q: %w", dir, err)
		}
		if dir == "~" {
			dir = home
		} else {
			dir = filepath.Join(home, dir[2:])
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolve directory %q: %w", dir, err)
	}
	st, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("remote_cwd %q: %w", dir, err)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("remote_cwd %q is not a directory", dir)
	}
	return abs, nil
}

// Manager dispatches operations to the registered Transport matching each node.
type Manager struct {
	mu         sync.RWMutex
	transports map[string]Transport
}

// NewManager creates an empty transport Manager.
func NewManager() *Manager {
	return &Manager{
		transports: make(map[string]Transport),
	}
}

// Register adds a transport implementation under its Name().
func (m *Manager) Register(t Transport) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.transports[t.Name()] = t
}

// Get retrieves the transport for a given name.
func (m *Manager) Get(name string) (Transport, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.transports[name]
	if !ok {
		return nil, fmt.Errorf("transport %q is not registered", name)
	}
	return t, nil
}

// Close closes every registered transport that implements io.Closer (such as TSNet and Iroh).
func (m *Manager) Close() error {
	m.mu.RLock()
	list := make([]Transport, 0, len(m.transports))
	for _, t := range m.transports {
		list = append(list, t)
	}
	m.mu.RUnlock()

	var errs []error
	for _, t := range list {
		if c, ok := t.(io.Closer); ok {
			if err := c.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close transport %s: %w", t.Name(), err))
			}
		}
	}
	return errors.Join(errs...)
}

// httpDelegate shares the full daemon HTTP RPC method set across transports (Iroh, TSNet)
// that dynamically resolve a *LAN client and target node per call.
type httpDelegate struct {
	resolve func(ctx context.Context, node fleet.Node) (*LAN, fleet.Node, error)
}

func (d httpDelegate) Probe(ctx context.Context, node fleet.Node) (fleet.CapabilityManifest, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return fleet.CapabilityManifest{}, err
	}
	return lan.Probe(ctx, rn)
}

func (d httpDelegate) Exec(ctx context.Context, node fleet.Node, req fleet.ExecRequest) (fleet.ExecResult, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return fleet.ExecResult{}, err
	}
	return lan.Exec(ctx, rn, req)
}

func (d httpDelegate) ExecStream(ctx context.Context, node fleet.Node, req fleet.ExecRequest, stdout, stderr io.Writer) (fleet.ExecResult, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return fleet.ExecResult{}, err
	}
	return lan.ExecStream(ctx, rn, req, stdout, stderr)
}

func (d httpDelegate) GetSyncManifest(ctx context.Context, node fleet.Node, workspaceID string) (fleet.SyncManifest, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return fleet.SyncManifest{}, err
	}
	return lan.GetSyncManifest(ctx, rn, workspaceID)
}

func (d httpDelegate) PushArchive(ctx context.Context, node fleet.Node, workspaceID string, tarGz []byte, deletePaths []string) error {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return err
	}
	return lan.PushArchive(ctx, rn, workspaceID, tarGz, deletePaths)
}

func (d httpDelegate) PullArchive(ctx context.Context, node fleet.Node, workspaceID string, paths []string) ([]byte, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return nil, err
	}
	return lan.PullArchive(ctx, rn, workspaceID, paths)
}

func (d httpDelegate) EnsureEnv(ctx context.Context, node fleet.Node, workspaceID string) (fleet.EnvEnsureResult, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return fleet.EnvEnsureResult{}, err
	}
	return lan.EnsureEnv(ctx, rn, workspaceID)
}

func (d httpDelegate) TSNetStatus(ctx context.Context, node fleet.Node) (fleet.TSNetStatus, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return fleet.TSNetStatus{}, err
	}
	return lan.TSNetStatus(ctx, rn)
}

func (d httpDelegate) IrohStatus(ctx context.Context, node fleet.Node) (fleet.IrohStatus, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return fleet.IrohStatus{}, err
	}
	return lan.IrohStatus(ctx, rn)
}

func (d httpDelegate) Upgrade(ctx context.Context, node fleet.Node, binBytes []byte, sha256Hex string) (fleet.UpgradeResult, error) {
	return d.UpgradeWithProgress(ctx, node, binBytes, sha256Hex, nil)
}

func (d httpDelegate) UpgradeWithProgress(ctx context.Context, node fleet.Node, binBytes []byte, sha256Hex string, progress io.Writer) (fleet.UpgradeResult, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return fleet.UpgradeResult{}, err
	}
	return lan.UpgradeWithProgress(ctx, rn, binBytes, sha256Hex, progress)
}

func (d httpDelegate) UpgradePull(ctx context.Context, node fleet.Node, req fleet.UpgradePullRequest) (fleet.UpgradeResult, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return fleet.UpgradeResult{}, err
	}
	return lan.UpgradePull(ctx, rn, req)
}

func (d httpDelegate) ExportSetupMCP(ctx context.Context, node fleet.Node, clients []string, opts setupsync.ExportOptions) (setupsync.HostMCPExport, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return setupsync.HostMCPExport{}, err
	}
	return lan.ExportSetupMCP(ctx, rn, clients, opts)
}

func (d httpDelegate) MergeSetupMCP(ctx context.Context, node fleet.Node, req setupsync.MergeMCPRequest) (setupsync.MergeMCPResponse, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return setupsync.MergeMCPResponse{}, err
	}
	return lan.MergeSetupMCP(ctx, rn, req)
}

func (d httpDelegate) ExportSetupProfiles(ctx context.Context, node fleet.Node, includeSecrets bool) (setupsync.HostProfilesExport, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return setupsync.HostProfilesExport{}, err
	}
	return lan.ExportSetupProfiles(ctx, rn, includeSecrets)
}

func (d httpDelegate) MergeSetupProfiles(ctx context.Context, node fleet.Node, req setupsync.MergeProfilesRequest) (setupsync.ProfileMergeReport, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return setupsync.ProfileMergeReport{}, err
	}
	return lan.MergeSetupProfiles(ctx, rn, req)
}

func (d httpDelegate) ExportSetupPeers(ctx context.Context, node fleet.Node) (setupsync.HostPeersExport, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return setupsync.HostPeersExport{}, err
	}
	return lan.ExportSetupPeers(ctx, rn)
}

func (d httpDelegate) MergeSetupPeers(ctx context.Context, node fleet.Node, req setupsync.MergePeersRequest) (setupsync.PeerMergeReport, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return setupsync.PeerMergeReport{}, err
	}
	return lan.MergeSetupPeers(ctx, rn, req)
}

func (d httpDelegate) StartJob(ctx context.Context, node fleet.Node, req fleet.JobStartRequest) (fleet.JobInfo, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return fleet.JobInfo{}, err
	}
	return lan.StartJob(ctx, rn, req)
}

func (d httpDelegate) GetJob(ctx context.Context, node fleet.Node, jobID string, outOpts fleet.OutputOptions) (fleet.JobInfo, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return fleet.JobInfo{}, err
	}
	return lan.GetJob(ctx, rn, jobID, outOpts)
}

func (d httpDelegate) WaitJob(ctx context.Context, node fleet.Node, jobID string, waitSec int, outOpts fleet.OutputOptions) (fleet.JobInfo, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return fleet.JobInfo{}, err
	}
	return lan.WaitJob(ctx, rn, jobID, waitSec, outOpts)
}

func (d httpDelegate) ListJobs(ctx context.Context, node fleet.Node) ([]fleet.JobInfo, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return nil, err
	}
	return lan.ListJobs(ctx, rn)
}

func (d httpDelegate) CancelJob(ctx context.Context, node fleet.Node, jobID string) (fleet.JobInfo, error) {
	lan, rn, err := d.resolve(ctx, node)
	if err != nil {
		return fleet.JobInfo{}, err
	}
	return lan.CancelJob(ctx, rn, jobID)
}

// cappedBuffer captures up to maxBytes in memory while silently discarding excess bytes
// so streaming commands cannot exhaust RAM.
type cappedBuffer struct {
	buf       bytes.Buffer
	maxBytes  int
	truncated bool
}

func newCappedBuffer(maxBytes int) *cappedBuffer {
	if maxBytes <= 0 {
		maxBytes = maxCaptureBytes
	}
	return &cappedBuffer{maxBytes: maxBytes}
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	remaining := c.maxBytes - c.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			_, _ = c.buf.Write(p[:remaining])
			c.truncated = true
		} else {
			_, _ = c.buf.Write(p)
		}
	} else if len(p) > 0 {
		c.truncated = true
	}
	return origLen, nil
}

func (c *cappedBuffer) WriteString(s string) (int, error) {
	return c.Write([]byte(s))
}

func (c *cappedBuffer) String() string {
	if c.truncated {
		return c.buf.String() + "\n... [output truncated at capture limit]"
	}
	return c.buf.String()
}

// ValidateEnvKey checks that k is a valid POSIX shell environment variable name.
func ValidateEnvKey(k string) error {
	if !envKeyRe.MatchString(k) {
		return fmt.Errorf("invalid environment variable name %q", k)
	}
	return nil
}

// IsSafeRelPath reports whether p is a safe, non-empty relative path without traversal.
func IsSafeRelPath(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	clean := path.Clean(strings.ReplaceAll(p, "\\", "/"))
	return clean != "." && clean != ".." && !strings.HasPrefix(clean, "../") && !strings.HasPrefix(clean, "/")
}

// NormalizeOS normalizes uname -s output to Go GOOS conventions.
func NormalizeOS(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// NormalizeArch normalizes uname -m output to Go GOARCH conventions.
func NormalizeArch(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	default:
		return strings.ToLower(strings.TrimSpace(s))
	}
}

// ShellQuote wraps s in POSIX single quotes with internal single quotes escaped.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// SanitizeTSHostname converts s into a valid lowercase Tailscale MagicDNS hostname label.
func SanitizeTSHostname(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else if r == '_' || r == '.' || r == ' ' {
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
}
