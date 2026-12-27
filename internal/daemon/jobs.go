package daemon

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	stdsync "sync"
	"time"

	"github.com/kvanzuijlen/fleet/internal/fleet"
	"github.com/kvanzuijlen/fleet/internal/transport"
)

// ErrJobNotFound is returned when a requested job ID does not exist on the node.
var ErrJobNotFound = errors.New("job not found")

const (
	maxRetainedJobs    = 64
	maxJobLogBufBytes  = 4 * 1024 * 1024
	defaultJobWaitKill = 2 * time.Second
)

// syncCappedBuffer is a concurrency-safe byte buffer capped at limit bytes that tracks total bytes written.
type syncCappedBuffer struct {
	mu      stdsync.Mutex
	buf     bytes.Buffer
	limit   int
	written int
	capped  bool
}

func newSyncCappedBuffer(limit int) *syncCappedBuffer {
	return &syncCappedBuffer{limit: limit}
}

func (b *syncCappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.written += len(p)
	if b.limit <= 0 {
		return len(p), nil
	}
	rem := b.limit - b.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:rem])
			b.capped = true
		}
	} else {
		b.capped = true
	}
	return len(p), nil
}

func (b *syncCappedBuffer) Snapshot() (string, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf.String()
	if b.capped {
		s += "\n... [output truncated at buffer cap]"
	}
	return s, b.written
}

type managedJob struct {
	id          string
	nodeName    string
	command     string
	workspaceID string
	remoteCWD   string
	startedAt   time.Time

	cancel context.CancelFunc
	done   chan struct{}

	outBuf *syncCappedBuffer
	errBuf *syncCappedBuffer

	mu         stdsync.Mutex
	status     fleet.JobStatus
	exitCode   int
	errMsg     string
	finishedAt *time.Time
	durationMS int64
}

func (j *managedJob) snapshot(includeLogs bool, outOpts fleet.OutputOptions) fleet.JobInfo {
	j.mu.Lock()
	info := fleet.JobInfo{
		ID:          j.id,
		NodeName:    j.nodeName,
		Command:     j.command,
		WorkspaceID: j.workspaceID,
		RemoteCWD:   j.remoteCWD,
		Status:      j.status,
		ExitCode:    j.exitCode,
		Error:       j.errMsg,
		StartedAt:   j.startedAt,
		DurationMS:  j.durationMS,
	}
	if j.finishedAt != nil {
		t := *j.finishedAt
		info.FinishedAt = &t
	} else {
		info.DurationMS = time.Since(j.startedAt).Milliseconds()
	}
	j.mu.Unlock()

	rawOut, outBytes := j.outBuf.Snapshot()
	rawErr, errBytes := j.errBuf.Snapshot()
	info.StdoutBytes = outBytes
	info.StderrBytes = errBytes
	if includeLogs {
		info.Stdout = fleet.FormatOutput(rawOut, outOpts)
		info.Stderr = fleet.FormatOutput(rawErr, outOpts)
	}
	return info
}

// JobManager runs and tracks background commands on a fleet node so long-running operations
// can outlive HTTP/MCP request timeouts and be inspected or cancelled later.
type JobManager struct {
	nodeName string

	mu   stdsync.RWMutex
	jobs map[string]*managedJob
}

// NewJobManager constructs an empty JobManager for nodeName.
func NewJobManager(nodeName string) *JobManager {
	return &JobManager{
		nodeName: nodeName,
		jobs:     make(map[string]*managedJob),
	}
}

func newJobID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "job-" + hex.EncodeToString(b[:])
}

// Start launches req asynchronously in workDir and immediately returns its initial JobInfo.
func (m *JobManager) Start(req fleet.ExecRequest, workDir string) (fleet.JobInfo, error) {
	if req.Command == "" {
		return fleet.JobInfo{}, fmt.Errorf("command is required")
	}
	for k := range req.Env {
		if err := transport.ValidateEnvKey(k); err != nil {
			return fleet.JobInfo{}, err
		}
	}

	jobCtx, cancel := context.WithCancel(context.Background())
	job := &managedJob{
		id:          newJobID(),
		nodeName:    m.nodeName,
		command:     req.Command,
		workspaceID: req.WorkspaceID,
		remoteCWD:   req.RemoteCWD,
		startedAt:   time.Now().UTC(),
		cancel:      cancel,
		done:        make(chan struct{}),
		outBuf:      newSyncCappedBuffer(maxJobLogBufBytes),
		errBuf:      newSyncCappedBuffer(maxJobLogBufBytes),
		status:      fleet.JobRunning,
	}

	m.mu.Lock()
	m.jobs[job.id] = job
	m.pruneLocked()
	m.mu.Unlock()

	go func() {
		defer close(job.done)
		defer cancel()

		res, err := transport.ExecLocalStream(jobCtx, m.nodeName, workDir, req, job.outBuf, job.errBuf)
		finished := time.Now().UTC()

		job.mu.Lock()
		job.finishedAt = &finished
		job.durationMS = res.DurationMS
		job.exitCode = res.ExitCode
		switch {
		case job.status == fleet.JobCancelled || errors.Is(jobCtx.Err(), context.Canceled):
			job.status = fleet.JobCancelled
			if err != nil {
				job.errMsg = err.Error()
			}
		case err != nil:
			job.status = fleet.JobFailed
			job.errMsg = err.Error()
		case res.ExitCode != 0:
			job.status = fleet.JobFailed
		default:
			job.status = fleet.JobCompleted
		}
		job.mu.Unlock()
	}()

	return job.snapshot(false, fleet.OutputOptions{}), nil
}

