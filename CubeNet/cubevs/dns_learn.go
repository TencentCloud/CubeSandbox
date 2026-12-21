package cubevs

import (
	"fmt"

	"github.com/cilium/ebpf"
)

// Compile-time guard: fail the build if the gitignored bpf2go outputs
// (*_bpfel.{go,o}) predate dns_learn_ipchk (for example when `go build` runs
// without `make -C CubeNet/cubevs gen` after pulling). Without this, Cubelet
// compiles silently against stale BPF objects that never create or pin
// dns_learn_ipchk during Init.
func _() {
	var (
		localgw localgwMapSpecs
		mvmtap  mvmtapMapSpecs
		nodenic nodenicMapSpecs
	)
	_ = localgw.DnsLearnIpchk
	_ = mvmtap.DnsLearnIpchk
	_ = nodenic.DnsLearnIpchk
}

// SyncDNSLearnServerIPCheck writes the node-level DNS learn server-IP check
// into the pinned dns_learn_ipchk ARRAY map. Query-path eBPF reads this on
// every packet, so existing and new sandboxes pick up the change immediately.
func SyncDNSLearnServerIPCheck(enabled bool) error {
	m, err := loadPinnedMap(MapNameDNSLearnIPChk)
	if err != nil {
		return err
	}
	defer m.Close()

	key := uint32(0)
	var val uint8
	if enabled {
		val = 1
	}
	if err := m.Update(&key, &val, ebpf.UpdateAny); err != nil {
		return fmt.Errorf("update %s failed: %w", MapNameDNSLearnIPChk, err)
	}
	return nil
}

func dumpDNSLearnIPChk() (any, error) {
	m, err := loadPinnedMap(MapNameDNSLearnIPChk)
	if err != nil {
		return nil, err
	}
	defer m.Close()

	key := uint32(0)
	var val uint8
	if err := m.Lookup(&key, &val); err != nil {
		return nil, fmt.Errorf("lookup %s failed: %w", MapNameDNSLearnIPChk, err)
	}
	return map[string]any{
		"dns_learn_server_ip_check_enabled": val != 0,
	}, nil
}
