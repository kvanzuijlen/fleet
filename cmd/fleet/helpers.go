package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/daemon"
	"github.com/kvanzuijlen/fleet/internal/router"
	"github.com/kvanzuijlen/fleet/internal/setupsync"
	"github.com/kvanzuijlen/fleet/internal/transcripts"
	"github.com/kvanzuijlen/fleet/internal/transport"
	"github.com/kvanzuijlen/fleet/internal/version"
)

// exitCodeError lets subcommands (like `run` and `shell`) return an exact process exit code
// without calling os.Exit inside Cobra RunE handlers.
type exitCodeError struct {
	code int
	err  error
}

func (e *exitCodeError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("exit status %d", e.code)
}

func (e *exitCodeError) Unwrap() error { return e.err }

func versionString() string {
	buildType := "lite"
	if transport.TSNetBuilt {
		buildType = "full"
	}
	v := version.Version
	var meta []string
	if version.Commit != "" {
		meta = append(meta, version.Commit)
	}
	if version.Date != "" {
		meta = append(meta, version.Date)
	}
	if len(meta) > 0 {
		v += " (" + strings.Join(meta, ", ") + ")"
	}
	return fmt.Sprintf("%s (%s build; repo: %s; transports: local, lan, ssh, tailscale, iroh, tsnet=%v)",
		v, buildType, version.EffectiveRepo(), transport.TSNetBuilt)
}

func writePrettyJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func splitCSV(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parsePortMappings(specs []string) ([]transport.PortMapping, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	ports := make([]transport.PortMapping, 0, len(specs))
	for _, spec := range specs {
		pm, err := transport.ParsePortMapping(spec)
		if err != nil {
			return nil, err
		}
		ports = append(ports, pm)
	}
	return ports, nil
}

func loadOrchestrator(ctx context.Context, cfgPath, profile string, refresh bool) (*daemon.Orchestrator, *config.Config, config.ProfileConfig, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, nil, config.ProfileConfig{}, err
	}
	var prf config.ProfileConfig
	if profile != "" {
		cfg, prf, err = cfg.ApplyProfile(profile)
		if err != nil {
			return nil, nil, config.ProfileConfig{}, err
		}
	}
	orch := daemon.NewOrchestrator(cfg, router.Options{})
	if refresh {
		orch.Refresh(ctx)
	}
	return orch, cfg, prf, nil
}

func resolveProfileRunDefaults(prf config.ProfileConfig, ctxHint, host, dir string) (combinedCtx, prefHost, wsDir string) {
	combinedCtx = strings.TrimSpace(strings.TrimSpace(prf.Context) + "\n" + strings.TrimSpace(ctxHint))
	prefHost = host
	if (prefHost == "" || prefHost == "auto") && prf.DefaultHost != "" {
		prefHost = prf.DefaultHost
	}
	wsDir = dir
	if wsDir == "" {
		wsDir = prf.WorkspaceDir
	}
	return combinedCtx, prefHost, wsDir
}

func printSyncResultsTable(out io.Writer, results []transcripts.PeerSyncResult, dryRun bool) error {
	verbPush, verbPull := "PUSHED", "PULLED"
	if dryRun {
		verbPush, verbPull = "WOULD PUSH", "WOULD PULL"
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "PEER\tSOURCE\tLOCAL\tREMOTE\t%s\t%s\tSTATUS\n", verbPush, verbPull)
	for _, pr := range results {
		for _, sr := range pr.Sources {
			status := "ok"
			if sr.Error != "" {
				status = "error: " + sr.Error
			} else if len(sr.Pushed) == 0 && len(sr.Pulled) == 0 {
				status = "in sync"
			}
			fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t%d\t%s\n",
				pr.PeerName, sr.SourceID, sr.LocalFiles, sr.RemoteFiles, len(sr.Pushed), len(sr.Pulled), status)
		}
	}
	return w.Flush()
}

func printBridgeReport(out io.Writer, rep setupsync.BridgeReport) {
	label := fmt.Sprintf("Local Client Bridge (%s)", strings.Join(rep.Clients, " <-> "))
	if rep.DryRun {
		label += " [dry-run]"
	}
	fmt.Fprintf(out, "=== %s ===\n", label)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "CLIENT\tADDED\tUPDATED\tUNCHANGED\tNOTES")
	for _, mr := range rep.MCPReports {
		fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%s\n",
			mr.Client, len(mr.Added), len(mr.Updated), len(mr.Unchanged), formatMergeNotes(mr))
	}
	_ = w.Flush()
	if len(rep.Skills) > 0 {
		fmt.Fprintln(out, "\nSkills bridged:")
		for _, s := range rep.Skills {
			verb := "copied"
			if rep.DryRun {
				verb = "would copy"
			}
			if s.Error != "" {
				fmt.Fprintf(out, "  %s -> %s: error: %s\n", s.FromDir, s.ToDir, s.Error)
				continue
			}
			fmt.Fprintf(out, "  %s -> %s: %s %d file(s)\n", s.FromDir, s.ToDir, verb, len(s.Copied))
		}
	}
}

func formatMergeNotes(mr setupsync.MergeReport) string {
	var notes []string
	if mr.Error != "" {
		notes = append(notes, "error: "+mr.Error)
	}
	if len(mr.Added) > 0 {
		notes = append(notes, "added=["+strings.Join(mr.Added, ",")+"]")
	}
	if len(mr.Updated) > 0 {
		notes = append(notes, "updated=["+strings.Join(mr.Updated, ",")+"]")
	}
	if len(mr.RedactedKeys) > 0 {
		notes = append(notes, fmt.Sprintf("%d secret(s) redacted (use --include-secrets or set locally)", len(mr.RedactedKeys)))
	}
	if len(mr.MissingBinaries) > 0 {
		notes = append(notes, "missing bins: "+strings.Join(mr.MissingBinaries, ", "))
	}
	if len(notes) == 0 {
		return "in sync"
	}
	return strings.Join(notes, "; ")
}
