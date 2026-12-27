package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kvanzuijlen/fleet/internal/bootstrap"
	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/release"
	"github.com/kvanzuijlen/fleet/internal/transport"
	"github.com/spf13/cobra"
)

func main() {
	os.Exit(run())
}

func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	root := newRootCmd()
	if err := root.ExecuteContext(ctx); err != nil {
		var ec *exitCodeError
		if errors.As(err, &ec) {
			if ec.err != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", ec.err)
			}
			return ec.code
		}
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

func newRootCmd() *cobra.Command {
	cfgPath := config.DefaultConfigPath()

	root := &cobra.Command{
		Use:   "fleet",
		Short: "Cross-host AI device fleet router, executor, and MCP server",
		Long: `fleet — Cross-host AI device fleet router, executor, and MCP server.

Route commands across macOS and Linux hosts over LAN, SSH, embedded Tailscale (tsnet),
or Iroh P2P, with automatic workspace sync, declarative environment bootstrap,
multi-way transcript convergence, and opt-in MCP/skills syncing.

Environment variables:
  FLEET_CONFIG       Path to config JSON (default ~/.config/fleet/config.json)
  FLEET_PROFILE      Default named profile (e.g. work, personal)
  JEV_API_KEY        Optional: TypeSafe AI Jev System One router key
  GEMINI_API_KEY     Optional: Gemini Flash router key
  ANTHROPIC_API_KEY  Optional: Claude Haiku router key
  OPENAI_API_KEY     Optional: OpenAI / OpenAI-compatible router key`,
		Version:       versionString(),
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.PersistentFlags().StringVarP(&cfgPath, "config", "c", config.DefaultConfigPath(), "config file path")

	root.AddCommand(
		newInitCmd(&cfgPath),
		newJoinCmd(&cfgPath),
		newBootstrapCmd(&cfgPath),
		newUpgradeCmd(&cfgPath),
		newSelfUpgradeCmd(&cfgPath),
		newDiscoverCmd(),
		newDaemonCmd(&cfgPath),
		newDevicesCmd(&cfgPath),
		newRouteCmd(&cfgPath),
		newRunCmd(&cfgPath),
		newJobsCmd(&cfgPath),
		newShellCmd(&cfgPath),
		newForwardCmd(&cfgPath),
		newTranscriptsCmd(&cfgPath),
		newSetupCmd(&cfgPath),
		newInstallMCPCmd(&cfgPath),
		newTSNetLoginCmd(&cfgPath),
		newVersionCmd(),
		newMCPCmd(&cfgPath),
	)

	return root
}

func newVersionCmd() *cobra.Command {
	var checkNow bool
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Show version, compiled feature flags, and whether a newer GitHub release is available",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "fleet %s\n", versionString())
			chk, err := release.NewClient().CheckUpdate(cmd.Context(), checkNow)
			if err != nil || chk == nil {
				return
			}
			if chk.Outdated {
				fmt.Fprintf(out, "Update available: %s -> %s (run `fleet self-upgrade`)\n", chk.CurrentVersion, chk.LatestVersion)
				if chk.ReleaseURL != "" {
					fmt.Fprintf(out, "Release notes:    %s\n", chk.ReleaseURL)
				}
			} else if checkNow && chk.LatestVersion != "" {
				fmt.Fprintf(out, "Latest GitHub release: %s\n", chk.LatestVersion)
			}
		},
	}
	cmd.Flags().BoolVar(&checkNow, "check", false, "bypass 24h cache and query GitHub Releases immediately")
	return cmd
}

func newInitCmd(cfgPath *string) *cobra.Command {
	var name, tags string
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize local fleet config and generate a daemon bearer token",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(*cfgPath)
			if err != nil {
				return err
			}
			if name != "" {
				cfg.NodeName = name
			}
			if tags != "" {
				cfg.Tags = splitCSV(tags)
			}
			if cfg.Daemon.Token == "" {
				tok, err := config.GenerateToken()
				if err != nil {
					return err
				}
				cfg.Daemon.Token = tok
			}
			if err := config.Save(*cfgPath, cfg); err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Initialized fleet config at %s\n", *cfgPath)
			fmt.Fprintf(out, "  Node name: %s\n", cfg.NodeName)
			fmt.Fprintf(out, "  Listen:    %s\n", cfg.Daemon.ListenAddr)
			fmt.Fprintf(out, "  Join URI:  fleet://%s@<this-host-ip>:7420?name=%s&transport=lan\n", cfg.Daemon.Token, url.QueryEscape(cfg.NodeName))
			fmt.Fprintln(out, "\nStart the daemon on remote hosts with `fleet daemon`, or add SSH hosts via:")
			fmt.Fprintln(out, "  fleet join linux-gpu linux-gpu --transport ssh --tags gpu,linux")
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "local node name (defaults to hostname)")
	cmd.Flags().StringVar(&tags, "tags", "", "comma-separated tags (e.g. apple,laptop or gpu,linux)")
	_ = cmd.RegisterFlagCompletionFunc("tags", completeTagCSV(cfgPath))
	return cmd
}

