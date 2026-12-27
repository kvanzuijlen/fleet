# Routing & Profiles

`fleet` uses a two-stage hybrid router so obvious commands route in **0 ms** while ambiguous or natural-language tasks use an AI router—**with API keys completely optional**.

## Stage 1: Deterministic Rules (0 ms)

Evaluated first before calling any model:

1. **Explicit target:** `--host <name>` or `@<name> <command>`.
2. **User / profile regex rules:** Custom `match_regex` rules defined in `~/.config/fleet/config.json` or active profile.
3. **OS & hardware exclusivity:**

    - macOS-only tools (`xcodebuild`, `xcrun`, `simctl`, `swift`, `osascript`, `pod`) → `darwin` host.
    - Linux-only tools (`systemctl`, `apt`, `dnf`, `pacman`, `bpftrace`) → `linux` host.
    - CUDA/NVIDIA (`nvidia-smi`, `nvcc`) → CUDA host.
    - Single-host container runtime (`docker` vs `podman`) when uniquely installed.

## Stage 2: Fast AI Backends (API Keys Optional)

When Stage 1 doesn't match (for example, `pytest`, `go test ./...`, or a natural-language `--task`), `fleet` routes using your configured `router.mode` (default: `"auto"`):

### Zero-API-Key Options
1. **MCP Sampling (`sampling/createMessage`):** When invoked via `fleet mcp`, asks the host AI client (Antigravity / MCP client) to choose the best node using your existing client session.
2. **Client-Delegated Selection:** If the MCP client doesn't support sampling and no local/cloud router is configured, `fleet` returns the online candidate manifests cleanly so the calling agent picks the host explicitly.
3. **Local System One (`http://127.0.0.1:8000` — auto-detected in `auto` mode):**

    - **Strands Decider (Gemma 4 E2B, Apple Silicon MPS / GPU):**

        ```json
        "router": { "mode": "strands-decider", "endpoint": "http://127.0.0.1:8000" }
        ```

    - **Laya (ModernBERT, ~35 ms CPU-only):**

        ```json
        "router": { "mode": "laya", "model": "english", "endpoint": "http://127.0.0.1:8000" }
        ```

    - **Kev:**

        ```json
        "router": { "mode": "kev", "endpoint": "http://127.0.0.1:8000" }
        ```

4. **Local Ollama (`gemma4` / `functiongemma` — auto-detected on `127.0.0.1:11434`):**

    ```json
    "router": { "mode": "ollama", "model": "gemma4", "endpoint": "http://127.0.0.1:11434/v1" }
    ```

### Optional Cloud Fast Routers
- **TypeSafe AI Jev:** `{"mode": "jev", "model": "jev-latest", "api_key_env": "JEV_API_KEY"}`
- **Cloudflare Clef / Clef-Flash:** `{"mode": "clef-flash"}` (uses `CLOUDFLARE_ACCOUNT_ID` + `CLOUDFLARE_API_TOKEN`, or local `endpoint`)
- **Gemini Flash:** `{"mode": "gemini", "model": "gemini-2.5-flash", "api_key_env": "GEMINI_API_KEY"}`
- **Claude Haiku:** `{"mode": "anthropic", "model": "claude-3-5-haiku-latest", "api_key_env": "ANTHROPIC_API_KEY"}`
- **OpenAI / OpenAI-compatible:** `{"mode": "openai", "model": "gpt-4o-mini", "api_key_env": "OPENAI_API_KEY"}`

## Profiles (Work vs. Personal Scoping)

Scope which hosts, routing context, rules, and ephemeral env vars are visible to different projects or MCP servers:

```json
{
  "profiles": {
    "work": {
      "allow_hosts": ["linux-work"],
      "context": "Work repo targeting Linux x86_64. Route Linux builds, container tests, and GPU jobs to linux-work; keep lightweight local checks on the laptop.",
      "rules": [
        { "name": "linux-integration", "match_regex": "\\bmake integration\\b", "target_host": "linux-work" }
      ]
    },
    "personal": {
      "allow_tags": ["personal", "server"],
      "context": "Personal projects and side experiments.",
      "forward_dotenv": true
    }
  }
}
```

Use a profile via `--profile work`, `FLEET_PROFILE=work`, or the `profile` argument on any MCP tool call. Hard server-level `--allow-hosts`/`--deny-hosts`/`--allow-tags` restrictions passed to `fleet mcp` can never be widened by a per-call profile.
