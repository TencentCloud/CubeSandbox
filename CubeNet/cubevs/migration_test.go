package cubevs

import (
	"errors"
	"strings"
	"testing"
	"unsafe"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

func TestSkipUnsupportedL7Subnet(t *testing.T) {
	ip := uint32(0x0a000000) // 10.0.0.0
	tests := []struct {
		name      string
		prefixlen uint32
		flags     uint8
		want      bool
	}{
		{name: "L7 subnet dropped", prefixlen: 24, flags: uint8(netPolicyFlagL7Required), want: true},
		{name: "L7 /32 host kept", prefixlen: 32, flags: uint8(netPolicyFlagL7Required), want: false},
		{name: "plain subnet kept (non-L7)", prefixlen: 24, flags: 0, want: false},
		{name: "plain /32 kept (non-L7)", prefixlen: 32, flags: 0, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := lpmKey{Prefixlen: tt.prefixlen, IP: ip}
			if got := skipUnsupportedL7Subnet(key, tt.flags, "test"); got != tt.want {
				t.Fatalf("skipUnsupportedL7Subnet(prefixlen=%d flags=%#x)=%v, want %v",
					tt.prefixlen, tt.flags, got, tt.want)
			}
		})
	}
}

// mountBpffs mounts a fresh bpffs at a temp dir, points bpfFSPath at it, and
// registers cleanup to restore the path and unmount. Skips when unavailable.
func mountBpffs(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := unix.Mount("bpf", dir, "bpf", 0, ""); err != nil {
		t.Skipf("bpffs mount unavailable: %v", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(dir, 0) })
	oldPath := bpfFSPath
	bpfFSPath = dir
	t.Cleanup(func() { bpfFSPath = oldPath })
	return dir
}

func newAllowOutOuterMapWithValueSize(t *testing.T, valueSize uint32) *ebpf.Map {
	t.Helper()
	outer, err := ebpf.NewMap(&ebpf.MapSpec{
		Type:       ebpf.HashOfMaps,
		KeySize:    uint32(unsafe.Sizeof(uint32(0))),
		ValueSize:  uint32(unsafe.Sizeof(uint32(0))),
		MaxEntries: maxNetPolicyEntries,
		InnerMap: &ebpf.MapSpec{
			Type:       ebpf.LPMTrie,
			KeySize:    uint32(unsafe.Sizeof(lpmKey{})),
			ValueSize:  valueSize,
			MaxEntries: maxNetPolicyEntries,
			Flags:      unix.BPF_F_NO_PREALLOC,
		},
	})
	if err != nil {
		t.Fatalf("create allow_out outer map (value_size=%d): %v", valueSize, err)
	}
	t.Cleanup(func() { outer.Close() })
	return outer
}

