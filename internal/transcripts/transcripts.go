package transcripts

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kvanzuijlen/fleet/internal/fleet"
	fleetsync "github.com/kvanzuijlen/fleet/internal/sync"
	"github.com/kvanzuijlen/fleet/internal/transport"
)

// WorkspacePrefix namespaces allowlisted transcript roots on /v1/sync/* endpoints
// without exposing arbitrary filesystem paths.
const WorkspacePrefix = "transcript:"

// Source defines a well-known, allowlisted agent transcript or skills directory under $HOME.
type Source struct {
	ID              string // e.g. "claude", "antigravity-brain", "codex", "agents-skills"
	Group           string // user-facing group: "claude", "antigravity", "codex", "skills"
	Description     string
	RelHomeDir      string   // relative path under $HOME
	OnlyFiles       []string // if non-empty, only sync these exact relative filenames
	AppendOnlyJSONL bool     // if true, merge differing files line-by-line (union) instead of overwriting
	ExtraIgnores    []string // extra ignore globs specific to this source
}

// BuiltinSources is the strictly allowlisted set of agent transcript and skill locations.
// Sensitive config, live SQLite WAL files, daemon sockets, and credentials are never included.
var BuiltinSources = []Source{
	{
		ID:          "claude",
		Group:       "claude",
		Description: "Claude Code project session transcripts (~/.claude/projects)",
		RelHomeDir:  filepath.Join(".claude", "projects"),
		ExtraIgnores: []string{
			"*.tmp",
			"*.lock",
			"*-wal",
			"*-shm",
			"*-journal",
			"*.bak",
		},
	},
	{
		ID:              "claude-history",
		Group:           "claude",
		Description:     "Claude Code prompt history (~/.claude/history.jsonl)",
		RelHomeDir:      ".claude",
		OnlyFiles:       []string{"history.jsonl"},
		AppendOnlyJSONL: true,
	},
	{
		ID:          "antigravity-brain",
		Group:       "antigravity",
		Description: "Antigravity / Agy CLI / IDE session transcripts & artifacts (~/.gemini/antigravity/brain)",
		RelHomeDir:  filepath.Join(".gemini", "antigravity", "brain"),
		ExtraIgnores: []string{
			"browser_sandbox/",
			"*.mp4",
			"*.webm",
			"*.tmp",
			"*-wal",
			"*-shm",
			"*-journal",
			"*.bak",
		},
	},
	{
		ID:          "antigravity-conversations",
		Group:       "antigravity",
		Description: "Antigravity / Agy CLI / IDE conversation state (~/.gemini/antigravity/conversations)",
		RelHomeDir:  filepath.Join(".gemini", "antigravity", "conversations"),
		ExtraIgnores: []string{
			"*.tmp",
			"*.lock",
			"*-wal",
			"*-shm",
			"*-journal",
			"*.bak",
		},
	},
	{
		ID:          "antigravity-annotations",
		Group:       "antigravity",
		Description: "Antigravity / Agy CLI / IDE conversation annotations (~/.gemini/antigravity/annotations)",
		RelHomeDir:  filepath.Join(".gemini", "antigravity", "annotations"),
		ExtraIgnores: []string{
			"*.tmp",
			"*-wal",
			"*-shm",
			"*-journal",
			"*.bak",
		},
	},
	{
		ID:          "codex",
		Group:       "codex",
		Description: "Codex CLI session transcripts (~/.codex/sessions)",
		RelHomeDir:  filepath.Join(".codex", "sessions"),
		ExtraIgnores: []string{
			"*.tmp",
			"*.lock",
			"*-wal",
			"*-shm",
			"*-journal",
			"*.bak",
		},
	},
	{
		ID:          "agents-skills",
		Group:       "skills",
		Description: "Shared / Antigravity user skills (~/.agents/skills)",
		RelHomeDir:  filepath.Join(".agents", "skills"),
		ExtraIgnores: []string{
			"*.tmp",
			"*.pyc",
		},
	},
	{
		ID:          "claude-skills",
		Group:       "skills",
		Description: "Claude Code user skills (~/.claude/skills)",
		RelHomeDir:  filepath.Join(".claude", "skills"),
		ExtraIgnores: []string{
			"*.tmp",
			"*.pyc",
		},
	},
	{
		ID:          "claude-md",
		Group:       "skills",
		Description: "Claude Code global instructions (~/.claude/CLAUDE.md)",
		RelHomeDir:  ".claude",
		OnlyFiles:   []string{"CLAUDE.md"},
	},
	{
		ID:          "agy-skills",
		Group:       "skills",
		Description: "Antigravity global skills (~/.gemini/config/skills)",
		RelHomeDir:  filepath.Join(".gemini", "config", "skills"),
		ExtraIgnores: []string{
			"*.tmp",
			"*.pyc",
		},
	},
}

