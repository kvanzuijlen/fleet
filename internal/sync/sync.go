package sync

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kvanzuijlen/fleet/internal/fleet"
)

const (
	DefaultMaxUnpackFileBytes  int64 = 128 * 1024 * 1024 // 128 MiB per entry
	DefaultMaxUnpackTotalBytes int64 = 512 * 1024 * 1024 // 512 MiB per archive
)

// UnpackOptions configures safety bounds and allowlists for UnpackTarGzWithOptions.
type UnpackOptions struct {
	AllowedPaths  map[string]bool // if non-empty, only entries whose normalized relative path is in this set are extracted
	MaxFileBytes  int64           // max bytes per extracted file (defaults to DefaultMaxUnpackFileBytes)
	MaxTotalBytes int64           // max total extracted bytes across archive (defaults to DefaultMaxUnpackTotalBytes)
	SafeSQLite    bool            // when true, skip SQLite sidecars (-wal/-shm/-journal) and never overwrite an active SQLite DB
}

// PackOptions configures safety behavior for PackTarGzWithOptions.
type PackOptions struct {
	SafeSQLite bool // when true, skip SQLite sidecars and snapshot (or skip) active WAL-mode SQLite DBs instead of raw-copying
}

var defaultExcludedDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	".venv":        true,
	"venv":         true,
	"__pycache__":  true,
	"target":       true,
	".next":        true,
	".nuxt":        true,
	".cache":       true,
	"dist":         false, // allow build outputs to sync back
}

var defaultExcludedFiles = map[string]bool{
	".DS_Store":             true,
	".fleet-env-cache.json": true,
	".env":                  true, // never persist local secrets to remote disk; use ephemeral forwarding
	".env.local":            true,
}

var safeIDRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

// Options configures workspace scanning.
type Options struct {
	ExtraIgnores     []string
	MaxFileSizeBytes int64
	SafeSQLite       bool // when true, exclude SQLite sidecars and mark active WAL/journal DBs as Locked
}

// WorkspaceID generates a deterministic, filesystem-safe ID for a local directory path.
func WorkspaceID(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	base := safeIDRe.ReplaceAllString(filepath.Base(abs), "-")
	if base == "" || base == "." || base == "/" {
		base = "workspace"
	}
	sum := sha256.Sum256([]byte(abs))
	return fmt.Sprintf("%s-%s", base, hex.EncodeToString(sum[:4]))
}

// Scan builds a SyncManifest of all eligible files under rootDir.
func Scan(rootDir, workspaceID string, opts Options) (fleet.SyncManifest, error) {
	if opts.MaxFileSizeBytes <= 0 {
		opts.MaxFileSizeBytes = 50 * 1024 * 1024
	}
	manifest := fleet.SyncManifest{WorkspaceID: workspaceID}

	if _, err := os.Stat(rootDir); errors.Is(err, os.ErrNotExist) {
		return manifest, nil
	}

	ignores := loadGitignore(filepath.Join(rootDir, ".gitignore"))
	ignores = append(ignores, opts.ExtraIgnores...)

	err := filepath.WalkDir(rootDir, func(fullPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if fullPath == rootDir {
			return nil
		}
		rel, err := filepath.Rel(rootDir, fullPath)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		name := d.Name()

		if d.IsDir() {
			if excluded, ok := defaultExcludedDirs[name]; ok && excluded {
				return filepath.SkipDir
			}
			if matchesIgnore(relSlash, name, true, ignores) {
				return filepath.SkipDir
			}
			return nil
		}

		if defaultExcludedFiles[name] {
			return nil
		}
		if opts.SafeSQLite && IsSQLiteSidecar(name) {
			return nil
		}
		if matchesIgnore(relSlash, name, false, ignores) {
			return nil
		}
		// Skip symlinks and special files for safety.
		if d.Type()&os.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		if opts.SafeSQLite && IsSQLiteDB(name) && HasActiveSQLiteSidecar(fullPath) {
			// Record presence as Locked so peers neither pull an uncheckpointed DB
			// nor push a stale copy over an actively open local database.
			manifest.Files = append(manifest.Files, fleet.FileEntry{
				Path:   relSlash,
				Locked: true,
			})
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() > opts.MaxFileSizeBytes {
			return nil
		}
		hash, err := defaultHashCache.HashFile(fullPath, info)
		if err != nil {
			return err
		}
		manifest.Files = append(manifest.Files, fleet.FileEntry{
			Path:    relSlash,
			Size:    info.Size(),
			Mode:    uint32(info.Mode().Perm()),
			ModTime: info.ModTime().Unix(),
			SHA256:  hash,
		})
		return nil
	})
	if err != nil {
		return manifest, err
	}

	slices.SortFunc(manifest.Files, func(a, b fleet.FileEntry) int {
		return cmp.Compare(a.Path, b.Path)
	})
	return manifest, nil
}

// ScanSingleFile returns a FileEntry for one regular file relative to rootDir.
func ScanSingleFile(rootDir, rel string) (fleet.FileEntry, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return fleet.FileEntry{}, err
	}
	full, err := safeJoin(absRoot, rel)
	if err != nil {
		return fleet.FileEntry{}, err
	}
	info, err := os.Lstat(full)
	if err != nil {
		return fleet.FileEntry{}, err
	}
	if !info.Mode().IsRegular() {
		return fleet.FileEntry{}, fmt.Errorf("path %q is not a regular file", rel)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return fleet.FileEntry{}, err
	}
	if err := ensureRealContained(realRoot, full); err != nil {
		return fleet.FileEntry{}, err
	}
	hash, err := defaultHashCache.HashFile(full, info)
	if err != nil {
		return fleet.FileEntry{}, err
	}
	return fleet.FileEntry{
		Path:    filepath.ToSlash(rel),
		Size:    info.Size(),
		Mode:    uint32(info.Mode().Perm()),
		ModTime: info.ModTime().Unix(),
		SHA256:  hash,
	}, nil
}

