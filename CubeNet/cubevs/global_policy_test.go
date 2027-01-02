package cubevs

import (
	"encoding/binary"
	"net"
	"reflect"
	"testing"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

var rfc6890TestCIDRs = []string{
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

func TestGlobalPolicyTargetValidation(t *testing.T) {
	denyValid := map[string]string{
		"10.0.0.0/8":     "10.0.0.0/8",
		"169.254.0.1/16": "169.254.0.0/16",
		"0.0.0.0/0":      "0.0.0.0/0",
	}
	for raw, want := range denyValid {
		_, got, err := ParseGlobalDenyTarget(raw)
		if err != nil {
			t.Fatalf("ParseGlobalDenyTarget(%q) unexpected error: %v", raw, err)
		}
		if got != want {
			t.Fatalf("ParseGlobalDenyTarget(%q) = %q, want %q", raw, got, want)
		}
	}

	for _, raw := range []string{"", "10.0.0.1", "10.0.0.1:53:udp", "example.com", "fe80::/10"} {
		if _, got, err := ParseGlobalDenyTarget(raw); err == nil {
			t.Fatalf("ParseGlobalDenyTarget(%q) = %q, want error", raw, got)
		}
	}

	for _, cidr := range rfc6890TestCIDRs {
		if _, _, err := ParseGlobalDenyTarget(cidr); err != nil {
			t.Fatalf("rfc6890TestCIDRs entry %q invalid: %v", cidr, err)
		}
	}
}

func TestCompileGlobalEgressPolicy(t *testing.T) {
	ip := ipToUint32(net.ParseIP("10.20.0.5"))
	got, err := compileGlobalEgressPolicy(GlobalEgressPolicyOptions{
		DenyOut: []string{"10.20.0.0/24"},
		SkipOut: []string{"10.20.0.5/24", "10.20.0.5/32:443:TCP", "10.20.0.5:443:tcp", "10.20.0.5:icmp"},
	})
	want := map[lpmKeyV3]uint32{
		{Prefixlen: 24, IP: ipToUint32(net.ParseIP("10.20.0.0"))}:          globalEgressDeny,
		{Prefixlen: 56, IP: ip, Port: htons(443), Proto: unix.IPPROTO_TCP}: globalEgressSkip,
		{Prefixlen: 56, IP: ip, Proto: unix.IPPROTO_ICMP}:                  globalEgressSkip,
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("compiled policy = %v, %v; want %v", got, err, want)
	}
	if _, err := compileGlobalEgressPolicy(GlobalEgressPolicyOptions{SkipOut: []string{"example.org:443:tcp"}}); err == nil {
		t.Fatal("accepted a domain in the global exception list")
	}
}

func TestGlobalEgressDiffOrder(t *testing.T) {
	k := func(bits uint32) lpmKeyV3 { return lpmKeyV3{Prefixlen: bits, IP: ipToUint32(net.ParseIP("10.0.0.0"))} }
	old := map[lpmKeyV3]uint32{k(8): globalEgressDeny, k(16): globalEgressSkip, k(24): globalEgressDeny, k(28): globalEgressSkip}
	next := map[lpmKeyV3]uint32{k(8): globalEgressDeny, k(12): globalEgressSkip, k(20): globalEgressDeny, k(28): globalEgressDeny}
	puts, deletes := diffGlobalEgress(old, next)
	if !reflect.DeepEqual(puts, []lpmKeyV3{k(28), k(20), k(12)}) || !reflect.DeepEqual(deletes, []lpmKeyV3{k(16), k(24)}) {
		t.Fatalf("unexpected order: puts=%v deletes=%v", puts, deletes)
	}
	// Retry after a partial write, including a same-key action change.
	old[k(28)] = globalEgressDeny
	puts, _ = diffGlobalEgress(old, next)
	if !reflect.DeepEqual(puts, []lpmKeyV3{k(20), k(12)}) {
		t.Fatalf("retry puts = %v", puts)
	}
}

func TestGlobalEgressDeniedBPF(t *testing.T) {
	spec, err := loadEgresspolicy()
	if err != nil {
		t.Fatalf("load egresspolicy spec: %v", err)
	}
	for name, mapSpec := range spec.Maps {
		switch name {
		case ".rodata", "allow_out_v3", "deny_out", MapNameGlobalEgress, "dns_learn_ipchk", "ingress_sessions":
			mapSpec.Pinning = ebpf.PinNone
		default:
			delete(spec.Maps, name)
		}
	}
	coll, err := ebpf.NewCollection(spec)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF unavailable: %v", err)
		}
		t.Fatalf("load collection: %v", err)
	}
	defer coll.Close()

	prog := coll.Programs["test_global_egress_denied"]
	denyMap := coll.Maps[MapNameGlobalEgress]

	denyDesired, err := compileGlobalEgressPolicy(GlobalEgressPolicyOptions{
		DenyOut: rfc6890TestCIDRs,
	})
	if err != nil {
		t.Fatalf("compileGlobalEgressPolicy: %v", err)
	}
	if err := syncGlobalEgressMap(denyMap, denyDesired); err != nil {
		t.Fatalf("syncGlobalEgressMap: %v", err)
	}

	gotDeny, err := dumpGlobalEgressMapEntries(denyMap)
	if err != nil {
		t.Fatalf("dumpGlobalEgressMapEntries: %v", err)
	}
	if len(gotDeny) != len(rfc6890TestCIDRs) {
		t.Fatalf("dump deny len = %d, want %d", len(gotDeny), len(rfc6890TestCIDRs))
	}

	check := func(dst string, dport uint16, proto uint8, wantDenied bool) {
		t.Helper()
		var buf [20]byte
		binary.LittleEndian.PutUint32(buf[4:8], ipToUint32(net.ParseIP(dst).To4()))
		binary.LittleEndian.PutUint16(buf[8:10], htons(dport))
		buf[11] = proto
		ret, out, err := prog.Test(buf[:])
		if err != nil {
			t.Fatalf("prog.Test(%s:%d/%d): %v", dst, dport, proto, err)
		}
		if ret != 0 {
			t.Fatalf("prog.Test returned %d, want TC_ACT_OK", ret)
		}
		gotDenied := out[10] != 0
		if gotDenied != wantDenied {
			t.Fatalf("global_egress_denied(%s:%d proto=%d) = %v, want %v", dst, dport, proto, gotDenied, wantDenied)
		}
	}

	// Default non-public ranges denied.
	check("169.254.169.254", 80, unix.IPPROTO_TCP, true)
	check("100.100.100.200", 80, unix.IPPROTO_TCP, true)
	check("127.0.0.1", 9091, unix.IPPROTO_TCP, true)
	check("0.0.0.1", 80, unix.IPPROTO_TCP, true)
	check("203.0.113.10", 443, unix.IPPROTO_TCP, true)
	// Public IP allowed.
	check("1.1.1.1", 443, unix.IPPROTO_TCP, false)

	// Re-sync with narrowed entries deletes stale rows cleanly.
	denyDesired2, err := compileGlobalEgressPolicy(GlobalEgressPolicyOptions{
		DenyOut: []string{"10.0.0.0/8", "10.30.0.42/32"},
		SkipOut: []string{"10.30.0.0/16", "10.30.0.42:443:tcp", "10.96.0.10:53:udp", "10.96.0.10:icmp"},
	})
	if err != nil {
		t.Fatalf("compileGlobalEgressPolicy second: %v", err)
	}
	if err := syncGlobalEgressMap(denyMap, denyDesired2); err != nil {
		t.Fatalf("syncGlobalEgressMap second: %v", err)
	}
	gotDeny2, err := dumpGlobalEgressMapEntries(denyMap)
	if err != nil {
		t.Fatalf("dumpGlobalEgressMapEntries second: %v", err)
	}
	want := []GlobalEgressEntryDump{
		{"10.0.0.0/8", "deny"}, {"10.30.0.0/16", "skip"}, {"10.30.0.42/32", "deny"},
		{"10.30.0.42:443:tcp", "skip"}, {"10.96.0.10:53:udp", "skip"}, {"10.96.0.10:icmp", "skip"},
	}
	if !reflect.DeepEqual(gotDeny2, want) {
		t.Fatalf("dump = %v, want %v", gotDeny2, want)
	}
	check("10.30.0.41", 8443, unix.IPPROTO_TCP, false)
	check("10.30.0.42", 8443, unix.IPPROTO_TCP, true)
	check("10.30.0.42", 443, unix.IPPROTO_TCP, false)
	check("10.30.0.42", 443, unix.IPPROTO_UDP, true)
	check("10.96.0.10", 53, unix.IPPROTO_UDP, false)
	check("10.96.0.10", 53, unix.IPPROTO_TCP, true)
	check("10.96.0.10", 0, unix.IPPROTO_ICMP, false)
	check("169.254.169.254", 80, unix.IPPROTO_TCP, false)

	key, _, _ := ParseGlobalDenyTarget("10.30.0.0/16")
	if err := denyMap.Put(key, uint32(99)); err != nil {
		t.Fatal(err)
	}
	check("10.30.0.41", 8443, unix.IPPROTO_TCP, true)
	if err := syncGlobalEgressMap(denyMap, denyDesired2); err != nil {
		t.Fatal(err)
	}
	check("10.30.0.41", 8443, unix.IPPROTO_TCP, false)
	// Disabling enforcement empties both kinds of rows.
	if err := syncGlobalEgressMap(denyMap, nil); err != nil {
		t.Fatalf("syncGlobalEgressMap empty: %v", err)
	}
	check("10.30.0.42", 8443, unix.IPPROTO_TCP, false)
	check("10.96.0.10", 53, unix.IPPROTO_UDP, false)
}

