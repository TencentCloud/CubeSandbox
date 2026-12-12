package cubevs

import (
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

// MaxGlobalPolicyEntries is the kernel map capacity for both global_allow_out
// and global_deny_out (kept in sync with MAX_GLOBAL_POLICY_ENTRIES in cubevs.h).
const MaxGlobalPolicyEntries = 4096

// MaxGlobalUserPolicyEntries bounds operator-configured global_egress_policy
// allow_out and deny_out lists. Keeping user entries well below the 4096 kernel
// map capacity reserves headroom for Cubelet auto-appended entries (node-local
// CIDRs, default DNS servers, operator_allow_out) and guarantees Put-before-Delete
// map updates never hit E2BIG.
const MaxGlobalUserPolicyEntries = 512

// DefaultGlobalDenyOutCIDRs is the default platform-wide egress denylist,
// covering all IANA RFC 6890 non-public IPv4 ranges (including RFC 5737
// documentation/test ranges).
var DefaultGlobalDenyOutCIDRs = []string{
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"224.0.0.0/4",
	"240.0.0.0/4",
}

// GlobalEgressPolicyOptions holds the desired node-wide global egress allowlist
// and denylist entries.
type GlobalEgressPolicyOptions struct {
	// AllowOut accepts IPv4 CIDRs (e.g. "10.20.0.0/24", "10.20.0.5/32") and
	// port-scoped IPv4 targets ("<ip>[/32]:<port>:tcp|udp", "<ip>[/32]:icmp").
	// A match skips global_deny_out only; sandbox-level policy still applies.
	AllowOut []string
	// DenyOut accepts IPv4 CIDRs. Evaluated per-packet before sandbox-level
	// allow_out_v3 whenever global_allow_out does not match.
	DenyOut []string
}

var globalPolicyMu sync.Mutex

// ParseGlobalAllowTarget parses and validates a single global_allow_out /
// operator_allow_out entry (IPv4 CIDR or IPv4 port-scoped target). Returns its
// canonical string form and BPF LPM key.
func ParseGlobalAllowTarget(raw string) (lpmKeyV3, string, error) {
	target := strings.TrimSpace(raw)
	if target == "" {
		return lpmKeyV3{}, "", fmt.Errorf("empty global allow_out target") //nolint:err113
	}
	if isPortScopedTarget(target) {
		pt, err := parsePortScopedTarget(target)
		if err != nil {
			return lpmKeyV3{}, "", err
		}
		if pt.domain != "" {
			return lpmKeyV3{}, "", fmt.Errorf("global allow_out does not support domain target: %q", target) //nolint:err113
		}
		key := lpmKeyV3{
			Prefixlen: 56,
			IP:        pt.ip,
			Port:      htons(pt.rule.port),
			Proto:     pt.rule.proto,
		}
		ipStr := uint32ToIP(pt.ip).String()
		if pt.rule.proto == unix.IPPROTO_ICMP {
			return key, ipStr + ":icmp", nil
		}
		return key, fmt.Sprintf("%s:%d:%s", ipStr, pt.rule.port, protocolName(pt.rule.proto)), nil
	}

	key, canonical, err := parseStrictIPv4CIDR(target)
	if err != nil {
		return lpmKeyV3{}, "", fmt.Errorf("invalid global allow_out target %q: %w", target, err)
	}
	if key.Prefixlen == 0 {
		return lpmKeyV3{}, "", fmt.Errorf("invalid global allow_out target %q: /0 CIDR is not allowed (would bypass all global_deny_out rules)", target) //nolint:err113
	}
	return lpmKeyV3{Prefixlen: key.Prefixlen, IP: key.IP}, canonical, nil
}

// ValidateGlobalAllowTarget validates a global_allow_out / operator_allow_out
// entry and returns its canonical string representation.
func ValidateGlobalAllowTarget(raw string) (string, error) {
	_, canonical, err := ParseGlobalAllowTarget(raw)
	return canonical, err
}

// ParseGlobalAllowTCPPort reports whether raw is a port-scoped TCP target
// ("<ipv4>[/32]:<port>:tcp") and returns its canonical IPv4 string and port.
func ParseGlobalAllowTCPPort(raw string) (string, uint16, bool) {
	key, _, err := ParseGlobalAllowTarget(raw)
	if err != nil || key.Prefixlen != 56 || key.Proto != unix.IPPROTO_TCP {
		return "", 0, false
	}
	return uint32ToIP(key.IP).String(), ntohs(key.Port), true
}

// ParseGlobalDenyTarget parses and validates a single global_deny_out entry
// (strict IPv4 CIDR).
func ParseGlobalDenyTarget(raw string) (lpmKey, string, error) {
	target := strings.TrimSpace(raw)
	if target == "" {
		return lpmKey{}, "", fmt.Errorf("empty global deny_out target") //nolint:err113
	}
	key, canonical, err := parseStrictIPv4CIDR(target)
	if err != nil {
		return lpmKey{}, "", fmt.Errorf("invalid global deny_out target %q: %w", target, err)
	}
	return key, canonical, nil
}

// ValidateGlobalDenyTarget validates a global_deny_out IPv4 CIDR and returns
// its canonical CIDR string.
func ValidateGlobalDenyTarget(raw string) (string, error) {
	_, canonical, err := ParseGlobalDenyTarget(raw)
	return canonical, err
}

func parseStrictIPv4CIDR(target string) (lpmKey, string, error) {
	if strings.Contains(target, ":") {
		return lpmKey{}, "", fmt.Errorf("only IPv4 CIDRs are supported") //nolint:err113
	}
	ip, ipNet, err := net.ParseCIDR(target)
	if err != nil {
		return lpmKey{}, "", fmt.Errorf("expected IPv4 CIDR: %w", err)
	}
	ones, bits := ipNet.Mask.Size()
	if ip.To4() == nil || bits != 32 {
		return lpmKey{}, "", fmt.Errorf("only IPv4 CIDRs are supported") //nolint:err113
	}
	return lpmKey{
		Prefixlen: uint32(ones),
		IP:        ipToUint32(ipNet.IP.To4()),
	}, ipNet.String(), nil
}

// SyncGlobalEgressPolicy replaces the contents of the pinned global_allow_out
// and global_deny_out BPF LPM maps via minimal diffs.
func SyncGlobalEgressPolicy(opts GlobalEgressPolicyOptions) error {
	globalPolicyMu.Lock()
	defer globalPolicyMu.Unlock()

	allowDesired, denyDesired, err := compileGlobalEgressPolicy(opts)
	if err != nil {
		return err
	}

	allowMap, err := loadPinnedMap(MapNameGlobalAllowOut)
	if err != nil {
		return err
	}
	defer allowMap.Close()

	denyMap, err := loadPinnedMap(MapNameGlobalDenyOut)
	if err != nil {
		return err
	}
	defer denyMap.Close()

	return syncGlobalMaps(allowMap, denyMap, allowDesired, denyDesired)
}

func compileGlobalEgressPolicy(opts GlobalEgressPolicyOptions) (map[lpmKeyV3]uint32, map[lpmKey]uint32, error) {
	allowDesired := make(map[lpmKeyV3]uint32, len(opts.AllowOut))
	for _, raw := range opts.AllowOut {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		key, _, err := ParseGlobalAllowTarget(raw)
		if err != nil {
			return nil, nil, err
		}
		allowDesired[key] = 1
	}
	if len(allowDesired) > MaxGlobalPolicyEntries {
		return nil, nil, fmt.Errorf("global allow_out exceeds maximum entries: got %d, max %d", len(allowDesired), MaxGlobalPolicyEntries) //nolint:err113
	}

	denyDesired := make(map[lpmKey]uint32, len(opts.DenyOut))
	for _, raw := range opts.DenyOut {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		key, _, err := ParseGlobalDenyTarget(raw)
		if err != nil {
			return nil, nil, err
		}
		denyDesired[key] = 1
	}
	if len(denyDesired) > MaxGlobalPolicyEntries {
		return nil, nil, fmt.Errorf("global deny_out exceeds maximum entries: got %d, max %d", len(denyDesired), MaxGlobalPolicyEntries) //nolint:err113
	}
	return allowDesired, denyDesired, nil
}

// syncGlobalMaps applies desired allow/deny LPM entries with fail-closed
// ordering: when kernel map headroom permits (len(existing ∪ desired) <=
// MaxGlobalPolicyEntries), newly denied CIDRs are inserted first, allowlist
// changes are applied next (also Put-before-Delete when within capacity to
// avoid transient drops on kept/split rules), and obsolete denied CIDRs are
// removed last. This eliminates fail-open windows when splitting or replacing
// deny CIDRs.
func syncGlobalMaps(allowMap, denyMap *ebpf.Map, allowDesired map[lpmKeyV3]uint32, denyDesired map[lpmKey]uint32) error {
	denyExisting, denyToAdd, denyToDel, err := diffGlobalLPMMap(denyMap, MapNameGlobalDenyOut, denyDesired)
	if err != nil {
		return err
	}
	allowExisting, allowToAdd, allowToDel, err := diffGlobalLPMMap(allowMap, MapNameGlobalAllowOut, allowDesired)
	if err != nil {
		return err
	}

	denyFitsUnion := len(denyExisting)+len(denyToAdd) <= MaxGlobalPolicyEntries
	if denyFitsUnion {
		if err := putGlobalLPMMap(denyMap, MapNameGlobalDenyOut, denyToAdd); err != nil {
			return err
		}
	} else {
		if err := deleteGlobalLPMMap(denyMap, MapNameGlobalDenyOut, denyToDel); err != nil {
			return err
		}
		if err := putGlobalLPMMap(denyMap, MapNameGlobalDenyOut, denyToAdd); err != nil {
			return err
		}
	}

	if err := syncGlobalLPMMap(allowMap, MapNameGlobalAllowOut, allowExisting, allowToAdd, allowToDel); err != nil {
		return err
	}

	if denyFitsUnion {
		if err := deleteGlobalLPMMap(denyMap, MapNameGlobalDenyOut, denyToDel); err != nil {
			return err
		}
	}
	return nil
}

func diffGlobalLPMMap[K comparable](m *ebpf.Map, mapName string, desired map[K]uint32) (existing map[K]struct{}, toAdd map[K]uint32, toDel []K, err error) {
	existing = make(map[K]struct{})
	var key K
	var val uint32
	iter := m.Iterate()
	for iter.Next(&key, &val) {
		existing[key] = struct{}{}
	}
	if err := iter.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("iterate %s failed: %w", mapName, err)
	}
	toAdd = make(map[K]uint32)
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
	return existing, toAdd, toDel, nil
}

