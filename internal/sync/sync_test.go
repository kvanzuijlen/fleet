package sync

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestScanDiffPackUnpack(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()

	writeTestFile(t, filepath.Join(src, ".gitignore"), "*.log\nignored_dir/\n")
	writeTestFile(t, filepath.Join(src, "main.go"), "package main\nfunc main() {}\n")
	writeTestFile(t, filepath.Join(src, "sub", "helper.txt"), "hello world")
	writeTestFile(t, filepath.Join(src, "debug.log"), "should be ignored")
	writeTestFile(t, filepath.Join(src, "ignored_dir", "secret.txt"), "ignored")
	writeTestFile(t, filepath.Join(src, "node_modules", "pkg.js"), "default ignored")

	wsID := WorkspaceID(src)
	localManifest, err := Scan(src, wsID, Options{})
	if err != nil {
		t.Fatalf("Scan src: %v", err)
	}

	if len(localManifest.Files) != 3 {
		t.Fatalf("expected 3 files, got %d: %+v", len(localManifest.Files), localManifest.Files)
	}

	remoteManifest, err := Scan(dst, wsID, Options{})
	if err != nil {
		t.Fatalf("Scan dst: %v", err)
	}

	toPush, toDelete := DiffPush(localManifest, remoteManifest)
	if len(toPush) != 3 || len(toDelete) != 0 {
		t.Fatalf("DiffPush = push:%v del:%v", toPush, toDelete)
	}

	archive, err := PackTarGz(src, toPush)
	if err != nil {
		t.Fatalf("PackTarGz: %v", err)
	}
	if err := UnpackTarGz(dst, archive, toDelete); err != nil {
		t.Fatalf("UnpackTarGz: %v", err)
	}

	remoteManifest2, err := Scan(dst, wsID, Options{})
	if err != nil {
		t.Fatalf("Scan dst 2: %v", err)
	}
	toPush2, toDelete2 := DiffPush(localManifest, remoteManifest2)
	if len(toPush2) != 0 || len(toDelete2) != 0 {
		t.Fatalf("expected empty second diff, got push:%v del:%v", toPush2, toDelete2)
	}

	writeTestFile(t, filepath.Join(dst, "build_output.txt"), "compiled ok")
	remoteManifest3, _ := Scan(dst, wsID, Options{})
	toPull := DiffPull(localManifest, remoteManifest3)
	if len(toPull) != 1 || toPull[0] != "build_output.txt" {
		t.Fatalf("DiffPull = %v, want [build_output.txt]", toPull)
	}
}

