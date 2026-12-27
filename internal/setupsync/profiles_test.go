package setupsync

import (
	"path/filepath"
	"testing"

	"github.com/kvanzuijlen/fleet/internal/config"
)

func TestProfilesExportMergeAndSecretPreservation(t *testing.T) {
	dirA := t.TempDir()
	cfgPathA := filepath.Join(dirA, "config.json")
	cfgA := config.Default()
	cfgA.NodeName = "host-a"
	if err := config.Save(cfgPathA, cfgA); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveProfiles(config.ProfilesPath(cfgPathA), map[string]config.ProfileConfig{
		"work": {
			AllowHosts: []string{"trycoo"},
			Context:    "Linux builds on trycoo",
			Env: map[string]string{
				"GITHUB_TOKEN": "ghp_supersecret1234567890",
				"APP_ENV":      "staging",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Export without secrets must redact GITHUB_TOKEN while preserving APP_ENV.
	exp, err := ExportProfiles("host-a", cfgPathA, false)
	if err != nil {
		t.Fatalf("ExportProfiles: %v", err)
	}
	if exp.Profiles["work"].Env["GITHUB_TOKEN"] != RedactedPlaceholder {
		t.Fatalf("expected GITHUB_TOKEN redacted, got %q", exp.Profiles["work"].Env["GITHUB_TOKEN"])
	}
	if exp.Profiles["work"].Env["APP_ENV"] != "staging" {
		t.Fatalf("expected APP_ENV preserved, got %q", exp.Profiles["work"].Env["APP_ENV"])
	}

	// 2. Merge into host-b creates standalone profiles.json without modifying host-b's config.json.
	dirB := t.TempDir()
	cfgPathB := filepath.Join(dirB, "config.json")
	cfgB := config.Default()
	cfgB.NodeName = "host-b"
	cfgB.Daemon.Token = "host-b-token"
	if err := config.Save(cfgPathB, cfgB); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveProfiles(config.ProfilesPath(cfgPathB), map[string]config.ProfileConfig{
		"work": {
			AllowHosts: []string{"trycoo"},
			Env: map[string]string{
				"GITHUB_TOKEN": "ghp_local_real_secret_value",
			},
		},
		"homelab": {
			AllowTags: []string{"homelab"},
			DenyHosts: []string{"byk-mac"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	rep, err := MergeProfilesFile("host-b", cfgPathB, exp.Profiles, false)
	if err != nil {
		t.Fatalf("MergeProfilesFile: %v", err)
	}
	if len(rep.Updated) != 1 || rep.Updated[0] != "work" {
		t.Fatalf("expected work updated, got %+v", rep)
	}

	// Verify local real secret on host-b was NOT clobbered by RedactedPlaceholder,
	// homelab was preserved, and config.Load(cfgPathB) merges profiles.json cleanly!
	loadedB, err := config.Load(cfgPathB)
	if err != nil {
		t.Fatalf("config.Load(host-b): %v", err)
	}
	if loadedB.NodeName != "host-b" || loadedB.Daemon.Token != "host-b-token" {
		t.Fatalf("host-b config.json should be untouched: %+v", loadedB)
	}
	if loadedB.Profiles["work"].Env["GITHUB_TOKEN"] != "ghp_local_real_secret_value" {
		t.Fatalf("local secret was clobbered: %q", loadedB.Profiles["work"].Env["GITHUB_TOKEN"])
	}
	if loadedB.Profiles["work"].Context != "Linux builds on trycoo" {
		t.Fatalf("expected updated context, got %q", loadedB.Profiles["work"].Context)
	}
	if _, ok := loadedB.Profiles["homelab"]; !ok {
		t.Fatalf("expected existing homelab profile preserved")
	}

	// 3. Second merge with identical data is a no-op (Unchanged).
	rep2, err := MergeProfilesFile("host-b", cfgPathB, exp.Profiles, false)
	if err != nil {
		t.Fatalf("second MergeProfilesFile: %v", err)
	}
	if len(rep2.Added) != 0 || len(rep2.Updated) != 0 || len(rep2.Unchanged) != 1 {
		t.Fatalf("expected idempotent unchanged merge, got %+v", rep2)
	}
}
