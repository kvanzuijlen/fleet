package transport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/kvanzuijlen/fleet/internal/fleet"
	"github.com/kvanzuijlen/fleet/internal/setupsync"
)

// LAN implements HTTP RPC communication with peer fleet daemons over LAN (or any reachable IP/host).
type LAN struct {
	name   string
	client *http.Client
}

// NewLAN constructs a LAN HTTP transport delegating to http.DefaultTransport (which sets dial,
// TLS handshake, and idle timeouts) while letting per-call contexts bound long exec/upload runs.
func NewLAN() *LAN {
	return &LAN{
		name:   "lan",
		client: &http.Client{},
	}
}

// SetHTTPClient overrides the underlying HTTP client (useful for custom TLS, proxies, or tests).
func (l *LAN) SetHTTPClient(c *http.Client) {
	if c != nil {
		l.client = c
	}
}

func (l *LAN) Name() string { return l.name }

func (l *LAN) Probe(ctx context.Context, node fleet.Node) (fleet.CapabilityManifest, error) {
	var manifest fleet.CapabilityManifest
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := l.doJSON(pctx, node, http.MethodGet, "/v1/manifest", nil, &manifest); err != nil {
		return fleet.CapabilityManifest{}, err
	}
	return manifest, nil
}

func (l *LAN) Exec(ctx context.Context, node fleet.Node, req fleet.ExecRequest) (fleet.ExecResult, error) {
	var res fleet.ExecResult
	if err := l.doJSON(ctx, node, http.MethodPost, "/v1/exec", req, &res); err != nil {
		return fleet.ExecResult{}, err
	}
	return res, nil
}