func (env *portmapTestEnv) runFromCubeRaw(t *testing.T, pkt []byte) (uint32, portmapRedirectRecord) {
	t.Helper()
	env.resetRedirectLog(t)
	ret, _, err := env.fromCube.Test(pkt)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF test-run unavailable: %v", err)
		}
		t.Fatalf("run from_cube: %v", err)
	}
	return ret, env.readRedirectLog(t)
}

func buildICMPPacket(srcIP, dstIP string, icmpType, icmpCode uint8, id, seq uint16) []byte {
	pkt := make([]byte, 14+20+8)
	copy(pkt[0:6], []byte{0x20, 0x90, 0x6f, 0xcf, 0xcf, 0xcf})
	copy(pkt[6:12], []byte{0x20, 0x90, 0x6f, 0xfc, 0xfc, 0xfc})
	binary.BigEndian.PutUint16(pkt[12:14], 0x0800)

	ip := pkt[14:34]
	ip[0] = 0x45
	binary.BigEndian.PutUint16(ip[2:4], 28)
	ip[8] = 64
	ip[9] = unix.IPPROTO_ICMP
	copy(ip[12:16], net.ParseIP(srcIP).To4())
	copy(ip[16:20], net.ParseIP(dstIP).To4())

	icmp := pkt[34:42]
	icmp[0] = icmpType
	icmp[1] = icmpCode
	binary.BigEndian.PutUint16(icmp[4:6], id)
	binary.BigEndian.PutUint16(icmp[6:8], seq)
	return pkt
}

