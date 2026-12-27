package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/kvanzuijlen/fleet/internal/daemon"
	"github.com/kvanzuijlen/fleet/internal/fleet"
	fleetsync "github.com/kvanzuijlen/fleet/internal/sync"
	"github.com/spf13/cobra"
)

func newRouteCmd(cfgPath *string) *cobra.Command {
	var task, ctxHint, profile, host, dir string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "route [flags] [--] [command...]",
		Short: "Preview which fleet host would be chosen for a task or command without executing it",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cmdStr := strings.Join(args, " ")
			if cmdStr == "" && task == "" {
				return fmt.Errorf("provide --task or a command to route")
			}

			orch, _, prf, err := loadOrchestrator(cmd.Context(), *cfgPath, profile, true)
			if err != nil {
				return err
			}
			defer func() { _ = orch.Close() }()

			combinedCtx, prefHost, wsDir := resolveProfileRunDefaults(prf, ctxHint, host, dir)
			dec, err := orch.RoutePreview(cmd.Context(), daemon.RunOptions{
				Task:          task,
				Command:       cmdStr,
				Context:       combinedCtx,
				WorkspaceDir:  wsDir,
				PreferredHost: prefHost,
			})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				return writePrettyJSON(out, dec)
			}
			fmt.Fprintf(out, "Target:     %s\n", dec.TargetNode)
			fmt.Fprintf(out, "Source:     %s (confidence %.0f%%)\n", dec.Source, dec.Confidence*100)
			fmt.Fprintf(out, "Reason:     %s\n", dec.Reason)
			fmt.Fprintf(out, "Sync/Env:   sync=%v env=%v\n", dec.NeedsSync, dec.NeedsEnv)
			return nil
		},
	}
	// Stop flag parsing at the first positional command token so `fleet route uname -a` passes `-a` to the command.
	cmd.Flags().SetInterspersed(false)
	cmd.Flags().StringVar(&task, "task", "", "task description")
	cmd.Flags().StringVar(&ctxHint, "context", os.Getenv("FLEET_CONTEXT"), "extra routing context")
	cmd.Flags().StringVar(&profile, "profile", os.Getenv("FLEET_PROFILE"), "optional named profile from config")
	cmd.Flags().StringVar(&host, "host", "auto", "preferred host or auto")
	cmd.Flags().StringVar(&dir, "dir", "", "workspace directory")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	_ = cmd.RegisterFlagCompletionFunc("profile", completeProfiles(cfgPath))
	_ = cmd.RegisterFlagCompletionFunc("host", completeHosts(cfgPath, true, false, true))
	return cmd
}

