package config

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Config is the root configuration persisted at ~/.config/fleet/config.json.
type Config struct {
	NodeName    string                   `json:"node_name"`
	Tags        []string                 `json:"tags,omitempty"`
	Daemon      DaemonConfig             `json:"daemon"`
	Router      RouterConfig             `json:"router"`
	Sync        SyncConfig               `json:"sync"`
	Transcripts TranscriptsConfig        `json:"transcripts,omitempty"`
	Peers       []PeerConfig             `json:"peers,omitempty"`
	Profiles    map[string]ProfileConfig `json:"profiles,omitempty"`
	LocalDenied bool                     `json:"-"` // set by ApplyOverlay when deny_hosts excludes NodeName
}

// TranscriptsConfig controls cross-host agent session transcript sync (Claude Code, Antigravity/Agy/IDE, Codex).
type TranscriptsConfig struct {
	Enabled          bool     `json:"enabled,omitempty"`
	Sources          []string `json:"sources,omitempty"`            // e.g. ["claude", "antigravity", "codex"]
	AutoSyncInterval string   `json:"auto_sync_interval,omitempty"` // Go duration e.g. "5m" for background daemon sync
}

// ProfileConfig scopes fleet hosts, routing context, rules, and ephemeral env vars for a
// specific environment (e.g. "work" vs "personal") without duplicating device registrations.
type ProfileConfig struct {
	AllowHosts     []string          `json:"allow_hosts,omitempty"`     // if non-empty, only these node names (plus local unless denied) are visible
	DenyHosts      []string          `json:"deny_hosts,omitempty"`      // node names excluded from this profile
	AllowTags      []string          `json:"allow_tags,omitempty"`      // if non-empty, remote peers must match at least one tag
	DefaultHost    string            `json:"default_host,omitempty"`    // optional preferred default host
	Context        string            `json:"context,omitempty"`         // extra routing context passed to AI routers (e.g. work/gVisor hints)
	WorkspaceDir   string            `json:"workspace_dir,omitempty"`   // optional default workspace directory
	RouterMode     string            `json:"router_mode,omitempty"`     // override router.mode
	RouterModel    string            `json:"router_model,omitempty"`    // override router.model
	RouterEndpoint string            `json:"router_endpoint,omitempty"` // override router.endpoint
	Rules          []RoutingRule     `json:"rules,omitempty"`           // extra deterministic rules prepended before global rules
	ForwardEnv     []string          `json:"forward_env,omitempty"`     // extra env var names forwarded ephemerally
	ForwardDotEnv  *bool             `json:"forward_dotenv,omitempty"`  // override sync.forward_dotenv
	Env            map[string]string `json:"env,omitempty"`             // static ephemeral env vars injected on commands in this profile
}

// DaemonConfig controls how this device listens for peer fleet connections.
type DaemonConfig struct {
	ListenAddr         string      `json:"listen_addr"`                    // e.g. "0.0.0.0:7420"
	Token              string      `json:"token,omitempty"`                // shared fleet bearer token
	LANDiscovery       bool        `json:"lan_discovery"`                  // broadcast/listen on UDP LAN beacon
	LANPort            int         `json:"lan_port"`                       // default 7421
	WorkRoot           string      `json:"work_root,omitempty"`            // default ~/.cache/fleet/workspaces
	Ingress            bool        `json:"ingress,omitempty"`              // allow Home Assistant Ingress proxy to access dashboard UI routes without Bearer token
	AllowSecretExport  bool        `json:"allow_secret_export,omitempty"`  // allow GET /v1/setup/mcp?secrets=true to export unredacted client secrets
	DisableSelfUpgrade bool        `json:"disable_self_upgrade,omitempty"` // mark node as externally managed so `fleet upgrade` skips in-place binary replacement
	Role               string      `json:"role,omitempty"`                 // optional node role: "worker" (default) or "hub" (auto-defaulted in Home Assistant)
	TSNet              TSNetConfig `json:"tsnet,omitempty"`                // optional embedded Tailscale tsnet node
	Iroh               IrohConfig  `json:"iroh,omitempty"`                 // optional pure-P2P QUIC listener via iroh/dumbpipe
}

