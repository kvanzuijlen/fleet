package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/kvanzuijlen/fleet/internal/env"
	"github.com/kvanzuijlen/fleet/internal/fleet"
	"github.com/kvanzuijlen/fleet/internal/probe"
	"github.com/kvanzuijlen/fleet/internal/sync"
)

// Local executes commands directly on the current host with zero network overhead.
type Local struct {
	WorkRoot string
	Tags     []string
}

// NewLocal constructs a Local transport.
func NewLocal(workRoot string, tags []string) *Local {
	return &Local{WorkRoot: workRoot, Tags: tags}
}

func (l *Local) Name() string { return "local" }

func (l *Local) Probe(ctx context.Context, node fleet.Node) (fleet.CapabilityManifest, error) {
	return probe.Local(ctx, node.Name, l.Tags, l.WorkRoot), nil
}

func (l *Local) Exec(ctx context.Context, node fleet.Node, req fleet.ExecRequest) (fleet.ExecResult, error) {
	dir, err := l.resolveDir(req.WorkspaceID, req.WorkDir, req.RemoteCWD)
	if err != nil {
		return fleet.ExecResult{}, err
	}
	return ExecLocal(ctx, node.Name, dir, req)
}

func (l *Local) ExecStream(ctx context.Context, node fleet.Node, req fleet.ExecRequest, stdout, stderr io.Writer) (fleet.ExecResult, error) {
	dir, err := l.resolveDir(req.WorkspaceID, req.WorkDir, req.RemoteCWD)
	if err != nil {
		return fleet.ExecResult{}, err
	}
	return ExecLocalStream(ctx, node.Name, dir, req, stdout, stderr)
}

func (l *Local) GetSyncManifest(_ context.Context, _ fleet.Node, workspaceID string) (fleet.SyncManifest, error) {
	return sync.Scan(l.workspaceDir(workspaceID), workspaceID, sync.Options{})
}

func (l *Local) PushArchive(_ context.Context, _ fleet.Node, workspaceID string, tarGz []byte, deletePaths []string) error {
	return sync.UnpackTarGz(l.workspaceDir(workspaceID), tarGz, deletePaths)
}

func (l *Local) PullArchive(_ context.Context, _ fleet.Node, workspaceID string, paths []string) ([]byte, error) {
	return sync.PackTarGz(l.workspaceDir(workspaceID), paths)
}

func (l *Local) EnsureEnv(ctx context.Context, node fleet.Node, workspaceID string) (fleet.EnvEnsureResult, error) {
	return env.Ensure(ctx, node.Name, workspaceID, l.workspaceDir(workspaceID))
}

func (l *Local) workspaceDir(workspaceID string) string {
	return filepath.Join(l.WorkRoot, workspaceID)
}

func (l *Local) resolveDir(workspaceID, workDir, remoteCWD string) (string, error) {
	if remoteCWD != "" {
		return ResolveExistingDir(remoteCWD)
	}
	if workDir != "" {
		return workDir, nil
	}
	if workspaceID != "" {
		return l.workspaceDir(workspaceID), nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return wd, nil
}

// ExecLocal runs a command locally in workDir and returns an ExecResult.
func ExecLocal(ctx context.Context, nodeName, workDir string, req fleet.ExecRequest) (fleet.ExecResult, error) {
	return ExecLocalStream(ctx, nodeName, workDir, req, nil, nil)
}

// ExecLocalStream runs a command locally in workDir, streaming stdout/stderr live while also capturing them.
func ExecLocalStream(ctx context.Context, nodeName, workDir string, req fleet.ExecRequest, liveOut, liveErr io.Writer) (fleet.ExecResult, error) {
	timeout := time.Duration(req.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var cmd *exec.Cmd
	if req.Shell || len(req.Args) == 0 {
		cmd = exec.CommandContext(runCtx, "sh", "-c", req.Command)
	} else {
		cmd = exec.CommandContext(runCtx, req.Command, req.Args...)
	}
	configureExecProcessGroup(cmd)
	cmd.WaitDelay = 5 * time.Second

	if workDir != "" {
		if err := os.MkdirAll(workDir, 0o750); err != nil {
			return fleet.ExecResult{}, fmt.Errorf("mkdir workdir: %w", err)
		}
		cmd.Dir = workDir
	}

	cmd.Env = os.Environ()
	for k, v := range req.Env {
		if err := ValidateEnvKey(k); err != nil {
			return fleet.ExecResult{}, err
		}
		cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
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

	start := time.Now()
	err := cmd.Run()
	dur := time.Since(start).Milliseconds()

	if runCtx.Err() != nil {
		return fleet.ExecResult{
			NodeName:   nodeName,
			ExitCode:   124,
			Stdout:     stdout.String(),
			Stderr:     stderr.String(),
			DurationMS: dur,
		}, fmt.Errorf("command interrupted: %w", runCtx.Err())
	}

	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			return fleet.ExecResult{
				NodeName:   nodeName,
				ExitCode:   1,
				Stdout:     stdout.String(),
				Stderr:     stderr.String(),
				DurationMS: dur,
			}, err
		}
	}

	return fleet.ExecResult{
		NodeName:   nodeName,
		ExitCode:   exitCode,
		Stdout:     stdout.String(),
		Stderr:     stderr.String(),
		DurationMS: dur,
	}, nil
}