// ExecStream invokes POST /v1/exec/stream and writes stdout/stderr NDJSON chunks live as they arrive.
func (l *LAN) ExecStream(ctx context.Context, node fleet.Node, req fleet.ExecRequest, liveOut, liveErr io.Writer) (fleet.ExecResult, error) {
	base := normalizeBaseURL(node.Address)
	if base == "" {
		return fleet.ExecResult{}, fmt.Errorf("node %q has empty address", node.Name)
	}
	bodyBytes, err := json.Marshal(req)
	if err != nil {
		return fleet.ExecResult{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/exec/stream", bytes.NewReader(bodyBytes))
	if err != nil {
		return fleet.ExecResult{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/x-ndjson")
	if node.Token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+node.Token)
	}

	resp, err := l.client.Do(httpReq)
	if err != nil {
		return fleet.ExecResult{}, fmt.Errorf("POST %s/v1/exec/stream: %w", base, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fleet.ExecResult{}, fmt.Errorf("POST %s/v1/exec/stream returned %d: %s", base, resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	outBuf := newCappedBuffer(maxCaptureBytes)
	errBuf := newCappedBuffer(maxCaptureBytes)
	res := fleet.ExecResult{NodeName: node.Name}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev fleet.StreamEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "stdout":
			_, _ = outBuf.WriteString(ev.Data)
			if liveOut != nil {
				_, _ = io.WriteString(liveOut, ev.Data)
			}
		case "stderr":
			_, _ = errBuf.WriteString(ev.Data)
			if liveErr != nil {
				_, _ = io.WriteString(liveErr, ev.Data)
			}
		case "exit":
			res.ExitCode = ev.ExitCode
			res.DurationMS = ev.DurationMS
		case "error":
			if ev.Error != "" {
				res.Stdout = outBuf.String()
				res.Stderr = errBuf.String()
				res.ExitCode = 1
				return res, fmt.Errorf("remote exec stream error: %s", ev.Error)
			}
		}
	}
	res.Stdout = outBuf.String()
	res.Stderr = errBuf.String()
	if err := scanner.Err(); err != nil {
		return res, err
	}
	return res, nil
}

func (l *LAN) GetSyncManifest(ctx context.Context, node fleet.Node, workspaceID string) (fleet.SyncManifest, error) {
	var res fleet.SyncManifest
	reqPath := "/v1/sync/manifest?workspace_id=" + url.QueryEscape(workspaceID)
	if err := l.doJSON(ctx, node, http.MethodGet, reqPath, nil, &res); err != nil {
		return fleet.SyncManifest{}, err
	}
	return res, nil
}

// PushArchiveRequest is the wire format for pushing delta tar.gz archives to a peer.
type PushArchiveRequest struct {
	WorkspaceID string   `json:"workspace_id"`
	ArchiveB64  string   `json:"archive_b64,omitempty"`
	DeletePaths []string `json:"delete_paths,omitempty"`
}

func (l *LAN) PushArchive(ctx context.Context, node fleet.Node, workspaceID string, tarGz []byte, deletePaths []string) error {
	payload := PushArchiveRequest{
		WorkspaceID: workspaceID,
		DeletePaths: deletePaths,
	}
	if len(tarGz) > 0 {
		payload.ArchiveB64 = base64.StdEncoding.EncodeToString(tarGz)
	}
	return l.doJSON(ctx, node, http.MethodPost, "/v1/sync/push", payload, nil)
}

// PullArchiveRequest is the wire format for pulling modified files from a peer.
type PullArchiveRequest struct {
	WorkspaceID string   `json:"workspace_id"`
	Paths       []string `json:"paths"`
}

// PullArchiveResponse contains a base64-encoded tar.gz archive of the requested paths.
type PullArchiveResponse struct {
	ArchiveB64 string `json:"archive_b64"`
}

func (l *LAN) PullArchive(ctx context.Context, node fleet.Node, workspaceID string, paths []string) ([]byte, error) {
	var resp PullArchiveResponse
	req := PullArchiveRequest{
		WorkspaceID: workspaceID,
		Paths:       paths,
	}
	if err := l.doJSON(ctx, node, http.MethodPost, "/v1/sync/pull", req, &resp); err != nil {
		return nil, err
	}
	if resp.ArchiveB64 == "" {
		return nil, nil
	}
	return base64.StdEncoding.DecodeString(resp.ArchiveB64)
}

// EnsureEnvRequest is the wire format for asking a peer to ensure its project environment.
type EnsureEnvRequest struct {
	WorkspaceID string `json:"workspace_id"`
}

func (l *LAN) EnsureEnv(ctx context.Context, node fleet.Node, workspaceID string) (fleet.EnvEnsureResult, error) {
	var res fleet.EnvEnsureResult
	if err := l.doJSON(ctx, node, http.MethodPost, "/v1/env/ensure", EnsureEnvRequest{WorkspaceID: workspaceID}, &res); err != nil {
		return fleet.EnvEnsureResult{}, err
	}
	return res, nil
}

// TSNetStatus queries GET /v1/tsnet/status on a remote daemon to read its embedded Tailscale auth URL / IP.
func (l *LAN) TSNetStatus(ctx context.Context, node fleet.Node) (fleet.TSNetStatus, error) {
	var res fleet.TSNetStatus
	pctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if err := l.doJSON(pctx, node, http.MethodGet, "/v1/tsnet/status", nil, &res); err != nil {
		return fleet.TSNetStatus{}, err
	}
	return res, nil
}

// IrohStatus queries GET /v1/iroh/status on a remote daemon to read its live Iroh P2P node ticket.
func (l *LAN) IrohStatus(ctx context.Context, node fleet.Node) (fleet.IrohStatus, error) {
	var res fleet.IrohStatus
	pctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if err := l.doJSON(pctx, node, http.MethodGet, "/v1/iroh/status", nil, &res); err != nil {
		return fleet.IrohStatus{}, err
	}
	return res, nil
}

// Upgrade uploads a new fleet binary over the authenticated fleet transport and triggers a graceful self-restart.
func (l *LAN) Upgrade(ctx context.Context, node fleet.Node, binBytes []byte, sha256Hex string) (fleet.UpgradeResult, error) {
	return l.UpgradeWithProgress(ctx, node, binBytes, sha256Hex, nil)
}

// UpgradeWithProgress compresses the binary with zstd, retries transient network resets with
// jittered backoff, and optionally writes live upload progress.
func (l *LAN) UpgradeWithProgress(ctx context.Context, node fleet.Node, binBytes []byte, sha256Hex string, progress io.Writer) (fleet.UpgradeResult, error) {
	base := normalizeBaseURL(node.Address)
	if base == "" {
		return fleet.UpgradeResult{}, fmt.Errorf("node %q has empty address", node.Name)
	}

	var zstdBuf bytes.Buffer
	zw, zwErr := zstd.NewWriter(&zstdBuf, zstd.WithEncoderLevel(zstd.SpeedBetterCompression))
	var writeErr, closeErr error
	if zwErr == nil {
		_, writeErr = zw.Write(binBytes)
		closeErr = zw.Close()
	}
	useZstd := zwErr == nil && writeErr == nil && closeErr == nil && zstdBuf.Len() < len(binBytes)
	zstdBytes := zstdBuf.Bytes()

	const maxAttempts = 3
	backoffs := []time.Duration{1 * time.Second, 3 * time.Second}
	var lastErr error

	for attempt := 0; attempt < maxAttempts; attempt++ {
		payload := binBytes
		if useZstd {
			payload = zstdBytes
		}

		var bodyReader io.Reader = bytes.NewReader(payload)
		var pr *progressReader
		if progress != nil {
			label := "raw"
			if useZstd {
				label = fmt.Sprintf("zstd, %.1f MiB uncompressed", float64(len(binBytes))/(1024*1024))
			}
			pr = newProgressReader(bytes.NewReader(payload), int64(len(payload)), label, progress)
			bodyReader = pr
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/upgrade", bodyReader)
		if err != nil {
			return fleet.UpgradeResult{}, err
		}
		req.ContentLength = int64(len(payload))
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-Fleet-SHA256", sha256Hex)
		req.Header.Set("X-Fleet-Uncompressed-Size", strconv.Itoa(len(binBytes)))
		if useZstd {
			req.Header.Set("Content-Encoding", "zstd")
		}
		if node.Token != "" {
			req.Header.Set("Authorization", "Bearer "+node.Token)
		}

		resp, err := l.client.Do(req)
		if pr != nil {
			pr.Finish()
		}
		if err != nil {
			lastErr = fmt.Errorf("POST %s/v1/upgrade: %w", base, err)
			if ctx.Err() != nil || attempt == maxAttempts-1 || !isRetryableUpgradeErr(err) {
				return fleet.UpgradeResult{}, lastErr
			}
			delay := jitteredBackoff(backoffs[min(attempt, len(backoffs)-1)])
			if progress != nil {
				_, _ = fmt.Fprintf(progress, "[upgrade] transient error (%v); retrying (%d/%d) in %s...\n",
					err, attempt+2, maxAttempts, delay.Round(100*time.Millisecond))
			}
			if err := sleepWithContext(ctx, delay); err != nil {
				return fleet.UpgradeResult{}, err
			}
			continue
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			if ctx.Err() != nil || attempt >= maxAttempts-1 {
				return fleet.UpgradeResult{}, readErr
			}
			if err := sleepWithContext(ctx, jitteredBackoff(backoffs[min(attempt, len(backoffs)-1)])); err != nil {
				return fleet.UpgradeResult{}, err
			}
			continue
		}

		bodyMsg := strings.TrimSpace(string(body))

		if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout {
			lastErr = fmt.Errorf("POST %s/v1/upgrade returned %d: %s", base, resp.StatusCode, bodyMsg)
			if attempt < maxAttempts-1 {
				if progress != nil {
					_, _ = fmt.Fprintf(progress, "[upgrade] temporary HTTP %d; retrying (%d/%d)...\n", resp.StatusCode, attempt+2, maxAttempts)
				}
				if err := sleepWithContext(ctx, jitteredBackoff(backoffs[min(attempt, len(backoffs)-1)])); err != nil {
					return fleet.UpgradeResult{}, err
				}
				continue
			}
			return fleet.UpgradeResult{}, lastErr
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fleet.UpgradeResult{}, fmt.Errorf("POST %s/v1/upgrade returned %d: %s", base, resp.StatusCode, bodyMsg)
		}

		var res fleet.UpgradeResult
		if err := json.Unmarshal(body, &res); err != nil {
			return fleet.UpgradeResult{}, fmt.Errorf("decode upgrade response: %w", err)
		}
		return res, nil
	}
	return fleet.UpgradeResult{}, lastErr
}

func jitteredBackoff(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	jitter := time.Duration(rand.Int64N(int64(base / 2))) //nolint:gosec // G404: non-cryptographic retry backoff jitter
	return base + jitter
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func isRetryableUpgradeErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return false
}

type progressReader struct {
	r         io.Reader
	total     int64
	read      int64
	label     string
	out       io.Writer
	startedAt time.Time
	lastPrint time.Time
	printed   bool
}

func newProgressReader(r io.Reader, total int64, label string, out io.Writer) *progressReader {
	now := time.Now()
	return &progressReader{
		r:         r,
		total:     total,
		label:     label,
		out:       out,
		startedAt: now,
		lastPrint: now,
	}
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.read += int64(n)
		now := time.Now()
		if p.total > 0 && (now.Sub(p.lastPrint) >= 350*time.Millisecond || p.read >= p.total) {
			p.lastPrint = now
			elapsed := now.Sub(p.startedAt).Seconds()
			speed := 0.0
			if elapsed > 0.05 {
				speed = (float64(p.read) / (1024 * 1024)) / elapsed
			}
			pct := float64(p.read) * 100 / float64(p.total)
			fmt.Fprintf(p.out, "\r[upgrade] Uploading %.1f / %.1f MiB (%.0f%%, %.2f MiB/s; %s)   ",
				float64(p.read)/(1024*1024), float64(p.total)/(1024*1024), pct, speed, p.label)
			p.printed = true
		}
	}
	return n, err
}

func (p *progressReader) Finish() {
	if p.printed {
		_, _ = fmt.Fprintln(p.out)
		p.printed = false
	}
}

// UpgradePull instructs a remote daemon to download and verify a GitHub release directly via POST /v1/upgrade/pull.
func (l *LAN) UpgradePull(ctx context.Context, node fleet.Node, req fleet.UpgradePullRequest) (fleet.UpgradeResult, error) {
	var res fleet.UpgradeResult
	if err := l.doJSON(ctx, node, http.MethodPost, "/v1/upgrade/pull", req, &res); err != nil {
		return fleet.UpgradeResult{}, err
	}
	return res, nil
}

// ExportSetupMCP fetches normalized MCP server definitions from a remote daemon via GET /v1/setup/mcp.
func (l *LAN) ExportSetupMCP(ctx context.Context, node fleet.Node, clients []string, opts setupsync.ExportOptions) (setupsync.HostMCPExport, error) {
	q := url.Values{}
	if len(clients) > 0 {
		q.Set("clients", strings.Join(clients, ","))
	}
	q.Set("http", strconv.FormatBool(opts.IncludeHTTP))
	q.Set("stdio", strconv.FormatBool(opts.IncludeStdio))
	q.Set("secrets", strconv.FormatBool(opts.IncludeSecrets))
	var res setupsync.HostMCPExport
	if err := l.doJSON(ctx, node, http.MethodGet, "/v1/setup/mcp?"+q.Encode(), nil, &res); err != nil {
		return setupsync.HostMCPExport{}, err
	}
	return res, nil
}

// MergeSetupMCP pushes normalized MCP server definitions to a remote daemon via POST /v1/setup/mcp/merge.
func (l *LAN) MergeSetupMCP(ctx context.Context, node fleet.Node, req setupsync.MergeMCPRequest) (setupsync.MergeMCPResponse, error) {
	var res setupsync.MergeMCPResponse
	if err := l.doJSON(ctx, node, http.MethodPost, "/v1/setup/mcp/merge", req, &res); err != nil {
		return setupsync.MergeMCPResponse{}, err
	}
	return res, nil
}

// ExportSetupProfiles fetches portable fleet profiles from a remote daemon via GET /v1/setup/profiles.
func (l *LAN) ExportSetupProfiles(ctx context.Context, node fleet.Node, includeSecrets bool) (setupsync.HostProfilesExport, error) {
	q := url.Values{}
	q.Set("secrets", strconv.FormatBool(includeSecrets))
	var res setupsync.HostProfilesExport
	if err := l.doJSON(ctx, node, http.MethodGet, "/v1/setup/profiles?"+q.Encode(), nil, &res); err != nil {
		return setupsync.HostProfilesExport{}, err
	}
	return res, nil
}

// MergeSetupProfiles pushes merged fleet profiles to a remote daemon's profiles.json via POST /v1/setup/profiles/merge.
func (l *LAN) MergeSetupProfiles(ctx context.Context, node fleet.Node, req setupsync.MergeProfilesRequest) (setupsync.ProfileMergeReport, error) {
	var res setupsync.ProfileMergeReport
	if err := l.doJSON(ctx, node, http.MethodPost, "/v1/setup/profiles/merge", req, &res); err != nil {
		return setupsync.ProfileMergeReport{}, err
	}
	return res, nil
}

// ExportSetupPeers fetches token-free fleet peers from a remote daemon via GET /v1/setup/peers.
func (l *LAN) ExportSetupPeers(ctx context.Context, node fleet.Node) (setupsync.HostPeersExport, error) {
	var res setupsync.HostPeersExport
	if err := l.doJSON(ctx, node, http.MethodGet, "/v1/setup/peers", nil, &res); err != nil {
		return setupsync.HostPeersExport{}, err
	}
	return res, nil
}

// MergeSetupPeers pushes merged fleet peers to a remote daemon's peers.json via POST /v1/setup/peers/merge.
func (l *LAN) MergeSetupPeers(ctx context.Context, node fleet.Node, req setupsync.MergePeersRequest) (setupsync.PeerMergeReport, error) {
	var res setupsync.PeerMergeReport
	if err := l.doJSON(ctx, node, http.MethodPost, "/v1/setup/peers/merge", req, &res); err != nil {
		return setupsync.PeerMergeReport{}, err
	}
	return res, nil
}

// StartJob starts an async (or wait-then-detach) job on a remote daemon via POST /v1/jobs.
func (l *LAN) StartJob(ctx context.Context, node fleet.Node, req fleet.JobStartRequest) (fleet.JobInfo, error) {
	var res fleet.JobInfo
	if err := l.doJSON(ctx, node, http.MethodPost, "/v1/jobs", req, &res); err != nil {
		return fleet.JobInfo{}, err
	}
	return res, nil
}

// GetJob retrieves a live snapshot and formatted logs for jobID from a remote daemon via GET /v1/jobs/{id}.
func (l *LAN) GetJob(ctx context.Context, node fleet.Node, jobID string, outOpts fleet.OutputOptions) (fleet.JobInfo, error) {
	reqPath := "/v1/jobs/" + url.PathEscape(jobID)
	if enc := encodeJobOutputQuery(outOpts, -1); enc != "" {
		reqPath += "?" + enc
	}
	var res fleet.JobInfo
	if err := l.doJSON(ctx, node, http.MethodGet, reqPath, nil, &res); err != nil {
		return fleet.JobInfo{}, err
	}
	return res, nil
}

// WaitJob blocks on a remote daemon via GET /v1/jobs/{id}/wait until jobID finishes or waitSec elapses.
func (l *LAN) WaitJob(ctx context.Context, node fleet.Node, jobID string, waitSec int, outOpts fleet.OutputOptions) (fleet.JobInfo, error) {
	if waitSec < 0 {
		waitSec = 60
	}
	reqPath := "/v1/jobs/" + url.PathEscape(jobID) + "/wait?" + encodeJobOutputQuery(outOpts, waitSec)
	var res fleet.JobInfo
	if err := l.doJSON(ctx, node, http.MethodGet, reqPath, nil, &res); err != nil {
		return fleet.JobInfo{}, err
	}
	return res, nil
}

func encodeJobOutputQuery(outOpts fleet.OutputOptions, waitSec int) string {
	q := url.Values{}
	if waitSec >= 0 {
		q.Set("wait_sec", strconv.Itoa(waitSec))
	}
	if outOpts.FoldProgress {
		q.Set("fold_output", "true")
	}
	if outOpts.TailLines > 0 {
		q.Set("tail", strconv.Itoa(outOpts.TailLines))
	}
	if outOpts.MaxBytes > 0 {
		q.Set("max_bytes", strconv.Itoa(outOpts.MaxBytes))
	}
	return q.Encode()
}

// ListJobs lists all tracked jobs on a remote daemon via GET /v1/jobs.
func (l *LAN) ListJobs(ctx context.Context, node fleet.Node) ([]fleet.JobInfo, error) {
	var res []fleet.JobInfo
	if err := l.doJSON(ctx, node, http.MethodGet, "/v1/jobs", nil, &res); err != nil {
		return nil, err
	}
	return res, nil
}

// CancelJob terminates a running background job on a remote daemon via DELETE /v1/jobs/{id}.
func (l *LAN) CancelJob(ctx context.Context, node fleet.Node, jobID string) (fleet.JobInfo, error) {
	var res fleet.JobInfo
	if err := l.doJSON(ctx, node, http.MethodDelete, "/v1/jobs/"+url.PathEscape(jobID), nil, &res); err != nil {
		return fleet.JobInfo{}, err
	}
	return res, nil
}

func normalizeBaseURL(addr string) string {
	base := strings.TrimRight(strings.TrimSpace(addr), "/")
	if base == "" {
		return ""
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "http://" + base
	}
	return base
}

func (l *LAN) doJSON(ctx context.Context, node fleet.Node, method, reqPath string, in, out any) error {
	base := normalizeBaseURL(node.Address)
	if base == "" {
		return fmt.Errorf("node %q has empty address", node.Name)
	}

	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, base+reqPath, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if node.Token != "" {
		req.Header.Set("Authorization", "Bearer "+node.Token)
	}

	resp, err := l.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s%s: %w", method, base, reqPath, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s%s returned %d: %s", method, base, reqPath, resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	if out != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return fmt.Errorf("decode response from %s: %w", node.Name, err)
		}
	}
	return nil
}

// LANBeacon is the UDP payload broadcast on the local subnet for zero-config LAN discovery.
type LANBeacon struct {
	NodeName string `json:"node_name"`
	Address  string `json:"address"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
}

// DiscoverLAN listens briefly on UDP lanPort for fleet daemon beacons.
func DiscoverLAN(ctx context.Context, lanPort int, listenFor time.Duration) ([]LANBeacon, error) {
	if lanPort <= 0 {
		lanPort = 7421
	}
	addr := &net.UDPAddr{IP: net.IPv4zero, Port: lanPort}
	conn, err := net.ListenUDP("udp4", addr)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()

	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()

	deadline := time.Now().Add(listenFor)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetReadDeadline(deadline)

	seen := make(map[string]LANBeacon)
	buf := make([]byte, 4096)
	for {
		n, remote, err := conn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		var b LANBeacon
		if err := json.Unmarshal(buf[:n], &b); err != nil || b.NodeName == "" {
			continue
		}
		if b.Address == "" && remote != nil {
			b.Address = fmt.Sprintf("http://%s:7420", remote.IP.String())
		}
		seen[b.NodeName] = b
	}

	return slices.Collect(maps.Values(seen)), nil
}