// TSNetConfig configures an embedded Tailscale/Headscale node inside `fleet daemon` (build with -tags tsnet).
type TSNetConfig struct {
	Enabled    bool   `json:"enabled,omitempty"`
	Hostname   string `json:"hostname,omitempty"`     // Tailnet hostname (defaults to "<node_name>-fleet" for daemon, "<node_name>-client" for client)
	ControlURL string `json:"control_url,omitempty"`  // optional Headscale control server URL (e.g. "https://headscale.example.com"; empty = Tailscale SaaS)
	StateDir   string `json:"state_dir,omitempty"`    // defaults to ~/.config/fleet/tsnet/<hostname>
	AuthKeyEnv string `json:"auth_key_env,omitempty"` // defaults to TS_AUTHKEY
	Port       int    `json:"port,omitempty"`         // defaults to 7420
}

// IrohConfig configures pure-P2P QUIC NAT traversal via iroh (dumbpipe).
type IrohConfig struct {
	Enabled        bool   `json:"enabled,omitempty"`
	DumbpipeBinary string `json:"dumbpipe_binary,omitempty"` // defaults to "dumbpipe"
}

// RouterConfig configures hybrid host routing. All API keys are optional.
type RouterConfig struct {
	Mode          string        `json:"mode"`                     // routing mode (e.g. "auto", "rules", or a specific backend name)
	Provider      string        `json:"provider,omitempty"`       // explicit provider override when mode=auto
	Model         string        `json:"model,omitempty"`          // e.g. "gemma4", "jev-latest", "gemini-2.5-flash", "claude-3-5-haiku-latest", "gpt-4o-mini"
	Endpoint      string        `json:"endpoint,omitempty"`       // custom API base URL
	APIKeyEnv     string        `json:"api_key_env,omitempty"`    // env var holding API key
	APIKey        string        `json:"api_key,omitempty"`        // optional inline API key
	MinConfidence float64       `json:"min_confidence,omitempty"` // default 0.55
	Rules         []RoutingRule `json:"rules,omitempty"`          // custom deterministic rules
}

// RoutingRule maps matching commands or workspaces deterministically to a node, OS, or tag.
type RoutingRule struct {
	Name       string `json:"name,omitempty"`
	MatchRegex string `json:"match_regex,omitempty"` // regex matched against command/task text
	MatchFile  string `json:"match_file,omitempty"`  // filename present in workspace (e.g. "Podfile", "Dockerfile")
	TargetHost string `json:"target_host,omitempty"` // exact node name
	TargetOS   string `json:"target_os,omitempty"`   // darwin, linux, windows
	RequireTag string `json:"require_tag,omitempty"` // e.g. "gpu"
}

// SyncConfig controls workspace synchronization and environment materialization.
type SyncConfig struct {
	ExtraIgnores  []string `json:"extra_ignores,omitempty"`
	ForwardEnv    []string `json:"forward_env,omitempty"` // allowlisted env var names forwarded ephemerally
	ForwardDotEnv bool     `json:"forward_dotenv"`        // ephemerally forward local workspace .env vars in memory (never written to remote disk)
	AutoEnvEnsure bool     `json:"auto_env_ensure"`       // auto-run mise/uv/pnpm/go/cargo/nix/devcontainer bootstrap
	PullBack      bool     `json:"pull_back"`             // pull modified files back after remote exec
	MaxFileSizeMB int64    `json:"max_file_size_mb"`      // default 50
}

// PeerConfig represents a registered remote host.
type PeerConfig struct {
	Name              string   `json:"name"`
	Transport         string   `json:"transport"`                    // lan, ssh, tailscale, tsnet, iroh
	Address           string   `json:"address"`                      // http://ip:7420, ssh-alias, tailscale-ip, iroh-node-id
	FallbackTransport string   `json:"fallback_transport,omitempty"` // e.g. "tsnet" or "iroh" when primary LAN is unreachable away from home
	FallbackAddress   string   `json:"fallback_address,omitempty"`   // e.g. "http://trycoo-fleet:7420"
	SSHTarget         string   `json:"ssh_target,omitempty"`         // saved SSH target from `fleet bootstrap` for `fleet upgrade` & `fleet shell`
	Token             string   `json:"token,omitempty"`              // peer bearer token (defaults to Daemon.Token if empty)
	Tags              []string `json:"tags,omitempty"`               // extra local tags for this peer
	OSHint            string   `json:"os_hint,omitempty"`            // optional OS hint when peer is offline
	ArchHint          string   `json:"arch_hint,omitempty"`          // optional arch hint when peer is offline
	WorkRoot          string   `json:"work_root,omitempty"`          // remote cache path override (useful for ssh)
}

