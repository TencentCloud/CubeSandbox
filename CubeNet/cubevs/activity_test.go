// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubevs

import (
	"errors"
	"net"
	"testing"
	"time"
	"unsafe"

	"github.com/cilium/ebpf"
)

func setActivityForTest(t *testing.T, m *ebpf.Map, ifindex uint32, ts uint64) {
	t.Helper()
	var meta mvmMetadata
	if err := m.Lookup(&ifindex, &meta); err != nil {
		t.Fatalf("lookup mvm_meta: %v", err)
	}
	meta.LastActiveNS = ts
	if err := m.Update(&ifindex, &meta, ebpf.UpdateExist); err != nil {
		t.Fatalf("update mvm_meta.last_active_ns: %v", err)
	}
}

func TestActivityWireFormat(t *testing.T) {
	spec, err := loadNodenic()
	if err != nil {
		t.Fatal(err)
	}
	if spec.Maps["tap_activity"] != nil {
		t.Fatal("separate tap_activity map should be replaced by mvm_meta.last_active_ns")
	}
	if spec.Maps["activity_events"] != nil {
		t.Fatal("redundant activity_events perf map should be removed")
	}
	if unsafe.Sizeof(mvmMetadata{}) != 128 ||
		unsafe.Offsetof(mvmMetadata{}.LastActiveNS) != 80 ||
		unsafe.Offsetof(mvmMetadata{}.Reserved) != 88 {
		t.Fatal("TAP metadata ABI changed")
	}
}

func TestPortMappingActivity(t *testing.T) {
	mountBpffs(t)
	spec, err := loadNodenic()
	if err != nil {
		t.Fatal(err)
	}
	// Test-run packets arrive on loopback rather than the production NIC.
	if err := spec.Variables[globalNameNodeIfindex].Set(uint32(1)); err != nil {
		t.Fatal(err)
	}
	coll, err := ebpf.NewCollectionWithOptions(spec, ebpf.CollectionOptions{Maps: ebpf.MapOptions{PinPath: bpfFSPath}})
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF unavailable: %v", err)
		}
		t.Fatal(err)
	}
	t.Cleanup(coll.Close)
	metaMap := coll.Maps[MapNameIfindexToMVMMetadata]
	ip := net.ParseIP(hairpinVmBIP)
	bind := func(id string) uint64 {
		t.Helper()
		if err := UpsertTAPDeviceMetadata(hairpinBTapIfidx, ip, id, 1); err != nil {
			t.Fatal(err)
		}
		return readActivityForTest(t)
	}
	ageActivity := func(ts uint64) uint64 {
		t.Helper()
		stale := ts - 2*uint64(time.Second)
		setActivityForTest(t, metaMap, hairpinBTapIfidx, stale)
		return stale
	}
	first := bind("first")
	// Simulate an in-place upgrade where legacy mvm_meta had LastActiveNS == 0.
	setActivityForTest(t, metaMap, hairpinBTapIfidx, 0)
	if _, err := ReadPortMappingActivity(hairpinBTapIfidx); !errors.Is(err, ebpf.ErrKeyNotExist) {
		t.Fatalf("zero last_active_ns should report ErrKeyNotExist, got %v", err)
	}
	if err := EnsureTAPActivity(hairpinBTapIfidx); err != nil {
		t.Fatalf("EnsureTAPActivity(0) failed: %v", err)
	}
	first = readActivityForTest(t)
	// EnsureTAPActivity must preserve an already-initialized timestamp.
	preserved := ageActivity(first)
	if err := EnsureTAPActivity(hairpinBTapIfidx); err != nil {
		t.Fatalf("EnsureTAPActivity(non-zero) failed: %v", err)
	}
	if got := readActivityForTest(t); got != preserved {
		t.Fatalf("EnsureTAPActivity overwrote existing timestamp: %d -> %d", preserved, got)
	}
	setActivityForTest(t, metaMap, hairpinBTapIfidx, first)

	port := htons(hairpinHostPort)
	if err := coll.Maps[MapNameRemotePortMapping].Put(port, MVMPort{Ifindex: hairpinBTapIfidx, ListenPort: htons(hairpinListenPort)}); err != nil {
		t.Fatal(err)
	}
	send := func(dst uint16) uint32 {
		t.Helper()
		ret, _, err := coll.Programs["from_world"].Test(buildTCPPacket(hairpinExternalIP, hairpinNodeIP, hairpinClientPort, dst, 0, 0, tcpFlagSYN))
		if err != nil {
			t.Fatal(err)
		}
		return ret
	}
	// Packet within the 1s throttle window does not rewrite last_active_ns.
	if ret := send(hairpinHostPort); ret != tcActRedirectRet {
		t.Fatalf("mapped packet action=%d, want redirect", ret)
	}
	if got := readActivityForTest(t); got != first {
		t.Fatalf("packet within 1s window bypassed throttle: %d -> %d", first, got)
	}
	// Age timestamp past 1s: unmapped traffic still must not renew it.
	stale := ageActivity(first)
	send(hairpinHostPort + 1)
	if got := readActivityForTest(t); got != stale {
		t.Fatalf("unmapped traffic moved timestamp: %d -> %d", stale, got)
	}
	// Mapped traffic past 1s refreshes last_active_ns.
	if ret := send(hairpinHostPort); ret != tcActRedirectRet {
		t.Fatalf("mapped packet action=%d, want redirect", ret)
	}
	renewed := readActivityForTest(t)
	if renewed < first {
		t.Fatalf("mapped traffic did not renew aged timestamp: stale=%d got=%d want>=%d", stale, renewed, first)
	}
	second := bind("second")
	if second <= renewed {
		t.Fatal("rebinding did not start a fresh idle window")
	}
	before := readActivityForTest(t)
	if err := DeleteTAPDeviceMetadata(hairpinBTapIfidx, net.ParseIP(hairpinVmAIP)); err != nil {
		t.Fatal(err)
	}
	if readActivityForTest(t) != before {
		t.Fatal("stale delete changed the current TAP sample")
	}
	if err := BumpMvmVersion(hairpinBTapIfidx); err != nil {
		t.Fatal(err)
	}
	if readActivityForTest(t) <= before {
		t.Fatal("rollback did not reset the activity window")
	}
	if err := DeleteTAPDeviceMetadata(hairpinBTapIfidx, ip); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPortMappingActivity(hairpinBTapIfidx); !errors.Is(err, ebpf.ErrKeyNotExist) {
		t.Fatalf("deleted TAP still readable: %v", err)
	}
}