func TestGlobalSkipDefersToSandboxDenyAndL7(t *testing.T) {
	env := loadPortmapTestEnv(t)
	env.setMvmMeta(t, 7, hairpinVmAIP)
	env.setSnatIPs(t, hairpinNodeIP, hairpinSnatPort)
	const target = "10.20.0.5"
	env.setGlobalPolicy(t, []string{"10.0.0.0/8"}, target+":443:tcp")
	deny := env.newInnerMap(t, env.denyInner, "deny_all")
	if err := deny.Put(lpmKey{}, uint32(1)); err != nil {
		t.Fatal(err)
	}
	if err := env.denyOut.Put(&env.ifindex, deny); err != nil {
		t.Fatal(err)
	}
	syn := buildTCPPacket(hairpinInnerIP, target, hairpinClientPort, 443, 1000, 0, tcpFlagSYN)
	ret, out, rec := env.runFromCube(t, syn)
	if ret != tcActRedirectRet || rec.Ifindex != env.ifindex || !out.rst {
		t.Fatalf("SKIP bypassed sandbox deny: ret=%d rst=%v rec=%+v", ret, out.rst, rec)
	}

	allow := env.newInnerMap(t, env.allowInner, "allow_l7")
	key := lpmKeyV3{Prefixlen: 58, IP: ipToUint32(net.ParseIP(target)), Port: htons(443), Proto: ipprotoTCP}
	val := netPolicyValueV3{KeyPrefixlen: 58, Flags: netPolicyFlagL7Required, Scheme: L7SchemeHTTPS}
	if err := allow.Put(key, val); err != nil {
		t.Fatal(err)
	}
	if err := env.allowOut.Put(&env.ifindex, allow); err != nil {
		t.Fatal(err)
	}
	ret, _, rec = env.runFromCube(t, syn)
	sess, ok := env.egressSession(t, hairpinVmAIP, target, hairpinClientPort, 443, 7)
	if ret != tcActRedirectRet || rec.Ifindex != hairpinGwIfindex || !ok || sess.L7Scheme != uint8(L7SchemeHTTPS) {
		t.Fatalf("SKIP did not preserve HTTPS interception: ret=%d rec=%+v session=%+v", ret, rec, sess)
	}
}

