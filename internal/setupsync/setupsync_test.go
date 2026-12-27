package setupsync

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecretRedactionHomeTranslationAndPreserveExistingSecrets(t *testing.T) {
	macHome := filepath.Join(t.TempDir(), "Users", "alice")
	linuxHome := filepath.Join(t.TempDir(), "home", "alice")

	macPaths := ClientPathsFromHome(macHome)
	linuxPaths := ClientPathsFromHome(linuxHome)

	// Seed macOS Antigravity mcp_config.json with an HTTP server (with Bearer secret) and a stdio server (with macOS $HOME path + secret env + ${VAR} ref).
	mustWrite(t, macPaths.AgyMCPConfig, `{
  "mcpServers": {
    "home-assistant": {
      "url": "http://192.168.178.10:8123/mcp",
      "headers": {
        "Authorization": "Bearer super-secret-jwt-token",
        "X-Custom": "plain-value"
      }
    },
    "fleet": {
      "command": "`+macHome+`/.local/bin/fleet",
      "args": ["mcp", "--config", "`+macHome+`/.config/fleet/config.json"],
      "env": {
        "OPENAI_API_KEY": "sk-1234567890abcdef1234",
        "SAFE_REF": "${EXISTING_ENV_VAR}",
        "LOG_LEVEL": "info"
      }
    }
  }
}`)

	// Export from macOS with IncludeSecrets=false (default).
	snap, err := ExportClientMCP("agy", macPaths, DefaultExportOptions())
	if err != nil {
		t.Fatalf("ExportClientMCP: %v", err)
	}
	if len(snap.Servers) != 2 {
		t.Fatalf("expected 2 servers, got %d", len(snap.Servers))
	}
	fleetSrv := snap.Servers["fleet"]
	if fleetSrv.Command != "${HOME}/.local/bin/fleet" {
		t.Errorf("Command not tokenized: %q", fleetSrv.Command)
	}
	if fleetSrv.Env["OPENAI_API_KEY"] != RedactedPlaceholder {
		t.Errorf("OPENAI_API_KEY should be redacted, got %q", fleetSrv.Env["OPENAI_API_KEY"])
	}
	if fleetSrv.Env["SAFE_REF"] != "${EXISTING_ENV_VAR}" || fleetSrv.Env["LOG_LEVEL"] != "info" {
		t.Errorf("non-secret env modified: %+v", fleetSrv.Env)
	}
	if snap.Servers["home-assistant"].Headers["Authorization"] != RedactedPlaceholder {
		t.Errorf("Authorization header should be redacted")
	}

	// Pre-populate Linux with an existing real Authorization token for home-assistant.
	mustWrite(t, linuxPaths.AgyMCPConfig, `{
  "mcpServers": {
    "home-assistant": {
      "url": "http://192.168.178.10:8123/mcp",
      "headers": {
        "Authorization": "Bearer linux-local-real-token"
      }
    }
  }
}`)

	// Merge into Linux: ${HOME} must expand to linuxHome AND linux's real Authorization token must NOT be clobbered!
	rep, err := MergeClientMCP("agy", snap.Servers, linuxPaths, false)
	if err != nil {
		t.Fatalf("MergeClientMCP: %v", err)
	}
	if len(rep.Added) != 1 || rep.Added[0] != "fleet" {
		t.Fatalf("expected fleet added, got %+v", rep)
	}

	reRead, err := readJSONMCPServers(linuxPaths.AgyMCPConfig)
	if err != nil {
		t.Fatal(err)
	}
	if reRead["fleet"].Command != linuxHome+"/.local/bin/fleet" {
		t.Errorf("Linux command = %q, want %q", reRead["fleet"].Command, linuxHome+"/.local/bin/fleet")
	}
	if reRead["home-assistant"].Headers["Authorization"] != "Bearer linux-local-real-token" {
		t.Errorf("existing local secret was clobbered! got %q", reRead["home-assistant"].Headers["Authorization"])
	}
}

