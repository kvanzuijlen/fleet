package daemon

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	stdsync "sync"
	"time"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/env"
	"github.com/kvanzuijlen/fleet/internal/fleet"
	"github.com/kvanzuijlen/fleet/internal/router"
	"github.com/kvanzuijlen/fleet/internal/setupsync"
	"github.com/kvanzuijlen/fleet/internal/sync"
	"github.com/kvanzuijlen/fleet/internal/transcripts"
	"github.com/kvanzuijlen/fleet/internal/transport"
)

// Orchestrator ties together fleet discovery, hybrid routing, workspace sync,
// declarative environment materialization, and remote/local command execution.
type Orchestrator struct {
	Cfg            *config.Config
	Registry       *fleet.Registry
	Transports     *transport.Manager
	Router         *router.HybridRouter
	LocalJobs      *JobManager
	ownsTransports bool
}

// NewTransportManager registers all built-in transports for cfg. Callers owning the returned
// Manager should call Close() on shutdown to terminate embedded tsnet and Iroh tunnels.
func NewTransportManager(cfg *config.Config) *transport.Manager {
	tm := transport.NewManager()
	tm.Register(transport.NewLocal(cfg.Daemon.WorkRoot, cfg.Tags))
	tm.Register(transport.NewLAN())
	tm.Register(transport.NewSSH())
	tm.Register(transport.NewTailscale())
	tm.Register(transport.NewTSNet(cfg.Daemon.TSNet, cfg.NodeName))
	tm.Register(transport.NewIroh())
	return tm
}

// NewOrchestrator constructs an Orchestrator with all fleet transports registered.
// Call Close() when done to clean up stateful transports (embedded tsnet / Iroh).
func NewOrchestrator(cfg *config.Config, routerOpts router.Options) *Orchestrator {
	o := NewOrchestratorWithManager(cfg, NewTransportManager(cfg), routerOpts)
	o.ownsTransports = true
	return o
}

// NewOrchestratorWithManager constructs an Orchestrator sharing an externally owned transport Manager.
func NewOrchestratorWithManager(cfg *config.Config, tm *transport.Manager, routerOpts router.Options) *Orchestrator {
	if tm == nil {
		tm = NewTransportManager(cfg)
	}
	return &Orchestrator{
		Cfg:        cfg,
		Registry:   fleet.NewRegistry(),
		Transports: tm,
		Router:     router.New(cfg.Router, routerOpts),
	}
}

// Close shuts down stateful transports owned by this Orchestrator.
func (o *Orchestrator) Close() error {
	if o.ownsTransports && o.Transports != nil {
		return o.Transports.Close()
	}
	return nil
}

// RefreshOptions overrides per-peer probe budgets for RefreshWithOptions.
// Zero values fall back to the default CLI/daemon timeouts.
type RefreshOptions struct {
	PrimaryTimeout  time.Duration
	FallbackTimeout time.Duration
	SkipTSNetRetry  bool
}

// Refresh probes the local node (unless excluded by deny_hosts) and all configured peers concurrently.
func (o *Orchestrator) Refresh(ctx context.Context) []fleet.Node {
	return o.RefreshWithOptions(ctx, RefreshOptions{})
}

// RefreshWithOptions probes the local node and all configured peers concurrently using custom probe budgets.
func (o *Orchestrator) RefreshWithOptions(ctx context.Context, opts RefreshOptions) []fleet.Node {
	var wg stdsync.WaitGroup

	if !o.Cfg.LocalDenied {
		wg.Add(1)
		go func() {
			defer wg.Done()
			localTr, _ := o.Transports.Get("local")
			node := fleet.Node{
				Name:      o.Cfg.NodeName,
				Transport: "local",
				Local:     true,
				Online:    true,
				LastSeen:  time.Now().UTC(),
			}
			if localTr != nil {
				if m, err := localTr.Probe(ctx, node); err == nil {
					m.Tags = append([]string(nil), o.Cfg.Tags...)
					if o.Cfg.Daemon.WorkRoot != "" {
						m.WorkRoot = o.Cfg.Daemon.WorkRoot
					}
					node.Manifest = m
				}
			}
			o.Registry.Upsert(node)
		}()
	}

	for _, peer := range o.Cfg.Peers {
		wg.Add(1)
		go func(peer config.PeerConfig) {
			defer wg.Done()
			tok := peer.Token
			if tok == "" {
				tok = o.Cfg.Daemon.Token
			}
			node := fleet.Node{
				Name:              peer.Name,
				Transport:         peer.Transport,
				Address:           peer.Address,
				FallbackTransport: peer.FallbackTransport,
				FallbackAddress:   peer.FallbackAddress,
				Token:             tok,
				Manifest: fleet.CapabilityManifest{
					Name:     peer.Name,
					OS:       peer.OSHint,
					Arch:     peer.ArchHint,
					Tags:     append([]string(nil), peer.Tags...),
					WorkRoot: peer.WorkRoot,
				},
			}

			probeAttempt := func(trName, addr string, timeout time.Duration) (fleet.CapabilityManifest, bool) {
				tr, err := o.Transports.Get(trName)
				if err != nil {
					return fleet.CapabilityManifest{}, false
				}
				cand := node
				cand.Transport = trName
				cand.Address = addr
				pctx, cancel := context.WithTimeout(ctx, timeout)
				defer cancel()
				m, err := tr.Probe(pctx, cand)
				if err != nil {
					return fleet.CapabilityManifest{}, false
				}
				return m, true
			}

			markOnline := func(trName, addr string, m fleet.CapabilityManifest) {
				m.Name = peer.Name
				m.Tags = mergeUnique(m.Tags, peer.Tags)
				if peer.WorkRoot != "" {
					m.WorkRoot = peer.WorkRoot
				}
				node.Transport = trName
				node.Address = addr
				node.Manifest = m
				node.Online = true
				node.LastSeen = time.Now().UTC()
			}

			primaryTimeout := 5 * time.Second
			if peer.FallbackTransport != "" && peer.FallbackAddress != "" && peer.Transport == "lan" {
				primaryTimeout = 1500 * time.Millisecond
			}
			if opts.PrimaryTimeout > 0 {
				primaryTimeout = opts.PrimaryTimeout
			}
			fallbackTimeout := 20 * time.Second
			if opts.FallbackTimeout > 0 {
				fallbackTimeout = opts.FallbackTimeout
			}
			if m, ok := probeAttempt(peer.Transport, peer.Address, primaryTimeout); ok {
				markOnline(peer.Transport, peer.Address, m)
			} else if peer.FallbackTransport != "" && peer.FallbackAddress != "" {
				m, ok := probeAttempt(peer.FallbackTransport, peer.FallbackAddress, fallbackTimeout)
				if !ok && !opts.SkipTSNetRetry && peer.FallbackTransport == "tsnet" && ctx.Err() == nil {
					select {
					case <-ctx.Done():
					case <-time.After(1500 * time.Millisecond):
						m, ok = probeAttempt(peer.FallbackTransport, peer.FallbackAddress, 15*time.Second)
					}
				}
				if ok {
					markOnline(peer.FallbackTransport, peer.FallbackAddress, m)
				}
			}
			o.Registry.Upsert(node)
		}(peer)
	}

	wg.Wait()
	return o.Registry.List()
}

