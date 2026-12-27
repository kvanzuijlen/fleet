package router

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/fleet"
)

// RulesBackend applies zero-latency deterministic host routing rules.
type RulesBackend struct {
	custom []compiledRule
}

type compiledRule struct {
	rule config.RoutingRule
	re   *regexp.Regexp
}

// NewRulesBackend compiles user-configured routing rules.
func NewRulesBackend(rules []config.RoutingRule) *RulesBackend {
	rb := &RulesBackend{}
	for _, r := range rules {
		var re *regexp.Regexp
		if r.MatchRegex != "" {
			if compiled, err := regexp.Compile("(?i)" + r.MatchRegex); err == nil {
				re = compiled
			} else {
				fmt.Fprintf(os.Stderr, "[fleet] warning: ignoring invalid routing rule regex %q (%s): %v\n", r.MatchRegex, r.Name, err)
			}
		}
		rb.custom = append(rb.custom, compiledRule{rule: r, re: re})
	}
	return rb
}

func (r *RulesBackend) Name() string                   { return "rules" }
func (r *RulesBackend) Available(context.Context) bool { return true }

func matchExplicit(req Request) (Decision, bool) {
	target := strings.TrimSpace(req.PreferredHost)
	if target != "" && !strings.EqualFold(target, "auto") {
		if n, ok := findNode(req.Nodes, target); ok {
			return Decision{
				TargetNode: n.Name,
				Source:     "explicit",
				Confidence: 1.0,
				Reason:     fmt.Sprintf("explicitly requested host %q", n.Name),
				NeedsSync:  !n.Local,
				NeedsEnv:   !n.Local && len(req.ProjectFiles) > 0,
			}, true
		}
	}

	// Support "@host command..." shorthand in Task or Command.
	for _, text := range []string{req.Command, req.Task} {
		trimmed := strings.TrimSpace(text)
		if strings.HasPrefix(trimmed, "@") {
			fields := strings.Fields(trimmed)
			if len(fields) > 0 {
				name := strings.TrimPrefix(fields[0], "@")
				if n, ok := findNode(req.Nodes, name); ok {
					return Decision{
						TargetNode: n.Name,
						Source:     "explicit",
						Confidence: 1.0,
						Reason:     fmt.Sprintf("matched @%s host prefix", n.Name),
						NeedsSync:  !n.Local,
						NeedsEnv:   !n.Local && len(req.ProjectFiles) > 0,
					}, true
				}
			}
		}
	}
	return Decision{}, false
}

var (
	macCommandRe       = regexp.MustCompile(`(?i)\b(xcodebuild|xcrun|simctl|osascript|codesign|swiftui|instruments|pod\s+install|brew\s+install|mlx_lm|coreml)\b`)
	linuxCommandRe     = regexp.MustCompile(`(?i)\b(systemctl|journalctl|apt-get|apt\s+install|dpkg|dnf\s+|pacman\s+|bpftrace|perf\s+record|strace|ip\s+netns|iptables|nft\s+|systemd-)\b`)
	cudaCommandRe      = regexp.MustCompile(`(?i)\b(nvidia-smi|nvcc|cuda|vllm|tensorrt|tritonserver|--gpus\b|torch\.cuda)\b`)
	dockerRe           = regexp.MustCompile(`(?i)\b(docker|docker-compose|podman)\b`)
	appleBuildIntentRe = regexp.MustCompile(`(?i)\b(build|test|archive|run|ios|macos)\b`)
)

