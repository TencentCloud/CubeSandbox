package cubevs

import (
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"

	"github.com/cilium/ebpf"
	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs/globalegress"
)

// MaxGlobalPolicyEntries is the kernel map capacity for global_deny_out
// (kept in sync with MAX_GLOBAL_POLICY_ENTRIES in cubevs.h).
const MaxGlobalPolicyEntries = globalegress.MaxKernelEntries

// GlobalEgressPolicyOptions holds the desired node-wide global egress denylist
// entries.
type GlobalEgressPolicyOptions struct {
	// DenyOut accepts IPv4 CIDRs. Evaluated per-packet before sandbox-level
	// allow_out_v3 (including operator_allow_out and user allow_out).
	DenyOut []string
}

var globalPolicyMu sync.Mutex

// Compile-time guard: fail the build if the gitignored bpf2go outputs
// (*_bpfel.{go,o}) predate global egress policy (for example when `go build`
// runs without `make -C CubeNet/cubevs gen` after pulling). Without this,
// Cubelet compiles silently against stale BPF objects that never create or pin
// global_deny_out during Init.
func _() {
	var (
		localgw localgwMapSpecs
		mvmtap  mvmtapMapSpecs
		nodenic nodenicMapSpecs
	)
	_ = localgw.GlobalDenyOut
	_ = mvmtap.GlobalDenyOut
	_ = nodenic.GlobalDenyOut
}

// ParseGlobalDenyTarget parses and validates a single global_deny_out entry
// (strict IPv4 CIDR).
func ParseGlobalDenyTarget(raw string) (lpmKey, string, error) {
	parsed, err := globalegress.ParseDenyTarget(raw)
	if err != nil {
		return lpmKey{}, "", err
	}
	return lpmKey{
		Prefixlen: uint32(parsed.PrefixLen),
		IP:        ipToUint32(net.IP(parsed.IP[:])),
	}, parsed.Canonical, nil
}

// SyncGlobalEgressPolicy replaces the contents of the pinned global_deny_out
// BPF LPM map via minimal diffs.
func SyncGlobalEgressPolicy(opts GlobalEgressPolicyOptions) error {
	globalPolicyMu.Lock()
	defer globalPolicyMu.Unlock()

	denyDesired, err := compileGlobalEgressPolicy(opts)
	if err != nil {
		return err
	}

	denyMap, err := loadPinnedMap(MapNameGlobalDenyOut)
	if err != nil {
		return err
	}
	defer denyMap.Close()

	return syncGlobalDenyMap(denyMap, denyDesired)
}

func compileGlobalEgressPolicy(opts GlobalEgressPolicyOptions) (map[lpmKey]uint32, error) {
	denyDesired := make(map[lpmKey]uint32, len(opts.DenyOut))
	for _, raw := range opts.DenyOut {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		key, _, err := ParseGlobalDenyTarget(raw)
		if err != nil {
			return nil, err
		}
		denyDesired[key] = 1
	}
	if len(denyDesired) > MaxGlobalPolicyEntries {
		return nil, fmt.Errorf("global deny_out exceeds maximum entries: got %d, max %d", len(denyDesired), MaxGlobalPolicyEntries) //nolint:err113
	}
	return denyDesired, nil
}

func syncGlobalDenyMap(denyMap *ebpf.Map, denyDesired map[lpmKey]uint32) error {
	denyToAdd, denyToDel, err := diffGlobalLPMMap(denyMap, MapNameGlobalDenyOut, denyDesired)
	if err != nil {
		return err
	}
	if err := putGlobalLPMMap(denyMap, MapNameGlobalDenyOut, denyToAdd); err != nil {
		return err
	}
	return deleteGlobalLPMMap(denyMap, MapNameGlobalDenyOut, denyToDel)
}

func diffGlobalLPMMap(m *ebpf.Map, mapName string, desired map[lpmKey]uint32) (toAdd map[lpmKey]uint32, toDel []lpmKey, err error) {
	existing := make(map[lpmKey]struct{})
	var key lpmKey
	var val uint32
	iter := m.Iterate()
	for iter.Next(&key, &val) {
		existing[key] = struct{}{}
	}
	if err := iter.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate %s failed: %w", mapName, err)
	}
	toAdd = make(map[lpmKey]uint32)
	for k, v := range desired {
		if _, present := existing[k]; !present {
			toAdd[k] = v
		}
	}
	for k := range existing {
		if _, keep := desired[k]; !keep {
			toDel = append(toDel, k)
		}
	}
	return toAdd, toDel, nil
}

func putGlobalLPMMap(m *ebpf.Map, mapName string, entries map[lpmKey]uint32) error {
	for k, v := range entries {
		key, val := k, v
		if err := m.Put(&key, &val); err != nil {
			return fmt.Errorf("put into %s failed: %w", mapName, err)
		}
	}
	return nil
}

func deleteGlobalLPMMap(m *ebpf.Map, mapName string, keys []lpmKey) error {
	for _, k := range keys {
		key := k
		if err := m.Delete(&key); err != nil {
			return fmt.Errorf("delete from %s failed: %w", mapName, err)
		}
	}
	return nil
}

func dumpGlobalDenyMapEntries(m *ebpf.Map) ([]string, error) {
	out := make([]string, 0)
	var key lpmKey
	var val uint32
	iter := m.Iterate()
	for iter.Next(&key, &val) {
		out = append(out, dumpLPMCIDR(key))
	}
	if err := iter.Err(); err != nil {
		return nil, wrapIterErr(err, MapNameGlobalDenyOut)
	}
	sort.Strings(out)
	return out, nil
}
