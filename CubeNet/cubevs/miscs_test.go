package cubevs

import (
	"testing"

	"github.com/cilium/ebpf"
)

func TestSandboxMetricsMapUsesNoPreallocation(t *testing.T) {
	const bpfFNoPrealloc = 1

	for name, loader := range map[string]func() (*ebpf.CollectionSpec, error){
		"localgw": loadLocalgw,
		"mvmtap":  loadMvmtap,
		"nodenic": loadNodenic,
	} {
		t.Run(name, func(t *testing.T) {
			spec, err := loader()
			if err != nil {
				t.Fatalf("load collection spec: %v", err)
			}

			metrics := spec.Maps[MapNameSandboxMetrics]
			if metrics == nil {
				t.Fatalf("%s map missing", MapNameSandboxMetrics)
			}
			if metrics.Type != ebpf.Hash {
				t.Fatalf("type=%s, want %s", metrics.Type, ebpf.Hash)
			}
			if metrics.Flags&bpfFNoPrealloc == 0 {
				t.Fatalf("flags=%#x, want BPF_F_NO_PREALLOC", metrics.Flags)
			}
		})
	}
}

func TestPersistentPolicyGenerationExists(t *testing.T) {
	mountBpffs(t)

	exists, err := persistentPolicyGenerationExists()
	if err != nil {
		t.Fatalf("fresh persistentPolicyGenerationExists: %v", err)
	}
	if exists {
		t.Fatal("fresh mount reported generation exists")
	}

	m := newAllowOutV3OuterMap(t)
	if err := m.Pin(pinPath(MapNameAllowOutV3)); err != nil {
		t.Fatalf("pin %s: %v", MapNameAllowOutV3, err)
	}

	exists, err = persistentPolicyGenerationExists()
	if err != nil {
		t.Fatalf("pinned persistentPolicyGenerationExists: %v", err)
	}
	if !exists {
		t.Fatal("pinned allow_out_v3 reported generation missing")
	}
}
