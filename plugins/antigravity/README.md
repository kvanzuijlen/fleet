# Fleet Plugin for Antigravity

Bundles the `fleet` MCP server, cross-host routing rules (`rules/AGENTS.md`), and the interactive `fleet-setup` skill.

## Install

Ensure `fleet` is on your `PATH` (e.g. `~/.local/bin/fleet`), then copy or symlink this directory into Antigravity's global plugins folder:

```bash
mkdir -p ~/.gemini/config/plugins
cp -R plugins/antigravity ~/.gemini/config/plugins/fleet
```

Or run `make install-plugin` from the repository root.