func (r *RulesBackend) Route(_ context.Context, req Request) (Decision, error) {
	combined := strings.TrimSpace(req.Command + " " + req.Task)

	for _, cr := range r.custom {
		matched := false
		if cr.re != nil && cr.re.MatchString(combined) {
			matched = true
		}
		if cr.rule.MatchFile != "" && containsFile(req.ProjectFiles, cr.rule.MatchFile) {
			matched = true
		}
		if !matched {
			continue
		}
		if n, ok := selectMatchingNode(req.Nodes, cr.rule.TargetHost, cr.rule.TargetOS, cr.rule.RequireTag); ok {
			ruleLabel := cr.rule.Name
			if ruleLabel == "" {
				ruleLabel = "custom rule"
			}
			return Decision{
				TargetNode: n.Name,
				Source:     "rules",
				Confidence: 1.0,
				Reason:     fmt.Sprintf("matched %s -> %s", ruleLabel, n.Name),
				NeedsSync:  !n.Local,
				NeedsEnv:   !n.Local && len(req.ProjectFiles) > 0,
			}, nil
		}
	}

	if cudaCommandRe.MatchString(combined) {
		for _, n := range req.Nodes {
			if n.Manifest.HasCUDA() {
				return Decision{
					TargetNode: n.Name,
					Source:     "rules",
					Confidence: 0.98,
					Reason:     fmt.Sprintf("CUDA/NVIDIA GPU workload routed to %s", n.Name),
					NeedsSync:  !n.Local,
					NeedsEnv:   !n.Local && len(req.ProjectFiles) > 0,
				}, nil
			}
		}
	}

	if macCommandRe.MatchString(combined) {
		if n, ok := selectMatchingNode(req.Nodes, "", "darwin", ""); ok {
			return Decision{
				TargetNode: n.Name,
				Source:     "rules",
				Confidence: 0.98,
				Reason:     fmt.Sprintf("macOS-specific command routed to darwin host %s", n.Name),
				NeedsSync:  !n.Local,
				NeedsEnv:   !n.Local && len(req.ProjectFiles) > 0,
			}, nil
		}
	}

	if linuxCommandRe.MatchString(combined) {
		if n, ok := selectMatchingNode(req.Nodes, "", "linux", ""); ok {
			return Decision{
				TargetNode: n.Name,
				Source:     "rules",
				Confidence: 0.98,
				Reason:     fmt.Sprintf("Linux-specific command routed to linux host %s", n.Name),
				NeedsSync:  !n.Local,
				NeedsEnv:   !n.Local && len(req.ProjectFiles) > 0,
			}, nil
		}
	}

	// Only fire deterministically when a single node has the requested container runtime;
	// if multiple hosts have it, defer to Stage 2 AI routing so Linux-native runtimes route properly.
	if dockerRe.MatchString(combined) {
		low := strings.ToLower(combined)
		for _, runtimeTool := range []string{"podman", "docker"} {
			if strings.Contains(low, runtimeTool) {
				if n, ok := selectUniqueNodeWithTool(req.Nodes, runtimeTool); ok {
					return Decision{
						TargetNode: n.Name,
						Source:     "rules",
						Confidence: 0.92,
						Reason:     fmt.Sprintf("%s command routed to sole host %s with %s", runtimeTool, n.Name, runtimeTool),
						NeedsSync:  !n.Local,
						NeedsEnv:   false,
					}, nil
				}
				break
			}
		}
	}

	if hasAppleProject(req.ProjectFiles) && appleBuildIntentRe.MatchString(combined) {
		if n, ok := selectMatchingNode(req.Nodes, "", "darwin", ""); ok {
			return Decision{
				TargetNode: n.Name,
				Source:     "rules",
				Confidence: 0.9,
				Reason:     fmt.Sprintf("Apple project workspace routed to darwin host %s", n.Name),
				NeedsSync:  !n.Local,
				NeedsEnv:   !n.Local,
			}, nil
		}
	}

	return Decision{}, nil
}

func selectUniqueNodeWithTool(nodes []fleet.Node, tool string) (fleet.Node, bool) {
	var matched []fleet.Node
	for _, n := range nodes {
		if n.Manifest.HasTool(tool) {
			matched = append(matched, n)
		}
	}
	if len(matched) == 1 {
		return matched[0], true
	}
	return fleet.Node{}, false
}

func selectMatchingNode(nodes []fleet.Node, targetHost, targetOS, requireTag string) (fleet.Node, bool) {
	// Prefer local node if it satisfies all constraints to minimize sync latency.
	for _, pass := range []bool{true, false} {
		for _, n := range nodes {
			if n.Local != pass {
				continue
			}
			if targetHost != "" && n.Name != targetHost {
				continue
			}
			if targetOS != "" && !strings.EqualFold(n.Manifest.OS, targetOS) {
				continue
			}
			if requireTag != "" && !n.Manifest.HasTag(requireTag) {
				continue
			}
			return n, true
		}
	}
	return fleet.Node{}, false
}

func containsFile(files []string, target string) bool {
	for _, f := range files {
		if f == target || strings.HasSuffix(f, target) {
			return true
		}
	}
	return false
}

func hasAppleProject(files []string) bool {
	for _, f := range files {
		if strings.HasSuffix(f, ".xcodeproj") || strings.HasSuffix(f, ".xcworkspace") || f == "Podfile" {
			return true
		}
	}
	return false
}
