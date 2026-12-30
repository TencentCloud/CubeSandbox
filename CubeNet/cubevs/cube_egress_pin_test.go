package cubevs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cilium/ebpf"
)

func pinTestMap(t *testing.T, path string) *ebpf.Map {
	t.Helper()
	m, err := ebpf.NewMap(&ebpf.MapSpec{
		Type:       ebpf.Hash,
		KeySize:    4,
		ValueSize:  4,
		MaxEntries: 1,
	})
	if err != nil {
		t.Fatalf("create map: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if err := m.Pin(path); err != nil {
		t.Fatalf("pin %s: %v", path, err)
	}
	return m
}

func TestPinIngressSessionsForCubeEgressKeepsPrimaryPin(t *testing.T) {
	dir := mountBpffs(t)
	primary := pinTestMap(t, pinPath(MapNameIngressSessions))
	primaryID, err := mapID(primary)
	if err != nil {
		t.Fatalf("primary id: %v", err)
	}

	if err := pinIngressSessionsForCubeEgress(); err != nil {
		t.Fatalf("pinIngressSessionsForCubeEgress: %v", err)
	}

	if _, err := os.Stat(pinPath(MapNameIngressSessions)); err != nil {
		t.Fatalf("primary pin missing after second pin: %v", err)
	}
	exported, err := ebpf.LoadPinnedMap(cubeEgressIngressPinPath(), nil)
	if err != nil {
		t.Fatalf("load cube-egress pin: %v", err)
	}
	defer exported.Close()
	exportedID, err := mapID(exported)
	if err != nil {
		t.Fatalf("exported id: %v", err)
	}
	if exportedID != primaryID {
		t.Fatalf("exported map id=%d, want %d", exportedID, primaryID)
	}

	if err := pinIngressSessionsForCubeEgress(); err != nil {
		t.Fatalf("idempotent pin: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, cubeEgressPinSubdir, MapNameIngressSessions)); err != nil {
		t.Fatalf("cube-egress pin missing after second call: %v", err)
	}
}

func TestPinIngressSessionsForCubeEgressReplacesStalePin(t *testing.T) {
	mountBpffs(t)
	if err := os.MkdirAll(cubeEgressPinDir(), 0o700); err != nil {
		t.Fatalf("mkdir cube-egress pin dir: %v", err)
	}
	old := pinTestMap(t, cubeEgressIngressPinPath())
	oldID, err := mapID(old)
	if err != nil {
		t.Fatalf("old id: %v", err)
	}

	primary := pinTestMap(t, pinPath(MapNameIngressSessions))
	primaryID, err := mapID(primary)
	if err != nil {
		t.Fatalf("primary id: %v", err)
	}
	if primaryID == oldID {
		t.Fatal("test maps unexpectedly share an id")
	}

	if err := pinIngressSessionsForCubeEgress(); err != nil {
		t.Fatalf("pinIngressSessionsForCubeEgress: %v", err)
	}
	exported, err := ebpf.LoadPinnedMap(cubeEgressIngressPinPath(), nil)
	if err != nil {
		t.Fatalf("load replaced pin: %v", err)
	}
	defer exported.Close()
	exportedID, err := mapID(exported)
	if err != nil {
		t.Fatalf("exported id: %v", err)
	}
	if exportedID != primaryID {
		t.Fatalf("exported map id=%d, want primary %d", exportedID, primaryID)
	}
}

func TestPinIngressSessionsForCubeEgressMissingPrimaryMentionsCubeEgress(t *testing.T) {
	mountBpffs(t)
	err := pinIngressSessionsForCubeEgress()
	if err == nil {
		t.Fatal("expected error when primary ingress_sessions pin is missing")
	}
	if got := err.Error(); !containsAll(got, "CubeEgress", "ingress_sessions") {
		t.Fatalf("error %q should attribute the failure to the CubeEgress export pin", got)
	}
}

func containsAll(s string, parts ...string) bool {
	for _, part := range parts {
		if !strings.Contains(s, part) {
			return false
		}
	}
	return true
}
