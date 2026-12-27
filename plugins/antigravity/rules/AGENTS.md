# `fleet` Cross-Host Execution Rules

- When the `fleet` MCP server is enabled and a task requires a different OS, architecture, or accelerator than the current machine (for example, Linux-native builds, `systemd`, `x86_64` container benchmarks, or NVIDIA CUDA on a macOS host; or `xcodebuild`/macOS builds from Linux), prefer `fleet`'s `run_command` or `route_preview` MCP tools instead of manually writing ad-hoc `ssh` or `scp` scripts.
- Call `list_devices` first if you need to see available hosts, active profiles, or detected toolchains.
- Pass concise `context` (and `profile` when work/personal profiles are configured) to `route_preview` / `run_command` so host routing stays accurate.
- For setup, adding new machines, configuring profiles, syncing setups, or troubleshooting `fleet`, load the `fleet-setup` skill.