func TestGlobalDenyOverridesSandboxAllowAndRevokesEstablishedSessions(t *testing.T) {
	env := loadPortmapTestEnv(t)
	env.setMvmMeta(t, 7, hairpinVmAIP)
	env.setSnatIPs(t, hairpinNodeIP, hairpinSnatPort)

	const privateTarget = "10.20.0.5"
	const targetPort = uint16(8080)

	// Sandbox explicitly puts privateTarget/32 in allow_out_v3 AND denies 10.0.0.0/8.
	allowInner := env.newInnerMap(t, env.allowInner, "allow_private")
	allowKey := lpmKeyV3{Prefixlen: 32, IP: ipToUint32(net.ParseIP(privateTarget).To4())}
	allowVal := netPolicyValueV3{KeyPrefixlen: 32}
	if err := allowInner.Put(&allowKey, &allowVal); err != nil {
		t.Fatalf("put sandbox allow: %v", err)
	}
	if err := env.allowOut.Put(&env.ifindex, allowInner); err != nil {
		t.Fatalf("attach sandbox allow: %v", err)
	}
	denyInner := env.newInnerMap(t, env.denyInner, "deny_private")
	denyKey := lpmKey{Prefixlen: 8, IP: ipToUint32(net.ParseIP("10.0.0.0").To4())}
	one := uint32(1)
	if err := denyInner.Put(&denyKey, &one); err != nil {
		t.Fatalf("put sandbox deny: %v", err)
	}
	if err := env.denyOut.Put(&env.ifindex, denyInner); err != nil {
		t.Fatalf("attach sandbox deny: %v", err)
	}

	// 1) Global DENY must reject SYN even with a sandbox grant.
	deny := []string{"10.0.0.0/8"}
	env.setGlobalPolicy(t, deny)
	syn := buildTCPPacket(hairpinInnerIP, privateTarget, hairpinClientPort, targetPort, 1000, 0, tcpFlagSYN)
	ret, out, rec := env.runFromCube(t, syn)
	if ret != tcActRedirectRet || rec.Ifindex != env.ifindex || !out.rst {
		t.Fatalf("SYN to globally denied IP: ret=%d rst=%v rec=%+v, want RST back to TAP", ret, out.rst, rec)
	}
	if _, ok := env.egressSession(t, hairpinVmAIP, privateTarget, hairpinClientPort, targetPort, 7); ok {
		t.Fatal("globally denied SYN unexpectedly created an egress session")
	}

	// 2) Add exceptions for these flows only, keeping the CIDR denial.
	env.setGlobalPolicy(t, deny, privateTarget+":8080:tcp", privateTarget+":5353:udp", privateTarget+":icmp")
	ret, _, rec = env.runFromCube(t, syn)
	if ret != tcActRedirectRet || rec.Ifindex != hairpinNodeIfindex {
		t.Fatalf("SYN with SKIP: ret=%d rec=%+v, want redirect to node NIC", ret, rec)
	}
	if _, ok := env.egressSession(t, hairpinVmAIP, privateTarget, hairpinClientPort, targetPort, 7); !ok {
		t.Fatal("expected established TCP egress session")
	}

	// Also establish UDP and ICMP sessions to privateTarget.
	udpPkt := buildUDPPacket(hairpinInnerIP, privateTarget, 41000, 5353)
	if ret, rec := env.runFromCubeRaw(t, udpPkt); ret != tcActRedirectRet || rec.Ifindex != hairpinNodeIfindex {
		t.Fatalf("UDP with SKIP: ret=%d rec=%+v, want redirect", ret, rec)
	}
	icmpPkt := buildICMPPacket(hairpinInnerIP, privateTarget, 8, 0, 1234, 1)
	if ret, rec := env.runFromCubeRaw(t, icmpPkt); ret != tcActRedirectRet || rec.Ifindex != hairpinNodeIfindex {
		t.Fatalf("ICMP with SKIP: ret=%d rec=%+v, want redirect", ret, rec)
	}

	// 3) Remove the SKIP rows while sessions are live.
	// Next packet on TCP/UDP/ICMP must be blocked immediately AND delete session.
	env.setGlobalPolicy(t, deny)

	ack := buildTCPPacket(hairpinInnerIP, privateTarget, hairpinClientPort, targetPort, 1001, 2001, tcpFlagACK)
	ret, out, rec = env.runFromCube(t, ack)
	if ret != tcActRedirectRet || rec.Ifindex != env.ifindex || !out.rst {
		t.Fatalf("established TCP ACK after global revoke: ret=%d rst=%v rec=%+v, want RST", ret, out.rst, rec)
	}
	if _, ok := env.egressSession(t, hairpinVmAIP, privateTarget, hairpinClientPort, targetPort, 7); ok {
		t.Fatal("globally revoked TCP session was not deleted from egress_sessions")
	}

	// RST packet to denied IP must drop without sending another RST.
	rst := buildTCPPacket(hairpinInnerIP, privateTarget, hairpinClientPort, targetPort, 1001, 2001, tcpFlagRST)
	if ret, rec := env.runFromCubeRaw(t, rst); ret != 2 || rec.Calls != 0 {
		t.Fatalf("RST to globally denied IP: ret=%d rec=%+v, want TC_ACT_SHOT with no redirect", ret, rec)
	}

	if ret, rec := env.runFromCubeRaw(t, udpPkt); ret != 2 || rec.Calls != 0 {
		t.Fatalf("established UDP after global revoke: ret=%d rec=%+v, want TC_ACT_SHOT", ret, rec)
	}
	udpKey := portmapSessionKey{
		SrcIp:    ipToUint32(net.ParseIP(hairpinVmAIP)),
		DstIp:    ipToUint32(net.ParseIP(privateTarget)),
		SrcPort:  htons(41000),
		DstPort:  htons(5353),
		Version:  7,
		Protocol: unix.IPPROTO_UDP,
	}
	var dummySess portmapNatSession
	if err := env.egress.Lookup(&udpKey, &dummySess); err == nil {
		t.Fatal("globally revoked UDP session was not deleted from egress_sessions")
	}

	if ret, rec := env.runFromCubeRaw(t, icmpPkt); ret != 2 || rec.Calls != 0 {
		t.Fatalf("established ICMP after global revoke: ret=%d rec=%+v, want TC_ACT_SHOT", ret, rec)
	}
	icmpKey := portmapSessionKey{
		SrcIp:    ipToUint32(net.ParseIP(hairpinVmAIP)),
		DstIp:    ipToUint32(net.ParseIP(privateTarget)),
		SrcPort:  htons(1234),
		DstPort:  0,
		Version:  7,
		Protocol: unix.IPPROTO_ICMP,
	}
	if err := env.egress.Lookup(&icmpKey, &dummySess); err == nil {
		t.Fatal("globally revoked ICMP session was not deleted from egress_sessions")
	}

	// DNS query UDP/53 to a globally denied DNS server must be dropped upfront.
	dnsPkt := buildUDPPacket(hairpinInnerIP, privateTarget, 41001, 53)
	if ret, rec := env.runFromCubeRaw(t, dnsPkt); ret != 2 || rec.Calls != 0 {
		t.Fatalf("UDP/53 DNS to globally denied IP: ret=%d rec=%+v, want TC_ACT_SHOT", ret, rec)
	}
}

