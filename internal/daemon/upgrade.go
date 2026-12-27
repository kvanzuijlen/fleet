package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/kvanzuijlen/fleet/internal/bootstrap"
	"github.com/kvanzuijlen/fleet/internal/fleet"
	"github.com/kvanzuijlen/fleet/internal/transport"
	"github.com/kvanzuijlen/fleet/internal/version"
)

// UpgradePeerOptions controls Orchestrator.UpgradePeer.
type UpgradePeerOptions struct {
	TargetVersion string    // explicit GitHub release tag (e.g. "v0.3.0"); empty matches local release or dev build
	Repo          string    // optional GitHub owner/repo override
	Force         bool      // upgrade even if peer already reports the same version / SHA-256
	PeerDownload  bool      // have the peer download directly from GitHub via POST /v1/upgrade/pull instead of pushing from this machine
	ProgressOut   io.Writer // optional progress log stream (e.g. CLI stdout)
}

// PeerUpgradeResult summarizes the outcome of upgrading a single peer.
type PeerUpgradeResult struct {
	NodeName  string `json:"node_name"`
	Transport string `json:"transport"`
	Status    string `json:"status"`           // "upgraded", "up-to-date", "skipped", "unverified"
	Method    string `json:"method,omitempty"` // "github-pull", "local-push", "push"
	Version   string `json:"version,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// UpgradePeer upgrades a single online peer SSH-free. By default it resolves the matching binary
// on this host (reusing the local executable for matching OS/arch, or caching each GitHub Release
// asset once per OS/arch on release builds) and pushes it zstd-compressed via POST /v1/upgrade.
// Set opts.PeerDownload to have the peer download directly from GitHub via POST /v1/upgrade/pull.
func (o *Orchestrator) UpgradePeer(ctx context.Context, host string, opts UpgradePeerOptions) (PeerUpgradeResult, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return PeerUpgradeResult{}, fmt.Errorf("host is required")
	}
	out := opts.ProgressOut
	if out == nil {
		out = io.Discard
	}

	node, ok := o.Registry.Get(host)
	if !ok {
		o.Refresh(ctx)
		node, ok = o.Registry.Get(host)
	}
	if !ok {
		return PeerUpgradeResult{}, fmt.Errorf("peer %q not found", host)
	}
	if node.Local {
		return PeerUpgradeResult{
			NodeName:  node.Name,
			Transport: node.Transport,
			Status:    "skipped",
			Detail:    "local host (use `fleet self-upgrade` instead)",
		}, nil
	}
	if node.Transport == "ssh" {
		return PeerUpgradeResult{
			NodeName:  node.Name,
			Transport: "ssh",
			Status:    "skipped",
			Detail:    "agentless SSH peer",
		}, nil
	}
	if !node.Online {
		return PeerUpgradeResult{}, fmt.Errorf("peer %q is offline", node.Name)
	}
	if rt := strings.TrimSpace(node.Manifest.ManagedRuntime); rt != "" {
		return PeerUpgradeResult{
			NodeName:  node.Name,
			Transport: node.Transport,
			Status:    "skipped",
			Detail:    "managed by " + rt,
		}, nil
	}

	tr, err := o.Transports.Get(node.Transport)
	if err != nil {
		return PeerUpgradeResult{}, err
	}

	targetTag := strings.TrimSpace(opts.TargetVersion)
	repo := strings.TrimSpace(opts.Repo)

	// 1. Optional peer-side GitHub Release download (`--peer-download` -> `POST /v1/upgrade/pull`).
	if opts.PeerDownload {
		pullTr, ok := tr.(transport.PullUpgradableTransport)
		if !ok {
			return PeerUpgradeResult{}, fmt.Errorf("transport %q does not support peer-download upgrades", node.Transport)
		}
		pullTag := targetTag
		if pullTag == "" && version.IsRelease() {
			pullTag = version.Version
		}
		tagLabel := pullTag
		if tagLabel == "" {
			tagLabel = "latest"
		}
		fmt.Fprintf(out, "\n=== Upgrading %s (%s/%s via %s — peer-download %s) ===\n",
			node.Name, node.Manifest.OS, node.Manifest.Arch, node.Transport, tagLabel)
		pullRes, pullErr := pullTr.UpgradePull(ctx, node, fleet.UpgradePullRequest{
			Version: pullTag,
			Repo:    repo,
			Force:   opts.Force,
		})
		if pullErr != nil {
			return PeerUpgradeResult{}, pullErr
		}
		if pullRes.Status == "up-to-date" && !pullRes.Restarting {
			fmt.Fprintf(out, "Peer %q is already up to date (%s).\n", node.Name, pullRes.Version)
			return PeerUpgradeResult{
				NodeName:  node.Name,
				Transport: node.Transport,
				Status:    "up-to-date",
				Method:    "github-pull",
				Version:   pullRes.Version,
				Detail:    pullRes.Version,
			}, nil
		}
		fmt.Fprintf(out, "[upgrade] Peer downloaded %s (sha256=%s); waiting for restart...\n", pullRes.Version, pullRes.SHA256)
		res, vErr := waitAndVerifyUpgradedPeer(ctx, tr, node, pullRes.SHA256, "github-pull", pullRes.Version, out)
		if vErr != nil {
			return PeerUpgradeResult{}, vErr
		}
		return res, nil
	}

	// 2. Controller-side binary resolution + zstd push (`POST /v1/upgrade`).
	up, ok := tr.(transport.UpgradableTransport)
	if !ok {
		return PeerUpgradeResult{}, fmt.Errorf("transport %q does not support SSH-free upgrades", node.Transport)
	}
	if node.Manifest.OS == "" || node.Manifest.Arch == "" {
		return PeerUpgradeResult{}, fmt.Errorf("peer %q manifest is missing OS/arch", node.Name)
	}

	sameArch := transport.NormalizeOS(node.Manifest.OS) == runtime.GOOS &&
		transport.NormalizeArch(node.Manifest.Arch) == runtime.GOARCH
	method := "push"
	if sameArch && targetTag == "" {
		method = "local-push"
	}

	fmt.Fprintf(out, "\n=== Upgrading %s (%s/%s via %s — %s) ===\n",
		node.Name, node.Manifest.OS, node.Manifest.Arch, node.Transport, method)

	binPath, cleanup, err := bootstrap.ResolveOrBuildBinaryForRelease(ctx, node.Manifest.OS, node.Manifest.Arch, targetTag, repo)
	if err != nil {
		return PeerUpgradeResult{}, fmt.Errorf("resolving binary: %w", err)
	}
	binBytes, err := os.ReadFile(binPath)
	cleanup()
	if err != nil {
		return PeerUpgradeResult{}, fmt.Errorf("reading binary: %w", err)
	}
	sum := sha256.Sum256(binBytes)
	shaHex := hex.EncodeToString(sum[:])
	shortSHA := shaHex[:12]

	if !opts.Force && node.Manifest.BinarySHA256 == shortSHA {
		fmt.Fprintf(out, "Peer %q is already up to date (sha256=%s).\n", node.Name, shortSHA)
		return PeerUpgradeResult{
			NodeName:  node.Name,
			Transport: node.Transport,
			Status:    "up-to-date",
			Method:    method,
			SHA256:    shortSHA,
			Detail:    "sha256=" + shortSHA,
		}, nil
	}

	fmt.Fprintf(out, "[upgrade] Pushing %.1f MiB binary (sha256=%s) to %s/v1/upgrade...\n",
		float64(len(binBytes))/(1024*1024), shortSHA, node.Address)
	var upRes fleet.UpgradeResult
	if pup, hasProg := tr.(transport.ProgressUpgradableTransport); hasProg {
		upRes, err = pup.UpgradeWithProgress(ctx, node, binBytes, shaHex, out)
	} else {
		upRes, err = up.Upgrade(ctx, node, binBytes, shaHex)
	}
	if err != nil {
		return PeerUpgradeResult{}, err
	}
	fmt.Fprintf(out, "[upgrade] Remote accepted binary (%s); waiting for restart...\n", upRes.SHA256)
	return waitAndVerifyUpgradedPeer(ctx, tr, node, shortSHA, method, targetTag, out)
}

func waitAndVerifyUpgradedPeer(ctx context.Context, tr transport.Transport, node fleet.Node, expectedSHA, method, targetVer string, out io.Writer) (PeerUpgradeResult, error) {
	waitAttempts := 20
	waitInterval := 500 * time.Millisecond
	if node.Transport == "tsnet" || node.Transport == "iroh" {
		waitAttempts = 30
		waitInterval = 1 * time.Second
	}
	select {
	case <-ctx.Done():
		return PeerUpgradeResult{}, ctx.Err()
	case <-time.After(800 * time.Millisecond):
	}
	var lastSHA string
	var lastTools int
	for range waitAttempts {
		if m, pErr := tr.Probe(ctx, node); pErr == nil {
			lastSHA = m.BinarySHA256
			lastTools = len(m.Tools)
			if expectedSHA == "" || m.BinarySHA256 == expectedSHA || m.BinarySHA256 == "" {
				ver := m.Version
				if ver == "" {
					ver = targetVer
				}
				fmt.Fprintf(out, "Upgraded %q (%s) -> online & verified (sha256=%s, %d tools)\n",
					node.Name, method, m.BinarySHA256, len(m.Tools))
				return PeerUpgradeResult{
					NodeName:  node.Name,
					Transport: node.Transport,
					Status:    "upgraded",
					Method:    method,
					Version:   ver,
					SHA256:    m.BinarySHA256,
					Detail:    fmt.Sprintf("sha256=%s, %d tools", m.BinarySHA256, len(m.Tools)),
				}, nil
			}
		}
		select {
		case <-ctx.Done():
			return PeerUpgradeResult{}, ctx.Err()
		case <-time.After(waitInterval):
		}
	}
	if lastSHA != "" {
		msg := fmt.Sprintf("online with sha256=%s (expected %s; %d tools)", lastSHA, expectedSHA, lastTools)
		fmt.Fprintf(out, "Upgraded %q -> %s\n", node.Name, msg)
		return PeerUpgradeResult{
			NodeName:  node.Name,
			Transport: node.Transport,
			Status:    "unverified",
			Method:    method,
			SHA256:    lastSHA,
			Detail:    msg,
		}, nil
	}
	msg := fmt.Sprintf("daemon did not respond within %s after restart", time.Duration(waitAttempts)*waitInterval)
	fmt.Fprintf(out, "Upgraded %q, but %s.\n", node.Name, msg)
	return PeerUpgradeResult{
		NodeName:  node.Name,
		Transport: node.Transport,
		Status:    "unverified",
		Method:    method,
		Detail:    msg,
	}, nil
}
