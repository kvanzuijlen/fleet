package setupsync

import (
	"cmp"
	"fmt"
	"net"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/probe"
)

var peerMergeMu sync.Mutex

// HostPeersExport is returned by GET /v1/setup/peers (always token-free and SSH-alias-free).
type HostPeersExport struct {
	NodeName string              `json:"node_name"`
	Peers    []config.PeerConfig `json:"peers"`
}

// MergePeersRequest is sent to POST /v1/setup/peers/merge.
type MergePeersRequest struct {
	Peers  []config.PeerConfig `json:"peers"`
	DryRun bool                `json:"dry_run,omitempty"`
}

// PeerMergeReport summarizes what changed when merging mesh peers into peers.json.
type PeerMergeReport struct {
	NodeName    string   `json:"node_name,omitempty"`
	Path        string   `json:"path,omitempty"`
	Added       []string `json:"added,omitempty"`
	Updated     []string `json:"updated,omitempty"`
	Unchanged   []string `json:"unchanged,omitempty"`
	SkippedSelf bool     `json:"skipped_self,omitempty"`
	DryRun      bool     `json:"dry_run,omitempty"`
	Error       string   `json:"error,omitempty"`
}

// ExportPeers returns the portable peer list (stripping tokens and host-local SSH targets).
func ExportPeers(nodeName, cfgPath string) (HostPeersExport, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return HostPeersExport{}, err
	}
	peers := make([]config.PeerConfig, 0, len(cfg.Peers))
	for _, p := range cfg.Peers {
		if strings.TrimSpace(p.Name) == "" {
			continue
		}
		peers = append(peers, portablePeer(p))
	}
	slices.SortFunc(peers, func(a, b config.PeerConfig) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return HostPeersExport{
		NodeName: nodeName,
		Peers:    peers,
	}, nil
}

// BuildSelfPeer constructs a portable PeerConfig representing this host so peer mesh sync
// forms a symmetric full mesh (all other hosts learn how to reach this node too).
// When running inside a managed container (e.g. Docker/HA add-on), container-private LAN IPs
// are skipped and only tsnet is advertised unless another peer already knows the host's LAN IP.
func BuildSelfPeer(cfg *config.Config, knownPeers []config.PeerConfig) (config.PeerConfig, bool) {
	if cfg == nil || strings.TrimSpace(cfg.NodeName) == "" {
		return config.PeerConfig{}, false
	}

	port := "7420"
	if _, p, err := net.SplitHostPort(strings.TrimSpace(cfg.Daemon.ListenAddr)); err == nil && p != "" {
		port = p
	}

	var lanAddr string
	if probe.DetectManagedRuntime() == "" {
		if ip := detectRoutableLANIP(knownPeers); ip != "" {
			lanAddr = fmt.Sprintf("http://%s:%s", ip, port)
		}
	}

	var tsAddr string
	if cfg.Daemon.TSNet.Enabled {
		tsHost := strings.TrimSpace(cfg.Daemon.TSNet.Hostname)
		if tsHost == "" {
			tsHost = sanitizeTSHostname(cfg.NodeName + "-fleet")
		}
		tsPort := cfg.Daemon.TSNet.Port
		if tsPort <= 0 {
			tsPort = 7420
		}
		tsAddr = fmt.Sprintf("http://%s:%d", tsHost, tsPort)
	}

	p := config.PeerConfig{
		Name:     strings.TrimSpace(cfg.NodeName),
		Tags:     uniqueSortedStrings(cfg.Tags),
		OSHint:   runtime.GOOS,
		ArchHint: runtime.GOARCH,
	}
	switch {
	case lanAddr != "":
		p.Transport = "lan"
		p.Address = lanAddr
		if tsAddr != "" {
			p.FallbackTransport = "tsnet"
			p.FallbackAddress = tsAddr
		}
	case tsAddr != "":
		p.Transport = "tsnet"
		p.Address = tsAddr
	default:
		return config.PeerConfig{}, false
	}
	return p, true
}

func sanitizeTSHostname(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-':
			b.WriteRune(r)
		case r == '_' || r == '.' || r == ' ':
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func detectRoutableLANIP(knownPeers []config.PeerConfig) string {
	// Ask the OS routing table for the exact source IPv4 used to reach an existing LAN peer.
	for _, p := range knownPeers {
		if p.Transport != "lan" || strings.TrimSpace(p.Address) == "" {
			continue
		}
		u, err := url.Parse(p.Address)
		if err != nil || u.Host == "" {
			continue
		}
		target := u.Host
		if !strings.Contains(target, ":") {
			target += ":7420"
		}
		conn, err := net.Dial("udp4", target)
		if err != nil {
			continue
		}
		localAddr, ok := conn.LocalAddr().(*net.UDPAddr)
		_ = conn.Close()
		if ok && localAddr != nil && localAddr.IP != nil {
			if ip4 := localAddr.IP.To4(); ip4 != nil && !ip4.IsLoopback() && !ip4.IsLinkLocalUnicast() {
				return ip4.String()
			}
		}
	}

	// Fallback: first non-loopback private IPv4 (excluding 100.64.0.0/10 CGNAT/Tailscale).
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil {
			continue
		}
		ip4 := ipNet.IP.To4()
		if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
			continue
		}
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			continue
		}
		if ip4.IsPrivate() {
			return ip4.String()
		}
	}
	return ""
}