// DefaultConfigPath returns ~/.config/fleet/config.json (or FLEET_CONFIG if set).
func DefaultConfigPath() string {
	if p := strings.TrimSpace(os.Getenv("FLEET_CONFIG")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "fleet.json"
	}
	return filepath.Join(home, ".config", "fleet", "config.json")
}

// DefaultWorkRoot returns ~/.cache/fleet/workspaces.
func DefaultWorkRoot() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "fleet-workspaces")
	}
	return filepath.Join(home, ".cache", "fleet", "workspaces")
}

// Default returns a sane zero-config starting configuration.
func Default() *Config {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "local-node"
	}
	host = strings.TrimSuffix(host, ".local")
	return &Config{
		NodeName: host,
		Daemon: DaemonConfig{
			ListenAddr:   "0.0.0.0:7420",
			LANDiscovery: true,
			LANPort:      7421,
			WorkRoot:     DefaultWorkRoot(),
		},
		Router: RouterConfig{
			Mode:          "auto",
			MinConfidence: 0.55,
		},
		Sync: SyncConfig{
			AutoEnvEnsure: true,
			PullBack:      true,
			MaxFileSizeMB: 50,
		},
	}
}

// GenerateToken creates a cryptographically random 32-byte hex fleet token.
func GenerateToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// ProfilesPath returns the standalone profiles.json path alongside cfgPath.
func ProfilesPath(cfgPath string) string {
	if strings.TrimSpace(cfgPath) == "" {
		cfgPath = DefaultConfigPath()
	}
	return filepath.Join(filepath.Dir(cfgPath), "profiles.json")
}

// PeersPath returns the standalone peers.json path alongside cfgPath.
func PeersPath(cfgPath string) string {
	if strings.TrimSpace(cfgPath) == "" {
		cfgPath = DefaultConfigPath()
	}
	return filepath.Join(filepath.Dir(cfgPath), "peers.json")
}

// SecretsPath returns the standalone secrets.env path alongside cfgPath (0600, never synced).
func SecretsPath(cfgPath string) string {
	if strings.TrimSpace(cfgPath) == "" {
		cfgPath = DefaultConfigPath()
	}
	return filepath.Join(filepath.Dir(cfgPath), "secrets.env")
}

// PeerTokenEnvKey returns the secrets.env key for a peer's custom bearer token (e.g. FLEET_PEER_TRYCOO_TOKEN).
func PeerTokenEnvKey(peerName string) string {
	var b strings.Builder
	b.WriteString("FLEET_PEER_")
	for _, r := range strings.ToUpper(strings.TrimSpace(peerName)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	b.WriteString("_TOKEN")
	return b.String()
}

// LoadProfiles reads standalone named profiles from profilesPath, returning an empty map if absent.
func LoadProfiles(profilesPath string) (map[string]ProfileConfig, error) {
	if strings.TrimSpace(profilesPath) == "" {
		profilesPath = ProfilesPath("")
	}
	data, err := os.ReadFile(profilesPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]ProfileConfig{}, nil
		}
		return nil, fmt.Errorf("read profiles %s: %w", profilesPath, err)
	}
	var profiles map[string]ProfileConfig
	if err := json.Unmarshal(data, &profiles); err != nil {
		return nil, fmt.Errorf("parse profiles %s: %w", profilesPath, err)
	}
	if profiles == nil {
		profiles = map[string]ProfileConfig{}
	}
	return profiles, nil
}

// SaveProfiles writes standalone profiles atomically to profilesPath with 0600 permissions.
func SaveProfiles(profilesPath string, profiles map[string]ProfileConfig) error {
	if strings.TrimSpace(profilesPath) == "" {
		profilesPath = ProfilesPath("")
	}
	if profiles == nil {
		profiles = map[string]ProfileConfig{}
	}
	return writeJSONAtomic(profilesPath, profiles, ".profiles-*.tmp")
}

// LoadPeers reads standalone peer definitions from peersPath, returning nil if absent.
func LoadPeers(peersPath string) ([]PeerConfig, error) {
	if strings.TrimSpace(peersPath) == "" {
		peersPath = PeersPath("")
	}
	data, err := os.ReadFile(peersPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read peers %s: %w", peersPath, err)
	}
	var peers []PeerConfig
	if err := json.Unmarshal(data, &peers); err != nil {
		return nil, fmt.Errorf("parse peers %s: %w", peersPath, err)
	}
	return peers, nil
}