func newRunCmd(cfgPath *string) *cobra.Command {
	var (
		task           string
		ctxHint        string
		profile        string
		host           string
		hostsCSV       string
		tagsCSV        string
		dir            string
		remoteCWD      string
		noSync         bool
		noEnv          bool
		noPull         bool
		envFile        string
		timeoutSec     int
		asyncRun       bool
		detachAfterSec int
		foldOutput     bool
		tailLines      int
		asJSON         bool
		portSpecs      []string
	)
	cmd := &cobra.Command{
		Use:   "run [flags] [--] <command...>",
		Short: "Route and execute a command on the best matching host (or across multiple hosts/tags)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ports, err := parsePortMappings(portSpecs)
			if err != nil {
				return err
			}

			orch, _, prf, err := loadOrchestrator(cmd.Context(), *cfgPath, profile, true)
			if err != nil {
				return err
			}
			defer func() { _ = orch.Close() }()

			combinedCtx, prefHost, wsDir := resolveProfileRunDefaults(prf, ctxHint, host, dir)
			runOpts := daemon.RunOptions{
				Task:           task,
				Command:        strings.Join(args, " "),
				Context:        combinedCtx,
				Shell:          true,
				WorkspaceDir:   wsDir,
				RemoteCWD:      strings.TrimSpace(remoteCWD),
				PreferredHost:  prefHost,
				NoSync:         noSync,
				NoEnv:          noEnv,
				NoPull:         noPull,
				Env:            prf.Env,
				EnvFile:        envFile,
				TimeoutSec:     timeoutSec,
				Async:          asyncRun,
				DetachAfterSec: detachAfterSec,
				FoldOutput:     foldOutput,
				TailLines:      tailLines,
				Ports:          ports,
			}

			fanHosts := splitCSV(hostsCSV)
			fanTags := splitCSV(tagsCSV)
			if len(fanHosts) > 0 || len(fanTags) > 0 {
				results, err := orch.RunFanOut(cmd.Context(), runOpts, fanHosts, fanTags)
				if err != nil {
					return err
				}
				if asJSON {
					if err := writePrettyJSON(cmd.OutOrStdout(), results); err != nil {
						return err
					}
				} else {
					out := cmd.OutOrStdout()
					for _, fr := range results {
						fmt.Fprintf(out, "=== %s ===\n", fr.NodeName)
						if fr.Error != "" {
							fmt.Fprintf(out, "error: %s\n", fr.Error)
							continue
						}
						if fr.Result != nil && fr.Result.Job != nil {
							fmt.Fprintf(out, "job %s (%s)\n", fr.Result.Job.ID, fr.Result.Job.Status)
							if fr.Result.Job.Stdout != "" {
								fmt.Fprint(out, fr.Result.Job.Stdout)
							}
							if fr.Result.Job.Stderr != "" {
								fmt.Fprint(cmd.ErrOrStderr(), fr.Result.Job.Stderr)
							}
							continue
						}
						if fr.Result != nil && fr.Result.ExecResult != nil {
							if fr.Result.ExecResult.Stdout != "" {
								fmt.Fprint(out, fr.Result.ExecResult.Stdout)
							}
							if fr.Result.ExecResult.Stderr != "" {
								fmt.Fprint(cmd.ErrOrStderr(), fr.Result.ExecResult.Stderr)
							}
							if fr.Result.ExecResult.ExitCode != 0 {
								fmt.Fprintf(cmd.ErrOrStderr(), "[fleet] %s exited with %d\n", fr.NodeName, fr.Result.ExecResult.ExitCode)
							}
						}
					}
				}
				for _, fr := range results {
					if fr.Error != "" {
						return &exitCodeError{code: 1}
					}
					if fr.Result != nil && fr.Result.ExecResult != nil && fr.Result.ExecResult.ExitCode != 0 {
						return &exitCodeError{code: fr.Result.ExecResult.ExitCode}
					}
				}
				return nil
			}

			if !asJSON && !asyncRun && detachAfterSec == 0 && !foldOutput && tailLines == 0 {
				runOpts.Stdout = cmd.OutOrStdout()
				runOpts.Stderr = cmd.ErrOrStderr()
				for _, pm := range ports {
					fmt.Fprintf(cmd.ErrOrStderr(), "[fleet] forwarding localhost:%d -> remote:%d\n", pm.LocalPort, pm.RemotePort)
				}
			}

			res, err := orch.Run(cmd.Context(), runOpts)
			if err != nil {
				return err
			}

			if asJSON {
				if err := writePrettyJSON(cmd.OutOrStdout(), res); err != nil {
					return err
				}
				if res.ExecResult != nil && res.ExecResult.ExitCode != 0 {
					return &exitCodeError{code: res.ExecResult.ExitCode}
				}
				return nil
			}

			errOut := cmd.ErrOrStderr()
			fmt.Fprintf(errOut, "[fleet] %s (%s: %s)\n", res.Decision.TargetNode, res.Decision.Source, res.Decision.Reason)
			if res.Job != nil {
				fmt.Fprintf(errOut, "[fleet] background job %s (%s) — inspect with: fleet jobs status %s %s\n",
					res.Job.ID, res.Job.Status, res.Job.NodeName, res.Job.ID)
				if res.Job.Stdout != "" {
					fmt.Fprint(cmd.OutOrStdout(), res.Job.Stdout)
				}
				if res.Job.Stderr != "" {
					fmt.Fprint(errOut, res.Job.Stderr)
				}
				return nil
			}
			if len(res.PushedFiles) > 0 {
				fmt.Fprintf(errOut, "[fleet] pushed %d changed file(s)\n", len(res.PushedFiles))
			}
			if res.EnvResult != nil && len(res.EnvResult.Steps) > 0 {
				for _, s := range res.EnvResult.Steps {
					status := "ok"
					switch {
					case s.Cached:
						status = "cached"
					case s.Skipped:
						status = "skipped: " + s.Reason
					case s.ExitCode != 0:
						status = fmt.Sprintf("exit %d", s.ExitCode)
					}
					fmt.Fprintf(errOut, "[fleet] env %s (%s)\n", s.Manager, status)
				}
			}
			if res.ExecResult != nil {
				if runOpts.Stdout == nil && res.ExecResult.Stdout != "" {
					fmt.Fprint(cmd.OutOrStdout(), res.ExecResult.Stdout)
				}
				if runOpts.Stderr == nil && res.ExecResult.Stderr != "" {
					fmt.Fprint(errOut, res.ExecResult.Stderr)
				}
				if len(res.PulledFiles) > 0 {
					fmt.Fprintf(errOut, "[fleet] pulled %d modified file(s) back\n", len(res.PulledFiles))
				}
				if res.ExecResult.ExitCode != 0 {
					return &exitCodeError{code: res.ExecResult.ExitCode}
				}
			}
			return nil
		},
	}
	cmd.Flags().SetInterspersed(false)
	cmd.Flags().StringVar(&task, "task", "", "optional task description for router")
	cmd.Flags().StringVar(&ctxHint, "context", os.Getenv("FLEET_CONTEXT"), "extra routing context")
	cmd.Flags().StringVar(&profile, "profile", os.Getenv("FLEET_PROFILE"), "optional named profile from config")
	cmd.Flags().StringVar(&host, "host", "auto", "target host name or auto")
	cmd.Flags().StringVar(&hostsCSV, "hosts", "", "comma-separated target hosts (or 'all') for concurrent fan-out")
	cmd.Flags().StringVar(&tagsCSV, "tags", "", "comma-separated required tags for concurrent fan-out (e.g. homelab)")
	cmd.Flags().StringVar(&dir, "dir", "", "local workspace directory")
	cmd.Flags().StringVar(&remoteCWD, "remote-cwd", "", "existing working directory on the target host (implies --no-sync)")
	cmd.Flags().BoolVar(&noSync, "no-sync", false, "skip workspace push/pull sync")
	cmd.Flags().BoolVar(&noEnv, "no-env", false, "skip declarative environment materialization")
	cmd.Flags().BoolVar(&noPull, "no-pull", false, "skip pulling modified files back after remote exec")
	cmd.Flags().StringVar(&envFile, "env-file", "", "forward variables from a local .env file ephemerally in memory")
	cmd.Flags().IntVar(&timeoutSec, "timeout", 600, "timeout in seconds")
	cmd.Flags().BoolVar(&asyncRun, "async", false, "start command as a background daemon job and return immediately")
	cmd.Flags().IntVar(&detachAfterSec, "detach-after", 0, "wait up to N seconds before auto-detaching into a background job")
	cmd.Flags().BoolVar(&foldOutput, "fold-output", false, "collapse carriage-return progress bars and repeated lines")
	cmd.Flags().IntVar(&tailLines, "tail", 0, "keep only the last N lines of captured stdout/stderr")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON summary")
	cmd.Flags().StringArrayVarP(&portSpecs, "port", "p", nil, "forward remote port to localhost (repeatable, e.g. -p 3000 or -p 8080:3000)")
	_ = cmd.RegisterFlagCompletionFunc("profile", completeProfiles(cfgPath))
	_ = cmd.RegisterFlagCompletionFunc("host", completeHosts(cfgPath, true, false, true))
	_ = cmd.RegisterFlagCompletionFunc("hosts", completeHostCSV(cfgPath))
	_ = cmd.RegisterFlagCompletionFunc("tags", completeTagCSV(cfgPath))
	return cmd
}

