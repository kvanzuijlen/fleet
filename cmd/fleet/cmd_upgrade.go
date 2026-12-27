package main

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/kvanzuijlen/fleet/internal/bootstrap"
	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/daemon"
	"github.com/kvanzuijlen/fleet/internal/probe"
	"github.com/kvanzuijlen/fleet/internal/release"
	"github.com/kvanzuijlen/fleet/internal/router"
	"github.com/kvanzuijlen/fleet/internal/version"
	"github.com/spf13/cobra"
)

func newSelfUpgradeCmd(cfgPath *string) *cobra.Command {
	var (
		targetVersion string
		repo          string
		checkOnly     bool
		force         bool
		withPeers     bool
		peerDownload  bool
		asJSON        bool
	)
	cmd := &cobra.Command{
		Use:   "self-upgrade",
		Short: "Check for updates and self-upgrade this fleet binary from GitHub Releases",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()
			rc := release.NewClient()
			if strings.TrimSpace(repo) != "" {
				rc.Repo = strings.TrimSpace(repo)
			}

			if checkOnly {
				chk, err := rc.CheckUpdate(ctx, true)
				if err != nil {
					return err
				}
				if asJSON {
					return writePrettyJSON(out, chk)
				}
				fmt.Fprintf(out, "Current version: %s\n", chk.CurrentVersion)
				fmt.Fprintf(out, "Latest release:  %s\n", chk.LatestVersion)
				if chk.ReleaseURL != "" {
					fmt.Fprintf(out, "Release URL:     %s\n", chk.ReleaseURL)
				}
				if chk.Outdated {
					fmt.Fprintln(out, "Status:          outdated — run `fleet self-upgrade` to update")
				} else {
					fmt.Fprintln(out, "Status:          up to date")
				}
				return nil
			}

			if rt := probe.DetectManagedRuntime(); rt != "" {
				return fmt.Errorf("self-upgrade disabled: this host is managed by %s (update via its add-on or container image instead)", rt)
			}

			res, err := rc.SelfUpgrade(ctx, release.SelfUpgradeOptions{
				TargetVersion: targetVersion,
				Force:         force,
			})
			if err != nil {
				return err
			}

			if asJSON {
				return writePrettyJSON(out, res)
			}
			if res.AlreadyUpToDate {
				fmt.Fprintf(out, "fleet is already up to date (%s at %s).\n", res.TargetVersion, res.ExecutablePath)
			} else {
				fmt.Fprintf(out, "Upgraded local fleet: %s -> %s (%s, sha256=%s)\n",
					res.PreviousVersion, res.TargetVersion, res.ExecutablePath, res.SHA256)
				if res.ReleaseURL != "" {
					fmt.Fprintf(out, "Release: %s\n", res.ReleaseURL)
				}
			}

			if withPeers {
				fmt.Fprintf(out, "\nUpgrading remote peers to %s...\n", res.TargetVersion)
				return runPeerUpgrade(ctx, out, *cfgPath, nil, true, false, force, peerDownload, res.TargetVersion, repo)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&targetVersion, "version", "", "install a specific GitHub release tag (e.g. v0.3.0; defaults to latest)")
	cmd.Flags().StringVar(&repo, "repo", "", "override GitHub repository (owner/repo; defaults to "+version.EffectiveRepo()+")")
	cmd.Flags().BoolVar(&checkOnly, "check", false, "only check if a newer release is available without modifying the binary")
	cmd.Flags().BoolVar(&force, "force", false, "reinstall even if already on the target release version")
	cmd.Flags().BoolVar(&withPeers, "peers", false, "also upgrade all remote fleet peers to the same release version")
	cmd.Flags().BoolVar(&peerDownload, "peer-download", false, "have each peer download the GitHub release directly instead of pushing from this machine")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	return cmd
}

func newUpgradeCmd(cfgPath *string) *cobra.Command {
	var useSystemd, viaSSH, force, includeSelf, peerDownload bool
	var targetVersion, repo string
	cmd := &cobra.Command{
		Use:               "upgrade [peer-name...]",
		Short:             "Upgrade remote fleet peers SSH-free via cached zstd push (with optional --self and --peer-download)",
		ValidArgsFunction: completeHosts(cfgPath, false, false, false),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()
			ver := strings.TrimSpace(targetVersion)

			if includeSelf {
				if rt := probe.DetectManagedRuntime(); rt != "" {
					fmt.Fprintf(out, "Skipping local --self upgrade (managed by %s — update via its add-on or container image instead).\n", rt)
				} else {
					rc := release.NewClient()
					if strings.TrimSpace(repo) != "" {
						rc.Repo = strings.TrimSpace(repo)
					}
					res, err := rc.SelfUpgrade(ctx, release.SelfUpgradeOptions{
						TargetVersion: ver,
						Force:         force,
					})
					if err != nil {
						return fmt.Errorf("self-upgrade failed: %w", err)
					}
					if res.AlreadyUpToDate {
						fmt.Fprintf(out, "Local fleet is already up to date (%s).\n", res.TargetVersion)
					} else {
						fmt.Fprintf(out, "Upgraded local fleet: %s -> %s (%s, sha256=%s)\n",
							res.PreviousVersion, res.TargetVersion, res.ExecutablePath, res.SHA256)
					}
					if ver == "" {
						ver = res.TargetVersion
					}
				}
			}

			return runPeerUpgrade(ctx, out, *cfgPath, args, useSystemd, viaSSH, force, peerDownload, ver, repo)
		},
	}
	cmd.Flags().BoolVar(&includeSelf, "self", false, "also self-upgrade the local fleet binary from GitHub Releases before upgrading peers")
	cmd.Flags().BoolVar(&peerDownload, "peer-download", false, "have each peer download the GitHub release directly instead of pushing from this machine")
	cmd.Flags().StringVar(&targetVersion, "version", "", "upgrade peers to an explicit GitHub release tag (e.g. v0.3.0; defaults to matching local version)")
	cmd.Flags().StringVar(&repo, "repo", "", "override GitHub repository (owner/repo) for release downloads")
	cmd.Flags().BoolVar(&useSystemd, "systemd", true, "use systemd --user service on Linux when available (SSH fallback)")
	cmd.Flags().BoolVar(&viaSSH, "ssh", false, "force SSH bootstrap upgrade instead of SSH-free POST /v1/upgrade")
	cmd.Flags().BoolVar(&force, "force", false, "upgrade even if the peer already reports the same binary SHA-256")
	return cmd
}

