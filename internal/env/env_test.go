package env

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestDetectAndCacheEnvEnsure(t *testing.T) {
	dir := t.TempDir()
	// Minimal zero-dependency go.mod that `go mod download` handles offline instantly.
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/demo\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	files := DetectProjectFiles(dir)
	if len(files) != 1 || files[0] != "go.mod" {
		t.Fatalf("DetectProjectFiles = %v, want [go.mod]", files)
	}

	res1, err := Ensure(context.Background(), "local", "demo-1", dir)
	if err != nil {
		t.Fatalf("Ensure 1: %v", err)
	}
	if !res1.Ready || len(res1.Steps) != 1 {
		t.Fatalf("unexpected Ensure 1 result: %+v", res1)
	}
	if res1.Steps[0].Cached {
		t.Fatalf("first run should not be cached")
	}

	// Second run with unchanged go.mod must be a cache hit.
	res2, err := Ensure(context.Background(), "local", "demo-1", dir)
	if err != nil {
		t.Fatalf("Ensure 2: %v", err)
	}
	if !res2.Ready || len(res2.Steps) != 1 || !res2.Steps[0].Cached {
		t.Fatalf("expected cached hit on second run, got %+v", res2)
	}
}

func TestParseDotEnv(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".env")
	content := `# Comment line
API_URL="https://example.com"
export SECRET_KEY='s3cr3t=val'
PLAIN=hello
`
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ParseDotEnv(p)
	if err != nil {
		t.Fatalf("ParseDotEnv: %v", err)
	}
	if got["API_URL"] != "https://example.com" || got["SECRET_KEY"] != "s3cr3t=val" || got["PLAIN"] != "hello" {
		t.Fatalf("unexpected ParseDotEnv output: %+v", got)
	}
}

func TestEnvCacheInvalidationMissingToolAndFailure(t *testing.T) {
	t.Run("lockfile modification invalidates cache", func(t *testing.T) {
		dir := t.TempDir()
		goMod := filepath.Join(dir, "go.mod")
		if err := os.WriteFile(goMod, []byte("module example.com/a\n\ngo 1.22\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		res1, err := Ensure(context.Background(), "local", "ws", dir)
		if err != nil || !res1.Ready || res1.Steps[0].Cached {
			t.Fatalf("Ensure 1 = %+v, %v", res1, err)
		}
		if err := os.WriteFile(goMod, []byte("module example.com/b\n\ngo 1.22\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		res2, err := Ensure(context.Background(), "local", "ws", dir)
		if err != nil || !res2.Ready || res2.Steps[0].Cached {
			t.Fatalf("expected cache invalidation after go.mod change, got %+v, %v", res2, err)
		}
	})

	t.Run("missing tool is skipped with helpful reason", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "devbox.json"), []byte(`{}`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", t.TempDir())
		t.Setenv("HOME", t.TempDir())
		res, err := Ensure(context.Background(), "test-host", "ws", dir)
		if err != nil || !res.Ready || len(res.Steps) != 1 || !res.Steps[0].Skipped || res.Steps[0].Reason == "" {
			t.Fatalf("expected skipped devbox step with reason, got %+v, %v", res, err)
		}
	})

	t.Run("failing step sets Ready=false", func(t *testing.T) {
		dir := t.TempDir()
		binDir := t.TempDir()
		fakeGo := filepath.Join(binDir, "go")
		if err := os.WriteFile(fakeGo, []byte("#!/bin/sh\necho fail >&2\nexit 2\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/fail\n\ngo 1.22\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)
		t.Setenv("HOME", t.TempDir())
		res, err := Ensure(context.Background(), "local", "ws", dir)
		if err != nil {
			t.Fatalf("Ensure error: %v", err)
		}
		if res.Ready || len(res.Steps) != 1 || res.Steps[0].ExitCode != 2 {
			t.Fatalf("expected Ready=false exit 2, got %+v", res)
		}
	})
}