// DefaultGroups returns all supported transcript groups.
func DefaultGroups() []string {
	return []string{"claude", "antigravity", "codex"}
}

// ResolveSources expands group names ("all", "claude", "antigravity", "codex", "skills") or explicit source IDs.
// Note: "all" expands to all transcript groups (DefaultGroups); pass "skills" explicitly for skill/rule roots.
func ResolveSources(names []string) ([]Source, error) {
	if len(names) == 0 {
		names = DefaultGroups()
	}
	wantAllTranscripts := false
	want := make(map[string]bool, len(names))
	for _, n := range names {
		s := strings.ToLower(strings.TrimSpace(n))
		if s == "" {
			continue
		}
		if s == "all" {
			wantAllTranscripts = true
			continue
		}
		want[s] = true
	}
	if wantAllTranscripts {
		for _, g := range DefaultGroups() {
			want[g] = true
		}
	}

	var out []Source
	matched := make(map[string]bool)
	for _, src := range BuiltinSources {
		if want[src.ID] || want[src.Group] {
			out = append(out, src)
			matched[src.ID] = true
			matched[src.Group] = true
		}
	}
	for k := range want {
		if !matched[k] {
			return nil, fmt.Errorf("unknown transcript source %q (valid: all, claude, antigravity, codex, skills)", k)
		}
	}
	return out, nil
}

// LookupByWorkspaceID resolves an allowlisted `transcript:<id>` workspace ID to its Source and host directory.
func LookupByWorkspaceID(wsID string) (Source, string, bool, error) {
	if !strings.HasPrefix(wsID, WorkspacePrefix) {
		return Source{}, "", false, nil
	}
	id := strings.TrimPrefix(wsID, WorkspacePrefix)
	for _, src := range BuiltinSources {
		if src.ID == id {
			dir, err := src.HostDir()
			if err != nil {
				return Source{}, "", true, err
			}
			return src, dir, true, nil
		}
	}
	return Source{}, "", true, fmt.Errorf("disallowed transcript source %q", id)
}

// HostDir returns the absolute path on the current machine for this Source.
func (s Source) HostDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", fmt.Errorf("resolve home dir for transcript source %s: %w", s.ID, err)
	}
	return filepath.Join(home, s.RelHomeDir), nil
}

// WorkspaceID returns the wire workspace_id for this Source (e.g. "transcript:claude").
func (s Source) WorkspaceID() string {
	return WorkspacePrefix + s.ID
}

// AllowedPathSet returns the allowlist map for OnlyFiles (or nil when unrestricted).
func (s Source) AllowedPathSet() map[string]bool {
	if len(s.OnlyFiles) == 0 {
		return nil
	}
	m := make(map[string]bool, len(s.OnlyFiles))
	for _, f := range s.OnlyFiles {
		m[filepath.ToSlash(f)] = true
	}
	return m
}

// ScanSourceDir scans a specific directory using the Source's rules.
func ScanSourceDir(s Source, dir string) (fleet.SyncManifest, error) {
	if len(s.OnlyFiles) > 0 {
		return scanOnlyFiles(dir, s.WorkspaceID(), s.OnlyFiles)
	}
	return fleetsync.Scan(dir, s.WorkspaceID(), fleetsync.Options{
		ExtraIgnores:     s.ExtraIgnores,
		MaxFileSizeBytes: 256 * 1024 * 1024, // 256 MiB uncompressed (JSONL gzips ~10x)
		SafeSQLite:       true,
	})
}

func scanOnlyFiles(dir, wsID string, names []string) (fleet.SyncManifest, error) {
	m := fleet.SyncManifest{WorkspaceID: wsID}
	for _, rel := range names {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return fleet.SyncManifest{}, fmt.Errorf("stat %s: %w", rel, err)
		}
		if !info.Mode().IsRegular() || info.Size() > 256*1024*1024 {
			continue
		}
		sub, err := fleetsync.ScanSingleFile(dir, rel)
		if err != nil {
			return fleet.SyncManifest{}, fmt.Errorf("scan %s: %w", rel, err)
		}
		m.Files = append(m.Files, sub)
	}
	slices.SortFunc(m.Files, func(a, b fleet.FileEntry) int { return cmp.Compare(a.Path, b.Path) })
	return m, nil
}

