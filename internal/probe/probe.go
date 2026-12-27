package probe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kvanzuijlen/fleet/internal/fleet"
	fleetsync "github.com/kvanzuijlen/fleet/internal/sync"
	"github.com/kvanzuijlen/fleet/internal/version"
)

// CandidateTools is the list of developer & OS-distinctive binaries probed on each host.
var CandidateTools = []string{
	// Apple / macOS
	"xcodebuild", "xcrun", "swift", "brew", "osascript", "pod",
	// Linux / systems
	"systemctl", "apt", "dnf", "pacman", "bpftrace",
	// Containers & VMs
	"docker", "podman", "orb", "lima", "kubectl",
	// Environment & toolchain managers
	"mise", "nix", "devbox", "uv", "pip", "python3",
	"node", "npm", "pnpm", "bun", "yarn",
	"go", "cargo", "rustc", "make", "cmake", "bazel",
	// Accelerators / AI
	"nvidia-smi", "nvcc", "rocm-smi", "ollama", "mlx_lm.generate",
	// Sync / Networking
	"git", "ssh", "rsync", "mutagen", "tailscale",
}

// Local probes the current machine and returns its CapabilityManifest.
func Local(ctx context.Context, nodeName string, tags []string, workRoot string) fleet.CapabilityManifest {
	hostname, _ := os.Hostname()
	if nodeName == "" {
		nodeName = strings.TrimSuffix(hostname, ".local")
		if nodeName == "" {
			nodeName = "local"
		}
	}

	idHash := sha256.Sum256([]byte(nodeName + ":" + hostname + ":" + runtime.GOOS + ":" + runtime.GOARCH))
	memMB := probeMemoryMB(ctx)
	load1, load5, load15 := probeLoad(ctx)
	managedRT := DetectManagedRuntime()
	role := "worker"
	if managedRT == "home-assistant" {
		role = "hub"
	}
	manifest := fleet.CapabilityManifest{
		ID:             hex.EncodeToString(idHash[:8]),
		Name:           nodeName,
		Hostname:       hostname,
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
		CPUCores:       runtime.NumCPU(),
		MemoryMB:       memMB,
		GPUs:           probeGPUs(ctx, memMB),
		Tools:          probeTools(),
		Tags:           append([]string(nil), tags...),
		Load1m:         load1,
		Load5m:         load5,
		Load15m:        load15,
		WorkRoot:       workRoot,
		Version:        version.Version,
		Commit:         version.Commit,
		BuildDate:      version.Date,
		BinarySHA256:   selfBinaryHash(),
		ManagedRuntime: managedRT,
		Role:           role,
		ProbedAt:       time.Now().UTC(),
	}
	return manifest
}

// DetectManagedRuntime reports whether fleet is running inside an externally managed container
// or add-on runtime (home-assistant, kubernetes, docker, podman, or FLEET_DISABLE_SELF_UPGRADE)
// where in-place binary replacement via `fleet upgrade` should be skipped.
func DetectManagedRuntime() string {
	return detectManagedRuntime(os.Getenv, func(p string) bool {
		_, err := os.Stat(p)
		return err == nil
	})
}

func detectManagedRuntime(getenv func(string) string, fileExists func(string) bool) string {
	if strings.TrimSpace(getenv("SUPERVISOR_TOKEN")) != "" || strings.TrimSpace(getenv("HASSIO_TOKEN")) != "" {
		return "home-assistant"
	}
	if fileExists("/.dockerenv") && fileExists("/data/options.json") {
		return "home-assistant"
	}
	if strings.TrimSpace(getenv("KUBERNETES_SERVICE_HOST")) != "" {
		return "kubernetes"
	}
	if fileExists("/.dockerenv") {
		return "docker"
	}
	if fileExists("/run/.containerenv") {
		return "podman"
	}
	switch strings.ToLower(strings.TrimSpace(getenv("FLEET_DISABLE_SELF_UPGRADE"))) {
	case "1", "true", "yes":
		return "managed"
	}
	return ""
}

var selfBinaryHash = sync.OnceValue(func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	sum, err := fleetsync.HashFile(exe)
	if err != nil || len(sum) < 12 {
		return ""
	}
	return sum[:12]
})

func probeTools() []string {
	var found []string
	for _, tool := range CandidateTools {
		if _, err := exec.LookPath(tool); err == nil {
			found = append(found, tool)
		}
	}
	return found
}

func probeMemoryMB(ctx context.Context) int64 {
	switch runtime.GOOS {
	case "darwin":
		out, err := runShort(ctx, "sysctl", "-n", "hw.memsize")
		if err == nil {
			if b, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64); err == nil {
				return b / (1024 * 1024)
			}
		}
	case "linux":
		data, err := os.ReadFile("/proc/meminfo")
		if err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				if strings.HasPrefix(line, "MemTotal:") {
					fields := strings.Fields(line)
					if len(fields) >= 2 {
						if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
							return kb / 1024
						}
					}
				}
			}
		}
	}
	return 0
}

func probeLoad(ctx context.Context) (load1, load5, load15 float64) {
	switch runtime.GOOS {
	case "linux":
		if data, err := os.ReadFile("/proc/loadavg"); err == nil {
			return parseLoadFields(string(data))
		}
	case "darwin":
		if out, err := runShort(ctx, "sysctl", "-n", "vm.loadavg"); err == nil {
			return parseLoadFields(out)
		}
	}
	return 0, 0, 0
}

func parseLoadFields(raw string) (load1, load5, load15 float64) {
	cleaned := strings.Trim(strings.TrimSpace(raw), "{}")
	fields := strings.Fields(cleaned)
	if len(fields) >= 1 {
		if v, err := strconv.ParseFloat(fields[0], 64); err == nil {
			load1 = v
		}
	}
	if len(fields) >= 2 {
		if v, err := strconv.ParseFloat(fields[1], 64); err == nil {
			load5 = v
		}
	}
	if len(fields) >= 3 {
		if v, err := strconv.ParseFloat(fields[2], 64); err == nil {
			load15 = v
		}
	}
	return load1, load5, load15
}

func probeGPUs(ctx context.Context, memMB int64) []fleet.GPUInfo {
	var gpus []fleet.GPUInfo

	if _, err := exec.LookPath("nvidia-smi"); err == nil {
		out, err := runShort(ctx, "nvidia-smi", "--query-gpu=name,memory.total", "--format=csv,noheader,nounits")
		if err == nil {
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				if strings.TrimSpace(line) == "" {
					continue
				}
				parts := strings.Split(line, ",")
				model := strings.TrimSpace(parts[0])
				var vram int64
				if len(parts) > 1 {
					vram, _ = strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
				}
				gpus = append(gpus, fleet.GPUInfo{
					Vendor:  "nvidia",
					Model:   model,
					VRAMMB:  vram,
					Runtime: "cuda",
				})
			}
		}
	}

	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" && len(gpus) == 0 {
		brand, _ := runShort(ctx, "sysctl", "-n", "machdep.cpu.brand_string")
		model := strings.TrimSpace(brand)
		if model == "" {
			model = "Apple Silicon GPU"
		}
		gpus = append(gpus, fleet.GPUInfo{
			Vendor:  "apple",
			Model:   model,
			VRAMMB:  memMB,
			Runtime: "metal",
		})
	}

	return gpus
}

func runShort(ctx context.Context, name string, args ...string) (string, error) {
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, name, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	return out.String(), err
}