func (env *portmapTestEnv) setGlobalPolicy(t *testing.T, deny []string, skip ...string) {
	t.Helper()
	d, err := compileGlobalEgressPolicy(GlobalEgressPolicyOptions{DenyOut: deny, SkipOut: skip})
	if err != nil {
		t.Fatal(err)
	}
	if err := syncGlobalEgressMap(env.coll.Maps[MapNameGlobalEgress], d); err != nil {
		t.Fatal(err)
	}
}

func TestPortMappingUnsolicitedNonSYNEgressBlocked(t *testing.T) {
	env := loadPortmapTestEnv(t)
	env.setMvmMeta(t, 3, hairpinVmBIP)
	env.setLocalMapping(t)
	env.setSnatIPs(t, hairpinNodeIP, hairpinSnatPort)

	// Without an inbound PORT_MAPPING_PACKET session in egress_sessions, a
	// sandbox sourcing non-SYN packets from its mapped listen port must be
	// dropped rather than forwarded statelessly around egress policy.
	for _, tc := range []struct {
		name  string
		flags uint8
	}{
		{"ACK", tcpFlagACK},
		{"SYN+ACK", tcpFlagSYN | tcpFlagACK},
		{"FIN+ACK", tcpFlagFIN | tcpFlagACK},
		{"RST", tcpFlagRST},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := buildTCPPacket(hairpinInnerIP, "169.254.169.254", hairpinListenPort, 80, 5000, 1001, tc.flags)
			ret, rec := env.runFromCubeRaw(t, in)
			if ret != 2 || rec.Calls != 0 {
				t.Fatalf("unsolicited %s from mapped port: ret=%d rec=%+v, want TC_ACT_SHOT with no redirect", tc.name, ret, rec)
			}
		})
	}
}

