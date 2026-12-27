package main

import (
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/daemon"
	"github.com/kvanzuijlen/fleet/internal/fleet"
	"github.com/kvanzuijlen/fleet/internal/mcp"
	"github.com/kvanzuijlen/fleet/internal/release"
	"github.com/kvanzuijlen/fleet/internal/setupsync"
	"github.com/kvanzuijlen/fleet/internal/version"
	"github.com/spf13/cobra"
)

func newDevicesCmd(cfgPath *string) *cobra.Command {
	var asJSON bool
	var profile string
	cmd := &cobra.Command{
		Use:     "devices",
		Aliases: []string{"ls"},
		Short:   "List configured fleet devices, online status, GPUs, tags, and detected tools",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			orch, _, _, err := loadOrchestrator(cmd.Context(), *cfgPath, profile, false)
			if err != nil {
				return err
			}
			defer func() { _ = orch.Close() }()
			nodes := orch.Refresh(cmd.Context())

			out := cmd.OutOrStdout()
			if asJSON {
				return writePrettyJSON(out, nodes)
			}

			updateChk, _ := release.NewClient().CheckUpdate(cmd.Context(), false)

			latestRelease := ""
			if updateChk != nil {
				latestRelease = updateChk.LatestVersion
			}

			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "NAME\tSTATUS\tVERSION\tOS/ARCH\tTRANSPORT\tGPU\tTAGS\tTOOLS")
			anyPeerOutdated := false
			for _, n := range nodes {
				status := "offline"
				if n.Online {
					status = "online"
				}
				if n.Local {
					status += " (local)"
				}
				verCol, peerOutdated := formatDeviceVersion(n.Manifest, n.Local, n.Online, latestRelease, version.Version, version.Commit, version.Date)
				if peerOutdated {
					anyPeerOutdated = true
				}
				osArch := n.Manifest.OS
				if n.Manifest.Arch != "" {
					osArch += "/" + n.Manifest.Arch
				}
				var gpus []string
				for _, g := range n.Manifest.GPUs {
					gpus = append(gpus, g.Model)
				}
				tools := strings.Join(n.Manifest.Tools, ",")
				if len(tools) > 48 {
					tools = tools[:45] + "..."
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					n.Name, status, verCol, osArch, n.Transport, strings.Join(gpus, ","), strings.Join(n.Manifest.Tags, ","), tools)
			}
			if err := w.Flush(); err != nil {
				return err
			}
			if updateChk != nil && updateChk.Outdated {
				fmt.Fprintf(out, "\nUpdate available: %s -> %s (run `fleet self-upgrade --peers` to update local & peers)\n",
					updateChk.CurrentVersion, updateChk.LatestVersion)
			} else if anyPeerOutdated {
				fmt.Fprintln(out, "\nOne or more peers are running an older version — run `fleet upgrade` to sync them.")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	cmd.Flags().StringVar(&profile, "profile", os.Getenv("FLEET_PROFILE"), "optional named profile from config")
	_ = cmd.RegisterFlagCompletionFunc("profile", completeProfiles(cfgPath))
	return cmd
}

func formatDeviceVersion(m fleet.CapabilityManifest, isLocal, isOnline bool, latestRelease, localVer, localCommit, localDate string) (string, bool) {
	if !isOnline {
		return "", false
	}
	rawVer := strings.TrimSpace(m.Version)
	if rawVer == "" {
		rawVer = "unknown"
	}

	display := rawVer
	if !version.IsReleaseVersion(rawVer) && rawVer != "unknown" {
		switch {
		case strings.TrimSpace(m.Commit) != "":
			display = fmt.Sprintf("%s (%s)", rawVer, strings.TrimSpace(m.Commit))
		case strings.TrimSpace(m.BuildDate) != "":
			if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(m.BuildDate)); err == nil {
				display = fmt.Sprintf("%s (%s)", rawVer, ts.UTC().Format("2006-01-02 15:04"))
			}
		}
	}

	outdated := false
	if version.IsReleaseVersion(rawVer) {
		if version.IsReleaseVersion(localVer) && version.CompareSemver(rawVer, localVer) < 0 {
			outdated = true
		} else if latestRelease != "" && version.CompareSemver(rawVer, latestRelease) < 0 {
			outdated = true
		}
	} else if !isLocal {
		if rawVer == "unknown" {
			outdated = true
		} else if !version.IsReleaseVersion(localVer) {
			peerTS, peerErr := time.Parse(time.RFC3339, strings.TrimSpace(m.BuildDate))
			localTS, localErr := time.Parse(time.RFC3339, strings.TrimSpace(localDate))
			peerOK := peerErr == nil
			localOK := localErr == nil
			switch {
			case peerOK && localOK:
				if localTS.Sub(peerTS) > time.Minute {
					outdated = true
				}
			case localOK && !peerOK:
				outdated = true
			case strings.TrimSpace(localCommit) != "" && strings.TrimSpace(m.Commit) != "" && strings.TrimSpace(localCommit) != strings.TrimSpace(m.Commit):
				outdated = true
			}
		}
	}

	if outdated {
		display += " (outdated)"
	}
	return display, outdated && !isLocal && strings.TrimSpace(m.ManagedRuntime) == ""
}

