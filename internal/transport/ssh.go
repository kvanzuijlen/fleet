package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/kvanzuijlen/fleet/internal/fleet"
	"github.com/kvanzuijlen/fleet/internal/probe"
)

// SSH executes commands and syncs workspaces over OpenSSH, automatically honoring ~/.ssh/config,
// ProxyJump, and the user's SSH agent—even when the remote host does not run `fleet daemon`.
type SSH struct {
	SSHBinary string // defaults to "ssh"
}

// NewSSH creates a new OpenSSH transport.
func NewSSH() *SSH {
	return &SSH{SSHBinary: "ssh"}
}

func (s *SSH) Name() string { return "ssh" }

func (s *SSH) sshBin() string {
	if s.SSHBinary != "" {
		return s.SSHBinary
	}
	return "ssh"
}

func (s *SSH) remoteWorkDir(node fleet.Node, workspaceID string) string {
	root := node.Manifest.WorkRoot
	if root == "" {
		root = "$HOME/.cache/fleet/workspaces"
	}
	return path.Join(root, workspaceID)
}

// Probe collects OS, arch, CPU, GPU, and installed toolchains over a single lightweight SSH call.
func (s *SSH) Probe(ctx context.Context, node fleet.Node) (fleet.CapabilityManifest, error) {
	toolList := strings.Join(probe.CandidateTools, " ")
	script := fmt.Sprintf(`
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m)
HOST=$(hostname)
CORES=$(nproc 2>/dev/null || sysctl -n hw.ncpu 2>/dev/null || echo 1)
TOOLS=""
for t in %s; do
  if command -v "$t" >/dev/null 2>&1; then TOOLS="$TOOLS $t"; fi
done
GPU=""
if command -v nvidia-smi >/dev/null 2>&1; then
  GPU=$(nvidia-smi --query-gpu=name,memory.total --format=csv,noheader,nounits 2>/dev/null | head -n 1)
fi
printf 'OS=%%s\nARCH=%%s\nHOST=%%s\nCORES=%%s\nTOOLS=%%s\nGPU=%%s\n' "$OS" "$ARCH" "$HOST" "$CORES" "$TOOLS" "$GPU"
`, toolList)

	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, stderr, code, err := s.runSSH(pctx, node.Address, script, nil)
	if err != nil || code != 0 {
		return fleet.CapabilityManifest{}, fmt.Errorf("ssh probe %s failed (code %d): %w %s", node.Address, code, err, strings.TrimSpace(stderr))
	}

	m := fleet.CapabilityManifest{
		ID:       "ssh-" + node.Name,
		Name:     node.Name,
		Tags:     append([]string(nil), node.Manifest.Tags...),
		WorkRoot: node.Manifest.WorkRoot,
		ProbedAt: time.Now().UTC(),
	}

	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "OS":
			m.OS = NormalizeOS(v)
		case "ARCH":
			m.Arch = NormalizeArch(v)
		case "HOST":
			m.Hostname = v
		case "CORES":
			m.CPUCores, _ = strconv.Atoi(v)
		case "TOOLS":
			if v != "" {
				m.Tools = strings.Fields(v)
			}
		case "GPU":
			if v != "" {
				parts := strings.Split(v, ",")
				var vram int64
				if len(parts) > 1 {
					vram, _ = strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
				}
				m.GPUs = append(m.GPUs, fleet.GPUInfo{
					Vendor:  "nvidia",
					Model:   strings.TrimSpace(parts[0]),
					VRAMMB:  vram,
					Runtime: "cuda",
				})
			}
		}
	}
	return m, nil
}

func (s *SSH) Exec(ctx context.Context, node fleet.Node, req fleet.ExecRequest) (fleet.ExecResult, error) {
	return s.ExecStream(ctx, node, req, nil, nil)
}

