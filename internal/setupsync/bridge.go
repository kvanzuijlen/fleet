package setupsync

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kvanzuijlen/fleet/internal/fleet"
	fleetsync "github.com/kvanzuijlen/fleet/internal/sync"
)

// SkillSyncReport summarizes an additive newest-wins skill sync between two directories.
type SkillSyncReport struct {
	FromDir string   `json:"from_dir"`
	ToDir   string   `json:"to_dir"`
	Copied  []string `json:"copied,omitempty"`
	Error   string   `json:"error,omitempty"`
}

// BridgeReport summarizes a local cross-client sync (e.g. Antigravity <-> Claude Code).
type BridgeReport struct {
	Clients    []string          `json:"clients"`
	DryRun     bool              `json:"dry_run"`
	MCPReports []MergeReport     `json:"mcp_reports,omitempty"`
	Skills     []SkillSyncReport `json:"skills,omitempty"`
}

// BridgeClients syncs MCP servers and skills locally across the specified clients
// (e.g. ["agy", "claude"] or ["agy", "claude", "codex"]) using additive merge & secret redaction.
func BridgeClients(clients []string, paths ClientPaths, opts ExportOptions, includeSkills, dryRun bool) (BridgeReport, error) {
	norm, err := NormalizeClientNames(clients)
	if err != nil {
		return BridgeReport{}, err
	}
	if len(norm) < 2 {
		return BridgeReport{}, fmt.Errorf("bridge requires at least 2 clients (e.g. agy,claude)")
	}
	report := BridgeReport{Clients: norm, DryRun: dryRun}

	union := make(map[string]PortableMCPServer)
	for _, c := range norm {
		snap, err := ExportClientMCP(c, paths, opts)
		if err != nil {
			report.MCPReports = append(report.MCPReports, MergeReport{Client: c, Error: err.Error()})
			continue
		}
		for name, srv := range snap.Servers {
			if _, exists := union[name]; !exists {
				union[name] = srv
			}
		}
	}

	for _, c := range norm {
		mr, err := MergeClientMCP(c, union, paths, dryRun)
		if err != nil {
			mr.Error = err.Error()
		}
		report.MCPReports = append(report.MCPReports, mr)
	}

	// Converge ~/.agents/skills + ~/.gemini/config/skills <-> ~/.claude/skills additively.
	if includeSkills {
		hasAgy := slices.ContainsFunc(norm, func(x string) bool { return strings.EqualFold(x, "agy") })
		hasClaude := slices.ContainsFunc(norm, func(x string) bool { return strings.EqualFold(x, "claude") })
		if hasAgy && hasClaude {
			pairs := [][2]string{
				{paths.AgentsSkillsDir, paths.ClaudeSkillsDir},
				{paths.AgySkillsDir, paths.ClaudeSkillsDir},
				{paths.ClaudeSkillsDir, paths.AgentsSkillsDir},
			}
			for _, pair := range pairs {
				sr, err := syncSkillDirAdditive(pair[0], pair[1], dryRun)
				if err != nil {
					sr.Error = err.Error()
					report.Skills = append(report.Skills, sr)
				} else if len(sr.Copied) > 0 {
					report.Skills = append(report.Skills, sr)
				}
			}
		}
	}

	return report, nil
}

func syncSkillDirAdditive(srcDir, dstDir string, dryRun bool) (SkillSyncReport, error) {
	rep := SkillSyncReport{FromDir: srcDir, ToDir: dstDir}
	if _, err := os.Stat(srcDir); errors.Is(err, os.ErrNotExist) {
		return rep, nil
	} else if err != nil {
		return rep, err
	}
	srcM, err := fleetsync.Scan(srcDir, "skills-src", fleetsync.Options{MaxFileSizeBytes: 25 * 1024 * 1024})
	if err != nil {
		return rep, err
	}
	dstM, err := fleetsync.Scan(dstDir, "skills-dst", fleetsync.Options{MaxFileSizeBytes: 25 * 1024 * 1024})
	if err != nil {
		return rep, err
	}

	toCopy := diffNewestWins(srcM, dstM)
	if len(toCopy) == 0 {
		return rep, nil
	}
	rep.Copied = toCopy
	if dryRun {
		return rep, nil
	}
	for _, rel := range toCopy {
		srcPath := filepath.Join(srcDir, filepath.FromSlash(rel))
		dstPath := filepath.Join(dstDir, filepath.FromSlash(rel))
		if err := copyFilePreservingTime(srcPath, dstPath); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

func copyFilePreservingTime(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	dstDir := filepath.Dir(dst)
	if err := os.MkdirAll(dstDir, 0o750); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := os.CreateTemp(dstDir, ".fleet-skill-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := out.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }

	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		cleanup()
		return err
	}
	if err := out.Chmod(info.Mode().Perm()); err != nil {
		_ = out.Close()
		cleanup()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		cleanup()
		return err
	}
	if err := out.Close(); err != nil {
		cleanup()
		return err
	}
	_ = os.Chtimes(tmpPath, time.Now(), info.ModTime())
	if err := os.Rename(tmpPath, dst); err != nil {
		cleanup()
		return err
	}
	return nil
}

// diffNewestWins returns paths from src that are missing in dst or strictly newer/larger when contents differ.
func diffNewestWins(src, dst fleet.SyncManifest) []string {
	dstMap := make(map[string]fleet.FileEntry, len(dst.Files))
	for _, f := range dst.Files {
		dstMap[f.Path] = f
	}
	var out []string
	for _, sf := range src.Files {
		df, exists := dstMap[sf.Path]
		if !exists {
			out = append(out, sf.Path)
			continue
		}
		if sf.SHA256 == df.SHA256 {
			continue
		}
		if sf.ModTime > df.ModTime || (sf.ModTime == df.ModTime && sf.Size > df.Size) {
			out = append(out, sf.Path)
		}
	}
	slices.Sort(out)
	return out
}

// MergeMCPRequest is the wire payload for POST /v1/setup/mcp/merge.
type MergeMCPRequest struct {
	Clients map[string]map[string]PortableMCPServer `json:"clients"`
	DryRun  bool                                    `json:"dry_run,omitempty"`
}

// MergeMCPResponse is returned by POST /v1/setup/mcp/merge.
type MergeMCPResponse struct {
	NodeName string        `json:"node_name"`
	Reports  []MergeReport `json:"reports"`
	Error    string        `json:"error,omitempty"`
}

// MergeClientSnapshots computes the union of MCP servers per client across local + remote snapshots.
func MergeClientSnapshots(clients []string, snapshots []HostMCPExport) map[string]map[string]PortableMCPServer {
	union := make(map[string]map[string]PortableMCPServer, len(clients))
	for _, c := range clients {
		union[c] = make(map[string]PortableMCPServer)
	}
	for _, hostSnap := range snapshots {
		for _, c := range clients {
			cs, ok := hostSnap.Clients[c]
			if !ok {
				continue
			}
			for name, srv := range cs.Servers {
				prev, exists := union[c][name]
				if !exists {
					union[c][name] = srv
				} else {
					union[c][name] = preserveExistingSecrets(prev, srv)
				}
			}
		}
	}
	return union
}