// WaitOrDetach waits up to wait for job id to complete; if it is still running when wait elapses,
// it returns the live snapshot with Detached=true while the job continues in the background.
func (m *JobManager) WaitOrDetach(ctx context.Context, id string, wait time.Duration, outOpts fleet.OutputOptions) (fleet.JobInfo, bool, error) {
	m.mu.RLock()
	job, ok := m.jobs[id]
	m.mu.RUnlock()
	if !ok {
		return fleet.JobInfo{}, false, fmt.Errorf("job %q: %w", id, ErrJobNotFound)
	}

	if wait <= 0 {
		info := job.snapshot(true, outOpts)
		info.Detached = info.Status == fleet.JobRunning
		return info, info.Detached, nil
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-job.done:
		return job.snapshot(true, outOpts), false, nil
	case <-timer.C:
		info := job.snapshot(true, outOpts)
		info.Detached = info.Status == fleet.JobRunning
		return info, info.Detached, nil
	case <-ctx.Done():
		info := job.snapshot(true, outOpts)
		info.Detached = info.Status == fleet.JobRunning
		return info, info.Detached, ctx.Err()
	}
}

// Get returns a live snapshot of job id including formatted stdout/stderr.
func (m *JobManager) Get(id string, outOpts fleet.OutputOptions) (fleet.JobInfo, bool) {
	m.mu.RLock()
	job, ok := m.jobs[id]
	m.mu.RUnlock()
	if !ok {
		return fleet.JobInfo{}, false
	}
	return job.snapshot(true, outOpts), true
}

// List returns metadata snapshots for all tracked jobs, newest first.
func (m *JobManager) List() []fleet.JobInfo {
	m.mu.RLock()
	list := make([]fleet.JobInfo, 0, len(m.jobs))
	for _, j := range m.jobs {
		list = append(list, j.snapshot(false, fleet.OutputOptions{}))
	}
	m.mu.RUnlock()

	slices.SortFunc(list, func(a, b fleet.JobInfo) int {
		if c := b.StartedAt.Compare(a.StartedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return list
}

// Cancel terminates a running job's process group and returns its updated status.
func (m *JobManager) Cancel(id string) (fleet.JobInfo, error) {
	m.mu.RLock()
	job, ok := m.jobs[id]
	m.mu.RUnlock()
	if !ok {
		return fleet.JobInfo{}, fmt.Errorf("job %q: %w", id, ErrJobNotFound)
	}

	job.mu.Lock()
	wasRunning := job.status == fleet.JobRunning
	if wasRunning {
		job.status = fleet.JobCancelled
	}
	job.mu.Unlock()

	if wasRunning {
		job.cancel()
		timer := time.NewTimer(defaultJobWaitKill)
		defer timer.Stop()
		select {
		case <-job.done:
		case <-timer.C:
		}
	}
	return job.snapshot(true, fleet.OutputOptions{FoldProgress: true, TailLines: 40}), nil
}

// Close cancels all running jobs (called on daemon or server shutdown).
func (m *JobManager) Close() {
	m.mu.RLock()
	jobs := make([]*managedJob, 0, len(m.jobs))
	for _, j := range m.jobs {
		jobs = append(jobs, j)
	}
	m.mu.RUnlock()
	for _, j := range jobs {
		j.cancel()
	}
}

func (m *JobManager) pruneLocked() {
	if len(m.jobs) <= maxRetainedJobs {
		return
	}
	type finishedEntry struct {
		id  string
		fin time.Time
	}
	var finished []finishedEntry
	for id, j := range m.jobs {
		j.mu.Lock()
		if j.finishedAt != nil {
			finished = append(finished, finishedEntry{id: id, fin: *j.finishedAt})
		}
		j.mu.Unlock()
	}
	slices.SortFunc(finished, func(a, b finishedEntry) int {
		return a.fin.Compare(b.fin)
	})
	for _, f := range finished {
		if len(m.jobs) <= maxRetainedJobs {
			break
		}
		delete(m.jobs, f.id)
	}
}