func newJobsCmd(cfgPath *string) *cobra.Command {
	var (
		host       string
		profile    string
		tailLines  int
		foldOutput bool
		asJSON     bool
	)

	listJobs := func(cmd *cobra.Command, _ []string) error {
		orch, _, _, err := loadOrchestrator(cmd.Context(), *cfgPath, profile, true)
		if err != nil {
			return err
		}
		defer func() { _ = orch.Close() }()
		jobs, err := orch.ListJobs(cmd.Context(), host)
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		if asJSON {
			return writePrettyJSON(out, jobs)
		}
		if len(jobs) == 0 {
			fmt.Fprintln(out, "No background jobs found.")
			return nil
		}
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "HOST\tJOB ID\tSTATUS\tEXIT\tDURATION\tCOMMAND")
		for _, j := range jobs {
			cmdText := j.Command
			if len(cmdText) > 56 {
				cmdText = cmdText[:53] + "..."
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%dms\t%s\n", j.NodeName, j.ID, j.Status, j.ExitCode, j.DurationMS, cmdText)
		}
		return w.Flush()
	}

	parent := &cobra.Command{
		Use:   "jobs",
		Short: "Inspect and manage background jobs running on fleet daemons",
		Args:  cobra.NoArgs,
		RunE:  listJobs,
	}
	parent.PersistentFlags().StringVar(&host, "host", "all", "target host name or 'all' (for list)")
	parent.PersistentFlags().StringVar(&profile, "profile", os.Getenv("FLEET_PROFILE"), "optional named profile")
	parent.PersistentFlags().BoolVar(&asJSON, "json", false, "output JSON")
	_ = parent.RegisterFlagCompletionFunc("host", completeHosts(cfgPath, false, true, true))
	_ = parent.RegisterFlagCompletionFunc("profile", completeProfiles(cfgPath))

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List background jobs across fleet hosts",
		Args:  cobra.NoArgs,
		RunE:  listJobs,
	}

	printJobInfo := func(out io.Writer, info fleet.JobInfo) error {
		if asJSON {
			return writePrettyJSON(out, info)
		}
		fmt.Fprintf(out, "Job:      %s on %s\n", info.ID, info.NodeName)
		fmt.Fprintf(out, "Status:   %s (exit=%d, duration=%dms)\n", info.Status, info.ExitCode, info.DurationMS)
		fmt.Fprintf(out, "Command:  %s\n", info.Command)
		if info.Error != "" {
			fmt.Fprintf(out, "Error:    %s\n", info.Error)
		}
		if info.Stdout != "" {
			fmt.Fprintf(out, "\n--- stdout ---\n%s", info.Stdout)
		}
		if info.Stderr != "" {
			fmt.Fprintf(out, "\n--- stderr ---\n%s", info.Stderr)
		}
		return nil
	}

	completeFirstArgHost := func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return completeHosts(cfgPath, false, true, false)(cmd, args, toComplete)
	}

	statusCmd := &cobra.Command{
		Use:               "status <host> <job-id>",
		Short:             "Show status and logs for a background job",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: completeFirstArgHost,
		RunE: func(cmd *cobra.Command, args []string) error {
			orch, _, _, err := loadOrchestrator(cmd.Context(), *cfgPath, profile, true)
			if err != nil {
				return err
			}
			defer func() { _ = orch.Close() }()
			info, err := orch.GetJob(cmd.Context(), args[0], args[1], fleet.OutputOptions{
				FoldProgress: foldOutput,
				TailLines:    tailLines,
			})
			if err != nil {
				return err
			}
			return printJobInfo(cmd.OutOrStdout(), info)
		},
	}
	statusCmd.Flags().IntVar(&tailLines, "tail", 100, "show last N lines of stdout/stderr (0 = all)")
	statusCmd.Flags().BoolVar(&foldOutput, "fold-output", true, "collapse carriage-return progress bars and repeated lines")

	var waitSec int
	waitCmd := &cobra.Command{
		Use:               "wait <host> <job-id>",
		Short:             "Wait event-driven for a background job to finish (zero polling)",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: completeFirstArgHost,
		RunE: func(cmd *cobra.Command, args []string) error {
			orch, _, _, err := loadOrchestrator(cmd.Context(), *cfgPath, profile, true)
			if err != nil {
				return err
			}
			defer func() { _ = orch.Close() }()
			outOpts := fleet.OutputOptions{
				FoldProgress: foldOutput,
				TailLines:    tailLines,
			}
			var info fleet.JobInfo
			if waitSec > 0 {
				info, err = orch.WaitJob(cmd.Context(), args[0], args[1], waitSec, outOpts)
				if err != nil {
					return err
				}
			} else {
				for {
					info, err = orch.WaitJob(cmd.Context(), args[0], args[1], 60, outOpts)
					if err != nil {
						return err
					}
					if info.Status != fleet.JobRunning {
						break
					}
				}
			}
			return printJobInfo(cmd.OutOrStdout(), info)
		},
	}
	waitCmd.Flags().IntVar(&waitSec, "wait-sec", 0, "maximum seconds to wait (0 = wait until job finishes)")
	waitCmd.Flags().IntVar(&tailLines, "tail", 100, "show last N lines of stdout/stderr (0 = all)")
	waitCmd.Flags().BoolVar(&foldOutput, "fold-output", true, "collapse carriage-return progress bars and repeated lines")

	cancelCmd := &cobra.Command{
		Use:               "cancel <host> <job-id>",
		Short:             "Cancel a running background job",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: completeFirstArgHost,
		RunE: func(cmd *cobra.Command, args []string) error {
			orch, _, _, err := loadOrchestrator(cmd.Context(), *cfgPath, profile, true)
			if err != nil {
				return err
			}
			defer func() { _ = orch.Close() }()
			info, err := orch.CancelJob(cmd.Context(), args[0], args[1])
			if err != nil {
				return err
			}
			if asJSON {
				return writePrettyJSON(cmd.OutOrStdout(), info)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Cancelled job %s on %s (status=%s)\n", info.ID, info.NodeName, info.Status)
			return nil
		},
	}

	parent.AddCommand(listCmd, statusCmd, waitCmd, cancelCmd)
	return parent
}

