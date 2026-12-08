package cubevs

import (
	"encoding/binary"
	"net"
	"testing"
)

// SNAT port allocation when another snat_iplist slot shares the address.
//
// SetSNATIPs replicates a single SNAT address into every slot, each with its
// own port cursor, so the cursors walk one shared port range. These tests seed
// ingress_sessions with the run of ports another slot has just handed out to
// the same destination (as cluster DNS traffic from other sandboxes does) and
// check that a new flow from this slot still gets a port.
const (
	snatAllocDNSServer = "203.0.113.53"
	snatAllocDNSPort   = uint16(53)
	snatAllocTakenRun  = 64 // longer than pick_snat_ip_port()'s probe budget
)

func buildUDPPacket(srcIP, dstIP string, sport, dport uint16) []byte {
	pkt := make([]byte, 14+20+8+4)
	copy(pkt[0:6], []byte{0x20, 0x90, 0x6f, 0xcf, 0xcf, 0xcf})
	copy(pkt[6:12], []byte{0x20, 0x90, 0x6f, 0xfc, 0xfc, 0xfc})
	binary.BigEndian.PutUint16(pkt[12:14], 0x0800)

	ip := pkt[14:34]
	ip[0] = 0x45
	binary.BigEndian.PutUint16(ip[2:4], uint16(len(pkt)-14))
	ip[8] = 64
	ip[9] = ipprotoUDP
	copy(ip[12:16], net.ParseIP(srcIP).To4())
	copy(ip[16:20], net.ParseIP(dstIP).To4())

	udp := pkt[34:42]
	binary.BigEndian.PutUint16(udp[0:2], sport)
	binary.BigEndian.PutUint16(udp[2:4], dport)
	binary.BigEndian.PutUint16(udp[4:6], uint16(len(pkt)-34))
	// A zero UDP checksum means "none" over IPv4; the datapath leaves it alone.
	return pkt
}

// takePorts records ports [first, first+n) of snatIP as live sessions from
// dstIP:dstPort, the way the reply direction of other flows holds them.
func (env *portmapTestEnv) takePorts(t *testing.T, snatIP, dstIP string, dstPort, first uint16, n int) {
	t.Helper()
	for i := range n {
		key := portmapSessionKey{
			SrcIp:    ipToUint32(net.ParseIP(dstIP)),
			DstIp:    ipToUint32(net.ParseIP(snatIP)),
			SrcPort:  htons(dstPort),
			DstPort:  htons(first + uint16(i)),
			Protocol: ipprotoUDP,
		}
		value := portmapIngressSession{Version: 3, VmIp: ipToUint32(net.ParseIP(hairpinVmBIP)), VmPort: htons(50000 + uint16(i))}
		if err := env.ingress.Put(&key, &value); err != nil {
			t.Fatalf("seed ingress session for port %d: %v", first+uint16(i), err)
		}
	}
}

func (env *portmapTestEnv) udpEgressSession(t *testing.T, srcIP, dstIP string, sport, dport uint16, version uint32) (portmapNatSession, bool) {
	t.Helper()
	key := portmapSessionKey{
		SrcIp:    ipToUint32(net.ParseIP(srcIP)),
		DstIp:    ipToUint32(net.ParseIP(dstIP)),
		SrcPort:  htons(sport),
		DstPort:  htons(dport),
		Version:  version,
		Protocol: ipprotoUDP,
	}
	var sess portmapNatSession
	if err := env.egress.Lookup(&key, &sess); err != nil {
		return portmapNatSession{}, false
	}
	return sess, true
}

func (env *portmapTestEnv) runUDPFromCube(t *testing.T, pkt []byte) uint32 {
	t.Helper()
	env.resetRedirectLog(t)
	ret, _, err := env.fromCube.Test(pkt)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF test-run unavailable: %v", err)
		}
		t.Fatalf("run from_cube: %v", err)
	}
	return ret
}

func TestSNATAllocationLeavesARunTakenByAnotherSlot(t *testing.T) {
	env := loadPortmapTestEnv(t)
	env.setMvmMeta(t, 7, hairpinVmAIP)
	env.setSnatIPs(t, hairpinCustomSnat, hairpinSnatPort)
	env.takePorts(t, hairpinCustomSnat, snatAllocDNSServer, snatAllocDNSPort, hairpinSnatPort, snatAllocTakenRun)

	ret := env.runUDPFromCube(t, buildUDPPacket(hairpinInnerIP, snatAllocDNSServer, hairpinClientPort, snatAllocDNSPort))
	if ret != tcActRedirectRet {
		t.Fatalf("from_cube returned %d, want TC_ACT_REDIRECT: the query was dropped although the port range is almost empty", ret)
	}
	sess, ok := env.udpEgressSession(t, hairpinVmAIP, snatAllocDNSServer, hairpinClientPort, snatAllocDNSPort, 7)
	if !ok {
		t.Fatal("no egress session for the forwarded query")
	}
	port := ntohsPort(sess.NodePort)
	if port >= hairpinSnatPort && port < hairpinSnatPort+snatAllocTakenRun {
		t.Fatalf("allocated SNAT port %d inside the taken run [%d, %d)", port, hairpinSnatPort, hairpinSnatPort+snatAllocTakenRun)
	}
	if port < hairpinSnatPort {
		t.Fatalf("allocated SNAT port %d below the SNAT range start %d", port, hairpinSnatPort)
	}

	ret = env.runUDPFromCube(t, buildUDPPacket(hairpinInnerIP, snatAllocDNSServer, hairpinClientPort+1, snatAllocDNSPort))
	if ret != tcActRedirectRet {
		t.Fatalf("second query: from_cube returned %d, want TC_ACT_REDIRECT", ret)
	}
	next, ok := env.udpEgressSession(t, hairpinVmAIP, snatAllocDNSServer, hairpinClientPort+1, snatAllocDNSPort, 7)
	if !ok {
		t.Fatal("no egress session for the second query")
	}
	// A jump to the last port wraps the cursor to the range start, which is
	// inside the taken run; that one case legitimately jumps again.
	if got := ntohsPort(next.NodePort); port != 0xffff && got != port+1 {
		t.Fatalf("second query got SNAT port %d, want %d (the cursor continues after the jump)", got, port+1)
	}
}

func TestSNATAllocationStaysSequentialWithoutCollision(t *testing.T) {
	env := loadPortmapTestEnv(t)
	env.setMvmMeta(t, 7, hairpinVmAIP)
	env.setSnatIPs(t, hairpinCustomSnat, hairpinSnatPort)

	for i := range uint16(3) {
		sport := hairpinClientPort + i
		if ret := env.runUDPFromCube(t, buildUDPPacket(hairpinInnerIP, snatAllocDNSServer, sport, snatAllocDNSPort)); ret != tcActRedirectRet {
			t.Fatalf("query %d: from_cube returned %d, want TC_ACT_REDIRECT", i, ret)
		}
		sess, ok := env.udpEgressSession(t, hairpinVmAIP, snatAllocDNSServer, sport, snatAllocDNSPort, 7)
		if !ok {
			t.Fatalf("query %d: no egress session", i)
		}
		if got := ntohsPort(sess.NodePort); got != hairpinSnatPort+i {
			t.Fatalf("query %d got SNAT port %d, want %d", i, got, hairpinSnatPort+i)
		}
	}
}
