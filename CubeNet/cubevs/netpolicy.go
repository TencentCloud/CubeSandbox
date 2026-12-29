package cubevs

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"unsafe"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/btf"
	"golang.org/x/sys/unix"
)

const maxNetPolicyEntries = 8192

var alwaysDeniedSandboxCIDRs = []string{
	"10.0.0.0/8",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.168.0.0/16",
}

var alwaysDeniedSandboxEntries = mustBuildDenyOutPolicyEntries(alwaysDeniedSandboxCIDRs)

type allowOutPolicyEntry struct {
	key   lpmKey
	flags uint8
	// ports holds the (port, scheme) tuples this entry expands into, one exact
	// (ip, port, TCP)/58 row each — see expandAllowOutEntry. Empty means the default
	// {80/http, 443/https} set. The port lives in the LPM key, not in the
	// value: net_policy_value_v3 carries only flags, scheme and expiry.
	ports  []l7PortEntry
	source string
}

type denyOutPolicyEntry struct {
	key    lpmKey
	source string
}

type netPolicyPlan struct {
	allowOutEntries []allowOutPolicyEntry
	dnsAllowRules   []dnsAllowRule
	denyOutEntries  []denyOutPolicyEntry
	dnsPolicyFlags  uint8
	// Port-scoped allow_out entries, kept apart from the plain/L7 inputs
	// (see port_rules.go).
	allowOutPortEntries []allowOutPortEntry
	dnsPortRules        []dnsPortRule
}

// newInnerLPMMap creates a new LPM trie map with uint32 values for deny_out.
func newInnerLPMMap() (*ebpf.Map, error) {
	return newInnerLPMMapWithValueSize(uint32(unsafe.Sizeof(uint32(0))), btfTypeLPMKey, btfTypeU32)
}

func newInnerLPMMapWithValueSize(valueSize uint32, keyType, valueType btf.Type) (*ebpf.Map, error) {
	m, err := ebpf.NewMap(&ebpf.MapSpec{
		Type:       ebpf.LPMTrie,
		KeySize:    uint32(unsafe.Sizeof(lpmKey{})),
		ValueSize:  valueSize,
		MaxEntries: maxNetPolicyEntries,
		Flags:      unix.BPF_F_NO_PREALLOC,
		Key:        keyType,
		Value:      valueType,
	})
	if err != nil {
		return nil, fmt.Errorf("ebpf.NewMap(LPMTrie) failed: %w", err)
	}
	return m, nil
}

func newInnerAllowOutMap() (*ebpf.Map, error) {
	return ebpf.NewMap(&ebpf.MapSpec{
		Type:       ebpf.LPMTrie,
		KeySize:    uint32(unsafe.Sizeof(lpmKeyV3{})),
		ValueSize:  uint32(unsafe.Sizeof(netPolicyValueV3{})),
		MaxEntries: maxNetPolicyEntries,
		Flags:      unix.BPF_F_NO_PREALLOC,
		Key:        btfTypeLPMKey,
		Value:      btfTypePolicyValue,
	})
}

func ensureAllowOutV3InnerMap(outerMap *ebpf.Map, ifindex uint32) error {
	return ensureInnerMapWithFactory(outerMap, ifindex, MapNameAllowOutV3, newInnerAllowOutMap)
}

func ensureDenyOutInnerMap(outerMap *ebpf.Map, ifindex uint32) error {
	_, err := acquireInnerMap(outerMap, ifindex, MapNameDenyOut, newInnerLPMMap)
	return err
}

func ensureInnerMapWithFactory(outerMap *ebpf.Map, ifindex uint32, mapName string,
	newInner func() (*ebpf.Map, error),
) error {
	_, err := acquireInnerMap(outerMap, ifindex, mapName, newInner)
	return err
}

// initNetPolicy creates inner LPM trie maps for the given ifindex
// in allow_out_v3, deny_out and dns_allow_v2 hash-of-maps, if not already present.
// This should be called during AttachFilter.
func initNetPolicy(ifindex uint32) error {
	allowOut, err := loadPinnedMap(MapNameAllowOutV3)
	if err != nil {
		return err
	}
	defer allowOut.Close()

	err = ensureAllowOutV3InnerMap(allowOut, ifindex)
	if err != nil {
		return err
	}

	denyOut, err := loadPinnedMap(MapNameDenyOut)
	if err != nil {
		return err
	}
	defer denyOut.Close()

	err = ensureDenyOutInnerMap(denyOut, ifindex)
	if err != nil {
		return err
	}

	return initDNSAllow(ifindex)
}

// flushInnerMap removes all entries from the inner LPM trie map
// associated with the given ifindex in the outer hash-of-maps.
func flushInnerMap(outerMap *ebpf.Map, ifindex uint32) error {
	return flushInnerMapWithValue[lpmKey, uint32](outerMap, ifindex, MapNameDenyOut)
}

func flushAllowOutInnerMap(outerMap *ebpf.Map, ifindex uint32) error {
	return flushInnerMapWithValue[lpmKeyV3, netPolicyValueV3](outerMap, ifindex, MapNameAllowOutV3)
}

func flushInnerMapWithValue[K any, V any](outerMap *ebpf.Map, ifindex uint32, mapName string) error {
	inner, err := acquireInnerMap(outerMap, ifindex, mapName, nil)
	if err != nil {
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			return nil
		}
		return err
	}
	return flushInnerEntries[K, V](inner)
}

func flushInnerEntries[K any, V any](inner *ebpf.Map) error {
	// cilium/ebpf iterators (especially LPM trie) can skip remaining
	// entries if a key is deleted during Iterate. Collect first, then
	// delete: Next overwrites the same key buffer, so append copies K.
	var (
		key   K
		value V
		keys  []K
	)
	iter := inner.Iterate()
	for iter.Next(&key, &value) {
		keys = append(keys, key)
	}
	if err := iter.Err(); err != nil {
		return fmt.Errorf("inner map iterate failed: %w", err)
	}
	for i := range keys {
		if err := inner.Delete(&keys[i]); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			return fmt.Errorf("inner map delete failed: %w", err)
		}
	}
	return nil
}

// lookupInnerMap returns a cached inner map FD. Callers must not Close it.
func lookupInnerMap(outerMap *ebpf.Map, ifindex uint32, mapName string) (*ebpf.Map, error) {
	return acquireInnerMap(outerMap, ifindex, mapName, nil)
}

// cleanupNetPolicy flushes all entries in the inner LPM trie maps
// for the given ifindex in both allow_out_v3 and deny_out.
// This should be called during DeleteTAPDevice.
func cleanupNetPolicy(ifindex uint32) error {
	allowOut, err := loadPinnedMap(MapNameAllowOutV3)
	if err != nil {
		return err
	}
	defer allowOut.Close()

	err = flushAllowOutInnerMap(allowOut, ifindex)
	if err != nil {
		return fmt.Errorf("flush %s failed: %w", MapNameAllowOutV3, err)
	}

	denyOut, err := loadPinnedMap(MapNameDenyOut)
	if err != nil {
		return err
	}
	defer denyOut.Close()

	return flushInnerMap(denyOut, ifindex)
}

