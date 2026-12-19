package cubevs

import (
	"encoding/json"
	"errors"
	"maps"
	"net"
	"os"
	"slices"
	"testing"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

func TestPolicySnapshotPreservesUnknownExtraFields(t *testing.T) {
	raw := `{
		"schema_version":1,"ifindex":12,"generation":3,"updated_at_ns":99,
		"port_rules_generation":3,
		"allow_out_ports":[{"ip":"192.0.2.2","ports":[{"port":65535,"proto":6}]}],
		"domain_rules":[{"domain":"keep.example.test"}],
		"domain_port_rules":[{"domain":"old.example.test","ports":[{"port":18080,"proto":6}]}],
		"dynamic_learned":{"keep.example.test":{"ips":{"198.51.100.3":{"expires_at_ns":12345}}}},
		"adopted_dynamic":[{"ip":"198.51.100.4","prefixlen":32,"expires_at_ns":12345}],
		"dns_mirror":[{"domain":"keep.example.test"}],
		"future_field":{"x":42}
	}`
	var snap PolicySnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if snap.Ifindex != 12 || snap.Generation != 3 {
		t.Fatalf("decoded=%+v", snap)
	}
	key := lpmKeyV3{Prefixlen: 56, IP: mustParseCIDRForTest(t, "192.0.2.2").IP, Port: htonsPort(65535), Proto: ipprotoTCP}
	if _, ok := computeEffectiveAllowOut(&snap)[key]; !ok {
		t.Error("V1 static port grant lost on read")
	}
	if len(snap.Extra) != 1 || string(snap.Extra["future_field"]) != `{"x":42}` {
		t.Fatalf("want only future_field in Extra, got keys %v", slices.Sorted(maps.Keys(snap.Extra)))
	}
	re, err := json.Marshal(&snap)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var round map[string]any
	if err := json.Unmarshal(re, &round); err != nil {
		t.Fatalf("Unmarshal round-trip: %v", err)
	}
	if _, ok := round["future_field"]; !ok {
		t.Fatalf("round-trip dropped future_field: %s", string(re))
	}
	var v1 struct {
		AllowOutPorts []struct {
			Ports []PortRule `json:"ports"`
		} `json:"allow_out_ports"`
	}
	if err := json.Unmarshal(re, &v1); err != nil || len(v1.AllowOutPorts) != 1 ||
		!slices.Equal(v1.AllowOutPorts[0].Ports, []PortRule{{Port: 65535, Proto: ipprotoTCP}}) {
		t.Errorf("V1 static port field lost on write: %s", re)
	}
	for _, key := range []string{"domain_rules", "domain_port_rules", "dynamic_learned", "adopted_dynamic", "dns_mirror"} {
		if _, ok := round[key]; ok {
			t.Errorf("round-trip retained retired field %q", key)
		}
	}
}

func TestSnapshotRestoresOnlyCurrentPortRules(t *testing.T) {
	m := &NetPolicyManager{ifindex: 12, path: t.TempDir() + "/12.json", snap: newEmptySnapshot(12)}
	m.snap.Generation, m.snap.PortRulesGeneration, m.snap.L7SteerGeneration = 7, 7, 7
	m.snap.AllowOut = []AllowOutRule{{CIDR: "192.0.2.1/32"}}
	m.snap.AllowOutPorts = []AllowOutPortRule{{IP: "192.0.2.2", Ports: []PortRule{
		{Port: 53, Proto: unix.IPPROTO_UDP}, {Port: 53, Proto: unix.IPPROTO_TCP},
	}}}
	m.snap.L7SteerPorts = []L7Port{{Port: 8443, Scheme: L7SchemeHTTPS}}
	want := computeEffectiveAllowOut(m.snap)
	if err := m.persistLocked(); err != nil {
		t.Fatal(err)
	}
	if err := m.load(); err != nil || len(want) != 4 || !maps.Equal(computeEffectiveAllowOut(m.snap), want) {
		t.Fatalf("static IP, TCP/UDP or steering lost on reload: %+v, %v", m.snap, err)
	}
	// An older writer can preserve unknown extension fields across a replacement.
	m.snap.Generation++
	if err := m.persistLocked(); err != nil {
		t.Fatal(err)
	}
	if err := m.load(); err != nil || len(m.snap.AllowOutPorts) != 0 || len(m.snap.L7SteerPorts) != 0 ||
		len(computeEffectiveAllowOut(m.snap)) != 1 {
		t.Fatalf("stale generation restored port grants: %+v, %v", m.snap, err)
	}
	for _, raw := range []string{`{`, `{"schema_version":999}`, `{"schema_version":1,"ifindex":13}`} {
		if err := os.WriteFile(m.path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := m.load(); err == nil {
			t.Fatalf("accepted incompatible snapshot: %s", raw)
		}
	}
}

func TestSnapshotPermissionsAndFailedRename(t *testing.T) {
	dir := t.TempDir() + "/private"
	m := &NetPolicyManager{path: dir + "/1.json", snap: newEmptySnapshot(1)}
	if err := m.persistLocked(); err != nil {
		t.Fatal(err)
	}
	for path, mode := range map[string]os.FileMode{dir: 0o700, m.path: 0o600} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("%s: expected mode %o, got %v, %v", path, mode, info, err)
		}
	}
	m.path = dir + "/blocked"
	if err := os.Mkdir(m.path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := m.persistLocked(); err == nil {
		t.Fatal("rename onto directory succeeded")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Fatalf("temporary snapshot left after failed rename: %v, %v", entries, err)
	}
}

func TestApplyAndCleanupTAPDevicePolicyWithBpffs(t *testing.T) {
	ifindex := uint32(55)
	pinPolicyMaps(t, ifindex)
	pinTAPMetadataMapsWithoutMetrics(t)

	ip := net.ParseIP("10.0.0.55")
	allow := []string{"1.2.3.4", "8.8.8.8:53:udp", "api.example.com:8443:https", "web.example.com:8080:http"}
	if err := AddTAPDevice(ifindex, ip, "sb-55", 1, MVMOptions{
		AllowInternetAccess: boolPtr(false),
		AllowOut:            &allow,
	}); err != nil {
		t.Fatalf("AddTAPDevice: %v", err)
	}
	saved := &NetPolicyManager{ifindex: ifindex, path: policySnapshotPath(ifindex)}
	if err := saved.load(); err != nil {
		t.Fatal(err)
	}
	for _, cidr := range append([]string{"0.0.0.0/0"}, alwaysDeniedSandboxCIDRs...) {
		if !slices.Contains(saved.snap.DenyOut, DenyOutRule{CIDR: cidr}) {
			t.Errorf("V1 reader would lose deny %s", cidr)
		}
	}

	allowInner := mustInner(t, MapNameAllowOutV3, ifindex)
	rows, err := readLiveAllowOut(allowInner)
	if err != nil || len(rows) != 4 {
		t.Fatalf("live allow rows=%+v err=%v", rows, err)
	}
	for port, scheme := range map[uint16]uint8{8443: L7SchemeHTTPS, 8080: L7SchemeHTTP} {
		key := lpmKeyV3{Prefixlen: 56, Port: htonsPort(port), Proto: ipprotoTCP}
		want := netPolicyValueV3{Flags: netPolicyFlagL7Sentinel | netPolicyFlagL7Required, Scheme: scheme, KeyPrefixlen: 56}
		if rows[key] != want {
			t.Fatalf("unexpected sentinel for %d: %+v", port, rows[key])
		}
	}
	metaMap, err := loadPinnedMap(MapNameIfindexToMVMMetadata)
	if err != nil {
		t.Fatalf("load metadata map: %v", err)
	}
	defer metaMap.Close()
	var meta mvmMetadata
	if err := metaMap.Lookup(&ifindex, &meta); err != nil {
		t.Fatalf("lookup mvm_meta: %v", err)
	}
	if meta.PolicyVersion != 0 || meta.DNSPolicyFlags != 0 || meta.Reserved0 != [3]byte{} || meta.Reserved != [40]byte{} {
		t.Fatalf("unexpected mvm_meta policy state: %+v", meta)
	}

	// Update policy removing domains -> L7 steer ports cleared, PolicyVersion bumped.
	allowIPOnly := []string{"1.2.3.4"}
	if err := UpdateTAPDevicePolicy(ifindex, MVMOptions{
		AllowInternetAccess: boolPtr(false),
		AllowOut:            &allowIPOnly,
	}); err != nil {
		t.Fatalf("UpdateTAPDevicePolicy: %v", err)
	}
	if err := metaMap.Lookup(&ifindex, &meta); err != nil {
		t.Fatalf("lookup mvm_meta after update: %v", err)
	}
	if rows, err := readLiveAllowOut(allowInner); err != nil || len(rows) != 1 || meta.PolicyVersion != 1 {
		t.Fatalf("after update: rows=%+v policyVer=%d err=%v", rows, meta.PolicyVersion, err)
	}
	// A restart without a usable snapshot must not erase installed static grants.
	clearNetPolicyManagersForTest()
	if err := os.Remove(policySnapshotPath(ifindex)); err != nil {
		t.Fatal(err)
	}
	if _, err := GetNetPolicyManager(ifindex); err != nil {
		t.Fatal(err)
	}
	k := lpmKeyV3{Prefixlen: 32, IP: mustParseCIDRForTest(t, "1.2.3.4/32").IP}
	var v netPolicyValueV3
	if err := allowInner.Lookup(&k, &v); err != nil {
		t.Fatalf("static row lost after restart: %v", err)
	}

	// CleanupTAPDevicePolicy flushes policy maps.
	if err := CleanupTAPDevicePolicy(ifindex); err != nil {
		t.Fatalf("CleanupTAPDevicePolicy: %v", err)
	}
	if err := allowInner.Lookup(&k, &v); !errors.Is(err, ebpf.ErrKeyNotExist) {
		t.Fatalf("allow_out_v3 entry survived cleanup: err=%v", err)
	}
	if err := applyNetPolicy(ifindex, MVMOptions{AllowOut: &[]string{"new.example"}}); err != nil {
		t.Fatal(err)
	}
	if err := mustInner(t, MapNameAllowOutV3, ifindex).Lookup(&k, &v); !errors.Is(err, ebpf.ErrKeyNotExist) {
		t.Fatalf("old grant restored on ifindex reuse: %v", err)
	}
}

func TestUpdateMigratesLearnedRowsAndRepairsDrift(t *testing.T) {
	const ifindex = uint32(73)
	pinPolicyMaps(t, ifindex)
	pinTAPMetadataMaps(t)
	if err := UpsertTAPDeviceMetadata(ifindex, net.ParseIP("10.0.0.73"), "sb-73", 7); err != nil {
		t.Fatal(err)
	}
	allow := mustInner(t, MapNameAllowOutV3, ifindex)
	deny := mustInner(t, MapNameDenyOut, ifindex)
	addr := mustParseCIDRForTest(t, "192.0.2.1").IP
	learned := lpmKeyV3{IP: addr, Prefixlen: 32}
	stale := lpmKeyV3{IP: addr, Prefixlen: 48, Port: htonsPort(443)}
	for _, k := range []lpmKeyV3{learned, stale} {
		if err := allow.Put(k, netPolicyValueV3{KeyPrefixlen: uint8(k.Prefixlen), ExpiresAtNS: 99}); err != nil {
			t.Fatal(err)
		}
	}
	// The old mirror omits the /48 and cannot distinguish an expiring /32.
	raw := `{"schema_version":1,"ifindex":73,"generation":9,"allow_mirror":[{"ip":"192.0.2.1","prefixlen":32}]}`
	if err := os.WriteFile(policySnapshotPath(ifindex), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	steer := []L7Port{{Port: 443, Scheme: L7SchemeHTTPS}}
	static := []string{"192.0.2.1"}
	opts := MVMOptions{AllowInternetAccess: boolPtr(false), AllowOut: &static, L7SteerPorts: &steer}
	sentinel := lpmKeyV3{Prefixlen: 56, Port: htonsPort(443), Proto: ipprotoTCP}
	want := map[lpmKeyV3]netPolicyValueV3{
		learned:  {KeyPrefixlen: 32},
		sentinel: {KeyPrefixlen: 56, Flags: netPolicyFlagL7Required | netPolicyFlagL7Sentinel, Scheme: L7SchemeHTTPS},
	}
	check := func() {
		t.Helper()
		if rows, err := readLiveAllowOut(allow); err != nil || !maps.Equal(want, rows) {
			t.Fatalf("live allow=%+v err=%v", rows, err)
		}
		rows, err := readLiveDenyOut(deny)
		if _, ok := rows[lpmKey{}]; !ok || err != nil {
			t.Fatalf("missing default deny: rows=%+v err=%v", rows, err)
		}
	}
	for range 2 {
		if err := UpdateTAPDevicePolicy(ifindex, opts); err != nil {
			t.Fatal(err)
		}
		check()
		if err := allow.Delete(sentinel); err != nil {
			t.Fatal(err)
		}
		if err := deny.Delete(lpmKey{}); err != nil {
			t.Fatal(err)
		}
		if err := allow.Put(stale, netPolicyValueV3{KeyPrefixlen: 48}); err != nil {
			t.Fatal(err)
		}
	}
	// On restart, recover from desired steering, not from a stale mirror.
	clearNetPolicyManagersForTest()
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(mgr.snap.L7SteerPorts, steer) || mgr.snap.Generation != 11 {
		t.Fatalf("restored snapshot=%+v", mgr.snap)
	}
	check()
	metaMap, err := loadPinnedMap(MapNameIfindexToMVMMetadata)
	if err != nil {
		t.Fatal(err)
	}
	defer metaMap.Close()
	var meta mvmMetadata
	if err := metaMap.Lookup(ifindex, &meta); err != nil || meta.PolicyVersion != 2 || meta.Version != 7 {
		t.Fatalf("unexpected metadata=%+v err=%v", meta, err)
	}
}

func TestSteeringReplacesFullLegacyTrie(t *testing.T) {
	const ifindex = uint32(74)
	pinPolicyMaps(t, ifindex)
	inner := mustInner(t, MapNameAllowOutV3, ifindex)
	for i := 1; i <= maxNetPolicyEntries; i++ {
		key := lpmKeyV3{IP: uint32(i), Prefixlen: 32}
		if err := inner.Put(key, netPolicyValueV3{KeyPrefixlen: 32, ExpiresAtNS: 1}); err != nil {
			t.Fatal(err)
		}
	}
	steer := []L7Port{{Port: 443, Scheme: L7SchemeHTTPS}}
	if err := applyNetPolicy(ifindex, MVMOptions{L7SteerPorts: &steer}); err != nil {
		t.Fatal(err)
	}
	if inner.FD() >= 0 {
		t.Fatal("full legacy trie was modified in place")
	}
	inner = mustInner(t, MapNameAllowOutV3, ifindex)
	rows, err := readLiveAllowOut(inner)
	if err != nil || len(rows) != 1 {
		t.Fatalf("got %d rows after migration, err=%v", len(rows), err)
	}
	key := lpmKeyV3{Prefixlen: 56, Port: htonsPort(443), Proto: ipprotoTCP}
	if !isL7Sentinel(key, rows[key]) || rows[key].Scheme != L7SchemeHTTPS {
		t.Fatalf("missing steering after migration: %+v", rows)
	}

	// Narrowing a sentinel to an exact IP must not delete the old coverage
	// before the replacement is visible, even with no spare rows.
	for i := 1; i < maxNetPolicyEntries; i++ {
		if err := inner.Put(lpmKeyV3{IP: uint32(i), Prefixlen: 32}, netPolicyValueV3{KeyPrefixlen: 32}); err != nil {
			t.Fatal(err)
		}
	}
	before, err := inner.Clone()
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()
	l7 := []L7Target{{Host: "198.51.100.1", Port: 443, Scheme: L7SchemeHTTPS}}
	if err := applyNetPolicy(ifindex, MVMOptions{L7AllowOut: &l7}); err != nil {
		t.Fatal(err)
	}
	if old, err := readLiveAllowOut(before); err != nil || len(old) != maxNetPolicyEntries || !isL7Sentinel(key, old[key]) {
		t.Fatalf("old trie lost coverage: rows=%d err=%v", len(old), err)
	}
	if inner.FD() >= 0 {
		t.Fatal("superseded allow trie FD still open")
	}
	inner = mustInner(t, MapNameAllowOutV3, ifindex)
	key.IP = mustParseCIDRForTest(t, l7[0].Host).IP
	if rows, err := readLiveAllowOut(inner); err != nil || len(rows) != 1 || rows[key].Flags != netPolicyFlagL7Required {
		t.Fatalf("missing IP-specific replacement: rows=%d value=%+v err=%v", len(rows), rows[key], err)
	}
}

func TestDenyOutReplacesFullTrie(t *testing.T) {
	const ifindex = uint32(76)
	for _, tc := range []struct {
		name   string
		free   int
		opts   MVMOptions
		freeze bool
	}{
		{name: "deny-all", opts: MVMOptions{AllowInternetAccess: boolPtr(false)}},
		{name: "smaller-plan", free: 1, opts: MVMOptions{DenyOut: &[]string{"198.51.100.0/24", "203.0.113.0/24"}}},
		{name: "outer-update-fails", opts: MVMOptions{AllowInternetAccess: boolPtr(false)}, freeze: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pinPolicyMaps(t, ifindex)
			outer, err := loadPinnedMap(MapNameDenyOut)
			if err != nil {
				t.Fatal(err)
			}
			defer outer.Close()
			if err := applyNetPolicy(ifindex, MVMOptions{}); err != nil {
				t.Fatal(err)
			}
			old := mustInner(t, MapNameDenyOut, ifindex)
			for i := 1; i <= maxNetPolicyEntries-tc.free-len(alwaysDeniedSandboxEntries); i++ {
				if err := old.Put(lpmKey{Prefixlen: 32, IP: uint32(i)}, uint32(netPolicyValueStatic)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.freeze {
				if err := outer.Freeze(); err != nil {
					t.Fatal(err)
				}
				if err := applyNetPolicy(ifindex, tc.opts); err == nil {
					t.Fatal("expected publication to fail on frozen outer map")
				}
				if mustInner(t, MapNameDenyOut, ifindex) != old || old.FD() < 0 {
					t.Fatal("failed swap retired the cached FD")
				}
				if rows, err := readLiveDenyOut(old); err != nil || len(rows) != maxNetPolicyEntries {
					t.Fatalf("failed swap changed the old trie: rows=%d err=%v", len(rows), err)
				}
				return
			}
			// Keep an independent reference to detect any partial writes to the old trie.
			before, err := old.Clone()
			if err != nil {
				t.Fatal(err)
			}
			defer before.Close()
			if err := applyNetPolicy(ifindex, tc.opts); err != nil {
				t.Fatal(err)
			}
			if old.FD() >= 0 {
				t.Fatal("superseded cache FD still open")
			}
			if rows, err := readLiveDenyOut(before); err != nil || len(rows) != maxNetPolicyEntries-tc.free {
				t.Fatalf("old trie changed: rows=%d err=%v", len(rows), err)
			}
			var live *ebpf.Map
			if err := outer.Lookup(ifindex, &live); err != nil {
				t.Fatal(err)
			}
			defer live.Close()
			plan, err := buildNetPolicyPlan(tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			want := computeEffectiveDenyOut(&PolicySnapshot{DenyOut: denyOutEntriesToJSON(plan.denyOutEntries)})
			if rows, err := readLiveDenyOut(live); err != nil || !maps.Equal(rows, want) {
				t.Fatalf("replacement trie: rows=%v want=%v err=%v", rows, want, err)
			}
			if err := CleanupTAPDevicePolicy(ifindex); err != nil {
				t.Fatal(err)
			}
			if rows, err := readLiveDenyOut(live); err != nil || len(rows) != 0 {
				t.Fatalf("cached FD did not flush the published trie: rows=%v err=%v", rows, err)
			}
		})
	}
}

func TestAllowDiffInstallsSteeringBeforeGrants(t *testing.T) {
	steer := l7Row(0, netPolicyFlagL7Required|netPolicyFlagL7Sentinel, l7PortEntry{Port: htonsPort(443), Scheme: L7SchemeHTTPS})
	plain := steer.key
	plain.IP = 1
	diff := diffAllowOut(nil, map[lpmKeyV3]netPolicyValueV3{
		steer.key: steer.val, plain: {KeyPrefixlen: 56}, {Prefixlen: 0}: {},
	})
	if len(diff.upsert) != 3 || diff.upsert[0] != steer || diff.upsert[1].key != plain {
		t.Fatalf("unexpected installation order: %+v", diff.upsert)
	}
}

func TestPartialMapWriteRestoresLiveDeny(t *testing.T) {
	const ifindex = uint32(78)
	for _, tc := range []struct {
		name string
		full bool
	}{{"incremental", false}, {"replacement", true}} {
		t.Run(tc.name, func(t *testing.T) {
			pinPolicyMaps(t, ifindex)
			if err := applyNetPolicy(ifindex, MVMOptions{}); err != nil {
				t.Fatal(err)
			}
			deny := mustInner(t, MapNameDenyOut, ifindex)
			// A live row not in the previous snapshot must survive rollback.
			count := 1
			if tc.full {
				count = maxNetPolicyEntries - len(alwaysDeniedSandboxEntries)
			}
			for i := 1; i <= count; i++ {
				if err := deny.Put(lpmKey{Prefixlen: 32, IP: uint32(i)}, uint32(netPolicyValueStatic)); err != nil {
					t.Fatal(err)
				}
			}
			before, err := readLiveDenyOut(deny)
			if err != nil {
				t.Fatal(err)
			}
			if err := mustInner(t, MapNameAllowOutV3, ifindex).Freeze(); err != nil {
				t.Fatal(err)
			}
			err = applyNetPolicy(ifindex, MVMOptions{AllowInternetAccess: boolPtr(false), AllowOut: &[]string{"192.0.2.1"}})
			if !errors.Is(err, unix.EPERM) {
				t.Fatalf("expected frozen allow write to fail, got %v", err)
			}
			after, err := readLiveDenyOut(mustInner(t, MapNameDenyOut, ifindex))
			if err != nil || !maps.Equal(before, after) {
				t.Fatalf("partial policy survived rollback: deny rows %d -> %d, err=%v", len(before), len(after), err)
			}
		})
	}
}

func TestFailedDenyRemovalRestoresAllowAndInvalidatesSessions(t *testing.T) {
	const ifindex = uint32(79)
	pinPolicyMaps(t, ifindex)
	pinTAPMetadataMaps(t)
	if err := AddTAPDevice(ifindex, net.ParseIP("10.0.0.79"), "sb-79", 1, MVMOptions{AllowInternetAccess: boolPtr(false)}); err != nil {
		t.Fatal(err)
	}
	if err := mustInner(t, MapNameDenyOut, ifindex).Freeze(); err != nil {
		t.Fatal(err)
	}
	// Install a grant, then fail while removing the previous deny-all.
	if err := UpdateTAPDevicePolicy(ifindex, MVMOptions{AllowOut: &[]string{"192.0.2.1"}}); !errors.Is(err, unix.EPERM) {
		t.Fatalf("expected frozen deny delete to fail, got %v", err)
	}
	if rows, err := readLiveAllowOut(mustInner(t, MapNameAllowOutV3, ifindex)); err != nil || len(rows) != 0 {
		t.Fatalf("failed update leaked a grant: %+v, %v", rows, err)
	}
	meta, err := loadPinnedMap(MapNameIfindexToMVMMetadata)
	if err != nil {
		t.Fatal(err)
	}
	defer meta.Close()
	var got mvmMetadata
	if err := meta.Lookup(ifindex, &got); err != nil || got.PolicyVersion != 1 {
		t.Fatalf("rollback did not invalidate sessions: version=%d, %v", got.PolicyVersion, err)
	}
}

func TestPolicyUpdatePropagatesLiveMapReadError(t *testing.T) {
	const ifindex = uint32(75)
	pinPolicyMaps(t, ifindex)
	pinTAPMetadataMaps(t)
	if err := AddTAPDevice(ifindex, net.ParseIP("10.0.0.75"), "sb-75", 1, MVMOptions{}); err != nil {
		t.Fatal(err)
	}
	// Simulate an invalid cached descriptor. A failed read must not be
	// interpreted as an empty map, even if the desired plan is unchanged.
	if err := mustInner(t, MapNameAllowOutV3, ifindex).Close(); err != nil {
		t.Fatal(err)
	}
	if err := UpdateTAPDevicePolicy(ifindex, MVMOptions{}); err == nil {
		t.Fatal("expected inner map error")
	}
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil || mgr.snap.Generation != 1 {
		t.Fatalf("failed update advanced the snapshot: manager=%+v err=%v", mgr, err)
	}
}

func TestSnapshotFailureStillInvalidatesSessionsOnRestore(t *testing.T) {
	const ifindex = uint32(76)
	pinPolicyMaps(t, ifindex)
	pinTAPMetadataMaps(t)
	deny := MVMOptions{DenyOut: &[]string{"0.0.0.0/0"}}
	if err := AddTAPDevice(ifindex, net.ParseIP("10.0.0.76"), "sb-76", 1, deny); err != nil {
		t.Fatal(err)
	}
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatal(err)
	}
	// The snapshot file is not a directory. Fail both saves without
	// interfering with the live policy maps or the metadata map.
	mgr.path += "/snapshot"
	metaMap, err := loadPinnedMap(MapNameIfindexToMVMMetadata)
	if err != nil {
		t.Fatal(err)
	}
	defer metaMap.Close()
	version := func() uint32 {
		var meta mvmMetadata
		if err := metaMap.Lookup(ifindex, &meta); err != nil {
			t.Fatal(err)
		}
		return meta.PolicyVersion
	}
	initial := version()
	const target = "198.51.100.76"
	grant := MVMOptions{DenyOut: deny.DenyOut, AllowOut: &[]string{target}}
	for i, opts := range []MVMOptions{grant, deny} {
		if err := UpdateTAPDevicePolicy(ifindex, opts); !errors.Is(err, unix.ENOTDIR) {
			t.Fatalf("update %d: expected snapshot failure, got %v", i, err)
		}
		if got, want := version(), initial+uint32(i)+1; got != want {
			t.Fatalf("update %d: policy version=%d, want %d", i, got, want)
		}
	}
	env := loadEgressPolicyTestEnv(t)
	if err := env.allowOut.Put(ifindex, mustInner(t, MapNameAllowOutV3, ifindex)); err != nil {
		t.Fatal(err)
	}
	if err := env.denyOut.Put(ifindex, mustInner(t, MapNameDenyOut, ifindex)); err != nil {
		t.Fatal(err)
	}
	if got := runSessionRecheckCase(t, env.recheckProgram, sessionRecheckCase{
		ifindex: ifindex, daddr: mustParseCIDRForTest(t, target).IP, dport: htonsPort(443),
		protocol: ipprotoTCP, packetClass: packetClassSNAT,
		sessPolicyVersion: initial + 1, metaPolicyVersion: version(),
	}); !got.revoked {
		t.Fatal("session established under the candidate survived restoration of deny-all")
	}
}
