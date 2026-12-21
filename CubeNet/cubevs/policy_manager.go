// Per-sandbox network policy manager.
//
// NetPolicyManager is the single writer to allow_out_v3[ifindex] and
// deny_out[ifindex] inner maps. Control-plane updates go through applyUpdate()
// (one mutex, diff against live map contents, one persist).
//
// State is persisted as JSON in /dev/shm/cubevs/netpolicy/<ifindex>.json. On
// process restart load() restores the snapshot and reconcile() diffs the
// desired state against the live BPF maps.
package cubevs

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/cilium/ebpf"
)

const policySnapshotSchemaV1 uint32 = 1

var errNetPolicyManagerRemoved = errors.New("net policy manager was removed")

var (
	policySnapshotDirMu sync.Mutex
	policySnapshotDir   = "/dev/shm/cubevs/netpolicy"
)

// SetPolicySnapshotDir overrides the location of per-sandbox JSON snapshots.
// Intended for tests; production code should use the default.
func SetPolicySnapshotDir(dir string) {
	policySnapshotDirMu.Lock()
	defer policySnapshotDirMu.Unlock()
	policySnapshotDir = dir
}

func currentPolicySnapshotDir() string {
	policySnapshotDirMu.Lock()
	defer policySnapshotDirMu.Unlock()
	return policySnapshotDir
}

func policySnapshotPath(ifindex uint32) string {
	return filepath.Join(currentPolicySnapshotDir(), fmt.Sprintf("%d.json", ifindex))
}

// ---------------------------------------------------------------------------
// JSON schema
// ---------------------------------------------------------------------------

// L7Port is one (port, scheme) tuple in host byte order.
type L7Port struct {
	Port   uint16 `json:"port"`
	Scheme uint8  `json:"scheme"`
}

// AllowOutRule is a JSON-serialisable static allow_out_v3 rule.
type AllowOutRule struct {
	CIDR  string   `json:"cidr"`
	Flags uint8    `json:"flags,omitempty"`
	Ports []L7Port `json:"ports,omitempty"`
}

// DenyOutRule is a JSON-serialisable deny_out rule.
type DenyOutRule struct {
	CIDR string `json:"cidr"`
}

type allowMirrorEntry struct {
	IP        string `json:"ip"`
	Prefixlen uint32 `json:"prefixlen"`
	Port      uint16 `json:"port,omitempty"`
	Proto     uint8  `json:"proto,omitempty"`
	Flags     uint8  `json:"flags,omitempty"`
	Scheme    uint8  `json:"scheme,omitempty"`
}

type denyMirrorEntry struct {
	CIDR string `json:"cidr"`
}

// PolicySnapshot is the JSON-serialized per-sandbox static policy state.
type PolicySnapshot struct {
	SchemaVersion uint32 `json:"schema_version"`
	Ifindex       uint32 `json:"ifindex"`
	Generation    uint64 `json:"generation"`
	UpdatedAtNs   uint64 `json:"updated_at_ns"`

	AllowOut            []AllowOutRule     `json:"allow_out,omitempty"`
	DenyOut             []DenyOutRule      `json:"deny_out,omitempty"`
	AllowOutPorts       []AllowOutPortRule `json:"allow_out_ports,omitempty"`
	PortRulesGeneration uint64             `json:"port_rules_generation,omitempty"`
	L7SteerPorts        []L7Port           `json:"l7_steer_ports,omitempty"`
	L7SteerGeneration   uint64             `json:"l7_steer_generation,omitempty"`

	AllowMirror []allowMirrorEntry `json:"allow_mirror,omitempty"`
	DenyMirror  []denyMirrorEntry  `json:"deny_mirror,omitempty"`

	Extra map[string]json.RawMessage `json:"-"`
}

func newEmptySnapshot(ifindex uint32) *PolicySnapshot {
	return &PolicySnapshot{
		SchemaVersion: policySnapshotSchemaV1,
		Ifindex:       ifindex,
	}
}

// ---------------------------------------------------------------------------
// Manager and registry
// ---------------------------------------------------------------------------

type NetPolicyManager struct {
	ifindex uint32
	path    string

	mu      sync.Mutex
	snap    *PolicySnapshot
	removed bool
}

