package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Tailscale reuses the authenticated HTTP fleet RPC protocol over Tailscale / WireGuard IPs
// or MagicDNS names (e.g. "http://linux-gpu.tailnet.ts.net:7420"), plus optional tailnet peer discovery.
type Tailscale struct {
	*LAN
}

// NewTailscale creates a Tailscale/WireGuard transport.
func NewTailscale() *Tailscale {
	lan := NewLAN()
	lan.name = "tailscale"
	return &Tailscale{LAN: lan}
}

// TailscalePeer describes a peer discovered via `tailscale status --json`.
type TailscalePeer struct {
	HostName string
	DNSName  string
	IP       string
	OS       string
	Online   bool
}

// DiscoverTailscalePeers inspects the local tailscale CLI (if installed) to list peers.
func DiscoverTailscalePeers(ctx context.Context) ([]TailscalePeer, error) {
	if _, err := exec.LookPath("tailscale"); err != nil {
		return nil, fmt.Errorf("tailscale CLI not found: %w", err)
	}
	tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, "tailscale", "status", "--json")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("tailscale status: %w", err)
	}
	var raw struct {
		Peer map[string]struct {
			HostName     string   `json:"HostName"`
			DNSName      string   `json:"DNSName"`
			TailscaleIPs []string `json:"TailscaleIPs"`
			OS           string   `json:"OS"`
			Online       bool     `json:"Online"`
		} `json:"Peer"`
	}
	if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
		return nil, err
	}
	var peers []TailscalePeer
	for _, p := range raw.Peer {
		var ip string
		if len(p.TailscaleIPs) > 0 {
			ip = p.TailscaleIPs[0]
		}
		peers = append(peers, TailscalePeer{
			HostName: p.HostName,
			DNSName:  strings.TrimSuffix(p.DNSName, "."),
			IP:       ip,
			OS:       strings.ToLower(p.OS),
			Online:   p.Online,
		})
	}
	return peers, nil
}
