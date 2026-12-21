package cubevs

import (
	"encoding/binary"
	"net"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/miekg/dns"
)

const (
	dnsLearnResolverIP = "203.0.113.53"
	dnsLearnQueryName  = "qq.com"
	dnsLearnQueryID    = uint16(0x1234)
	dnsLearnSrcPort    = uint16(40000)
)

func TestFromCubeDNSLearnServerIPCheck(t *testing.T) {
	env := loadPortmapTestEnv(t)
	env.setSnatIPs(t, hairpinNodeIP, hairpinSnatPort)
	setDNSLearnMvmMeta(t, env)
	attachDNSAllowRule(t, env, dnsLearnQueryName)

	resolver := ipToUint32(net.ParseIP(dnsLearnResolverIP))
	query := buildDNSQueryFrame(t, hairpinInnerIP, dnsLearnResolverIP, dnsLearnSrcPort, dnsLearnQueryID, dnsLearnQueryName)

	t.Run("switch off tracks without /56", func(t *testing.T) {
		setDNSLearnSwitch(t, env, false)
		attachResolverAllow(t, env, lpmKeyV3{Prefixlen: 32, IP: resolver}, netPolicyValueV3{KeyPrefixlen: 32})
		clearDNSQueryTrack(t, env)
		if ret := runFromCubeUDP(t, env, query); ret != tcActRedirectRet {
			t.Fatalf("from_cube returned %d, want TC_ACT_REDIRECT", ret)
		}
		if !dnsQueryTracked(t, env, resolver) {
			t.Fatal("switch off must keep the previous learning path")
		}
	})

	t.Run("switch on static /56 tracks", func(t *testing.T) {
		setDNSLearnSwitch(t, env, true)
		attachResolverAllow(t, env, lpmKeyV3{
			Prefixlen: 56, IP: resolver, Port: htons(53), Proto: ipprotoUDP,
		}, netPolicyValueV3{KeyPrefixlen: 56})
		clearDNSQueryTrack(t, env)
		if ret := runFromCubeUDP(t, env, query); ret != tcActRedirectRet {
			t.Fatalf("from_cube returned %d, want TC_ACT_REDIRECT", ret)
		}
		if !dnsQueryTracked(t, env, resolver) {
			t.Fatal("authorized resolver must enter the DNS query pipeline")
		}
	})

	t.Run("switch on unauthorized resolver skips tracking", func(t *testing.T) {
		setDNSLearnSwitch(t, env, true)
		attachResolverAllow(t, env, lpmKeyV3{Prefixlen: 32, IP: resolver}, netPolicyValueV3{KeyPrefixlen: 32})
		clearDNSQueryTrack(t, env)
		if ret := runFromCubeUDP(t, env, query); ret != tcActRedirectRet {
			t.Fatalf("from_cube returned %d, want TC_ACT_REDIRECT so UDP/53 still forwards", ret)
		}
		if dnsQueryTracked(t, env, resolver) {
			t.Fatal("unauthorized resolver must not write dns_query_track")
		}
	})

	t.Run("switch on learned row skips tracking", func(t *testing.T) {
		setDNSLearnSwitch(t, env, true)
		attachResolverAllow(t, env, lpmKeyV3{
			Prefixlen: 56, IP: resolver, Port: htons(53), Proto: ipprotoUDP,
		}, netPolicyValueV3{KeyPrefixlen: 56, ExpiresAtNS: 1 << 62})
		clearDNSQueryTrack(t, env)
		if ret := runFromCubeUDP(t, env, query); ret != tcActRedirectRet {
			t.Fatalf("from_cube returned %d, want TC_ACT_REDIRECT", ret)
		}
		if dnsQueryTracked(t, env, resolver) {
			t.Fatal("learned /56 row must not authorize a new query track")
		}
	})
}

func setDNSLearnMvmMeta(t *testing.T, env *portmapTestEnv) {
	t.Helper()
	meta := portmapMvmMeta{
		Version:        7,
		Ip:             ipToUint32(net.ParseIP(hairpinVmAIP)),
		DnsPolicyFlags: dnsPolicyFlagLearningEnabled,
	}
	if err := env.mvmMeta.Put(&env.ifindex, &meta); err != nil {
		t.Fatalf("set mvm_meta: %v", err)
	}
}

func setDNSLearnSwitch(t *testing.T, env *portmapTestEnv, enabled bool) {
	t.Helper()
	sw := env.coll.Maps["dns_learn_ipchk"]
	if sw == nil {
		t.Fatal("dns_learn_ipchk missing")
	}
	key := uint32(0)
	value := uint8(0)
	if enabled {
		value = 1
	}
	if err := sw.Put(&key, &value); err != nil {
		t.Fatalf("set dns_learn_ipchk: %v", err)
	}
}

