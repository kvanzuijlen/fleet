# Transports & Networking

`fleet` abstracts peer connectivity behind a pluggable transport layer so every command, workspace sync, upgrade, and port forward works identically across home LANs, Tailscale tailnets, and pure P2P links.

## Supported Transports

| Transport | Requires Daemon on Peer? | Best For |
| --- | :---: | --- |
| `local` | No | Local execution on the current host |
| `lan` | Yes | Fast local network HTTP/NDJSON RPC + UDP beacon discovery |
| `ssh` | No | Agentless fallback reusing `~/.ssh/config` and SSH agent |
| `tailscale` | Yes | Host-installed Tailscale CLI / MagicDNS |
| `tsnet` | Yes | **Embedded Tailscale / Headscale** compiled into `fleet` — works with zero Tailscale app or Docker container on either host |
| `iroh` | Yes | Pure P2P QUIC with NAT hole-punching via `dumbpipe` (no VPN account) |

## Automatic LAN → `tsnet` Failover

When you bootstrap a peer with `fleet bootstrap <host> --tsnet`, `fleet` records both endpoints in `~/.config/fleet/peers.json`:

- **Primary:** `lan` (`http://<lan-ip>:7420`, fast 1.5s probe timeout)
- **Fallback:** `tsnet` (`http://<name>-fleet:7420`, automatic failover when away from home)

When you're at home, commands and upgrades run at full gigabit LAN speed. When you take your laptop out of the house, `fleet` automatically fails over to embedded `tsnet` without changing any flags or starting a VPN app.

## Self-Hosted Headscale (`control_url`)

Because `fleet`'s embedded `tsnet` engine speaks the Tailscale control protocol natively, you can point it at your own self-hosted **[Headscale](https://headscale.net/)** server with zero Tailscale SaaS account required:

```bash
# Bootstrap a remote peer against your Headscale server (auto-enables --tsnet and saves control_url locally too):
fleet bootstrap linux-box --tsnet-control-url https://headscale.example.com --tags linux,homelab

# Or pre-auth headlessly with a Headscale pre-auth key (`headscale preauthkeys create`):
TS_AUTHKEY=<headscale-preauth-key> fleet bootstrap linux-box --tsnet-control-url https://headscale.example.com

# Authenticate your local machine's embedded tsnet client against Headscale:
fleet tsnet-login --control-url https://headscale.example.com

# Or run a daemon directly against Headscale:
fleet daemon --tsnet-control-url https://headscale.example.com
```

You can also configure `daemon.tsnet.control_url` in `~/.config/fleet/config.json` or set `FLEET_TSNET_CONTROL_URL` (or `TS_CONTROL_URL`). Interactive Headscale registration links (`https://<your-headscale>/register/...`) are automatically captured and printed by `fleet bootstrap` and `GET /v1/tsnet/status`.

## Pure P2P with Iroh (`dumbpipe`)

Bootstrap a peer with automatic **LAN → Iroh P2P failover** (requires `dumbpipe` installed on both hosts):

```bash
# LAN primary + automatic Iroh P2P failover when away from home:
fleet bootstrap linux-box --iroh --tags linux,homelab

# Or Iroh P2P as the primary transport:
fleet bootstrap linux-box --transport iroh --tags linux
```

You can also start a standalone Iroh listener manually with `fleet daemon --iroh`, which prints a one-line `fleet join <name> <node-ticket> --transport iroh --token <tok>` command.

## Port Forwarding (`-p` / `fleet forward`)

- **Daemon transports (`lan`, `tailscale`, `tsnet`, `iroh`):** Uses an authenticated HTTP `101 Switching Protocols` (`Upgrade: fleet-tcp`) bidirectional TCP splice to the peer's loopback interface.
- **SSH transport:** Uses native `ssh -N -L`.

```bash
fleet run --host linux-box -p 3000 -p 8080:8000 -- npm run dev
fleet forward linux-box 3000 5432
```

## Security Model

- All daemon endpoints (`/v1/*` and `/mcp`, except `/v1/health`) require `Authorization: Bearer <token>` compared in constant time.
- Peer tokens are tagged `json:"-"` in `fleet.Node` so they are never leaked into `fleet devices --json` or MCP tool outputs.
- Remote upgrades (`/v1/upgrade` and `/v1/upgrade/pull`) refuse to run completely if `daemon.token` is empty.