// CleanupTAPDevicePolicy removes sandbox-specific CubeVS policy residue for one
// TAP ifindex. It does not install reusable-pool defaults and does not touch TAP
// metadata; callers compose those steps explicitly.
//
// Ready-pool reuse must keep the HashOfMaps outer keys (and reinstall default
// deny afterwards). Outer keys are deleted only when the TAP netdev itself is
// destroyed — see DeleteTAPDevicePolicyMaps and GCStaleNetPolicyMaps.
//
// The manager is tombstoned first and the barrier is held across the flushes.
// A late DNS event then becomes a no-op instead of re-learning rows into a TAP
// that is going away, and no replacement manager can be created (and adopt the
// half-flushed maps as its mirror) until cleanup finishes.
func CleanupTAPDevicePolicy(ifindex uint32) error {
	finish := beginRemoveNetPolicyManager(ifindex)
	defer finish()

	if err := cleanupNetPolicy(ifindex); err != nil {
		return err
	}
	if err := cleanupDNSAllow(ifindex); err != nil {
		return err
	}
	return cleanupDNSPolicyFlags(ifindex)
}

var netPolicyOuterMaps = []string{
	MapNameAllowOutV3,
	MapNameDenyOut,
	MapNameDNSAllowV2,
}

// DeleteTAPDevicePolicyMaps removes HashOfMaps outer entries for a destroyed TAP.
// Call this only after the host netdev is gone; Ready-pool cleanup must not use it.
//
// The removal barrier is held across the outer deletes. policyInnerCache has no
// per-key lock, so without the barrier a concurrent learn could re-cache an
// inner FD in the window between deleteCachedInnerAndOuter's cache eviction and
// its outer delete. That stale FD would survive the teardown and a later
// ifindex reuse would write policy into a map the datapath no longer consults.
//
// dns_track_rl is keyed by ifindex and is no longer wiped at Init. A destroyed
// TAP's ifindex is not reused, so its rate-limit entry has to go here or the
// map fills with dead keys and a later AddTAPDevice fails with E2BIG.
func DeleteTAPDevicePolicyMaps(ifindex uint32) error {
	finish := beginRemoveNetPolicyManager(ifindex)
	defer finish()

	var errs []error
	for _, name := range netPolicyOuterMaps {
		outer, err := loadPinnedMap(name)
		if err != nil {
			// Drop any cached FD even when the pinned outer is unavailable so a
			// later reuse of this ifindex cannot see a stale userspace entry.
			releaseCachedInner(name, ifindex)
			errs = append(errs, err)
			continue
		}
		if err := deleteCachedInnerAndOuter(outer, name, ifindex); err != nil {
			errs = append(errs, fmt.Errorf("delete %s[%d]: %w", name, ifindex, err))
		}
		_ = outer.Close()
	}
	if err := deleteDNSTrackRateLimit(ifindex); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// GCStaleNetPolicyMaps deletes HashOfMaps outer keys whose ifindex is not in
// keep. keep must include every live pool TAP (Ready, Cleaning, and Active), not
// only Active sandboxes — Ready TAPs still need deny_out defaults.
//
// stillPresent is optional. When set, each candidate is re-checked immediately
// before delete; if it returns true the key is kept.
//
// onConflict is optional. After a successful delete, stillPresent is checked
// again; if the ifindex is now live, onConflict is invoked so the caller can
// restore default-deny (create raced between the pre-delete check and Delete).
func GCStaleNetPolicyMaps(keep map[uint32]struct{}, stillPresent func(uint32) bool, onConflict func(uint32)) (int, error) {
	if keep == nil {
		keep = map[uint32]struct{}{}
	}
	deleted := 0
	conflicted := make(map[uint32]struct{})
	var errs []error
	for _, name := range netPolicyOuterMaps {
		n, err := gcStaleOuterKeys(name, keep, stillPresent, conflicted)
		deleted += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	if onConflict != nil {
		for ifindex := range conflicted {
			onConflict(ifindex)
		}
	}
	return deleted, errors.Join(errs...)
}

func gcStaleOuterKeys(mapName string, keep map[uint32]struct{}, stillPresent func(uint32) bool, conflicted map[uint32]struct{}) (int, error) {
	outer, err := loadPinnedMap(mapName)
	if err != nil {
		return 0, err
	}
	defer outer.Close()

	stale, err := staleOuterKeys(outer, mapName, keep)
	if err != nil {
		return 0, err
	}

	deleted := 0
	var errs []error
	for _, ifindex := range stale {
		if stillPresent != nil && stillPresent(ifindex) {
			continue
		}
		if err := deleteStaleOuterKey(outer, mapName, ifindex); err != nil {
			errs = append(errs, fmt.Errorf("delete stale %s[%d]: %w", mapName, ifindex, err))
			continue
		}
		deleted++
		// Create may have raced in after the pre-delete stillPresent check.
		if stillPresent != nil && stillPresent(ifindex) {
			conflicted[ifindex] = struct{}{}
		}
	}
	return deleted, errors.Join(errs...)
}

// nextOuterKey is Map.NextKey. Tests replace it to script a walk.
var nextOuterKey = func(outer *ebpf.Map, key, nextKeyOut any) error {
	return outer.NextKey(key, nextKeyOut)
}

// staleOuterKeys returns the outer keys that keep does not contain.
//
// The map is walked by key only (BPF_MAP_GET_NEXT_KEY). Map.Iterate() would
// look every value up as well, and on the Linux 6.6 kernel where this was
// measured a lookup of a map-in-map from user space waits for an RCU grace
// period in bpf_map_copy_value before it returns the id of the inner map.
// There is one outer key per pool TAP, so that wait is paid for every TAP in
// each of the three policy maps, before Cubelet opens its network listener.
// The values are not needed here: a stale key is removed by
// deleteCachedInnerAndOuter, which deletes the outer entry without reading it.
//
// BPF_MAP_GET_NEXT_KEY starts again from the first key when the key it is
// given no longer exists, so a walk of a map that changes meanwhile can see
// the same key more than once. Each key is collected once, and, like
// Map.Iterate(), the walk stops with an error when a further key turns up
// after maxEntries keys, instead of running for ever.
func staleOuterKeys(outer *ebpf.Map, mapName string, keep map[uint32]struct{}) ([]uint32, error) {
	var (
		prev    uint32
		ifindex uint32
		stale   []uint32
		seen    map[uint32]struct{}
	)
	maxKeys := outer.MaxEntries()
	for i := uint32(0); i <= maxKeys; i++ {
		var err error
		if i == 0 {
			err = nextOuterKey(outer, nil, &ifindex)
		} else {
			err = nextOuterKey(outer, &prev, &ifindex)
		}
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			return stale, nil
		}
		if err != nil {
			return nil, fmt.Errorf("iterate %s failed: %w", mapName, err)
		}
		if i == maxKeys {
			break
		}
		if _, ok := keep[ifindex]; !ok {
			if _, dup := seen[ifindex]; !dup {
				if seen == nil {
					seen = make(map[uint32]struct{})
				}
				seen[ifindex] = struct{}{}
				stale = append(stale, ifindex)
			}
		}
		prev = ifindex
	}
	return nil, fmt.Errorf("iterate %s aborted: more than %d keys visited: %w", mapName, maxKeys, ebpf.ErrIterationAborted)
}

// deleteStaleOuterKey drops one GC'd ifindex's outer key, its cached inner FD
// and its policy snapshot, under the removal barrier.
//
// GC is designed to race with sandbox creation (see the onConflict callback),
// so the barrier matters twice here: it keeps the snapshot removal from
// erasing an index a racing create just installed, and it keeps a concurrent
// learn out of the cache-eviction window described on
// DeleteTAPDevicePolicyMaps.
func deleteStaleOuterKey(outer *ebpf.Map, mapName string, ifindex uint32) error {
	finish := beginRemoveNetPolicyManager(ifindex)
	defer finish()
	return deleteCachedInnerAndOuter(outer, mapName, ifindex)
}

func cleanupDNSPolicyFlags(ifindex uint32) error {
	m, err := loadPinnedMap(MapNameIfindexToMVMMetadata)
	if err != nil {
		return err
	}
	defer m.Close()

	var meta mvmMetadata
	if err := m.Lookup(&ifindex, &meta); err != nil {
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			return nil
		}
		return fmt.Errorf("map.Lookup failed: %w, name: %s", err, MapNameIfindexToMVMMetadata)
	}
	if meta.DNSPolicyFlags == 0 {
		return nil
	}
	meta.DNSPolicyFlags = 0
	if err := m.Update(&ifindex, &meta, ebpf.UpdateAny); err != nil {
		return fmt.Errorf("map.Update failed: %w, name: %s", err, MapNameIfindexToMVMMetadata)
	}
	return nil
}

