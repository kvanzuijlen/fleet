package fleet

import (
	"slices"
	"time"
)

// GPUInfo describes an accelerator available on a node.
type GPUInfo struct {
	Vendor  string `json:"vendor"`            // nvidia, apple, amd, intel
	Model   string `json:"model"`             // e.g. "NVIDIA RTX 4090", "Apple M3 Max"
	VRAMMB  int64  `json:"vram_mb,omitempty"` // VRAM in MiB (or unified memory on Apple Silicon)
	Runtime string `json:"runtime,omitempty"` // cuda, metal, rocm
}

// CapabilityManifest describes a device's OS, hardware, and installed toolchains.
type CapabilityManifest struct {
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	Hostname       string    `json:"hostname"`
	OS             string    `json:"os"`   // darwin, linux, windows
	Arch           string    `json:"arch"` // arm64, amd64
	CPUCores       int       `json:"cpu_cores"`
	MemoryMB       int64     `json:"memory_mb,omitempty"`
	GPUs           []GPUInfo `json:"gpus,omitempty"`
	Tools          []string  `json:"tools,omitempty"` // detected CLI binaries
	Tags           []string  `json:"tags,omitempty"`  // user labels e.g. "gpu", "work-mac"
	Load1m         float64   `json:"load_1m,omitempty"`
	Load5m         float64   `json:"load_5m,omitempty"`
	Load15m        float64   `json:"load_15m,omitempty"`
	WorkRoot       string    `json:"work_root,omitempty"`       // remote workspace cache root
	Version        string    `json:"version,omitempty"`         // running fleet build/release version (e.g. "v0.3.0" or "dev")
	Commit         string    `json:"commit,omitempty"`          // short git commit SHA injected at build time
	BuildDate      string    `json:"build_date,omitempty"`      // RFC3339 UTC build timestamp injected at build time
	BinarySHA256   string    `json:"binary_sha256,omitempty"`   // short SHA-256 fingerprint of running fleet binary
	ManagedRuntime string    `json:"managed_runtime,omitempty"` // non-empty when externally managed (home-assistant, docker, podman, kubernetes, managed)
	Role           string    `json:"role,omitempty"`            // "worker" (default) or "hub" (relay/dashboard node excluded from auto-routing and MCP/skills sync)
	ProbedAt       time.Time `json:"probed_at"`
}

// HasTool checks whether the node advertises the given binary/tool name.
func (m CapabilityManifest) HasTool(tool string) bool {
	return slices.Contains(m.Tools, tool)
}

// HasTag checks whether the node has the given tag.
func (m CapabilityManifest) HasTag(tag string) bool {
	return slices.Contains(m.Tags, tag)
}

// IsHub reports whether this node acts as a relay/dashboard hub rather than a general compute worker.
func (m CapabilityManifest) IsHub() bool {
	return m.Role == "hub" || (m.Role == "" && m.ManagedRuntime == "home-assistant")
}

// IsContainerWorker reports whether this node is a generic containerized worker (docker/podman/kubernetes).
func (m CapabilityManifest) IsContainerWorker() bool {
	if m.IsHub() {
		return false
	}
	switch m.ManagedRuntime {
	case "docker", "podman", "kubernetes":
		return true
	default:
		return false
	}
}

// SkipsTranscriptAutoSync reports whether multi-host transcript sync should skip this node by default.
// Home Assistant hubs stay enabled (they act as always-on transcript relays); generic containers are skipped.
func (m CapabilityManifest) SkipsTranscriptAutoSync() bool {
	return m.IsContainerWorker()
}

// SkipsDesktopSetupSync reports whether multi-host MCP/skills sync should skip this node by default.
func (m CapabilityManifest) SkipsDesktopSetupSync() bool {
	return m.IsHub() || m.IsContainerWorker()
}

// HasCUDA returns true if the node advertises an NVIDIA/CUDA GPU or nvidia-smi.
func (m CapabilityManifest) HasCUDA() bool {
	for _, g := range m.GPUs {
		if g.Runtime == "cuda" || g.Vendor == "nvidia" {
			return true
		}
	}
	return m.HasTool("nvidia-smi")
}

// Node represents a registered device in the fleet.
type Node struct {
	Name              string             `json:"name"`
	Transport         string             `json:"transport"`                    // active transport: local, lan, ssh, tailscale, tsnet, iroh
	Address           string             `json:"address,omitempty"`            // active address
	FallbackTransport string             `json:"fallback_transport,omitempty"` // configured fallback transport (e.g. tsnet)
	FallbackAddress   string             `json:"fallback_address,omitempty"`   // configured fallback address
	Token             string             `json:"-"`                            // bearer token for LAN/HTTP transports (never serialized to CLI/MCP output)
	Local             bool               `json:"local,omitempty"`
	Online            bool               `json:"online"`
	LastSeen          time.Time          `json:"last_seen,omitempty"`
	Manifest          CapabilityManifest `json:"manifest"`
}

// FileEntry represents a single file's metadata for delta synchronization.
type FileEntry struct {
	Path    string `json:"path"` // slash-separated relative path
	Size    int64  `json:"size"`
	Mode    uint32 `json:"mode"`
	ModTime int64  `json:"mod_time_unix"`
	SHA256  string `json:"sha256"`
	Locked  bool   `json:"locked,omitempty"` // true when actively held open (e.g. live SQLite WAL) and must not be synced
}

// SyncManifest is a snapshot of workspace files for computing deltas.
type SyncManifest struct {
	WorkspaceID string      `json:"workspace_id"`
	Files       []FileEntry `json:"files"`
}