// SavePeers writes token-free peer definitions atomically to peersPath with 0600 permissions.
func SavePeers(peersPath string, peers []PeerConfig) error {
	if strings.TrimSpace(peersPath) == "" {
		peersPath = PeersPath("")
	}
	sanitized := make([]PeerConfig, 0, len(peers))
	for _, p := range peers {
		cp := p
		cp.Token = ""
		cp.Tags = slices.Clone(p.Tags)
		sanitized = append(sanitized, cp)
	}
	return writeJSONAtomic(peersPath, sanitized, ".peers-*.tmp")
}

// LoadSecrets parses KEY=VALUE pairs from secrets.env, returning an empty map if absent.
func LoadSecrets(secretsPath string) (map[string]string, error) {
	if strings.TrimSpace(secretsPath) == "" {
		secretsPath = SecretsPath("")
	}
	data, err := os.ReadFile(secretsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("read secrets %s: %w", secretsPath, err)
	}
	out := make(map[string]string)
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k != "" {
			out[k] = v
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan secrets %s: %w", secretsPath, err)
	}
	return out, nil
}

// SaveSecrets writes KEY=VALUE pairs atomically to secretsPath with 0600 permissions.
func SaveSecrets(secretsPath string, secrets map[string]string) error {
	if strings.TrimSpace(secretsPath) == "" {
		secretsPath = SecretsPath("")
	}
	var b strings.Builder
	b.WriteString("# Managed by fleet — keep private (0600, never commit or sync)\n")
	for _, k := range slices.Sorted(maps.Keys(secrets)) {
		v := secrets[k]
		if v == "" {
			continue
		}
		if strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("secret %q must not contain newline characters", k)
		}
		fmt.Fprintf(&b, "%s=%s\n", k, v)
	}
	return writeBytesAtomic(secretsPath, []byte(b.String()), ".secrets-*.tmp")
}

// Load reads config from path (returning Default() if absent) and overlays sibling
// secrets.env, peers.json, and profiles.json.
func Load(path string) (*Config, error) {
	if path == "" {
		path = DefaultConfigPath()
	}
	cfg := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
	} else {
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	if cfg.Daemon.WorkRoot == "" {
		cfg.Daemon.WorkRoot = DefaultWorkRoot()
	}
	if cfg.Daemon.ListenAddr == "" {
		cfg.Daemon.ListenAddr = "0.0.0.0:7420"
	}
	if cfg.Daemon.LANPort == 0 {
		cfg.Daemon.LANPort = 7421
	}
	if cfg.Router.Mode == "" {
		cfg.Router.Mode = "auto"
	}
	if cfg.Router.MinConfidence <= 0 {
		cfg.Router.MinConfidence = 0.55
	}
	if cfg.Sync.MaxFileSizeMB <= 0 {
		cfg.Sync.MaxFileSizeMB = 50
	}

	// 1. Overlay secrets.env (takes precedence over inline tokens in config.json).
	secrets, err := LoadSecrets(SecretsPath(path))
	if err != nil {
		return nil, err
	}
	if tok := strings.TrimSpace(secrets["FLEET_DAEMON_TOKEN"]); tok != "" {
		cfg.Daemon.Token = tok
	}
	if key := strings.TrimSpace(secrets["FLEET_ROUTER_API_KEY"]); key != "" {
		cfg.Router.APIKey = key
	}

	// 2. Overlay standalone sibling peers.json (skipping any self entry matching cfg.NodeName).
	extPeers, err := LoadPeers(PeersPath(path))
	if err != nil {
		return nil, err
	}
	for _, p := range extPeers {
		if p.Name == "" || p.Name == cfg.NodeName {
			continue
		}
		cfg.UpsertPeer(p)
	}
	// Apply per-peer tokens from secrets.env (falling back to daemon.token at runtime when empty).
	for i := range cfg.Peers {
		if tok := strings.TrimSpace(secrets[PeerTokenEnvKey(cfg.Peers[i].Name)]); tok != "" {
			cfg.Peers[i].Token = tok
		}
	}

	// 3. Overlay standalone sibling profiles.json (takes precedence over inline profiles in config.json).
	extProfiles, err := LoadProfiles(ProfilesPath(path))
	if err != nil {
		return nil, err
	}
	if len(extProfiles) > 0 {
		if cfg.Profiles == nil {
			cfg.Profiles = make(map[string]ProfileConfig, len(extProfiles))
		}
		for k, v := range extProfiles {
			cfg.Profiles[k] = cloneProfile(v)
		}
	}
	return cfg, nil
}

