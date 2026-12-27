package main

import (
	"bufio"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/spf13/cobra"
)

// completeHosts returns dynamic tab-completion candidates from the fleet config file
// (reading from disk fast, with zero network probing).
func completeHosts(cfgPath *string, includeAuto, includeAll, includeLocal bool) func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		var out []string
		if includeAuto {
			out = append(out, "auto\tLet fleet router choose the best host")
		}
		if includeAll {
			out = append(out, "all\tAll online remote peers")
		}

		cfg, err := loadCompletionConfig(cfgPath)
		if err != nil {
			return out, cobra.ShellCompDirectiveNoFileComp
		}
		if includeLocal && cfg.NodeName != "" {
			desc := "local host"
			if len(cfg.Tags) > 0 {
				desc += " (tags: " + strings.Join(cfg.Tags, ",") + ")"
			}
			out = append(out, cfg.NodeName+"\t"+desc)
		}

		// Track already-used positional args (useful for `fleet upgrade <peer1> <peer2>`).
		used := make(map[string]bool, len(args))
		for _, a := range args {
			used[a] = true
		}

		for _, p := range cfg.Peers {
			if p.Name == "" || used[p.Name] {
				continue
			}
			var parts []string
			if p.OSHint != "" {
				parts = append(parts, p.OSHint)
			}
			if p.Transport != "" {
				parts = append(parts, p.Transport)
			}
			if len(p.Tags) > 0 {
				parts = append(parts, "tags: "+strings.Join(p.Tags, ","))
			}
			desc := "remote peer"
			if len(parts) > 0 {
				desc = strings.Join(parts, ", ")
			}
			out = append(out, p.Name+"\t"+desc)
		}
		return out, cobra.ShellCompDirectiveNoFileComp
	}
}

// completeProfiles returns dynamic tab-completion candidates for named profiles in config.json.
func completeProfiles(cfgPath *string) func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		cfg, err := loadCompletionConfig(cfgPath)
		if err != nil || len(cfg.Profiles) == 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		names := slices.Sorted(maps.Keys(cfg.Profiles))

		out := make([]string, 0, len(names))
		for _, name := range names {
			prf := cfg.Profiles[name]
			var parts []string
			if len(prf.AllowHosts) > 0 {
				parts = append(parts, "hosts: "+strings.Join(prf.AllowHosts, ","))
			}
			if len(prf.AllowTags) > 0 {
				parts = append(parts, "tags: "+strings.Join(prf.AllowTags, ","))
			}
			if prf.DefaultHost != "" {
				parts = append(parts, "default: "+prf.DefaultHost)
			}
			if prf.Context != "" {
				ctxSummary := prf.Context
				if len(ctxSummary) > 40 {
					ctxSummary = ctxSummary[:37] + "..."
				}
				parts = append(parts, ctxSummary)
			}
			desc := "profile"
			if len(parts) > 0 {
				desc = strings.Join(parts, "; ")
			}
			out = append(out, name+"\t"+desc)
		}
		return out, cobra.ShellCompDirectiveNoFileComp
	}
}

// completeHostCSV completes comma-separated host lists for flags like --allow-hosts / --deny-hosts.
func completeHostCSV(cfgPath *string) func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		cfg, err := loadCompletionConfig(cfgPath)
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		var names []string
		for _, p := range cfg.Peers {
			if p.Name != "" {
				names = append(names, p.Name)
			}
		}
		return completeCSVValues(names, toComplete), cobra.ShellCompDirectiveNoSpace | cobra.ShellCompDirectiveNoFileComp
	}
}

// completeTagCSV completes comma-separated tag lists from all tags configured across local + peers.
func completeTagCSV(cfgPath *string) func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		cfg, err := loadCompletionConfig(cfgPath)
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		seen := make(map[string]bool)
		var tags []string
		add := func(list []string) {
			for _, t := range list {
				if t != "" && !seen[t] {
					seen[t] = true
					tags = append(tags, t)
				}
			}
		}
		add(cfg.Tags)
		for _, p := range cfg.Peers {
			add(p.Tags)
		}
		slices.Sort(tags)
		return completeCSVValues(tags, toComplete), cobra.ShellCompDirectiveNoSpace | cobra.ShellCompDirectiveNoFileComp
	}
}

// completeStaticCSV completes comma-separated values from a fixed list (e.g. clients or transcript sources).
func completeStaticCSV(values []string) func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return completeCSVValues(values, toComplete), cobra.ShellCompDirectiveNoSpace | cobra.ShellCompDirectiveNoFileComp
	}
}

func completeCSVValues(candidates []string, toComplete string) []string {
	prefix := ""
	used := make(map[string]bool)
	if idx := strings.LastIndex(toComplete, ","); idx >= 0 {
		prefix = toComplete[:idx+1]
		for _, part := range strings.Split(toComplete[:idx], ",") {
			if p := strings.TrimSpace(part); p != "" {
				used[p] = true
			}
		}
	}
	var out []string
	for _, c := range candidates {
		if used[c] {
			continue
		}
		out = append(out, prefix+c)
	}
	return out
}

// completeSSHHosts parses non-wildcard `Host` aliases from ~/.ssh/config for `fleet bootstrap <TAB>`.
func completeSSHHosts(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	f, err := os.Open(filepath.Join(home, ".ssh", "config"))
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	defer func() { _ = f.Close() }()

	seen := make(map[string]bool)
	var hosts []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.EqualFold(fields[0], "Host") {
			continue
		}
		for _, alias := range fields[1:] {
			if strings.ContainsAny(alias, "*?!") || seen[alias] {
				continue
			}
			seen[alias] = true
			hosts = append(hosts, fmt.Sprintf("%s\tSSH host from ~/.ssh/config", alias))
		}
	}
	slices.Sort(hosts)
	return hosts, cobra.ShellCompDirectiveNoFileComp
}

func loadCompletionConfig(cfgPath *string) (*config.Config, error) {
	p := config.DefaultConfigPath()
	if cfgPath != nil && strings.TrimSpace(*cfgPath) != "" {
		p = *cfgPath
	}
	return config.Load(p)
}