// InstallTAPDefaultDenyPolicy installs the invariant default deny entries
// without clearing policy maps. Cleanup paths call this only after
// CleanupTAPDevicePolicy has already removed per-sandbox policy residue.
func InstallTAPDefaultDenyPolicy(ifindex uint32) error {
	denyOut, err := loadPinnedMap(MapNameDenyOut)
	if err != nil {
		return err
	}
	defer denyOut.Close()

	inner, err := acquireInnerMap(denyOut, ifindex, MapNameDenyOut, newInnerLPMMap)
	if err != nil {
		return err
	}
	if err := populateDenyOutInner(inner, alwaysDeniedSandboxEntries); err != nil {
		return fmt.Errorf("populate default %s failed: %w", MapNameDenyOut, err)
	}
	return nil
}

// parseCIDR parses a CIDR string (e.g. "10.0.0.0/8") or a plain IP
// (e.g. "10.1.2.3") into an lpmKey.
func parseCIDR(s string) (lpmKey, error) {
	_, ipNet, err := net.ParseCIDR(s)
	if err != nil {
		// Try as a plain IP address (treated as /32).
		ip := net.ParseIP(s)
		if ip == nil {
			return lpmKey{}, fmt.Errorf("invalid CIDR or IP: %s", s) //nolint:err113
		}
		return lpmKey{Prefixlen: 32, IP: ipToUint32(ip)}, nil
	}
	ones, _ := ipNet.Mask.Size()
	return lpmKey{Prefixlen: uint32(ones), IP: ipToUint32(ipNet.IP)}, nil
}

func mustBuildDenyOutPolicyEntries(cidrs []string) []denyOutPolicyEntry {
	entries, err := buildDenyOutPolicyEntries(cidrs)
	if err != nil {
		panic(err)
	}
	return entries
}

func buildAllowOutPolicyEntries(allowOutCIDRs []string) ([]allowOutPolicyEntry, error) {
	entries := make([]allowOutPolicyEntry, 0, len(allowOutCIDRs))
	indexByKey := make(map[lpmKey]int, len(allowOutCIDRs))

	for _, cidr := range allowOutCIDRs {
		key, err := parseCIDR(cidr)
		if err != nil {
			return nil, err
		}
		if _, ok := indexByKey[key]; ok {
			continue
		}
		indexByKey[key] = len(entries)
		entries = append(entries, allowOutPolicyEntry{
			key:    key,
			source: cidr,
		})
	}
	return entries, nil
}

// ntohsPort converts a network-order uint16 back to a host-order integer for
// use in error messages. eBPF stores ports in NBO to avoid conversions on hot
// paths; users see host order in their config.
func ntohsPort(p uint16) uint16 {
	return (p>>8)&0xff | (p<<8)&0xff00
}

// htonsPort converts host-order integer to network byte order for storage
// alongside the eBPF datapath's tcphdr->dest comparisons.
func htonsPort(p uint16) uint16 {
	return (p>>8)&0xff | (p<<8)&0xff00
}

// expandDefaultPortSet returns the (port, scheme) tuples applied when a user
// rule omits both port and scheme: the classic {80/http, 443/https}. Kept as a
// helper so the static and the DNS-learned expansions agree on it — both reach
// it through expandAllowOutEntry.
func expandDefaultPortSet() []l7PortEntry {
	return []l7PortEntry{
		{Port: htonsPort(80), Scheme: L7SchemeHTTP},
		{Port: htonsPort(443), Scheme: L7SchemeHTTPS},
	}
}

// l7TargetKind separates L7Target hosts into the two datapath maps: CIDR
// literals go to allow_out_v3 as static entries; domain names go to dns_allow_v2
// so their (port, scheme) set follows learned IPs into allow_out_v3 at
// response time.
type l7TargetKind int

const (
	l7KindCIDR l7TargetKind = iota
	l7KindDomain
)

func classifyL7Target(host string) (l7TargetKind, error) {
	if isIPv4Target(host) {
		// An L7 host must be a single host, not a subnet CIDR: the datapath
		// matches exact (ip, port, proto)/58 keys and cannot express a subnet+port
		// rule, so reject network blocks here instead of silently narrowing
		// them to the network address downstream.
		key, err := parseCIDR(host)
		if err != nil {
			return 0, err
		}
		if key.Prefixlen < 32 {
			return 0, fmt.Errorf("invalid l7_allow_out host %s: subnet CIDR not supported for L7 rules, use a single host IP or a domain name", host) //nolint:err113
		}
		return l7KindCIDR, nil
	}
	if strings.Contains(host, "/") {
		return 0, fmt.Errorf("invalid l7_allow_out CIDR target: %s", host) //nolint:err113
	}
	if net.ParseIP(host) != nil || isDottedDecimalLikeTarget(host) {
		return 0, fmt.Errorf("unsupported l7_allow_out IP target: %s", host) //nolint:err113
	}
	if !isDNSAllowTarget(host) {
		return 0, fmt.Errorf("invalid l7_allow_out domain target: %s", host) //nolint:err113
	}
	return l7KindDomain, nil
}