// DiffPush determines which local files must be pushed to remote, and which remote files should be deleted.
func DiffPush(local, remote fleet.SyncManifest) (toPush []string, toDelete []string) {
	remoteMap := make(map[string]fleet.FileEntry, len(remote.Files))
	for _, f := range remote.Files {
		remoteMap[f.Path] = f
	}
	localMap := make(map[string]fleet.FileEntry, len(local.Files))
	for _, f := range local.Files {
		localMap[f.Path] = f
		rf, ok := remoteMap[f.Path]
		if !ok || rf.SHA256 != f.SHA256 || rf.Mode != f.Mode {
			toPush = append(toPush, f.Path)
		}
	}
	for _, rf := range remote.Files {
		if _, ok := localMap[rf.Path]; !ok {
			toDelete = append(toDelete, rf.Path)
		}
	}
	slices.Sort(toPush)
	slices.Sort(toDelete)
	return toPush, toDelete
}

// DiffPull determines which files changed or were created on remote compared to local.
func DiffPull(local, remote fleet.SyncManifest) (toPull []string) {
	localMap := make(map[string]fleet.FileEntry, len(local.Files))
	for _, f := range local.Files {
		localMap[f.Path] = f
	}
	for _, rf := range remote.Files {
		lf, ok := localMap[rf.Path]
		if !ok || lf.SHA256 != rf.SHA256 {
			toPull = append(toPull, rf.Path)
		}
	}
	slices.Sort(toPull)
	return toPull
}

// PackTarGz archives the specified relative paths inside rootDir as a .tar.gz byte slice.
func PackTarGz(rootDir string, relPaths []string) ([]byte, error) {
	return PackTarGzWithOptions(rootDir, relPaths, PackOptions{})
}

