package daemon

import (
	"context"
	_ "embed"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kvanzuijlen/fleet/internal/fleet"
	"github.com/kvanzuijlen/fleet/internal/probe"
	"github.com/kvanzuijlen/fleet/internal/release"
	"github.com/kvanzuijlen/fleet/internal/transcripts"
	"github.com/kvanzuijlen/fleet/internal/version"
)

const haSupervisorIngressIP = "172.30.32.2"

//go:embed ui/index.html
var dashboardIndexHTML []byte

//go:embed ui/style.css
var dashboardStyleCSS []byte

//go:embed ui/app.js
var dashboardAppJS []byte

//go:embed ui/logo.svg
var dashboardLogoSVG []byte

type dashboardStatus struct {
	NodeName         string                       `json:"node_name"`
	Version          string                       `json:"version"`
	Commit           string                       `json:"commit,omitempty"`
	BuildDate        string                       `json:"build_date,omitempty"`
	LatestVersion    string                       `json:"latest_version,omitempty"`
	ReleaseURL       string                       `json:"release_url,omitempty"`
	Now              time.Time                    `json:"now"`
	TSNet            fleet.TSNetStatus            `json:"tsnet"`
	AutoSyncInterval string                       `json:"auto_sync_interval,omitempty"`
	Devices          []fleet.Node                 `json:"devices"`
	Jobs             []fleet.JobInfo              `json:"jobs,omitempty"`
	LastSyncAt       *time.Time                   `json:"last_sync_at,omitempty"`
	LastSyncResults  []transcripts.PeerSyncResult `json:"last_sync_results,omitempty"`
}

func (s *Server) handleDashboardHTML(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(dashboardIndexHTML)
}

func (s *Server) handleDashboardCSS(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(dashboardStyleCSS)
}

func (s *Server) handleDashboardJS(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(dashboardAppJS)
}

func (s *Server) handleDashboardLogo(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(dashboardLogoSVG)
}

func (s *Server) handleAPIStatus(w http.ResponseWriter, r *http.Request) {
	orch := s.orchestrator()
	// Bound peer probe timeouts so sleeping/blackholed peers never stall the dashboard
	// past the UI fetch timeout and trigger false "Connection lost" banners.
	devices := orch.RefreshWithOptions(r.Context(), RefreshOptions{
		PrimaryTimeout:  1500 * time.Millisecond,
		FallbackTimeout: 2500 * time.Millisecond,
		SkipTSNetRetry:  true,
	})
	s.applyCachedManifests(devices)
	jobsCtx, jobsCancel := context.WithTimeout(r.Context(), 2*time.Second)
	jobs, _ := orch.ListJobs(jobsCtx, "all")
	jobsCancel()

	tsStatus := fleet.TSNetStatus{Enabled: s.cfg.Daemon.TSNet.Enabled}
	if fnPtr := s.tsnetStatusFn.Load(); fnPtr != nil && *fnPtr != nil {
		tsStatus = (*fnPtr)(r.Context())
	}

	s.lastSyncMu.RLock()
	lastAt := s.lastSyncAt
	lastRes := s.lastSyncRes
	s.lastSyncMu.RUnlock()

	var latestVer, releaseURL string
	if version.IsRelease() || s.releaseClientOverride != nil {
		rc := s.releaseClientOverride
		if rc == nil {
			rc = release.NewClient()
		}
		chkCtx, cancel := context.WithTimeout(r.Context(), 1500*time.Millisecond)
		chk, err := rc.CheckUpdate(chkCtx, false)
		cancel()
		if err == nil && chk != nil && chk.LatestVersion != "" {
			latestVer = chk.LatestVersion
			releaseURL = chk.ReleaseURL
		}
	}

	writeJSON(w, http.StatusOK, dashboardStatus{
		NodeName:         s.cfg.NodeName,
		Version:          version.Version,
		Commit:           version.Commit,
		BuildDate:        version.Date,
		LatestVersion:    latestVer,
		ReleaseURL:       releaseURL,
		Now:              time.Now().UTC(),
		TSNet:            tsStatus,
		AutoSyncInterval: s.cfg.Transcripts.AutoSyncInterval,
		Devices:          devices,
		Jobs:             jobs,
		LastSyncAt:       lastAt,
		LastSyncResults:  lastRes,
	})
}

func validateSameOriginJSONPost(w http.ResponseWriter, r *http.Request) bool {
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		if u, err := url.Parse(origin); err != nil || !strings.EqualFold(u.Host, r.Host) {
			http.Error(w, "cross-origin request rejected", http.StatusForbidden)
			return false
		}
	}
	return true
}