var (
	managerRegistryMu sync.Mutex
	managerRegistry   = map[uint32]*NetPolicyManager{}
	managerInit       = map[uint32]chan struct{}{}
)

func GetNetPolicyManager(ifindex uint32) (*NetPolicyManager, error) {
	return getNetPolicyManager(ifindex, true)
}

func getNetPolicyManager(ifindex uint32, restore bool) (*NetPolicyManager, error) {
	for {
		managerRegistryMu.Lock()
		if m, ok := managerRegistry[ifindex]; ok {
			managerRegistryMu.Unlock()
			return m, nil
		}
		if wait, loading := managerInit[ifindex]; loading {
			managerRegistryMu.Unlock()
			<-wait
			continue
		}
		wait := make(chan struct{})
		managerInit[ifindex] = wait
		managerRegistryMu.Unlock()

		m := &NetPolicyManager{
			ifindex: ifindex,
			path:    policySnapshotPath(ifindex),
		}
		if err := m.load(); err != nil {
			m.mu.Lock()
			m.snap = newEmptySnapshot(ifindex)
			m.mu.Unlock()
		}
		var err error
		if restore {
			err = m.reconcile()
		}

		managerRegistryMu.Lock()
		if err == nil {
			managerRegistry[ifindex] = m
		}
		delete(managerInit, ifindex)
		close(wait)
		managerRegistryMu.Unlock()
		if err != nil {
			return nil, err
		}
		return m, nil
	}
}

func beginRemoveNetPolicyManager(ifindex uint32) func() {
	for {
		managerRegistryMu.Lock()
		if wait, busy := managerInit[ifindex]; busy {
			managerRegistryMu.Unlock()
			<-wait
			continue
		}
		wait := make(chan struct{})
		managerInit[ifindex] = wait
		m := managerRegistry[ifindex]
		delete(managerRegistry, ifindex)
		managerRegistryMu.Unlock()

		if m != nil {
			m.mu.Lock()
			m.removed = true
			m.mu.Unlock()
		}
		_ = os.Remove(policySnapshotPath(ifindex))

		return func() {
			managerRegistryMu.Lock()
			delete(managerInit, ifindex)
			close(wait)
			managerRegistryMu.Unlock()
		}
	}
}

func clearNetPolicyManagersForTest() {
	managerRegistryMu.Lock()
	managerRegistry = map[uint32]*NetPolicyManager{}
	managerRegistryMu.Unlock()
}

// ---------------------------------------------------------------------------
// Snapshot JSON marshal / unmarshal (preserving unknown Extra fields)
// ---------------------------------------------------------------------------

var knownSnapshotFields = map[string]struct{}{
	"schema_version":        {},
	"ifindex":               {},
	"generation":            {},
	"updated_at_ns":         {},
	"allow_out":             {},
	"deny_out":              {},
	"allow_out_ports":       {},
	"port_rules_generation": {},
	"l7_steer_ports":        {},
	"l7_steer_generation":   {},
	"allow_mirror":          {},
	"deny_mirror":           {},
	// Retired DNS-learning fields are known but no longer decoded. Do not
	// carry them forward as opaque extensions on every policy rewrite.
	"domain_rules":      {},
	"domain_port_rules": {},
	"dynamic_learned":   {},
	"adopted_dynamic":   {},
	"dns_mirror":        {},
}

func (s *PolicySnapshot) MarshalJSON() ([]byte, error) {
	type alias PolicySnapshot
	base, err := json.Marshal((*alias)(s))
	if err != nil {
		return nil, err
	}
	if len(s.Extra) == 0 {
		return base, nil
	}
	var merged map[string]json.RawMessage
	if err := json.Unmarshal(base, &merged); err != nil {
		return nil, err
	}
	for k, v := range s.Extra {
		if _, known := knownSnapshotFields[k]; !known {
			merged[k] = v
		}
	}
	return json.Marshal(merged)
}

func (s *PolicySnapshot) UnmarshalJSON(data []byte) error {
	type alias PolicySnapshot
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*s = PolicySnapshot(a)

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for k, v := range raw {
		if _, known := knownSnapshotFields[k]; !known {
			if s.Extra == nil {
				s.Extra = map[string]json.RawMessage{}
			}
			s.Extra[k] = v
		}
	}
	return nil
}

