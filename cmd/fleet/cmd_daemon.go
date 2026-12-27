package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/daemon"
	"github.com/kvanzuijlen/fleet/internal/fleet"
	"github.com/kvanzuijlen/fleet/internal/mcp"
	"github.com/kvanzuijlen/fleet/internal/router"
	"github.com/kvanzuijlen/fleet/internal/transport"
	"github.com/spf13/cobra"
)

func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func newDaemonCmd(cfgPath *string) *cobra.Command {
	var (
		listen         string
		advertise      string
		enableIroh     bool
		enableTSNet    bool
		tsControlURL   string
		enableIngress  bool
		insecureNoAuth bool
		syncInterval   string
		role           string
	)
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Run the fleet worker RPC daemon, Streamable HTTP MCP endpoint, and optional HA Ingress dashboard",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			cfg, err := config.Load(*cfgPath)
			if err != nil {
				return err
			}
			if listen != "" {
				cfg.Daemon.ListenAddr = listen
			}
			if enableIroh {
				cfg.Daemon.Iroh.Enabled = true
			}
			if enableTSNet || strings.TrimSpace(tsControlURL) != "" {
				cfg.Daemon.TSNet.Enabled = true
			}
			if strings.TrimSpace(tsControlURL) != "" {
				validURL, err := transport.ValidateControlURL(tsControlURL)
				if err != nil {
					return err
				}
				cfg.Daemon.TSNet.ControlURL = validURL
			}
			if enableIngress {
				cfg.Daemon.Ingress = true
			}
			if r := strings.ToLower(strings.TrimSpace(role)); r != "" {
				if r != "worker" && r != "hub" {
					return fmt.Errorf("invalid --role %q (expected 'worker' or 'hub')", role)
				}
				cfg.Daemon.Role = r
			}
			if syncInterval != "" {
				cfg.Transcripts.AutoSyncInterval = syncInterval
			}

			if cfg.Daemon.Token == "" && !isLoopbackListenAddr(cfg.Daemon.ListenAddr) && !insecureNoAuth {
				return fmt.Errorf("refusing to listen on non-loopback address %q without a configured daemon.token (run `fleet init` to generate one, bind to 127.0.0.1, or pass --insecure-no-auth)", cfg.Daemon.ListenAddr)
			}

			var syncDur time.Duration
			if cfg.Transcripts.AutoSyncInterval != "" {
				syncDur, err = time.ParseDuration(cfg.Transcripts.AutoSyncInterval)
				if err != nil || syncDur <= 0 {
					return fmt.Errorf("invalid transcripts.auto_sync_interval %q: must be a positive duration (e.g. 5m)", cfg.Transcripts.AutoSyncInterval)
				}
			}

			sharedTM := daemon.NewTransportManager(cfg)
			defer func() { _ = sharedTM.Close() }()

			srv := daemon.NewServer(cfg)
			srv.SetConfigPath(*cfgPath)
			srv.SetAllowUnauthenticated(insecureNoAuth)
			srv.SetTransportManager(sharedTM)
			if mcpHTTP, err := mcp.NewHTTPHandler(cfg, mcp.Options{
				ConfigPath:       *cfgPath,
				TransportManager: sharedTM,
			}); err != nil {
				fmt.Fprintf(os.Stderr, "[mcp] failed to initialize Streamable HTTP MCP endpoint: %v\n", err)
			} else {
				srv.SetMCPHandler(mcpHTTP)
			}

			httpSrv := &http.Server{
				Addr:              cfg.Daemon.ListenAddr,
				Handler:           srv.Handler(),
				ReadHeaderTimeout: 10 * time.Second,
				IdleTimeout:       120 * time.Second,
			}

			var (
				cleanupMu  sync.Mutex
				cleanupFns []func()
			)
			addCleanup := func(fn func()) {
				cleanupMu.Lock()
				cleanupFns = append(cleanupFns, fn)
				cleanupMu.Unlock()
			}

			srv.StartLANBeacon(ctx, advertise)

			if cfg.Daemon.Iroh.Enabled {
				targetHP := cfg.Daemon.ListenAddr
				if strings.HasPrefix(targetHP, "0.0.0.0:") || strings.HasPrefix(targetHP, ":") {
					_, p, _ := strings.Cut(targetHP, ":")
					targetHP = "127.0.0.1:" + p
				}
				ticket, stopIroh, err := transport.StartIrohListener(ctx, cfg.Daemon.Iroh.DumbpipeBinary, targetHP)
				if err != nil {
					srv.SetIrohStatus(fleet.IrohStatus{Enabled: true, Error: err.Error()})
					return fmt.Errorf("start iroh P2P listener: %w", err)
				}
				srv.SetIrohStatus(fleet.IrohStatus{Enabled: true, Ticket: ticket})
				defer stopIroh()
				addCleanup(stopIroh)
				fmt.Fprintf(cmd.OutOrStdout(), "fleet iroh P2P active! Join from any device with:\n")
				fmt.Fprintf(cmd.OutOrStdout(), "  fleet join %s %s --transport iroh --token <configured-daemon-token>\n", cfg.NodeName, ticket)
			}

			if cfg.Daemon.TSNet.Enabled {
				go func() {
					tsLn, _, statusFn, closeTS, err := transport.StartTSNetListener(ctx, cfg.Daemon.TSNet, cfg.NodeName, os.Stderr)
					if err != nil {
						fmt.Fprintf(os.Stderr, "[tsnet] listener error: %v\n", err)
						return
					}
					srv.SetTSNetStatusFunc(statusFn)
					tsHTTP := &http.Server{
						Handler:           srv.Handler(),
						ReadHeaderTimeout: 10 * time.Second,
						IdleTimeout:       120 * time.Second,
					}
					stopTS := func() {
						shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
						defer cancel()
						_ = tsHTTP.Shutdown(shutCtx)
						_ = closeTS()
					}
					addCleanup(stopTS)
					go func() {
						<-ctx.Done()
						stopTS()
					}()
					fmt.Fprintf(os.Stderr, "[tsnet] fleet embedded tsnet listening on %s\n", tsLn.Addr().String())
					if err := tsHTTP.Serve(tsLn); err != nil && err != http.ErrServerClosed {
						fmt.Fprintf(os.Stderr, "[tsnet] serve error: %v\n", err)
					}
				}()
			}

			restarting := make(chan struct{})
			restartDone := make(chan struct{})
			var restartOnce sync.Once
			srv.SetRestartHook(func(exePath string) {
				restartOnce.Do(func() {
					close(restarting)
					defer close(restartDone)
					fmt.Fprintf(os.Stderr, "fleet daemon %q restarting with upgraded binary %s...\n", cfg.NodeName, exePath)
					cleanupMu.Lock()
					fns := append([]func(){}, cleanupFns...)
					cleanupMu.Unlock()
					for _, fn := range fns {
						fn()
					}
					_ = sharedTM.Close()
					shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					_ = httpSrv.Shutdown(shutCtx)
					cancel()
					if err := syscall.Exec(exePath, os.Args, os.Environ()); err != nil {
						fmt.Fprintf(os.Stderr, "re-exec failed: %v; exiting for supervisor restart\n", err)
						os.Exit(1)
					}
				})
			})

			if syncDur > 0 {
				go func() {
					fmt.Fprintf(os.Stderr, "[transcripts] periodic fleet transcript sync enabled every %s\n", syncDur)
					ticker := time.NewTicker(syncDur)
					defer ticker.Stop()
					for {
						select {
						case <-ctx.Done():
							return
						case <-ticker.C:
							orch := daemon.NewOrchestratorWithManager(cfg, sharedTM, router.Options{})
							orch.Refresh(ctx)
							results, err := orch.SyncTranscripts(ctx, cfg.Transcripts.Sources, "all", false)
							if err != nil {
								fmt.Fprintf(os.Stderr, "[transcripts] sync error: %v\n", err)
								continue
							}
							for _, pr := range results {
								var pushed, pulled int
								for _, sr := range pr.Sources {
									pushed += len(sr.Pushed)
									pulled += len(sr.Pulled)
								}
								if pushed > 0 || pulled > 0 {
									fmt.Fprintf(os.Stderr, "[transcripts] synced with %s: pushed=%d pulled=%d\n", pr.PeerName, pushed, pulled)
								}
							}
							srv.RecordTranscriptSync(results)
						}
					}
				}()
			}

			go func() {
				<-ctx.Done()
				shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				_ = httpSrv.Shutdown(shutCtx)
			}()

			fmt.Fprintf(cmd.OutOrStdout(), "fleet daemon %q listening on %s (work_root: %s)\n", cfg.NodeName, cfg.Daemon.ListenAddr, cfg.Daemon.WorkRoot)
			if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				return err
			}
			// If an in-place upgrade triggered Shutdown, wait until syscall.Exec replaces the process.
			select {
			case <-restarting:
				<-restartDone
			default:
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&listen, "listen", "", "HTTP listen address (overrides config)")
	cmd.Flags().StringVar(&advertise, "advertise", "", "address advertised in LAN UDP beacons")
	cmd.Flags().BoolVar(&enableIroh, "iroh", false, "expose daemon over pure-P2P QUIC using iroh (dumbpipe)")
	cmd.Flags().BoolVar(&enableTSNet, "tsnet", false, "also listen on an embedded Tailscale/Headscale tsnet node (requires -tags tsnet build)")
	cmd.Flags().StringVar(&tsControlURL, "tsnet-control-url", "", "optional self-hosted Headscale control server URL (e.g. https://headscale.example.com)")
	cmd.Flags().BoolVar(&enableIngress, "ingress", false, "allow Home Assistant Ingress (172.30.32.2 / loopback) to access dashboard UI without Bearer token")
	cmd.Flags().BoolVar(&insecureNoAuth, "insecure-no-auth", false, "allow unauthenticated daemon HTTP access on non-loopback interfaces (unsafe)")
	cmd.Flags().StringVar(&syncInterval, "sync-transcripts", "", "optional periodic transcript sync interval (e.g. 5m)")
	cmd.Flags().StringVar(&role, "role", "", "optional node role: 'worker' (default) or 'hub' (relay/dashboard excluded from auto-routing and MCP/skills sync)")
	return cmd
}
