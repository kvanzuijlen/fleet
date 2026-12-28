package mcp

import (
	"fmt"
	"math"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/kvanzuijlen/fleet/internal/daemon"
	"github.com/kvanzuijlen/fleet/internal/fleet"
)

const maxStructuredStreamBytes = 256 * 1024

func formatDurationMS(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	if ms < 60_000 {
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	}
	mins := ms / 60_000
	secs := (ms % 60_000) / 1000
	return fmt.Sprintf("%dm%ds", mins, secs)
}

func formatDecisionSource(source string, confidence float64) string {
	if source == "" {
		return ""
	}
	if source == "explicit" || confidence <= 0 {
		return source
	}
	pct := int(math.Round(confidence * 100))
	return fmt.Sprintf("%s (%d%%)", source, pct)
}

func appendStreams(b *strings.Builder, stdout, stderr string) {
	hasOut := stdout != ""
	hasErr := stderr != ""
	switch {
	case hasOut && hasErr:
		b.WriteString("\n=== stdout ===\n")
		b.WriteString(stdout)
		if !strings.HasSuffix(stdout, "\n") {
			b.WriteByte('\n')
		}
		b.WriteString("\n=== stderr ===\n")
		b.WriteString(stderr)
	case hasOut:
		b.WriteByte('\n')
		b.WriteString(stdout)
	case hasErr:
		b.WriteString("\n=== stderr ===\n")
		b.WriteString(stderr)
	default:
		b.WriteString("(no output)\n")
	}
}

func formatRunResultText(res *daemon.RunResult) string {
	if res == nil {
		return "(no result)"
	}

	var b strings.Builder

	if res.Decision.NeedsHostSelection {
		b.WriteString("[fleet] host selection required (no automatic router matched)\n")
		if res.Decision.Reason != "" {
			fmt.Fprintf(&b, "Reason: %s\n", res.Decision.Reason)
		}
		b.WriteString("\nCandidates:\n")
		for _, c := range res.Decision.Candidates {
			var parts []string
			if c.OS != "" {
				osArch := c.OS
				if c.Arch != "" {
					osArch += "/" + c.Arch
				}
				parts = append(parts, osArch)
			}
			if c.Local {
				parts = append(parts, "local")
			} else if c.Transport != "" {
				parts = append(parts, c.Transport)
			}
			if len(c.GPUs) > 0 {
				parts = append(parts, "gpu="+strings.Join(c.GPUs, ","))
			}
			if len(c.Tags) > 0 {
				parts = append(parts, "tags="+strings.Join(c.Tags, ","))
			}
			fmt.Fprintf(&b, "- %s (%s)\n", c.Name, strings.Join(parts, "; "))
		}
		b.WriteString("\nRe-call run_command with an explicit `host`.\n")
		return b.String()
	}

	if res.Job != nil && res.Job.Status == fleet.JobRunning {
		host := res.Job.NodeName
		if host == "" {
			host = res.Decision.TargetNode
		}
		meta := []string{
			fmt.Sprintf("[fleet] %s", host),
			"status=running (detached)",
			"job_id=" + res.Job.ID,
			formatDurationMS(res.Job.DurationMS),
		}
		if src := formatDecisionSource(res.Decision.Source, res.Decision.Confidence); src != "" {
			meta = append(meta, "source="+src)
		}
		b.WriteString(strings.Join(meta, " | "))
		b.WriteByte('\n')
		fmt.Fprintf(&b, "Next: call manage_jobs(action=\"wait\"|\"status\"|\"cancel\", host=%q, job_id=%q)\n", host, res.Job.ID)
		if res.Job.Stdout != "" || res.Job.Stderr != "" {
			appendStreams(&b, res.Job.Stdout, res.Job.Stderr)
		}
		return b.String()
	}

	host := res.Decision.TargetNode
	var exitCode int
	var durMS int64
	var stdout, stderr string
	if res.ExecResult != nil {
		if res.ExecResult.NodeName != "" {
			host = res.ExecResult.NodeName
		}
		exitCode = res.ExecResult.ExitCode
		durMS = res.ExecResult.DurationMS
		stdout = res.ExecResult.Stdout
		stderr = res.ExecResult.Stderr
	}

	meta := []string{
		fmt.Sprintf("[fleet] %s", host),
		fmt.Sprintf("exit=%d", exitCode),
		formatDurationMS(durMS),
	}
	if src := formatDecisionSource(res.Decision.Source, res.Decision.Confidence); src != "" {
		meta = append(meta, "source="+src)
	}
	meta = append(meta, fmt.Sprintf("sync=%v env=%v", res.Decision.NeedsSync, res.Decision.NeedsEnv))
	if len(res.PushedFiles) > 0 {
		meta = append(meta, fmt.Sprintf("pushed=%d", len(res.PushedFiles)))
	}
	if len(res.PulledFiles) > 0 {
		meta = append(meta, fmt.Sprintf("pulled=%d", len(res.PulledFiles)))
	}
	if res.RemoteCWD != "" {
		meta = append(meta, "cwd="+res.RemoteCWD)
	}
	b.WriteString(strings.Join(meta, " | "))
	b.WriteByte('\n')

	if res.EnvResult != nil && len(res.EnvResult.Steps) > 0 {
		var ran []string
		for _, st := range res.EnvResult.Steps {
			if st.Skipped {
				continue
			}
			label := st.Manager
			if st.Cached {
				label += "(cached)"
			}
			ran = append(ran, label)
		}
		if len(ran) > 0 {
			fmt.Fprintf(&b, "Env: %s\n", strings.Join(ran, ", "))
		}
	}

	appendStreams(&b, stdout, stderr)
	return b.String()
}