func (s *SSH) ExecStream(ctx context.Context, node fleet.Node, req fleet.ExecRequest, liveOut, liveErr io.Writer) (fleet.ExecResult, error) {
	runCtx := ctx
	var cancel context.CancelFunc
	if req.TimeoutSec > 0 {
		runCtx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutSec)*time.Second)
		defer cancel()
	}

	var envPrefix strings.Builder
	for k, v := range req.Env {
		if err := ValidateEnvKey(k); err != nil {
			return fleet.ExecResult{}, err
		}
		fmt.Fprintf(&envPrefix, "export %s=%s; ", k, ShellQuote(v))
	}

	cmdStr := req.Command
	if !req.Shell && len(req.Args) > 0 {
		quoted := make([]string, 0, 1+len(req.Args))
		quoted = append(quoted, ShellQuote(req.Command))
		for _, a := range req.Args {
			quoted = append(quoted, ShellQuote(a))
		}
		cmdStr = strings.Join(quoted, " ")
	}

	var script string
	if strings.TrimSpace(req.RemoteCWD) != "" {
		if strings.ContainsRune(req.RemoteCWD, '\x00') {
			return fleet.ExecResult{}, fmt.Errorf("invalid remote_cwd containing NUL byte")
		}
		quotedDir := quoteRemoteHomePath(strings.TrimSpace(req.RemoteCWD))
		script = fmt.Sprintf("cd -- %s && %s%s", quotedDir, envPrefix.String(), cmdStr)
	} else {
		workDir := s.remoteWorkDir(node, req.WorkspaceID)
		quotedDir := quoteRemoteHomePath(workDir)
		script = fmt.Sprintf("mkdir -p -- %s && cd -- %s && %s%s", quotedDir, quotedDir, envPrefix.String(), cmdStr)
	}
	start := time.Now()
	stdout, stderr, code, err := s.runSSHStream(runCtx, node.Address, script, nil, liveOut, liveErr)
	dur := time.Since(start).Milliseconds()

	res := fleet.ExecResult{
		NodeName:   node.Name,
		ExitCode:   code,
		Stdout:     stdout,
		Stderr:     stderr,
		DurationMS: dur,
	}
	if runCtx.Err() != nil {
		return res, fmt.Errorf("ssh exec interrupted: %w", runCtx.Err())
	}
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			return res, fmt.Errorf("ssh exec transport failure: %w", err)
		}
		// Exit code 255 from OpenSSH indicates an SSH transport/connection failure rather than remote command exit.
		if ee.ExitCode() == 255 {
			return res, fmt.Errorf("ssh connection failed (exit 255): %s", strings.TrimSpace(stderr))
		}
	}
	return res, nil
}

// GetSyncManifest computes a remote SHA-256 manifest over SSH using inline python3.
func (s *SSH) GetSyncManifest(ctx context.Context, node fleet.Node, workspaceID string) (fleet.SyncManifest, error) {
	workDir := s.remoteWorkDir(node, workspaceID)
	pyScript := fmt.Sprintf(`python3 - %s %s <<'PY'
import hashlib, json, os, sys
root = os.path.expandvars(os.path.expanduser(sys.argv[1]))
ws_id = sys.argv[2]
excluded = {'.git', 'node_modules', '.venv', 'venv', '__pycache__', 'target', '.next', '.cache'}
files = []
if os.path.isdir(root):
    for dp, dns, fns in os.walk(root):
        dns[:] = [d for d in dns if d not in excluded]
        for fn in fns:
            if fn in ('.DS_Store', '.fleet-env-cache.json'):
                continue
            fp = os.path.join(dp, fn)
            if not os.path.isfile(fp) or os.path.islink(fp):
                continue
            st = os.stat(fp)
            if st.st_size > 50 * 1024 * 1024:
                continue
            h = hashlib.sha256()
            with open(fp, 'rb') as f:
                for chunk in iter(lambda: f.read(65536), b''):
                    h.update(chunk)
            rel = os.path.relpath(fp, root).replace(os.sep, '/')
            files.append({'path': rel, 'size': st.st_size, 'mode': st.st_mode & 0o777, 'mod_time_unix': int(st.st_mtime), 'sha256': h.hexdigest()})
files.sort(key=lambda x: x['path'])
print(json.dumps({'workspace_id': ws_id, 'files': files}))
PY`, quoteRemoteHomePath(workDir), ShellQuote(workspaceID))

	out, stderr, code, err := s.runSSH(ctx, node.Address, pyScript, nil)
	if err != nil || code != 0 {
		// Fall back to empty manifest so first push still succeeds even without python3.
		if strings.Contains(stderr, "not found") {
			return fleet.SyncManifest{WorkspaceID: workspaceID}, nil
		}
		return fleet.SyncManifest{}, fmt.Errorf("ssh manifest failed (code %d): %w %s", code, err, strings.TrimSpace(stderr))
	}
	var m fleet.SyncManifest
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		return fleet.SyncManifest{}, fmt.Errorf("parse ssh manifest: %w", err)
	}
	return m, nil
}

func (s *SSH) PushArchive(ctx context.Context, node fleet.Node, workspaceID string, tarGz []byte, deletePaths []string) error {
	for _, p := range deletePaths {
		if !IsSafeRelPath(p) {
			return fmt.Errorf("unsafe delete path %q", p)
		}
	}
	workDir := s.remoteWorkDir(node, workspaceID)
	quotedDir := quoteRemoteHomePath(workDir)
	var b strings.Builder
	fmt.Fprintf(&b, "mkdir -p -- %s && cd -- %s", quotedDir, quotedDir)
	if len(tarGz) > 0 {
		b.WriteString(" && tar -xzf -")
	}
	for _, p := range deletePaths {
		fmt.Fprintf(&b, " && rm -f -- %s", ShellQuote(p))
	}
	_, stderr, code, err := s.runSSH(ctx, node.Address, b.String(), tarGz)
	if err != nil || code != 0 {
		return fmt.Errorf("ssh push archive failed (code %d): %w %s", code, err, strings.TrimSpace(stderr))
	}
	return nil
}

