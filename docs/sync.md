# Workspace, Transcript & Setup Sync

`fleet` handles three distinct kinds of synchronization, each designed to be safe, additive, and secret-conscious.

## 1. Workspace Delta Sync & Environment Bootstrap

Whenever `fleet run` or `fleet shell` targets a remote peer:

1. **Delta Push:** Scans your workspace respecting `.gitignore`, hashes files with SHA-256, and uploads only changed files in a tar.gz delta.
2. **Secret Protection:** `.env` and `.env.local` are **never** written to remote disks. Pass `--env-file .env` (or `forward_dotenv: true` in a profile) to forward variables ephemerally in memory for the single command only.
3. **Declarative Env Bootstrap:** Automatically detects and caches lockfile-hashed toolchains (`mise`, `devbox`, `nix`, `devcontainer`, `uv`, `requirements.txt`, `pnpm`, `bun`, `npm`, `go`, `cargo`) on the remote host.
4. **Pull-Back:** Any files created or modified by the remote command are pulled back to your local workspace automatically (disable with `--no-pull`).

## 2. Multi-Way AI Session Transcript Sync (`fleet transcripts`)

Keep your AI coding conversations available across every machine in your fleet using a two-phase multi-way additive merge:

- **Phase 1:** Pulls newer/missing transcripts from all online peers into the controlling machine.
- **Phase 2:** Pushes the converged union back out to all online peers.
- **Never deletes files:** Uses newest/largest-wins conflict resolution, and performs **line-level union merging** on append-only JSONL files like `~/.claude/history.jsonl`.
- **Strictly allowlisted roots:** Only syncs well-known transcript directories (`~/.claude/projects`, `~/.claude/history.jsonl`, `~/.gemini/antigravity/{brain,conversations,annotations}`, `~/.codex/sessions`). Credentials and sockets are never exposed.
- **3-layer SQLite WAL protection:**
  1. **Sidecar & backup exclusion:** `*-wal`, `*-shm`, `*-journal`, and `*.bak` files are always excluded on scan, pack, and unpack so sidecars are never mixed across hosts.
  2. **Locked active DBs + safe online backup guard:** Any `.db`/`.sqlite`/`.sqlite3` file with an active sibling `-wal`/`-shm`/`-journal` is marked `locked` during scan (skipped in both push and pull directions until closed/checkpointed); if a database becomes active between scan and pack, `fleet` takes a consistent snapshot via `sqlite3 .backup` (or skips it rather than raw-copying).
  3. **Target-side write protection:** Unpack refuses to overwrite any local SQLite database that currently has an active `-wal`, `-shm`, or `-journal` on disk, protecting open conversations even from older peers.

```bash
fleet transcripts status                          # dry-run preview
fleet transcripts sync                            # multi-way sync across all peers
fleet transcripts sync --source claude --host linux-box  # targeted sync
```

## 3. Fleet Mesh & Opt-In Client Setup Sync (`fleet setup`)

By default, `fleet setup sync` syncs **Fleet-native config only** — your token-free peer mesh (`~/.config/fleet/peers.json`) and portable routing profiles (`~/.config/fleet/profiles.json`). Third-party AI client configs (MCP servers and skills/rules across Antigravity, Claude Code, Codex, and Cursor) are **strictly opt-in** via `--mcp`, `--skills`, or `--all`.

```bash
# Default: sync Fleet peers.json & profiles.json only
fleet setup status
fleet setup sync

# Opt in to third-party AI client configs
fleet setup sync --mcp                   # + MCP server configs (HTTP + stdio)
fleet setup sync --skills                # + skills & rules
fleet setup sync --all                   # peers + profiles + MCP + skills
fleet setup sync --mcp --include-secrets # also copy inline API keys/tokens across trusted hosts

# Bridge MCP servers and skills locally between Antigravity and Claude Code
fleet setup bridge --dry-run
fleet setup bridge --clients agy,claude
```

### Built-In Safety Guarantees
- **Cross-OS `${HOME}` translation:** macOS `/Users/<u1>/...` paths in stdio commands, args, and env are tokenized to `${HOME}/...` on export and expanded to `/home/<u2>/...` on Linux peers.
- **Secret redaction by default:** Inline API keys, Bearer headers, and tokens are replaced with `__FLEET_REDACTED__` unless `--include-secrets` is passed.
- **Non-destructive secret merge:** An incoming `__FLEET_REDACTED__` placeholder never overwrites an existing non-empty local secret.
- **Missing binary diagnostics:** Reports any stdio MCP executable missing from `PATH` on the target host.
- **Skills & rules synced:** `~/.agents/skills`, `~/.claude/skills`, `~/.claude/CLAUDE.md`, and `~/.gemini/config/skills` (additive newest/largest-wins; never deletes files).
