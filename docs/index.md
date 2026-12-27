---
title: Home
---

<div style="display:flex;align-items:center;gap:16px;margin-bottom:20px;">
  <img src="assets/logo.svg" alt="fleet logo" width="56" height="56" style="flex-shrink:0;" />
  <div>
    <h1 style="margin:0;line-height:1.15;">fleet</h1>
    <div style="opacity:0.78;font-size:0.95rem;margin-top:4px;">Cross-Host AI Device Fleet Router, Executor &amp; MCP Server</div>
  </div>
</div>

**`fleet`** is a single-binary Go CLI, daemon, and MCP server that lets developers and AI coding agents seamlessly route and execute commands across a multi-OS fleet of macOS and Linux machines.

It picks the right host automatically using deterministic OS/toolchain rules backed by zero-API-key MCP sampling, local System One routers (like Strands Decider or Laya), or fast cloud models—then syncs workspace deltas, materializes project environments (`mise`, `uv`, `go`, `cargo`, `npm`), forwards ports, and pulls modified files back.

```mermaid
flowchart LR
    Agent["AI Agent / Developer\n(Antigravity · Claude Code · Codex · CLI)"] --> Fleet["fleet CLI / fleet mcp\nHybrid Router + Sync"]
    Fleet -->|local| Mac["macOS Host\n(Apple Silicon · Xcode)"]
    Fleet -->|"LAN -> tsnet / iroh / SSH"| Linux["Linux Workstation / GPU Box\n(x86_64 · Docker · CUDA)"]
    Fleet -->|"LAN -> tsnet / iroh / SSH"| ARM["Linux Edge / Server\n(ARM64 · systemd)"]
```

## Quick Install

Install the latest verified release binary (includes embedded Tailscale `tsnet`, no Go required):

```bash
curl -fsSL https://fleetmcp.dev/install.sh | sh
```

Enable dynamic shell completions (tab-completes hosts, profiles, tags, and SSH aliases):

```zsh
# Zsh (~/.zshrc):
source <(fleet completion zsh)
```

## Core Capabilities

| Area | What `fleet` Does |
| --- | --- |
| **Hybrid Routing** | Deterministic OS/tool rules + zero-API-key MCP Sampling + local System One (`strands-decider`, `laya`, `kev`), Ollama, or fast cloud models |
| **Connectivity** | `local`, `lan`, `ssh`, `tailscale`, embedded **`tsnet`** (no Tailscale app/Docker needed), and **`iroh`** P2P QUIC with automatic LAN → `tsnet` failover |
| **Workspace & Env** | `.gitignore`-aware SHA-256 delta sync, ephemeral in-memory `.env` forwarding, lockfile-hashed env bootstrap (`mise`, `devbox`, `nix`, `uv`, `pnpm`, `bun`, `npm`, `go`, `cargo`), and artifact pull-back |
| **AI Integrations** | Stdio & Streamable HTTP MCP server (hot-reloads `config.json`), Antigravity & Claude Code plugins, and `fleet install-mcp` for `agy`, `claude`, `codex`, and `cursor` |
| **Multi-Way Sync** | Multi-way additive transcript sync (Claude Code, Antigravity, Codex) and opt-in MCP server + skills/rules sync & local client bridging (`agy <-> claude`) |
| **Zero-Ops Upgrades** | SSH-free `zstd`-compressed `fleet upgrade`, `--peer-download` (peers pull directly from GitHub), pre-flight disk checks, pre-swap self-checks, and `fleet self-upgrade` |