func attachDNSAllowRule(t *testing.T, env *portmapTestEnv, domain string) {
	t.Helper()
	spec, err := loadPortmap()
	if err != nil {
		t.Fatalf("load portmap spec: %v", err)
	}
	outer := env.coll.Maps["dns_allow_v2"]
	if outer == nil || spec.Maps["dns_allow_v2"] == nil || spec.Maps["dns_allow_v2"].InnerMap == nil {
		t.Fatal("dns_allow_v2 missing")
	}
	innerSpec := spec.Maps["dns_allow_v2"].InnerMap.Copy()
	innerSpec.Name = "dns_allow"
	innerSpec.Pinning = ebpf.PinNone
	inner, err := ebpf.NewMap(innerSpec)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF DNS LPM trie unavailable: %v", err)
		}
		t.Fatalf("create dns_allow inner map: %v", err)
	}
	t.Cleanup(func() { _ = inner.Close() })
	key, value, err := makeDNSAllowRule(domain, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := inner.Put(&key, &value); err != nil {
		t.Fatalf("insert dns allow rule: %v", err)
	}
	if err := outer.Put(&env.ifindex, inner); err != nil {
		t.Fatalf("attach dns_allow_v2: %v", err)
	}
}

func attachResolverAllow(t *testing.T, env *portmapTestEnv, key lpmKeyV3, value netPolicyValueV3) {
	t.Helper()
	inner := env.newInnerMap(t, env.allowInner, "allow_dns")
	if err := inner.Put(&key, &value); err != nil {
		t.Fatalf("insert resolver allow: %v", err)
	}
	if err := env.allowOut.Put(&env.ifindex, inner); err != nil {
		t.Fatalf("attach allow_out_v3: %v", err)
	}
}

func clearDNSQueryTrack(t *testing.T, env *portmapTestEnv) {
	t.Helper()
	track := env.coll.Maps["dns_query_track"]
	if track == nil {
		t.Fatal("dns_query_track missing")
	}
	var key dnsQueryTrackKey
	var value dnsQueryTrackValue
	iter := track.Iterate()
	var keys []dnsQueryTrackKey
	for iter.Next(&key, &value) {
		keys = append(keys, key)
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("iterate dns_query_track: %v", err)
	}
	for i := range keys {
		if err := track.Delete(&keys[i]); err != nil {
			t.Fatalf("delete dns_query_track: %v", err)
		}
	}
}

func dnsQueryTracked(t *testing.T, env *portmapTestEnv, resolver uint32) bool {
	t.Helper()
	track := env.coll.Maps["dns_query_track"]
	key := dnsQueryTrackKey{
		Ifindex:    env.ifindex,
		ServerIP:   resolver,
		SourcePort: htons(dnsLearnSrcPort),
		DNSID:      htons(dnsLearnQueryID),
		QnameHash:  dnsWireQNameHash(dnsLearnQueryName),
	}
	var value dnsQueryTrackValue
	return track.Lookup(&key, &value) == nil
}

func runFromCubeUDP(t *testing.T, env *portmapTestEnv, pkt []byte) uint32 {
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

func buildDNSQueryFrame(t *testing.T, srcIP, dstIP string, sport, id uint16, qname string) []byte {
	t.Helper()
	msg := new(dns.Msg)
	msg.Id = id
	msg.RecursionDesired = true
	msg.Question = []dns.Question{{
		Name: dns.Fqdn(qname), Qtype: dns.TypeA, Qclass: dns.ClassINET,
	}}
	payload, err := msg.Pack()
	if err != nil {
		t.Fatalf("pack dns query: %v", err)
	}

	frame := make([]byte, testDNSOff+len(payload))
	copy(frame[0:6], []byte{0x20, 0x90, 0x6f, 0xcf, 0xcf, 0xcf})
	copy(frame[6:12], []byte{0x20, 0x90, 0x6f, 0xfc, 0xfc, 0xfc})
	binary.BigEndian.PutUint16(frame[12:14], 0x0800)
	ip := frame[testEthLen:]
	ip[0] = 0x45
	binary.BigEndian.PutUint16(ip[2:4], uint16(testIPLen+testUDPLen+len(payload)))
	ip[8] = 64
	ip[9] = 17
	copy(ip[12:16], net.ParseIP(srcIP).To4())
	copy(ip[16:20], net.ParseIP(dstIP).To4())
	udp := frame[testEthLen+testIPLen:]
	binary.BigEndian.PutUint16(udp[0:2], sport)
	binary.BigEndian.PutUint16(udp[2:4], 53)
	binary.BigEndian.PutUint16(udp[4:6], uint16(testUDPLen+len(payload)))
	copy(frame[testDNSOff:], payload)
	return frame
}