// StartPortForwarder starts local loopback TCP forwarders to node, resolving custom endpoints
// and dialers for transports like embedded tsnet and Iroh P2P.
func (o *Orchestrator) StartPortForwarder(ctx context.Context, node fleet.Node, mappings []transport.PortMapping) (func(), error) {
	if len(mappings) == 0 || node.Local {
		return func() {}, nil
	}
	tr, err := o.Transports.Get(node.Transport)
	if err != nil {
		return nil, err
	}
	targetNode := node
	var customDial func(ctx context.Context, network, addr string) (net.Conn, error)
	if ft, ok := tr.(transport.ForwardingTransport); ok {
		resolved, dialFn, err := ft.TunnelEndpoint(ctx, node)
		if err != nil {
			return nil, err
		}
		targetNode = resolved
		customDial = dialFn
	} else if dt, ok := tr.(transport.DialerTransport); ok {
		customDial = dt.DialContext
	}
	return transport.StartPortForwarderWithDialer(ctx, targetNode, mappings, customDial)
}

// RunOptions configures a routed execution call.
type RunOptions struct {
	Task                  string
	Command               string
	Context               string // extra profile/workspace routing context
	Args                  []string
	Shell                 bool
	WorkspaceDir          string
	RemoteCWD             string // explicit directory on target host (implies NoSync)
	PreferredHost         string
	NoSync                bool
	NoEnv                 bool
	NoPull                bool
	Env                   map[string]string
	EnvFile               string // optional local .env path forwarded ephemerally in memory
	TimeoutSec            int
	Async                 bool // start background job and return immediately with job_id
	DetachAfterSec        int  // wait up to N seconds before auto-detaching into a background job
	FoldOutput            bool // collapse \r overwrites and repeated progress lines
	TailLines             int  // if > 0, keep only the last N lines of stdout/stderr
	MaxOutputBytes        int  // if > 0, cap returned stdout/stderr to the last N bytes
	AllowClientDelegation bool
	Stdout                io.Writer // optional live stdout stream
	Stderr                io.Writer // optional live stderr stream
	Ports                 []transport.PortMapping
}

// RunResult is the complete outcome of a routed fleet command.
type RunResult struct {
	Decision    router.Decision        `json:"decision"`
	WorkspaceID string                 `json:"workspace_id,omitempty"`
	RemoteCWD   string                 `json:"remote_cwd,omitempty"`
	PushedFiles []string               `json:"pushed_files,omitempty"`
	PulledFiles []string               `json:"pulled_files,omitempty"`
	EnvResult   *fleet.EnvEnsureResult `json:"env_result,omitempty"`
	ExecResult  *fleet.ExecResult      `json:"exec_result,omitempty"`
	Job         *fleet.JobInfo         `json:"job,omitempty"`
}

// FanOutResult captures the per-host outcome of a multi-host RunFanOut call.
type FanOutResult struct {
	NodeName string     `json:"node_name"`
	Result   *RunResult `json:"result,omitempty"`
	Error    string     `json:"error,omitempty"`
}

func resolveWorkspaceDir(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}
		dir = wd
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolve absolute workspace path %q: %w", dir, err)
	}
	return abs, nil
}

// RoutePreview runs the hybrid router without syncing or executing anything.
func (o *Orchestrator) RoutePreview(ctx context.Context, opts RunOptions) (router.Decision, error) {
	if len(o.Registry.List()) == 0 {
		o.Refresh(ctx)
	}
	wsDir, err := resolveWorkspaceDir(opts.WorkspaceDir)
	if err != nil {
		return router.Decision{}, err
	}
	projectFiles := env.DetectProjectFiles(wsDir)
	nodes := o.Registry.List()
	pref := strings.TrimSpace(opts.PreferredHost)
	if pref == "" || strings.EqualFold(pref, "auto") {
		var workers []fleet.Node
		for _, n := range nodes {
			if !n.Manifest.IsHub() {
				workers = append(workers, n)
			}
		}
		if len(workers) > 0 {
			nodes = workers
		}
	}
	return o.Router.Route(ctx, router.Request{
		Task:                  opts.Task,
		Command:               opts.Command,
		Context:               opts.Context,
		WorkspaceDir:          wsDir,
		ProjectFiles:          projectFiles,
		PreferredHost:         opts.PreferredHost,
		Nodes:                 nodes,
		AllowClientDelegation: opts.AllowClientDelegation,
	})
}