// MergeDiff computes an additive, newest/largest-wins bidirectional diff between local and remote.
// Nothing is ever deleted on either side, and entries marked Locked on either host (e.g. live SQLite WAL DBs)
// are skipped in both directions.
func MergeDiff(local, remote fleet.SyncManifest) (toPush []string, toPull []string) {
	localMap := entryMap(local.Files)
	remoteMap := entryMap(remote.Files)

	for p, lf := range localMap {
		rf, ok := remoteMap[p]
		if lf.Locked || (ok && rf.Locked) {
			continue
		}
		if !ok {
			toPush = append(toPush, p)
			continue
		}
		if lf.SHA256 == rf.SHA256 {
			continue
		}
		if isPreferred(lf, rf) {
			toPush = append(toPush, p)
		} else {
			toPull = append(toPull, p)
		}
	}
	for p, rf := range remoteMap {
		if rf.Locked {
			continue
		}
		if _, ok := localMap[p]; !ok {
			toPull = append(toPull, p)
		}
	}
	slices.Sort(toPush)
	slices.Sort(toPull)
	return toPush, toPull
}

// MergeJSONLLines computes an order-preserving line-level union of two append-only JSONL blobs,
// preventing lost entries when multiple hosts append concurrently (e.g. ~/.claude/history.jsonl).
func MergeJSONLLines(existing, incoming []byte) ([]byte, bool, error) {
	seen := make(map[string]bool)
	var lines []string
	appendLines := func(data []byte) (int, error) {
		added := 0
		sc := bufio.NewScanner(bytes.NewReader(data))
		sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if strings.TrimSpace(line) == "" {
				continue
			}
			if !seen[line] {
				seen[line] = true
				lines = append(lines, line)
				added++
			}
		}
		if err := sc.Err(); err != nil {
			return 0, fmt.Errorf("scan jsonl lines: %w", err)
		}
		return added, nil
	}
	if _, err := appendLines(existing); err != nil {
		return nil, false, err
	}
	addedFromIncoming, err := appendLines(incoming)
	if err != nil {
		return nil, false, err
	}
	if addedFromIncoming == 0 && len(existing) > 0 {
		return existing, false, nil
	}
	var out bytes.Buffer
	for _, l := range lines {
		out.WriteString(l)
		out.WriteByte('\n')
	}
	return out.Bytes(), true, nil
}

// isPreferred decides which transcript version wins when SHA-256 differs:
// newer ModTime wins; on equal timestamp, larger Size wins (append-only transcripts grow monotonically).
func isPreferred(a, b fleet.FileEntry) bool {
	if a.ModTime != b.ModTime {
		return a.ModTime > b.ModTime
	}
	if a.Size != b.Size {
		return a.Size > b.Size
	}
	return a.SHA256 > b.SHA256
}

// PeerTarget pairs an online fleet node with its resolved Transport.
type PeerTarget struct {
	Node      fleet.Node
	Transport transport.Transport
}

// SourceSyncResult summarizes one transcript source synchronized with one peer.
type SourceSyncResult struct {
	SourceID    string   `json:"source_id"`
	LocalFiles  int      `json:"local_files"`
	RemoteFiles int      `json:"remote_files"`
	Pushed      []string `json:"pushed,omitempty"`
	Pulled      []string `json:"pulled,omitempty"`
	Error       string   `json:"error,omitempty"`
}

// PeerSyncResult summarizes transcript synchronization with a single peer.
type PeerSyncResult struct {
	PeerName string             `json:"peer_name"`
	Sources  []SourceSyncResult `json:"sources"`
}

// SyncAllPeers performs N-way two-phase additive convergence across all peers:
// Phase 1 pulls new/newer files (and line-merges append-only JSONL) from all peers onto the local hub;
// Phase 2 pushes the converged union to every peer missing any files.
func SyncAllPeers(ctx context.Context, peers []PeerTarget, sources []Source, dryRun bool) []PeerSyncResult {
	return SyncAllPeersWithDirFunc(ctx, peers, sources, dryRun, func(s Source) (string, error) {
		return s.HostDir()
	})
}