func TestBridgeAgyAndClaudeMCPsAndSkills(t *testing.T) {
	home := t.TempDir()
	paths := ClientPathsFromHome(home)

	// Antigravity has esphome-mcp + a skill in ~/.agents/skills/my-agy-skill/SKILL.md
	mustWrite(t, paths.AgyMCPConfig, `{
  "mcpServers": {
    "esphome": { "url": "http://hassio:8099/mcp" }
  }
}`)
	mustWrite(t, filepath.Join(paths.AgentsSkillsDir, "my-agy-skill", "SKILL.md"), "# Agy Skill\n")

	// Claude Code has github MCP + unrelated settings + a skill in ~/.claude/skills/my-claude-skill/SKILL.md
	mustWrite(t, paths.ClaudeConfig, `{
  "numStartups": 42,
  "mcpServers": {
    "github": {
      "type": "http",
      "url": "https://api.githubcopilot.com/mcp",
      "headers": { "Authorization": "Bearer ghp_secret1234567890" }
    }
  }
}`)
	mustWrite(t, filepath.Join(paths.ClaudeSkillsDir, "my-claude-skill", "SKILL.md"), "# Claude Skill\n")

	rep, err := BridgeClients([]string{"agy", "claude"}, paths, DefaultExportOptions(), true, false)
	if err != nil {
		t.Fatalf("BridgeClients: %v", err)
	}
	if len(rep.MCPReports) != 2 {
		t.Fatalf("expected 2 MCP reports, got %d", len(rep.MCPReports))
	}

	// Verify Claude Code kept numStartups=42 AND gained esphome AND kept its real github secret.
	rawClaude, _ := os.ReadFile(paths.ClaudeConfig)
	var claudeDoc map[string]any
	_ = json.Unmarshal(rawClaude, &claudeDoc)
	if claudeDoc["numStartups"] != float64(42) {
		t.Errorf("Claude config lost numStartups: %v", claudeDoc["numStartups"])
	}
	claudeSrvs, _ := readJSONMCPServers(paths.ClaudeConfig)
	if _, ok := claudeSrvs["esphome"]; !ok {
		t.Errorf("Claude missing bridged esphome server: %+v", claudeSrvs)
	}
	if claudeSrvs["github"].Headers["Authorization"] != "Bearer ghp_secret1234567890" {
		t.Errorf("Claude github secret was overwritten: %+v", claudeSrvs["github"].Headers)
	}

	// Verify Antigravity gained github (with redacted token).
	agySrvs, _ := readJSONMCPServers(paths.AgyMCPConfig)
	if agySrvs["github"].URL != "https://api.githubcopilot.com/mcp" {
		t.Errorf("Agy missing bridged github server: %+v", agySrvs)
	}
	if agySrvs["github"].Headers["Authorization"] != RedactedPlaceholder {
		t.Errorf("Agy github secret should be redacted, got %q", agySrvs["github"].Headers["Authorization"])
	}

	// Verify skills synced in BOTH directions!
	if _, err := os.Stat(filepath.Join(paths.ClaudeSkillsDir, "my-agy-skill", "SKILL.md")); err != nil {
		t.Errorf("Claude missing bridged skill my-agy-skill: %v", err)
	}
	if _, err := os.Stat(filepath.Join(paths.AgentsSkillsDir, "my-claude-skill", "SKILL.md")); err != nil {
		t.Errorf("Agy missing bridged skill my-claude-skill: %v", err)
	}
}

func TestCodexTOMLRoundTripPreservesOtherSections(t *testing.T) {
	home := t.TempDir()
	paths := ClientPathsFromHome(home)
	mustWrite(t, paths.CodexConfig, `model = "o3"

[features]
shell_snapshot = true

[mcp_servers.existing]
url = "http://localhost:9000/mcp"
`)

	_, err := MergeClientMCP("codex", map[string]PortableMCPServer{
		"fleet": {
			Name:      "fleet",
			Transport: "stdio",
			Command:   "${HOME}/.local/bin/fleet",
			Args:      []string{"mcp"},
		},
	}, paths, false)
	if err != nil {
		t.Fatalf("MergeClientMCP codex: %v", err)
	}

	raw, _ := os.ReadFile(paths.CodexConfig)
	txt := string(raw)
	if !strings.Contains(txt, `model = "o3"`) || !strings.Contains(txt, `shell_snapshot = true`) {
		t.Fatalf("lost non-MCP Codex TOML settings:\n%s", txt)
	}
	got, err := readCodexTOMLMCPServers(paths.CodexConfig)
	if err != nil {
		t.Fatal(err)
	}
	if got["existing"].URL != "http://localhost:9000/mcp" || got["fleet"].Command != home+"/.local/bin/fleet" {
		t.Fatalf("unexpected Codex round-trip servers: %+v", got)
	}
}

