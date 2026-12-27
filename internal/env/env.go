package env

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kvanzuijlen/fleet/internal/fleet"
)

const cacheFileName = ".fleet-env-cache.json"

type envCache struct {
	Hashes map[string]string `json:"hashes"`
}

type detector struct {
	manager   string
	tool      string
	specFiles []string // any of these triggers the step; all existing ones are hashed
	cmdArgs   func(dir string) []string
}

var detectors = []detector{
	{
		manager:   "mise",
		tool:      "mise",
		specFiles: []string{"mise.toml", ".mise.toml", ".tool-versions"},
		cmdArgs:   func(string) []string { return []string{"install", "--yes"} },
	},
	{
		manager:   "devbox",
		tool:      "devbox",
		specFiles: []string{"devbox.json", "devbox.lock"},
		cmdArgs:   func(string) []string { return []string{"install"} },
	},
	{
		manager:   "nix",
		tool:      "nix",
		specFiles: []string{"flake.nix", "flake.lock"},
		cmdArgs:   func(string) []string { return []string{"print-dev-env", "--no-write-lock-file"} },
	},
	{
		manager:   "devcontainer",
		tool:      "devcontainer",
		specFiles: []string{".devcontainer/devcontainer.json"},
		cmdArgs:   func(string) []string { return []string{"up", "--workspace-folder", "."} },
	},
	{
		manager:   "uv",
		tool:      "uv",
		specFiles: []string{"uv.lock", "pyproject.toml"},
		cmdArgs: func(dir string) []string {
			if exists(filepath.Join(dir, "uv.lock")) {
				return []string{"sync", "--frozen"}
			}
			return []string{"sync"}
		},
	},
	{
		manager:   "pip-requirements",
		tool:      "uv",
		specFiles: []string{"requirements.txt"},
		cmdArgs:   func(string) []string { return []string{"pip", "install", "-r", "requirements.txt"} },
	},
	{
		manager:   "pnpm",
		tool:      "pnpm",
		specFiles: []string{"pnpm-lock.yaml"},
		cmdArgs:   func(string) []string { return []string{"install", "--frozen-lockfile"} },
	},
	{
		manager:   "bun",
		tool:      "bun",
		specFiles: []string{"bun.lock", "bun.lockb"},
		cmdArgs:   func(string) []string { return []string{"install", "--frozen-lockfile"} },
	},
	{
		manager:   "npm",
		tool:      "npm",
		specFiles: []string{"package-lock.json"},
		cmdArgs:   func(string) []string { return []string{"ci"} },
	},
	{
		manager:   "go",
		tool:      "go",
		specFiles: []string{"go.mod", "go.sum"},
		cmdArgs:   func(string) []string { return []string{"mod", "download"} },
	},
	{
		manager:   "cargo",
		tool:      "cargo",
		specFiles: []string{"Cargo.toml", "Cargo.lock"},
		cmdArgs:   func(string) []string { return []string{"fetch"} },
	},
}

// DetectProjectFiles returns notable environment/project fingerprint files present in dir.
func DetectProjectFiles(dir string) []string {
	candidates := []string{
		"mise.toml", ".mise.toml", ".tool-versions",
		"flake.nix", "devbox.json", ".devcontainer/devcontainer.json",
		"Dockerfile", "docker-compose.yml", "compose.yaml",
		"pyproject.toml", "uv.lock", "requirements.txt",
		"package.json", "pnpm-lock.yaml", "bun.lock", "package-lock.json",
		"go.mod", "Cargo.toml", "Makefile", "CMakeLists.txt",
		"Package.swift", "Podfile", "Gemfile",
	}
	var found []string
	for _, c := range candidates {
		if exists(filepath.Join(dir, c)) {
			found = append(found, c)
		}
	}
	// Also detect .xcodeproj / .xcworkspace directories for macOS routing hints.
	entries, err := os.ReadDir(dir)
	if err == nil {
		for _, e := range entries {
			name := e.Name()
			if strings.HasSuffix(name, ".xcodeproj") || strings.HasSuffix(name, ".xcworkspace") {
				found = append(found, name)
			}
		}
	}
	return found
}

