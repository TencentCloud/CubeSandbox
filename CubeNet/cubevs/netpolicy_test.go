package cubevs

import (
	"net"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

func boolPtr(b bool) *bool { return &b }

func TestPinnedAllowOutLayout(t *testing.T) {
	// Old pins survive upgrades; checking only Go round trips would miss ABI drift.
	var key lpmKeyV3
	var v2 netPolicyValueV2
	var v3 netPolicyValueV3
	if unsafe.Sizeof(key) != 12 || unsafe.Offsetof(key.IP) != 4 ||
		unsafe.Offsetof(key.Port) != 8 || unsafe.Offsetof(key.Proto) != 10 {
		t.Fatal("allow_out_v3 key no longer matches the pinned LPM trie")
	}
	if unsafe.Sizeof(v2) != 16 || unsafe.Offsetof(v2.ExpiresAtNS) != 0 || unsafe.Offsetof(v2.Flags) != 8 ||
		unsafe.Sizeof(v3) != 16 || unsafe.Offsetof(v3.ExpiresAtNS) != 0 || unsafe.Offsetof(v3.Flags) != 8 ||
		unsafe.Offsetof(v3.Scheme) != 9 || unsafe.Offsetof(v3.KeyPrefixlen) != 10 ||
		netPolicyFlagL7Required != 1 || netPolicyFlagL7Sentinel != 4 {
		t.Fatal("allow_out migration or steering value ABI changed")
	}
}

func TestStaticPolicyUsesDistinctKeysAndKeepsDefaultDenies(t *testing.T) {
	allow := []string{"192.0.2.1", "192.0.2.1/32"}
	deny := []string{"198.51.100.1/24", "198.51.100.0/24", "127.0.0.1/8"}
	for _, internet := range []bool{true, false} {
		plan, err := buildNetPolicyPlan(MVMOptions{AllowInternetAccess: &internet, AllowOut: &allow, DenyOut: &deny})
		if err != nil {
			t.Fatal(err)
		}
		want := "198.51.100.0/24"
		if !internet {
			want = "0.0.0.0/0"
		}
		got := effectiveDenyOutEntriesForReplace(plan)
		if len(plan.allowOutEntries) != 1 || len(got) != len(alwaysDeniedSandboxCIDRs)+1 {
			t.Fatalf("unexpected normalized policy: allow=%v deny=%v", plan.allowOutEntries, got)
		}
		for _, cidr := range append([]string{want}, alwaysDeniedSandboxCIDRs...) {
			key := mustParseCIDRForTest(t, cidr)
			if !slices.ContainsFunc(got, func(e denyOutPolicyEntry) bool { return e.key == key }) {
				t.Errorf("missing deny %s (internet=%t)", cidr, internet)
			}
		}
	}
}

func TestValidateTAPDevicePolicyCompilesEffectiveRows(t *testing.T) {
	var deny []string
	var l7 []L7Target
	for i := 0; i < maxNetPolicyEntries-len(alwaysDeniedSandboxEntries); i++ {
		ip := net.IPv4(198, 18, byte(i>>8), byte(i)).String()
		deny = append(deny, ip)
		if i < maxNetPolicyEntries/2 {
			l7 = append(l7, L7Target{Host: ip}) // Each host expands to 80 and 443.
		}
	}
	opts := MVMOptions{L7AllowOut: &l7, DenyOut: &deny}
	if err := ValidateTAPDevicePolicy(opts); err != nil {
		t.Fatalf("both tries exactly at capacity: %v", err)
	}
	opts.L7SteerPorts = &[]L7Port{{Port: 8443, Scheme: L7SchemeHTTPS}}
	if err := ValidateTAPDevicePolicy(opts); err == nil || !strings.Contains(err.Error(), "allow_out_v3 exceeds") {
		t.Fatalf("missing expanded allow capacity error: %v", err)
	}
	opts.L7SteerPorts = nil
	deny = append(deny, "203.0.113.5")
	if err := ValidateTAPDevicePolicy(opts); err == nil || !strings.Contains(err.Error(), "deny_out exceeds") {
		t.Fatalf("missing deny capacity error including invariant CIDRs: %v", err)
	}
	opts = MVMOptions{AllowOut: &[]string{"example.com"}, L7SteerPorts: &[]L7Port{{Port: 443, Scheme: L7SchemeHTTP}}}
	if err := ValidateTAPDevicePolicy(opts); err == nil || !strings.Contains(err.Error(), "conflicting L7 schemes") {
		t.Fatalf("missing scheme conflict: %v", err)
	}
}

func TestBuildNetPolicyPlanStaticL7SteerPorts(t *testing.T) {
	allow := []string{
		"8.8.8.8:53:udp",
		"1.2.3.4",
		"example.com",
		"api.example.com:8443:https",
		"grpc.example.com:9443:https",
	}
	l7 := []L7Target{
		{Host: "2.3.4.5", Port: 8080, Scheme: L7SchemeHTTP},
		{Host: "other.example.com", Port: 8080, Scheme: L7SchemeHTTP},
	}
	plan, err := buildNetPolicyPlan(MVMOptions{
		AllowInternetAccess: boolPtr(false),
		AllowOut:            &allow,
		L7AllowOut:          &l7,
	})
	if err != nil {
		t.Fatalf("buildNetPolicyPlan: %v", err)
	}
	// Expected steered ports (sorted ascending).
	want := []L7Port{
		{Port: 80, Scheme: L7SchemeHTTP},
		{Port: 443, Scheme: L7SchemeHTTPS},
		{Port: 8080, Scheme: L7SchemeHTTP},
		{Port: 8443, Scheme: L7SchemeHTTPS},
		{Port: 9443, Scheme: L7SchemeHTTPS},
	}
	got := l7EntriesToPorts(plan.l7SteerPorts)
	if len(got) != len(want) {
		t.Fatalf("l7SteerPorts=%+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("l7SteerPorts[%d]=%+v, want %+v", i, got[i], want[i])
		}
	}
	// 1.2.3.4 plain + 2.3.4.5 L7 = 2 allowOutEntries; 8.8.8.8:53:udp = 1 allowOutPortEntry.
	if len(plan.allowOutEntries) != 2 {
		t.Fatalf("len(allowOutEntries)=%d, want 2", len(plan.allowOutEntries))
	}
	if len(plan.allowOutPortEntries) != 1 {
		t.Fatalf("len(allowOutPortEntries)=%d, want 1", len(plan.allowOutPortEntries))
	}
}

func TestBuildNetPolicyPlanRejectsPerSandboxSchemeConflict(t *testing.T) {
	allow := []string{
		"a.example.com:8443:https",
		"b.example.com:8443:http",
	}
	if _, err := buildNetPolicyPlan(MVMOptions{AllowOut: &allow}); err == nil {
		t.Fatal("expected error for conflicting schemes on port 8443 within one sandbox")
	}

	// Conflict between explicit L7SteerPorts and AllowOut bare domain (port 443).
	allowBare := []string{"example.com"}
	steer := []L7Port{{Port: 443, Scheme: L7SchemeHTTP}}
	if _, err := buildNetPolicyPlan(MVMOptions{AllowOut: &allowBare, L7SteerPorts: &steer}); err == nil {
		t.Fatal("expected error for conflicting port 443 scheme (https vs http)")
	}
	defaultIP := []L7Target{{Host: "198.51.100.2/32"}}
	if _, err := buildNetPolicyPlan(MVMOptions{L7AllowOut: &defaultIP, L7SteerPorts: &steer}); err == nil {
		t.Fatal("explicit steering must not conflict with an IP default port")
	}
	ips := append(defaultIP, L7Target{Host: "198.51.100.1", Port: 443, Scheme: L7SchemeHTTP})
	if _, err := buildNetPolicyPlan(MVMOptions{L7AllowOut: &ips}); err == nil {
		t.Fatal("different IP targets must share a scheme on port 443")
	}
}

func TestBuildNetPolicyPlanMoreThanEightSteeredPorts(t *testing.T) {
	steer := []L7Port{
		{Port: 80, Scheme: L7SchemeHTTP},
		{Port: 443, Scheme: L7SchemeHTTPS},
		{Port: 8001, Scheme: L7SchemeHTTP},
		{Port: 8002, Scheme: L7SchemeHTTP},
		{Port: 8003, Scheme: L7SchemeHTTPS},
		{Port: 8004, Scheme: L7SchemeHTTPS},
		{Port: 8005, Scheme: L7SchemeHTTP},
		{Port: 8006, Scheme: L7SchemeHTTPS},
		{Port: 8007, Scheme: L7SchemeHTTP},
	}
	plan, err := buildNetPolicyPlan(MVMOptions{L7SteerPorts: &steer})
	if err != nil || len(plan.l7SteerPorts) != len(steer) {
		t.Fatalf("unexpected plan for nine steering ports: %+v, err=%v", plan, err)
	}
}

func TestBuildNetPolicyPlanRejectsInvalidSteering(t *testing.T) {
	blank := []string{"   "}
	for _, opts := range []MVMOptions{{AllowOut: &blank}, {DenyOut: &blank}} {
		if _, err := buildNetPolicyPlan(opts); err == nil {
			t.Fatal("blank IP target accepted")
		}
	}
	for _, target := range []string{"0.0.0.0", "0.0.0.0/32", "0.0.0.0:80:tcp", "0.0.0.0/32:53:udp", "0.0.0.0:icmp", "::ffff:0.0.0.0"} {
		if _, _, _, _, err := ParseAllowOutDomainTarget(target); err == nil {
			t.Errorf("ParseAllowOutDomainTarget accepted %q", target)
		}
		allow := []string{target}
		if _, err := buildNetPolicyPlan(MVMOptions{AllowOut: &allow}); err == nil {
			t.Errorf("accepted reserved allow_out target %q", target)
		}
		l7 := []L7Target{{Host: target}}
		if _, err := buildNetPolicyPlan(MVMOptions{L7AllowOut: &l7}); err == nil {
			t.Errorf("accepted reserved L7 target %q", target)
		}
	}
	for _, p := range []L7Port{{Scheme: L7SchemeHTTPS}, {Port: 443}, {Port: 80, Scheme: 99}} {
		steer := []L7Port{p}
		if _, err := buildNetPolicyPlan(MVMOptions{L7SteerPorts: &steer}); err == nil {
			t.Errorf("accepted invalid steering tuple %+v", p)
		}
	}
	cidrs := []string{"0.0.0.0/0", "0.0.0.0/8"}
	if _, err := buildNetPolicyPlan(MVMOptions{AllowOut: &cidrs, DenyOut: &cidrs}); err != nil {
		t.Fatalf("non-host CIDRs should be allowed: %v", err)
	}
}

func TestBuildNetPolicyPlanRejectsDomainL4Protocols(t *testing.T) {
	for _, target := range []string{"example.com:993:tcp", "example.com:53:udp", "example.com:icmp"} {
		allow := []string{target}
		if _, err := buildNetPolicyPlan(MVMOptions{AllowOut: &allow}); err == nil {
			t.Fatalf("expected error for unsupported domain L4 target %q", target)
		}
	}
}

// pinPolicyMaps mounts a scratch bpffs, pins allow_out_v3 and deny_out, and
// creates this ifindex's inner maps.
func pinPolicyMaps(t *testing.T, ifindex uint32) {
	t.Helper()
	clearPolicyInnerCacheForTest()
	clearNetPolicyManagersForTest()
	SetPolicySnapshotDir(t.TempDir())
	t.Cleanup(func() {
		clearPolicyInnerCacheForTest()
		clearNetPolicyManagersForTest()
	})
	mountBpffs(t)

	allowOut := newAllowOutV3OuterMap(t)
	if err := allowOut.Pin(pinPath(MapNameAllowOutV3)); err != nil {
		t.Fatalf("pin %s: %v", MapNameAllowOutV3, err)
	}
	denyOut := newDenyOutOuterMap(t)
	if err := denyOut.Pin(pinPath(MapNameDenyOut)); err != nil {
		t.Fatalf("pin %s: %v", MapNameDenyOut, err)
	}
	if err := initNetPolicy(ifindex); err != nil {
		t.Fatalf("initNetPolicy: %v", err)
	}
}

func newDenyOutOuterMap(t *testing.T) *ebpf.Map {
	t.Helper()
	outer, err := ebpf.NewMap(&ebpf.MapSpec{
		Type:       ebpf.HashOfMaps,
		KeySize:    uint32(unsafe.Sizeof(uint32(0))),
		ValueSize:  uint32(unsafe.Sizeof(uint32(0))),
		MaxEntries: maxNetPolicyEntries,
		InnerMap: &ebpf.MapSpec{
			Type:       ebpf.LPMTrie,
			KeySize:    uint32(unsafe.Sizeof(lpmKey{})),
			ValueSize:  uint32(unsafe.Sizeof(uint32(0))),
			MaxEntries: maxNetPolicyEntries,
			Flags:      unix.BPF_F_NO_PREALLOC,
		},
	})
	if err != nil {
		t.Fatalf("create deny_out outer map: %v", err)
	}
	t.Cleanup(func() { outer.Close() })
	return outer
}

func pinTAPMetadataMaps(t *testing.T) {
	t.Helper()
	pinTAPMetadataMapsWithMetrics(t, true)
}

func pinTAPMetadataMapsWithoutMetrics(t *testing.T) {
	t.Helper()
	pinTAPMetadataMapsWithMetrics(t, false)
}

func pinTAPMetadataMapsWithMetrics(t *testing.T, withMetrics bool) {
	t.Helper()
	pin := func(name string, valueSize, flags uint32) {
		m, err := ebpf.NewMap(&ebpf.MapSpec{
			Type:       ebpf.Hash,
			KeySize:    uint32(unsafe.Sizeof(uint32(0))),
			ValueSize:  valueSize,
			MaxEntries: maxNetPolicyEntries,
			Flags:      flags,
		})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		t.Cleanup(func() { m.Close() })
		if err := m.Pin(pinPath(name)); err != nil {
			t.Fatalf("pin %s: %v", name, err)
		}
	}
	pin(MapNameIfindexToMVMMetadata, uint32(unsafe.Sizeof(mvmMetadata{})), 0)
	pin(MapNameMVMIPToIfindex, uint32(unsafe.Sizeof(uint32(0))), 0)
	if withMetrics {
		pin(MapNameSandboxMetrics, uint32(unsafe.Sizeof(sandboxMetricsValue{})), unix.BPF_F_NO_PREALLOC)
	}
}

func mustInner(t *testing.T, mapName string, ifindex uint32) *ebpf.Map {
	t.Helper()
	outer, err := loadPinnedMap(mapName)
	if err != nil {
		t.Fatalf("load %s: %v", mapName, err)
	}
	defer outer.Close()
	inner, err := lookupInnerMap(outer, ifindex, mapName)
	if err != nil {
		t.Fatalf("lookup %s inner for ifindex %d: %v", mapName, ifindex, err)
	}
	return inner
}

func TestBumpPolicyVersionAdvancesGeneration(t *testing.T) {
	mountBpffs(t)
	pinTAPMetadataMaps(t)
	ifindex := uint32(404)
	ip := net.ParseIP("10.0.0.5")
	if err := UpsertTAPDeviceMetadata(ifindex, ip, "sandbox-404", 7); err != nil {
		t.Fatalf("UpsertTAPDeviceMetadata: %v", err)
	}
	if err := bumpPolicyVersion(ifindex); err != nil {
		t.Fatalf("bumpPolicyVersion: %v", err)
	}
	// UpsertTAPDeviceMetadata (recovery) must preserve PolicyVersion.
	if err := UpsertTAPDeviceMetadata(ifindex, ip, "sandbox-404", 8); err != nil {
		t.Fatalf("second UpsertTAPDeviceMetadata: %v", err)
	}

	m, err := loadPinnedMap(MapNameIfindexToMVMMetadata)
	if err != nil {
		t.Fatalf("load %s: %v", MapNameIfindexToMVMMetadata, err)
	}
	defer m.Close()
	var meta mvmMetadata
	if err := m.Lookup(&ifindex, &meta); err != nil {
		t.Fatalf("lookup metadata: %v", err)
	}
	if meta.PolicyVersion != 1 {
		t.Fatalf("PolicyVersion=%d, want 1", meta.PolicyVersion)
	}
}