// l7GroupKey returns a canonical grouping key for an L7 target host. Raw
// variants that resolve to the same datapath key — DNS names differing only by
// case or a trailing dot, CIDRs differing only by notation (e.g. "1.2.3.4" vs
// "1.2.3.4/32") — map to one key so buildL7Plan aggregates their port sets and
// detects (host, port) scheme conflicts, instead of letting them collide
// later in a last-write-wins same-key merge that silently drops ports and
// bypasses conflict detection.
func l7GroupKey(host string) (string, error) {
	kind, err := classifyL7Target(host)
	if err != nil {
		return "", err
	}
	if kind == l7KindCIDR {
		key, err := parseCIDR(host)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("cidr:%d:%08x", key.Prefixlen, key.IP), nil
	}
	// Match makeDNSAllowRule's case / trailing-dot normalisation.
	return "dns:" + strings.ToLower(strings.TrimSuffix(host, ".")), nil
}

// buildL7Plan merges rule targets by host, enforces (host, port) scheme
// consistency, and produces:
//   - allow_out_v3 static entries for IP/CIDR hosts (with port_count / ports
//     inherited from the merged tuple set),
//   - dns_allow_v2 rules for domain hosts (with the same port set).
//
// A target with Port == 0 && Scheme == L7SchemeNone means "unspecified": it
// expands to {80/http, 443/https} for merging purposes. Empty port_count is
// only preserved when *every* rule for that host is unspecified — the moment a
// user attaches an explicit (port, scheme) the port set becomes explicit and
// the datapath skips the default-set fallback.
func buildL7Plan(targets []L7Target) (l7CIDRs []allowOutPolicyEntry,
	l7DNS []dnsAllowRule, err error) {

	// Group by canonical host key (see l7GroupKey), not the raw host string,
	// so that raw variants resolving to the same datapath key aggregate into
	// one host. Track scheme per port to detect conflicts early.
	type hostState struct {
		raw         string           // first-seen raw host, used for output + errors
		portScheme  map[uint16]uint8 // key: NBO port, value: scheme
		portOrder   []uint16         // first appearance order for deterministic overflow
		anyExplicit bool
	}
	byHost := make(map[string]*hostState, len(targets))
	hostOrder := make([]string, 0, len(targets))

	for _, tgt := range targets {
		host := tgt.Host
		gkey, gerr := l7GroupKey(host)
		if gerr != nil {
			return nil, nil, gerr
		}
		st, ok := byHost[gkey]
		if !ok {
			st = &hostState{raw: host, portScheme: make(map[uint16]uint8)}
			byHost[gkey] = st
			hostOrder = append(hostOrder, gkey)
		}
		if tgt.Port == 0 && tgt.Scheme == L7SchemeNone {
			// Unspecified rule — expand to default set for conflict checking.
			for _, def := range expandDefaultPortSet() {
				if existing, ok := st.portScheme[def.Port]; ok {
					if existing != def.Scheme {
						return nil, nil, fmt.Errorf(
							"l7 rule conflict for %s port %d: scheme %d vs %d (via default set)", //nolint:err113
							host, ntohsPort(def.Port), existing, def.Scheme)
					}
				} else {
					st.portOrder = append(st.portOrder, def.Port)
				}
				st.portScheme[def.Port] = def.Scheme
			}
			continue
		}
		if tgt.Port == 0 || (tgt.Scheme != L7SchemeHTTP && tgt.Scheme != L7SchemeHTTPS) {
			return nil, nil, fmt.Errorf(
				"invalid l7 target %s: port and scheme must both be set (port=%d scheme=%d)", //nolint:err113
				host, tgt.Port, tgt.Scheme)
		}
		port := htonsPort(tgt.Port)
		if existing, ok := st.portScheme[port]; ok {
			if existing != tgt.Scheme {
				return nil, nil, fmt.Errorf(
					"l7 rule conflict for %s port %d: scheme %d vs %d", //nolint:err113
					host, tgt.Port, existing, tgt.Scheme)
			}
		} else {
			st.portOrder = append(st.portOrder, port)
		}
		st.portScheme[port] = tgt.Scheme
		st.anyExplicit = true
	}

	// Materialise per-host port entries. Order host iteration to keep output
	// deterministic (test assertions compare slices directly). hostOrder holds
	// canonical group keys; the first-seen raw host drives classification and
	// key construction (it resolves to the same datapath key as the group).
	for _, gkey := range hostOrder {
		st := byHost[gkey]
		host := st.raw
		var ports []l7PortEntry
		if st.anyExplicit || len(st.portScheme) != len(expandDefaultPortSet()) {
			// Emit the full port list when an explicit (port, scheme) rule is
			// attached. The second disjunct is defensive: it is unreachable
			// today (a pure-default host always has exactly the default set's
			// two tuples) but guards against expandDefaultPortSet() changing
			// cardinality, which would otherwise silently drop a tuple here.
			ports = make([]l7PortEntry, 0, len(st.portOrder))
			for _, p := range st.portOrder {
				ports = append(ports, l7PortEntry{Port: p, Scheme: st.portScheme[p]})
			}
			if len(ports) > maxL7PortsPerHost {
				return nil, nil, fmt.Errorf(
					"l7 rule exceeds %d port tuples for %s", //nolint:err113
					maxL7PortsPerHost, host)
			}
		}
		// ports == nil for pure-default hosts: signal "use default set", which
		// expandAllowOutEntry resolves to {80/http, 443/https}.

		kind, cerr := classifyL7Target(host)
		if cerr != nil {
			return nil, nil, cerr
		}
		switch kind {
		case l7KindCIDR:
			key, perr := parseCIDR(host)
			if perr != nil {
				return nil, nil, perr
			}
			l7CIDRs = append(l7CIDRs, allowOutPolicyEntry{
				key:    key,
				flags:  uint8(netPolicyFlagL7Required),
				ports:  ports,
				source: host,
			})
		case l7KindDomain:
			key, value, merr := makeDNSAllowRule(host, uint8(netPolicyFlagL7Required))
			if merr != nil {
				return nil, nil, merr
			}
			applyPortsToDNSAllowValue(&value, ports)
			l7DNS = append(l7DNS, dnsAllowRule{
				key:    key,
				value:  value,
				domain: host,
			})
		}
	}
	return l7CIDRs, l7DNS, nil
}

// applyPortsToDNSAllowValue copies ports into the DNS allow value. len(ports)==0
// leaves PortCount=0 so the datapath falls back to {80,443} at match time.
func applyPortsToDNSAllowValue(v *dnsAllowValue, ports []l7PortEntry) {
	if len(ports) == 0 {
		v.PortCount = 0
		return
	}
	v.PortCount = uint8(len(ports))
	for i, p := range ports {
		v.Ports[i] = p
	}
}

