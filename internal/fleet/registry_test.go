package fleet

import (
	"fmt"
	"sync"
	"testing"
)

func TestRegistryOrderingAndConcurrency(t *testing.T) {
	reg := NewRegistry()
	reg.Upsert(Node{Name: "z-offline", Online: false})
	reg.Upsert(Node{Name: "b-online", Online: true})
	reg.Upsert(Node{Name: "a-online", Online: true})
	reg.Upsert(Node{Name: "local-box", Local: true, Online: true})
	reg.Upsert(Node{Name: "a-offline", Online: false})

	got := reg.List()
	want := []string{"local-box", "a-online", "b-online", "a-offline", "z-offline"}
	if len(got) != len(want) {
		t.Fatalf("List len = %d, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].Name != w {
			t.Errorf("List[%d] = %q, want %q", i, got[i].Name, w)
		}
	}

	online := reg.OnlineNodes()
	if len(online) != 3 {
		t.Fatalf("OnlineNodes len = %d, want 3", len(online))
	}

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			name := fmt.Sprintf("peer-%d", id)
			reg.Upsert(Node{Name: name, Online: id%2 == 0})
			_, _ = reg.Get(name)
			_ = reg.List()
			_ = reg.OnlineNodes()
		}(i)
	}
	wg.Wait()
}

func TestCapabilityManifestHelpers(t *testing.T) {
	m := CapabilityManifest{
		Tools: []string{"go", "docker"},
		Tags:  []string{"linux", "work"},
	}
	if !m.HasTool("go") || m.HasTool("xcodebuild") {
		t.Errorf("unexpected HasTool result")
	}
	if !m.HasTag("work") || m.HasTag("gpu") {
		t.Errorf("unexpected HasTag result")
	}
	if m.HasCUDA() {
		t.Errorf("expected HasCUDA=false without GPU or nvidia-smi")
	}

	mTool := CapabilityManifest{Tools: []string{"nvidia-smi"}}
	if !mTool.HasCUDA() {
		t.Errorf("expected HasCUDA=true via nvidia-smi fallback")
	}

	mGPU := CapabilityManifest{GPUs: []GPUInfo{{Vendor: "nvidia", Runtime: "cuda"}}}
	if !mGPU.HasCUDA() {
		t.Errorf("expected HasCUDA=true via NVIDIA GPU")
	}
}
