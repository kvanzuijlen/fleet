package version

import "testing"

func TestIsReleaseVersion(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"v0.3.0", true},
		{"1.0.0", true},
		{"v1.2.3-rc.1", true},
		{"", false},
		{"   ", false},
		{"dev", false},
		{"v0.3.0-dev", false},
	}
	for _, tc := range tests {
		if got := IsReleaseVersion(tc.in); got != tc.want {
			t.Errorf("IsReleaseVersion(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestCompareSemver(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"v0.1.0", "v0.2.0", -1},
		{"v1.0.0", "1.0.0", 0},
		{"v1.2.0", "v1.1.9", 1},
		{"v1.0.0-alpha.1", "v1.0.0", -1},
		{"v1.0.0", "v1.0.0-rc.1", 1},
		{"v1.0.0-alpha", "v1.0.0-beta", -1},
		{"dev", "v0.1.0", -1},
		{"v0.1.0", "dev", 1},
		{"dev", "dev", 0},
	}
	for _, tc := range tests {
		if got := CompareSemver(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareSemver(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestEffectiveRepo(t *testing.T) {
	t.Setenv("FLEET_GITHUB_REPO", "")
	if got := EffectiveRepo(); got != Repo {
		t.Fatalf("EffectiveRepo() = %q, want %q", got, Repo)
	}
	t.Setenv("FLEET_GITHUB_REPO", "/acme/custom-fleet/")
	if got := EffectiveRepo(); got != "acme/custom-fleet" {
		t.Fatalf("EffectiveRepo() = %q, want acme/custom-fleet", got)
	}
}
