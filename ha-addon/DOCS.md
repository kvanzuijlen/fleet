# Fleet Hub — Home Assistant App

[![Open your Home Assistant instance and show the add add-on repository dialog with a specific repository URL pre-filled.](https://my.home-assistant.io/badges/supervisor_add_addon_repository.svg)](https://my.home-assistant.io/redirect/supervisor_add_addon_repository/?repository_url=https%3A%2F%2Fgithub.com%2Fkvanzuijlen%2Ffleet)

Always-on hub for [`fleet`](https://github.com/kvanzuijlen/fleet):

- **Home Assistant Sidebar Dashboard (`Ingress`)**: View all devices in your fleet, check live embedded `tsnet` status (with a one-click Tailscale login link if needed), inspect background jobs, upgrade outdated peers, and trigger multi-way session transcript syncs.
- **Always-on Multi-Way Transcript Sync**: Persists Claude Code (`~/.claude/projects`, `history.jsonl`), Antigravity / Agy CLI / IDE (`brain`, `conversations`, `annotations`), and Codex CLI (`~/.codex/sessions`) inside `/data/home` (included in Home Assistant backups).
- **Streamable HTTP MCP Server (`/mcp`)**: Connect Antigravity or Claude Code directly to `http://<ha-ip>:7420/mcp` (or `http://hassio-fleet:7420/mcp` over embedded `tsnet`) with `Authorization: Bearer <auth_token>`.
- **Automatic Hub Role**: Automatically identifies itself as a `hub` (`managed_runtime: "home-assistant"`) so it participates in transcript & peer mesh sync while being excluded from automatic command routing and `fleet upgrade`.

## Configuration

| Option | Description |
| :--- | :--- |
| `node_name` | Name advertised to your fleet (default: `hassio`). |
| `auth_token` | Shared fleet bearer token (paste `FLEET_DAEMON_TOKEN` from `~/.config/fleet/secrets.env` so all devices share one token). |
| `tags` | Comma-separated tags (default: `linux,homelab,homeassistant`). |
| `tsnet_enabled` | Join your Tailnet directly via embedded `tsnet` (no host/Docker Tailscale required). |
| `tsnet_hostname` | Tailnet hostname (default: `hassio-fleet`). |
| `ts_authkey` | Optional Tailscale auth key; if omitted, open the Fleet sidebar panel for a one-click Tailscale login link. |
| `sync_transcripts_interval` | Background multi-way transcript sync cadence (e.g. `5m`; empty disables background sync). |
| `transcript_sources` | Comma-separated sources: `claude,antigravity,codex` (or `all`). |
| `peers` | Optional initial peers (or leave empty and let `fleet setup sync` populate `/data/fleet/peers.json` automatically). |

## Joining Home Assistant to Your Fleet

```bash
fleet join hassio http://<ha-ip>:7420 \
  --fallback-transport tsnet \
  --fallback-address http://hassio-fleet:7420 \
  --tags linux,homelab,homeassistant

fleet setup sync
```

## Connecting via Streamable HTTP MCP

```json
{
  "mcpServers": {
    "fleet-ha": {
      "url": "http://<ha-ip>:7420/mcp",
      "headers": {
        "Authorization": "Bearer <your-fleet-token>"
      }
    }
  }
}
```
