package setupsync

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// InstallMCPOptions configures registering the `fleet` MCP server in one or more AI clients.
type InstallMCPOptions struct {
	ServerName  string // MCP entry name (default "fleet")
	BinaryPath  string // path to fleet binary (defaults to "fleet" if on PATH, else resolved os.Executable)
	Profile     string // optional --profile flag
	AllowHosts  string // optional --allow-hosts CSV
	DenyHosts   string // optional --deny-hosts CSV
	AllowTags   string // optional --allow-tags CSV
	DefaultHost string // optional --default-host
	Context     string // optional --context
	HTTPURL     string // optional Streamable HTTP URL (e.g. http://hassio.local:7420/mcp) instead of stdio
	Token       string // optional Bearer token for HTTPURL
	DryRun      bool
}

// InstallFleetMCP merges a `fleet` MCP server entry into each requested AI client config
// (`agy`, `claude`, `codex`, `cursor`) while preserving all existing MCP servers and non-MCP keys.
func InstallFleetMCP(clients []string, paths ClientPaths, opts InstallMCPOptions) ([]MergeReport, error) {
	if len(clients) == 0 {
		return nil, fmt.Errorf("specify at least one client (agy, claude, codex, cursor, or all)")
	}
	norm, err := NormalizeClientNames(clients)
	if err != nil {
		return nil, err
	}

	serverName := strings.TrimSpace(opts.ServerName)
	if serverName == "" {
		serverName = "fleet"
	}

	var srv PortableMCPServer
	if strings.TrimSpace(opts.HTTPURL) != "" {
		srv = PortableMCPServer{
			Name:      serverName,
			Transport: "http",
			URL:       strings.TrimSpace(opts.HTTPURL),
		}
		if tok := strings.TrimSpace(opts.Token); tok != "" {
			srv.Headers = map[string]string{
				"Authorization": "Bearer " + tok,
			}
		}
	} else {
		bin := strings.TrimSpace(opts.BinaryPath)
		if bin == "" {
			if _, lookErr := exec.LookPath("fleet"); lookErr == nil {
				bin = "fleet"
			} else if exe, exeErr := os.Executable(); exeErr == nil {
				bin = exe
			} else {
				bin = "fleet"
			}
		}
		args := []string{"mcp"}
		if p := strings.TrimSpace(opts.Profile); p != "" {
			args = append(args, "--profile", p)
		}
		if v := strings.TrimSpace(opts.AllowHosts); v != "" {
			args = append(args, "--allow-hosts", v)
		}
		if v := strings.TrimSpace(opts.DenyHosts); v != "" {
			args = append(args, "--deny-hosts", v)
		}
		if v := strings.TrimSpace(opts.AllowTags); v != "" {
			args = append(args, "--allow-tags", v)
		}
		if v := strings.TrimSpace(opts.DefaultHost); v != "" {
			args = append(args, "--default-host", v)
		}
		if v := strings.TrimSpace(opts.Context); v != "" {
			args = append(args, "--context", v)
		}
		srv = PortableMCPServer{
			Name:      serverName,
			Transport: "stdio",
			Command:   bin,
			Args:      args,
		}
	}

	incoming := map[string]PortableMCPServer{serverName: srv}
	reports := make([]MergeReport, 0, len(norm))
	for _, c := range norm {
		mr, err := MergeClientMCP(c, incoming, paths, opts.DryRun)
		if err != nil {
			mr.Error = err.Error()
		}
		reports = append(reports, mr)
	}
	return reports, nil
}

// ConfigPathForClient returns the config file path for a normalized client name.
func ConfigPathForClient(client string, paths ClientPaths) string {
	switch client {
	case "agy":
		return paths.AgyMCPConfig
	case "claude":
		return paths.ClaudeConfig
	case "codex":
		return paths.CodexConfig
	case "cursor":
		return paths.CursorConfig
	default:
		return ""
	}
}