// Save writes configuration cleanly across sibling files in the config directory:
//   - config.json:   host-local settings (zero secrets, no peers/profiles)
//   - secrets.env:   daemon token, router API key, and custom per-peer tokens (0600)
//   - peers.json:    portable peer inventory (zero tokens)
//   - profiles.json: portable named profiles
func Save(path string, cfg *Config) error {
	if path == "" {
		path = DefaultConfigPath()
	}

	// 1. Persist secrets.env while preserving any extra user-managed env keys (e.g. TS_AUTHKEY).
	secretsPath := SecretsPath(path)
	existingSecrets, err := LoadSecrets(secretsPath)
	if err != nil {
		return err
	}
	secrets := maps.Clone(existingSecrets)
	if secrets == nil {
		secrets = make(map[string]string)
	}
	if cfg.Daemon.Token != "" {
		secrets["FLEET_DAEMON_TOKEN"] = cfg.Daemon.Token
	} else {
		delete(secrets, "FLEET_DAEMON_TOKEN")
	}
	if cfg.Router.APIKey != "" {
		secrets["FLEET_ROUTER_API_KEY"] = cfg.Router.APIKey
	} else {
		delete(secrets, "FLEET_ROUTER_API_KEY")
	}
	// Clear stale peer token keys and write only custom tokens that differ from Daemon.Token.
	for k := range secrets {
		if strings.HasPrefix(k, "FLEET_PEER_") && strings.HasSuffix(k, "_TOKEN") {
			delete(secrets, k)
		}
	}
	for _, p := range cfg.Peers {
		if p.Token != "" && p.Token != cfg.Daemon.Token {
			secrets[PeerTokenEnvKey(p.Name)] = p.Token
		}
	}
	if len(secrets) > 0 || fileExists(secretsPath) {
		if err := SaveSecrets(secretsPath, secrets); err != nil {
			return err
		}
	}

	// 2. Persist token-free peers.json when peers are configured or file already exists.
	peersPath := PeersPath(path)
	if len(cfg.Peers) > 0 || fileExists(peersPath) {
		if err := SavePeers(peersPath, cfg.Peers); err != nil {
			return err
		}
	}

	// 3. Persist profiles.json when profiles are configured or file already exists.
	profilesPath := ProfilesPath(path)
	if len(cfg.Profiles) > 0 || fileExists(profilesPath) {
		if err := SaveProfiles(profilesPath, cfg.Profiles); err != nil {
			return err
		}
	}

	// 4. Write clean, secret-free host config.json.
	hostCfg := cfg.Clone()
	hostCfg.Daemon.Token = ""
	hostCfg.Router.APIKey = ""
	hostCfg.Peers = nil
	hostCfg.Profiles = nil
	return writeJSONAtomic(path, hostCfg, ".config-*.tmp")
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func writeJSONAtomic(path string, v any, tmpPattern string) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", filepath.Base(path), err)
	}
	data = append(data, '\n')
	return writeBytesAtomic(path, data, tmpPattern)
}

func writeBytesAtomic(path string, data []byte, tmpPattern string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	f, err := os.CreateTemp(dir, tmpPattern)
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmp := f.Name()
	cleanup := func() { _ = os.Remove(tmp) }
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		cleanup()
		return fmt.Errorf("rename %s: %w", filepath.Base(path), err)
	}
	return nil
}

// ResolveAPIKey looks up the router's API key from inline config, configured env var, or default env var.
func (r RouterConfig) ResolveAPIKey(defaultEnv string) string {
	if strings.TrimSpace(r.APIKey) != "" {
		return strings.TrimSpace(r.APIKey)
	}
	if strings.TrimSpace(r.APIKeyEnv) != "" {
		if v := strings.TrimSpace(os.Getenv(r.APIKeyEnv)); v != "" {
			return v
		}
	}
	if defaultEnv != "" {
		if v := strings.TrimSpace(os.Getenv(defaultEnv)); v != "" {
			return v
		}
	}
	return ""
}