// Ensure inspects workspaceDir for declarative environment specs and runs any uncached
// bootstrap steps idempotently. Repeat calls with unchanged lockfiles return immediately.
func Ensure(ctx context.Context, nodeName, workspaceID, workspaceDir string) (fleet.EnvEnsureResult, error) {
	res := fleet.EnvEnsureResult{
		WorkspaceID: workspaceID,
		NodeName:    nodeName,
		Ready:       true,
	}
	cache := loadCache(filepath.Join(workspaceDir, cacheFileName))
	cacheDirty := false

	// Skip npm if pnpm or bun lockfile is present.
	hasAltJS := exists(filepath.Join(workspaceDir, "pnpm-lock.yaml")) ||
		exists(filepath.Join(workspaceDir, "bun.lock")) ||
		exists(filepath.Join(workspaceDir, "bun.lockb"))
	hasPyProject := exists(filepath.Join(workspaceDir, "pyproject.toml")) ||
		exists(filepath.Join(workspaceDir, "uv.lock"))

	enrichedPATH := EnrichedPATH(os.Getenv("PATH"))

	for _, d := range detectors {
		if d.manager == "npm" && hasAltJS {
			continue
		}
		if d.manager == "pip-requirements" && hasPyProject {
			continue
		}
		hash, matched := hashExistingFiles(workspaceDir, d.specFiles)
		if !matched {
			continue
		}
		args := d.cmdArgs(workspaceDir)
		cmdStr := d.tool + " " + strings.Join(args, " ")

		if cache.Hashes[d.manager] == hash {
			res.Steps = append(res.Steps, fleet.EnvStepResult{
				Manager: d.manager,
				Command: cmdStr,
				Cached:  true,
			})
			continue
		}

		toolPath, err := lookPathIn(d.tool, enrichedPATH)
		if err != nil {
			res.Steps = append(res.Steps, fleet.EnvStepResult{
				Manager: d.manager,
				Command: cmdStr,
				Skipped: true,
				Reason:  missingToolReason(d.tool, nodeName),
			})
			continue
		}

		start := time.Now()
		stepCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		cmd := exec.CommandContext(stepCtx, toolPath, args...)
		cmd.Dir = workspaceDir
		cmd.Env = append(os.Environ(), "PATH="+enrichedPATH)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		err = cmd.Run()
		cancel()

		exitCode := 0
		if err != nil {
			res.Ready = false
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				exitCode = ee.ExitCode()
			} else {
				exitCode = 1
			}
		} else {
			cache.Hashes[d.manager] = hash
			cacheDirty = true
		}

		res.Steps = append(res.Steps, fleet.EnvStepResult{
			Manager:    d.manager,
			Command:    cmdStr,
			ExitCode:   exitCode,
			Output:     truncate(out.String(), 4096),
			DurationMS: time.Since(start).Milliseconds(),
		})
	}

	if cacheDirty {
		_ = saveCache(filepath.Join(workspaceDir, cacheFileName), cache)
	}
	return res, nil
}

func hashExistingFiles(dir string, files []string) (string, bool) {
	h := sha256.New()
	matched := false
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			continue
		}
		matched = true
		h.Write([]byte(f))
		h.Write([]byte{0})
		h.Write(data)
		h.Write([]byte{0})
	}
	if !matched {
		return "", false
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func loadCache(p string) envCache {
	c := envCache{Hashes: make(map[string]string)}
	data, err := os.ReadFile(p)
	if err != nil {
		return c
	}
	_ = json.Unmarshal(data, &c)
	if c.Hashes == nil {
		c.Hashes = make(map[string]string)
	}
	return c
}

func saveCache(p string, c envCache) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o600)
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "\n... (truncated)"
}

// EnrichedPATH prepends common user toolchain dirs (~/.local/bin, mise shims, cargo, go)
// so systemd --user services still discover installed dev tools.
func EnrichedPATH(current string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return current
	}
	extras := []string{
		filepath.Join(home, ".local", "share", "mise", "shims"),
		filepath.Join(home, ".local", "bin"),
		filepath.Join(home, ".cargo", "bin"),
		filepath.Join(home, "go", "bin"),
		"/usr/local/go/bin",
		"/usr/local/bin",
	}
	parts := strings.Split(current, string(os.PathListSeparator))
	seen := make(map[string]bool, len(parts))
	for _, p := range parts {
		if p != "" {
			seen[p] = true
		}
	}
	var prefix []string
	for _, e := range extras {
		if !seen[e] {
			prefix = append(prefix, e)
		}
	}
	if len(prefix) == 0 {
		return current
	}
	if current == "" {
		return strings.Join(prefix, string(os.PathListSeparator))
	}
	return strings.Join(prefix, string(os.PathListSeparator)) + string(os.PathListSeparator) + current
}

func lookPathIn(tool, pathEnv string) (string, error) {
	for _, dir := range strings.Split(pathEnv, string(os.PathListSeparator)) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, tool)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return cand, nil
		}
	}
	return exec.LookPath(tool)
}

func missingToolReason(tool, nodeName string) string {
	hints := map[string]string{
		"mise":         "curl https://mise.run | sh",
		"uv":           "curl -LsSf https://astral.sh/uv/install.sh | sh",
		"pnpm":         "npm i -g pnpm",
		"bun":          "curl -fsSL https://bun.sh/install | bash",
		"devbox":       "curl -fsSL https://get.jetify.com/devbox | bash",
		"devcontainer": "npm i -g @devcontainers/cli",
	}
	if h, ok := hints[tool]; ok {
		return fmt.Sprintf("%s not installed on %s (install: %s)", tool, nodeName, h)
	}
	return fmt.Sprintf("%s not installed on %s", tool, nodeName)
}

// ParseDotEnv reads a .env file into a key-value map for ephemeral in-memory forwarding.
// Supports blank lines, # comments, optional leading "export ", and single/double quotes.
func ParseDotEnv(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string)
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" {
			continue
		}
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	return out, nil
}