func (m *NetPolicyManager) load() error {
	data, err := os.ReadFile(m.path)
	if err != nil {
		return err
	}
	var snap PolicySnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return err
	}
	if snap.SchemaVersion != policySnapshotSchemaV1 {
		return fmt.Errorf("unsupported policy snapshot schema version %d", snap.SchemaVersion) //nolint:err113
	}
	if snap.Ifindex != 0 && snap.Ifindex != m.ifindex {
		return fmt.Errorf("snapshot ifindex mismatch: got %d, want %d", snap.Ifindex, m.ifindex) //nolint:err113
	}
	snap.Ifindex = m.ifindex
	if snap.PortRulesGeneration != snap.Generation {
		snap.AllowOutPorts = nil
	}
	// Older writers preserve unknown JSON fields even when they replace
	// the policy. Never restore steering carried over from that generation.
	if snap.L7SteerGeneration != snap.Generation {
		snap.L7SteerPorts = nil
	}
	m.mu.Lock()
	m.snap = &snap
	m.mu.Unlock()
	return nil
}

func (m *NetPolicyManager) persistLocked() error {
	if m.path == "" {
		return nil
	}
	dir := filepath.Dir(m.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(m.snap)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".netpolicy-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, m.path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// Desired state computation & diffing
// ---------------------------------------------------------------------------

type allowOutDiff struct {
	del    []lpmKeyV3
	upsert []allowOutRow
}

type denyOutDiff struct {
	del    []lpmKey
	upsert []lpmKey
}

func computeEffectiveAllowOut(snap *PolicySnapshot) map[lpmKeyV3]netPolicyValueV3 {
	desired := map[lpmKeyV3]netPolicyValueV3{}

	for _, r := range snap.AllowOut {
		key, err := parseAllowCIDR(r.CIDR)
		if err != nil || r.Flags&netPolicyFlagL7Sentinel != 0 {
			continue
		}
		entry := allowOutPolicyEntry{
			key:    key,
			flags:  r.Flags,
			ports:  portsToL7Entries(r.Ports),
			source: r.CIDR,
		}
		for _, row := range expandAllowOutEntry(entry) {
			desired[row.key] = row.val
		}
	}

	for _, pr := range snap.AllowOutPorts {
		ip := net.ParseIP(pr.IP)
		if ip == nil || ip.To4() == nil || ip.IsUnspecified() {
			continue
		}
		for _, row := range portRuleRows(ipToUint32(ip), portRulesFromJSON(pr.Ports)) {
			if prev, exists := desired[row.key]; exists && prev.Flags&netPolicyFlagL7Required != 0 {
				continue
			}
			desired[row.key] = row.val
		}
	}

	for _, p := range portsToL7Entries(snap.L7SteerPorts) {
		row := l7Row(0, netPolicyFlagL7Required|netPolicyFlagL7Sentinel, p)
		desired[row.key] = row.val
	}
	return desired
}

func computeEffectiveDenyOut(snap *PolicySnapshot) map[lpmKey]struct{} {
	desired := make(map[lpmKey]struct{}, len(snap.DenyOut)+len(alwaysDeniedSandboxEntries))
	for _, r := range snap.DenyOut {
		key, err := parseCIDR(r.CIDR)
		if err != nil {
			continue
		}
		desired[key] = struct{}{}
	}
	for _, e := range alwaysDeniedSandboxEntries {
		desired[e.key] = struct{}{}
	}
	return desired
}

func diffAllowOut(prev, next map[lpmKeyV3]netPolicyValueV3) allowOutDiff {
	var d allowOutDiff
	for k := range prev {
		if _, ok := next[k]; !ok {
			d.del = append(d.del, k)
		}
	}
	for k, nv := range next {
		pv, ok := prev[k]
		if !ok || pv != nv {
			d.upsert = append(d.upsert, allowOutRow{key: k, val: nv})
		}
	}
	// Install inspection before a plain grant can cover the same traffic.
	sort.Slice(d.upsert, func(i, j int) bool {
		a, b := d.upsert[i], d.upsert[j]
		if a.key.Prefixlen != b.key.Prefixlen {
			return a.key.Prefixlen > b.key.Prefixlen
		}
		return a.val.Flags&netPolicyFlagL7Required > b.val.Flags&netPolicyFlagL7Required
	})
	return d
}

func diffDenyOut(prev, next map[lpmKey]struct{}) denyOutDiff {
	var d denyOutDiff
	for k := range prev {
		if _, ok := next[k]; !ok {
			d.del = append(d.del, k)
		}
	}
	for k := range next {
		if _, ok := prev[k]; !ok {
			d.upsert = append(d.upsert, k)
		}
	}
	return d
}

func allowOutMapToMirror(m map[lpmKeyV3]netPolicyValueV3) []allowMirrorEntry {
	if len(m) == 0 {
		return nil
	}
	out := make([]allowMirrorEntry, 0, len(m))
	for k, v := range m {
		out = append(out, allowMirrorEntry{
			IP:        uint32ToIP(k.IP).String(),
			Prefixlen: k.Prefixlen,
			Port:      ntohsPort(k.Port),
			Proto:     k.Proto,
			Flags:     v.Flags,
			Scheme:    v.Scheme,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IP != out[j].IP {
			return out[i].IP < out[j].IP
		}
		if out[i].Prefixlen != out[j].Prefixlen {
			return out[i].Prefixlen < out[j].Prefixlen
		}
		if out[i].Port != out[j].Port {
			return out[i].Port < out[j].Port
		}
		return out[i].Proto < out[j].Proto
	})
	return out
}

func denyOutMapToMirror(m map[lpmKey]struct{}) []denyMirrorEntry {
	if len(m) == 0 {
		return nil
	}
	out := make([]denyMirrorEntry, 0, len(m))
	for k := range m {
		out = append(out, denyMirrorEntry{
			CIDR: fmt.Sprintf("%s/%d", uint32ToIP(k.IP).String(), k.Prefixlen),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CIDR < out[j].CIDR })
	return out
}

// ---------------------------------------------------------------------------
// BPF map access & reconciliation
// ---------------------------------------------------------------------------

type netPolicyInnerMaps struct {
	allowInner *ebpf.Map
	denyInner  *ebpf.Map
}

func (m *NetPolicyManager) acquireInners() (netPolicyInnerMaps, error) {
	allowOuter, err := loadPinnedMap(MapNameAllowOutV3)
	if err != nil {
		return netPolicyInnerMaps{}, err
	}
	defer allowOuter.Close()
	allowInner, err := acquireInnerMap(allowOuter, m.ifindex, MapNameAllowOutV3, newInnerAllowOutMap)
	if err != nil {
		return netPolicyInnerMaps{}, err
	}

	denyOuter, err := loadPinnedMap(MapNameDenyOut)
	if err != nil {
		return netPolicyInnerMaps{}, err
	}
	defer denyOuter.Close()
	denyInner, err := acquireInnerMap(denyOuter, m.ifindex, MapNameDenyOut, newInnerLPMMap)
	if err != nil {
		return netPolicyInnerMaps{}, err
	}
	return netPolicyInnerMaps{allowInner: allowInner, denyInner: denyInner}, nil
}

// replaceInnerLocked builds the entire new trie off-path. Until the outer
// update succeeds, both the datapath and the cache retain the old policy.
func (m *NetPolicyManager) replaceInnerLocked(name string, create func() (*ebpf.Map, error), populate func(*ebpf.Map) error) error {
	outer, err := loadPinnedMap(name)
	if err != nil {
		return err
	}
	defer outer.Close()
	inner, err := create()
	if err != nil {
		return err
	}
	if err := populate(inner); err != nil {
		_ = inner.Close()
		return fmt.Errorf("populate replacement %s: %w", name, err)
	}
	if err := replaceCachedInner(outer, name, m.ifindex, inner); err != nil {
		_ = inner.Close()
		return err
	}
	return nil
}

func (m *NetPolicyManager) applyAllowLocked(inner *ebpf.Map, live, desired map[lpmKeyV3]netPolicyValueV3) error {
	a := diffAllowOut(live, desired)
	replacements, restUpsert := splitL7Replacements(a)
	// A full trie cannot install every replacement before removing the old
	// steering. Publish a new trie instead of temporarily losing coverage.
	space := int(inner.MaxEntries()) - len(live)
	for _, r := range replacements {
		if _, exists := live[r.key]; !exists {
			space--
		}
	}
	if space < 0 {
		return m.replaceInnerLocked(MapNameAllowOutV3, newInnerAllowOutMap, func(next *ebpf.Map) error {
			for key, value := range desired {
				if err := next.Put(key, value); err != nil {
					return err
				}
			}
			return nil
		})
	}
	for i := range replacements {
		if err := inner.Update(&replacements[i].key, &replacements[i].val, ebpf.UpdateAny); err != nil {
			return fmt.Errorf("allow_out_v3 replacement update failed: %w", err)
		}
	}

	for i := range a.del {
		if err := inner.Delete(&a.del[i]); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			return fmt.Errorf("allow_out_v3 delete failed: %w", err)
		}
	}
	for i := range restUpsert {
		if err := inner.Update(&restUpsert[i].key, &restUpsert[i].val, ebpf.UpdateAny); err != nil {
			return fmt.Errorf("allow_out_v3 update failed: %w", err)
		}
	}
	return nil
}

func readLiveAllowOut(inner *ebpf.Map) (map[lpmKeyV3]netPolicyValueV3, error) {
	out := map[lpmKeyV3]netPolicyValueV3{}
	var k lpmKeyV3
	var v netPolicyValueV3
	iter := inner.Iterate()
	for iter.Next(&k, &v) {
		out[k] = v
	}
	return out, iter.Err()
}

func readLiveDenyOut(inner *ebpf.Map) (map[lpmKey]struct{}, error) {
	out := map[lpmKey]struct{}{}
	var k lpmKey
	var v uint32
	iter := inner.Iterate()
	for iter.Next(&k, &v) {
		out[k] = struct{}{}
	}
	return out, iter.Err()
}

func (m *NetPolicyManager) reconcile() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.removed {
		return errNetPolicyManagerRemoved
	}
	if m.snap == nil || (m.snap.Generation == 0 && len(m.snap.AllowOut) == 0 && len(m.snap.DenyOut) == 0 &&
		len(m.snap.AllowOutPorts) == 0 && len(m.snap.L7SteerPorts) == 0) {
		// No desired state. Leave live policy untouched until Cubelet supplies it.
		return nil
	}
	if err := m.convergeLocked(m.snap, false); err != nil {
		return err
	}
	return m.persistLocked()
}

type policyRows struct {
	allow map[lpmKeyV3]netPolicyValueV3
	deny  map[lpmKey]struct{}
}

func (m *NetPolicyManager) convergeLocked(next *PolicySnapshot, bumpVersion bool) error {
	desired := policyRows{allow: computeEffectiveAllowOut(next), deny: computeEffectiveDenyOut(next)}
	if err := validateNetPolicyEntryCount("network.allow_out_v3", len(desired.allow), maxNetPolicyEntries); err != nil {
		return err
	}
	if err := validateNetPolicyEntryCount("network.deny_out", len(desired.deny), maxNetPolicyEntries); err != nil {
		return err
	}
	before, err := m.syncRowsLocked(desired)
	if err == nil && bumpVersion {
		// Invalidate existing sessions before any snapshot I/O.
		err = bumpPolicyVersion(m.ifindex)
	}
	if err != nil {
		if before == nil {
			return err // No writes attempted.
		}
		// A full trie may already have been swapped. Reacquire the current
		// descriptors and use the same diff path once, without recursion.
		if _, restoreErr := m.syncRowsLocked(*before); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore policy maps: %w", restoreErr))
		}
		if bumpVersion {
			// Sessions may have been created under a partially written policy.
			err = errors.Join(err, bumpPolicyVersion(m.ifindex))
		}
		return err
	}
	next.AllowMirror = allowOutMapToMirror(desired.allow)
	next.DenyMirror = denyOutMapToMirror(desired.deny)
	return nil
}

// Return the pre-write rows, including any drift and legacy TTLs that the
// persisted mirror cannot represent. A read error never starts a write.
func (m *NetPolicyManager) syncRowsLocked(desired policyRows) (*policyRows, error) {
	inners, err := m.acquireInners()
	if err != nil {
		return nil, err
	}
	liveAllow, err := readLiveAllowOut(inners.allowInner)
	if err != nil {
		return nil, fmt.Errorf("read allow_out_v3: %w", err)
	}
	liveDeny, err := readLiveDenyOut(inners.denyInner)
	if err != nil {
		return nil, fmt.Errorf("read deny_out: %w", err)
	}
	before := &policyRows{allow: liveAllow, deny: liveDeny}
	dDiff := diffDenyOut(liveDeny, desired.deny)
	// In-place deny updates need room for the union. Never delete old
	// denies to make space: publish the complete desired set atomically.
	if len(liveDeny)+len(dDiff.upsert) > int(inners.denyInner.MaxEntries()) {
		if err := m.replaceInnerLocked(MapNameDenyOut, newInnerLPMMap, func(next *ebpf.Map) error {
			for key := range desired.deny {
				if err := next.Put(key, uint32(netPolicyValueStatic)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, err // Failed swap left both original maps intact.
		}
		dDiff = denyOutDiff{}
	}
	// Close doors first: add denies before changing allows, remove them last.
	for _, key := range dDiff.upsert {
		if err := inners.denyInner.Put(key, uint32(netPolicyValueStatic)); err != nil {
			return before, fmt.Errorf("deny_out update failed: %w", err)
		}
	}
	if err := m.applyAllowLocked(inners.allowInner, liveAllow, desired.allow); err != nil {
		return before, err
	}
	for _, key := range dDiff.del {
		if err := inners.denyInner.Delete(key); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			return before, fmt.Errorf("deny_out delete failed: %w", err)
		}
	}
	return before, nil
}

func (m *NetPolicyManager) applyUpdate(plan *netPolicyPlan, bumpVersion bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.removed {
		return errNetPolicyManagerRemoved
	}
	if m.snap == nil {
		m.snap = newEmptySnapshot(m.ifindex)
	}

	nextSnap := *m.snap
	nextSnap.Generation++
	if now, err := monotonicNowNS(); err == nil {
		nextSnap.UpdatedAtNs = now
	}
	nextSnap.AllowOut = allowOutEntriesToJSON(plan.allowOutEntries)
	// V1 readers restore deny_out verbatim, without adding built-in CIDRs.
	nextSnap.DenyOut = denyOutEntriesToJSON(effectiveDenyOutEntriesForReplace(plan))
	nextSnap.AllowOutPorts = allowOutPortEntriesToJSON(plan.allowOutPortEntries)
	nextSnap.PortRulesGeneration = nextSnap.Generation
	nextSnap.L7SteerPorts = l7EntriesToPorts(plan.l7SteerPorts)
	nextSnap.L7SteerGeneration = nextSnap.Generation

	if err := m.convergeLocked(&nextSnap, bumpVersion); err != nil {
		return err
	}
	m.snap = &nextSnap
	return m.persistLocked()
}

// ---------------------------------------------------------------------------
// Conversion helpers
// ---------------------------------------------------------------------------

func portsToL7Entries(ports []L7Port) []l7PortEntry {
	if len(ports) == 0 {
		return nil
	}
	out := make([]l7PortEntry, len(ports))
	for i, p := range ports {
		out[i] = l7PortEntry{Port: htonsPort(p.Port), Scheme: p.Scheme}
	}
	return out
}

func l7EntriesToPorts(entries []l7PortEntry) []L7Port {
	if len(entries) == 0 {
		return nil
	}
	out := make([]L7Port, len(entries))
	for i, e := range entries {
		out[i] = L7Port{Port: ntohsPort(e.Port), Scheme: e.Scheme}
	}
	return out
}

func allowOutEntriesToJSON(entries []allowOutPolicyEntry) []AllowOutRule {
	if len(entries) == 0 {
		return nil
	}
	out := make([]AllowOutRule, 0, len(entries))
	for _, e := range entries {
		out = append(out, AllowOutRule{
			CIDR:  fmt.Sprintf("%s/%d", uint32ToIP(e.key.IP).String(), e.key.Prefixlen),
			Flags: e.flags,
			Ports: l7EntriesToPorts(e.ports),
		})
	}
	return out
}

func denyOutEntriesToJSON(entries []denyOutPolicyEntry) []DenyOutRule {
	if len(entries) == 0 {
		return nil
	}
	out := make([]DenyOutRule, 0, len(entries))
	for _, e := range entries {
		out = append(out, DenyOutRule{
			CIDR: fmt.Sprintf("%s/%d", uint32ToIP(e.key.IP).String(), e.key.Prefixlen),
		})
	}
	return out
}