func formatFanOutText(results []daemon.FanOutResult) string {
	var okCount, failCount, runningCount int
	for _, fr := range results {
		switch {
		case fr.Error != "":
			failCount++
		case fr.Result != nil && fr.Result.Job != nil && fr.Result.Job.Status == fleet.JobRunning:
			runningCount++
		case fr.Result != nil && fr.Result.ExecResult != nil && fr.Result.ExecResult.ExitCode != 0:
			failCount++
		default:
			okCount++
		}
	}

	var b strings.Builder
	summary := fmt.Sprintf("[fleet fan-out] %d host(s): %d ok, %d failed", len(results), okCount, failCount)
	if runningCount > 0 {
		summary += fmt.Sprintf(", %d running", runningCount)
	}
	b.WriteString(summary)
	b.WriteByte('\n')

	for _, fr := range results {
		b.WriteByte('\n')
		if fr.Error != "" {
			fmt.Fprintf(&b, "=== [%s] ERROR ===\n%s\n", fr.NodeName, fr.Error)
			continue
		}
		if fr.Result == nil {
			fmt.Fprintf(&b, "=== [%s] (no result) ===\n", fr.NodeName)
			continue
		}
		if fr.Result.Job != nil && fr.Result.Job.Status == fleet.JobRunning {
			j := fr.Result.Job
			fmt.Fprintf(&b, "=== [%s] running (detached) | job_id=%s | %s ===\n", fr.NodeName, j.ID, formatDurationMS(j.DurationMS))
			if j.Stdout != "" || j.Stderr != "" {
				appendStreams(&b, j.Stdout, j.Stderr)
			}
			continue
		}
		if fr.Result.ExecResult != nil {
			er := fr.Result.ExecResult
			fmt.Fprintf(&b, "=== [%s] exit=%d | %s ===\n", fr.NodeName, er.ExitCode, formatDurationMS(er.DurationMS))
			appendStreams(&b, er.Stdout, er.Stderr)
		}
	}
	return b.String()
}

func formatJobInfoText(info fleet.JobInfo) string {
	var b strings.Builder
	meta := []string{
		fmt.Sprintf("[fleet job] %s on %s", info.ID, info.NodeName),
		"status=" + string(info.Status),
		fmt.Sprintf("exit=%d", info.ExitCode),
		formatDurationMS(info.DurationMS),
	}
	if info.Detached {
		meta = append(meta, "detached=true")
	}
	b.WriteString(strings.Join(meta, " | "))
	b.WriteByte('\n')
	if info.Command != "" {
		fmt.Fprintf(&b, "Command: %s\n", info.Command)
	}
	if info.RemoteCWD != "" {
		fmt.Fprintf(&b, "CWD: %s\n", info.RemoteCWD)
	}
	if info.Error != "" {
		fmt.Fprintf(&b, "Error: %s\n", info.Error)
	}
	appendStreams(&b, info.Stdout, info.Stderr)
	return b.String()
}

func formatJobsListText(jobs []fleet.JobInfo) string {
	if len(jobs) == 0 {
		return "No background jobs found."
	}
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "HOST\tJOB ID\tSTATUS\tEXIT\tDURATION\tCOMMAND")
	for _, j := range jobs {
		cmd := strings.ReplaceAll(j.Command, "\n", " ")
		if len(cmd) > 64 {
			cmd = cmd[:61] + "..."
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\n",
			j.NodeName, j.ID, j.Status, j.ExitCode, formatDurationMS(j.DurationMS), cmd)
	}
	_ = w.Flush()
	return b.String()
}

