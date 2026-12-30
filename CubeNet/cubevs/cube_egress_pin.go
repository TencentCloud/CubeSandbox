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

func cubeEgressPinError(err error) error {
	return fmt.Errorf("export ingress_sessions pin for CubeEgress: %w", err)
}

// pinIngressSessionsForCubeEgress creates /sys/fs/bpf/cube-egress and pins
// the live ingress_sessions map there. Map.Pin on an already pinned map
// would rename the original path, so the second pin uses a cloned handle.
func pinIngressSessionsForCubeEgress() error {
	if err := os.MkdirAll(cubeEgressPinDir(), 0o700); err != nil {
		return cubeEgressPinError(fmt.Errorf("create bpffs dir: %w", err))
	}

	primary, err := loadPinnedMap(MapNameIngressSessions)
	if err != nil {
		return cubeEgressPinError(fmt.Errorf("load primary pin: %w", err))
	}
	defer primary.Close()

	primaryID, err := mapID(primary)
	if err != nil {
		return cubeEgressPinError(fmt.Errorf("read primary map id: %w", err))
	}

	dst := cubeEgressIngressPinPath()
	existing, err := ebpf.LoadPinnedMap(dst, nil)
	if err == nil {
		defer existing.Close()
		existingID, idErr := mapID(existing)
		if idErr != nil {
			return cubeEgressPinError(fmt.Errorf("read export map id: %w", idErr))
		}
		if existingID == primaryID {
			return nil
		}
		if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
			return cubeEgressPinError(fmt.Errorf("replace stale export pin: %w", err))
		}
	} else if !isPinnedObjectNotExist(err) {
		return cubeEgressPinError(fmt.Errorf("load export pin: %w", err))
	}

	clone, err := primary.Clone()
	if err != nil {
		return cubeEgressPinError(fmt.Errorf("clone map: %w", err))
	}
	defer clone.Close()

	if err := clone.Pin(dst); err != nil {
		return cubeEgressPinError(fmt.Errorf("pin export path: %w", err))
	}
	return nil
}