// Run routes a command, syncs the workspace, ensures dependencies, runs the command, and pulls back changes.
func (o *Orchestrator) Run(ctx context.Context, opts RunOptions) (RunResult, error) {
	if len(o.Registry.List()) == 0 {
		o.Refresh(ctx)
	}
	remoteCWD := strings.TrimSpace(opts.RemoteCWD)
	effectiveNoSync := opts.NoSync || remoteCWD != ""

	wsDir := ""
	wsID := ""
	if !effectiveNoSync || strings.TrimSpace(opts.WorkspaceDir) != "" {
		var err error
		wsDir, err = resolveWorkspaceDir(opts.WorkspaceDir)
		if err != nil {
			return RunResult{}, err
		}
		opts.WorkspaceDir = wsDir
		if !effectiveNoSync {
			wsID = sync.WorkspaceID(wsDir)
		}
	}

	dec, err := o.RoutePreview(ctx, opts)
	if err != nil {
		return RunResult{}, err
	}
	if effectiveNoSync {
		dec.NeedsSync = false
	}
	if opts.NoEnv {
		dec.NeedsEnv = false
	}

	result := RunResult{
		Decision:    dec,
		WorkspaceID: wsID,
		RemoteCWD:   remoteCWD,
	}

	if dec.NeedsHostSelection {
		return result, nil
	}

	node, ok := o.Registry.Get(dec.TargetNode)
	if !ok {
		return result, fmt.Errorf("routed target node %q not found in registry", dec.TargetNode)
	}
	if node.Local {
		result.Decision.NeedsSync = false
		result.Decision.NeedsEnv = false
	}
	tr, err := o.Transports.Get(node.Transport)
	if err != nil {
		return result, err
	}

	syncOpts := sync.Options{
		ExtraIgnores:     o.Cfg.Sync.ExtraIgnores,
		MaxFileSizeBytes: o.Cfg.Sync.MaxFileSizeMB * 1024 * 1024,
	}

	var preManifest fleet.SyncManifest
	doSync := !node.Local && !effectiveNoSync && dec.NeedsSync
	if doSync {
		pushed, localM, err := o.PushWorkspace(ctx, node, wsDir, wsID, syncOpts)
		if err != nil {
			return result, fmt.Errorf("sync push to %s: %w", node.Name, err)
		}
		result.PushedFiles = pushed
		preManifest = localM
	}

	doEnv := !node.Local && !opts.NoEnv && !effectiveNoSync && o.Cfg.Sync.AutoEnvEnsure && dec.NeedsEnv
	if doEnv {
		envRes, err := tr.EnsureEnv(ctx, node, wsID)
		if err != nil {
			return result, fmt.Errorf("ensure env on %s: %w", node.Name, err)
		}
		result.EnvResult = &envRes
	}

	cmdStr := stripAtHostPrefix(opts.Command, node.Name)
	dotEnvVars := make(map[string]string)
	envFile := opts.EnvFile
	if envFile == "" && wsDir != "" && o.Cfg.Sync.ForwardDotEnv {
		cand := filepath.Join(wsDir, ".env")
		if _, statErr := os.Stat(cand); statErr == nil {
			envFile = cand
		}
	}
	if envFile != "" {
		parsed, pErr := env.ParseDotEnv(envFile)
		if pErr != nil {
			return result, fmt.Errorf("read env file %s: %w", envFile, pErr)
		}
		dotEnvVars = parsed
	}
	fwdEnv := collectForwardedEnv(o.Cfg.Sync.ForwardEnv, dotEnvVars, opts.Env)

	execReq := fleet.ExecRequest{
		WorkspaceID: wsID,
		RemoteCWD:   remoteCWD,
		Command:     cmdStr,
		Args:        opts.Args,
		Shell:       opts.Shell || len(opts.Args) == 0,
		Env:         fwdEnv,
		TimeoutSec:  opts.TimeoutSec,
	}
	if node.Local && remoteCWD == "" {
		if wsDir == "" {
			wsDir, _ = resolveWorkspaceDir("")
		}
		execReq.WorkDir = wsDir
	}

	outOpts := fleet.OutputOptions{
		FoldProgress: opts.FoldOutput,
		TailLines:    opts.TailLines,
		MaxBytes:     opts.MaxOutputBytes,
	}

	// Support asynchronous or auto-detaching background execution when requested and supported.
	wantJob := opts.Async || (opts.DetachAfterSec > 0 && opts.Stdout == nil && opts.Stderr == nil && len(opts.Ports) == 0)
	if wantJob {
		waitSec := opts.DetachAfterSec
		if opts.Async {
			waitSec = 0
		}
		jobInfo, handled, jErr := o.tryStartJob(ctx, node, tr, fleet.JobStartRequest{
			ExecRequest:    execReq,
			WaitSec:        waitSec,
			FoldOutput:     opts.FoldOutput,
			TailLines:      opts.TailLines,
			MaxOutputBytes: opts.MaxOutputBytes,
		})
		if jErr != nil {
			return result, fmt.Errorf("start job on %s: %w", node.Name, jErr)
		}
		if handled {
			if jobInfo.Status == fleet.JobRunning || opts.Async {
				result.Job = &jobInfo
				return result, nil
			}
			// Job finished within the wait window — return a standard ExecResult (and pull back if synced).
			result.ExecResult = &fleet.ExecResult{
				NodeName:   node.Name,
				ExitCode:   jobInfo.ExitCode,
				Stdout:     jobInfo.Stdout,
				Stderr:     jobInfo.Stderr,
				DurationMS: jobInfo.DurationMS,
			}
			if doSync && !opts.NoPull && o.Cfg.Sync.PullBack {
				pulled, err := o.PullWorkspace(ctx, node, wsDir, wsID, preManifest)
				if err != nil {
					return result, fmt.Errorf("sync pull from %s: %w", node.Name, err)
				}
				result.PulledFiles = pulled
			}
			return result, nil
		}
		if opts.Async {
			return result, fmt.Errorf("host %q (transport %s) does not support background jobs", node.Name, node.Transport)
		}
	}

	if !node.Local && len(opts.Ports) > 0 {
		stopFwd, err := o.StartPortForwarder(ctx, node, opts.Ports)
		if err != nil {
			return result, fmt.Errorf("start port forwarding to %s: %w", node.Name, err)
		}
		defer stopFwd()
	}

	var execRes fleet.ExecResult
	if opts.Stdout != nil || opts.Stderr != nil {
		if st, ok := tr.(transport.StreamingTransport); ok {
			execRes, err = st.ExecStream(ctx, node, execReq, opts.Stdout, opts.Stderr)
		} else {
			execRes, err = tr.Exec(ctx, node, execReq)
			if err == nil {
				if opts.Stdout != nil && execRes.Stdout != "" {
					_, _ = io.WriteString(opts.Stdout, execRes.Stdout)
				}
				if opts.Stderr != nil && execRes.Stderr != "" {
					_, _ = io.WriteString(opts.Stderr, execRes.Stderr)
				}
			}
		}
	} else {
		execRes, err = tr.Exec(ctx, node, execReq)
	}
	if err != nil {
		return result, fmt.Errorf("exec on %s: %w", node.Name, err)
	}
	if outOpts.FoldProgress || outOpts.TailLines > 0 || outOpts.MaxBytes > 0 {
		execRes.Stdout = fleet.FormatOutput(execRes.Stdout, outOpts)
		execRes.Stderr = fleet.FormatOutput(execRes.Stderr, outOpts)
	}
	result.ExecResult = &execRes

	if doSync && !opts.NoPull && o.Cfg.Sync.PullBack {
		pulled, err := o.PullWorkspace(ctx, node, wsDir, wsID, preManifest)
		if err != nil {
			return result, fmt.Errorf("sync pull from %s: %w", node.Name, err)
		}
		result.PulledFiles = pulled
	}

	return result, nil
}