func newTranscriptsCmd(cfgPath *string) *cobra.Command {
	var sources, host, profile string
	var dryRun, asJSON bool

	runTranscripts := func(cmd *cobra.Command, forceDryRun bool) error {
		orch, _, _, err := loadOrchestrator(cmd.Context(), *cfgPath, profile, true)
		if err != nil {
			return err
		}
		defer func() { _ = orch.Close() }()

		effectiveDryRun := dryRun || forceDryRun
		results, err := orch.SyncTranscripts(cmd.Context(), splitCSV(sources), host, effectiveDryRun)
		if err != nil {
			return err
		}

		out := cmd.OutOrStdout()
		if asJSON {
			return writePrettyJSON(out, results)
		}
		if len(results) == 0 {
			fmt.Fprintln(out, "No online remote peers available for transcript sync.")
			return nil
		}
		return printSyncResultsTable(out, results, effectiveDryRun)
	}

	parent := &cobra.Command{
		Use:   "transcripts",
		Short: "Multi-way additive sync for AI session transcripts (Claude Code, Antigravity, Codex)",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return runTranscripts(cmd, false) },
	}
	parent.PersistentFlags().StringVar(&sources, "source", "all", "comma-separated sources: all, claude, antigravity, codex")
	parent.PersistentFlags().StringVar(&host, "host", "all", "target peer name or 'all'")
	parent.PersistentFlags().StringVar(&profile, "profile", os.Getenv("FLEET_PROFILE"), "optional named profile to scope hosts")
	parent.PersistentFlags().BoolVarP(&dryRun, "dry-run", "n", false, "show what would be pushed/pulled without transferring files")
	parent.PersistentFlags().BoolVar(&asJSON, "json", false, "output JSON")
	_ = parent.RegisterFlagCompletionFunc("source", completeStaticCSV([]string{"all", "claude", "antigravity", "codex"}))
	_ = parent.RegisterFlagCompletionFunc("host", completeHosts(cfgPath, false, true, false))
	_ = parent.RegisterFlagCompletionFunc("profile", completeProfiles(cfgPath))

	syncCmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync AI session transcripts multi-way across online fleet peers",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return runTranscripts(cmd, false) },
	}
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Preview pending transcript sync changes across peers (dry-run)",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return runTranscripts(cmd, true) },
	}

	parent.AddCommand(syncCmd, statusCmd)
	return parent
}

