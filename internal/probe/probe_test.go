package probe

import (
	"context"
	"runtime"
	"testing"
)

func TestLocalProbe(t *testing.T) {
	m := Local(context.Background(), "test-node", []string{"dev"}, "/tmp/work")
	if m.Name != "test-node" {
		t.Errorf("Name = %q, want test-node", m.Name)
	}
	if m.OS != runtime.GOOS {
		t.Errorf("OS = %q, want %q", m.OS, runtime.GOOS)
	}
	if m.Arch != runtime.GOARCH {
		t.Errorf("Arch = %q, want %q", m.Arch, runtime.GOARCH)
	}
	if m.CPUCores <= 0 {
		t.Errorf("CPUCores = %d, want > 0", m.CPUCores)
	}
	if !m.HasTool("go") {
		t.Errorf("expected 'go' to be detected in Tools: %v", m.Tools)
	}
	if !m.HasTag("dev") {
		t.Errorf("expected 'dev' tag")
	}
}

func TestDetectManagedRuntime(t *testing.T) {
	noFiles := func(string) bool { return false }
	noEnv := func(string) string { return "" }

	if got := detectManagedRuntime(noEnv, noFiles); got != "" {
		t.Fatalf("bare metal = %q, want empty", got)
	}
	if got := detectManagedRuntime(func(k string) string {
		if k == "SUPERVISOR_TOKEN" {
			return "tok"
		}
		return ""
	}, noFiles); got != "home-assistant" {
		t.Fatalf("home-assistant = %q", got)
	}
	if got := detectManagedRuntime(func(k string) string {
		if k == "KUBERNETES_SERVICE_HOST" {
			return "10.0.0.1"
		}
		return ""
	}, noFiles); got != "kubernetes" {
		t.Fatalf("kubernetes = %q", got)
	}
	if got := detectManagedRuntime(noEnv, func(p string) bool { return p == "/.dockerenv" }); got != "docker" {
		t.Fatalf("docker = %q", got)
	}
	if got := detectManagedRuntime(noEnv, func(p string) bool { return p == "/run/.containerenv" }); got != "podman" {
		t.Fatalf("podman = %q", got)
	}
	if got := detectManagedRuntime(func(k string) string {
		if k == "FLEET_DISABLE_SELF_UPGRADE" {
			return "true"
		}
		return ""
	}, noFiles); got != "managed" {
		t.Fatalf("managed opt-out = %q", got)
	}
}

func TestParseLoadFields(t *testing.T) {
	l1, l5, l15 := parseLoadFields("0.49 0.42 0.38 1/312 12345\n")
	if l1 != 0.49 || l5 != 0.42 || l15 != 0.38 {
		t.Fatalf("linux load = (%v, %v, %v), want (0.49, 0.42, 0.38)", l1, l5, l15)
	}
	l1, l5, l15 = parseLoadFields("{ 3.53 3.12 2.98 }\n")
	if l1 != 3.53 || l5 != 3.12 || l15 != 2.98 {
		t.Fatalf("darwin load = (%v, %v, %v), want (3.53, 3.12, 2.98)", l1, l5, l15)
	}
}
