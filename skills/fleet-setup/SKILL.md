---
name: fleet-setup
description: Interactive AI-assisted setup, onboarding, profile configuration, local System One router setup, and troubleshooting for `fleet` (cross-host macOS/Linux device fleet router and executor). Use when the user wants to set up `fleet`, add or bootstrap a new device, configure work/personal profiles, enable embedded Tailscale (`tsnet`) or Iroh P2P, install a local router (Strands Decider, Laya, Kev, Clef-Flash, Ollama Gemma 4), or troubleshoot fleet connectivity and upgrades.
---

# `fleet` AI-Assisted Setup & Operations Wizard

Guide the user conversationally through installing, provisioning, configuring, and verifying `fleet` across their macOS and Linux devices—handling the CLI steps automatically and only asking for decisions or one-time approvals (like clicking a Tailscale login link).

## Safety & Secret Hygiene
- Never print, echo, or commit `daemon.token`, `TS_AUTHKEY`, or router API keys in chat output.
- Never overwrite an existing `daemon.token` in `~/.config/fleet/config.json` unless the user explicitly asks to rotate tokens.
- Keep `.env` files excluded from remote disk sync; use ephemeral `--env-file` or `forward_dotenv: true`.

---

## Step 1: Audit Current State (Read-Only)
Before asking questions, inspect what is already set up:
1. Check `fleet version` and `which fleet` (confirm whether the `full` build with `tsnet=true` is installed).
2. Run `fleet devices --json` to see currently registered local/remote hosts, online status, active transports, and detected tools.
3. Check whether a local router is already running:
   - `curl -fsS http://127.0.0.1:8000/health` (Strands Decider / Laya / Kev)
   - `curl -fsS http://127.0.0.1:11434/api/tags` (Ollama / Gemma 4)
4. Inspect host aliases in `~/.ssh/config` (list `Host ` names only—never print private keys) so you can suggest real machines the user already connects to.

---

## Step 2: Gather Preferences Concisely
Ask only what isn't already decided (use multiple-choice questions where helpful):
1. **Devices to add:** Which SSH hosts / LAN machines should join the fleet (and tags like `linux`, `gpu`, `arm64`, `work`, `personal`)?
2. **Connectivity mode:**
   - **LAN + Embedded Tailscale (`--tsnet`)** *(Recommended for home + away without needing Tailscale app/Docker on either host)*
   - **LAN only** (`--transport lan`)
   - **Agentless SSH** (`--transport ssh`, zero binary needed on the remote host)
   - **Pure P2P QUIC** (`--iroh` via `dumbpipe`, no VPN account)
3. **Profiles (Work vs. Personal):** Does the user want scoped profiles in `~/.config/fleet/config.json` (e.g., `work` restricted to work hosts + routing context like Linux/GPU builds; `personal` for hobby/server hosts)?
4. **Routing backend (API keys optional):**
   - **Zero-key MCP mode** (rules + MCP Sampling / agent-delegated selection)
   - **Local System One** — `strands-decider` (Gemma 4 E2B, highest accuracy on Apple Silicon) or `laya` (ModernBERT, ~35 ms CPU-only)
   - **Local Ollama** (`gemma4` / `functiongemma`)
   - **Cloud fast router** (`jev`, `clef-flash`, `gemini`, `anthropic`, `openai`)

---

## Step 3: Provision Devices
1. **Local init** (if no config exists yet):
   ```bash
   fleet init --name <local-name> --tags apple,laptop
   ```
2. **Bootstrap each remote Linux/macOS device over SSH:**
   - For home + away auto-failover with embedded Tailscale or self-hosted Headscale:
     ```bash
     fleet bootstrap <ssh-host> --tsnet --tags <tags>
     # Or with a self-hosted Headscale server (auto-enables --tsnet):
     fleet bootstrap <ssh-host> --tsnet-control-url https://headscale.example.com --tags <tags>
     ```
     - If the user has `TS_AUTHKEY` in their environment (Tailscale auth key or Headscale pre-auth key), `fleet bootstrap` provisions `~/.config/fleet/tsnet.env` (`0600`) automatically.
     - Otherwise, `fleet bootstrap` polls `GET /v1/tsnet/status` and prints the clickable login/registration URL (`https://login.tailscale.com/...` or `https://<headscale>/register/...`) directly—surface that link cleanly so the user can authorize the node.
   - If embedded `tsnet` was enabled and the local machine hasn't authenticated its embedded client identity yet, prompt the user to run:
     ```bash
     fleet tsnet-login
     # Or against Headscale:
     fleet tsnet-login --control-url https://headscale.example.com
     ```
   - For agentless SSH (no remote daemon):
     ```bash
     fleet join <name> <ssh-host> --transport ssh --tags <tags>
     ```

