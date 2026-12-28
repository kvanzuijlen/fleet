# CLI Reference, Upgrades & Home Assistant Hub

## CLI Commands

Run `fleet <command> --help` for full per-command flag documentation.

| Command | Purpose |
| --- | --- |
| `fleet init` | Initialize `~/.config/fleet/config.json` and generate a daemon Bearer token |
| `fleet bootstrap <ssh-host>` | Provision, configure, and start `fleet daemon` on a remote host over SSH (supports `--tsnet`, `--tsnet-control-url`, `--iroh`) |
| `fleet join <name> <addr>` | Register a peer manually or via a `fleet://` URI |
| `fleet devices` (`ls`) | Show all fleet devices, online status, versions, OS/arch, GPUs, tags, and detected tools |
| `fleet discover` | Discover LAN UDP beacons and Tailscale peers |
| `fleet route [flags] [--] <cmd>` | Preview host routing without executing |
| `fleet run [flags] [--] <cmd>` | Route, sync, ensure env, execute with live streaming, and pull changes back (supports `--hosts`, `--tags`, `--remote-cwd`, `--async`, `--detach-after`) |
| `fleet jobs [list\|status\|wait\|cancel]` | Inspect, event-driven wait for (`wait <host> <job-id>`), or cancel background/auto-detached jobs |
| `fleet shell` | Open an interactive synced PTY shell on a routed or chosen host |
| `fleet forward <host> <port...>` | Forward one or more loopback ports from a peer to localhost |
| `fleet daemon` | Run the worker RPC server, Streamable HTTP `/mcp`, optional `--tsnet` / `--iroh` / `--ingress`, and periodic transcript sync |
| `fleet daemon install\|uninstall\|status` | Install, inspect, or remove `fleet daemon` as a persistent user background service (`launchd` LaunchAgent on macOS, `systemd --user` on Linux) |
| `fleet transcripts sync\|status` | Multi-way additive AI session transcript sync |
| `fleet setup sync\|status\|bridge` | Opt-in multi-way MCP & skills sync and local client bridging |
| `fleet install-mcp` | Register `fleet` MCP server in `agy`, `claude`, `codex`, or `cursor` |
| `fleet upgrade [peers...]` | SSH-free `zstd` push upgrade of peers (reuses local binary for matching OS/arch, caches GitHub Releases once per OS/arch; `--self`, `--peer-download`, `--version`) |
| `fleet self-upgrade` | Check for updates and self-upgrade local `fleet` from GitHub Releases (`--check`, `--peers`, `--peer-download`) |
| `fleet tsnet-login` | Authenticate this machine's embedded Tailscale or Headscale (`--control-url`) client identity once |
| `fleet completion zsh\|bash\|fish` | Generate shell completion scripts with dynamic host, profile, tag, and SSH completions |
| `fleet mcp` | Run the stdio MCP server (with live `config.json` hot-reload) |
| `fleet version` | Show version, build flags, repo, and whether a newer GitHub release is available |

## Running `fleet daemon` as a Persistent Background Service

Keep your local workstation or server online across reboots and wakes using the built-in user service manager (`launchd` LaunchAgent at `~/Library/LaunchAgents/dev.fleetmcp.daemon.plist` on macOS, or `systemd --user` at `~/.config/systemd/user/fleet.service` on Linux):

```bash
# Install and start the background daemon (forwards --tsnet, --listen, --ingress, --sync-transcripts, --role, etc.)
fleet daemon install --tsnet

# Check whether the service is installed, enabled, and running (supports --json)
fleet daemon status

# Stop, disable, and remove the service
fleet daemon uninstall
```

## Reliable SSH-Free Upgrades

`fleet upgrade` is engineered for both gigabit LAN and flaky away-from-home `tsnet` links:

- **Stripped + `zstd` compressed:** ~8–9 MiB on the wire (~4× smaller than raw binaries), with automatic retry + exponential backoff on transient TCP resets.
- **Pre-flight disk check:** Remote daemons check `Statfs` before accepting uploads and immediately return HTTP `507 Insufficient Storage` if space is low.
- **Streaming staging + self-check:** Streams directly to disk, verifies SHA-256 + executable magic, executes `<tmp> version` before replacing the live binary, and cleans up `.upgrade.tmp` on any failure.
- **Per-peer isolation:** One failing peer never aborts upgrading the rest of the fleet.
- **Cached single-download push (default):** On tagged releases, `fleet upgrade` reuses your local binary for matching OS/arch peers and caches each different `(os, arch)` GitHub Release asset **once** under `~/.cache/fleet/releases/<version>/`, pushing it `zstd`-compressed to every matching peer. Pass `--peer-download` if you instead want each peer to download directly from GitHub via `POST /v1/upgrade/pull`.
- **One-click Web UI upgrades:** Outdated non-managed peers also show an **Upgrade** button right on their card in the Fleet Hub Ingress UI.

```bash
fleet upgrade                           # default: push local binary (same OS/arch) or cached GitHub release (other OS/arch)
fleet upgrade --peer-download           # opt-in: have each peer download directly from GitHub
fleet self-upgrade --peers              # upgrade local binary + push to all peers
```

## Home Assistant Fleet Hub App

[![Open your Home Assistant instance and show the add add-on repository dialog with a specific repository URL pre-filled.](https://my.home-assistant.io/badges/supervisor_add_addon_repository.svg)](https://my.home-assistant.io/redirect/supervisor_add_addon_repository/?repository_url=https%3A%2F%2Fgithub.com%2Fkvanzuijlen%2Ffleet)

The built-in **`ha-addon/`** Home Assistant App lets you add `https://github.com/kvanzuijlen/fleet` directly under **Settings → Apps → App Store → (⋮) Repositories** (`amd64` and `aarch64`), giving you:

- An always-on **Home Assistant Ingress dashboard** showing live fleet nodes, transports, 1/5/15m load, background jobs, one-click peer upgrades, and multi-way transcript sync.
- Periodic background multi-way transcript convergence (`--sync-transcripts 5m`) so all of your devices stay synced even when they aren't online at the same time.
- A persistent **Streamable HTTP `/mcp`** endpoint on your LAN/Tailnet.