func buildDenyOutPolicyEntries(cidrs []string) ([]denyOutPolicyEntry, error) {
	entries := make([]denyOutPolicyEntry, 0, len(cidrs))
	seen := make(map[lpmKey]struct{}, len(cidrs))
	for _, cidr := range cidrs {
		key, err := parseCIDR(cidr)
		if err != nil {
			return nil, err
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		entries = append(entries, denyOutPolicyEntry{
			key:    key,
			source: cidr,
		})
	}
	return entries, nil
}

func buildNetPolicyPlan(opts MVMOptions) (*netPolicyPlan, error) {
	var allowOut []string
	if opts.AllowOut != nil {
		allowOut = *opts.AllowOut
	}
	allowOutCIDRs, dnsAllowDomains, portTargets, err := splitAllowOutTargets(allowOut)
	if err != nil {
		return nil, err
	}
	portEntries, dnsPortRules, err := buildPortRulePlan(portTargets)
	if err != nil {
		return nil, err
	}

	var l7Targets []L7Target
	if opts.L7AllowOut != nil {
		l7Targets = *opts.L7AllowOut
	}
	l7CIDRs, l7DNSRules, err := buildL7Plan(l7Targets)
	if err != nil {
		return nil, err
	}

	baseAllowOutEntries, err := buildAllowOutPolicyEntries(allowOutCIDRs)
	if err != nil {
		return nil, err
	}
	// Merge non-L7 allow_out CIDRs with L7 CIDRs. If the same key appears in
	// both, keep the L7 entry (its flags + ports are strictly a superset).
	allowOutEntries := mergeAllowOutWithL7(baseAllowOutEntries, l7CIDRs)

	// Domain rules: non-L7 domains get flags=0 and no port set; L7 domain
	// rules already carry flags + ports from buildL7Plan. Merge by key.
	dnsAllowRules, err := buildDNSAllowRules(dnsAllowDomains)
	if err != nil {
		return nil, err
	}
	dnsAllowRules = mergeDNSAllowRules(dnsAllowRules, l7DNSRules)
	// Mark each L7 domain rule that is also covered by a plain (non-L7)
	// allow_out domain — an exact same-host entry or a leading-"*." wildcard —
	// so the datapath keeps the plain /32 L3 access alongside the L7 /58
	// interception for that host.
	markL3AllowedByPlainCover(dnsAllowRules, dnsAllowDomains)
	if opts.DNSCatchAll != nil {
		// Append after the plain-cover mark so "*" does not inherit L3_ALLOWED.
		catchAll, err := makeCatchAllDNSAllowRule(opts.DNSCatchAll.Ports)
		if err != nil {
			return nil, err
		}
		dnsAllowRules = append(dnsAllowRules, catchAll)
	}
	if err := checkPortRuleL7Conflicts(portEntries, dnsPortRules, allowOutEntries, dnsAllowRules); err != nil {
		return nil, err
	}

	var denyOutEntries []denyOutPolicyEntry
	if opts.AllowInternetAccess != nil && !*opts.AllowInternetAccess {
		denyOutEntries, err = buildDenyOutPolicyEntries([]string{"0.0.0.0/0"})
	} else {
		if opts.DenyOut != nil {
			denyOutEntries, err = buildDenyOutPolicyEntries(*opts.DenyOut)
			if err != nil {
				return nil, err
			}
		}
	}
	if err != nil {
		return nil, err
	}

	l7Names := l7DNSDomainNames(l7DNSRules)
	if opts.DNSCatchAll != nil {
		// The catch-all entry is not a makeDNSAllowRule domain. Counting it
		// here turns on the existing learning flag without a new mvm_meta field.
		l7Names = append(l7Names, "*")
	}
	// Port-ruled domains are learned too; only whether any name is learned
	// matters to the flag.
	for _, r := range dnsPortRules {
		l7Names = append(l7Names, r.domain)
	}
	plan := &netPolicyPlan{
		allowOutEntries:     allowOutEntries,
		dnsAllowRules:       dnsAllowRules,
		denyOutEntries:      denyOutEntries,
		dnsPolicyFlags:      dnsPolicyFlagsForDomains(dnsAllowDomains, l7Names),
		allowOutPortEntries: portEntries,
		dnsPortRules:        dnsPortRules,
	}
	if err := validateNetPolicyPlan(plan); err != nil {
		return nil, err
	}
	return plan, nil
}

// l7DNSDomainNames pulls the raw domain string out of each L7 dns rule so
// dnsPolicyFlagsForDomains can decide whether to enable DNS learning. Only the
// count matters — the caller only tests len>0.
func l7DNSDomainNames(rules []dnsAllowRule) []string {
	out := make([]string, 0, len(rules))
	for _, r := range rules {
		out = append(out, r.domain)
	}
	return out
}

// mergeAllowOutWithL7 combines the non-L7 base entries with the L7 entries.
// When the same LPM key appears in both, the L7 version's flags and port set
// win, and the merged entry is also marked netPolicyFlagL3Allowed so
// expandAllowOutEntry emits the plain /32 any-port row alongside the L7 /58
// rows — otherwise an L7 rule would silently narrow a same-host plain
// allow_out to only the rule's ports. (Domain hosts get the same treatment in
// mergeDNSAllowRules.)
func mergeAllowOutWithL7(base, l7 []allowOutPolicyEntry) []allowOutPolicyEntry {
	if len(l7) == 0 {
		return base
	}
	byKey := make(map[lpmKey]int, len(base)+len(l7))
	out := make([]allowOutPolicyEntry, 0, len(base)+len(l7))
	for _, e := range base {
		byKey[e.key] = len(out)
		out = append(out, e)
	}
	for _, e := range l7 {
		if idx, ok := byKey[e.key]; ok {
			out[idx].flags |= e.flags | netPolicyFlagL3Allowed
			out[idx].ports = e.ports
			continue
		}
		byKey[e.key] = len(out)
		out = append(out, e)
	}
	return out
}

// mergeDNSAllowRules combines the non-L7 domain rules with the L7 domain rules.
// Same-key entries merge flags (OR) and adopt the L7 rule's port set. The
// netPolicyFlagL3Allowed marker (plain-L3 + L7 coexistence) is applied
// separately by markL3AllowedByPlainCover, which handles both the exact
// same-host case and a leading-"*." wildcard allow_out covering the L7 host.
func mergeDNSAllowRules(base, l7 []dnsAllowRule) []dnsAllowRule {
	if len(l7) == 0 {
		return base
	}
	byKey := make(map[dnsAllowKey]int, len(base)+len(l7))
	out := make([]dnsAllowRule, 0, len(base)+len(l7))
	for _, r := range base {
		byKey[r.key] = len(out)
		out = append(out, r)
	}
	for _, r := range l7 {
		if idx, ok := byKey[r.key]; ok {
			out[idx].value.Flags |= r.value.Flags
			out[idx].value.PortCount = r.value.PortCount
			out[idx].value.Ports = r.value.Ports
			continue
		}
		byKey[r.key] = len(out)
		out = append(out, r)
	}
	return out
}

// markL3AllowedByPlainCover sets netPolicyFlagL3Allowed on each L7 dns_allow
// rule whose host is also covered by a plain (non-L7) allow_out domain. This
// is what lets a host keep its plain /32 L3 access (SNAT on non-rule ports)
// alongside the L7 /58 interception on the rule's ports — both when the host
// appears verbatim in allow_out and when a leading-"*." wildcard covers it
// (the exact rule otherwise shadows the wildcard in the DNS LPM match, which
// would silently deny the host's non-rule ports under deny-all).
//
// Cover detection runs through the same domainRuleSet the DNS learner uses, so
// "exact vs *.base, case-insensitive, trailing dot ignored, apex excluded" has
// exactly one implementation in the package.
func markL3AllowedByPlainCover(rules []dnsAllowRule, plainDomains []string) {
	var cover *domainRuleSet
	for i := range rules {
		if rules[i].value.Flags&uint8(netPolicyFlagL7Required) == 0 {
			continue
		}
		if rules[i].value.Flags&uint8(netPolicyFlagL3Allowed) != 0 {
			continue
		}
		if cover == nil {
			cover = buildPlainDomainRuleSet(plainDomains)
		}
		if cover.lookup(rules[i].domain) != nil {
			rules[i].value.Flags |= uint8(netPolicyFlagL3Allowed)
		}
	}
}

func appendDenyOutPolicyEntries(dst, src []denyOutPolicyEntry) []denyOutPolicyEntry {
	if len(src) == 0 {
		return dst
	}
	seen := make(map[lpmKey]struct{}, len(dst)+len(src))
	for _, entry := range dst {
		seen[entry.key] = struct{}{}
	}
	for _, entry := range src {
		if _, ok := seen[entry.key]; ok {
			continue
		}
		seen[entry.key] = struct{}{}
		dst = append(dst, entry)
	}
	return dst
}

func effectiveDenyOutEntriesForReplace(plan *netPolicyPlan) []denyOutPolicyEntry {
	if plan == nil {
		return nil
	}
	entries := make([]denyOutPolicyEntry, len(plan.denyOutEntries), len(plan.denyOutEntries)+len(alwaysDeniedSandboxEntries))
	copy(entries, plan.denyOutEntries)
	return appendDenyOutPolicyEntries(entries, alwaysDeniedSandboxEntries)
}

// expandedAllowOutEntryCount returns the number of allow_out_v3 inner-map
// entries a plan occupies: one per plain (non-L7) allow, and
// len(ports) per L7 rule — or the default {80, 443} set when the L7 rule has
// no explicit ports. The inner LPM trie is bounded by maxNetPolicyEntries, so
// budget validation must use this expanded count, not len(allowOutEntries)
// (which counts one per host and undercounts multi-port L7 rules, letting
// population overflow mid-write with E2BIG and leave a half-populated map).
func expandedAllowOutEntryCount(entries []allowOutPolicyEntry) int {
	defaultPorts := len(expandDefaultPortSet())
	total := 0
	for _, e := range entries {
		if e.flags&netPolicyFlagL7Required != 0 {
			n := len(e.ports)
			if n == 0 {
				n = defaultPorts
			}
			if e.flags&netPolicyFlagL3Allowed != 0 {
				// The host also gets a plain /32 any-port entry (coexistence).
				n++
			}
			total += n
			continue
		}
		total++
	}
	return total
}

func validateNetPolicyPlan(plan *netPolicyPlan) error {
	allowRows := expandedAllowOutEntryCount(plan.allowOutEntries) + portRuleRowCount(plan.allowOutPortEntries)
	if err := validateNetPolicyEntryCount("network.allow_out_v3", allowRows, maxNetPolicyEntries); err != nil {
		return err
	}
	if err := validateNetPolicyEntryCount("network.dns_allow", dnsAllowEntryCount(plan), maxDNSAllowDomains); err != nil {
		return err
	}
	return validateNetPolicyEntryCount("network.deny_out", len(effectiveDenyOutEntriesForReplace(plan)), maxNetPolicyEntries)
}

// dnsAllowEntryCount is the number of dns_allow_v2 entries a plan occupies:
// its plain/L7 domain rules plus one tracking entry per port-ruled domain
// that has no plain/L7 rule of its own.
func dnsAllowEntryCount(plan *netPolicyPlan) int {
	n := len(plan.dnsAllowRules)
	seen := make(map[string]struct{}, n)
	for _, r := range plan.dnsAllowRules {
		seen[normalizeQName(r.domain)] = struct{}{}
	}
	for _, r := range plan.dnsPortRules {
		if _, ok := seen[r.domain]; !ok {
			n++
		}
	}
	return n
}

func validateNetPolicyEntryCounts(allowOutCIDRs, l7AllowOutCIDRs, dnsAllowDomains, l7DNSAllowDomains, denyOut []string) error {
	if count, err := countUniqueLPMEntries(allowOutCIDRs, l7AllowOutCIDRs); err != nil {
		return err
	} else if err := validateNetPolicyEntryCount("network.allow_out_v3", count, maxNetPolicyEntries); err != nil {
		return err
	}

	if count, err := countUniqueDNSAllowEntries(dnsAllowDomains, l7DNSAllowDomains); err != nil {
		return err
	} else if err := validateNetPolicyEntryCount("network.dns_allow", count, maxDNSAllowDomains); err != nil {
		return err
	}

	if count, err := countUniqueLPMEntries(denyOut); err != nil {
		return err
	} else if err := validateNetPolicyEntryCount("network.deny_out", count, maxNetPolicyEntries); err != nil {
		return err
	}

	return nil
}

func countUniqueLPMEntries(groups ...[]string) (int, error) {
	seen := make(map[lpmKey]struct{})
	for _, group := range groups {
		for _, cidr := range group {
			key, err := parseCIDR(cidr)
			if err != nil {
				return 0, err
			}
			seen[key] = struct{}{}
		}
	}
	return len(seen), nil
}

func countUniqueDNSAllowEntries(groups ...[]string) (int, error) {
	seen := make(map[dnsAllowKey]struct{})
	for _, group := range groups {
		for _, domain := range group {
			key, _, err := makeDNSAllowRule(domain, 0)
			if err != nil {
				return 0, err
			}
			seen[key] = struct{}{}
		}
	}
	return len(seen), nil
}

func validateNetPolicyEntryCount(field string, count int, maxEntries int) error {
	if count <= maxEntries {
		return nil
	}
	return fmt.Errorf("%s exceeds maximum entries: got %d, max %d", field, count, maxEntries) //nolint:err113
}

func dnsPolicyFlagsForDomains(allowDomains, l7Domains []string) uint8 {
	if len(allowDomains)+len(l7Domains) == 0 {
		return 0
	}
	return dnsPolicyFlagLearningEnabled
}

func dnsPolicyLearningEnabled(flags uint8) bool {
	return flags&uint8(dnsPolicyFlagLearningEnabled) != 0
}

func setDNSPolicyFlags(ifindex uint32, flags uint8) error {
	m, err := loadPinnedMap(MapNameIfindexToMVMMetadata)
	if err != nil {
		return err
	}
	defer m.Close()

	var meta mvmMetadata
	if err := m.Lookup(&ifindex, &meta); err != nil {
		return fmt.Errorf("map.Lookup failed: %w, name: %s", err, MapNameIfindexToMVMMetadata)
	}
	if meta.DNSPolicyFlags == flags {
		return nil
	}
	meta.DNSPolicyFlags = flags
	if err := m.Update(&ifindex, &meta, ebpf.UpdateAny); err != nil {
		return fmt.Errorf("map.Update failed: %w, name: %s", err, MapNameIfindexToMVMMetadata)
	}
	return nil
}

// splitAllowOutTargets separates user-facing allow_out targets into IPv4/CIDR
// entries for allow_out_v3, DNS names for dns_allow_v2, and port-scoped
// entries ("<host>:<port>:tcp|udp", "<host>:icmp", see port_rules.go).
func splitAllowOutTargets(targets []string) ([]string, []string, []portTarget, error) {
	cidrs := make([]string, 0, len(targets))
	domains := make([]string, 0, len(targets))
	var ports []portTarget
	for _, rawTarget := range targets {
		target := strings.TrimSpace(rawTarget)
		if target == "" {
			return nil, nil, nil, fmt.Errorf("invalid allow_out target: empty") //nolint:err113
		}
		if isPortScopedTarget(target) {
			pt, err := parsePortScopedTarget(target)
			if err != nil {
				return nil, nil, nil, err
			}
			ports = append(ports, pt)
			continue
		}
		if isIPv4Target(target) {
			cidrs = append(cidrs, target)
			continue
		}
		if strings.Contains(target, "/") {
			return nil, nil, nil, fmt.Errorf("invalid allow_out CIDR target: %s", target) //nolint:err113
		}
		if net.ParseIP(target) != nil || isDottedDecimalLikeTarget(target) {
			return nil, nil, nil, fmt.Errorf("unsupported allow_out IP target: %s", target) //nolint:err113
		}
		if !IsAllowOutDomainTarget(target) {
			return nil, nil, nil, fmt.Errorf("invalid allow_out domain target: %s", target) //nolint:err113
		}
		domains = append(domains, target)
	}
	return cidrs, domains, ports, nil
}

func isIPv4Target(target string) bool {
	if strings.Contains(target, "/") {
		ip, _, err := net.ParseCIDR(target)
		return err == nil && ip.To4() != nil
	}
	ip := net.ParseIP(target)
	return ip != nil && ip.To4() != nil
}

func isDottedDecimalLikeTarget(target string) bool {
	parts := strings.Split(strings.TrimSuffix(target, "."), ".")
	if len(parts) != net.IPv4len {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, ch := range part {
			if ch < '0' || ch > '9' {
				return false
			}
		}
	}
	return true
}

// IsAllowOutDomainTarget reports whether an allow_out target is installed as a
// dns_allow_v2 domain rule rather than an allow_out_v3 CIDR.
//
// IP and CIDR literals take precedence, exactly as splitAllowOutTargets decides
// it: isDNSAllowTarget() alone accepts an all-numeric name like "10.0.0.1"
// because digits are valid DNS label characters, so asking it directly reports a
// bare IPv4 literal as a domain. Callers outside this package need the install
// decision, not the name-shape check, so this is the one they get.
//
// A port-scoped entry ("<domain>:<port>:tcp", "<domain>:icmp") is a domain
// target too: it needs DNS learning to resolve its addresses.
func IsAllowOutDomainTarget(target string) bool {
	target = strings.TrimSpace(target)
	if isPortScopedTarget(target) {
		pt, err := parsePortScopedTarget(target)
		return err == nil && pt.domain != ""
	}
	if target == "" || isIPv4Target(target) || strings.Contains(target, "/") {
		return false
	}
	if net.ParseIP(target) != nil || isDottedDecimalLikeTarget(target) {
		return false
	}
	return isDNSAllowTarget(target)
}

func isDNSAllowTarget(target string) bool {
	domain := strings.ToLower(strings.TrimSuffix(target, "."))
	if strings.HasPrefix(domain, "*.") {
		domain = domain[2:]
	} else if strings.Contains(domain, "*") {
		return false
	}
	if domain == "" || len(domain) >= maxDNSNameLen-1 {
		return false
	}
	return isValidDNSDomainName(domain)
}

func isValidDNSDomainName(domain string) bool {
	labels := strings.Split(domain, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 {
			return false
		}
		for i, ch := range label {
			isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')
			if !isAlphaNum && ch != '-' {
				return false
			}
			if ch == '-' && (i == 0 || i == len(label)-1) {
				return false
			}
		}
	}
	return true
}

func populateDenyOutInner(inner *ebpf.Map, entries []denyOutPolicyEntry) error {
	val := uint32(netPolicyValueStatic)
	for _, entry := range entries {
		if err := inner.Update(&entry.key, &val, ebpf.UpdateAny); err != nil {
			return fmt.Errorf("inner map update failed: %w, cidr: %s", err, entry.source)
		}
	}
	return nil
}

// allowOutRow is one inner-map row a plan entry occupies.
//
// There is deliberately no "merge with whatever is installed" marker here any
// more. That existed because the BPF learner was a second, invisible writer of
// the same keys, so the static path had to look the live map up before writing.
// NetPolicyManager now computes the desired value from both sources
// (computeEffective) and writes it outright.
type allowOutRow struct {
	key lpmKeyV3
	val netPolicyValueV3
}

// expandAllowOutEntry materialises the rows one entry occupies: an L7 entry
// becomes one exact (ip, port, TCP)/58 row per (port, scheme) tuple (see
// l7_rows.go) — an empty port set means the default {80/http, 443/https} —
// plus, when the host is also in plain allow_out (netPolicyFlagL3Allowed), the
// any-port row that keeps L3 access on every other port and protocol. A plain
// entry is a single any-port row.
//
// Shared by the static and the DNS-learned paths (see learnedAllowOutRows), so
// a learned row and a static row for the same host can never expand to
// different key sets. This is the same shape the retired BPF helper
// dns_learn_response_ip produced.
func expandAllowOutEntry(entry allowOutPolicyEntry) []allowOutRow {
	plainRow := func(flags uint8) allowOutRow {
		return allowOutRow{
			key: lpmKeyV3{Prefixlen: entry.key.Prefixlen, IP: entry.key.IP},
			val: netPolicyValueV3{Flags: flags, KeyPrefixlen: uint8(entry.key.Prefixlen)},
		}
	}
	if entry.flags&netPolicyFlagL7Required == 0 {
		return []allowOutRow{plainRow(entry.flags)}
	}

	ports := entry.ports
	if len(ports) == 0 {
		ports = expandDefaultPortSet()
	}
	rows := make([]allowOutRow, 0, len(ports)+1)
	for _, p := range ports {
		rows = append(rows, l7Row(entry.key.IP, entry.flags, p))
	}
	if entry.flags&netPolicyFlagL3Allowed != 0 {
		// The L7 rows win for the rule's TCP ports (longest prefix); this one
		// covers every other port and protocol via plain SNAT. Strip the
		// marker bits so it reads as a plain allow.
		rows = append(rows, plainRow(entry.flags&^(netPolicyFlagL7Required|netPolicyFlagL3Allowed)))
	}
	return rows
}

// netPolicyValueV3Expired reports whether a v3 allow entry is a dynamic
// entry whose DNS-learned TTL has expired. Static entries have ExpiresAtNS
// set to 0.
func netPolicyValueV3Expired(value netPolicyValueV3, now uint64) bool {
	return value.ExpiresAtNS != 0 && value.ExpiresAtNS <= now
}

// UpdateTAPDevicePolicy converges an already-registered TAP's egress policy on
// opts, then bumps the sandbox's policy generation so the datapath re-evaluates
// established flows.
//
// Create, recovery and update are the same operation — "install this plan" —
// and all three route through NetPolicyManager.applyUpdate, which diffs the
// desired state against its mirrors and issues only the required per-row
// writes. Neither a flush-and-refill nor an inner-map swap is needed: the
// former would blank the policy for as long as the refill takes, and the
// latter would defeat the HashOfMaps inner cache and pay a synchronize_rcu().
//
// The generation bump is last, and it belongs here rather than inside the
// manager. A failure before it leaves established flows on their cached
// verdict instead of judging them against a half-applied map, and because a
// revoked flow is deleted outright, a premature bump could retire flows the
// finished policy would have allowed. Keeping it out of the manager also means
// the DNS-learning path structurally cannot reach it: a bump at DNS rates
// would force every flow on the node to re-evaluate continuously.
//
// Nothing is rolled back on failure. The diff is idempotent, so replaying the
// same request converges; and the caller's durable state is only written after
// this returns, so a restart re-applies the previous policy in full.
func UpdateTAPDevicePolicy(ifindex uint32, opts MVMOptions) error {
	if err := applyPolicyPlan(ifindex, opts); err != nil {
		return err
	}
	return bumpPolicyVersion(ifindex)
}

// ConvergeAndBumpPolicyVersion rewrites leftover /56 and /48 L7 rows to /58
// when they are still present, then advances policy_version so established
// flows restamp. Call only after the new TAP program is attached.
//
// GetNetPolicyManager already reconciles on first load. A second no-op
// converge is skipped when the live maps are already on /58. The bump
// itself runs only when that first-load path or this call rewrote leftover
// L7 rows: already-current sandboxes keep their cached l3_fallback until
// a later policy change.
func ConvergeAndBumpPolicyVersion(ifindex uint32) error {
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		return err
	}
	legacy, err := liveHasLegacyL7Rows(ifindex)
	if err != nil {
		return fmt.Errorf("inspect TAP L7 rows: %w", err)
	}
	if legacy {
		if err := mgr.apply(func(*PolicySnapshot) error { return nil }); err != nil {
			return fmt.Errorf("converge TAP policy: %w", err)
		}
	}
	rewritten := mgr.takeLegacyL7Rewritten()
	if legacy || rewritten {
		return bumpPolicyVersion(ifindex)
	}
	return nil
}