// PackTarGzWithOptions archives the specified relative paths inside rootDir as a .tar.gz byte slice,
// applying optional SQLite WAL safety checks.
func PackTarGzWithOptions(rootDir string, relPaths []string, opts PackOptions) ([]byte, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	for _, rel := range relPaths {
		full, err := safeJoin(absRoot, rel)
		if err != nil {
			return nil, fmt.Errorf("invalid relative path %q: %w", rel, err)
		}
		clean := normalizeRelPath(rel)
		if opts.SafeSQLite && IsSQLiteSidecar(clean) {
			continue
		}
		if err := ensureNoSymlinkComponents(absRoot, clean); err != nil {
			return nil, fmt.Errorf("symlink rejected for %q: %w", clean, err)
		}
		info, err := os.Lstat(full)
		if err != nil {
			return nil, fmt.Errorf("lstat %s: %w", clean, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("symlink not allowed: %q", clean)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := ensureRealContained(realRoot, full); err != nil {
			return nil, fmt.Errorf("path escapes workspace root: %q", clean)
		}

		readPath := full
		fileSize := info.Size()
		var snapPath string
		if opts.SafeSQLite && IsSQLiteDB(clean) && HasActiveSQLiteSidecar(full) {
			sp, ok := snapshotSQLiteDB(full)
			if !ok {
				// Never raw-copy an active WAL/journal SQLite file if a consistent backup snapshot cannot be taken.
				continue
			}
			snapPath = sp
			snapInfo, sErr := os.Stat(snapPath)
			if sErr != nil {
				_ = os.Remove(snapPath)
				continue
			}
			readPath = snapPath
			fileSize = snapInfo.Size()
		}

		hdr := &tar.Header{
			Name:     clean,
			Typeflag: tar.TypeReg,
			Mode:     int64(info.Mode().Perm()),
			Size:     fileSize,
			ModTime:  info.ModTime(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			if snapPath != "" {
				_ = os.Remove(snapPath)
			}
			return nil, err
		}
		f, err := os.Open(readPath)
		if err != nil {
			if snapPath != "" {
				_ = os.Remove(snapPath)
			}
			return nil, err
		}
		_, copyErr := io.Copy(tw, f)
		_ = f.Close()
		if snapPath != "" {
			_ = os.Remove(snapPath)
		}
		if copyErr != nil {
			return nil, copyErr
		}
	}

	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// UnpackTarGz extracts a .tar.gz archive safely into rootDir and removes deletePaths.
func UnpackTarGz(rootDir string, data []byte, deletePaths []string) error {
	return UnpackTarGzWithOptions(rootDir, data, deletePaths, UnpackOptions{})
}

// UnpackTarGzWithOptions extracts a .tar.gz archive into rootDir while enforcing
// symlink containment, regular-file type checks, size caps, optional path allowlists,
// and atomic temp-file replacement.
func UnpackTarGzWithOptions(rootDir string, data []byte, deletePaths []string, opts UnpackOptions) error {
	if err := os.MkdirAll(rootDir, 0o750); err != nil {
		return err
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return err
	}

	maxFile := opts.MaxFileBytes
	if maxFile <= 0 {
		maxFile = DefaultMaxUnpackFileBytes
	}
	maxTotal := opts.MaxTotalBytes
	if maxTotal <= 0 {
		maxTotal = DefaultMaxUnpackTotalBytes
	}

	var allowed map[string]bool
	if len(opts.AllowedPaths) > 0 {
		allowed = make(map[string]bool, len(opts.AllowedPaths))
		for k, v := range opts.AllowedPaths {
			if v {
				allowed[normalizeRelPath(k)] = true
			}
		}
	}

	if len(data) > 0 {
		gr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("gzip reader: %w", err)
		}
		defer func() { _ = gr.Close() }()

		var totalExtracted int64
		tr := tar.NewReader(gr)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fmt.Errorf("tar next: %w", err)
			}

			switch hdr.Typeflag {
			case tar.TypeDir:
				clean := normalizeRelPath(hdr.Name)
				if clean == "." {
					continue
				}
				target, err := safeJoin(absRoot, clean)
				if err != nil {
					return err
				}
				if err := ensureNoSymlinkComponents(absRoot, clean); err != nil {
					return err
				}
				if err := os.MkdirAll(target, 0o750); err != nil {
					return err
				}
				continue
			case tar.TypeReg, 0:
				// regular file, proceed below
			default:
				return fmt.Errorf("unsupported tar entry type %q for %q", hdr.Typeflag, hdr.Name)
			}

			clean := normalizeRelPath(hdr.Name)
			if len(allowed) > 0 && !allowed[clean] {
				return fmt.Errorf("archive entry %q not in allowlist", clean)
			}
			if opts.SafeSQLite && IsSQLiteSidecar(clean) {
				// Never extract SQLite -wal/-shm/-journal sidecars from peers.
				continue
			}

			target, err := safeJoin(absRoot, clean)
			if err != nil {
				return err
			}
			if err := ensureNoSymlinkComponents(absRoot, clean); err != nil {
				return err
			}
			if opts.SafeSQLite && IsSQLiteDB(clean) && HasActiveSQLiteSidecar(target) {
				// Never replace a SQLite database on disk while a local process holds an active WAL/SHM/journal.
				continue
			}
			parentDir := filepath.Dir(target)
			if err := os.MkdirAll(parentDir, 0o750); err != nil {
				return err
			}
			if err := ensureRealContained(realRoot, parentDir); err != nil {
				return fmt.Errorf("parent directory escapes workspace root: %q", clean)
			}
			if info, err := os.Lstat(target); err == nil {
				if info.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("refusing to overwrite symlink %q", clean)
				}
				if info.IsDir() {
					return fmt.Errorf("refusing to overwrite directory %q with file", clean)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}

			if hdr.Size > maxFile {
				return fmt.Errorf("archive entry %q exceeds max file size (%d > %d)", clean, hdr.Size, maxFile)
			}
			remaining := maxTotal - totalExtracted
			if remaining < 0 {
				return fmt.Errorf("archive exceeds max total size (%d)", maxTotal)
			}
			limit := min(maxFile, remaining)

			mode := os.FileMode(hdr.Mode & 0o777)
			if mode == 0 {
				mode = 0o644
			}

			tmpFile, err := os.CreateTemp(parentDir, ".fleet-unpack-*")
			if err != nil {
				return err
			}
			tmpPath := tmpFile.Name()
			cleanupTmp := func() { _ = os.Remove(tmpPath) }

			n, copyErr := io.Copy(tmpFile, io.LimitReader(tr, limit+1))
			if copyErr != nil {
				_ = tmpFile.Close()
				cleanupTmp()
				return copyErr
			}
			if n > limit {
				_ = tmpFile.Close()
				cleanupTmp()
				return fmt.Errorf("archive entry %q exceeds extraction size limit", clean)
			}
			totalExtracted += n

			if err := tmpFile.Chmod(mode); err != nil {
				_ = tmpFile.Close()
				cleanupTmp()
				return err
			}
			if err := tmpFile.Sync(); err != nil {
				_ = tmpFile.Close()
				cleanupTmp()
				return err
			}
			if err := tmpFile.Close(); err != nil {
				cleanupTmp()
				return err
			}
			if !hdr.ModTime.IsZero() {
				_ = os.Chtimes(tmpPath, time.Now(), hdr.ModTime)
			}
			if err := os.Rename(tmpPath, target); err != nil {
				cleanupTmp()
				return err
			}
			defaultHashCache.Delete(target)
		}
	}

	for _, rel := range deletePaths {
		clean := normalizeRelPath(rel)
		target, err := safeJoin(absRoot, clean)
		if err != nil {
			return err
		}
		if err := ensureNoSymlinkComponents(absRoot, clean); err != nil {
			return err
		}
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("delete %s: %w", clean, err)
		}
		defaultHashCache.Delete(target)
	}
	return nil
}

