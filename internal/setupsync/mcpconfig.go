package setupsync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// RedactedPlaceholder replaces inline secrets when IncludeSecrets is false.
// On merge, an incoming RedactedPlaceholder never overwrites an existing non-empty local secret.
const RedactedPlaceholder = "__FLEET_REDACTED__"

var mergeMu sync.Mutex

// PortableMCPServer is a client- and OS-neutral representation of a single MCP server entry.
// Paths starting with the exporting machine's $HOME are encoded as "${HOME}/..." and re-expanded
// to the target machine's $HOME on import.
type PortableMCPServer struct {
	Name      string            `json:"name"`
	Transport string            `json:"transport"`         // "http" or "stdio"
	URL       string            `json:"url,omitempty"`     // Streamable HTTP URL
	Headers   map[string]string `json:"headers,omitempty"` // HTTP headers (secrets redacted unless opted in)
	Command   string            `json:"command,omitempty"` // stdio executable
	Args      []string          `json:"args,omitempty"`    // stdio arguments
	Env       map[string]string `json:"env,omitempty"`     // stdio env vars (secrets redacted unless opted in)
	Disabled  bool              `json:"disabled,omitempty"`
}

// ClientSnapshot holds all normalized MCP servers exported from one client on one host.
type ClientSnapshot struct {
	Client       string                       `json:"client"` // "agy", "claude", "codex", "cursor"
	Servers      map[string]PortableMCPServer `json:"servers"`
	RedactedKeys []string                     `json:"redacted_keys,omitempty"`
}

// HostMCPExport is returned by GET /v1/setup/mcp.
type HostMCPExport struct {
	NodeName string                    `json:"node_name"`
	OS       string                    `json:"os"`
	Clients  map[string]ClientSnapshot `json:"clients"`
}

// MergeReport summarizes what changed when merging MCP servers into a client config.
type MergeReport struct {
	Client          string   `json:"client"`
	Added           []string `json:"added,omitempty"`
	Updated         []string `json:"updated,omitempty"`
	Unchanged       []string `json:"unchanged,omitempty"`
	RedactedKeys    []string `json:"redacted_keys,omitempty"`
	MissingBinaries []string `json:"missing_binaries,omitempty"`
	Error           string   `json:"error,omitempty"`
}

// ExportOptions controls how MCP servers are exported/filtered.
type ExportOptions struct {
	IncludeHTTP    bool
	IncludeStdio   bool
	IncludeSecrets bool
	HomeDir        string // defaults to os.UserHomeDir()
}

// DefaultExportOptions includes both HTTP and stdio servers while redacting inline secrets.
func DefaultExportOptions() ExportOptions {
	return ExportOptions{
		IncludeHTTP:    true,
		IncludeStdio:   true,
		IncludeSecrets: false,
	}
}

// ClientPaths holds the config file locations for supported AI clients (overridable in tests).
type ClientPaths struct {
	HomeDir         string
	AgyMCPConfig    string // ~/.gemini/config/mcp_config.json
	ClaudeConfig    string // ~/.claude.json
	CodexConfig     string // ~/.codex/config.toml
	CursorConfig    string // ~/.cursor/mcp.json
	AgentsSkillsDir string // ~/.agents/skills
	ClaudeSkillsDir string // ~/.claude/skills
	AgySkillsDir    string // ~/.gemini/config/skills
	ClaudeMDPath    string // ~/.claude/CLAUDE.md
}

// DefaultClientPaths resolves standard user paths under $HOME.
func DefaultClientPaths() (ClientPaths, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ClientPaths{}, fmt.Errorf("resolve home dir: %w", err)
	}
	return ClientPathsFromHome(home), nil
}

// ClientPathsFromHome builds standard ClientPaths rooted at home.
func ClientPathsFromHome(home string) ClientPaths {
	return ClientPaths{
		HomeDir:         home,
		AgyMCPConfig:    filepath.Join(home, ".gemini", "config", "mcp_config.json"),
		ClaudeConfig:    filepath.Join(home, ".claude.json"),
		CodexConfig:     filepath.Join(home, ".codex", "config.toml"),
		CursorConfig:    filepath.Join(home, ".cursor", "mcp.json"),
		AgentsSkillsDir: filepath.Join(home, ".agents", "skills"),
		ClaudeSkillsDir: filepath.Join(home, ".claude", "skills"),
		AgySkillsDir:    filepath.Join(home, ".gemini", "config", "skills"),
		ClaudeMDPath:    filepath.Join(home, ".claude", "CLAUDE.md"),
	}
}

