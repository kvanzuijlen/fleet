# MCP & AI Tool Plugins

`fleet` exposes both a **stdio MCP server** (`fleet mcp`) and a **Streamable HTTP MCP server** (`POST /mcp` on `fleet daemon`), with automatic **`config.json` hot-reload** so adding peers, tags, or profiles takes effect on the very next tool call with zero client restart.

## One-Command Installation (`fleet install-mcp`)

Register `fleet` in **Antigravity (`agy`)**, **Claude Code (`claude`)**, **Codex (`codex`)**, or **Cursor (`cursor`)** while preserving every existing MCP server and non-MCP setting:

```bash
# Preview changes without modifying any files
fleet install-mcp --client agy --dry-run

# Install in multiple clients at once
fleet install-mcp --client claude,codex,cursor

# Pin a profile-scoped work entry
fleet install-mcp --client claude --name fleet-work --profile work

# Connect to a remote Streamable HTTP daemon / Fleet Hub
fleet install-mcp --client agy --url http://fleet-hub.local:7420/mcp --token <token>
```

## Bundled Plugins

### Antigravity Plugin (`plugins/antigravity/`)
Bundles:
- `mcp_config.json` (`fleet mcp`)
- `rules/AGENTS.md` (always-on cross-host routing rules)
- `skills/fleet-setup/SKILL.md` (interactive onboarding & troubleshooting skill)

Install locally from the repo:

```bash
make install-plugin
```

### Claude Code Plugin (`.claude-plugin/`)
The repository root includes `.claude-plugin/plugin.json`, `.claude-plugin/marketplace.json`, `.mcp.json`, and `skills/fleet-setup/SKILL.md`, ready for installation via Claude Code's `/plugin` workflow.

## MCP Tools Reference

| Tool | Description |
| --- | --- |
| `list_devices` | Lists fleet devices visible in the active profile (OS, arch, GPUs, tags, tools, transport, online status) plus available profiles |
| `route_preview` | Dry-run routing preview for a `task` or `command` without syncing or executing |
| `run_command` | Routes, syncs workspace deltas, materializes environments, supports `remote_cwd`, concurrent `--hosts`/`--tags` fan-out, progress-bar folding, and auto-detaching background jobs (emitting MCP `notifications/message` when detached jobs finish) |
| `manage_jobs` | Lists, inspects (`status`), waits event-driven with progress heartbeats (`wait`), or cancels (`cancel`) background/auto-detached jobs across fleet hosts |
| `sync_workspace` | Pushes `.gitignore`-aware workspace deltas (excluding `.env` secrets) to a specific host |
| `ensure_environment` | Materializes declarative project dependencies (`mise`, `devbox`, `nix`, `uv`, `pnpm`, `bun`, `npm`, `go`, `cargo`) on a target host |
| `sync_transcripts` | Runs multi-way additive transcript convergence across online fleet peers |
| `sync_setup` | Runs opt-in multi-way MCP & skills/rules sync (`action: "sync" \| "status"`) or local client bridging (`action: "bridge"`, e.g. `agy <-> claude`) |
