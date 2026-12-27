package sync

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

var sqliteHeaderMagic = []byte("SQLite format 3\x00")

var sqliteSidecarSuffixes = []string{"-wal", "-shm", "-journal"}

var sqliteDBExtensions = []string{".db", ".sqlite", ".sqlite3"}

// IsSQLiteSidecar reports whether name is a SQLite WAL, shared-memory, or rollback journal file.
func IsSQLiteSidecar(name string) bool {
	lower := strings.ToLower(filepath.Base(name))
	for _, suf := range sqliteSidecarSuffixes {
		if strings.HasSuffix(lower, suf) {
			return true
		}
	}
	return false
}

// IsSQLiteDB reports whether name has a SQLite database extension (.db, .sqlite, .sqlite3).
func IsSQLiteDB(name string) bool {
	lower := strings.ToLower(filepath.Base(name))
	for _, ext := range sqliteDBExtensions {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

// HasActiveSQLiteSidecar reports whether dbPath has a sibling -wal, -shm, or -journal file on disk,
// indicating an open or uncheckpointed SQLite database that must not be raw-copied or overwritten.
func HasActiveSQLiteSidecar(dbPath string) bool {
	for _, suf := range sqliteSidecarSuffixes {
		if _, err := os.Lstat(dbPath + suf); err == nil {
			return true
		}
	}
	return false
}

func isSQLiteHeader(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, len(sqliteHeaderMagic))
	if _, err := io.ReadFull(f, buf); err != nil {
		return false
	}
	return bytes.Equal(buf, sqliteHeaderMagic)
}

// snapshotSQLiteDB attempts a consistent, self-contained online backup of srcPath using
// SQLite's backup API via the sqlite3 CLI. Returns the temp snapshot path and true on success.
// Callers must remove the returned path when done.
func snapshotSQLiteDB(srcPath string) (string, bool) {
	if !isSQLiteHeader(srcPath) {
		return "", false
	}
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		return "", false
	}
	f, err := os.CreateTemp("", "fleet-sqlite-snap-*.db")
	if err != nil {
		return "", false
	}
	dstPath := f.Name()
	_ = f.Close()
	if strings.ContainsAny(dstPath, "'\"\r\n") {
		_ = os.Remove(dstPath)
		return "", false
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sqliteBin, "-cmd", ".timeout 2000", srcPath, fmt.Sprintf(".backup '%s'", dstPath))
	if err := cmd.Run(); err != nil {
		_ = os.Remove(dstPath)
		return "", false
	}
	info, err := os.Stat(dstPath)
	if err != nil || info.Size() == 0 || !isSQLiteHeader(dstPath) {
		_ = os.Remove(dstPath)
		return "", false
	}
	return dstPath, true
}