func liveHasLegacyL7Rows(ifindex uint32) (bool, error) {
	rows, err := dumpAllowOutMirror(ifindex)
	if err != nil {
		return false, err
	}
	for _, e := range rows {
		if isL7AllowRow(e) && e.Prefixlen != l7RowPrefixlen {
			return true, nil
		}
	}
	return false, nil
}

// applyPolicyPlan validates opts and installs the resulting plan through the
// per-sandbox manager. Shared by every control-plane path; a rejected plan
// must leave both the L3 maps and the caller's L7 push untouched, so the plan
// is built before anything is written.
func applyPolicyPlan(ifindex uint32, opts MVMOptions) error {
	plan, err := buildNetPolicyPlan(opts)
	if err != nil {
		return err
	}
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		return err
	}
	if err := mgr.applyUpdate(plan); err != nil {
		return fmt.Errorf("apply net policy failed: %w", err)
	}
	return setDNSPolicyFlags(ifindex, plan.dnsPolicyFlags)
}

// bumpPolicyVersion advances the sandbox's policy generation. Every established
// flow compares its cached copy against this value on the next packet, so this
// is what makes an update reach traffic that already exists.
func bumpPolicyVersion(ifindex uint32) error {
	m, err := loadPinnedMap(MapNameIfindexToMVMMetadata)
	if err != nil {
		return err
	}
	defer m.Close()

	var meta mvmMetadata
	if err := m.Lookup(&ifindex, &meta); err != nil {
		return fmt.Errorf("map.Lookup failed: %w, name: %s", err, MapNameIfindexToMVMMetadata)
	}
	meta.PolicyVersion++
	if err := m.Update(&ifindex, &meta, ebpf.UpdateAny); err != nil {
		return fmt.Errorf("map.Update failed: %w, name: %s", err, MapNameIfindexToMVMMetadata)
	}
	return nil
}

