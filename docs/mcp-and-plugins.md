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
| `list_devices` | Lists fleet devices visible in the active profile (OS, arch, GPUs, 1/5/15m load, tags, tools, transport, online status) plus available profiles — renders the interactive **Fleet Devices** MCP App (`ui://fleet/devices.html`) |
| `route_preview` | Dry-run routing preview for a `task` or `command` without syncing or executing |
| `run_command` | Routes, syncs workspace deltas, materializes environments, supports single `command` or multi-line `commands` (`string[]`), `remote_cwd`, concurrent `--hosts`/`--tags` fan-out, progress-bar folding, and auto-detaching background jobs (emitting MCP `notifications/message` when detached jobs finish) — renders the **Fleet Terminal** MCP App (`ui://fleet/terminal.html`) |
| `manage_jobs` | Lists, inspects (`status`), waits event-driven with progress heartbeats (`wait`), or cancels (`cancel`) background/auto-detached jobs across fleet hosts — renders the interactive **Fleet Jobs** MCP App (`ui://fleet/jobs.html`) |
| `sync_workspace` | Pushes `.gitignore`-aware workspace deltas (excluding `.env` secrets) to a specific host |
| `ensure_environment` | Materializes declarative project dependencies (`mise`, `devbox`, `nix`, `uv`, `pnpm`, `bun`, `npm`, `go`, `cargo`) on a target host |
| `sync_transcripts` | Runs multi-way additive transcript convergence across online fleet peers |
| `sync_setup` | Runs opt-in multi-way MCP & skills/rules sync (`action: "sync" \| "status"`) or local client bridging (`action: "bridge"`, e.g. `agy <-> claude`) |

## Interactive MCP Apps (SEP-1865 / Antigravity)

`fleet mcp` bundles self-contained, zero-network Material You MCP App HTML views (`text/html;profile=mcp-app`) that adapt automatically to light/dark host themes:

- **Inline in chat (`list_devices`, `manage_jobs`, `run_command`):** Calling `list_devices` (`ui://fleet/devices.html`), `manage_jobs` (`ui://fleet/jobs.html`), or `run_command` (`ui://fleet/terminal.html`) renders the interactive Material You view directly inline in the conversation — with profile filter pills, 1/5/15m load bars, GPU chips, toggleable **"Use in chat"** host context attachment, job status/host filters, and ANSI log drill-down with **`← All Jobs`**.
- **Live Side Pane & Sidebar Dashboards (`open_fleet_devices`, `open_fleet_jobs`):** Dedicated `aux_pane` + `global` entrypoints openable anytime from Antigravity's side pane **`+`** menu or left sidebar (**Fleet Devices** / **Fleet Jobs**) with **`Auto: 5s`** polling enabled automatically (pausing when hidden, toggleable via the connected `Auto: 5s | Refresh` button group).
