package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/kvanzuijlen/fleet/internal/version"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCompareSemver(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v0.2.0", "v0.3.0", -1},
		{"v0.9.0", "v0.10.0", -1},
		{"v0.3.0", "0.3.0", 0},
		{"v0.3.0-rc1", "v0.3.0", -1},
		{"v1.0.0", "v0.9.9", 1},
	}
	for _, tc := range cases {
		if got := version.CompareSemver(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareSemver(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestDownloadBinaryVerifiesChecksumAndCaches(t *testing.T) {
	binPayload := []byte("\x7fELF-mock-fleet-linux-amd64-v0.3.0")
	sum := sha256.Sum256(binPayload)
	sumHex := hex.EncodeToString(sum[:])

	downloads := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/owner/fleet/releases/download/v0.3.0/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s  fleet-linux-amd64\n", sumHex)
	})
	mux.HandleFunc("/owner/fleet/releases/download/v0.3.0/fleet-linux-amd64", func(w http.ResponseWriter, r *http.Request) {
		downloads++
		_, _ = w.Write(binPayload)
	})

	c := &Client{
		Repo:            "owner/fleet",
		DownloadBaseURL: "https://github.test",
		CacheDir:        filepath.Join(t.TempDir(), "releases"),
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, r)
			return rec.Result(), nil
		})},
		CurrentVersion: "v0.3.0",
	}

	// First call downloads and verifies SHA-256.
	p1, sha1, err := c.DownloadBinary(context.Background(), "v0.3.0", "linux", "amd64")
	if err != nil {
		t.Fatalf("DownloadBinary: %v", err)
	}
	if sha1 != sumHex || downloads != 1 {
		t.Fatalf("sha=%q downloads=%d, want %q and 1", sha1, downloads, sumHex)
	}

	// Second call hits local cache without re-downloading.
	p2, sha2, err := c.DownloadBinary(context.Background(), "v0.3.0", "linux", "amd64")
	if err != nil {
		t.Fatalf("DownloadBinary cached: %v", err)
	}
	if p2 != p1 || sha2 != sumHex || downloads != 1 {
		t.Fatalf("expected cache hit (downloads=%d), got p2=%q sha2=%q", downloads, p2, sha2)
	}

	// Tampered checksum fails strictly.
	badMux := http.NewServeMux()
	badMux.HandleFunc("/owner/fleet/releases/download/v0.3.1/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s  fleet-linux-amd64\n", strings.Repeat("a", 64))
	})
	badMux.HandleFunc("/owner/fleet/releases/download/v0.3.1/fleet-linux-amd64", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(binPayload)
	})
	c.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		badMux.ServeHTTP(rec, r)
		return rec.Result(), nil
	})}
	if _, _, err := c.DownloadBinary(context.Background(), "v0.3.1", "linux", "amd64"); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch error, got: %v", err)
	}
}