func newSetupCmd(cfgPath *string) *cobra.Command {
	var (
		clients        string
		host           string
		profile        string
		includeMCP     bool
		includeSkills  bool
		includeAll     bool
		noProfiles     bool
		noPeers        bool
		httpOnly       bool
		includeSecrets bool
		bridgeClients  bool
		dryRun         bool
		asJSON         bool
	)

	runFleetSetup := func(cmd *cobra.Command, forceDryRun bool) error {
		orch, cfg, _, err := loadOrchestrator(cmd.Context(), *cfgPath, profile, true)
		if err != nil {
			return err
		}
		defer func() { _ = orch.Close() }()

		res, err := orch.SyncSetup(cmd.Context(), daemon.SetupSyncOptions{
			Clients:         splitCSV(clients),
			TargetHost:      host,
			ConfigPath:      *cfgPath,
			IncludeMCP:      includeMCP || includeAll,
			IncludeSkills:   includeSkills || includeAll,
			IncludeProfiles: !noProfiles,
			IncludePeers:    !noPeers,
			IncludeHTTP:     true,
			IncludeStdio:    !httpOnly,
			IncludeSecrets:  includeSecrets,
			BridgeClients:   bridgeClients,
			DryRun:          dryRun || forceDryRun,
		})
		if err != nil {
			return err
		}

		out := cmd.OutOrStdout()
		if asJSON {
			return writePrettyJSON(out, res)
		}

		printed := false
		sep := func() {
			if printed {
				fmt.Fprintln(out)
			}
			printed = true
		}

		if res.BridgeReport != nil {
			sep()
			printBridgeReport(out, *res.BridgeReport)
		}

		if len(res.LocalMCP) > 0 || len(res.PeerMCP) > 0 {
			sep()
			modeLabel := "MCP Sync"
			if res.DryRun {
				modeLabel = "MCP Sync (dry-run)"
			}
			fmt.Fprintf(out, "=== %s ===\n", modeLabel)
			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "HOST\tCLIENT\tADDED\tUPDATED\tUNCHANGED\tNOTES")
			for _, mr := range res.LocalMCP {
				fmt.Fprintf(w, "%s (local)\t%s\t%d\t%d\t%d\t%s\n",
					cfg.NodeName, mr.Client, len(mr.Added), len(mr.Updated), len(mr.Unchanged), formatMergeNotes(mr))
			}
			for _, pm := range res.PeerMCP {
				if pm.Error != "" {
					fmt.Fprintf(w, "%s\t-\t0\t0\t0\terror: %s\n", pm.NodeName, pm.Error)
					continue
				}
				for _, mr := range pm.Reports {
					fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t%s\n",
						pm.NodeName, mr.Client, len(mr.Added), len(mr.Updated), len(mr.Unchanged), formatMergeNotes(mr))
				}
			}
			_ = w.Flush()
		}

		if len(res.SkillSync) > 0 {
			sep()
			fmt.Fprintln(out, "=== Skills & Rules Sync ===")
			_ = printSyncResultsTable(out, res.SkillSync, res.DryRun)
		}

		if res.LocalProfiles != nil || len(res.PeerProfiles) > 0 {
			sep()
			modeLabel := "Profiles Sync (profiles.json)"
			if res.DryRun {
				modeLabel = "Profiles Sync (profiles.json, dry-run)"
			}
			fmt.Fprintf(out, "=== %s ===\n", modeLabel)
			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "HOST\tADDED\tUPDATED\tUNCHANGED\tNOTES")
			formatProfNotes := func(pr setupsync.ProfileMergeReport) string {
				var notes []string
				if pr.Error != "" {
					notes = append(notes, "error: "+pr.Error)
				}
				if len(pr.Added) > 0 {
					notes = append(notes, "added=["+strings.Join(pr.Added, ",")+"]")
				}
				if len(pr.Updated) > 0 {
					notes = append(notes, "updated=["+strings.Join(pr.Updated, ",")+"]")
				}
				if len(pr.RedactedKeys) > 0 {
					notes = append(notes, fmt.Sprintf("%d secret(s) redacted", len(pr.RedactedKeys)))
				}
				if len(notes) == 0 {
					return "in sync"
				}
				return strings.Join(notes, "; ")
			}
			if res.LocalProfiles != nil {
				lp := *res.LocalProfiles
				fmt.Fprintf(w, "%s (local)\t%d\t%d\t%d\t%s\n",
					cfg.NodeName, len(lp.Added), len(lp.Updated), len(lp.Unchanged), formatProfNotes(lp))
			}
			for _, pp := range res.PeerProfiles {
				fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%s\n",
					pp.NodeName, len(pp.Added), len(pp.Updated), len(pp.Unchanged), formatProfNotes(pp))
			}
			_ = w.Flush()
		}

		if res.LocalPeers != nil || len(res.PeerPeers) > 0 {
			sep()
			modeLabel := "Peers Mesh Sync (peers.json)"
			if res.DryRun {
				modeLabel = "Peers Mesh Sync (peers.json, dry-run)"
			}
			fmt.Fprintf(out, "=== %s ===\n", modeLabel)
			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "HOST\tADDED\tUPDATED\tUNCHANGED\tNOTES")
			formatPeerNotes := func(pr setupsync.PeerMergeReport) string {
				var notes []string
				if pr.Error != "" {
					notes = append(notes, "error: "+pr.Error)
				}
				if len(pr.Added) > 0 {
					notes = append(notes, "added=["+strings.Join(pr.Added, ",")+"]")
				}
				if len(pr.Updated) > 0 {
					notes = append(notes, "updated=["+strings.Join(pr.Updated, ",")+"]")
				}
				if len(notes) == 0 {
					return "in sync"
				}
				return strings.Join(notes, "; ")
			}
			if res.LocalPeers != nil {
				lp := *res.LocalPeers
				fmt.Fprintf(w, "%s (local)\t%d\t%d\t%d\t%s\n",
					cfg.NodeName, len(lp.Added), len(lp.Updated), len(lp.Unchanged), formatPeerNotes(lp))
			}
			for _, pp := range res.PeerPeers {
				fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%s\n",
					pp.NodeName, len(pp.Added), len(pp.Updated), len(pp.Unchanged), formatPeerNotes(pp))
			}
			_ = w.Flush()
		}
		return nil
	}

	parent := &cobra.Command{
		Use:   "setup",
		Short: "Sync fleet peers.json & profiles.json across hosts (plus opt-in --mcp and --skills for AI clients)",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return runFleetSetup(cmd, false) },
	}
	parent.PersistentFlags().StringVar(&clients, "clients", "agy,claude,codex", "comma-separated AI clients when --mcp is enabled: agy, claude, codex")
	parent.PersistentFlags().StringVar(&host, "host", "all", "target peer name or 'all'")
	parent.PersistentFlags().StringVar(&profile, "profile", os.Getenv("FLEET_PROFILE"), "optional named profile to scope hosts")
	parent.PersistentFlags().BoolVar(&includeMCP, "mcp", false, "opt-in: also sync third-party AI client MCP server configs (agy, claude, codex)")
	parent.PersistentFlags().BoolVar(&includeSkills, "skills", false, "opt-in: also sync AI client skills & rules (~/.agents/skills, ~/.claude/skills, ~/.claude/CLAUDE.md, ~/.gemini/config/skills)")
	parent.PersistentFlags().BoolVar(&includeAll, "all", false, "sync everything: fleet peers.json & profiles.json plus --mcp and --skills")
	parent.PersistentFlags().BoolVar(&noProfiles, "no-profiles", false, "skip portable fleet profiles sync (~/.config/fleet/profiles.json)")
	parent.PersistentFlags().BoolVar(&noPeers, "no-peers", false, "skip token-free peer mesh sync (~/.config/fleet/peers.json)")
	parent.PersistentFlags().BoolVar(&httpOnly, "http-only", false, "only sync HTTP/URL MCP servers (skip stdio servers)")
	parent.PersistentFlags().BoolVar(&includeSecrets, "include-secrets", false, "opt-in: copy inline API keys/tokens (redacted to __FLEET_REDACTED__ by default)")
	parent.PersistentFlags().BoolVar(&bridgeClients, "bridge-clients", false, "also bridge MCP servers & skills locally across selected clients (e.g. agy <-> claude)")
	parent.PersistentFlags().BoolVarP(&dryRun, "dry-run", "n", false, "preview changes without modifying any files")
	parent.PersistentFlags().BoolVar(&asJSON, "json", false, "output JSON")
	_ = parent.RegisterFlagCompletionFunc("clients", completeStaticCSV([]string{"agy", "claude", "codex"}))
	_ = parent.RegisterFlagCompletionFunc("host", completeHosts(cfgPath, false, true, false))
	_ = parent.RegisterFlagCompletionFunc("profile", completeProfiles(cfgPath))

	syncCmd := &cobra.Command{
		Use:   "sync",
		Short: "Multi-way sync fleet peers.json & profiles.json across online peers (add --mcp / --skills / --all for AI clients)",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return runFleetSetup(cmd, false) },
	}
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Preview pending setup sync changes across peers (dry-run)",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return runFleetSetup(cmd, true) },
	}

	var bridgeClientsList string
	var bridgeNoSkills bool
	bridgeCmd := &cobra.Command{
		Use:   "bridge",
		Short: "Bridge MCP servers and skills locally between AI clients (e.g. agy <-> claude)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			orch, _, _, err := loadOrchestrator(cmd.Context(), *cfgPath, "", false)
			if err != nil {
				return err
			}
			defer func() { _ = orch.Close() }()

			targetClients := bridgeClientsList
			if !cmd.Flags().Changed("clients") && parent.PersistentFlags().Changed("clients") {
				targetClients = clients
			}
			expOpts := setupsync.ExportOptions{
				IncludeHTTP:    true,
				IncludeStdio:   !httpOnly,
				IncludeSecrets: includeSecrets,
			}
			rep, err := orch.BridgeLocalSetup(splitCSV(targetClients), expOpts, !bridgeNoSkills, dryRun)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				return writePrettyJSON(out, rep)
			}
			printBridgeReport(out, rep)
			return nil
		},
	}
	bridgeCmd.Flags().StringVar(&bridgeClientsList, "clients", "agy,claude", "comma-separated AI clients to bridge locally")
	bridgeCmd.Flags().BoolVar(&bridgeNoSkills, "no-skills", false, "skip bridging skills locally (only bridge MCP configs)")
	_ = bridgeCmd.RegisterFlagCompletionFunc("clients", completeStaticCSV([]string{"agy", "claude", "codex"}))

	parent.AddCommand(syncCmd, statusCmd, bridgeCmd)
	return parent
}