// NormalizeClientNames normalizes aliases like "antigravity" -> "agy", "claude-code" -> "claude".
func NormalizeClientNames(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{"agy", "claude", "codex"}, nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, r := range raw {
		s := strings.ToLower(strings.TrimSpace(r))
		if s == "" {
			continue
		}
		if s == "all" {
			return []string{"agy", "claude", "codex"}, nil
		}
		switch s {
		case "agy", "antigravity":
			s = "agy"
		case "claude", "claude-code":
			s = "claude"
		case "codex":
			s = "codex"
		case "cursor":
			s = "cursor"
		default:
			return nil, fmt.Errorf("unknown client %q (valid: agy, claude, codex, cursor, all)", r)
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out, nil
}

func readClientMCP(client string, paths ClientPaths) (map[string]PortableMCPServer, error) {
	cfgPath := ConfigPathForClient(client, paths)
	if cfgPath == "" {
		return nil, fmt.Errorf("unsupported MCP client %q", client)
	}
	if client == "codex" {
		return readCodexTOMLMCPServers(cfgPath)
	}
	return readJSONMCPServers(cfgPath)
}

// ExportClientMCP reads and normalizes MCP servers for one client ("agy", "claude", "codex", or "cursor").
func ExportClientMCP(client string, paths ClientPaths, opts ExportOptions) (ClientSnapshot, error) {
	home := opts.HomeDir
	if home == "" {
		home = paths.HomeDir
	}
	snap := ClientSnapshot{
		Client:  client,
		Servers: make(map[string]PortableMCPServer),
	}

	rawServers, err := readClientMCP(client, paths)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return snap, nil
		}
		return snap, err
	}

	var redacted []string
	for name, srv := range rawServers {
		srv.Name = name
		if srv.Transport == "http" && !opts.IncludeHTTP {
			continue
		}
		if srv.Transport == "stdio" && !opts.IncludeStdio {
			continue
		}
		// Tokenize $HOME paths so macOS /Users/<u1> translates cleanly to Linux /home/<u2>.
		srv = tokenizeHome(srv, home)

		if !opts.IncludeSecrets {
			var red []string
			srv, red = redactServerSecrets(srv)
			redacted = append(redacted, red...)
		}
		snap.Servers[name] = srv
	}
	slices.Sort(redacted)
	snap.RedactedKeys = redacted
	return snap, nil
}

// MergeClientMCP additively merges incoming PortableMCPServers into a target client config.
// Existing host-local servers are preserved; existing non-empty secrets are never clobbered
// by RedactedPlaceholder. Concurrent merges are serialized.
func MergeClientMCP(client string, incoming map[string]PortableMCPServer, paths ClientPaths, dryRun bool) (MergeReport, error) {
	mergeMu.Lock()
	defer mergeMu.Unlock()

	report := MergeReport{Client: client}
	if len(incoming) == 0 {
		return report, nil
	}

	existing, err := readClientMCP(client, paths)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return report, err
	}
	if existing == nil {
		existing = make(map[string]PortableMCPServer)
	}

	merged := maps.Clone(existing)
	names := slices.Sorted(maps.Keys(incoming))

	missingSet := make(map[string]bool)
	for _, name := range names {
		inc := expandHome(incoming[name], paths.HomeDir)
		inc.Name = name

		prev, existed := existing[name]
		inc = preserveExistingSecrets(prev, inc)
		report.RedactedKeys = append(report.RedactedKeys, listRedactedKeys(inc)...)

		if inc.Transport == "stdio" && inc.Command != "" {
			if !commandExists(inc.Command) && !missingSet[inc.Command] {
				missingSet[inc.Command] = true
				report.MissingBinaries = append(report.MissingBinaries, fmt.Sprintf("%s (%s)", inc.Command, name))
			}
		}

		switch {
		case !existed:
			merged[name] = inc
			report.Added = append(report.Added, name)
		case !serversEqual(prev, inc):
			merged[name] = inc
			report.Updated = append(report.Updated, name)
		default:
			report.Unchanged = append(report.Unchanged, name)
		}
	}
	slices.Sort(report.RedactedKeys)
	slices.Sort(report.MissingBinaries)

	if dryRun || (len(report.Added) == 0 && len(report.Updated) == 0) {
		return report, nil
	}

	cfgPath := ConfigPathForClient(client, paths)
	if client == "codex" {
		err = writeCodexTOMLMCPServers(cfgPath, merged)
	} else {
		err = writeJSONMCPServers(cfgPath, merged, client)
	}
	return report, err
}

