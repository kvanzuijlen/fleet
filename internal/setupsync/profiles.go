package setupsync

import (
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/kvanzuijlen/fleet/internal/config"
)

var profileMergeMu sync.Mutex

// HostProfilesExport is returned by GET /v1/setup/profiles.
type HostProfilesExport struct {
	NodeName     string                          `json:"node_name"`
	Profiles     map[string]config.ProfileConfig `json:"profiles"`
	RedactedKeys []string                        `json:"redacted_keys,omitempty"`
}

// MergeProfilesRequest is sent to POST /v1/setup/profiles/merge.
type MergeProfilesRequest struct {
	Profiles map[string]config.ProfileConfig `json:"profiles"`
	DryRun   bool                            `json:"dry_run,omitempty"`
}

// ProfileMergeReport summarizes what changed when merging profiles into profiles.json.
type ProfileMergeReport struct {
	NodeName     string   `json:"node_name,omitempty"`
	Path         string   `json:"path,omitempty"`
	Added        []string `json:"added,omitempty"`
	Updated      []string `json:"updated,omitempty"`
	Unchanged    []string `json:"unchanged,omitempty"`
	RedactedKeys []string `json:"redacted_keys,omitempty"`
	DryRun       bool     `json:"dry_run,omitempty"`
	Error        string   `json:"error,omitempty"`
}

// ExportProfiles loads effective profiles (from profiles.json + any legacy inline profiles in config.json)
// and redacts inline secret env values unless includeSecrets is true.
func ExportProfiles(nodeName, cfgPath string, includeSecrets bool) (HostProfilesExport, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return HostProfilesExport{}, err
	}
	out := HostProfilesExport{
		NodeName: nodeName,
		Profiles: make(map[string]config.ProfileConfig, len(cfg.Profiles)),
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Profiles)) {
		p := cfg.Profiles[name]
		sanitized, redacted := sanitizeProfileForExport(name, p, includeSecrets)
		out.Profiles[name] = sanitized
		out.RedactedKeys = append(out.RedactedKeys, redacted...)
	}
	slices.Sort(out.RedactedKeys)
	return out, nil
}

// MergeProfileSnapshots computes the multi-way union of profiles across all exported hosts.
// When the same profile exists on multiple hosts, non-redacted Env values take precedence over RedactedPlaceholder.
func MergeProfileSnapshots(exports []HostProfilesExport) map[string]config.ProfileConfig {
	union := make(map[string]config.ProfileConfig)
	for _, exp := range exports {
		for _, name := range slices.Sorted(maps.Keys(exp.Profiles)) {
			inc := cloneProfileConfig(exp.Profiles[name])
			prev, exists := union[name]
			if !exists {
				union[name] = inc
				continue
			}
			merged := inc
			if len(prev.Env) > 0 || len(inc.Env) > 0 {
				envMap := make(map[string]string, len(prev.Env)+len(inc.Env))
				maps.Copy(envMap, prev.Env)
				for k, v := range inc.Env {
					if v == RedactedPlaceholder && envMap[k] != "" && envMap[k] != RedactedPlaceholder {
						continue
					}
					envMap[k] = v
				}
				merged.Env = envMap
			}
			union[name] = merged
		}
	}
	return union
}

// MergeProfilesFile merges incoming profiles into the standalone profiles.json beside cfgPath
// without modifying host-specific settings in config.json.
func MergeProfilesFile(nodeName, cfgPath string, incoming map[string]config.ProfileConfig, dryRun bool) (ProfileMergeReport, error) {
	profileMergeMu.Lock()
	defer profileMergeMu.Unlock()

	if strings.TrimSpace(cfgPath) == "" {
		cfgPath = config.DefaultConfigPath()
	}
	profilesPath := config.ProfilesPath(cfgPath)
	report := ProfileMergeReport{
		NodeName: nodeName,
		Path:     profilesPath,
		DryRun:   dryRun,
	}

	existing, err := config.LoadProfiles(profilesPath)
	if err != nil {
		report.Error = err.Error()
		return report, err
	}
	// If profiles.json does not exist yet, seed from any legacy inline profiles in config.json
	// so existing local profiles are preserved during migration.
	if len(existing) == 0 {
		if cfg, loadErr := config.Load(cfgPath); loadErr == nil && len(cfg.Profiles) > 0 {
			existing = cfg.Profiles
		}
	}

	merged := make(map[string]config.ProfileConfig, len(existing)+len(incoming))
	for k, v := range existing {
		merged[k] = cloneProfileConfig(v)
	}

	for _, name := range slices.Sorted(maps.Keys(incoming)) {
		inc := cloneProfileConfig(incoming[name])
		prev, existed := merged[name]

		if len(inc.Env) > 0 {
			for k, v := range inc.Env {
				if v == RedactedPlaceholder {
					if existed && prev.Env != nil && prev.Env[k] != "" && prev.Env[k] != RedactedPlaceholder {
						inc.Env[k] = prev.Env[k]
					} else {
						report.RedactedKeys = append(report.RedactedKeys, name+".env."+k)
					}
				}
			}
		}

		switch {
		case !existed:
			merged[name] = inc
			report.Added = append(report.Added, name)
		case !profilesEqual(prev, inc):
			merged[name] = inc
			report.Updated = append(report.Updated, name)
		default:
			report.Unchanged = append(report.Unchanged, name)
		}
	}
	slices.Sort(report.RedactedKeys)

	if dryRun || (len(report.Added) == 0 && len(report.Updated) == 0) {
		return report, nil
	}
	if err := config.SaveProfiles(profilesPath, merged); err != nil {
		report.Error = err.Error()
		return report, err
	}
	return report, nil
}

func sanitizeProfileForExport(name string, p config.ProfileConfig, includeSecrets bool) (config.ProfileConfig, []string) {
	cp := cloneProfileConfig(p)
	var redacted []string
	if !includeSecrets && len(cp.Env) > 0 {
		cp.Env, redacted = redactKVMap(name+".env.", cp.Env)
	}
	return cp, redacted
}

func cloneProfileConfig(p config.ProfileConfig) config.ProfileConfig {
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

func profilesEqual(a, b config.ProfileConfig) bool {
	if a.DefaultHost != b.DefaultHost ||
		a.Context != b.Context ||
		a.WorkspaceDir != b.WorkspaceDir ||
		a.RouterMode != b.RouterMode ||
		a.RouterModel != b.RouterModel ||
		a.RouterEndpoint != b.RouterEndpoint {
		return false
	}
	if (a.ForwardDotEnv == nil) != (b.ForwardDotEnv == nil) {
		return false
	}
	if a.ForwardDotEnv != nil && *a.ForwardDotEnv != *b.ForwardDotEnv {
		return false
	}
	if !slices.Equal(a.AllowHosts, b.AllowHosts) ||
		!slices.Equal(a.DenyHosts, b.DenyHosts) ||
		!slices.Equal(a.AllowTags, b.AllowTags) ||
		!slices.Equal(a.ForwardEnv, b.ForwardEnv) ||
		!slices.Equal(a.Rules, b.Rules) {
		return false
	}
	return maps.Equal(a.Env, b.Env)
}