// applyNetPolicy configures egress network policy for the given ifindex
// based on MVMOptions.
//
// Rules:
//   - AllowOut IP/CIDR targets are inserted into allow_out_v3 inner map.
//   - L7AllowOut IP/CIDR targets are inserted into allow_out_v3 with the L7 flag.
//   - AllowOut domain targets are inserted into dns_allow_v2 inner map.
//   - L7AllowOut domain targets are inserted into dns_allow_v2 with the L7 flag.
//   - Default private/link-local DenyOut ranges are always part of the
//     effective deny set, so a plan that names none still keeps them.
//   - AllowInternetAccess=false: DenyOut is set to "0.0.0.0/0" (deny all).
//
// This is the sandbox-create path. It differs from UpdateTAPDevicePolicy only
// in that it does not bump the policy generation: there are no established
// flows to re-judge yet.
func applyNetPolicy(ifindex uint32, opts MVMOptions) error {
	return applyPolicyPlan(ifindex, opts)
}

// replaceNetPolicy replaces all configured egress policy for an ifindex. Used
// by TAP upsert/recovery paths so policy entries the control plane dropped do
// not survive a Cubelet restart.
//
// Identical to applyNetPolicy now that the manager owns the desired state: the
// diff removes whatever the new plan no longer names, which is what the old
// flush-then-refill was for — without its window of blanked policy.
func replaceNetPolicy(ifindex uint32, opts MVMOptions) error {
	return applyPolicyPlan(ifindex, opts)
}