func TestGatewayTrafficHardening(t *testing.T) {
	env := loadPortmapTestEnv(t)
	env.setMvmMeta(t, 3, hairpinVmBIP)
	env.setGlobalPolicy(t, []string{"0.0.0.0/0"})

	const mvmGatewayIP = "169.254.68.5"

	// Valid ICMP Echo Request to mvm_gateway_ip is forwarded to cube-dev.
	echo := buildICMPPacket(hairpinInnerIP, mvmGatewayIP, 8, 0, 1, 1)
	if ret, rec := env.runFromCubeRaw(t, echo); ret != tcActRedirectRet || rec.Ifindex != hairpinGwIfindex || rec.Flags != bpfFIngressFlag {
		t.Fatalf("ICMP Echo to gateway: ret=%d rec=%+v, want redirect to cube-dev ingress", ret, rec)
	}

	// Valid ICMP Echo Reply to mvm_gateway_ip (response to host/Cubelet ping
	// probe SNATed by localgw) must also be forwarded to cube-dev.
	echoReply := buildICMPPacket(hairpinInnerIP, mvmGatewayIP, 0, 0, 1, 1)
	if ret, rec := env.runFromCubeRaw(t, echoReply); ret != tcActRedirectRet || rec.Ifindex != hairpinGwIfindex || rec.Flags != bpfFIngressFlag {
		t.Fatalf("ICMP Echo Reply to gateway: ret=%d rec=%+v, want redirect to cube-dev ingress", ret, rec)
	}

	// ICMP Echo with non-zero code must be dropped.
	badCode := buildICMPPacket(hairpinInnerIP, mvmGatewayIP, 8, 1, 1, 1)
	if ret, rec := env.runFromCubeRaw(t, badCode); ret != 2 || rec.Calls != 0 {
		t.Fatalf("ICMP Echo with code=1 to gateway: ret=%d rec=%+v, want TC_ACT_SHOT", ret, rec)
	}

	// Non-Echo ICMP (e.g. Redirect Type 5) to mvm_gateway_ip must be dropped.
	redir := buildICMPPacket(hairpinInnerIP, mvmGatewayIP, 5, 0, 1, 1)
	if ret, rec := env.runFromCubeRaw(t, redir); ret != 2 || rec.Calls != 0 {
		t.Fatalf("ICMP Redirect to gateway: ret=%d rec=%+v, want TC_ACT_SHOT", ret, rec)
	}

	// Fragmented ICMP Echo (MF flag) to mvm_gateway_ip must be dropped.
	fragEcho := buildICMPPacket(hairpinInnerIP, mvmGatewayIP, 8, 0, 1, 1)
	// Set IPv4 MF flag (0x2000) in frag_off (IP header bytes 6..7 -> pkt[20:22]).
	binary.BigEndian.PutUint16(fragEcho[20:22], 0x2000)
	if ret, rec := env.runFromCubeRaw(t, fragEcho); ret != 2 || rec.Calls != 0 {
		t.Fatalf("fragmented ICMP (MF) to gateway: ret=%d rec=%+v, want TC_ACT_SHOT", ret, rec)
	}

	// Non-zero fragment offset (without MF) must also be dropped upfront.
	fragOffEcho := buildICMPPacket(hairpinInnerIP, mvmGatewayIP, 8, 0, 1, 1)
	binary.BigEndian.PutUint16(fragOffEcho[20:22], 0x0008)
	if ret, rec := env.runFromCubeRaw(t, fragOffEcho); ret != 2 || rec.Calls != 0 {
		t.Fatalf("fragmented ICMP (offset>0) to gateway: ret=%d rec=%+v, want TC_ACT_SHOT", ret, rec)
	}
}

func TestCompileGlobalEgressPolicyExceedsKernelCapacity(t *testing.T) {
	tooMany := make([]string, 0, MaxGlobalPolicyEntries+1)
	for i := 0; i < MaxGlobalPolicyEntries+1; i++ {
		b1 := (i >> 8) & 0xff
		b2 := i & 0xff
		tooMany = append(tooMany, net.IPv4(10, byte(b1), byte(b2), 1).String()+"/32")
	}
	if _, err := compileGlobalEgressPolicy(GlobalEgressPolicyOptions{DenyOut: tooMany}); err == nil {
		t.Fatal("expected error when deny_out exceeds MaxGlobalPolicyEntries")
	}
}

func TestHairpinBlockedWhenNodeIPInGlobalDenyOut(t *testing.T) {
	env := loadPortmapTestEnv(t)
	env.setMvmMeta(t, 7, hairpinVmAIP)
	env.setRemoteMapping(t)
	env.setSnatIPs(t, hairpinNodeIP, hairpinSnatPort)

	env.setGlobalPolicy(t, []string{hairpinNodeIP + "/32"})

	// With nodenic_ip/32 denied by global_egress, same-host
	// nodeIP:hostPort hairpin is rejected.
	syn := buildTCPPacket(hairpinInnerIP, hairpinNodeIP, hairpinClientPort, hairpinHostPort, 1000, 0, tcpFlagSYN)
	ret, out, rec := env.runFromCube(t, syn)
	if ret != tcActRedirectRet || rec.Ifindex != env.ifindex || !out.rst {
		t.Fatalf("hairpin with global DENY: ret=%d rst=%v rec=%+v, want RST", ret, out.rst, rec)
	}
}

type nodenicPortmapTestEnv struct {
	fromWorld *ebpf.Program
	egressMap *ebpf.Map
}