func (o *Orchestrator) tryStartJob(ctx context.Context, node fleet.Node, tr transport.Transport, req fleet.JobStartRequest) (fleet.JobInfo, bool, error) {
	if node.Local {
		if o.LocalJobs == nil {
			return fleet.JobInfo{}, false, nil
		}
		workDir := req.WorkDir
		if strings.TrimSpace(req.RemoteCWD) != "" {
			resolved, err := transport.ResolveExistingDir(req.RemoteCWD)
			if err != nil {
				return fleet.JobInfo{}, true, err
			}
			workDir = resolved
		}
		started, err := o.LocalJobs.Start(req.ExecRequest, workDir)
		if err != nil {
			return fleet.JobInfo{}, true, err
		}
		outOpts := fleet.OutputOptions{
			FoldProgress: req.FoldOutput,
			TailLines:    req.TailLines,
			MaxBytes:     req.MaxOutputBytes,
		}
		info, _, err := o.LocalJobs.WaitOrDetach(ctx, started.ID, time.Duration(req.WaitSec)*time.Second, outOpts)
		return info, true, err
	}

	jt, ok := tr.(transport.JobTransport)
	if !ok {
		return fleet.JobInfo{}, false, nil
	}
	info, err := jt.StartJob(ctx, node, req)
	return info, true, err
}

