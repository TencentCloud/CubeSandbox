package cubevs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/cilium/ebpf"
)

// CubeEgress mounts only this bpffs subdirectory. CubeVS still pins
// ingress_sessions at the bpffs root for Cubelet and dump tools, and
// publishes a second pin of the same map here.
const cubeEgressPinSubdir = "cube-egress"

func cubeEgressPinDir() string {
	return filepath.Join(bpfFSPath, cubeEgressPinSubdir)
}

func cubeEgressIngressPinPath() string {
	return filepath.Join(cubeEgressPinDir(), MapNameIngressSessions)
}

func mapID(m *ebpf.Map) (ebpf.MapID, error) {
	info, err := m.Info()
	if err != nil {
		return 0, err
	}
	id, ok := info.ID()
	if !ok {
		return 0, fmt.Errorf("map id unavailable")
	}
	return id, nil
}

// pinIngressSessionsForCubeEgress creates /sys/fs/bpf/cube-egress and pins
// the live ingress_sessions map there. Map.Pin on an already pinned map
// would rename the original path, so the second pin uses a cloned handle.
func pinIngressSessionsForCubeEgress() error {
	if err := os.MkdirAll(cubeEgressPinDir(), 0o700); err != nil {
		return fmt.Errorf("create cube-egress bpffs dir failed: %w", err)
	}

	primary, err := loadPinnedMap(MapNameIngressSessions)
	if err != nil {
		return err
	}
	defer primary.Close()

	primaryID, err := mapID(primary)
	if err != nil {
		return fmt.Errorf("read ingress_sessions map id failed: %w", err)
	}

	dst := cubeEgressIngressPinPath()
	existing, err := ebpf.LoadPinnedMap(dst, nil)
	if err == nil {
		defer existing.Close()
		existingID, idErr := mapID(existing)
		if idErr != nil {
			return fmt.Errorf("read cube-egress ingress_sessions map id failed: %w", idErr)
		}
		if existingID == primaryID {
			return nil
		}
		if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("replace stale cube-egress ingress_sessions pin failed: %w", err)
		}
	} else if !isPinnedObjectNotExist(err) {
		return fmt.Errorf("load cube-egress ingress_sessions pin failed: %w", err)
	}

	clone, err := primary.Clone()
	if err != nil {
		return fmt.Errorf("clone ingress_sessions failed: %w", err)
	}
	defer clone.Close()

	if err := clone.Pin(dst); err != nil {
		return fmt.Errorf("pin ingress_sessions for cube-egress failed: %w", err)
	}
	return nil
}