func loadNodenicPortmapTestEnv(t *testing.T) *nodenicPortmapTestEnv {
	t.Helper()
	// Probe the skb->ifindex the kernel assigns to BPF_PROG_TEST_RUN skbs
	// (probe_ifindex stores skb->ifindex in redirect_log.flags).
	probeEnv := loadPortmapTestEnv(t)
	skbIfindex := uint32(probeEnv.readRedirectLog(t).Flags)

	spec, err := loadNodenic()
	if err != nil {
		t.Fatalf("load nodenic spec: %v", err)
	}
	if err := spec.Variables["nodenic_ifindex"].Set(skbIfindex); err != nil {
		t.Fatalf("set nodenic_ifindex: %v", err)
	}
	for _, mapSpec := range spec.Maps {
		mapSpec.Pinning = ebpf.PinNone
	}
	coll, err := ebpf.NewCollection(spec)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF unavailable: %v", err)
		}
		t.Fatalf("load nodenic collection: %v", err)
	}
	t.Cleanup(coll.Close)

	fromWorld := coll.Programs["from_world"]
	remoteMap := coll.Maps["remote_port_mapping"]
	metaMap := coll.Maps["ifindex_to_mvmmeta"]
	egressMap := coll.Maps["egress_sessions"]
	if fromWorld == nil || remoteMap == nil || metaMap == nil || egressMap == nil {
		t.Fatal("expected nodenic program/maps missing")
	}

	// Register port mapping: nodeIP:20080 -> tap ifindex 100 :80 (vmIP 192.168.0.20, gen 3).
	hostPortKey := htons(hairpinHostPort)
	mvmPortVal := portmapMvmPort{Ifindex: hairpinBTapIfidx, ListenPort: htons(hairpinListenPort)}
	if err := remoteMap.Put(&hostPortKey, &mvmPortVal); err != nil {
		t.Fatalf("put remote_port_mapping: %v", err)
	}
	tapKey := hairpinBTapIfidx
	metaVal := portmapMvmMeta{Ip: ipToUint32(net.ParseIP(hairpinVmBIP)), Version: 3}
	if err := metaMap.Put(&tapKey, &metaVal); err != nil {
		t.Fatalf("put ifindex_to_mvmmeta: %v", err)
	}

	return &nodenicPortmapTestEnv{
		fromWorld: fromWorld,
		egressMap: egressMap,
	}
}

func TestNodenicPortMappingRejectsUnsolicitedNonSYN(t *testing.T) {
	env := loadNodenicPortmapTestEnv(t)

	pmKey := portmapSessionKey{
		SrcIp:    ipToUint32(net.ParseIP(hairpinVmBIP)),
		DstIp:    ipToUint32(net.ParseIP(hairpinExternalIP)),
		SrcPort:  htons(hairpinListenPort),
		DstPort:  htons(54321),
		Version:  0,
		Protocol: ipprotoTCP,
	}

	// 1) Unsolicited non-SYN ACK with no active session must NOT create a
	// PORT_MAPPING_PACKET session and must reply with RST (TC_ACT_REDIRECT).
	ackPkt := buildTCPPacket(hairpinExternalIP, hairpinNodeIP, 54321, hairpinHostPort, 1000, 2000, tcpFlagACK)
	ret, out, err := env.fromWorld.Test(ackPkt)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF test-run unavailable: %v", err)
		}
		t.Fatalf("from_world ACK test: %v", err)
	}
	var sess portmapNatSession
	if err := env.egressMap.Lookup(&pmKey, &sess); err == nil {
		t.Fatal("unsolicited ACK unexpectedly created a PORT_MAPPING_PACKET session")
	}
	parsed := parseTCPPacket(t, out)
	if ret != tcActRedirectRet || !parsed.rst {
		t.Fatalf("unsolicited ACK: ret=%d rst=%v, want TC_ACT_REDIRECT with RST", ret, parsed.rst)
	}

	// 2) Unsolicited RST with no active session must drop cleanly (TC_ACT_SHOT=2).
	rstPkt := buildTCPPacket(hairpinExternalIP, hairpinNodeIP, 54321, hairpinHostPort, 1000, 2000, tcpFlagRST)
	ret, _, err = env.fromWorld.Test(rstPkt)
	if err != nil {
		t.Fatalf("from_world RST test: %v", err)
	}
	if ret != 2 {
		t.Fatalf("unsolicited RST: ret=%d, want TC_ACT_SHOT(2)", ret)
	}

	// 3) Client SYN must create a PORT_MAPPING_PACKET session.
	synPkt := buildTCPPacket(hairpinExternalIP, hairpinNodeIP, 54321, hairpinHostPort, 1000, 0, tcpFlagSYN)
	if _, _, err := env.fromWorld.Test(synPkt); err != nil {
		t.Fatalf("from_world SYN test: %v", err)
	}
	if err := env.egressMap.Lookup(&pmKey, &sess); err != nil {
		t.Fatalf("client SYN did not create PORT_MAPPING_PACKET session: %v", err)
	}
	if sess.Gen != 3 {
		t.Fatalf("created session gen = %d, want 3", sess.Gen)
	}
}