// UpsertPeer inserts or updates a peer entry by name.
func (c *Config) UpsertPeer(peer PeerConfig) {
	for i := range c.Peers {
		if c.Peers[i].Name == peer.Name {
			c.Peers[i] = peer
			return
		}
	}
	c.Peers = append(c.Peers, peer)
}

// Clone returns a deep copy of Config for safe profile/MCP scoping.
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	cp := *c
	cp.Tags = slices.Clone(c.Tags)
	cp.Router.Rules = slices.Clone(c.Router.Rules)
	cp.Sync.ExtraIgnores = slices.Clone(c.Sync.ExtraIgnores)
	cp.Sync.ForwardEnv = slices.Clone(c.Sync.ForwardEnv)
	cp.Transcripts.Sources = slices.Clone(c.Transcripts.Sources)
	if len(c.Peers) > 0 {
		cp.Peers = make([]PeerConfig, len(c.Peers))
		for i, peer := range c.Peers {
			peer.Tags = slices.Clone(peer.Tags)
			cp.Peers[i] = peer
		}
	}
	if len(c.Profiles) > 0 {
		cp.Profiles = make(map[string]ProfileConfig, len(c.Profiles))
		for k, p := range c.Profiles {
			cp.Profiles[k] = cloneProfile(p)
		}
	}
	return &cp
}

func cloneProfile(p ProfileConfig) ProfileConfig {
	cp := p
	cp.AllowHosts = slices.Clone(p.AllowHosts)
	cp.DenyHosts = slices.Clone(p.DenyHosts)
	cp.AllowTags = slices.Clone(p.AllowTags)
	cp.Rules = slices.Clone(p.Rules)
	cp.ForwardEnv = slices.Clone(p.ForwardEnv)
	if p.ForwardDotEnv != nil {
		v := *p.ForwardDotEnv
		cp.ForwardDotEnv = &v
	}
	cp.Env = maps.Clone(p.Env)
	return cp
}

// ApplyOverlay returns a scoped copy of Config with a ProfileConfig applied
// (filtering peers by allow_hosts/deny_hosts/allow_tags and overlaying router/sync rules).
func (c *Config) ApplyOverlay(p ProfileConfig) *Config {
	out := c.Clone()
	if p.RouterMode != "" {
		out.Router.Mode = p.RouterMode
	}
	if p.RouterModel != "" {
		out.Router.Model = p.RouterModel
	}
	if p.RouterEndpoint != "" {
		out.Router.Endpoint = p.RouterEndpoint
	}
	if len(p.Rules) > 0 {
		out.Router.Rules = slices.Concat(p.Rules, out.Router.Rules)
	}
	if len(p.ForwardEnv) > 0 {
		out.Sync.ForwardEnv = append(out.Sync.ForwardEnv, p.ForwardEnv...)
	}
	if p.ForwardDotEnv != nil {
		out.Sync.ForwardDotEnv = *p.ForwardDotEnv
	}

	allowHosts := toSet(p.AllowHosts)
	denyHosts := toSet(p.DenyHosts)
	allowTags := toSet(p.AllowTags)

	if denyHosts[out.NodeName] {
		out.LocalDenied = true
	}

	var filtered []PeerConfig
	for _, peer := range out.Peers {
		if denyHosts[peer.Name] {
			continue
		}
		if len(allowHosts) > 0 && !allowHosts[peer.Name] {
			continue
		}
		if len(allowTags) > 0 && !slices.ContainsFunc(peer.Tags, func(t string) bool { return allowTags[t] }) {
			continue
		}
		filtered = append(filtered, peer)
	}
	out.Peers = filtered
	return out
}

// ApplyProfile looks up a named profile in c.Profiles and applies it.
func (c *Config) ApplyProfile(name string) (*Config, ProfileConfig, error) {
	if strings.TrimSpace(name) == "" {
		return c.Clone(), ProfileConfig{}, nil
	}
	p, ok := c.Profiles[name]
	if !ok {
		return nil, ProfileConfig{}, fmt.Errorf("profile %q not found in config", name)
	}
	return c.ApplyOverlay(p), cloneProfile(p), nil
}

func toSet(items []string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, item := range items {
		s := strings.TrimSpace(item)
		if s != "" {
			m[s] = true
		}
	}
	return m
}
