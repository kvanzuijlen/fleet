# Getting Started

## 1. Install `fleet`

Download the latest verified release binary (full build with embedded `tsnet`):

```bash
curl -fsSL https://fleetmcp.dev/install.sh | sh
```

Or build from source:

```bash
git clone https://github.com/kvanzuijlen/fleet.git
cd fleet
make install
```

## 2. Initialize Your Local Machine

```bash
fleet init --name macbook --tags apple,laptop,work
```

This creates `~/.config/fleet/config.json` and generates a 256-bit Bearer token for peer RPC authentication.

## 3. Bootstrap Remote Devices

The fastest way to add any SSH-reachable Linux or macOS machine is `fleet bootstrap`. It probes OS/arch, uploads (or downloads the exact matching release) binary, configures `~/.config/fleet/config.json`, installs a `systemd --user` service, and verifies health:

```bash
# Recommended: LAN primary + embedded Tailscale tsnet fallback for away-from-home access
fleet bootstrap linux-box --tsnet --tags linux,homelab

# Pure P2P alternative: LAN primary + Iroh (dumbpipe) fallback (no VPN account)
fleet bootstrap linux-box --iroh --tags linux,homelab

# LAN only:
fleet bootstrap linux-box --transport lan --tags linux
```

If you enabled `--tsnet`, `fleet bootstrap` polls `GET /v1/tsnet/status` and prints the clickable Tailscale login link directly (or automatically provisions `TS_AUTHKEY` if set in your environment). Then authenticate your local embedded client identity once:

```bash
fleet tsnet-login
```

### Agentless SSH Alternative

If you don't want to install a daemon on a remote host, register it over plain SSH:

```bash
fleet join gpu-box gpu-box --transport ssh --tags linux,gpu
```

## 4. Verify Your Fleet

```bash
fleet devices
```

Preview where commands will route without running them:

```bash
fleet route -- xcodebuild -scheme MyApp test
fleet route -- systemctl status docker
fleet route --task "Run Linux x86_64 integration suite" -- pytest
```

## 5. Run Commands, Forward Ports & Open Synced Shells

```bash
# Automatic routing + delta sync + env bootstrap + live output + pull-back:
fleet run -- pytest

# Explicit host with port forwarding and ephemeral .env forwarding:
fleet run --host linux-box -p 3000 --env-file .env -- npm run dev

# Interactive PTY shell with synced workspace & pull-back on exit:
fleet shell --host linux-box -p 3000

# Standalone port forwarding:
fleet forward linux-box 3000 8080:8000
```