// SyncAllPeersWithDirFunc is like SyncAllPeers with an injectable local directory resolver for tests.
func SyncAllPeersWithDirFunc(ctx context.Context, peers []PeerTarget, sources []Source, dryRun bool, localDirFn func(Source) (string, error)) []PeerSyncResult {
	const maxBatchBytes int64 = 20 * 1024 * 1024

	results := make([]PeerSyncResult, len(peers))
	for i, p := range peers {
		results[i] = PeerSyncResult{
			PeerName: p.Node.Name,
			Sources:  make([]SourceSyncResult, len(sources)),
		}
	}

	for sIdx, src := range sources {
		localDir, err := localDirFn(src)
		if err != nil {
			for pIdx := range peers {
				results[pIdx].Sources[sIdx] = SourceSyncResult{SourceID: src.ID, Error: err.Error()}
			}
			continue
		}

		localM, err := ScanSourceDir(src, localDir)
		if err != nil {
			for pIdx := range peers {
				results[pIdx].Sources[sIdx] = SourceSyncResult{SourceID: src.ID, Error: fmt.Sprintf("scan local: %v", err)}
			}
			continue
		}

		remoteManifests := make([]fleet.SyncManifest, len(peers))
		peerFailed := make([]bool, len(peers))
		srcAllow := src.AllowedPathSet()

		localChanged := false
		for pIdx, p := range peers {
			sr := SourceSyncResult{
				SourceID:   src.ID,
				LocalFiles: len(localM.Files),
			}
			rm, err := p.Transport.GetSyncManifest(ctx, p.Node, src.WorkspaceID())
			if err != nil {
				sr.Error = fmt.Sprintf("remote manifest: %v", err)
				peerFailed[pIdx] = true
				results[pIdx].Sources[sIdx] = sr
				continue
			}
			remoteManifests[pIdx] = rm
			sr.RemoteFiles = len(rm.Files)

			var toPull []string
			if src.AppendOnlyJSONL {
				toPull = fleetsync.DiffPull(localM, rm)
			} else {
				_, toPull = MergeDiff(localM, rm)
			}
			if len(srcAllow) > 0 {
				filtered := toPull[:0]
				for _, pth := range toPull {
					if srcAllow[filepath.ToSlash(pth)] {
						filtered = append(filtered, pth)
					}
				}
				toPull = filtered
			}

			if dryRun {
				sr.Pulled = toPull
				results[pIdx].Sources[sIdx] = sr
				continue
			}

			if len(toPull) > 0 {
				sizeMap := entrySizes(rm.Files)
				for _, batch := range chunkBySize(toPull, sizeMap, maxBatchBytes) {
					archive, err := p.Transport.PullArchive(ctx, p.Node, src.WorkspaceID(), batch)
					if err != nil {
						sr.Error = fmt.Sprintf("pull batch: %v", err)
						peerFailed[pIdx] = true
						break
					}
					if len(archive) > 0 {
						batchAllow := pathSet(batch)
						if src.AppendOnlyJSONL {
							if err := unpackAndMergeJSONL(localDir, archive, batchAllow); err != nil {
								sr.Error = fmt.Sprintf("merge jsonl batch: %v", err)
								peerFailed[pIdx] = true
								break
							}
						} else {
							if err := fleetsync.UnpackTarGzWithOptions(localDir, archive, nil, fleetsync.UnpackOptions{
								AllowedPaths: batchAllow,
								SafeSQLite:   true,
							}); err != nil {
								sr.Error = fmt.Sprintf("unpack pull batch: %v", err)
								peerFailed[pIdx] = true
								break
							}
						}
						localChanged = true
					}
					sr.Pulled = append(sr.Pulled, batch...)
				}
			}
			results[pIdx].Sources[sIdx] = sr
		}

		if !dryRun && localChanged {
			updated, err := ScanSourceDir(src, localDir)
			if err != nil {
				for pIdx := range peers {
					if !peerFailed[pIdx] {
						results[pIdx].Sources[sIdx].Error = fmt.Sprintf("rescan local after pull: %v", err)
					}
				}
				continue
			}
			localM = updated
		}

		pushBase := localM
		if dryRun && len(peers) > 1 {
			pushBase = virtualUnion(localM, remoteManifests, peerFailed)
		}

		sizeMap := entrySizes(pushBase.Files)
		for pIdx, p := range peers {
			if peerFailed[pIdx] {
				continue
			}
			sr := results[pIdx].Sources[sIdx]
			sr.LocalFiles = len(pushBase.Files)

			var toPush []string
			if src.AppendOnlyJSONL {
				toPush = fleetsync.DiffPull(remoteManifests[pIdx], pushBase)
			} else {
				toPush, _ = MergeDiff(pushBase, remoteManifests[pIdx])
			}

			if dryRun {
				sr.Pushed = toPush
				results[pIdx].Sources[sIdx] = sr
				continue
			}

			if len(toPush) > 0 {
				for _, batch := range chunkBySize(toPush, sizeMap, maxBatchBytes) {
					archive, err := fleetsync.PackTarGzWithOptions(localDir, batch, fleetsync.PackOptions{
						SafeSQLite: true,
					})
					if err != nil {
						sr.Error = fmt.Sprintf("pack push batch: %v", err)
						break
					}
					if err := p.Transport.PushArchive(ctx, p.Node, src.WorkspaceID(), archive, nil); err != nil {
						sr.Error = fmt.Sprintf("push batch: %v", err)
						break
					}
					sr.Pushed = append(sr.Pushed, batch...)
				}
			}
			results[pIdx].Sources[sIdx] = sr
		}
	}

	return results
}