func capStructuredString(s string) (string, bool) {
	if len(s) <= maxStructuredStreamBytes {
		return s, false
	}
	return "... [earlier output truncated for UI view]\n" + s[len(s)-maxStructuredStreamBytes:], true
}

func cloneRunResultForStructured(res *daemon.RunResult) (*daemon.RunResult, bool) {
	if res == nil {
		return nil, false
	}
	cp := *res
	truncated := false
	if res.ExecResult != nil {
		er := *res.ExecResult
		var t1, t2 bool
		er.Stdout, t1 = capStructuredString(er.Stdout)
		er.Stderr, t2 = capStructuredString(er.Stderr)
		truncated = truncated || t1 || t2
		cp.ExecResult = &er
	}
	if res.Job != nil {
		jb := *res.Job
		var t1, t2 bool
		jb.Stdout, t1 = capStructuredString(jb.Stdout)
		jb.Stderr, t2 = capStructuredString(jb.Stderr)
		truncated = truncated || t1 || t2
		cp.Job = &jb
	}
	return &cp, truncated
}

func buildRunStructured(command, remoteCWD string, res *daemon.RunResult) map[string]any {
	bounded, truncated := cloneRunResultForStructured(res)
	out := map[string]any{
		"kind":       "run",
		"command":    command,
		"remote_cwd": remoteCWD,
	}
	if bounded != nil {
		out["decision"] = bounded.Decision
		if bounded.WorkspaceID != "" {
			out["workspace_id"] = bounded.WorkspaceID
		}
		if bounded.RemoteCWD != "" {
			out["remote_cwd"] = bounded.RemoteCWD
		}
		if len(bounded.PushedFiles) > 0 {
			out["pushed_files"] = bounded.PushedFiles
		}
		if len(bounded.PulledFiles) > 0 {
			out["pulled_files"] = bounded.PulledFiles
		}
		if bounded.EnvResult != nil {
			out["env_result"] = bounded.EnvResult
		}
		if bounded.ExecResult != nil {
			out["exec_result"] = bounded.ExecResult
		}
		if bounded.Job != nil {
			out["job"] = bounded.Job
		}
	}
	if truncated {
		out["truncated"] = true
	}
	return out
}

func buildFanOutStructured(command, remoteCWD string, results []daemon.FanOutResult) map[string]any {
	bounded := make([]daemon.FanOutResult, len(results))
	truncated := false
	for i, fr := range results {
		cp := fr
		if fr.Result != nil {
			r, t := cloneRunResultForStructured(fr.Result)
			cp.Result = r
			truncated = truncated || t
		}
		bounded[i] = cp
	}
	out := map[string]any{
		"kind":       "fanout",
		"command":    command,
		"remote_cwd": remoteCWD,
		"results":    bounded,
	}
	if truncated {
		out["truncated"] = true
	}
	return out
}

func buildJobStructured(action string, info fleet.JobInfo) map[string]any {
	cp := info
	var t1, t2 bool
	cp.Stdout, t1 = capStructuredString(cp.Stdout)
	cp.Stderr, t2 = capStructuredString(cp.Stderr)
	out := map[string]any{
		"kind":   "job",
		"action": action,
		"job":    cp,
	}
	if t1 || t2 {
		out["truncated"] = true
	}
	return out
}

func buildJobsListStructured(jobs []fleet.JobInfo, hostFilter, profile string, autoRefresh bool) map[string]any {
	if jobs == nil {
		jobs = []fleet.JobInfo{}
	}
	out := map[string]any{
		"kind":       "jobs_list",
		"jobs":       jobs,
		"updated_at": time.Now().UTC().Format(time.RFC3339),
	}
	if strings.TrimSpace(hostFilter) != "" {
		out["host_filter"] = strings.TrimSpace(hostFilter)
	}
	if strings.TrimSpace(profile) != "" {
		out["profile"] = strings.TrimSpace(profile)
	}
	if autoRefresh {
		out["auto_refresh"] = true
	}
	return out
}

func buildDevicesStructured(nodes []fleet.Node, activeProfile string, availProfiles []string, profilePinned bool, routingContext, defaultHost string, samplingUsed, autoRefresh bool) map[string]any {
	if nodes == nil {
		nodes = []fleet.Node{}
	}
	if availProfiles == nil {
		availProfiles = []string{}
	}
	out := map[string]any{
		"kind":               "devices",
		"devices":            nodes,
		"active_profile":     activeProfile,
		"available_profiles": availProfiles,
		"profile_pinned":     profilePinned,
		"context":            routingContext,
		"default_host":       defaultHost,
		"mcp_sampling_used":  samplingUsed,
		"updated_at":         time.Now().UTC().Format(time.RFC3339),
	}
	if autoRefresh {
		out["auto_refresh"] = true
	}
	return out
}