// MergePeerSnapshots computes a deterministic multi-way union of peer definitions across hosts.
func MergePeerSnapshots(exports []HostPeersExport) []config.PeerConfig {
	byName := make(map[string]config.PeerConfig)
	for _, exp := range exports {
		for _, raw := range exp.Peers {
			p := portablePeer(raw)
			if p.Name == "" {
				continue
			}
			prev, exists := byName[p.Name]
			if !exists {
				byName[p.Name] = p
				continue
			}
			byName[p.Name] = combinePeers(prev, p)
		}
	}
	out := make([]config.PeerConfig, 0, len(byName))
	for _, p := range byName {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b config.PeerConfig) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// MergePeersFile merges incoming portable peers into the standalone peers.json beside cfgPath
// without modifying config.json or secrets.env, skipping any entry matching nodeName and
// preserving existing local SSHTarget / WorkRoot overrides.
func MergePeersFile(nodeName, cfgPath string, incoming []config.PeerConfig, dryRun bool) (PeerMergeReport, error) {
	peerMergeMu.Lock()
	defer peerMergeMu.Unlock()

	if strings.TrimSpace(cfgPath) == "" {
		cfgPath = config.DefaultConfigPath()
	}
	peersPath := config.PeersPath(cfgPath)
	report := PeerMergeReport{
		NodeName: nodeName,
		Path:     peersPath,
		DryRun:   dryRun,
	}

	existingList, err := config.LoadPeers(peersPath)
	if err != nil {
		report.Error = err.Error()
		return report, err
	}
	if len(existingList) == 0 {
		if cfg, loadErr := config.Load(cfgPath); loadErr == nil && len(cfg.Peers) > 0 {
			existingList = cfg.Peers
		}
	}

	mergedMap := make(map[string]config.PeerConfig, len(existingList)+len(incoming))
	var order []string
	for _, p := range existingList {
		if p.Name == "" || p.Name == nodeName {
			continue
		}
		cp := p
		cp.Token = ""
		cp.Tags = slices.Clone(p.Tags)
		mergedMap[p.Name] = cp
		order = append(order, p.Name)
	}

	sortedIncoming := make([]config.PeerConfig, 0, len(incoming))
	for _, p := range incoming {
		sortedIncoming = append(sortedIncoming, portablePeer(p))
	}
	slices.SortFunc(sortedIncoming, func(a, b config.PeerConfig) int {
		return cmp.Compare(a.Name, b.Name)
	})

	for _, inc := range sortedIncoming {
		if inc.Name == "" {
			continue
		}
		if inc.Name == nodeName {
			report.SkippedSelf = true
			continue
		}
		prev, existed := mergedMap[inc.Name]
		if !existed {
			mergedMap[inc.Name] = inc
			order = append(order, inc.Name)
			report.Added = append(report.Added, inc.Name)
			continue
		}
		next := combinePeers(prev, inc)
		// Preserve host-local SSH target and WorkRoot overrides.
		if prev.SSHTarget != "" {
			next.SSHTarget = prev.SSHTarget
		}
		if prev.WorkRoot != "" {
			next.WorkRoot = prev.WorkRoot
		}
		if peersEqual(prev, next) {
			report.Unchanged = append(report.Unchanged, inc.Name)
		} else {
			mergedMap[inc.Name] = next
			report.Updated = append(report.Updated, inc.Name)
		}
	}

	if dryRun || (len(report.Added) == 0 && len(report.Updated) == 0) {
		return report, nil
	}

	finalList := make([]config.PeerConfig, 0, len(order))
	for _, name := range order {
		finalList = append(finalList, mergedMap[name])
	}
	if err := config.SavePeers(peersPath, finalList); err != nil {
		report.Error = err.Error()
		return report, err
	}
	return report, nil
}

func portablePeer(p config.PeerConfig) config.PeerConfig {
	cp := p
	cp.Name = strings.TrimSpace(p.Name)
	cp.Token = ""
	cp.SSHTarget = ""
	cp.Tags = uniqueSortedStrings(p.Tags)
	return cp
}

func combinePeers(prev, inc config.PeerConfig) config.PeerConfig {
	out := prev
	if inc.Transport != "" {
		out.Transport = inc.Transport
	}
	if inc.Address != "" {
		out.Address = inc.Address
	}
	if inc.FallbackTransport != "" {
		out.FallbackTransport = inc.FallbackTransport
	}
	if inc.FallbackAddress != "" {
		out.FallbackAddress = inc.FallbackAddress
	}
	if inc.OSHint != "" {
		out.OSHint = inc.OSHint
	}
	if inc.ArchHint != "" {
		out.ArchHint = inc.ArchHint
	}
	if inc.WorkRoot != "" && out.WorkRoot == "" {
		out.WorkRoot = inc.WorkRoot
	}
	out.Tags = uniqueSortedStrings(slices.Concat(prev.Tags, inc.Tags))
	out.Token = ""
	return out
}

func uniqueSortedStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(items))
	var out []string
	for _, it := range items {
		s := strings.TrimSpace(it)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

func peersEqual(a, b config.PeerConfig) bool {
	return a.Name == b.Name &&
		a.Transport == b.Transport &&
		a.Address == b.Address &&
		a.FallbackTransport == b.FallbackTransport &&
		a.FallbackAddress == b.FallbackAddress &&
		a.SSHTarget == b.SSHTarget &&
		a.OSHint == b.OSHint &&
		a.ArchHint == b.ArchHint &&
		a.WorkRoot == b.WorkRoot &&
		slices.Equal(uniqueSortedStrings(a.Tags), uniqueSortedStrings(b.Tags))
}