func pathSet(paths []string) map[string]bool {
	m := make(map[string]bool, len(paths))
	for _, p := range paths {
		m[filepath.ToSlash(p)] = true
	}
	return m
}

// unpackAndMergeJSONL extracts allowlisted incoming JSONL files into a temp dir and atomically line-merges each into localDir.
func unpackAndMergeJSONL(localDir string, archive []byte, allowed map[string]bool) error {
	tmpDir, err := os.MkdirTemp("", "fleet-jsonl-merge-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	if err := fleetsync.UnpackTarGzWithOptions(tmpDir, archive, nil, fleetsync.UnpackOptions{
		AllowedPaths: allowed,
	}); err != nil {
		return err
	}
	if err := os.MkdirAll(localDir, 0o750); err != nil {
		return err
	}
	tmpRoot, err := os.OpenRoot(tmpDir)
	if err != nil {
		return err
	}
	defer func() { _ = tmpRoot.Close() }()
	return filepath.WalkDir(tmpDir, func(full string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(tmpDir, full)
		if err != nil {
			return err
		}
		incoming, err := tmpRoot.ReadFile(rel)
		if err != nil {
			return err
		}
		dst := filepath.Join(localDir, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return err
		}
		existing, err := os.ReadFile(dst)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read existing %s: %w", rel, err)
		}
		merged, _, err := MergeJSONLLines(existing, incoming)
		if err != nil {
			return fmt.Errorf("merge %s: %w", rel, err)
		}
		return writeFileAtomic(dst, merged, 0o600)
	})
}

func writeFileAtomic(dst string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(dst), ".fleet-jsonl-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() { _ = os.Remove(tmp) }
	if err := f.Chmod(perm); err != nil {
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
	if err := os.Rename(tmp, dst); err != nil {
		cleanup()
		return err
	}
	return nil
}

func virtualUnion(local fleet.SyncManifest, remotes []fleet.SyncManifest, failed []bool) fleet.SyncManifest {
	merged := entryMap(local.Files)
	for i, rm := range remotes {
		if failed[i] {
			continue
		}
		for _, rf := range rm.Files {
			cur, ok := merged[rf.Path]
			if rf.Locked {
				if !ok {
					merged[rf.Path] = rf
				} else {
					cur.Locked = true
					merged[rf.Path] = cur
				}
				continue
			}
			if ok && cur.Locked {
				continue
			}
			if !ok || isPreferred(rf, cur) {
				merged[rf.Path] = rf
			}
		}
	}
	files := slices.Collect(maps.Values(merged))
	slices.SortFunc(files, func(a, b fleet.FileEntry) int { return cmp.Compare(a.Path, b.Path) })
	return fleet.SyncManifest{WorkspaceID: local.WorkspaceID, Files: files}
}

func entryMap(files []fleet.FileEntry) map[string]fleet.FileEntry {
	m := make(map[string]fleet.FileEntry, len(files))
	for _, f := range files {
		m[f.Path] = f
	}
	return m
}

func entrySizes(files []fleet.FileEntry) map[string]int64 {
	m := make(map[string]int64, len(files))
	for _, f := range files {
		m[f.Path] = f.Size
	}
	return m
}

func chunkBySize(paths []string, sizes map[string]int64, maxBytes int64) [][]string {
	var batches [][]string
	var cur []string
	var curBytes int64
	for _, p := range paths {
		sz := sizes[p]
		if len(cur) > 0 && curBytes+sz > maxBytes {
			batches = append(batches, cur)
			cur = nil
			curBytes = 0
		}
		cur = append(cur, p)
		curBytes += sz
	}
	if len(cur) > 0 {
		batches = append(batches, cur)
	}
	return batches
}