func TestScanExclusionsAndSingleFile(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	writeTestFile(t, outside, "top-secret")

	writeTestFile(t, filepath.Join(root, "ok.txt"), "hello")
	writeTestFile(t, filepath.Join(root, ".env"), "API_KEY=secret")
	writeTestFile(t, filepath.Join(root, ".env.local"), "API_KEY=local")
	writeTestFile(t, filepath.Join(root, "big.bin"), strings.Repeat("x", 1024))
	if err := os.Symlink(outside, filepath.Join(root, "link.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	m, err := Scan(root, "ws", Options{MaxFileSizeBytes: 512})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(m.Files) != 1 || m.Files[0].Path != "ok.txt" {
		t.Fatalf("Scan files = %+v, want only [ok.txt]", m.Files)
	}

	if _, err := PackTarGz(root, []string{"link.txt"}); err == nil {
		t.Fatalf("expected PackTarGz to reject symlink")
	}

	entry, err := ScanSingleFile(root, "ok.txt")
	if err != nil || entry.Path != "ok.txt" {
		t.Fatalf("ScanSingleFile(ok.txt) = %+v, %v", entry, err)
	}
	if _, err := ScanSingleFile(root, "../escape"); err == nil {
		t.Fatalf("expected ScanSingleFile to reject traversal")
	}
	if _, err := ScanSingleFile(root, "link.txt"); err == nil {
		t.Fatalf("expected ScanSingleFile to reject symlink")
	}
	if _, err := ScanSingleFile(root, "missing.txt"); err == nil {
		t.Fatalf("expected ScanSingleFile to fail on missing file")
	}
}

func TestUnpackTarGzSecurityBoundaries(t *testing.T) {
	t.Run("rejects tar-slip traversal", func(t *testing.T) {
		for _, bad := range []string{"../escape.txt", `..\escape.txt`, "/etc/passwd"} {
			arc := makeCustomTarGz(t, []tarEntry{{name: bad, body: "pwn", typeflag: tar.TypeReg}})
			if err := UnpackTarGz(t.TempDir(), arc, nil); err == nil {
				t.Errorf("expected error for %q", bad)
			}
		}
	})

	t.Run("rejects symlink and hardlink entries", func(t *testing.T) {
		for _, tf := range []byte{tar.TypeSymlink, tar.TypeLink} {
			arc := makeCustomTarGz(t, []tarEntry{{name: "badlink", linkname: "/etc/passwd", typeflag: tf}})
			if err := UnpackTarGz(t.TempDir(), arc, nil); err == nil {
				t.Errorf("expected error for typeflag %q", tf)
			}
		}
	})

	t.Run("handles TypeDir cleanly", func(t *testing.T) {
		dst := t.TempDir()
		arc := makeCustomTarGz(t, []tarEntry{
			{name: "dir/", typeflag: tar.TypeDir},
			{name: "dir/file.txt", body: "ok", typeflag: tar.TypeReg},
		})
		if err := UnpackTarGz(dst, arc, nil); err != nil {
			t.Fatalf("UnpackTarGz with TypeDir: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dst, "dir", "file.txt"))
		if err != nil || string(got) != "ok" {
			t.Fatalf("got %q, %v", got, err)
		}
	})

	t.Run("enforces AllowedPaths", func(t *testing.T) {
		dst := t.TempDir()
		arc := makeCustomTarGz(t, []tarEntry{
			{name: "allowed.txt", body: "ok", typeflag: tar.TypeReg},
			{name: ".git/hooks/pre-commit", body: "evil", typeflag: tar.TypeReg},
		})
		err := UnpackTarGzWithOptions(dst, arc, nil, UnpackOptions{
			AllowedPaths: map[string]bool{"allowed.txt": true},
		})
		if err == nil {
			t.Fatalf("expected error for non-allowlisted entry")
		}
		if _, statErr := os.Stat(filepath.Join(dst, ".git", "hooks", "pre-commit")); statErr == nil {
			t.Fatalf("disallowed entry was written")
		}
	})

	t.Run("rejects pre-existing symlink escape", func(t *testing.T) {
		dst := t.TempDir()
		outsideDir := t.TempDir()
		if err := os.Symlink(outsideDir, filepath.Join(dst, "linked")); err != nil {
			t.Fatal(err)
		}
		arc := makeCustomTarGz(t, []tarEntry{{name: "linked/pwn.txt", body: "evil", typeflag: tar.TypeReg}})
		if err := UnpackTarGz(dst, arc, nil); err == nil {
			t.Fatalf("expected error when extracting through symlink dir")
		}
		if _, statErr := os.Stat(filepath.Join(outsideDir, "pwn.txt")); statErr == nil {
			t.Fatalf("file escaped outside root via symlink")
		}
	})

	t.Run("enforces MaxFileBytes and MaxTotalBytes", func(t *testing.T) {
		arc := makeCustomTarGz(t, []tarEntry{{name: "bomb.bin", body: strings.Repeat("a", 2048), typeflag: tar.TypeReg}})
		err := UnpackTarGzWithOptions(t.TempDir(), arc, nil, UnpackOptions{MaxFileBytes: 1024})
		if err == nil {
			t.Fatalf("expected size-limit error")
		}
	})

	t.Run("rejects traversal in deletePaths and corrupt gzip", func(t *testing.T) {
		if err := UnpackTarGz(t.TempDir(), nil, []string{"../outside.txt"}); err == nil {
			t.Fatalf("expected error on deletePaths traversal")
		}
		if err := UnpackTarGz(t.TempDir(), []byte("not-gzip"), nil); err == nil {
			t.Fatalf("expected error on corrupt gzip")
		}
	})
}

func TestSafeSQLiteScanPackUnpack(t *testing.T) {
	t.Run("scan excludes sidecars and marks active DB locked", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, "closed.db"), "closed-content")
		writeTestFile(t, filepath.Join(dir, "live.db"), "live-base")
		writeTestFile(t, filepath.Join(dir, "live.db-wal"), "live-wal")
		writeTestFile(t, filepath.Join(dir, "live.db-shm"), "live-shm")
		writeTestFile(t, filepath.Join(dir, "rollback.sqlite3"), "rb-base")
		writeTestFile(t, filepath.Join(dir, "rollback.sqlite3-journal"), "rb-journal")

		m, err := Scan(dir, "transcript:antigravity-conversations", Options{SafeSQLite: true})
		if err != nil {
			t.Fatalf("Scan: %v", err)
		}
		byPath := make(map[string]bool)
		locked := make(map[string]bool)
		for _, f := range m.Files {
			byPath[f.Path] = true
			if f.Locked {
				locked[f.Path] = true
			}
		}
		if byPath["live.db-wal"] || byPath["live.db-shm"] || byPath["rollback.sqlite3-journal"] {
			t.Fatalf("sidecar files must not appear in manifest: %+v", m.Files)
		}
		if !byPath["closed.db"] || locked["closed.db"] {
			t.Fatalf("closed.db should be unlocked and present: %+v", m.Files)
		}
		if !locked["live.db"] || !locked["rollback.sqlite3"] {
			t.Fatalf("active DBs should be marked Locked: %+v", m.Files)
		}
	})

	t.Run("unpack skips sidecars and protects active target DB", func(t *testing.T) {
		dst := t.TempDir()
		writeTestFile(t, filepath.Join(dst, "live.db"), "local-live-db")
		writeTestFile(t, filepath.Join(dst, "live.db-wal"), "local-wal")

		arc := makeCustomTarGz(t, []tarEntry{
			{name: "live.db", body: "incoming-overwrite", typeflag: tar.TypeReg},
			{name: "live.db-wal", body: "incoming-wal", typeflag: tar.TypeReg},
			{name: "other.db-shm", body: "incoming-shm", typeflag: tar.TypeReg},
			{name: "safe.db", body: "incoming-safe", typeflag: tar.TypeReg},
		})
		if err := UnpackTarGzWithOptions(dst, arc, nil, UnpackOptions{SafeSQLite: true}); err != nil {
			t.Fatalf("UnpackTarGzWithOptions: %v", err)
		}
		gotLive, err := os.ReadFile(filepath.Join(dst, "live.db"))
		if err != nil || string(gotLive) != "local-live-db" {
			t.Fatalf("active target DB was overwritten: got %q, err=%v", gotLive, err)
		}
		gotWal, err := os.ReadFile(filepath.Join(dst, "live.db-wal"))
		if err != nil || string(gotWal) != "local-wal" {
			t.Fatalf("local WAL sidecar was overwritten: got %q, err=%v", gotWal, err)
		}
		if _, err := os.Stat(filepath.Join(dst, "other.db-shm")); !os.IsNotExist(err) {
			t.Fatalf("incoming -shm sidecar should not be extracted")
		}
		gotSafe, err := os.ReadFile(filepath.Join(dst, "safe.db"))
		if err != nil || string(gotSafe) != "incoming-safe" {
			t.Fatalf("safe.db should still be extracted: got %q, err=%v", gotSafe, err)
		}
	})

	t.Run("pack skips sidecars and non-SQLite active files, snapshots real WAL DB when sqlite3 available", func(t *testing.T) {
		src := t.TempDir()
		writeTestFile(t, filepath.Join(src, "fake.db"), "not-a-sqlite-header")
		writeTestFile(t, filepath.Join(src, "fake.db-wal"), "wal")
		writeTestFile(t, filepath.Join(src, "ok.txt"), "hello")

		arc, err := PackTarGzWithOptions(src, []string{"fake.db", "fake.db-wal", "ok.txt"}, PackOptions{SafeSQLite: true})
		if err != nil {
			t.Fatalf("PackTarGzWithOptions: %v", err)
		}
		dst := t.TempDir()
		if err := UnpackTarGz(dst, arc, nil); err != nil {
			t.Fatalf("UnpackTarGz: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dst, "fake.db")); !os.IsNotExist(err) {
			t.Fatalf("active non-snapshotable DB must be skipped, not raw-copied")
		}
		if _, err := os.Stat(filepath.Join(dst, "fake.db-wal")); !os.IsNotExist(err) {
			t.Fatalf("sidecar must not be packed")
		}
		if got, err := os.ReadFile(filepath.Join(dst, "ok.txt")); err != nil || string(got) != "hello" {
			t.Fatalf("ok.txt = %q, %v", got, err)
		}

		sqliteBin, err := exec.LookPath("sqlite3")
		if err != nil {
			t.Skip("sqlite3 not installed; skipping live WAL snapshot sub-check")
		}
		walSrc := t.TempDir()
		dbPath := filepath.Join(walSrc, "conv.db")
		// Create a WAL-mode DB and disable autocheckpoint so a non-empty -wal file remains on disk.
		cmd := exec.Command(sqliteBin, dbPath,
			"PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE notes(v TEXT); INSERT INTO notes VALUES ('committed-in-wal');")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("init WAL sqlite db: %v: %s", err, out)
		}
		// Ensure sidecar exists (SQLite cleans up WAL on clean exit; touch a WAL/SHM to simulate active handle).
		if !HasActiveSQLiteSidecar(dbPath) {
			writeTestFile(t, dbPath+"-shm", "active-shm")
		}
		snapArc, err := PackTarGzWithOptions(walSrc, []string{"conv.db"}, PackOptions{SafeSQLite: true})
		if err != nil {
			t.Fatalf("PackTarGzWithOptions(real sqlite): %v", err)
		}
		walDst := t.TempDir()
		if err := UnpackTarGzWithOptions(walDst, snapArc, nil, UnpackOptions{SafeSQLite: true}); err != nil {
			t.Fatalf("UnpackTarGzWithOptions(real sqlite): %v", err)
		}
		out, err := exec.Command(sqliteBin, filepath.Join(walDst, "conv.db"), "SELECT v FROM notes;").CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "committed-in-wal" {
			t.Fatalf("restored snapshot query = %q, err=%v", strings.TrimSpace(string(out)), err)
		}
	})
}

func TestSafeJoinPreventsTraversal(t *testing.T) {
	root := t.TempDir()
	if _, err := safeJoin(root, "../escape.txt"); err == nil {
		t.Fatalf("expected error on path traversal")
	}
	if _, err := safeJoin(root, "/etc/passwd"); err == nil {
		t.Fatalf("expected error on absolute path")
	}
}

type tarEntry struct {
	name     string
	body     string
	linkname string
	typeflag byte
}

func makeCustomTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     0o644,
			Size:     int64(len(e.body)),
			Typeflag: e.typeflag,
			Linkname: e.linkname,
		}
		if e.typeflag == tar.TypeDir {
			hdr.Mode = 0o755
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader: %v", err)
		}
		if e.typeflag == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("Write: %v", err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeTestFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}