func newAllowOutLPMInner(t *testing.T, valueSize uint32) *ebpf.Map {
	t.Helper()
	m, err := ebpf.NewMap(&ebpf.MapSpec{
		Type:       ebpf.LPMTrie,
		KeySize:    uint32(unsafe.Sizeof(lpmKey{})),
		ValueSize:  valueSize,
		MaxEntries: maxNetPolicyEntries,
		Flags:      unix.BPF_F_NO_PREALLOC,
	})
	if err != nil {
		t.Fatalf("create allow_out LPM inner (value_size=%d): %v", valueSize, err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

func newAllowOutV3OuterMap(t *testing.T) *ebpf.Map {
	t.Helper()
	outer, err := ebpf.NewMap(&ebpf.MapSpec{
		Type:       ebpf.HashOfMaps,
		KeySize:    uint32(unsafe.Sizeof(uint32(0))),
		ValueSize:  uint32(unsafe.Sizeof(uint32(0))),
		MaxEntries: maxNetPolicyEntries,
		InnerMap: &ebpf.MapSpec{
			Type:       ebpf.LPMTrie,
			KeySize:    uint32(unsafe.Sizeof(lpmKeyV3{})),
			ValueSize:  uint32(unsafe.Sizeof(netPolicyValueV3{})),
			MaxEntries: maxNetPolicyEntries,
			Flags:      unix.BPF_F_NO_PREALLOC,
		},
	})
	if err != nil {
		t.Fatalf("create allow_out_v3 outer map: %v", err)
	}
	t.Cleanup(func() { outer.Close() })
	return outer
}

func TestMigrateAllowOutMapFailureKeepsLegacyPin(t *testing.T) {
	mountBpffs(t)
	ifindex := uint32(42)

	badOuter := newAllowOutOuterMapWithValueSize(t, 48)
	badInner := newAllowOutLPMInner(t, 48)
	key := lpmKey{Prefixlen: 32, IP: mustParseCIDRForTest(t, "192.0.2.44/32").IP}
	var raw48 [48]byte
	if err := badInner.Update(&key, &raw48, ebpf.UpdateAny); err != nil {
		t.Fatalf("seed 48-byte entry: %v", err)
	}
	if err := badOuter.Put(&ifindex, badInner); err != nil {
		t.Fatalf("attach bad inner: %v", err)
	}
	badInner.Close()
	if err := badOuter.Pin(pinPath(MapNameAllowOutV2)); err != nil {
		t.Fatalf("pin legacy %s: %v", MapNameAllowOutV2, err)
	}

	newOuter := newAllowOutV3OuterMap(t)
	if err := newOuter.Pin(pinPath(MapNameAllowOutV3)); err != nil {
		t.Fatalf("pin %s: %v", MapNameAllowOutV3, err)
	}

	err := migratePersistentPolicyMaps()
	if err == nil {
		t.Fatal("migratePersistentPolicyMaps succeeded, want failure for unsupported inner value_size")
	}
	if !strings.Contains(err.Error(), "unsupported value_size") {
		t.Fatalf("migration failed for an unexpected reason: %v", err)
	}

	src, err := ebpf.LoadPinnedMap(pinPath(MapNameAllowOutV2), nil)
	if err != nil {
		t.Fatalf("legacy %s pin was removed despite failed migration: %v", MapNameAllowOutV2, err)
	}
	src.Close()
}

func TestMigrateAllowOutMapOuterWithBpffs(t *testing.T) {
	mountBpffs(t)
	ifindex := uint32(42)

	l7IP := mustParseCIDRForTest(t, "192.0.2.44/32").IP
	plainIP := mustParseCIDRForTest(t, "192.0.2.45/32").IP
	dynamicIP := mustParseCIDRForTest(t, "192.0.2.46/32").IP

	legacyOuter := newAllowOutOuterMapWithValueSize(t, uint32(unsafe.Sizeof(netPolicyValueV2{})))
	legacyInner := newAllowOutLPMInner(t, uint32(unsafe.Sizeof(netPolicyValueV2{})))
	seed := []struct {
		ip      uint32
		flags   uint8
		expires uint64
	}{
		{l7IP, uint8(netPolicyFlagL7Required), 0},
		{plainIP, 0, 0},
		{dynamicIP, 0, 999999999}, // legacy DNS-learned dynamic entry should be dropped
	}
	for _, s := range seed {
		key := lpmKey{Prefixlen: 32, IP: s.ip}
		val := netPolicyValueV2{Flags: s.flags, ExpiresAtNS: s.expires}
		if err := legacyInner.Update(&key, &val, ebpf.UpdateAny); err != nil {
			t.Fatalf("seed legacy entry: %v", err)
		}
	}
	if err := legacyOuter.Put(&ifindex, legacyInner); err != nil {
		t.Fatalf("attach legacy inner: %v", err)
	}
	legacyInner.Close()
	if err := legacyOuter.Pin(pinPath(MapNameAllowOutV2)); err != nil {
		t.Fatalf("pin legacy %s: %v", MapNameAllowOutV2, err)
	}

	newOuter := newAllowOutV3OuterMap(t)
	if err := newOuter.Pin(pinPath(MapNameAllowOutV3)); err != nil {
		t.Fatalf("pin %s: %v", MapNameAllowOutV3, err)
	}

	if err := migrateAllowOutMap(MapNameAllowOutV2); err != nil {
		t.Fatalf("migrateAllowOutMap: %v", err)
	}

	dest, err := lookupInnerMap(newOuter, ifindex, MapNameAllowOutV3)
	if err != nil {
		t.Fatalf("lookupInnerMap: %v", err)
	}

	for _, tc := range []struct {
		port   uint16
		scheme uint8
	}{
		{htonsPort(80), L7SchemeHTTP},
		{htonsPort(443), L7SchemeHTTPS},
	} {
		key := lpmKeyV3{Prefixlen: 48, IP: l7IP, Port: tc.port}
		var got netPolicyValueV3
		if err := dest.Lookup(&key, &got); err != nil {
			t.Fatalf("migrated L7 /48 entry for port %d missing: %v", ntohsPort(tc.port), err)
		}
		if got.Flags&uint8(netPolicyFlagL7Required) == 0 || got.Scheme != tc.scheme {
			t.Fatalf("port %d got=%+v, want L7 scheme %d", ntohsPort(tc.port), got, tc.scheme)
		}
	}

	plainKey := lpmKeyV3{Prefixlen: 32, IP: plainIP, Port: 0}
	var plain netPolicyValueV3
	if err := dest.Lookup(&plainKey, &plain); err != nil {
		t.Fatalf("migrated plain /32 entry missing: %v", err)
	}
	if plain.Flags != 0 || plain.Scheme != L7SchemeNone {
		t.Fatalf("plain /32 got=%+v", plain)
	}

	dynKey := lpmKeyV3{Prefixlen: 32, IP: dynamicIP, Port: 0}
	var dyn netPolicyValueV3
	if err := dest.Lookup(&dynKey, &dyn); !errors.Is(err, ebpf.ErrKeyNotExist) {
		t.Fatalf("legacy dynamic DNS entry should have been dropped, got err=%v", err)
	}
}