func readJSONMCPServers(path string) (map[string]PortableMCPServer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]PortableMCPServer{}, nil
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	rawMap, _ := doc["mcpServers"].(map[string]any)
	out := make(map[string]PortableMCPServer, len(rawMap))
	for name, val := range rawMap {
		m, ok := val.(map[string]any)
		if !ok {
			continue
		}
		srv := PortableMCPServer{Name: name}
		if u := firstStr(m["url"], m["serverUrl"]); u != "" {
			srv.Transport = "http"
			srv.URL = u
			srv.Headers = toStringMap(m["headers"])
		} else if cmd := firstStr(m["command"]); cmd != "" {
			srv.Transport = "stdio"
			srv.Command = cmd
			srv.Args = toStringSlice(m["args"])
			srv.Env = toStringMap(m["env"])
		} else {
			continue
		}
		if dis, ok := m["disabled"].(bool); ok {
			srv.Disabled = dis
		}
		out[name] = srv
	}
	return out, nil
}

func writeJSONMCPServers(path string, servers map[string]PortableMCPServer, client string) error {
	doc := make(map[string]any)
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read existing %s before merge: %w", path, err)
	}
	if err == nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &doc); err != nil {
			return fmt.Errorf("parse existing %s before merge: %w", path, err)
		}
	}

	existingRaw, _ := doc["mcpServers"].(map[string]any)
	encoded := make(map[string]any, len(servers))
	for name, srv := range servers {
		entry := make(map[string]any)
		// Preserve client-specific extra fields (e.g. cwd, timeout, autoApprove, serverUrl) on existing entries.
		if prevEntry, ok := existingRaw[name].(map[string]any); ok {
			maps.Copy(entry, prevEntry)
		}
		if srv.Transport == "http" {
			if client == "claude" {
				entry["type"] = "http"
			}
			delete(entry, "command")
			delete(entry, "args")
			delete(entry, "env")
			if _, hasServerURL := entry["serverUrl"]; hasServerURL && entry["url"] == nil {
				entry["serverUrl"] = srv.URL
			} else {
				entry["url"] = srv.URL
			}
			if len(srv.Headers) > 0 {
				entry["headers"] = srv.Headers
			} else {
				delete(entry, "headers")
			}
		} else {
			if client == "claude" {
				entry["type"] = "stdio"
			}
			delete(entry, "url")
			delete(entry, "serverUrl")
			delete(entry, "headers")
			entry["command"] = srv.Command
			if len(srv.Args) > 0 {
				entry["args"] = srv.Args
			} else {
				delete(entry, "args")
			}
			if len(srv.Env) > 0 {
				entry["env"] = srv.Env
			} else {
				delete(entry, "env")
			}
		}
		if srv.Disabled {
			entry["disabled"] = true
		} else {
			delete(entry, "disabled")
		}
		encoded[name] = entry
	}
	doc["mcpServers"] = encoded

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	return writeFileAtomic0600(path, out)
}

var tomlSectionRe = regexp.MustCompile(`^\s*\[([^\]]+)\]\s*$`)

// parseTOMLSectionPath splits a TOML table header like `mcp_servers."my.srv".http_headers`
// into unquoted path segments.
func parseTOMLSectionPath(sec string) []string {
	var parts []string
	var cur strings.Builder
	var quote rune
	escaped := false

	flush := func() {
		tok := strings.TrimSpace(cur.String())
		if tok != "" {
			parts = append(parts, unquoteTOMLString(tok))
		}
		cur.Reset()
	}

	for _, r := range sec {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if quote == '"' && r == '\\' {
			cur.WriteRune(r)
			escaped = true
			continue
		}
		if quote != 0 {
			cur.WriteRune(r)
			if r == quote {
				quote = 0
			}
			continue
		}
		switch r {
		case '"', '\'':
			quote = r
			cur.WriteRune(r)
		case '.':
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return parts
}

func classifyCodexSection(sec string) (serverName, subtable string, isMCP bool) {
	parts := parseTOMLSectionPath(sec)
	if len(parts) < 2 || parts[0] != "mcp_servers" {
		return "", "", false
	}
	if len(parts) == 2 {
		return parts[1], "", true
	}
	if len(parts) == 3 && (parts[2] == "env" || parts[2] == "http_headers") {
		return parts[1], parts[2], true
	}
	// Preserve unknown deeper subtables verbatim rather than dropping them.
	return "", "", false
}

// stripTOMLComment removes an unquoted inline `# ...` comment from a TOML line.
func stripTOMLComment(s string) string {
	var quote rune
	escaped := false
	for i, r := range s {
		if escaped {
			escaped = false
			continue
		}
		if quote == '"' && r == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			}
			continue
		}
		if r == '"' || r == '\'' {
			quote = r
			continue
		}
		if r == '#' {
			return strings.TrimSpace(s[:i])
		}
	}
	return strings.TrimSpace(s)
}

