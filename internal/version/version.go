package version

import (
	"cmp"
	"os"
	"strconv"
	"strings"
)

// Build-time metadata injected via -ldflags:
//
//	-X github.com/kvanzuijlen/fleet/internal/version.Version=v0.3.0
//	-X github.com/kvanzuijlen/fleet/internal/version.Commit=<sha>
//	-X github.com/kvanzuijlen/fleet/internal/version.Date=<rfc3339>
//	-X github.com/kvanzuijlen/fleet/internal/version.Repo=owner/repo
var (
	Version = "dev"
	Commit  = ""
	Date    = ""
	Repo    = "kvanzuijlen/fleet"
)

// EffectiveRepo returns the GitHub "owner/repo" used for release downloads and update checks.
func EffectiveRepo() string {
	if env := strings.TrimSpace(os.Getenv("FLEET_GITHUB_REPO")); env != "" {
		return strings.Trim(env, "/")
	}
	return strings.Trim(Repo, "/")
}

// IsReleaseVersion reports whether v looks like a tagged release version (not empty, "dev", or "*-dev").
func IsReleaseVersion(v string) bool {
	v = strings.TrimSpace(v)
	return v != "" && v != "dev" && !strings.HasSuffix(v, "-dev")
}

// IsRelease reports whether this binary was built from a tagged release version (e.g. "v0.3.0").
func IsRelease() bool {
	return IsReleaseVersion(Version)
}

// CompareSemver compares two semantic versions (with optional leading "v" and "-prerelease").
// Returns -1 if a < b, 0 if a == b, +1 if a > b.
func CompareSemver(a, b string) int {
	pa, okA := parseSemver(a)
	pb, okB := parseSemver(b)
	if !okA && !okB {
		return strings.Compare(strings.TrimSpace(a), strings.TrimSpace(b))
	}
	if !okA {
		return -1
	}
	if !okB {
		return 1
	}
	if d := cmp.Or(
		cmp.Compare(pa.major, pb.major),
		cmp.Compare(pa.minor, pb.minor),
		cmp.Compare(pa.patch, pb.patch),
	); d != 0 {
		return d
	}
	// Release (empty pre) > prerelease (non-empty pre) per semver 2.0.0.
	if pa.pre == "" && pb.pre == "" {
		return 0
	}
	if pa.pre == "" {
		return 1
	}
	if pb.pre == "" {
		return -1
	}
	return strings.Compare(pa.pre, pb.pre)
}

type semver struct {
	major int
	minor int
	patch int
	pre   string
}

func parseSemver(raw string) (semver, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	var pre string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return semver{}, false
	}
	maj, err := strconv.Atoi(parts[0])
	if err != nil {
		return semver{}, false
	}
	minV, err := strconv.Atoi(parts[1])
	if err != nil {
		return semver{}, false
	}
	patch := 0
	if len(parts) == 3 {
		patch, err = strconv.Atoi(parts[2])
		if err != nil {
			return semver{}, false
		}
	}
	return semver{major: maj, minor: minV, patch: patch, pre: pre}, true
}