func TestInstallFleetMCPAllClients(t *testing.T) {
	home := t.TempDir()
	paths := ClientPathsFromHome(home)

	// Pre-populate an existing MCP server in Claude & Cursor to confirm additive preservation.
	mustWrite(t, paths.ClaudeConfig, `{"numStartups": 42, "mcpServers": {"keepme": {"url": "http://localhost:9999/mcp"}}}`)
	mustWrite(t, paths.CursorConfig, `{"mcpServers": {"existing": {"command": "npx", "args": ["foo"]}}}`)

	reps, err := InstallFleetMCP([]string{"agy", "claude", "codex", "cursor"}, paths, InstallMCPOptions{
		ServerName: "fleet-work",
		BinaryPath: "/usr/local/bin/fleet",
		Profile:    "work",
		AllowHosts: "trycoo",
	})
	if err != nil {
		t.Fatalf("InstallFleetMCP: %v", err)
	}
	if len(reps) != 4 {
		t.Fatalf("expected 4 reports, got %d", len(reps))
	}
	for _, r := range reps {
		if r.Error != "" || len(r.Added) != 1 || r.Added[0] != "fleet-work" {
			t.Fatalf("unexpected report for %s: %+v", r.Client, r)
		}
	}

	// Verify Claude kept numStartups + keepme and added fleet-work with --profile work.
	rawClaude, _ := os.ReadFile(paths.ClaudeConfig)
	if !strings.Contains(string(rawClaude), `"numStartups"`) || !strings.Contains(string(rawClaude), `"keepme"`) {
		t.Fatalf("Claude config lost existing keys: %s", string(rawClaude))
	}
	claudeSnap, err := ExportClientMCP("claude", paths, DefaultExportOptions())
	if err != nil {
		t.Fatal(err)
	}
	gotSrv := claudeSnap.Servers["fleet-work"]
	if gotSrv.Command != "/usr/local/bin/fleet" || strings.Join(gotSrv.Args, " ") != "mcp --profile work --allow-hosts trycoo" {
		t.Fatalf("unexpected installed fleet-work entry: %+v", gotSrv)
	}

	// Verify Cursor kept existing server + added fleet-work.
	cursorSnap, err := ExportClientMCP("cursor", paths, DefaultExportOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cursorSnap.Servers["existing"]; !ok {
		t.Fatalf("Cursor config lost existing server")
	}
	if _, ok := cursorSnap.Servers["fleet-work"]; !ok {
		t.Fatalf("Cursor config missing fleet-work")
	}

	// Verify HTTP mode works cleanly too.
	httpReps, err := InstallFleetMCP([]string{"agy"}, paths, InstallMCPOptions{
		ServerName: "fleet-ha",
		HTTPURL:    "http://hassio.local:7420/mcp",
		Token:      "ha-secret",
	})
	if err != nil || len(httpReps) != 1 || len(httpReps[0].Added) != 1 {
		t.Fatalf("HTTP install failed: reps=%+v err=%v", httpReps, err)
	}

	if _, err := InstallFleetMCP(nil, paths, InstallMCPOptions{}); err == nil {
		t.Errorf("expected error when no clients passed")
	}
	if _, err := InstallFleetMCP([]string{"unknown-client"}, paths, InstallMCPOptions{}); err == nil {
		t.Errorf("expected error for unknown client")
	}
}

func TestSetupSyncHardeningTOMLJSONPreservationAndURLArgRedaction(t *testing.T) {
	t.Run("Codex TOML preserves multiline args, dotted names, subtables, and extra keys", func(t *testing.T) {
		home := t.TempDir()
		paths := ClientPathsFromHome(home)
		mustWrite(t, paths.CodexConfig, `model = "o3"

[mcp_servers."my.dotted"]
command = "/usr/bin/node" # inline comment
args = [
  '--flag',
  "hello \"world\"",
]
startup_timeout_sec = 30
bearer_token_env_var = "MY_TOK"

[mcp_servers."my.dotted".env]
PLAIN = "ok"

[mcp_servers.remote]
url = "https://example.com/mcp"

[mcp_servers.remote.http_headers]
Authorization = "Bearer secret123"
`)
		got, err := readCodexTOMLMCPServers(paths.CodexConfig)
		if err != nil {
			t.Fatalf("readCodexTOMLMCPServers: %v", err)
		}
		dotted := got["my.dotted"]
		if dotted.Command != "/usr/bin/node" || len(dotted.Args) != 2 || dotted.Args[0] != "--flag" || dotted.Args[1] != `hello "world"` {
			t.Fatalf("unexpected dotted server: %+v", dotted)
		}
		if got["remote"].Headers["Authorization"] != "Bearer secret123" {
			t.Fatalf("missing http_headers: %+v", got["remote"])
		}

		// Merge another server and verify extra keys + dotted server + subtables survive.
		if _, err := MergeClientMCP("codex", map[string]PortableMCPServer{
			"added": {Name: "added", Transport: "http", URL: "https://new.example/mcp"},
		}, paths, false); err != nil {
			t.Fatalf("MergeClientMCP codex: %v", err)
		}
		raw, _ := os.ReadFile(paths.CodexConfig)
		txt := string(raw)
		for _, want := range []string{`startup_timeout_sec = 30`, `bearer_token_env_var = "MY_TOK"`, `[mcp_servers."my.dotted"]`, `[mcp_servers.remote.http_headers]`} {
			if !strings.Contains(txt, want) {
				t.Errorf("Codex config missing %q:\n%s", want, txt)
			}
		}
	})

	t.Run("JSON merge preserves unknown server keys and DryRun does not write", func(t *testing.T) {
		home := t.TempDir()
		paths := ClientPathsFromHome(home)
		mustWrite(t, paths.AgyMCPConfig, `{
  "mcpServers": {
    "demo": {
      "command": "node",
      "args": ["a.js"],
      "cwd": "/tmp/work",
      "timeout": 60,
      "autoApprove": ["read_file"]
    }
  }
}`)
		// DryRun leaves file untouched.
		rep, err := MergeClientMCP("agy", map[string]PortableMCPServer{
			"new-srv": {Name: "new-srv", Transport: "http", URL: "http://127.0.0.1:8080/mcp"},
		}, paths, true)
		if err != nil || len(rep.Added) != 1 {
			t.Fatalf("DryRun merge = %+v, %v", rep, err)
		}
		rawBefore, _ := os.ReadFile(paths.AgyMCPConfig)
		if strings.Contains(string(rawBefore), "new-srv") {
			t.Fatalf("DryRun wrote to disk")
		}

		// Live update of "demo" preserves cwd/timeout/autoApprove.
		if _, err := MergeClientMCP("agy", map[string]PortableMCPServer{
			"demo": {Name: "demo", Transport: "stdio", Command: "node", Args: []string{"b.js"}},
		}, paths, false); err != nil {
			t.Fatal(err)
		}
		rawAfter, _ := os.ReadFile(paths.AgyMCPConfig)
		for _, keep := range []string{`"cwd"`, `"timeout"`, `"autoApprove"`} {
			if !strings.Contains(string(rawAfter), keep) {
				t.Errorf("JSON merge dropped extra field %s:\n%s", keep, string(rawAfter))
			}
		}
	})

	t.Run("URL query/userinfo and Args secret redaction plus MergeClientSnapshots", func(t *testing.T) {
		home := t.TempDir()
		paths := ClientPathsFromHome(home)
		mustWrite(t, paths.AgyMCPConfig, `{
  "mcpServers": {
    "api": {
      "url": "https://user:superpass@api.example.com/mcp?api_key=realkey123&mode=fast"
    },
    "cli": {
      "command": "tool",
      "args": ["--token=mysecret", "--api-key", "othersecret", "--verbose"]
    }
  }
}`)
		snap, err := ExportClientMCP("agy", paths, DefaultExportOptions())
		if err != nil {
			t.Fatal(err)
		}
		apiURL := snap.Servers["api"].URL
		if strings.Contains(apiURL, "superpass") || strings.Contains(apiURL, "realkey123") || !strings.Contains(apiURL, "mode=fast") {
			t.Fatalf("URL secret redaction failed: %q", apiURL)
		}
		cliArgs := strings.Join(snap.Servers["cli"].Args, " ")
		if strings.Contains(cliArgs, "mysecret") || strings.Contains(cliArgs, "othersecret") || !strings.Contains(cliArgs, "--verbose") {
			t.Fatalf("Args secret redaction failed: %q", cliArgs)
		}

		union := MergeClientSnapshots([]string{"agy"}, []HostMCPExport{
			{NodeName: "a", Clients: map[string]ClientSnapshot{"agy": snap}},
		})
		if len(union["agy"]) != 2 {
			t.Fatalf("MergeClientSnapshots = %+v", union)
		}
	})

	t.Run("empty mcp_config.json is treated as empty server map", func(t *testing.T) {
		home := t.TempDir()
		paths := ClientPathsFromHome(home)
		mustWrite(t, paths.AgyMCPConfig, "   \n")
		snap, err := ExportClientMCP("agy", paths, DefaultExportOptions())
		if err != nil {
			t.Fatalf("ExportClientMCP on empty file failed: %v", err)
		}
		if len(snap.Servers) != 0 {
			t.Fatalf("expected 0 servers, got %d", len(snap.Servers))
		}
	})
}

func mustWrite(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}
