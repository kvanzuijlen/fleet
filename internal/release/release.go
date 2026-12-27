package release

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	fleetsync "github.com/kvanzuijlen/fleet/internal/sync"
	"github.com/kvanzuijlen/fleet/internal/version"
)

const (
	defaultAPIBase      = "https://api.github.com"
	defaultDownloadBase = "https://github.com"
	updateCheckTTL      = 24 * time.Hour
	maxReleaseBinBytes  = 128 * 1024 * 1024
)

var (
	validTagRe   = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
	validRepoRe  = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)
	allowedOS    = map[string]bool{"linux": true, "darwin": true, "windows": true}
	allowedArch  = map[string]bool{"amd64": true, "arm64": true}
	sharedClient = &http.Client{Timeout: 5 * time.Minute}
)

// ValidateTargetOSArch strictly allowlists target GOOS/GOARCH pairs to prevent path traversal
// from untrusted peer manifests or user inputs.
func ValidateTargetOSArch(goos, goarch string) error {
	if !allowedOS[goos] {
		return fmt.Errorf("unsupported target OS %q (allowed: linux, darwin, windows)", goos)
	}
	if !allowedArch[goarch] {
		return fmt.Errorf("unsupported target architecture %q (allowed: amd64, arm64)", goarch)
	}
	return nil
}

// ValidateTag checks that tag is a safe release tag identifier without path separators.
func ValidateTag(tag string) error {
	tag = strings.TrimSpace(tag)
	if tag == "" || tag == "." || tag == ".." || strings.Contains(tag, "..") || !validTagRe.MatchString(tag) {
		return fmt.Errorf("invalid release tag %q", tag)
	}
	return nil
}

// ValidateRepo checks that repo is a valid GitHub "owner/repo" slug.
func ValidateRepo(repo string) error {
	repo = strings.Trim(strings.TrimSpace(repo), "/")
	if !validRepoRe.MatchString(repo) || strings.Contains(repo, "..") {
		return fmt.Errorf("invalid GitHub repository %q (expected owner/repo)", repo)
	}
	return nil
}

