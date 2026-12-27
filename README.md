# <img src="docs/assets/logo.svg" width="36" height="36" align="absmiddle" alt="fleet logo" /> `fleet` — Cross-Host AI Device Fleet Router, Executor & MCP Server

**`fleet`** is a single-binary Go CLI, daemon, and MCP server that lets developers and AI coding agents seamlessly route and execute commands across a multi-OS fleet of macOS and Linux machines. It automatically picks the right host using deterministic OS/toolchain rules backed by zero-API-key MCP sampling, local System One routers (like Strands Decider or Laya), or fast cloud models—then syncs workspace deltas, materializes project environments (`mise`, `uv`, `go`, `cargo`, `npm`), forwards ports, and pulls modified files back. Nodes connect over LAN, SSH, embedded Tailscale (`tsnet`), or Iroh P2P with automatic away-from-home failover, one-command SSH bootstrapping, and SSH-free `zstd`-compressed self-upgrades. Beyond remote execution, `fleet` provides multi-way syncing for AI session transcripts and opt-in syncing for MCP servers (with automatic `${HOME}` path translation and secret redaction) and skills across hosts and clients like Antigravity, Claude Code, Codex, and Cursor.

**Documentation:** [fleetmcp.dev](https://fleetmcp.dev)

---

## Highlights

- **Single static binary (with embedded Tailscale `tsnet`):** Prebuilt full binaries for `darwin/arm64`, `darwin/amd64`, `linux/amd64`, and `linux/arm64` via GitHub Releases.
- **Pluggable transports with auto-failover:** `local`, `lan` (HTTP + UDP beacon), `ssh` (agentless via `~/.ssh/config`), `tailscale`, embedded **`tsnet`** (works with Tailscale or self-hosted **Headscale** via `control_url`, with no Tailscale app or Docker container needed on either host!), and **`iroh`** pure-P2P QUIC via `dumbpipe`.
- **Hybrid AI router (API keys optional):**
  1. **Deterministic rules (0 ms):** Explicit `--host` / `@host`, OS/hardware-exclusive commands (`xcodebuild`, `simctl`, `systemctl`, `apt`, `nvidia-smi`), and custom profile rules.
  2. **Zero-API-key MCP routing:** Uses **MCP Sampling (`sampling/createMessage`)** when supported by the client, or cleanly delegates host selection back to the calling agent with candidate manifests.
  3. **Local & cloud fast routers:** Local System One (**Strands Decider** / Gemma 4 E2B, **Laya** ModernBERT, **Kev**), **Ollama** (`gemma4`), **TypeSafe AI Jev**, **Cloudflare Clef / Clef-Flash**, **Gemini Flash**, **Claude Haiku**, and **OpenAI / OpenAI-compatible**.
- **Automatic workspace & environment sync:**
  - `.gitignore`-aware SHA-256 delta push before execution + automatic pull-back of created/modified files.
  - Ephemeral in-memory `.env` forwarding (never persisted to remote disk).
  - Lockfile-hashed, idempotent environment bootstrap (`mise`, `devbox`, `nix`, `devcontainer`, `uv`, `pnpm`, `bun`, `npm`, `go`, `cargo`).
- **Multi-way transcripts & opt-in setup sync:**
  - `fleet transcripts sync`: additive newest/largest-wins multi-way merge for Claude Code, Antigravity, and Codex transcripts (including line-level JSONL union for `history.jsonl`).
  - `fleet setup sync|bridge`: opt-in MCP server & skills/rules sync across hosts and locally between clients (`agy <-> claude`), with `${HOME}` translation and inline secret redaction by default.
- **Dynamic CLI completions & SSH-free upgrades:** Built on `spf13/cobra` with dynamic tab-completions for configured hosts, profiles, tags, and SSH aliases, plus `zstd`-compressed `fleet upgrade`, `--peer-download`, and `fleet self-upgrade`.

---

## Install

### Option 1: Prebuilt release binary *(recommended — includes embedded `tsnet`, no Go required)*
```bash
curl -fsSL https://fleetmcp.dev/install.sh | sh
```
*(Downloads the matching `fleet-<os>-<arch>` asset from GitHub Releases and verifies SHA-256 against `checksums.txt`.)*

### Option 2: Build from source
```bash
make install          # builds full binary (-tags tsnet) & symlinks ~/.local/bin/fleet
# or build all OS/arch targets:
make build-full       # full build with embedded tsnet
make build-lite       # minimal build without embedded tsnet
```

### Enable Shell Completions (Dynamic Hosts & Profiles)
```zsh
# Zsh (~/.zshrc):
source <(fleet completion zsh)

# Bash (~/.bashrc):
source <(fleet completion bash)

# Fish:
fleet completion fish | source
```
Tab-completes `--host`, `--profile`, `fleet upgrade <TAB>`, `fleet forward <TAB>`, `fleet bootstrap <TAB>` (from `~/.ssh/config`), and CSV flags directly from `~/.config/fleet/config.json`.

---

## Quickstart

### 1. Initialize & Bootstrap Devices
```bash
# On your primary machine (e.g. macOS laptop):
fleet init --name macbook --tags apple,laptop,work

# One-command SSH bootstrap of a remote Linux/macOS host with automatic LAN -> tsnet failover:
fleet bootstrap linux-box --tsnet --tags linux,homelab

# Authenticate this machine's embedded tsnet client identity once (for away-from-home access):
fleet tsnet-login

# Alternative — agentless SSH peer (no remote daemon needed):
fleet join gpu-box gpu-box --transport ssh --tags linux,gpu

# Inspect your fleet (status, versions, OS/arch, GPUs, tags, tools):
fleet devices
```

### 2. Route, Run, Forward Ports & Interactive Shell
```bash
# Preview routing without executing:
fleet route -- xcodebuild -scheme MyApp test
fleet route -- systemctl status docker
fleet route --task "Run Linux container benchmark" -- ./bench.sh

# Execute with live streamed stdout/stderr, delta sync, env setup, and artifact pull-back:
fleet run -- pytest
fleet run --host linux-box -p 3000 -- npm run dev
fleet run --host linux-box --env-file .env -- python3 train.py

# Standalone loopback port forwarding (HTTP 101 tunnel or SSH -L):
fleet forward linux-box 3000 8080:8000

# Interactive synced PTY shell (pulls modified files back on exit):
fleet shell --host linux-box -p 3000
```

### 3. Upgrades & Version Checks
```bash
# Check if a newer GitHub release is available:
fleet version --check
fleet self-upgrade --check

# Upgrade all remote peers SSH-free (zstd-compressed, with pre-flight disk check & self-check):
fleet upgrade

# Self-upgrade local binary + upgrade all peers to the exact same GitHub release:
fleet self-upgrade --peers

# Have each peer download the GitHub release directly (zero upload from your laptop):
fleet upgrade --peer-download
fleet self-upgrade --peers --peer-download
```

---

## AI Tool Integrations & Plugins

### One-Command MCP Setup (`fleet install-mcp`)
Register `fleet` in **Antigravity (`agy`)**, **Claude Code (`claude`)**, **Codex (`codex`)**, or **Cursor (`cursor`)** without touching other MCP servers or client settings:
```bash
fleet install-mcp --client agy --dry-run
fleet install-mcp --client claude,codex,cursor

# Pin a profile-scoped MCP entry (e.g. work hosts only):
fleet install-mcp --client claude --name fleet-work --profile work

# Or connect to a remote Streamable HTTP fleet daemon / Hub:
fleet install-mcp --client agy --url http://fleet-hub.local:7420/mcp --token <token>
```

### Bundled Plugins
- **Antigravity Plugin** ([plugins/antigravity/](plugins/antigravity/)): Bundles the `fleet` MCP server, cross-host routing rules (`rules/AGENTS.md`), and the interactive `fleet-setup` skill. Install with `make install-plugin`.
- **Claude Code Plugin** ([.claude-plugin/plugin.json](.claude-plugin/plugin.json), [.mcp.json](.mcp.json), [skills/fleet-setup/SKILL.md](skills/fleet-setup/SKILL.md)): Ready to install directly from GitHub via Claude Code's plugin system.

### Exposed MCP Tools
`list_devices`, `route_preview`, `run_command`, `sync_workspace`, `ensure_environment`, `sync_transcripts`, and `sync_setup`.

`fleet mcp` automatically **hot-reloads `~/.config/fleet/config.json`** whenever peers, tags, or profiles change on disk—no client restart required.

---

## Profiles (Work vs. Personal Scoping)

Define named profiles in `~/.config/fleet/config.json`:
```json
{
  "profiles": {
    "work": {
      "allow_hosts": ["linux-work"],
      "context": "Route Linux x86_64 builds and container tests to linux-work; keep macOS tasks local.",
      "rules": [
        { "name": "linux-integration", "match_regex": "\\bmake integration\\b", "target_host": "linux-work" }
      ]
    },
    "personal": {
      "allow_tags": ["personal", "homelab"],
      "context": "Personal homelab projects.",
      "forward_dotenv": true
    }
  }
}
```
Pass `--profile work` (or `FLEET_PROFILE=work`) to CLI commands, `fleet mcp`, or individual MCP tool calls.

---

## Transcripts & Opt-In MCP / Skills Sync

### Multi-Way Session Transcript Sync
```bash
fleet transcripts status              # dry-run preview
fleet transcripts sync                # multi-way additive merge (Claude Code, Antigravity, Codex)
```
Never deletes files; merges append-only `history.jsonl` line-by-line.

### Opt-In MCP & Skills Sync (`fleet setup`)
`fleet setup` is strictly opt-in and supports both **cross-host multi-way sync** and **local client bridging** (`agy <-> claude`):
```bash
fleet setup status                    # preview MCP + skills sync across peers
fleet setup sync                      # multi-way sync (secrets redacted to __FLEET_REDACTED__ by default)
fleet setup sync --include-secrets    # opt-in to also copy inline API keys/tokens

fleet setup bridge --dry-run          # preview local Antigravity <-> Claude Code sync
fleet setup bridge --clients agy,claude
```
- Translates macOS/Linux `${HOME}` paths automatically (`/Users/<u1>` ↔ `/home/<u2>`).
- Never overwrites an existing non-empty local secret with `__FLEET_REDACTED__`.
- Syncs `~/.agents/skills`, `~/.claude/skills`, `~/.claude/CLAUDE.md`, and `~/.gemini/config/skills` additively.

---

## Optional Router Configuration (`~/.config/fleet/config.json`)

By default (`"mode": "auto"`), no API keys are required. To configure a specific router backend:
- **Local System One** (auto-detected on `http://127.0.0.1:8000` in `auto` mode, no API key):
  - Strands Decider (Gemma 4 E2B): `{"mode": "strands-decider", "endpoint": "http://127.0.0.1:8000"}`
  - Laya (ModernBERT, ~35 ms CPU): `{"mode": "laya", "model": "english", "endpoint": "http://127.0.0.1:8000"}`
  - Kev: `{"mode": "kev", "endpoint": "http://127.0.0.1:8000"}`
- **Ollama** (auto-detected on `127.0.0.1:11434`, no API key): `{"mode": "ollama", "model": "gemma4", "endpoint": "http://127.0.0.1:11434/v1"}`
- **Cloudflare Clef / Clef-Flash:** `{"mode": "clef-flash"}` (uses `CLOUDFLARE_ACCOUNT_ID` + `CLOUDFLARE_API_TOKEN`, or local `endpoint`)
- **TypeSafe AI Jev:** `{"mode": "jev", "model": "jev-latest", "api_key_env": "JEV_API_KEY"}`
- **Cloud small models:** `gemini` (`GEMINI_API_KEY`), `anthropic` (`ANTHROPIC_API_KEY`), `openai` (`OPENAI_API_KEY`)

---

## Home Assistant Fleet Hub

Run `fleet` as an always-on **Home Assistant App** (Ingress dashboard, periodic multi-way transcript sync, and Streamable HTTP `/mcp` server for `amd64` and `aarch64`):

[![Open your Home Assistant instance and show the add add-on repository dialog with a specific repository URL pre-filled.](https://my.home-assistant.io/badges/supervisor_add_addon_repository.svg)](https://my.home-assistant.io/redirect/supervisor_add_addon_repository/?repository_url=https%3A%2F%2Fgithub.com%2Fkvanzuijlen%2Ffleet)

Or add `https://github.com/kvanzuijlen/fleet` manually under **Settings → Apps → App Store → (⋮) Repositories** (see [ha-addon/DOCS.md](ha-addon/DOCS.md) for configuration options).

---

## Releasing

Releases are automated via **`release-please`** + **GoReleaser v2** ([.github/workflows/release.yml](.github/workflows/release.yml)):
1. Merge Conventional Commits (`feat:`, `fix:`, `feat!:`) into `main`.
2. `release-please` opens/updates a Release PR bumping `.release-please-manifest.json`, `CHANGELOG.md`, and all plugin manifests.
3. Merging the Release PR creates the `vX.Y.Z` tag and GitHub Release, and GoReleaser builds & attaches all 4 `-tags tsnet` binaries + `checksums.txt`.

## License

[MIT](LICENSE)