func newInstallMCPCmd(cfgPath *string) *cobra.Command {
	var (
		clientList  string
		serverName  string
		binaryPath  string
		profile     string
		allowHosts  string
		denyHosts   string
		allowTags   string
		defaultHost string
		ctxHint     string
		httpURL     string
		token       string
		dryRun      bool
		asJSON      bool
	)
	cmd := &cobra.Command{
		Use:   "install-mcp",
		Short: "Register the fleet MCP server in Antigravity, Claude Code, Codex, and/or Cursor",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			paths, err := setupsync.DefaultClientPaths()
			if err != nil {
				return err
			}
			reports, err := setupsync.InstallFleetMCP(splitCSV(clientList), paths, setupsync.InstallMCPOptions{
				ServerName:  serverName,
				BinaryPath:  binaryPath,
				Profile:     profile,
				AllowHosts:  allowHosts,
				DenyHosts:   denyHosts,
				AllowTags:   allowTags,
				DefaultHost: defaultHost,
				Context:     ctxHint,
				HTTPURL:     httpURL,
				Token:       token,
				DryRun:      dryRun,
			})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				return writePrettyJSON(out, reports)
			}

			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "CLIENT\tCONFIG\tSTATUS")
			for _, mr := range reports {
				status := "unchanged"
				switch {
				case mr.Error != "":
					status = "error: " + mr.Error
				case len(mr.Added) > 0:
					status = "installed"
					if dryRun {
						status = "would install"
					}
				case len(mr.Updated) > 0:
					status = "updated"
					if dryRun {
						status = "would update"
					}
				}
				fmt.Fprintf(w, "%s\t%s\t%s\n", mr.Client, setupsync.ConfigPathForClient(mr.Client, paths), status)
			}
			return w.Flush()
		},
	}
	cmd.Flags().StringVar(&clientList, "client", "", "comma-separated AI clients: agy, claude, codex, cursor, or all (required)")
	cmd.Flags().StringVar(&serverName, "name", "fleet", "MCP server entry name (e.g. fleet or fleet-work)")
	cmd.Flags().StringVar(&binaryPath, "binary", "", "fleet binary path (defaults to `fleet` if on PATH)")
	cmd.Flags().StringVar(&profile, "profile", "", "optional named profile to pin (--profile <name>)")
	cmd.Flags().StringVar(&allowHosts, "allow-hosts", "", "optional comma-separated peers allowed for this MCP entry")
	cmd.Flags().StringVar(&denyHosts, "deny-hosts", "", "optional comma-separated peers hidden from this MCP entry")
	cmd.Flags().StringVar(&allowTags, "allow-tags", "", "optional comma-separated required peer tags")
	cmd.Flags().StringVar(&defaultHost, "default-host", "", "optional default preferred host")
	cmd.Flags().StringVar(&ctxHint, "context", "", "optional static routing context")
	cmd.Flags().StringVar(&httpURL, "url", "", "optional Streamable HTTP MCP URL (e.g. http://hassio.local:7420/mcp) instead of stdio")
	cmd.Flags().StringVar(&token, "token", "", "optional Bearer token for --url")
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "preview changes without writing config files")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	_ = cmd.MarkFlagRequired("client")
	_ = cmd.RegisterFlagCompletionFunc("client", completeStaticCSV([]string{"agy", "claude", "codex", "cursor", "all"}))
	_ = cmd.RegisterFlagCompletionFunc("profile", completeProfiles(cfgPath))
	_ = cmd.RegisterFlagCompletionFunc("allow-hosts", completeHostCSV(cfgPath))
	_ = cmd.RegisterFlagCompletionFunc("deny-hosts", completeHostCSV(cfgPath))
	_ = cmd.RegisterFlagCompletionFunc("allow-tags", completeTagCSV(cfgPath))
	_ = cmd.RegisterFlagCompletionFunc("default-host", completeHosts(cfgPath, false, false, true))
	return cmd
}