func normalizeRelPath(rel string) string {
	return path.Clean(strings.ReplaceAll(rel, "\\", "/"))
}

func safeJoin(absRoot, rel string) (string, error) {
	clean := normalizeRelPath(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("unsafe path %q", rel)
	}
	target := filepath.Join(absRoot, filepath.FromSlash(clean))
	relCheck, err := filepath.Rel(absRoot, target)
	if err != nil || strings.HasPrefix(relCheck, "..") {
		return "", fmt.Errorf("path escapes workspace root: %q", rel)
	}
	return target, nil
}

// ensureNoSymlinkComponents walks every existing path component from absRoot
// down to cleanRel and rejects any symlink along the way.
func ensureNoSymlinkComponents(absRoot, cleanRel string) error {
	parts := strings.Split(cleanRel, "/")
	cur := absRoot
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink component not allowed: %q", cleanRel)
		}
	}
	return nil
}

// ensureRealContained verifies that target resolves (after symlink evaluation) within realRoot.
func ensureRealContained(realRoot, target string) error {
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("resolved path %q escapes root %q", realTarget, realRoot)
	}
	return nil
}

// HashFile returns the hex-encoded SHA-256 digest of fullPath.
func HashFile(fullPath string) (string, error) {
	f, err := os.Open(fullPath)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func loadGitignore(p string) []string {
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var patterns []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
			continue
		}
		patterns = append(patterns, line)
	}
	return patterns
}

func matchesIgnore(relSlash, baseName string, isDir bool, patterns []string) bool {
	for _, pat := range patterns {
		dirOnly := strings.HasSuffix(pat, "/")
		p := strings.TrimSuffix(pat, "/")
		p = strings.TrimPrefix(p, "/")
		if p == "" {
			continue
		}
		if dirOnly && !isDir {
			// Also skip files under an ignored dir prefix.
			if strings.HasPrefix(relSlash, p+"/") {
				return true
			}
			continue
		}
		if strings.Contains(p, "/") {
			if ok, _ := path.Match(p, relSlash); ok {
				return true
			}
			if strings.HasPrefix(relSlash, p+"/") {
				return true
			}
		} else {
			if ok, _ := path.Match(p, baseName); ok {
				return true
			}
			if ok, _ := path.Match(p, relSlash); ok {
				return true
			}
		}
	}
	return false
}