// ExecRequest is sent to a node to execute a command inside a workspace or explicit remote_cwd.
type ExecRequest struct {
	WorkspaceID string            `json:"workspace_id,omitempty"`
	WorkDir     string            `json:"work_dir,omitempty"`   // explicit working dir for local runs
	RemoteCWD   string            `json:"remote_cwd,omitempty"` // explicit working dir on the target host (used when no workspace sync is needed)
	Command     string            `json:"command"`
	Args        []string          `json:"args,omitempty"`
	Shell       bool              `json:"shell,omitempty"` // run via sh -c when true
	Env         map[string]string `json:"env,omitempty"`   // ephemeral env vars for this command only
	TimeoutSec  int               `json:"timeout_sec,omitempty"`
}

// ExecResult contains the output and exit status of an executed command.
type ExecResult struct {
	NodeName   string `json:"node_name"`
	ExitCode   int    `json:"exit_code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	DurationMS int64  `json:"duration_ms"`
}

// StreamEvent is a single NDJSON frame emitted by POST /v1/exec/stream.
type StreamEvent struct {
	Type       string `json:"type"` // stdout, stderr, exit, error
	Data       string `json:"data,omitempty"`
	ExitCode   int    `json:"exit_code,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	Error      string `json:"error,omitempty"`
}

// EnvStepResult captures the outcome of one declarative environment step (e.g. mise, uv, npm).
type EnvStepResult struct {
	Manager    string `json:"manager"` // mise, nix, devbox, uv, pnpm, npm, bun, go, cargo
	Command    string `json:"command"`
	Cached     bool   `json:"cached"`
	Skipped    bool   `json:"skipped"`
	Reason     string `json:"reason,omitempty"`
	ExitCode   int    `json:"exit_code"`
	Output     string `json:"output,omitempty"`
	DurationMS int64  `json:"duration_ms"`
}

// EnvEnsureResult summarizes environment materialization on a host.
type EnvEnsureResult struct {
	WorkspaceID string          `json:"workspace_id"`
	NodeName    string          `json:"node_name"`
	Steps       []EnvStepResult `json:"steps,omitempty"`
	Ready       bool            `json:"ready"`
}

// UpgradePullRequest instructs a remote daemon (POST /v1/upgrade/pull) to download
// and verify a GitHub Release directly on the peer instead of uploading from the caller.
type UpgradePullRequest struct {
	Version string `json:"version,omitempty"` // explicit tag (e.g. "v0.3.0"); empty = latest release
	Repo    string `json:"repo,omitempty"`    // optional owner/repo override
	Force   bool   `json:"force,omitempty"`
}

// UpgradeResult is returned by POST /v1/upgrade and POST /v1/upgrade/pull on a remote fleet daemon.
type UpgradeResult struct {
	Status     string `json:"status"`
	NodeName   string `json:"node_name"`
	Version    string `json:"version,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	Restarting bool   `json:"restarting"`
}

// TSNetStatus reports the live state of a node's embedded Tailscale or Headscale (tsnet) listener.
type TSNetStatus struct {
	Enabled      bool   `json:"enabled"`
	BackendState string `json:"backend_state,omitempty"` // Starting, NeedsLogin, Running, etc.
	AuthURL      string `json:"auth_url,omitempty"`
	TailscaleIP  string `json:"tailscale_ip,omitempty"`
	Hostname     string `json:"hostname,omitempty"`
	ControlURL   string `json:"control_url,omitempty"`
}

// IrohStatus reports the live state of a node's pure-P2P Iroh (`dumbpipe`) listener.
type IrohStatus struct {
	Enabled bool   `json:"enabled"`
	Ticket  string `json:"ticket,omitempty"`
	Error   string `json:"error,omitempty"`
}

// JobStatus describes the lifecycle state of a daemon-managed background job.
type JobStatus string

const (
	JobRunning   JobStatus = "running"
	JobCompleted JobStatus = "completed"
	JobFailed    JobStatus = "failed"
	JobCancelled JobStatus = "cancelled"
)

// JobStartRequest starts an asynchronous (or wait-then-detach) command on a daemon node.
type JobStartRequest struct {
	ExecRequest
	WaitSec        int  `json:"wait_sec,omitempty"`         // wait up to N seconds for completion before detaching
	FoldOutput     bool `json:"fold_output,omitempty"`      // collapse \r and progress-bar spam in returned stdout/stderr
	TailLines      int  `json:"tail_lines,omitempty"`       // optional line tail limit on returned stdout/stderr
	MaxOutputBytes int  `json:"max_output_bytes,omitempty"` // optional byte cap on returned stdout/stderr
}

// JobInfo is a point-in-time snapshot of a background job's state and captured logs.
type JobInfo struct {
	ID          string     `json:"id"`
	NodeName    string     `json:"node_name"`
	Command     string     `json:"command"`
	WorkspaceID string     `json:"workspace_id,omitempty"`
	RemoteCWD   string     `json:"remote_cwd,omitempty"`
	Status      JobStatus  `json:"status"`
	Detached    bool       `json:"detached,omitempty"`
	ExitCode    int        `json:"exit_code"`
	Error       string     `json:"error,omitempty"`
	StartedAt   time.Time  `json:"started_at"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	DurationMS  int64      `json:"duration_ms"`
	Stdout      string     `json:"stdout,omitempty"`
	Stderr      string     `json:"stderr,omitempty"`
	StdoutBytes int        `json:"stdout_bytes,omitempty"`
	StderrBytes int        `json:"stderr_bytes,omitempty"`
}