func TestCheckUpdateAndSelfUpgrade(t *testing.T) {
	t.Setenv("FLEET_NO_UPDATE_CHECK", "")
	newPayload := []byte("new-fleet-v0.4.0-binary-contents")
	sum := sha256.Sum256(newPayload)
	sumHex := hex.EncodeToString(sum[:])
	asset := AssetName(runtime.GOOS, runtime.GOARCH)

	apiHits := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/owner/fleet/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		apiHits++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"tag_name":"v0.4.0","html_url":"https://github.com/owner/fleet/releases/tag/v0.4.0"}`)
	})
	mux.HandleFunc("/owner/fleet/releases/download/v0.4.0/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s  %s\n", sumHex, asset)
	})
	mux.HandleFunc("/owner/fleet/releases/download/v0.4.0/"+asset, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(newPayload)
	})

	cacheRoot := filepath.Join(t.TempDir(), "cache")
	c := &Client{
		Repo:            "owner/fleet",
		APIBaseURL:      "https://api.github.test",
		DownloadBaseURL: "https://github.test",
		CacheDir:        filepath.Join(cacheRoot, "releases"),
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, r)
			return rec.Result(), nil
		})},
		CurrentVersion: "v0.3.0",
		SkipSelfCheck:  true,
	}

	// 1. CheckUpdate detects outdated release and caches the API response.
	chk1, err := c.CheckUpdate(context.Background(), false)
	if err != nil {
		t.Fatalf("CheckUpdate: %v", err)
	}
	if !chk1.Outdated || chk1.LatestVersion != "v0.4.0" || apiHits != 1 {
		t.Fatalf("unexpected CheckUpdate: %+v apiHits=%d", chk1, apiHits)
	}
	chk2, err := c.CheckUpdate(context.Background(), false)
	if err != nil || !chk2.Outdated || apiHits != 1 {
		t.Fatalf("expected cached update check (apiHits=%d), got %+v err=%v", apiHits, chk2, err)
	}

	// 2. SelfUpgrade downloads v0.4.0 and atomically replaces the target binary.
	targetExe := filepath.Join(t.TempDir(), "fleet")
	if err := os.WriteFile(targetExe, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := c.SelfUpgrade(context.Background(), SelfUpgradeOptions{TargetExePath: targetExe})
	if err != nil {
		t.Fatalf("SelfUpgrade: %v", err)
	}
	if res.AlreadyUpToDate || res.TargetVersion != "v0.4.0" || res.SHA256 != sumHex[:12] {
		t.Fatalf("unexpected SelfUpgradeResult: %+v", res)
	}
	gotBytes, err := os.ReadFile(targetExe)
	if err != nil || !bytes.Equal(gotBytes, newPayload) {
		t.Fatalf("target executable was not replaced cleanly")
	}

	c.CurrentVersion = "v0.4.0"
	res2, err := c.SelfUpgrade(context.Background(), SelfUpgradeOptions{TargetExePath: targetExe})
	if err != nil || !res2.AlreadyUpToDate {
		t.Fatalf("expected AlreadyUpToDate on v0.4.0, got %+v err=%v", res2, err)
	}
}

func TestDownloadBinaryValidationAndFailureModes(t *testing.T) {
	c := &Client{
		Repo:            "owner/fleet",
		DownloadBaseURL: "https://github.test",
		CacheDir:        filepath.Join(t.TempDir(), "releases"),
		CurrentVersion:  "v0.3.0",
	}

	t.Run("rejects path traversal in OS/Arch/Tag/Repo", func(t *testing.T) {
		if _, _, err := c.DownloadBinary(context.Background(), "v0.3.0", "linux/../../etc", "amd64"); err == nil {
			t.Errorf("expected error for invalid OS")
		}
		if _, _, err := c.DownloadBinary(context.Background(), "v0.3.0", "linux", "../../passwd"); err == nil {
			t.Errorf("expected error for invalid Arch")
		}
		if _, _, err := c.DownloadBinary(context.Background(), "../bad", "linux", "amd64"); err == nil {
			t.Errorf("expected error for invalid tag")
		}
		badRepo := *c
		badRepo.Repo = "../../evil"
		if _, _, err := badRepo.DownloadBinary(context.Background(), "v0.3.0", "linux", "amd64"); err == nil {
			t.Errorf("expected error for invalid repo")
		}
	})

	t.Run("refuses download when checksums.txt is 404 by default", func(t *testing.T) {
		c404 := *c
		c404.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			if strings.HasSuffix(r.URL.Path, "checksums.txt") {
				http.NotFound(rec, r)
				return rec.Result(), nil
			}
			_, _ = rec.WriteString("binary")
			return rec.Result(), nil
		})}
		if _, _, err := c404.DownloadBinary(context.Background(), "v0.3.0", "linux", "amd64"); err == nil || !strings.Contains(err.Error(), "checksums.txt") {
			t.Fatalf("expected missing checksums.txt error, got %v", err)
		}
	})

	t.Run("missing asset entry in checksums.txt fails", func(t *testing.T) {
		cMiss := *c
		cMiss.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			fmt.Fprintf(rec, "%s  fleet-darwin-arm64\n", strings.Repeat("b", 64))
			return rec.Result(), nil
		})}
		if _, _, err := cMiss.DownloadBinary(context.Background(), "v0.3.0", "linux", "amd64"); err == nil || !strings.Contains(err.Error(), "does not list") {
			t.Fatalf("expected missing entry error, got %v", err)
		}
	})

	t.Run("SelfUpgrade self-check failure cleans up staging file and preserves original", func(t *testing.T) {
		badBin := []byte("#!/bin/sh\nexit 1\n")
		sum := sha256.Sum256(badBin)
		sumHex := hex.EncodeToString(sum[:])
		asset := AssetName(runtime.GOOS, runtime.GOARCH)

		mux := http.NewServeMux()
		mux.HandleFunc("/owner/fleet/releases/download/v0.5.0/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "%s  %s\n", sumHex, asset)
		})
		mux.HandleFunc("/owner/fleet/releases/download/v0.5.0/"+asset, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(badBin)
		})

		targetDir := t.TempDir()
		targetExe := filepath.Join(targetDir, "fleet")
		if err := os.WriteFile(targetExe, []byte("original-exe"), 0o755); err != nil {
			t.Fatal(err)
		}

		cFail := &Client{
			Repo:            "owner/fleet",
			DownloadBaseURL: "https://github.test",
			CacheDir:        filepath.Join(t.TempDir(), "releases"),
			HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, r)
				return rec.Result(), nil
			})},
			CurrentVersion: "v0.4.0",
			SkipSelfCheck:  false,
		}
		if _, err := cFail.SelfUpgrade(context.Background(), SelfUpgradeOptions{
			TargetVersion: "v0.5.0",
			TargetExePath: targetExe,
		}); err == nil {
			t.Fatalf("expected self-check failure")
		}
		got, _ := os.ReadFile(targetExe)
		if string(got) != "original-exe" {
			t.Fatalf("original binary modified after failed self-check: %q", string(got))
		}
		entries, _ := os.ReadDir(targetDir)
		if len(entries) != 1 {
			t.Fatalf("staging temp file leaked in targetDir: %+v", entries)
		}
	})
}