func (s *SSH) PullArchive(ctx context.Context, node fleet.Node, workspaceID string, paths []string) ([]byte, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	workDir := s.remoteWorkDir(node, workspaceID)
	quoted := make([]string, 0, len(paths))
	for _, p := range paths {
		if !IsSafeRelPath(p) {
			return nil, fmt.Errorf("unsafe pull path %q", p)
		}
		quoted = append(quoted, ShellQuote(p))
	}
	script := fmt.Sprintf("cd -- %s && tar -czf - -- %s", quoteRemoteHomePath(workDir), strings.Join(quoted, " "))
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=8",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"--",
		node.Address,
		script,
	}
	cmd := exec.CommandContext(ctx, s.sshBin(), args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ssh pull archive: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func (s *SSH) EnsureEnv(ctx context.Context, node fleet.Node, workspaceID string) (fleet.EnvEnsureResult, error) {
	envCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		envCtx, cancel = context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
	}
	workDir := s.remoteWorkDir(node, workspaceID)
	script := fmt.Sprintf(`cd -- %s || exit 0
if [ -f mise.toml ] || [ -f .tool-versions ]; then if command -v mise >/dev/null 2>&1; then mise install --yes || exit $?; fi; fi
if [ -f uv.lock ] || [ -f pyproject.toml ]; then if command -v uv >/dev/null 2>&1; then uv sync || exit $?; fi; fi
if [ -f pnpm-lock.yaml ]; then if command -v pnpm >/dev/null 2>&1; then pnpm install --frozen-lockfile || exit $?; fi;
elif [ -f bun.lock ] || [ -f bun.lockb ]; then if command -v bun >/dev/null 2>&1; then bun install --frozen-lockfile || exit $?; fi;
elif [ -f package-lock.json ]; then if command -v npm >/dev/null 2>&1; then npm ci || exit $?; fi; fi
if [ -f go.mod ]; then if command -v go >/dev/null 2>&1; then go mod download || exit $?; fi; fi
if [ -f Cargo.toml ]; then if command -v cargo >/dev/null 2>&1; then cargo fetch || exit $?; fi; fi
`, quoteRemoteHomePath(workDir))
	start := time.Now()
	stdout, stderr, code, err := s.runSSH(envCtx, node.Address, script, nil)
	res := fleet.EnvEnsureResult{
		WorkspaceID: workspaceID,
		NodeName:    node.Name,
		Ready:       code == 0 && err == nil,
		Steps: []fleet.EnvStepResult{
			{
				Manager:    "ssh-bootstrap",
				Command:    "remote declarative env check",
				ExitCode:   code,
				Output:     strings.TrimSpace(stdout + "\n" + stderr),
				DurationMS: time.Since(start).Milliseconds(),
			},
		},
	}
	if envCtx.Err() != nil {
		return res, envCtx.Err()
	}
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() == 255 {
			return res, fmt.Errorf("ssh ensure env: %w", err)
		}
	}
	return res, nil
}

func (s *SSH) runSSH(ctx context.Context, target, script string, stdinData []byte) (string, string, int, error) {
	return s.runSSHStream(ctx, target, script, stdinData, nil, nil)
}

func (s *SSH) runSSHStream(ctx context.Context, target, script string, stdinData []byte, liveOut, liveErr io.Writer) (string, string, int, error) {
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=8",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"--",
		target,
		script,
	}
	cmd := exec.CommandContext(ctx, s.sshBin(), args...)
	if stdinData != nil {
		cmd.Stdin = bytes.NewReader(stdinData)
	}
	stdout := newCappedBuffer(maxCaptureBytes)
	stderr := newCappedBuffer(maxCaptureBytes)
	if liveOut != nil {
		cmd.Stdout = io.MultiWriter(stdout, liveOut)
	} else {
		cmd.Stdout = stdout
	}
	if liveErr != nil {
		cmd.Stderr = io.MultiWriter(stderr, liveErr)
	} else {
		cmd.Stderr = stderr
	}
	err := cmd.Run()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			code = 1
		}
	}
	return stdout.String(), stderr.String(), code, err
}

// quoteRemoteHomePath expands a leading "$HOME" while strictly single-quoting the remainder
// so no shell metacharacters (`, $(...), \, $, quotes) can execute.
func quoteRemoteHomePath(p string) string {
	if p == "$HOME" {
		return `"$HOME"`
	}
	if rest, ok := strings.CutPrefix(p, "$HOME/"); ok {
		return `"$HOME"/` + ShellQuote(rest)
	}
	return ShellQuote(p)
}