func putGlobalLPMMap[K comparable](m *ebpf.Map, mapName string, entries map[K]uint32) error {
	for k, v := range entries {
		key, val := k, v
		if err := m.Put(&key, &val); err != nil {
			return fmt.Errorf("put into %s failed: %w", mapName, err)
		}
	}
	return nil
}

func deleteGlobalLPMMap[K comparable](m *ebpf.Map, mapName string, keys []K) error {
	for _, k := range keys {
		key := k
		if err := m.Delete(&key); err != nil {
			return fmt.Errorf("delete from %s failed: %w", mapName, err)
		}
	}
	return nil
}

func syncGlobalLPMMap[K comparable](m *ebpf.Map, mapName string, existing map[K]struct{}, toAdd map[K]uint32, toDel []K) error {
	if len(existing)+len(toAdd) <= MaxGlobalPolicyEntries {
		if err := putGlobalLPMMap(m, mapName, toAdd); err != nil {
			return err
		}
		return deleteGlobalLPMMap(m, mapName, toDel)
	}
	if err := deleteGlobalLPMMap(m, mapName, toDel); err != nil {
		return err
	}
	return putGlobalLPMMap(m, mapName, toAdd)
}

// DumpGlobalEgressPolicy reads the currently installed entries from the pinned
// global_allow_out and global_deny_out maps in sorted canonical string form.
func DumpGlobalEgressPolicy() (allow []string, deny []string, err error) {
	allowMap, err := loadPinnedMap(MapNameGlobalAllowOut)
	if err != nil {
		return nil, nil, err
	}
	defer allowMap.Close()

	denyMap, err := loadPinnedMap(MapNameGlobalDenyOut)
	if err != nil {
		return nil, nil, err
	}
	defer denyMap.Close()

	allow, err = dumpGlobalAllowMapEntries(allowMap)
	if err != nil {
		return nil, nil, err
	}
	deny, err = dumpGlobalDenyMapEntries(denyMap)
	if err != nil {
		return nil, nil, err
	}
	return allow, deny, nil
}

func dumpGlobalAllowMapEntries(m *ebpf.Map) ([]string, error) {
	out := make([]string, 0)
	var key lpmKeyV3
	var val uint32
	iter := m.Iterate()
	for iter.Next(&key, &val) {
		out = append(out, formatGlobalAllowKey(key))
	}
	if err := iter.Err(); err != nil {
		return nil, wrapIterErr(err, MapNameGlobalAllowOut)
	}
	sort.Strings(out)
	return out, nil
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

func formatGlobalAllowKey(key lpmKeyV3) string {
	if key.Prefixlen == 56 {
		ipStr := uint32ToIP(key.IP).String()
		if key.Proto == unix.IPPROTO_ICMP {
			return ipStr + ":icmp"
		}
		return fmt.Sprintf("%s:%d:%s", ipStr, ntohs(key.Port), protocolName(key.Proto))
	}
	return dumpLPMCIDR(lpmKey{Prefixlen: key.Prefixlen, IP: key.IP})
}