func newMCPCmd(cfgPath *string) *cobra.Command {
	var (
		profile        string
		allowHosts     string
		denyHosts      string
		allowTags      string
		defaultHost    string
		ctxHint        string
		workspaceDir   string
		routerMode     string
		routerModel    string
		routerEndpoint string
		forwardEnv     string
		envPairs       []string
	)
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run the stdio MCP server for Antigravity, Claude Code, and other MCP clients",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(*cfgPath)
			if err != nil {
				return err
			}
			extraEnv := make(map[string]string)
			for _, kv := range envPairs {
				k, v, ok := strings.Cut(kv, "=")
				if ok && strings.TrimSpace(k) != "" {
					extraEnv[strings.TrimSpace(k)] = v
				}
			}

			opts := mcp.Options{
				ConfigPath: *cfgPath,
				Profile:    strings.TrimSpace(profile),
				Overlay: config.ProfileConfig{
					AllowHosts:     splitCSV(allowHosts),
					DenyHosts:      splitCSV(denyHosts),
					AllowTags:      splitCSV(allowTags),
					DefaultHost:    strings.TrimSpace(defaultHost),
					Context:        strings.TrimSpace(ctxHint),
					WorkspaceDir:   strings.TrimSpace(workspaceDir),
					RouterMode:     strings.TrimSpace(routerMode),
					RouterModel:    strings.TrimSpace(routerModel),
					RouterEndpoint: strings.TrimSpace(routerEndpoint),
					ForwardEnv:     splitCSV(forwardEnv),
					Env:            extraEnv,
				},
			}

			srv, err := mcp.NewServerWithOptions(cfg, opts, os.Stdin, os.Stdout)
			if err != nil {
				return err
			}
			defer func() { _ = srv.Close() }()
			return srv.Serve(cmd.Context())
		},
	}
	cmd.Flags().StringVar(&profile, "profile", os.Getenv("FLEET_PROFILE"), "named profile from config (e.g. work, personal)")
	cmd.Flags().StringVar(&allowHosts, "allow-hosts", os.Getenv("FLEET_ALLOW_HOSTS"), "comma-separated peer names allowed for this MCP server")
	cmd.Flags().StringVar(&denyHosts, "deny-hosts", os.Getenv("FLEET_DENY_HOSTS"), "comma-separated peer names hidden from this MCP server")
	cmd.Flags().StringVar(&allowTags, "allow-tags", os.Getenv("FLEET_ALLOW_TAGS"), "comma-separated tags required for remote peers")
	cmd.Flags().StringVar(&defaultHost, "default-host", os.Getenv("FLEET_DEFAULT_HOST"), "default preferred host when host is omitted")
	cmd.Flags().StringVar(&ctxHint, "context", os.Getenv("FLEET_CONTEXT"), "extra routing context injected into every route/run call")
	cmd.Flags().StringVar(&workspaceDir, "workspace-dir", os.Getenv("FLEET_WORKSPACE_DIR"), "default workspace directory")
	cmd.Flags().StringVar(&routerMode, "router-mode", os.Getenv("FLEET_ROUTER_MODE"), "override router.mode")
	cmd.Flags().StringVar(&routerModel, "router-model", os.Getenv("FLEET_ROUTER_MODEL"), "override router.model")
	cmd.Flags().StringVar(&routerEndpoint, "router-endpoint", os.Getenv("FLEET_ROUTER_ENDPOINT"), "override router.endpoint")
	cmd.Flags().StringVar(&forwardEnv, "forward-env", os.Getenv("FLEET_FORWARD_ENV"), "comma-separated host env var names to forward ephemerally")
	cmd.Flags().StringArrayVar(&envPairs, "env", nil, "static ephemeral KEY=VALUE env var injected into commands (repeatable)")
	_ = cmd.RegisterFlagCompletionFunc("profile", completeProfiles(cfgPath))
	_ = cmd.RegisterFlagCompletionFunc("allow-hosts", completeHostCSV(cfgPath))
	_ = cmd.RegisterFlagCompletionFunc("deny-hosts", completeHostCSV(cfgPath))
	_ = cmd.RegisterFlagCompletionFunc("allow-tags", completeTagCSV(cfgPath))
	_ = cmd.RegisterFlagCompletionFunc("default-host", completeHosts(cfgPath, false, false, true))
	_ = cmd.RegisterFlagCompletionFunc("router-mode", func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		return []string{"auto", "rules", "sampling", "systemone", "jev", "local", "gemini", "anthropic", "openai", "openai-compat"}, cobra.ShellCompDirectiveNoFileComp
	})
	return cmd
}