func newShellCmd(cfgPath *string) *cobra.Command {
	var (
		host      string
		task      string
		profile   string
		dir       string
		noSync    bool
		noEnv     bool
		noPull    bool
		portSpecs []string
	)
	cmd := &cobra.Command{
		Use:   "shell",
		Short: "Open an interactive shell on the routed (or chosen) fleet host with synced workspace",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			ports, err := parsePortMappings(portSpecs)
			if err != nil {
				return err
			}

			orch, cfg, prf, err := loadOrchestrator(ctx, *cfgPath, profile, true)
			if err != nil {
				return err
			}
			defer func() { _ = orch.Close() }()

			combinedCtx, prefHost, wsDir := resolveProfileRunDefaults(prf, "", host, dir)
			if wsDir == "" {
				wsDir, err = os.Getwd()
				if err != nil {
					return fmt.Errorf("resolve working directory: %w", err)
				}
			}
			wsDir, err = filepath.Abs(wsDir)
			if err != nil {
				return fmt.Errorf("resolve workspace path: %w", err)
			}
			wsID := fleetsync.WorkspaceID(wsDir)

			dec, err := orch.RoutePreview(ctx, daemon.RunOptions{
				Task:          task,
				Command:       "interactive shell",
				Context:       combinedCtx,
				WorkspaceDir:  wsDir,
				PreferredHost: prefHost,
			})
			if err != nil {
				return err
			}
			node, ok := orch.Registry.Get(dec.TargetNode)
			if !ok {
				return fmt.Errorf("target node %q not found", dec.TargetNode)
			}

			fmt.Fprintf(cmd.ErrOrStderr(), "[fleet shell] %s (%s: %s)\n", node.Name, dec.Source, dec.Reason)

			if node.Local {
				sh := os.Getenv("SHELL")
				if sh == "" {
					sh = "/bin/sh"
				}
				c := exec.CommandContext(ctx, sh, "-l")
				c.Dir = wsDir
				c.Stdin = os.Stdin
				c.Stdout = os.Stdout
				c.Stderr = os.Stderr
				if err := c.Run(); err != nil {
					var ee *exec.ExitError
					if errors.As(err, &ee) {
						return &exitCodeError{code: ee.ExitCode()}
					}
					return err
				}
				return nil
			}

			preManifest := fleetsync.Options{
				ExtraIgnores:     cfg.Sync.ExtraIgnores,
				MaxFileSizeBytes: cfg.Sync.MaxFileSizeMB * 1024 * 1024,
			}
			var localSnap fleet.SyncManifest
			if !noSync {
				pushed, snap, err := orch.PushWorkspace(ctx, node, wsDir, wsID, preManifest)
				if err != nil {
					return fmt.Errorf("push workspace: %w", err)
				}
				localSnap = snap
				if len(pushed) > 0 {
					fmt.Fprintf(cmd.ErrOrStderr(), "[fleet shell] pushed %d file(s)\n", len(pushed))
				}
			}
			if !noEnv && cfg.Sync.AutoEnvEnsure {
				if tr, err := orch.Transports.Get(node.Transport); err == nil {
					if _, err := tr.EnsureEnv(ctx, node, wsID); err != nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "[fleet shell] env warning: %v\n", err)
					}
				}
			}
			if len(ports) > 0 {
				stopFwd, err := orch.StartPortForwarder(ctx, node, ports)
				if err != nil {
					return fmt.Errorf("start port forwarding: %w", err)
				}
				defer stopFwd()
				for _, pm := range ports {
					fmt.Fprintf(cmd.ErrOrStderr(), "[fleet shell] forwarding localhost:%d -> %s:%d\n", pm.LocalPort, node.Name, pm.RemotePort)
				}
			}

			sshTarget := node.Name
			for _, p := range cfg.Peers {
				if p.Name == node.Name {
					if p.SSHTarget != "" {
						sshTarget = p.SSHTarget
					} else if p.Transport == "ssh" && p.Address != "" {
						sshTarget = p.Address
					}
					break
				}
			}
			workRoot := node.Manifest.WorkRoot
			if workRoot == "" {
				workRoot = "$HOME/.cache/fleet/workspaces"
			}
			remoteDir := fmt.Sprintf("%s/%s", strings.TrimRight(workRoot, "/"), wsID)
			remoteCmd := fmt.Sprintf(`mkdir -p "%s" && cd "%s" && exec "${SHELL:-/bin/bash}" -l`, remoteDir, remoteDir)

			c := exec.CommandContext(ctx, "ssh", "-t", "--", sshTarget, remoteCmd)
			c.Stdin = os.Stdin
			c.Stdout = os.Stdout
			c.Stderr = os.Stderr
			runErr := c.Run()

			if !noSync && !noPull && cfg.Sync.PullBack {
				pulled, pullErr := orch.PullWorkspace(ctx, node, wsDir, wsID, localSnap)
				if pullErr != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "[fleet shell] warning: pull-back failed: %v\n", pullErr)
				} else if len(pulled) > 0 {
					fmt.Fprintf(cmd.ErrOrStderr(), "[fleet shell] pulled %d modified file(s) back\n", len(pulled))
				}
			}
			if runErr != nil {
				var ee *exec.ExitError
				if errors.As(runErr, &ee) {
					return &exitCodeError{code: ee.ExitCode()}
				}
				return runErr
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&host, "host", "auto", "target host name or auto")
	cmd.Flags().StringVar(&task, "task", "", "optional intent description for router")
	cmd.Flags().StringVar(&profile, "profile", os.Getenv("FLEET_PROFILE"), "optional named profile from config")
	cmd.Flags().StringVar(&dir, "dir", "", "workspace directory")
	cmd.Flags().BoolVar(&noSync, "no-sync", false, "skip workspace push/pull sync")
	cmd.Flags().BoolVar(&noEnv, "no-env", false, "skip declarative environment materialization")
	cmd.Flags().BoolVar(&noPull, "no-pull", false, "skip pulling modified files back after exiting shell")
	cmd.Flags().StringArrayVarP(&portSpecs, "port", "p", nil, "forward remote port to localhost (repeatable)")
	_ = cmd.RegisterFlagCompletionFunc("profile", completeProfiles(cfgPath))
	_ = cmd.RegisterFlagCompletionFunc("host", completeHosts(cfgPath, true, false, true))
	return cmd
}