func newJoinCmd(cfgPath *string) *cobra.Command {
	var tr, fallbackTr, fallbackAddr, token, tags, osHint, workRoot string
	cmd := &cobra.Command{
		Use:   "join (<name> <address> | fleet://<token>@<host:port>?name=<name>)",
		Short: "Register a remote peer in the local fleet config",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(*cfgPath)
			if err != nil {
				return err
			}

			var peer config.PeerConfig
			if strings.HasPrefix(args[0], "fleet://") {
				u, err := url.Parse(args[0])
				if err != nil {
					return fmt.Errorf("parse join URI: %w", err)
				}
				if u.Host == "" {
					return fmt.Errorf("join URI missing host: %q", args[0])
				}
				q := u.Query()
				pName := q.Get("name")
				if pName == "" {
					pName = u.Hostname()
				}
				pTr := q.Get("transport")
				if pTr == "" {
					pTr = tr
				}
				pFbTr := q.Get("fallback_transport")
				if pFbTr == "" {
					pFbTr = fallbackTr
				}
				pFbAddr := q.Get("fallback_address")
				if pFbAddr == "" {
					pFbAddr = fallbackAddr
				}
				pTok := token
				if u.User != nil && u.User.Username() != "" {
					pTok = u.User.Username()
				}
				peer = config.PeerConfig{
					Name:              pName,
					Transport:         pTr,
					Address:           "http://" + u.Host,
					FallbackTransport: strings.TrimSpace(pFbTr),
					FallbackAddress:   strings.TrimSpace(pFbAddr),
					Token:             pTok,
					Tags:              splitCSV(tags),
					OSHint:            osHint,
					WorkRoot:          workRoot,
				}
			} else {
				if len(args) < 2 {
					return fmt.Errorf("expected <name> <address>")
				}
				peer = config.PeerConfig{
					Name:              args[0],
					Transport:         tr,
					Address:           args[1],
					FallbackTransport: strings.TrimSpace(fallbackTr),
					FallbackAddress:   strings.TrimSpace(fallbackAddr),
					Token:             token,
					Tags:              splitCSV(tags),
					OSHint:            osHint,
					WorkRoot:          workRoot,
				}
			}

			if (peer.FallbackTransport == "") != (peer.FallbackAddress == "") {
				return fmt.Errorf("--fallback-transport and --fallback-address must be specified together")
			}

			cfg.UpsertPeer(peer)
			if err := config.Save(*cfgPath, cfg); err != nil {
				return err
			}
			if peer.FallbackTransport != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "Registered peer %q (%s @ %s, fallback %s @ %s) in %s\n",
					peer.Name, peer.Transport, peer.Address, peer.FallbackTransport, peer.FallbackAddress, *cfgPath)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "Registered peer %q (%s @ %s) in %s\n", peer.Name, peer.Transport, peer.Address, *cfgPath)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&tr, "transport", "lan", "transport: lan, ssh, tailscale, tsnet, iroh")
	cmd.Flags().StringVar(&fallbackTr, "fallback-transport", "", "optional failover transport (e.g. tsnet, iroh, tailscale)")
	cmd.Flags().StringVar(&fallbackAddr, "fallback-address", "", "optional failover address (e.g. http://host-fleet:7420)")
	cmd.Flags().StringVar(&token, "token", "", "peer bearer token")
	cmd.Flags().StringVar(&tags, "tags", "", "comma-separated tags")
	cmd.Flags().StringVar(&osHint, "os", "", "optional OS hint (darwin, linux)")
	cmd.Flags().StringVar(&workRoot, "work-root", "", "optional remote workspace cache path")
	transportChoices := func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		return []string{"lan", "ssh", "tailscale", "tsnet", "iroh"}, cobra.ShellCompDirectiveNoFileComp
	}
	_ = cmd.RegisterFlagCompletionFunc("transport", transportChoices)
	_ = cmd.RegisterFlagCompletionFunc("fallback-transport", transportChoices)
	_ = cmd.RegisterFlagCompletionFunc("tags", completeTagCSV(cfgPath))
	_ = cmd.RegisterFlagCompletionFunc("os", func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		return []string{"linux", "darwin"}, cobra.ShellCompDirectiveNoFileComp
	})
	return cmd
}