---

## Step 4: Configure Profiles & MCP Scoping
When the user wants separate **work** and **personal** contexts, edit `~/.config/fleet/config.json` (preserving `daemon.token` and `peers`) to add `profiles`:
```json
"profiles": {
  "work": {
    "allow_hosts": ["<work-peer>"],
    "context": "<1-2 sentences describing what belongs on remote Linux vs local macOS>",
    "rules": []
  },
  "personal": {
    "allow_tags": ["personal", "homelab"],
    "context": "Personal hobby projects.",
    "forward_dotenv": true
  }
}
```
Explain how they can either:
- Use one global `fleet mcp` and pass `profile: "work"` / `"personal"` dynamically per tool call, **or**
- Pin a workspace/plugin MCP entry to `["mcp", "--profile", "work"]` (or `FLEET_PROFILE=work`, `FLEET_ALLOW_HOSTS=...`, `FLEET_CONTEXT=...`) so work sessions can never see personal devices.

---

## Step 5: Optional Local System One Router Setup
If the user chose a local System One router:
- **Strands Decider (Gemma 4 E2B, Apple Silicon MPS / GPU):**
  1. Create a Python 3.12 venv (e.g. `.venv-systemone`), `pip install strands-decider`.
  2. Start `strands-decider serve StrandsAgents/strands-decider-E2B-gemma4-v2-2611 --host 127.0.0.1 --port 8000`.
  3. Verify `curl -fsS http://127.0.0.1:8000/health` — `fleet` in default `"mode": "auto"` auto-detects `127.0.0.1:8000` with zero config.
- **Laya (ModernBERT, ~35 ms CPU-only):**
  1. `pip install 'laya[serve]'` and run `LAYA_HOST=127.0.0.1 LAYA_MODELS=english laya-serve`.
  2. Set `"router": { "mode": "laya", "model": "english", "endpoint": "http://127.0.0.1:8000" }` in `~/.config/fleet/config.json`.
- **Ollama (`gemma4`):**
  1. Ensure `ollama serve` is running and `ollama pull gemma4`.
  2. `fleet` in `"mode": "auto"` auto-detects Ollama and prefers `gemma4`.

---

## Step 6: End-to-End Verification
Run a fast verification suite and report the results concisely:
1. `fleet devices` — confirm all intended devices show `online`.
2. `fleet route -- "xcodebuild -version"` — confirm macOS routing.
3. `fleet route --task "<representative Linux task>" -- "<cmd>"` — confirm Linux routing and show the router `source` + probability.
4. `fleet run --host <remote-peer> --no-sync --no-env -- "uname -a"` — confirm live streaming execution works.

---

## Ongoing Maintenance Quick Reference
- **Upgrade all peers SSH-free** (after rebuilding binaries): `fleet upgrade` (or `make upgrade-peers` in the `fleet` repo).
- **Interactive synced PTY shell:** `fleet shell --host <peer> [-p 3000]`
- **Forward a remote dev server port:** `fleet run --host <peer> -p 3000 -- <cmd>` or `fleet forward <peer> 3000`
- **Troubleshooting:**
  - Remote peer offline on LAN → confirm fallback `tsnet` is authenticated (`fleet tsnet-login` locally; `GET /v1/tsnet/status` or `journalctl --user -u fleet` remotely).
  - Missing toolchain on remote host (`uv`, `mise`, `go`, `cargo`) → check `env_result` install hint and confirm `fleet.service` has the enriched `PATH` (run `fleet bootstrap` or `fleet upgrade --ssh` to refresh the systemd unit).

## 7. Sync MCP Servers & Skills (`fleet setup`)

When the user wants to sync MCP servers and skills/rules across fleet hosts OR bridge setups locally between Antigravity (`agy`) and Claude Code (`claude`):

1. Always preview first with `fleet setup status` or `fleet setup bridge --dry-run` (or `sync_setup(action="status")` / `sync_setup(action="bridge", dry_run=true)`).
2. Inline secrets are redacted (`__FLEET_REDACTED__`) by default and existing local secrets are preserved; only pass `--include-secrets` / `include_secrets: true` when the user explicitly confirms copying secrets across their trusted hosts.
3. For cross-OS stdio MCPs, `${HOME}` paths translate automatically (`/Users/<u1>` ↔ `/home/<u2>`), and missing stdio binaries on the target host are flagged in `missing_binaries`.