// ResolveExePath resolves override or the running executable path (following symlinks).
func ResolveExePath(override string) (string, error) {
	exePath := strings.TrimSpace(override)
	if exePath != "" {
		return exePath, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve current executable: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return exe, nil
}

// ReleaseInfo summarizes a GitHub release returned by the Releases API.
type ReleaseInfo struct {
	TagName     string `json:"tag_name"`
	HTMLURL     string `json:"html_url"`
	PublishedAt string `json:"published_at,omitempty"`
}

// UpdateCheck is the cached result of checking GitHub for a newer release.
type UpdateCheck struct {
	CurrentVersion string    `json:"current_version"`
	LatestVersion  string    `json:"latest_version"`
	ReleaseURL     string    `json:"release_url"`
	Outdated       bool      `json:"outdated"`
	CheckedAt      time.Time `json:"checked_at"`
}

// Client downloads verified fleet release binaries from GitHub Releases and performs update checks.
type Client struct {
	Repo                  string
	APIBaseURL            string
	DownloadBaseURL       string
	CacheDir              string
	HTTPClient            *http.Client
	CurrentVersion        string // defaults to version.Version (overridable in tests)
	SkipSelfCheck         bool   // test hook for synthetic binaries
	AllowMissingChecksums bool   // opt-in override; defaults to false (checksums.txt required)
}

// NewClient constructs a default GitHub Releases Client.
func NewClient() *Client {
	home, _ := os.UserHomeDir()
	cacheDir := filepath.Join(os.TempDir(), "fleet-releases")
	if home != "" {
		cacheDir = filepath.Join(home, ".cache", "fleet", "releases")
	}
	return &Client{
		Repo:            version.EffectiveRepo(),
		APIBaseURL:      defaultAPIBase,
		DownloadBaseURL: defaultDownloadBase,
		CacheDir:        cacheDir,
		HTTPClient:      &http.Client{Timeout: 5 * time.Minute},
		CurrentVersion:  version.Version,
	}
}

func (c *Client) repo() string {
	if strings.TrimSpace(c.Repo) != "" {
		return strings.Trim(strings.TrimSpace(c.Repo), "/")
	}
	return version.EffectiveRepo()
}

func (c *Client) apiBase() string {
	if c.APIBaseURL != "" {
		return strings.TrimRight(c.APIBaseURL, "/")
	}
	return defaultAPIBase
}

func (c *Client) downloadBase() string {
	if c.DownloadBaseURL != "" {
		return strings.TrimRight(c.DownloadBaseURL, "/")
	}
	return defaultDownloadBase
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return sharedClient
}

func (c *Client) currentVersion() string {
	if strings.TrimSpace(c.CurrentVersion) != "" {
		return strings.TrimSpace(c.CurrentVersion)
	}
	return version.Version
}

// AssetName returns the standard GitHub Release asset filename for a target OS/arch.
func AssetName(goos, goarch string) string {
	name := fmt.Sprintf("fleet-%s-%s", goos, goarch)
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

func (c *Client) newRequest(ctx context.Context, rawURL string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "fleet/"+c.currentVersion())
	if tok := cmp.Or(strings.TrimSpace(os.Getenv("GITHUB_TOKEN")), strings.TrimSpace(os.Getenv("GH_TOKEN"))); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return req, nil
}

func (c *Client) doWithRetry(ctx context.Context, buildReq func() (*http.Request, error)) (*http.Response, error) {
	const maxAttempts = 3
	backoffs := []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}
	var lastErr error
	for attempt := range maxAttempts {
		req, err := buildReq()
		if err != nil {
			return nil, err
		}
		resp, err := c.httpClient().Do(req)
		switch {
		case err != nil:
			lastErr = err
			if ctx.Err() != nil || attempt == maxAttempts-1 {
				return nil, lastErr
			}
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			if attempt == maxAttempts-1 {
				return resp, nil
			}
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		default:
			return resp, nil
		}
		base := backoffs[attempt]
		delay := base + time.Duration(rand.Int64N(int64(base/2))) //nolint:gosec // G404: non-cryptographic retry backoff jitter
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
	return nil, lastErr
}

// LatestRelease queries GitHub for the latest published release of the repository.
func (c *Client) LatestRelease(ctx context.Context) (ReleaseInfo, error) {
	repo := c.repo()
	if err := ValidateRepo(repo); err != nil {
		return ReleaseInfo{}, err
	}
	u := fmt.Sprintf("%s/repos/%s/releases/latest", c.apiBase(), repo)
	resp, err := c.doWithRetry(ctx, func() (*http.Request, error) {
		req, err := c.newRequest(ctx, u)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		return req, nil
	})
	if err != nil {
		return ReleaseInfo{}, fmt.Errorf("query GitHub latest release: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return ReleaseInfo{}, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return ReleaseInfo{}, fmt.Errorf("no GitHub releases found for %s", repo)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ReleaseInfo{}, fmt.Errorf("GitHub API returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var info ReleaseInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return ReleaseInfo{}, fmt.Errorf("decode GitHub release JSON: %w", err)
	}
	if err := ValidateTag(info.TagName); err != nil {
		return ReleaseInfo{}, fmt.Errorf("GitHub release response has invalid tag_name: %w", err)
	}
	return info, nil
}

// DownloadBinary downloads (or loads from local cache) the fleet binary for an exact release tag
// and OS/arch, verifying its SHA-256 against the release's checksums.txt.
func (c *Client) DownloadBinary(ctx context.Context, tag, goos, goarch string) (string, string, error) {
	tag = strings.TrimSpace(tag)
	if err := ValidateTag(tag); err != nil {
		return "", "", err
	}
	if err := ValidateTargetOSArch(goos, goarch); err != nil {
		return "", "", err
	}
	repo := c.repo()
	if err := ValidateRepo(repo); err != nil {
		return "", "", err
	}

	asset := AssetName(goos, goarch)
	tagDir := filepath.Join(c.CacheDir, tag)
	cachedPath := filepath.Join(tagDir, asset)
	shaPath := cachedPath + ".sha256"

	if st, err := os.Stat(cachedPath); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
		if wantBytes, err := os.ReadFile(shaPath); err == nil {
			want := strings.ToLower(strings.TrimSpace(string(wantBytes)))
			if got, err := fleetsync.HashFile(cachedPath); err == nil && len(want) == 64 && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1 {
				return cachedPath, got, nil
			}
		}
	}

	expectedSHA, hasChecksum, err := c.fetchAssetChecksum(ctx, repo, tag, asset)
	if err != nil {
		return "", "", err
	}

	assetURL := fmt.Sprintf("%s/%s/releases/download/%s/%s", c.downloadBase(), repo, tag, asset)
	resp, err := c.doWithRetry(ctx, func() (*http.Request, error) {
		return c.newRequest(ctx, assetURL)
	})
	if err != nil {
		return "", "", fmt.Errorf("download %s: %w", assetURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return "", "", fmt.Errorf("release asset %s not found at %s", asset, assetURL)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", "", fmt.Errorf("download %s returned HTTP %d: %s", assetURL, resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	if err := os.MkdirAll(tagDir, 0o750); err != nil {
		return "", "", fmt.Errorf("create release cache dir: %w", err)
	}
	tmpFile, err := os.CreateTemp(tagDir, ".download-*.tmp")
	if err != nil {
		return "", "", err
	}
	tmpPath := tmpFile.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(0o755); err != nil {
		_ = tmpFile.Close()
		return "", "", err
	}

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmpFile, h), io.LimitReader(resp.Body, maxReleaseBinBytes+1))
	if err != nil {
		_ = tmpFile.Close()
		return "", "", fmt.Errorf("save %s: %w", asset, err)
	}
	if n > maxReleaseBinBytes {
		_ = tmpFile.Close()
		return "", "", fmt.Errorf("release asset %s exceeds maximum size (%d MiB)", asset, maxReleaseBinBytes/(1024*1024))
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return "", "", err
	}
	if err := tmpFile.Close(); err != nil {
		return "", "", err
	}

	actualSHA := hex.EncodeToString(h.Sum(nil))
	if hasChecksum && subtle.ConstantTimeCompare([]byte(actualSHA), []byte(expectedSHA)) != 1 {
		return "", "", fmt.Errorf("SHA-256 mismatch for %s (%s): expected %s, got %s", asset, tag, expectedSHA, actualSHA)
	}

	if err := os.Rename(tmpPath, cachedPath); err != nil {
		return "", "", err
	}
	keepTmp = true
	_ = os.WriteFile(shaPath, []byte(actualSHA+"\n"), 0o600)
	return cachedPath, actualSHA, nil
}

