package cubevs

import (
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/cilium/ebpf"
	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs/globalegress"
)

// MaxGlobalPolicyEntries is the kernel map capacity for global_egress
// (kept in sync with MAX_GLOBAL_POLICY_ENTRIES in cubevs.h).
const MaxGlobalPolicyEntries = globalegress.MaxKernelEntries

// Match GLOBAL_EGRESS_ACTION_* in cubevs.h.
const (
	globalEgressDeny uint32 = 1
	globalEgressSkip uint32 = 2
)

// GlobalEgressPolicyOptions contains only trusted node configuration.
type GlobalEgressPolicyOptions struct {
	DenyOut []string // IPv4 CIDRs
	SkipOut []string // CIDRs or host/port/protocol exceptions; sandbox policy still applies
}

var globalPolicyMu sync.Mutex

// Compile-time guard: fail the build if the gitignored bpf2go outputs
// (*_bpfel.{go,o}) predate global egress policy (for example when `go build`
// runs without `make -C CubeNet/cubevs gen` after pulling). Without this,
// Cubelet compiles silently against stale BPF objects that never create or pin
// global_egress during Init.
func _() {
	var (
		localgw localgwMapSpecs
		mvmtap  mvmtapMapSpecs
		nodenic nodenicMapSpecs
	)
	_ = localgw.GlobalEgress
	_ = mvmtap.GlobalEgress
	_ = nodenic.GlobalEgress
}

// UnpinLegacyGlobalDenyOut retires the old CIDR-only map after TAP migration.
func UnpinLegacyGlobalDenyOut() error {
	err := os.Remove(pinPath(MapNameGlobalDenyOut))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// ParseGlobalDenyTarget parses a strict IPv4 CIDR.
func ParseGlobalDenyTarget(raw string) (lpmKeyV3, string, error) {
	parsed, err := globalegress.ParseDenyTarget(raw)
	if err != nil {
		return lpmKeyV3{}, "", err
	}
	return lpmKeyV3{
		Prefixlen: uint32(parsed.PrefixLen),
		IP:        ipToUint32(net.IP(parsed.IP[:])),
	}, parsed.Canonical, nil
}

// SyncGlobalEgressPolicy reconciles the pinned global_egress LPM trie.
func SyncGlobalEgressPolicy(opts GlobalEgressPolicyOptions) error {
	globalPolicyMu.Lock()
	defer globalPolicyMu.Unlock()

	desired, err := compileGlobalEgressPolicy(opts)
	if err != nil {
		return err
	}

	m, err := loadPinnedMap(MapNameGlobalEgress)
	if err != nil {
		return err
	}
	defer m.Close()

	return syncGlobalEgressMap(m, desired)
}

func compileGlobalEgressPolicy(opts GlobalEgressPolicyOptions) (map[lpmKeyV3]uint32, error) {
	desired := make(map[lpmKeyV3]uint32, len(opts.DenyOut)+len(opts.SkipOut))
	for _, raw := range opts.SkipOut {
		target, err := globalegress.ParseAllowTarget(raw)
		if err != nil {
			return nil, fmt.Errorf("global skip target %q: %w", raw, err)
		}
		key := lpmKeyV3{Prefixlen: uint32(target.PrefixLen), IP: ipToUint32(target.IP[:])}
		if target.PortScoped {
			key.Prefixlen = l3PortRowPrefixlen
			key.Port = htonsPort(target.Port)
			key.Proto = uint8(target.Proto)
		}
		desired[key] = globalEgressSkip
	}
	// DENY wins only on identical normalized keys. The trie resolves all
	// other overlaps by longest prefix, including /56 over a host /32.
	for _, raw := range opts.DenyOut {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		key, _, err := ParseGlobalDenyTarget(raw)
		if err != nil {
			return nil, err
		}
		desired[key] = globalEgressDeny
	}
	if len(desired) > MaxGlobalPolicyEntries {
		return nil, fmt.Errorf("global_egress exceeds maximum entries: got %d, max %d", len(desired), MaxGlobalPolicyEntries) //nolint:err113
	}
	return desired, nil
}

func syncGlobalEgressMap(m *ebpf.Map, desired map[lpmKeyV3]uint32) error {
	existing := make(map[lpmKeyV3]uint32)
	var key lpmKeyV3
	var val uint32
	iter := m.Iterate()
	for iter.Next(&key, &val) {
		existing[key] = val
	}
	if err := iter.Err(); err != nil {
		return fmt.Errorf("iterate %s failed: %w", MapNameGlobalEgress, err)
	}
	puts, deletes := diffGlobalEgress(existing, desired)
	for _, k := range puts {
		if err := m.Put(k, desired[k]); err != nil {
			return fmt.Errorf("put into %s failed: %w", MapNameGlobalEgress, err)
		}
	}
	for _, k := range deletes {
		if err := m.Delete(k); err != nil {
			return fmt.Errorf("delete from %s failed: %w", MapNameGlobalEgress, err)
		}
	}
	return nil
}

// Install the most specific new match first and retire the most specific
// old match last. This keeps a nested fallback from becoming temporarily
// visible during a non-atomic update. Changed actions are replaced in place.
func diffGlobalEgress(existing, desired map[lpmKeyV3]uint32) (puts, deletes []lpmKeyV3) {
	for k, v := range desired {
		if old, ok := existing[k]; !ok || old != v {
			puts = append(puts, k)
		}
	}
	for k := range existing {
		if _, keep := desired[k]; !keep {
			deletes = append(deletes, k)
		}
	}
	sort.Slice(puts, func(i, j int) bool { return puts[i].Prefixlen > puts[j].Prefixlen })
	sort.Slice(deletes, func(i, j int) bool { return deletes[i].Prefixlen < deletes[j].Prefixlen })
	return puts, deletes
}