func (s *Server) handleAPIJobLog(w http.ResponseWriter, r *http.Request) {
	host := strings.TrimSpace(r.URL.Query().Get("host"))
	jobID := strings.TrimSpace(r.URL.Query().Get("id"))
	if host == "" || jobID == "" {
		http.Error(w, "host and id query parameters are required", http.StatusBadRequest)
		return
	}
	orch := s.orchestrator()
	orch.Refresh(r.Context())
	info, err := orch.GetJob(r.Context(), host, jobID, fleet.OutputOptions{
		FoldProgress: true,
		TailLines:    150,
		MaxBytes:     64 * 1024,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleAPIJobCancel(w http.ResponseWriter, r *http.Request) {
	if !validateSameOriginJSONPost(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRPCJSONBytes)
	var req struct {
		Host  string `json:"host"`
		JobID string `json:"job_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Host) == "" || strings.TrimSpace(req.JobID) == "" {
		http.Error(w, "host and job_id are required", http.StatusBadRequest)
		return
	}
	orch := s.orchestrator()
	orch.Refresh(r.Context())
	info, err := orch.CancelJob(r.Context(), req.Host, req.JobID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleAPIUpgrade(w http.ResponseWriter, r *http.Request) {
	if !validateSameOriginJSONPost(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRPCJSONBytes)
	var req struct {
		Host    string `json:"host"`
		Version string `json:"version,omitempty"`
		Force   bool   `json:"force,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	host := strings.TrimSpace(req.Host)
	if host == "" {
		http.Error(w, "host is required", http.StatusBadRequest)
		return
	}
	// Support upgrading the local hub host itself from GitHub Releases when unmanaged.
	if host == s.cfg.NodeName {
		if rt := probe.DetectManagedRuntime(); rt != "" || s.cfg.Daemon.DisableSelfUpgrade {
			if rt == "" {
				rt = "managed"
			}
			writeJSON(w, http.StatusOK, PeerUpgradeResult{
				NodeName:  s.cfg.NodeName,
				Transport: "local",
				Status:    "skipped",
				Detail:    "managed by " + rt,
			})
			return
		}
		s.upgradeMu.Lock()
		defer s.upgradeMu.Unlock()
		rc := s.releaseClientOverride
		if rc == nil {
			rc = release.NewClient()
		}
		exePath, err := release.ResolveExePath(s.exePathOverride)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		res, err := rc.SelfUpgrade(r.Context(), release.SelfUpgradeOptions{
			TargetVersion: strings.TrimSpace(req.Version),
			TargetExePath: exePath,
			Force:         req.Force,
		})
		if err != nil {
			http.Error(w, "self-upgrade failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		if res.AlreadyUpToDate {
			writeJSON(w, http.StatusOK, PeerUpgradeResult{
				NodeName:  s.cfg.NodeName,
				Transport: "local",
				Status:    "up-to-date",
				Method:    "github-self",
				Version:   res.TargetVersion,
				Detail:    res.TargetVersion,
			})
			return
		}
		writeJSON(w, http.StatusOK, PeerUpgradeResult{
			NodeName:  s.cfg.NodeName,
			Transport: "local",
			Status:    "upgraded",
			Method:    "github-self",
			Version:   res.TargetVersion,
			SHA256:    res.SHA256,
			Detail:    "restarting into " + res.TargetVersion,
		})
		s.triggerRestart(w, exePath)
		return
	}

	orch := s.orchestrator()
	orch.Refresh(r.Context())
	res, err := orch.UpgradePeer(r.Context(), host, UpgradePeerOptions{
		TargetVersion: strings.TrimSpace(req.Version),
		Force:         req.Force,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAPISyncTranscripts(w http.ResponseWriter, r *http.Request) {
	if !validateSameOriginJSONPost(w, r) {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRPCJSONBytes)
	var req struct {
		Sources []string `json:"sources,omitempty"`
		Host    string   `json:"host,omitempty"`
		DryRun  bool     `json:"dry_run,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
		http.Error(w, "invalid JSON payload: "+err.Error(), http.StatusBadRequest)
		return
	}

	sources := req.Sources
	if len(sources) == 0 {
		sources = s.cfg.Transcripts.Sources
	}
	orch := s.orchestrator()
	orch.Refresh(r.Context())
	results, err := orch.SyncTranscripts(r.Context(), sources, req.Host, req.DryRun)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !req.DryRun {
		s.RecordTranscriptSync(results)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"dry_run": req.DryRun,
		"peers":   results,
	})
}

// RecordTranscriptSync stores the most recent sync outcome for display on the Ingress dashboard.
func (s *Server) RecordTranscriptSync(results []transcripts.PeerSyncResult) {
	now := time.Now().UTC()
	s.lastSyncMu.Lock()
	s.lastSyncAt = &now
	s.lastSyncRes = results
	s.lastSyncMu.Unlock()
}

func (s *Server) applyCachedManifests(devices []fleet.Node) {
	s.lastManifestsMu.Lock()
	defer s.lastManifestsMu.Unlock()
	if s.lastManifests == nil {
		s.lastManifests = make(map[string]fleet.CapabilityManifest)
	}
	for i := range devices {
		d := &devices[i]
		if d.Online {
			s.lastManifests[d.Name] = d.Manifest
			continue
		}
		if prev, ok := s.lastManifests[d.Name]; ok {
			// Preserve last known static platform/hardware metadata while offline (clear volatile load).
			prev.Load1m = 0
			prev.Load5m = 0
			prev.Load15m = 0
			if len(d.Manifest.Tags) > 0 {
				prev.Tags = d.Manifest.Tags
			}
			d.Manifest = prev
		}
	}
}

func isIngressUIPath(p string) bool {
	return p == "/" || p == "/ui/style.css" || p == "/ui/app.js" || p == "/ui/logo.svg" ||
		p == "/api/status" || p == "/api/sync-transcripts" || p == "/api/upgrade" ||
		p == "/api/jobs/log" || p == "/api/jobs/cancel"
}

func isAllowedIngressRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	return ip.String() == haSupervisorIngressIP
}