func (c *Client) fetchAssetChecksum(ctx context.Context, repo, tag, asset string) (string, bool, error) {
	u := fmt.Sprintf("%s/%s/releases/download/%s/checksums.txt", c.downloadBase(), repo, tag)
	resp, err := c.doWithRetry(ctx, func() (*http.Request, error) {
		return c.newRequest(ctx, u)
	})
	if err != nil {
		return "", false, fmt.Errorf("fetch checksums.txt: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		if c.AllowMissingChecksums {
			return "", false, nil
		}
		return "", false, fmt.Errorf("release %s is missing checksums.txt; refusing unverified binary download", tag)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", false, fmt.Errorf("fetch checksums.txt returned HTTP %d", resp.StatusCode)
	}

	sc := bufio.NewScanner(io.LimitReader(resp.Body, 256*1024))
	for sc.Scan() {
		fields := strings.Fields(strings.TrimSpace(sc.Text()))
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(fields[0])
		name := filepath.Base(strings.TrimPrefix(fields[1], "*"))
		if name == asset && len(sum) == 64 {
			return sum, true, nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", false, fmt.Errorf("read checksums.txt: %w", err)
	}
	return "", false, fmt.Errorf("checksums.txt for %s does not list %s", tag, asset)
}

// CheckUpdate checks whether a newer GitHub release is available, caching results for 24h.
// Returns (nil, nil) when FLEET_NO_UPDATE_CHECK=1 is set.
func (c *Client) CheckUpdate(ctx context.Context, force bool) (*UpdateCheck, error) {
	if !force && isTruthy(os.Getenv("FLEET_NO_UPDATE_CHECK")) {
		return nil, nil
	}
	cacheFile := filepath.Join(filepath.Dir(c.CacheDir), "update-check.json")
	cur := c.currentVersion()

	if !force {
		if data, err := os.ReadFile(cacheFile); err == nil {
			var cached UpdateCheck
			if json.Unmarshal(data, &cached) == nil && time.Since(cached.CheckedAt) < updateCheckTTL && cached.LatestVersion != "" {
				cached.CurrentVersion = cur
				cached.Outdated = isOutdated(cur, cached.LatestVersion)
				return &cached, nil
			}
		}
	}

	tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	latest, err := c.LatestRelease(tctx)
	if err != nil {
		return nil, err
	}

	res := UpdateCheck{
		CurrentVersion: cur,
		LatestVersion:  latest.TagName,
		ReleaseURL:     latest.HTMLURL,
		Outdated:       isOutdated(cur, latest.TagName),
		CheckedAt:      time.Now().UTC(),
	}
	if err := os.MkdirAll(filepath.Dir(cacheFile), 0o750); err == nil {
		if b, err := json.MarshalIndent(res, "", "  "); err == nil {
			_ = os.WriteFile(cacheFile, b, 0o600)
		}
	}
	return &res, nil
}

// SelfUpgradeOptions configures a `fleet self-upgrade` operation.
type SelfUpgradeOptions struct {
	TargetVersion string // optional explicit tag (e.g. "v0.3.0"); defaults to latest GitHub release
	TargetExePath string // defaults to current resolved executable path
	Force         bool   // reinstall even if already on TargetVersion
}

// SelfUpgradeResult describes the outcome of SelfUpgrade.
type SelfUpgradeResult struct {
	PreviousVersion string `json:"previous_version"`
	TargetVersion   string `json:"target_version"`
	ReleaseURL      string `json:"release_url,omitempty"`
	ExecutablePath  string `json:"executable_path"`
	SHA256          string `json:"sha256,omitempty"`
	AlreadyUpToDate bool   `json:"already_up_to_date"`
}

// SelfUpgrade downloads the requested (or latest) GitHub release binary for this machine,
// verifies its SHA-256 and runs `<tmp> version`, and atomically replaces the current executable.
func (c *Client) SelfUpgrade(ctx context.Context, opts SelfUpgradeOptions) (SelfUpgradeResult, error) {
	cur := c.currentVersion()
	tag := strings.TrimSpace(opts.TargetVersion)
	releaseURL := ""
	if tag == "" {
		latest, err := c.LatestRelease(ctx)
		if err != nil {
			return SelfUpgradeResult{}, err
		}
		tag = latest.TagName
		releaseURL = latest.HTMLURL
	} else {
		if err := ValidateTag(tag); err != nil {
			return SelfUpgradeResult{}, err
		}
		if err := ValidateRepo(c.repo()); err != nil {
			return SelfUpgradeResult{}, err
		}
		releaseURL = fmt.Sprintf("%s/%s/releases/tag/%s", c.downloadBase(), c.repo(), tag)
	}

	exePath, err := ResolveExePath(opts.TargetExePath)
	if err != nil {
		return SelfUpgradeResult{}, err
	}

	res := SelfUpgradeResult{
		PreviousVersion: cur,
		TargetVersion:   tag,
		ReleaseURL:      releaseURL,
		ExecutablePath:  exePath,
	}

	if !opts.Force && version.IsReleaseVersion(cur) && version.CompareSemver(cur, tag) == 0 {
		res.AlreadyUpToDate = true
		return res, nil
	}

	cachedBin, shaHex, err := c.DownloadBinary(ctx, tag, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return res, err
	}

	if err := StageVerifyAndReplace(ctx, cachedBin, exePath, c.SkipSelfCheck); err != nil {
		return res, err
	}
	res.SHA256 = shaHex[:12]
	return res, nil
}

// StageVerifyAndReplace copies srcBin into a unique temp file beside targetExe, runs `<tmp> version`
// (unless skipSelfCheck is true) with FLEET_NO_UPDATE_CHECK=1, and atomically renames over targetExe.
func StageVerifyAndReplace(ctx context.Context, srcBin, targetExe string, skipSelfCheck bool) error {
	dir := filepath.Dir(targetExe)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dir, ".selfupgrade-*.tmp")
	if err != nil {
		return fmt.Errorf("create staging binary: %w", err)
	}
	tmpPath := tmpFile.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	in, err := os.Open(srcBin)
	if err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("stage replacement binary: %w", err)
	}
	if _, err := io.Copy(tmpFile, in); err != nil {
		_ = in.Close()
		_ = tmpFile.Close()
		return fmt.Errorf("stage replacement binary: %w", err)
	}
	_ = in.Close()
	if err := tmpFile.Chmod(0o755); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("chmod staging binary: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync staging binary: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close staging binary: %w", err)
	}

	if !skipSelfCheck {
		if err := VerifyBinarySelfCheck(ctx, tmpPath); err != nil {
			return err
		}
	}
	if err := os.Rename(tmpPath, targetExe); err != nil {
		return fmt.Errorf("replace %s: %w", targetExe, err)
	}
	keepTmp = true
	return nil
}

// VerifyBinarySelfCheck executes `<binPath> version` with update checks disabled to verify
// the replacement binary matches the host OS/architecture and starts cleanly.
func VerifyBinarySelfCheck(ctx context.Context, binPath string) error {
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(checkCtx, binPath, "version")
	cmd.Env = append(os.Environ(), "FLEET_NO_UPDATE_CHECK=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("downloaded binary self-check failed (%w): %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func isOutdated(cur, latest string) bool {
	latest = strings.TrimSpace(latest)
	if latest == "" || !version.IsReleaseVersion(cur) {
		return false
	}
	return version.CompareSemver(cur, latest) < 0
}

func isTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