func isBalancedTOMLArray(s string) bool {
	depth := 0
	var quote rune
	escaped := false
	for _, r := range s {
		if escaped {
			escaped = false
			continue
		}
		if quote == '"' && r == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			}
			continue
		}
		switch r {
		case '"', '\'':
			quote = r
		case '[':
			depth++
		case ']':
			depth--
		}
	}
	return depth <= 0
}

func parseTOMLStringArray(raw string) ([]string, bool) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "[") || !strings.HasSuffix(s, "]") {
		return nil, false
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	if inner == "" {
		return []string{}, true
	}
	var out []string
	var cur strings.Builder
	var quote rune
	escaped := false

	flush := func() {
		tok := strings.TrimSpace(cur.String())
		if tok != "" {
			out = append(out, unquoteTOMLString(tok))
		}
		cur.Reset()
	}

	for _, r := range inner {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if quote == '"' && r == '\\' {
			cur.WriteRune(r)
			escaped = true
			continue
		}
		if quote != 0 {
			cur.WriteRune(r)
			if r == quote {
				quote = 0
			}
			continue
		}
		switch r {
		case '"', '\'':
			quote = r
			cur.WriteRune(r)
		case ',':
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return out, true
}

func readCodexTOMLMCPServers(path string) (map[string]PortableMCPServer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := make(map[string]PortableMCPServer)
	curServer := ""
	curSub := ""

	lines := strings.Split(string(data), "\n")
	for i := 0; i < len(lines); i++ {
		line := stripTOMLComment(lines[i])
		if line == "" {
			continue
		}
		if m := tomlSectionRe.FindStringSubmatch(line); m != nil {
			srvName, sub, isMCP := classifyCodexSection(strings.TrimSpace(m[1]))
			if isMCP {
				curServer = srvName
				curSub = sub
				if _, ok := out[curServer]; !ok {
					out[curServer] = PortableMCPServer{Name: curServer}
				}
			} else {
				curServer = ""
				curSub = ""
			}
			continue
		}
		if curServer == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = unquoteTOMLString(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		// Accumulate multi-line arrays (e.g. args = [\n "a",\n "b"\n]).
		for strings.HasPrefix(v, "[") && !isBalancedTOMLArray(v) && i+1 < len(lines) {
			i++
			next := stripTOMLComment(lines[i])
			if next != "" {
				v += " " + next
			}
		}

		srv := out[curServer]
		switch curSub {
		case "env":
			if srv.Env == nil {
				srv.Env = make(map[string]string)
			}
			srv.Env[k] = unquoteTOMLString(v)
		case "http_headers":
			if srv.Headers == nil {
				srv.Headers = make(map[string]string)
			}
			srv.Headers[k] = unquoteTOMLString(v)
		default:
			switch k {
			case "url":
				srv.Transport = "http"
				srv.URL = unquoteTOMLString(v)
			case "command":
				srv.Transport = "stdio"
				srv.Command = unquoteTOMLString(v)
			case "args":
				if arr, ok := parseTOMLStringArray(v); ok {
					srv.Args = arr
				}
			case "disabled":
				if strings.EqualFold(v, "true") {
					srv.Disabled = true
				}
			}
		}
		out[curServer] = srv
	}

	for k, v := range out {
		if v.Transport == "" {
			delete(out, k)
		}
	}
	return out, nil
}

func writeCodexTOMLMCPServers(path string, servers map[string]PortableMCPServer) error {
	var preserved []string
	extraServerLines := make(map[string][]string)

	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read existing %s before merge: %w", path, err)
	}
	if err == nil {
		lines := strings.Split(string(data), "\n")
		curServer := ""
		curSub := ""
		inManaged := false
		for i := 0; i < len(lines); i++ {
			rawLine := lines[i]
			trimmed := stripTOMLComment(rawLine)
			if m := tomlSectionRe.FindStringSubmatch(trimmed); m != nil {
				srvName, sub, isMCP := classifyCodexSection(strings.TrimSpace(m[1]))
				inManaged = isMCP
				curServer = srvName
				curSub = sub
				if !inManaged {
					preserved = append(preserved, rawLine)
				}
				continue
			}
			if !inManaged {
				preserved = append(preserved, rawLine)
				continue
			}
			// Inside a managed [mcp_servers.<name>] main block: preserve extra non-managed keys
			// (such as bearer_token_env_var, startup_timeout_sec, enabled, tool_timeout_sec).
			if curSub == "" && trimmed != "" {
				if k, v, ok := strings.Cut(trimmed, "="); ok {
					key := unquoteTOMLString(strings.TrimSpace(k))
					val := strings.TrimSpace(v)
					if key == "url" || key == "command" || key == "args" || key == "disabled" {
						// Skip continuation lines of a multi-line managed args array.
						for strings.HasPrefix(val, "[") && !isBalancedTOMLArray(val) && i+1 < len(lines) {
							i++
							val += " " + stripTOMLComment(lines[i])
						}
						continue
					}
					extraServerLines[curServer] = append(extraServerLines[curServer], rawLine)
					for strings.HasPrefix(val, "[") && !isBalancedTOMLArray(val) && i+1 < len(lines) {
						i++
						extraServerLines[curServer] = append(extraServerLines[curServer], lines[i])
						val += " " + stripTOMLComment(lines[i])
					}
				}
			}
		}
	}

	var b strings.Builder
	base := strings.TrimRight(strings.Join(preserved, "\n"), "\n")
	if base != "" {
		b.WriteString(base)
		b.WriteString("\n\n")
	}

	for _, name := range slices.Sorted(maps.Keys(servers)) {
		srv := servers[name]
		fmt.Fprintf(&b, "[mcp_servers.%s]\n", tomlKey(name))
		if srv.Transport == "http" {
			fmt.Fprintf(&b, "url = %q\n", srv.URL)
		} else {
			fmt.Fprintf(&b, "command = %q\n", srv.Command)
			if len(srv.Args) > 0 {
				argsJSON, _ := json.Marshal(srv.Args)
				fmt.Fprintf(&b, "args = %s\n", string(argsJSON))
			}
		}
		if srv.Disabled {
			b.WriteString("disabled = true\n")
		}
		for _, extra := range extraServerLines[name] {
			b.WriteString(extra)
			b.WriteByte('\n')
		}
		if srv.Transport == "http" && len(srv.Headers) > 0 {
			fmt.Fprintf(&b, "\n[mcp_servers.%s.http_headers]\n", tomlKey(name))
			for _, hk := range slices.Sorted(maps.Keys(srv.Headers)) {
				fmt.Fprintf(&b, "%s = %q\n", tomlKey(hk), srv.Headers[hk])
			}
		}
		if srv.Transport != "http" && len(srv.Env) > 0 {
			fmt.Fprintf(&b, "\n[mcp_servers.%s.env]\n", tomlKey(name))
			for _, ek := range slices.Sorted(maps.Keys(srv.Env)) {
				fmt.Fprintf(&b, "%s = %q\n", tomlKey(ek), srv.Env[ek])
			}
		}
		b.WriteString("\n")
	}

	return writeFileAtomic0600(path, []byte(b.String()))
}

func writeFileAtomic0600(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".fleet-mcp-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() { _ = os.Remove(tmp) }
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

func mapServerStrings(srv PortableMCPServer, fn func(string) string) PortableMCPServer {
	srv = cloneServer(srv)
	srv.Command = fn(srv.Command)
	for i, a := range srv.Args {
		srv.Args[i] = fn(a)
	}
	for k, v := range srv.Env {
		srv.Env[k] = fn(v)
	}
	return srv
}

func tokenizeHome(srv PortableMCPServer, home string) PortableMCPServer {
	home = strings.TrimRight(home, "/")
	if home == "" {
		return srv
	}
	return mapServerStrings(srv, func(s string) string {
		if s == home {
			return "${HOME}"
		}
		if strings.HasPrefix(s, home+"/") {
			return "${HOME}" + strings.TrimPrefix(s, home)
		}
		return s
	})
}

func cloneServer(srv PortableMCPServer) PortableMCPServer {
	srv.Args = slices.Clone(srv.Args)
	srv.Env = maps.Clone(srv.Env)
	srv.Headers = maps.Clone(srv.Headers)
	return srv
}

func expandHome(srv PortableMCPServer, home string) PortableMCPServer {
	home = strings.TrimRight(home, "/")
	if home == "" {
		return cloneServer(srv)
	}
	return mapServerStrings(srv, func(s string) string {
		return strings.ReplaceAll(s, "${HOME}", home)
	})
}

var (
	secretKeyRe = regexp.MustCompile(`(?i)(token|secret|key|password|passwd|pass|auth|credential|cookie|private|bearer|pat|jwt|session)`)
	secretValRe = regexp.MustCompile(`^(Bearer\s+\S+|Basic\s+\S+|sk-[A-Za-z0-9_-]{12,}|gh[pousr]_[A-Za-z0-9]{12,}|xox[baprs]-[A-Za-z0-9-]+|AIza[A-Za-z0-9_-]{20,}|tskey-[A-Za-z0-9_-]+|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,})`)
)

func isSecretKV(k, v string) bool {
	v = strings.TrimSpace(v)
	if v == "" || v == RedactedPlaceholder {
		return false
	}
	// Exempt braced env-var references like ${MY_TOKEN} without redacting.
	if strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}") {
		return false
	}
	if secretKeyRe.MatchString(k) {
		return true
	}
	return secretValRe.MatchString(v)
}

func redactKVMap(prefix string, src map[string]string) (map[string]string, []string) {
	if len(src) == 0 {
		return src, nil
	}
	out := make(map[string]string, len(src))
	var redacted []string
	for k, v := range src {
		if isSecretKV(k, v) {
			out[k] = RedactedPlaceholder
			redacted = append(redacted, prefix+k)
		} else {
			out[k] = v
		}
	}
	return out, redacted
}

func redactURLSecrets(srvName, rawURL string) (string, []string) {
	if strings.TrimSpace(rawURL) == "" {
		return rawURL, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL, nil
	}
	var redacted []string
	changed := false
	if u.User != nil {
		if _, hasPass := u.User.Password(); hasPass {
			u.User = url.UserPassword(u.User.Username(), RedactedPlaceholder)
			redacted = append(redacted, srvName+".url.userinfo")
			changed = true
		}
	}
	q := u.Query()
	for _, k := range slices.Sorted(maps.Keys(q)) {
		vals := q[k]
		for i, v := range vals {
			if isSecretKV(k, v) {
				vals[i] = RedactedPlaceholder
				redacted = append(redacted, srvName+".url."+k)
				changed = true
			}
		}
		q[k] = vals
	}
	if !changed {
		return rawURL, nil
	}
	u.RawQuery = q.Encode()
	return u.String(), redacted
}

func redactArgsSecrets(srvName string, args []string) ([]string, []string) {
	if len(args) == 0 {
		return args, nil
	}
	out := slices.Clone(args)
	var redacted []string
	for i := 0; i < len(out); i++ {
		arg := out[i]
		if flag, val, hasEq := strings.Cut(arg, "="); hasEq && strings.HasPrefix(flag, "-") {
			key := strings.TrimLeft(flag, "-")
			if isSecretKV(key, val) {
				out[i] = flag + "=" + RedactedPlaceholder
				redacted = append(redacted, srvName+".args."+key)
			}
			continue
		}
		if strings.HasPrefix(arg, "-") && i+1 < len(out) && !strings.HasPrefix(out[i+1], "-") {
			key := strings.TrimLeft(arg, "-")
			if isSecretKV(key, out[i+1]) {
				out[i+1] = RedactedPlaceholder
				redacted = append(redacted, srvName+".args."+key)
				i++
				continue
			}
		}
		if secretValRe.MatchString(strings.TrimSpace(arg)) {
			out[i] = RedactedPlaceholder
			redacted = append(redacted, fmt.Sprintf("%s.args[%d]", srvName, i))
		}
	}
	return out, redacted
}

func redactServerSecrets(srv PortableMCPServer) (PortableMCPServer, []string) {
	var redacted, r []string
	srv.Env, r = redactKVMap(srv.Name+".env.", srv.Env)
	redacted = append(redacted, r...)
	srv.Headers, r = redactKVMap(srv.Name+".headers.", srv.Headers)
	redacted = append(redacted, r...)
	srv.URL, r = redactURLSecrets(srv.Name, srv.URL)
	redacted = append(redacted, r...)
	srv.Args, r = redactArgsSecrets(srv.Name, srv.Args)
	redacted = append(redacted, r...)
	return srv, redacted
}

func preserveKVMap(prev, inc map[string]string) {
	if len(inc) == 0 || len(prev) == 0 {
		return
	}
	for k, v := range inc {
		if v == RedactedPlaceholder {
			if old, ok := prev[k]; ok && old != "" && old != RedactedPlaceholder {
				inc[k] = old
			}
		}
	}
}

func preserveExistingSecrets(prev, inc PortableMCPServer) PortableMCPServer {
	inc = cloneServer(inc)
	preserveKVMap(prev.Env, inc.Env)
	preserveKVMap(prev.Headers, inc.Headers)
	if strings.Contains(inc.URL, RedactedPlaceholder) && prev.URL != "" && !strings.Contains(prev.URL, RedactedPlaceholder) {
		inc.URL = preserveURLSecrets(prev.URL, inc.URL)
	}
	if len(inc.Args) == len(prev.Args) {
		for i := range inc.Args {
			if strings.Contains(inc.Args[i], RedactedPlaceholder) && !strings.Contains(prev.Args[i], RedactedPlaceholder) {
				inc.Args[i] = prev.Args[i]
			}
		}
	}
	return inc
}

func preserveURLSecrets(prevRaw, incRaw string) string {
	pu, err1 := url.Parse(prevRaw)
	iu, err2 := url.Parse(incRaw)
	if err1 != nil || err2 != nil || pu.Host != iu.Host || pu.Path != iu.Path {
		return incRaw
	}
	if iu.User != nil {
		if pass, ok := iu.User.Password(); ok && pass == RedactedPlaceholder && pu.User != nil {
			if oldPass, hasOld := pu.User.Password(); hasOld && oldPass != RedactedPlaceholder {
				iu.User = url.UserPassword(iu.User.Username(), oldPass)
			}
		}
	}
	pq := pu.Query()
	iq := iu.Query()
	for k, vals := range iq {
		for i, v := range vals {
			if v == RedactedPlaceholder && i < len(pq[k]) && pq[k][i] != RedactedPlaceholder {
				vals[i] = pq[k][i]
			}
		}
		iq[k] = vals
	}
	iu.RawQuery = iq.Encode()
	return iu.String()
}

func listRedactedKeys(srv PortableMCPServer) []string {
	var out []string
	for k, v := range srv.Env {
		if v == RedactedPlaceholder {
			out = append(out, srv.Name+".env."+k)
		}
	}
	for k, v := range srv.Headers {
		if v == RedactedPlaceholder {
			out = append(out, srv.Name+".headers."+k)
		}
	}
	if strings.Contains(srv.URL, RedactedPlaceholder) {
		out = append(out, srv.Name+".url")
	}
	for i, a := range srv.Args {
		if strings.Contains(a, RedactedPlaceholder) {
			out = append(out, fmt.Sprintf("%s.args[%d]", srv.Name, i))
		}
	}
	return out
}

func serversEqual(a, b PortableMCPServer) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}

func commandExists(cmd string) bool {
	if filepath.IsAbs(cmd) {
		info, err := os.Stat(cmd)
		return err == nil && !info.IsDir()
	}
	_, err := exec.LookPath(cmd)
	return err == nil
}

func firstStr(vals ...any) string {
	for _, v := range vals {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func toStringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func toStringMap(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, x := range m {
		if s, ok := x.(string); ok {
			out[k] = s
		}
	}
	return out
}

func unquoteTOMLString(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if uq, err := strconv.Unquote(s); err == nil {
			return uq
		}
		return s[1 : len(s)-1]
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return s[1 : len(s)-1]
	}
	return s
}

func isBareTOMLKeyRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-'
}

func tomlKey(k string) string {
	for _, r := range k {
		if !isBareTOMLKeyRune(r) {
			return fmt.Sprintf("%q", k)
		}
	}
	return k
}