func newBootstrapCmd(cfgPath *string) *cobra.Command {
	var (
		name         string
		tr           string
		enableTSNet  bool
		enableIroh   bool
		tsHostname   string
		tsControlURL string
		port         int
		addr         string
		tags         string
		useSystemd   bool
		binPath      string
		skipVerify   bool
	)
	cmd := &cobra.Command{
		Use:               "bootstrap <ssh-target>",
		Short:             "Install, configure, and start fleet daemon on a remote host over SSH",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeSSHHosts,
		RunE: func(cmd *cobra.Command, args []string) error {
			b := bootstrap.New("ssh", func(format string, a ...any) {
				fmt.Fprintf(cmd.OutOrStdout(), "[bootstrap] "+format+"\n", a...)
			})
			res, err := b.Run(cmd.Context(), bootstrap.Options{
				SSHTarget:       args[0],
				NodeName:        name,
				Transport:       tr,
				EnableTSNet:     enableTSNet,
				EnableIroh:      enableIroh,
				TSNetHost:       tsHostname,
				TSNetControlURL: tsControlURL,
				Port:            port,
				Address:         addr,
				Tags:            splitCSV(tags),
				UseSystemd:      useSystemd,
				BinaryPath:      binPath,
				ConfigPath:      *cfgPath,
				SkipVerify:      skipVerify,
			})
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "\nBootstrapped %q (%s/%s)\n", res.NodeName, res.RemoteOS, res.RemoteArch)
			fmt.Fprintf(out, "  Primary:   %s (%s)\n", res.Transport, res.Address)
			if res.FallbackTransport != "" {
				fmt.Fprintf(out, "  Fallback:  %s (%s)\n", res.FallbackTransport, res.FallbackAddress)
			}
			fmt.Fprintf(out, "  Service:   %s\n", res.ServiceMode)
			if res.TSNetEnabled {
				if res.TSNetControlURL != "" {
					fmt.Fprintf(out, "  Control:   %s (Headscale)\n", res.TSNetControlURL)
				}
				switch {
				case res.TSNetIP != "":
					fmt.Fprintf(out, "  TSNet:     connected (%s, %s)\n", res.FallbackAddress, res.TSNetIP)
				case res.TSNetAuthURL != "":
					fmt.Fprintf(out, "  TSNet:     open once to authorize %q on your Tailnet:\n             %s\n", res.NodeName, res.TSNetAuthURL)
				case res.TSNetAuthKeySent:
					_, _ = fmt.Fprintln(out, "  TSNet:     enabled (TS_AUTHKEY provisioned to ~/.config/fleet/tsnet.env)")
				default:
					fmt.Fprintf(out, "  TSNet:     enabled (check `ssh %s journalctl --user -u fleet -n 30`)\n", args[0])
				}
			}
			if res.IrohEnabled {
				if res.IrohTicket != "" {
					fmt.Fprintf(out, "  Iroh P2P:  connected (%s)\n", res.IrohTicket)
				} else {
					fmt.Fprintf(out, "  Iroh P2P:  enabled (check `ssh %s journalctl --user -u fleet -n 30` for ticket)\n", args[0])
				}
			}
			if res.Verified && res.Manifest != nil {
				fmt.Fprintf(out, "  Status:    online & verified (%d tools detected)\n", len(res.Manifest.Tools))
			} else if res.VerifyErr != "" {
				fmt.Fprintf(out, "  Status:    registered, but live probe failed (%s)\n", res.VerifyErr)
				fmt.Fprintln(out, "             Check firewall/port or try --transport tailscale / --address.")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "peer name (defaults to SSH host)")
	cmd.Flags().StringVar(&tr, "transport", "lan", "primary transport: lan, tailscale, tsnet, or iroh")
	cmd.Flags().BoolVar(&enableTSNet, "tsnet", false, "enable embedded Tailscale tsnet on remote daemon with automatic LAN->tsnet failover")
	cmd.Flags().BoolVar(&enableIroh, "iroh", false, "enable pure-P2P Iroh (dumbpipe) on remote daemon with automatic LAN->iroh failover")
	cmd.Flags().StringVar(&tsHostname, "tsnet-hostname", "", "Tailnet hostname for embedded tsnet (defaults to <name>-fleet)")
	cmd.Flags().StringVar(&tsControlURL, "tsnet-control-url", "", "optional self-hosted Headscale control server URL (e.g. https://headscale.example.com)")
	cmd.Flags().IntVar(&port, "port", 7420, "remote fleet daemon port")
	cmd.Flags().StringVar(&addr, "address", "", "explicit peer URL override (e.g. http://192.168.1.50:7420)")
	cmd.Flags().StringVar(&tags, "tags", "", "comma-separated tags (e.g. linux,gpu)")
	cmd.Flags().BoolVar(&useSystemd, "systemd", true, "install & enable systemd --user service on Linux when available")
	cmd.Flags().StringVar(&binPath, "binary", "", "explicit binary path (auto-detected or cross-compiled if omitted)")
	cmd.Flags().BoolVar(&skipVerify, "skip-verify", false, "skip live /v1/manifest verification after starting daemon")
	_ = cmd.RegisterFlagCompletionFunc("transport", func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		return []string{"lan", "tailscale", "tsnet", "iroh"}, cobra.ShellCompDirectiveNoFileComp
	})
	_ = cmd.RegisterFlagCompletionFunc("tags", completeTagCSV(cfgPath))
	return cmd
}