func runPeerUpgrade(ctx context.Context, out io.Writer, cfgPath string, peerArgs []string, useSystemd, viaSSH, force, peerDownload bool, targetVersion, repo string) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if len(cfg.Peers) == 0 {
		return fmt.Errorf("no remote peers configured in %s", cfgPath)
	}

	filter := make(map[string]bool, len(peerArgs))
	for _, name := range peerArgs {
		filter[name] = true
	}

	orch := daemon.NewOrchestrator(cfg, router.Options{})
	defer func() { _ = orch.Close() }()
	orch.Refresh(ctx)

	b := bootstrap.New("ssh", func(format string, a ...any) {
		fmt.Fprintf(out, "[upgrade] "+format+"\n", a...)
	})

	type peerOutcome struct {
		name      string
		transport string
		status    string
		detail    string
	}
	var outcomes []peerOutcome
	failed := 0
	recordFail := func(name, trName, msg string, err error) {
		failed++
		fmt.Fprintf(out, "error: %s %s failed: %v\n", msg, name, err)
		outcomes = append(outcomes, peerOutcome{name: name, transport: trName, status: "failed", detail: err.Error()})
	}

	for _, peer := range cfg.Peers {
		if len(filter) > 0 && !filter[peer.Name] {
			continue
		}
		if peer.Transport == "ssh" {
			fmt.Fprintf(out, "Skipping agentless SSH peer %q (no remote daemon installed).\n", peer.Name)
			outcomes = append(outcomes, peerOutcome{name: peer.Name, transport: "ssh", status: "skipped", detail: "agentless SSH peer"})
			continue
		}

		node, hasNode := orch.Registry.Get(peer.Name)
		if hasNode && node.Online && strings.TrimSpace(node.Manifest.ManagedRuntime) != "" {
			rt := strings.TrimSpace(node.Manifest.ManagedRuntime)
			fmt.Fprintf(out, "Skipping managed peer %q (running in %s — update via its add-on or container image instead).\n", peer.Name, rt)
			outcomes = append(outcomes, peerOutcome{name: peer.Name, transport: node.Transport, status: "skipped", detail: "managed by " + rt})
			continue
		}

		// Prefer SSH-free upgrade over the peer's active fleet transport (including tsnet/iroh failover).
		if !viaSSH && hasNode && node.Online {
			res, uErr := orch.UpgradePeer(ctx, peer.Name, daemon.UpgradePeerOptions{
				TargetVersion: targetVersion,
				Repo:          repo,
				Force:         force,
				PeerDownload:  peerDownload,
				ProgressOut:   out,
			})
			if uErr != nil {
				recordFail(peer.Name, node.Transport, "upgrade", uErr)
				continue
			}
			outcomes = append(outcomes, peerOutcome{
				name:      res.NodeName,
				transport: res.Transport,
				status:    res.Status,
				detail:    res.Detail,
			})
			continue
		}

		// SSH bootstrap fallback — preserve existing tsnet/iroh failover and version/repo flags.
		sshTarget := peer.SSHTarget
		if sshTarget == "" {
			sshTarget = peer.Name
		}
		port := 7420
		if u, err := url.Parse(peer.Address); err == nil && u.Port() != "" {
			if p, err := strconv.Atoi(u.Port()); err == nil {
				port = p
			}
		}
		enableTSNet := peer.Transport == "tsnet" || peer.FallbackTransport == "tsnet"
		enableIroh := peer.Transport == "iroh" || peer.FallbackTransport == "iroh"
		tsHost := ""
		if peer.Transport == "tsnet" {
			if u, err := url.Parse(peer.Address); err == nil {
				tsHost = u.Hostname()
			}
		} else if peer.FallbackTransport == "tsnet" {
			if u, err := url.Parse(peer.FallbackAddress); err == nil {
				tsHost = u.Hostname()
			}
		}

		fmt.Fprintf(out, "\n=== Upgrading %s (%s via ssh:%s) ===\n", peer.Name, peer.Transport, sshTarget)
		res, err := b.Run(ctx, bootstrap.Options{
			SSHTarget:     sshTarget,
			NodeName:      peer.Name,
			Transport:     peer.Transport,
			EnableTSNet:   enableTSNet,
			EnableIroh:    enableIroh,
			TSNetHost:     tsHost,
			Port:          port,
			Address:       peer.Address,
			Tags:          peer.Tags,
			UseSystemd:    useSystemd,
			TargetVersion: targetVersion,
			Repo:          repo,
			ConfigPath:    cfgPath,
		})
		if err != nil {
			recordFail(peer.Name, "ssh", "ssh upgrade", err)
			continue
		}
		status := "unverified"
		if res.Verified {
			status = "upgraded"
		}
		fmt.Fprintf(out, "Upgraded %q -> %s (%s)\n", res.NodeName, res.ServiceMode, status)
		outcomes = append(outcomes, peerOutcome{name: res.NodeName, transport: "ssh", status: status, detail: res.ServiceMode})
	}

	if len(outcomes) == 0 {
		return fmt.Errorf("no matching daemon peers found to upgrade")
	}

	if len(outcomes) > 1 {
		fmt.Fprintln(out, "\n=== Upgrade Summary ===")
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "PEER\tTRANSPORT\tSTATUS\tDETAIL")
		for _, o := range outcomes {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", o.name, o.transport, o.status, o.detail)
		}
		_ = w.Flush()
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d peer upgrade(s) failed", failed, len(outcomes))
	}
	return nil
}