type skbTestCtx struct {
	Len     uint32
	PktType uint32
	Mark    uint32
	// Pad to sizeof(struct __sk_buff) (192 bytes on this 64-bit kernel);
	// mark lives at offset 8.
	Pad [180]byte
}

func readActivityForTest(t *testing.T) uint64 {
	t.Helper()
	ts, err := ReadPortMappingActivity(hairpinBTapIfidx)
	if err != nil || ts == 0 {
		t.Fatalf("TAP activity: time=%d err=%v", ts, err)
	}
	return ts
}

func TestLocalProxyActivity(t *testing.T) {
	mountBpffs(t)
	spec, err := loadLocalgw()
	if err != nil {
		t.Fatal(err)
	}
	coll, err := ebpf.NewCollectionWithOptions(spec, ebpf.CollectionOptions{Maps: ebpf.MapOptions{PinPath: bpfFSPath}})
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF unavailable: %v", err)
		}
		t.Fatal(err)
	}
	t.Cleanup(coll.Close)
	metaMap := coll.Maps[MapNameIfindexToMVMMetadata]
	if err := UpsertTAPDeviceMetadata(hairpinBTapIfidx, net.ParseIP(hairpinVmBIP), "target", 1); err != nil {
		t.Fatal(err)
	}
	if err := AddPortMapping(hairpinBTapIfidx, hairpinListenPort, hairpinHostPort); err != nil {
		t.Fatal(err)
	}
	packet := func(dst string, port uint16) []byte {
		return buildTCPPacket(hairpinNodeIP, dst, hairpinClientPort, port, 0, 0, tcpFlagSYN)
	}
	send := func(packet []byte, want uint32) {
		t.Helper()
		ret, _, err := coll.Programs["from_envoy"].Test(packet)
		if err != nil || ret != want {
			t.Fatalf("action=%d want=%d: %v", ret, want, err)
		}
	}
	initial := readActivityForTest(t)
	sendMarked := func(packet []byte, mark uint32, want uint32) {
		t.Helper()
		ret, err := coll.Programs["from_envoy"].Run(&ebpf.RunOptions{
			Data:    packet,
			Context: skbTestCtx{Mark: mark},
			Repeat:  1,
		})
		if err != nil || ret != want {
			t.Fatalf("marked action=%d want=%d mark=%#x: %v", ret, want, mark, err)
		}
	}
	// Age timestamp past the 1s throttle so we verify unmapped traffic does not
	// update it while mapped traffic does.
	baseline := initial - 2*uint64(time.Second)
	setActivityForTest(t, metaMap, hairpinBTapIfidx, baseline)
	send(packet(hairpinVmBIP, hairpinListenPort+1), tcActRedirectRet)
	send(packet(hairpinVmAIP, hairpinListenPort), 2)
	send(packet(hairpinVmBIP, hairpinListenPort)[:34], 2)
	nonTCP := packet(hairpinVmBIP, hairpinListenPort)
	nonTCP[23] = 1 // ICMP
	send(nonTCP, tcActRedirectRet)
	if err := coll.Maps[MapNameMVMIPToIfindex].Put(ipToUint32(net.ParseIP(hairpinVmAIP)), hairpinBTapIfidx); err != nil {
		t.Fatal(err)
	}
	send(packet(hairpinVmAIP, hairpinListenPort), tcActRedirectRet)
	if got := readActivityForTest(t); got != baseline {
		t.Fatalf("unmapped, stale or dropped traffic moved timestamp: %d -> %d", baseline, got)
	}
	send(packet(hairpinVmBIP, hairpinListenPort), tcActRedirectRet)
	after := readActivityForTest(t)
	if after < initial {
		t.Fatalf("traffic to mapped port did not renew activity: %d -> %d", baseline, after)
	}

	// Probe-marked traffic to the same mapped port must not renew activity.
	// The mask ignores low 16 bits; a low-bit-only mark is still user traffic.
	probeBase := after - 2*uint64(time.Second)
	setActivityForTest(t, metaMap, hairpinBTapIfidx, probeBase)
	sendMarked(packet(hairpinVmBIP, hairpinListenPort), DefaultProbeMark, tcActRedirectRet)
	if got := readActivityForTest(t); got != probeBase {
		t.Fatalf("probe-marked mapped traffic moved timestamp: %d -> %d", probeBase, got)
	}
	sendMarked(packet(hairpinVmBIP, hairpinListenPort), DefaultProbeMark|0x1234, tcActRedirectRet)
	if got := readActivityForTest(t); got != probeBase {
		t.Fatalf("probe-marked traffic with low bits moved timestamp: %d -> %d", probeBase, got)
	}
	sendMarked(packet(hairpinVmBIP, hairpinListenPort), 0x00001234, tcActRedirectRet)
	if got := readActivityForTest(t); got <= probeBase {
		t.Fatalf("non-probe marked traffic did not renew activity: %d -> %d", probeBase, got)
	}
	after = readActivityForTest(t)

	// Age again past 1s and verify an outbound reply still does not renew it.
	replyBase := after - 2*uint64(time.Second)
	setActivityForTest(t, metaMap, hairpinBTapIfidx, replyBase)
	peer := ipToUint32(net.ParseIP(hairpinNodeIP))
	vm := ipToUint32(net.ParseIP(hairpinVmBIP))
	clientPort, mappedPort := htons(hairpinClientPort), htons(hairpinListenPort)
	const protocolTCP = 6
	key := sessionKey{SourceIP: peer, TargetIP: vm, SourcePort: clientPort, TargetPort: mappedPort, Protocol: protocolTCP}
	original := sessionKey{SourceIP: vm, TargetIP: peer, SourcePort: mappedPort, TargetPort: clientPort, Version: 1, Protocol: protocolTCP}
	if err := coll.Maps[MapNameIngressSessions].Put(key, ingressSessionValue{Version: 1, VMIP: vm, VMPort: mappedPort}); err != nil {
		t.Fatal(err)
	}
	if err := coll.Maps[MapNameEgressSessions].Put(original, natSession{VMIfindex: hairpinBTapIfidx, VMIP: vm, VMPort: mappedPort, Gen: 1, PacketClass: packetClassL7Proxy}); err != nil {
		t.Fatal(err)
	}
	send(packet(hairpinVmBIP, hairpinListenPort), tcActRedirectRet)
	if got := readActivityForTest(t); got != replyBase {
		t.Fatalf("reply to an existing egress session moved timestamp: %d -> %d", replyBase, got)
	}
}