func newDiscoverCmd() *cobra.Command {
	var lan, ts bool
	var waitSec int
	cmd := &cobra.Command{
		Use:   "discover",
		Short: "Discover fleet daemons on the LAN (UDP beacons) and Tailscale tailnet",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()
			if lan {
				fmt.Fprintf(out, "Listening for LAN fleet beacons (%ds)...\n", waitSec)
				beacons, err := transport.DiscoverLAN(ctx, 7421, time.Duration(waitSec)*time.Second)
				switch {
				case err != nil:
					fmt.Fprintf(out, "  LAN discovery unavailable: %v\n", err)
				case len(beacons) == 0:
					fmt.Fprintln(out, "  No LAN beacons heard.")
				default:
					for _, b := range beacons {
						fmt.Fprintf(out, "  [LAN] %s (%s/%s) -> %s\n", b.NodeName, b.OS, b.Arch, b.Address)
					}
				}
			}
			if ts {
				peers, err := transport.DiscoverTailscalePeers(ctx)
				if err != nil {
					fmt.Fprintf(out, "Tailscale discovery skipped: %v\n", err)
				} else {
					for _, p := range peers {
						state := "offline"
						if p.Online {
							state = "online"
						}
						fmt.Fprintf(out, "  [Tailscale] %s (%s, %s) -> http://%s:7420 (%s)\n", p.HostName, p.OS, state, p.IP, p.DNSName)
					}
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&lan, "lan", true, "listen for UDP LAN fleet beacons")
	cmd.Flags().BoolVar(&ts, "tailscale", true, "query local Tailscale peers if available")
	cmd.Flags().IntVar(&waitSec, "wait", 4, "seconds to listen for LAN beacons")
	return cmd
}

func newTSNetLoginCmd(cfgPath *string) *cobra.Command {
	var controlURL string
	cmd := &cobra.Command{
		Use:   "tsnet-login",
		Short: "Authenticate this machine's embedded Tailscale or Headscale (tsnet) identity once",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(*cfgPath)
			if err != nil {
				return err
			}
			if strings.TrimSpace(controlURL) != "" {
				validURL, err := transport.ValidateControlURL(controlURL)
				if err != nil {
					return err
				}
				cfg.Daemon.TSNet.ControlURL = validURL
				if err := config.Save(*cfgPath, cfg); err != nil {
					return fmt.Errorf("save control_url to config: %w", err)
				}
			}
			tr := transport.NewTSNet(cfg.Daemon.TSNet, cfg.NodeName)
			defer func() { _ = tr.Close() }()

			out := cmd.OutOrStdout()
			if cfg.Daemon.TSNet.ControlURL != "" {
				fmt.Fprintf(out, "Authenticating embedded tsnet client against Headscale (%s)...\n", cfg.Daemon.TSNet.ControlURL)
			} else {
				fmt.Fprintln(out, "Authenticating local embedded tsnet client identity (set TS_AUTHKEY or open the URL below)...")
			}
			ip, err := tr.Login(cmd.Context(), out)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "Embedded tsnet authenticated! Client Tailscale IP: %s\n", ip)
			return nil
		},
	}
	cmd.Flags().StringVar(&controlURL, "control-url", "", "optional self-hosted Headscale control server URL (e.g. https://headscale.example.com)")
	return cmd
}