// ListJobs lists background jobs on host (or across local + all online daemon peers when host is "" or "all").
func (o *Orchestrator) ListJobs(ctx context.Context, host string) ([]fleet.JobInfo, error) {
	if len(o.Registry.List()) == 0 {
		o.Refresh(ctx)
	}
	host = strings.TrimSpace(host)
	if host != "" && host != "all" {
		node, ok := o.Registry.Get(host)
		if !ok {
			return nil, fmt.Errorf("unknown host %q", host)
		}
		if node.Local {
			if o.LocalJobs == nil {
				return nil, nil
			}
			return o.LocalJobs.List(), nil
		}
		tr, err := o.Transports.Get(node.Transport)
		if err != nil {
			return nil, err
		}
		jt, ok := tr.(transport.JobTransport)
		if !ok {
			return nil, fmt.Errorf("host %q (transport %s) does not support background jobs", node.Name, node.Transport)
		}
		return jt.ListJobs(ctx, node)
	}

	var all []fleet.JobInfo
	var mu stdsync.Mutex
	var wg stdsync.WaitGroup
	for _, node := range o.Registry.OnlineNodes() {
		if node.Local {
			if o.LocalJobs != nil {
				mu.Lock()
				all = append(all, o.LocalJobs.List()...)
				mu.Unlock()
			}
			continue
		}
		tr, err := o.Transports.Get(node.Transport)
		if err != nil {
			continue
		}
		jt, ok := tr.(transport.JobTransport)
		if !ok {
			continue
		}
		wg.Add(1)
		go func(n fleet.Node, j transport.JobTransport) {
			defer wg.Done()
			if list, err := j.ListJobs(ctx, n); err == nil {
				mu.Lock()
				all = append(all, list...)
				mu.Unlock()
			}
		}(node, jt)
	}
	wg.Wait()

	slices.SortFunc(all, func(a, b fleet.JobInfo) int {
		if c := b.StartedAt.Compare(a.StartedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return all, nil
}

// GetJob retrieves live status and formatted logs for jobID on host.
func (o *Orchestrator) GetJob(ctx context.Context, host, jobID string, outOpts fleet.OutputOptions) (fleet.JobInfo, error) {
	if len(o.Registry.List()) == 0 {
		o.Refresh(ctx)
	}
	node, ok := o.Registry.Get(host)
	if !ok {
		return fleet.JobInfo{}, fmt.Errorf("unknown host %q", host)
	}
	if node.Local {
		if o.LocalJobs == nil {
			return fleet.JobInfo{}, fmt.Errorf("job %q not found on local host", jobID)
		}
		info, found := o.LocalJobs.Get(jobID, outOpts)
		if !found {
			return fleet.JobInfo{}, fmt.Errorf("job %q not found on %s", jobID, node.Name)
		}
		return info, nil
	}
	tr, err := o.Transports.Get(node.Transport)
	if err != nil {
		return fleet.JobInfo{}, err
	}
	jt, ok := tr.(transport.JobTransport)
	if !ok {
		return fleet.JobInfo{}, fmt.Errorf("host %q (transport %s) does not support background jobs", node.Name, node.Transport)
	}
	return jt.GetJob(ctx, node, jobID, outOpts)
}

// WaitJob blocks on host until jobID finishes or waitSec seconds elapse (event-driven, zero polling).
func (o *Orchestrator) WaitJob(ctx context.Context, host, jobID string, waitSec int, outOpts fleet.OutputOptions) (fleet.JobInfo, error) {
	if waitSec < 0 {
		waitSec = 60
	}
	if len(o.Registry.List()) == 0 {
		o.Refresh(ctx)
	}
	node, ok := o.Registry.Get(host)
	if !ok {
		return fleet.JobInfo{}, fmt.Errorf("unknown host %q", host)
	}
	if node.Local {
		if o.LocalJobs == nil {
			return fleet.JobInfo{}, fmt.Errorf("job %q not found on local host", jobID)
		}
		info, _, err := o.LocalJobs.WaitOrDetach(ctx, jobID, time.Duration(waitSec)*time.Second, outOpts)
		return info, err
	}
	tr, err := o.Transports.Get(node.Transport)
	if err != nil {
		return fleet.JobInfo{}, err
	}
	jt, ok := tr.(transport.JobTransport)
	if !ok {
		return fleet.JobInfo{}, fmt.Errorf("host %q (transport %s) does not support background jobs", node.Name, node.Transport)
	}
	return jt.WaitJob(ctx, node, jobID, waitSec, outOpts)
}

// CancelJob terminates a running job on host.
func (o *Orchestrator) CancelJob(ctx context.Context, host, jobID string) (fleet.JobInfo, error) {
	if len(o.Registry.List()) == 0 {
		o.Refresh(ctx)
	}
	node, ok := o.Registry.Get(host)
	if !ok {
		return fleet.JobInfo{}, fmt.Errorf("unknown host %q", host)
	}
	if node.Local {
		if o.LocalJobs == nil {
			return fleet.JobInfo{}, fmt.Errorf("job %q not found on local host", jobID)
		}
		return o.LocalJobs.Cancel(jobID)
	}
	tr, err := o.Transports.Get(node.Transport)
	if err != nil {
		return fleet.JobInfo{}, err
	}
	jt, ok := tr.(transport.JobTransport)
	if !ok {
		return fleet.JobInfo{}, fmt.Errorf("host %q (transport %s) does not support background jobs", node.Name, node.Transport)
	}
	return jt.CancelJob(ctx, node, jobID)
}

// ResolveFanOutTargets selects online fleet nodes matching explicit hosts and/or required tags.
func (o *Orchestrator) ResolveFanOutTargets(hosts, tags []string) ([]fleet.Node, error) {
	hasAllTags := func(n fleet.Node) bool {
		for _, want := range tags {
			w := strings.TrimSpace(want)
			if w == "" {
				continue
			}
			if !n.Manifest.HasTag(w) {
				return false
			}
		}
		return true
	}

	var cleanHosts []string
	allRequested := false
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if h == "all" {
			allRequested = true
			continue
		}
		cleanHosts = append(cleanHosts, h)
	}

	if len(cleanHosts) > 0 && !allRequested {
		seen := make(map[string]bool, len(cleanHosts))
		var out []fleet.Node
		for _, name := range cleanHosts {
			if seen[name] {
				continue
			}
			seen[name] = true
			node, ok := o.Registry.Get(name)
			if !ok {
				return nil, fmt.Errorf("unknown host %q", name)
			}
			if !node.Online {
				return nil, fmt.Errorf("host %q is offline", name)
			}
			if len(tags) > 0 && !hasAllTags(node) {
				continue
			}
			out = append(out, node)
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("no online hosts matched hosts=%v tags=%v", hosts, tags)
		}
		return out, nil
	}

	var out []fleet.Node
	for _, node := range o.Registry.OnlineNodes() {
		if node.Manifest.IsHub() {
			continue
		}
		if len(tags) > 0 && !hasAllTags(node) {
			continue
		}
		out = append(out, node)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no online hosts matched selector (hosts=%v, tags=%v)", hosts, tags)
	}
	return out, nil
}

// RunFanOut executes opts concurrently across every online node matching hosts and/or tags.
func (o *Orchestrator) RunFanOut(ctx context.Context, opts RunOptions, hosts, tags []string) ([]FanOutResult, error) {
	if len(o.Registry.List()) == 0 {
		o.Refresh(ctx)
	}
	targets, err := o.ResolveFanOutTargets(hosts, tags)
	if err != nil {
		return nil, err
	}

	results := make([]FanOutResult, len(targets))
	var wg stdsync.WaitGroup
	for i, node := range targets {
		wg.Add(1)
		go func(idx int, n fleet.Node) {
			defer wg.Done()
			perHost := opts
			perHost.PreferredHost = n.Name
			// Avoid interleaved live streaming across concurrent hosts.
			perHost.Stdout = nil
			perHost.Stderr = nil
			res, rErr := o.Run(ctx, perHost)
			if rErr != nil {
				results[idx] = FanOutResult{NodeName: n.Name, Result: &res, Error: rErr.Error()}
				return
			}
			results[idx] = FanOutResult{NodeName: n.Name, Result: &res}
		}(i, node)
	}
	wg.Wait()
	return results, nil
}

// PushWorkspace computes the delta between localDir and the target node and pushes only changed files.
func (o *Orchestrator) PushWorkspace(ctx context.Context, node fleet.Node, localDir, wsID string, syncOpts sync.Options) ([]string, fleet.SyncManifest, error) {
	tr, err := o.Transports.Get(node.Transport)
	if err != nil {
		return nil, fleet.SyncManifest{}, err
	}
	localM, err := sync.Scan(localDir, wsID, syncOpts)
	if err != nil {
		return nil, fleet.SyncManifest{}, err
	}
	remoteM, err := tr.GetSyncManifest(ctx, node, wsID)
	if err != nil {
		return nil, localM, err
	}
	toPush, toDelete := sync.DiffPush(localM, remoteM)
	if len(toPush) == 0 && len(toDelete) == 0 {
		return nil, localM, nil
	}
	var archive []byte
	if len(toPush) > 0 {
		archive, err = sync.PackTarGz(localDir, toPush)
		if err != nil {
			return nil, localM, err
		}
	}
	if err := tr.PushArchive(ctx, node, wsID, archive, toDelete); err != nil {
		return nil, localM, err
	}
	return toPush, localM, nil
}

// PullWorkspace pulls any files created or modified on the target node back into localDir,
// strictly rejecting any archive entry outside the requested toPull set.
func (o *Orchestrator) PullWorkspace(ctx context.Context, node fleet.Node, localDir, wsID string, localManifest fleet.SyncManifest) ([]string, error) {
	tr, err := o.Transports.Get(node.Transport)
	if err != nil {
		return nil, err
	}
	remoteM, err := tr.GetSyncManifest(ctx, node, wsID)
	if err != nil {
		return nil, err
	}
	toPull := sync.DiffPull(localManifest, remoteM)
	if len(toPull) == 0 {
		return nil, nil
	}
	archive, err := tr.PullArchive(ctx, node, wsID, toPull)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool, len(toPull))
	for _, p := range toPull {
		allowed[filepath.ToSlash(p)] = true
	}
	if err := sync.UnpackTarGzWithOptions(localDir, archive, nil, sync.UnpackOptions{
		AllowedPaths: allowed,
	}); err != nil {
		return nil, err
	}
	return toPull, nil
}

// SyncTranscripts runs two-phase N-way additive transcript convergence across online remote peers
// (or a single named peer when targetHost != "" and != "all").
func (o *Orchestrator) SyncTranscripts(ctx context.Context, sourceNames []string, targetHost string, dryRun bool) ([]transcripts.PeerSyncResult, error) {
	return o.syncTranscriptSources(ctx, sourceNames, targetHost, dryRun, false)
}

func (o *Orchestrator) syncTranscriptSources(ctx context.Context, sourceNames []string, targetHost string, dryRun, desktopSetupOnly bool) ([]transcripts.PeerSyncResult, error) {
	if len(o.Registry.List()) == 0 {
		o.Refresh(ctx)
	}
	sources, err := transcripts.ResolveSources(sourceNames)
	if err != nil {
		return nil, err
	}

	explicitTarget := targetHost != "" && targetHost != "all"
	var targets []transcripts.PeerTarget
	for _, node := range o.Registry.OnlineNodes() {
		if node.Local {
			continue
		}
		if explicitTarget && node.Name != targetHost {
			continue
		}
		if !explicitTarget {
			if desktopSetupOnly && node.Manifest.SkipsDesktopSetupSync() {
				continue
			}
			if !desktopSetupOnly && node.Manifest.SkipsTranscriptAutoSync() {
				continue
			}
		}
		tr, err := o.Transports.Get(node.Transport)
		if err != nil {
			continue
		}
		targets = append(targets, transcripts.PeerTarget{Node: node, Transport: tr})
	}
	if explicitTarget && len(targets) == 0 {
		return nil, fmt.Errorf("peer %q not found or offline", targetHost)
	}
	if len(targets) == 0 {
		return nil, nil
	}
	return transcripts.SyncAllPeers(ctx, targets, sources, dryRun), nil
}

// SetupSyncOptions controls opt-in MCP server, skills/rules, profiles.json, and peers.json syncing across the fleet.
type SetupSyncOptions struct {
	Clients         []string
	TargetHost      string
	ConfigPath      string // optional config.json path used to locate sibling profiles.json and peers.json
	IncludeMCP      bool
	IncludeSkills   bool
	IncludeProfiles bool
	IncludePeers    bool
	IncludeHTTP     bool
	IncludeStdio    bool
	IncludeSecrets  bool
	BridgeClients   bool
	DryRun          bool
	PathsOverride   *setupsync.ClientPaths
}

// SetupSyncResult summarizes a cross-host MCP + skills/rules + profiles.json + peers.json sync run.
type SetupSyncResult struct {
	DryRun        bool                           `json:"dry_run"`
	Clients       []string                       `json:"clients"`
	BridgeReport  *setupsync.BridgeReport        `json:"bridge_report,omitempty"`
	LocalMCP      []setupsync.MergeReport        `json:"local_mcp,omitempty"`
	PeerMCP       []setupsync.MergeMCPResponse   `json:"peer_mcp,omitempty"`
	SkillSync     []transcripts.PeerSyncResult   `json:"skill_sync,omitempty"`
	LocalProfiles *setupsync.ProfileMergeReport  `json:"local_profiles,omitempty"`
	PeerProfiles  []setupsync.ProfileMergeReport `json:"peer_profiles,omitempty"`
	LocalPeers    *setupsync.PeerMergeReport     `json:"local_peers,omitempty"`
	PeerPeers     []setupsync.PeerMergeReport    `json:"peer_peers,omitempty"`
}

// BridgeLocalSetup syncs MCP servers and skills locally across selected clients (e.g. agy <-> claude).
func (o *Orchestrator) BridgeLocalSetup(clients []string, expOpts setupsync.ExportOptions, includeSkills, dryRun bool) (setupsync.BridgeReport, error) {
	paths, err := setupsync.DefaultClientPaths()
	if err != nil {
		return setupsync.BridgeReport{}, err
	}
	if expOpts.HomeDir == "" {
		expOpts.HomeDir = paths.HomeDir
	}
	return setupsync.BridgeClients(clients, paths, expOpts, includeSkills, dryRun)
}

// SyncSetup runs opt-in two-phase multi-way MCP server convergence and/or allowlisted skills/rules sync
// across local and online remote fleet peers.
func (o *Orchestrator) SyncSetup(ctx context.Context, opts SetupSyncOptions) (SetupSyncResult, error) {
	clients, err := setupsync.NormalizeClientNames(opts.Clients)
	if err != nil {
		return SetupSyncResult{}, err
	}
	var paths setupsync.ClientPaths
	if opts.PathsOverride != nil {
		paths = *opts.PathsOverride
	} else {
		paths, err = setupsync.DefaultClientPaths()
		if err != nil {
			return SetupSyncResult{}, err
		}
	}

	expOpts := setupsync.ExportOptions{
		IncludeHTTP:    opts.IncludeHTTP,
		IncludeStdio:   opts.IncludeStdio,
		IncludeSecrets: opts.IncludeSecrets,
		HomeDir:        paths.HomeDir,
	}

	res := SetupSyncResult{
		DryRun:  opts.DryRun,
		Clients: clients,
	}

	if opts.BridgeClients && len(clients) >= 2 {
		br, err := setupsync.BridgeClients(clients, paths, expOpts, opts.IncludeSkills, opts.DryRun)
		if err != nil {
			return res, err
		}
		res.BridgeReport = &br
	}

	if len(o.Registry.List()) == 0 {
		o.Refresh(ctx)
	}

	type setupPeer struct {
		node fleet.Node
		tr   transport.SetupTransport
	}
	var peers []setupPeer
	var unsupportedPeers []fleet.Node
	for _, node := range o.Registry.OnlineNodes() {
		if node.Local {
			continue
		}
		if opts.TargetHost != "" && opts.TargetHost != "all" && node.Name != opts.TargetHost {
			continue
		}
		tr, err := o.Transports.Get(node.Transport)
		if err != nil {
			continue
		}
		if st, ok := tr.(transport.SetupTransport); ok {
			peers = append(peers, setupPeer{node: node, tr: st})
		} else {
			unsupportedPeers = append(unsupportedPeers, node)
		}
	}
	if opts.TargetHost != "" && opts.TargetHost != "all" && len(peers) == 0 && len(unsupportedPeers) == 0 {
		return res, fmt.Errorf("peer %q not found or offline", opts.TargetHost)
	}

	explicitTarget := opts.TargetHost != "" && opts.TargetHost != "all"
	if opts.IncludeMCP {
		localSnap := setupsync.HostMCPExport{
			NodeName: o.Cfg.NodeName,
			Clients:  make(map[string]setupsync.ClientSnapshot, len(clients)),
		}
		for _, c := range clients {
			cs, err := setupsync.ExportClientMCP(c, paths, expOpts)
			if err != nil {
				res.LocalMCP = append(res.LocalMCP, setupsync.MergeReport{Client: c, Error: err.Error()})
				continue
			}
			localSnap.Clients[c] = cs
		}

		snapshots := []setupsync.HostMCPExport{localSnap}
		var activePeers []setupPeer
		for _, p := range peers {
			if !explicitTarget && p.node.Manifest.SkipsDesktopSetupSync() {
				continue
			}
			snap, err := p.tr.ExportSetupMCP(ctx, p.node, clients, expOpts)
			if err != nil {
				res.PeerMCP = append(res.PeerMCP, setupsync.MergeMCPResponse{
					NodeName: p.node.Name,
					Error:    fmt.Sprintf("export MCP setup (run `fleet upgrade` if peer is older): %v", err),
				})
				continue
			}
			snapshots = append(snapshots, snap)
			activePeers = append(activePeers, p)
		}
		for _, n := range unsupportedPeers {
			res.PeerMCP = append(res.PeerMCP, setupsync.MergeMCPResponse{
				NodeName: n.Name,
				Error:    fmt.Sprintf("transport %q does not support /v1/setup/mcp (daemon transport required)", n.Transport),
			})
		}

		union := setupsync.MergeClientSnapshots(clients, snapshots)

		for _, c := range clients {
			mr, err := setupsync.MergeClientMCP(c, union[c], paths, opts.DryRun)
			if err != nil {
				mr.Error = err.Error()
			}
			res.LocalMCP = append(res.LocalMCP, mr)
		}

		mergeReq := setupsync.MergeMCPRequest{
			Clients: union,
			DryRun:  opts.DryRun,
		}
		for _, p := range activePeers {
			resp, err := p.tr.MergeSetupMCP(ctx, p.node, mergeReq)
			if err != nil {
				res.PeerMCP = append(res.PeerMCP, setupsync.MergeMCPResponse{
					NodeName: p.node.Name,
					Error:    err.Error(),
				})
				continue
			}
			res.PeerMCP = append(res.PeerMCP, resp)
		}
	}

	if opts.IncludeSkills {
		skillRes, err := o.syncTranscriptSources(ctx, []string{"skills"}, opts.TargetHost, opts.DryRun, true)
		if err != nil {
			return res, err
		}
		res.SkillSync = skillRes
	}

	if opts.IncludeProfiles {
		cfgPath := strings.TrimSpace(opts.ConfigPath)
		if cfgPath == "" {
			cfgPath = config.DefaultConfigPath()
		}
		localExp, err := setupsync.ExportProfiles(o.Cfg.NodeName, cfgPath, opts.IncludeSecrets)
		if err != nil {
			res.LocalProfiles = &setupsync.ProfileMergeReport{NodeName: o.Cfg.NodeName, Error: err.Error()}
		} else {
			exports := []setupsync.HostProfilesExport{localExp}
			type profPeer struct {
				node fleet.Node
				tr   transport.ProfileSyncTransport
			}
			var activeProfPeers []profPeer
			for _, p := range peers {
				pt, ok := p.tr.(transport.ProfileSyncTransport)
				if !ok {
					continue
				}
				pExp, pErr := pt.ExportSetupProfiles(ctx, p.node, opts.IncludeSecrets)
				if pErr != nil {
					res.PeerProfiles = append(res.PeerProfiles, setupsync.ProfileMergeReport{
						NodeName: p.node.Name,
						Error:    pErr.Error(),
					})
					continue
				}
				exports = append(exports, pExp)
				activeProfPeers = append(activeProfPeers, profPeer{node: p.node, tr: pt})
			}

			union := setupsync.MergeProfileSnapshots(exports)
			if len(union) > 0 {
				localRep, mErr := setupsync.MergeProfilesFile(o.Cfg.NodeName, cfgPath, union, opts.DryRun)
				if mErr != nil && localRep.Error == "" {
					localRep.Error = mErr.Error()
				}
				res.LocalProfiles = &localRep

				mergeReq := setupsync.MergeProfilesRequest{
					Profiles: union,
					DryRun:   opts.DryRun,
				}
				for _, pp := range activeProfPeers {
					rep, mErr := pp.tr.MergeSetupProfiles(ctx, pp.node, mergeReq)
					if mErr != nil {
						res.PeerProfiles = append(res.PeerProfiles, setupsync.ProfileMergeReport{
							NodeName: pp.node.Name,
							Error:    mErr.Error(),
						})
						continue
					}
					res.PeerProfiles = append(res.PeerProfiles, rep)
				}
			}
		}
	}

	if opts.IncludePeers {
		cfgPath := strings.TrimSpace(opts.ConfigPath)
		if cfgPath == "" {
			cfgPath = config.DefaultConfigPath()
		}
		localExp, err := setupsync.ExportPeers(o.Cfg.NodeName, cfgPath)
		if err != nil {
			res.LocalPeers = &setupsync.PeerMergeReport{NodeName: o.Cfg.NodeName, Error: err.Error()}
		} else {
			exports := []setupsync.HostPeersExport{localExp}
			type meshPeer struct {
				node fleet.Node
				tr   transport.PeerSyncTransport
			}
			var activeMeshPeers []meshPeer
			for _, p := range peers {
				pt, ok := p.tr.(transport.PeerSyncTransport)
				if !ok {
					continue
				}
				pExp, pErr := pt.ExportSetupPeers(ctx, p.node)
				if pErr != nil {
					res.PeerPeers = append(res.PeerPeers, setupsync.PeerMergeReport{
						NodeName: p.node.Name,
						Error:    pErr.Error(),
					})
					continue
				}
				exports = append(exports, pExp)
				activeMeshPeers = append(activeMeshPeers, meshPeer{node: p.node, tr: pt})
			}

			union := setupsync.MergePeerSnapshots(exports)
			// Full mesh: advertise the local controlling node into the union if no peer already
			// carries a record for it, so remote peers learn how to reach this host too.
			hasSelf := false
			for _, u := range union {
				if u.Name == o.Cfg.NodeName {
					hasSelf = true
					break
				}
			}
			if !hasSelf {
				if selfPeer, ok := setupsync.BuildSelfPeer(o.Cfg, union); ok {
					exports = append(exports, setupsync.HostPeersExport{
						NodeName: o.Cfg.NodeName,
						Peers:    []config.PeerConfig{selfPeer},
					})
					union = setupsync.MergePeerSnapshots(exports)
				}
			}
			// Enrich union entries with live probed OS/arch from the registry so offline cards
			// remember each peer's platform (e.g. darwin/arm64, linux/amd64).
			for i := range union {
				if n, ok := o.Registry.Get(union[i].Name); ok && n.Online {
					if union[i].OSHint == "" && n.Manifest.OS != "" {
						union[i].OSHint = n.Manifest.OS
					}
					if union[i].ArchHint == "" && n.Manifest.Arch != "" {
						union[i].ArchHint = n.Manifest.Arch
					}
				}
			}
			if len(union) > 0 {
				localRep, mErr := setupsync.MergePeersFile(o.Cfg.NodeName, cfgPath, union, opts.DryRun)
				if mErr != nil && localRep.Error == "" {
					localRep.Error = mErr.Error()
				}
				res.LocalPeers = &localRep

				mergeReq := setupsync.MergePeersRequest{
					Peers:  union,
					DryRun: opts.DryRun,
				}
				for _, mp := range activeMeshPeers {
					rep, mErr := mp.tr.MergeSetupPeers(ctx, mp.node, mergeReq)
					if mErr != nil {
						res.PeerPeers = append(res.PeerPeers, setupsync.PeerMergeReport{
							NodeName: mp.node.Name,
							Error:    mErr.Error(),
						})
						continue
					}
					res.PeerPeers = append(res.PeerPeers, rep)
				}
			}
		}
	}

	return res, nil
}

func collectForwardedEnv(allowlist []string, layers ...map[string]string) map[string]string {
	out := make(map[string]string)
	for _, k := range allowlist {
		if v, ok := os.LookupEnv(k); ok {
			out[k] = v
		}
	}
	for _, m := range layers {
		maps.Copy(out, m)
	}
	return out
}

func stripAtHostPrefix(cmd, nodeName string) string {
	if rest, ok := strings.CutPrefix(cmd, "@"+nodeName+" "); ok && rest != "" {
		return rest
	}
	return cmd
}

func mergeUnique(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	var out []string
	for _, list := range [][]string{a, b} {
		for _, item := range list {
			if item == "" || seen[item] {
				continue
			}
			seen[item] = true
			out = append(out, item)
		}
	}
	return out
}
