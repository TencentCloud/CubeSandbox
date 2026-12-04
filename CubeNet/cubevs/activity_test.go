// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubevs

import (
	"encoding/binary"
	"errors"
	"net"
	"testing"
	"time"
	"unsafe"

	"github.com/cilium/ebpf"
)

func TestActivityWireFormat(t *testing.T) {
	spec, err := loadNodenic()
	if err != nil {
		t.Fatal(err)
	}
	sample := spec.Maps[mapNameSandboxActivity]
	if sample == nil || sample.Type != ebpf.Hash || sample.KeySize != 4 || sample.ValueSize != uint32(binary.Size(activitySample{})) || sample.Pinning != ebpf.PinByName {
		t.Fatalf("unexpected activity map: %+v", sample)
	}
	if m := spec.Maps[mapNameActivityEvents]; m == nil || m.Type != ebpf.PerfEventArray || m.Pinning != ebpf.PinByName {
		t.Fatalf("unexpected event map: %+v", m)
	}
	if unsafe.Sizeof(mvmMetadata{}) != 128 || unsafe.Offsetof(mvmMetadata{}.Reserved) != 80 {
		t.Fatal("TAP metadata ABI changed")
	}
	var raw [16]byte
	binary.NativeEndian.PutUint64(raw[:8], 456)
	binary.NativeEndian.PutUint32(raw[8:12], 17)
	binary.NativeEndian.PutUint32(raw[12:], 2)
	if got, err := decodeActivityEvent(raw[:]); err != nil || got != (ActivityEvent{456, 17}) {
		t.Fatalf("event: %+v, %v", got, err)
	}
	if _, err := decodeActivityEvent(raw[:15]); err == nil {
		t.Fatal("accepted truncated event")
	}
	binary.NativeEndian.PutUint32(raw[12:], 1)
	if _, err := decodeActivityEvent(raw[:]); err == nil {
		t.Fatal("accepted unknown event version")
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
	reader, err := NewActivityReader()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	ip := net.ParseIP(hairpinVmBIP)
	bind := func(id string) uint64 {
		t.Helper()
		if err := UpsertTAPDeviceMetadata(hairpinBTapIfidx, ip, id, 1); err != nil {
			t.Fatal(err)
		}
		return readActivityForTest(t)
	}
	first := bind("first")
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
	send(hairpinHostPort + 1)
	if got := readActivityForTest(t); got != first {
		t.Fatalf("unmapped traffic moved timestamp: %d -> %d", first, got)
	}
	if ret := send(hairpinHostPort); ret != tcActRedirectRet {
		t.Fatalf("mapped packet action=%d, want redirect", ret)
	}
	reader.reader.SetDeadline(time.Now().Add(time.Second))
	event, lost, err := reader.Read()
	if err != nil || lost != 0 || event.Ifindex != hairpinBTapIfidx || event.AtNS <= first || readActivityForTest(t) != event.AtNS {
		t.Fatalf("event=%+v lost=%d err=%v", event, lost, err)
	}
	second := bind("second")
	if second <= event.AtNS {
		t.Fatal("rebinding did not start a fresh idle window")
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if ret := send(hairpinHostPort); ret != tcActRedirectRet || readActivityForTest(t) <= second {
		t.Fatal("missing perf reader broke forwarding or activity")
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
	baseline := readActivityForTest(t)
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
	if after <= baseline {
		t.Fatalf("traffic to mapped port did not renew activity: %d -> %d", baseline, after)
	}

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
	if got := readActivityForTest(t); got != after {
		t.Fatalf("reply to an existing egress session moved timestamp: %d -> %d", after, got)
	}
}