// HostPort remains stateful even with global_egress empty. After
// session expiry, neither direction may rebuild a session from a non-SYN.
func TestPortMappingReapedSessionNotRebuiltWithEmptyGlobalPolicy(t *testing.T) {
	// Part 1: Inbound (nodenic from_world) — establish via SYN, reap session,
	// then verify a resuming client non-SYN ACK gets RST and does not rebuild.
	t.Run("inbound_nodenic_resets_after_reap", func(t *testing.T) {
		env := loadNodenicPortmapTestEnv(t)

		const clientPort = 54322
		pmKey := portmapSessionKey{
			SrcIp:    ipToUint32(net.ParseIP(hairpinVmBIP)),
			DstIp:    ipToUint32(net.ParseIP(hairpinExternalIP)),
			SrcPort:  htons(hairpinListenPort),
			DstPort:  htons(clientPort),
			Version:  0,
			Protocol: ipprotoTCP,
		}

		// Open session via client SYN.
		synPkt := buildTCPPacket(hairpinExternalIP, hairpinNodeIP, clientPort, hairpinHostPort, 1000, 0, tcpFlagSYN)
		if _, _, err := env.fromWorld.Test(synPkt); err != nil {
			if bpfTestUnavailable(err) {
				t.Skipf("kernel BPF test-run unavailable: %v", err)
			}
			t.Fatalf("from_world SYN test: %v", err)
		}
		var sess portmapNatSession
		if err := env.egressMap.Lookup(&pmKey, &sess); err != nil {
			t.Fatalf("client SYN did not create PORT_MAPPING_PACKET session: %v", err)
		}

		// Simulate the 3h tcpCTEstablished reaper removing the idle session.
		if err := env.egressMap.Delete(&pmKey); err != nil {
			t.Fatalf("delete reaped session: %v", err)
		}

		// Subsequent client non-SYN ACK must NOT reconstruct the session and must RST.
		ackPkt := buildTCPPacket(hairpinExternalIP, hairpinNodeIP, clientPort, hairpinHostPort, 1001, 2001, tcpFlagACK)
		ret, out, err := env.fromWorld.Test(ackPkt)
		if err != nil {
			t.Fatalf("from_world post-reap ACK test: %v", err)
		}
		if err := env.egressMap.Lookup(&pmKey, &sess); err == nil {
			t.Fatal("post-reap client ACK unexpectedly reconstructed PORT_MAPPING_PACKET session")
		}
		parsed := parseTCPPacket(t, out)
		if ret != tcActRedirectRet || !parsed.rst {
			t.Fatalf("post-reap client ACK: ret=%d rst=%v, want TC_ACT_REDIRECT with RST", ret, parsed.rst)
		}
	})

	// Part 2: A guest reply forwards under deny-all while the session exists,
	// then drops after reap even with global_egress empty.
	t.Run("outbound_mvmtap_drops_after_reap_even_when_global_disabled", func(t *testing.T) {
		env := loadPortmapTestEnv(t)
		env.setMvmMeta(t, 3, hairpinVmBIP)
		env.setLocalMapping(t)
		env.setSnatIPs(t, hairpinNodeIP, hairpinSnatPort)

		const clientPort = 54322
		env.seedPortMappingSession(t, hairpinVmBIP, hairpinExternalIP, clientPort, hairpinListenPort, 3)

		// Replies are not new egress, even if global deny covers the client.
		env.setGlobalPolicy(t, []string{"0.0.0.0/0"})
		reply := buildTCPPacket(hairpinInnerIP, hairpinExternalIP, hairpinListenPort, clientPort, 2001, 1001, tcpFlagACK)
		ret, rec := env.runFromCubeRaw(t, reply)
		if ret != tcActRedirectRet || rec.Ifindex != hairpinNodeIfindex {
			t.Fatalf("active session reply: ret=%d rec=%+v, want redirect to nodenic", ret, rec)
		}
		env.setGlobalPolicy(t, nil)

		// Simulate the reaper expiring the idle session.
		pmKey := portmapSessionKey{
			SrcIp:    ipToUint32(net.ParseIP(hairpinVmBIP)),
			DstIp:    ipToUint32(net.ParseIP(hairpinExternalIP)),
			SrcPort:  htons(hairpinListenPort),
			DstPort:  htons(clientPort),
			Version:  0,
			Protocol: ipprotoTCP,
		}
		if err := env.egress.Delete(&pmKey); err != nil {
			t.Fatalf("delete reaped session: %v", err)
		}

		// After reap, guest non-SYN reply must drop instead of forwarding statelessly.
		ret, rec = env.runFromCubeRaw(t, reply)
		if ret != 2 || rec.Calls != 0 {
			t.Fatalf("post-reap guest ACK: ret=%d rec=%+v, want TC_ACT_SHOT with no redirect", ret, rec)
		}
	})
}