func newForwardCmd(cfgPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "forward <host> <port|local:remote> [more...]",
		Short: "Forward one or more loopback ports from a remote fleet host to localhost",
		Args:  cobra.MinimumNArgs(2),
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if len(args) == 0 {
				return completeHosts(cfgPath, false, false, false)(cmd, args, toComplete)
			}
			return nil, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			hostName := args[0]
			mappings, err := parsePortMappings(args[1:])
			if err != nil {
				return err
			}

			orch, _, _, err := loadOrchestrator(ctx, *cfgPath, "", true)
			if err != nil {
				return err
			}
			defer func() { _ = orch.Close() }()

			node, ok := orch.Registry.Get(hostName)
			if !ok {
				return fmt.Errorf("unknown host %q (run `fleet devices`)", hostName)
			}
			if node.Local {
				return fmt.Errorf("%q is the local host; no forwarding needed", hostName)
			}

			stop, err := orch.StartPortForwarder(ctx, node, mappings)
			if err != nil {
				return err
			}
			defer stop()

			out := cmd.OutOrStdout()
			for _, pm := range mappings {
				fmt.Fprintf(out, "Forwarding http://127.0.0.1:%d -> %s:127.0.0.1:%d\n", pm.LocalPort, node.Name, pm.RemotePort)
			}
			_, _ = fmt.Fprintln(out, "Press Ctrl-C to stop.")
			<-ctx.Done()
			return nil
		},
	}
}
