package cubevs

//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -target $GOARCH fromlotest ../src/from_lo_test.bpf.c -- -I../vmlinux/$GOARCH

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"

	"github.com/cilium/ebpf"
)

const (
	tcActOKRet          = 0
	tcActShotRet        = 2
	loTestEphemPort     = uint16(15000)
	loTestUnmappedPort  = uint16(29999)
	skBuffCtxSize       = 192 // covers struct __sk_buff up to gso_size
	skBuffGsoSegsOffset = 164 // offsetof(struct __sk_buff, gso_segs)
	skBuffGsoSizeOffset = 176 // offsetof(struct __sk_buff, gso_size)
)

var (
	zeroMAC    = []byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
	cubegw0MAC = []byte{0x20, 0x90, 0x6f, 0xcf, 0xcf, 0xcf}
	mvmMAC     = []byte{0x20, 0x90, 0x6f, 0xfc, 0xfc, 0xfc}
)

type fromLoTestEnv struct {
	fromLo   *ebpf.Program
	mvmMeta  *ebpf.Map
	remote   *ebpf.Map
	egress   *ebpf.Map
	metrics  *ebpf.Map
	redirect *ebpf.Map
}

func loadFromLoTestEnv(t *testing.T, version uint32) *fromLoTestEnv {
	t.Helper()

	spec, err := loadFromlotest()
	if err != nil {
		t.Fatalf("load from_lo test spec: %v", err)
	}
	for _, mapSpec := range spec.Maps {
		mapSpec.Pinning = ebpf.PinNone
	}
	if err := populateDNSTailCalls(spec); err != nil {
		t.Fatalf("populate DNS tail calls: %v", err)
	}
	coll, err := ebpf.NewCollection(spec)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF test unavailable: %v", err)
		}
		t.Fatalf("load from_lo test collection: %v", err)
	}
	t.Cleanup(coll.Close)

	env := &fromLoTestEnv{
		fromLo:   coll.Programs["from_lo"],
		mvmMeta:  coll.Maps["ifindex_to_mvmmeta"],
		remote:   coll.Maps["remote_port_mapping"],
		egress:   coll.Maps["egress_sessions"],
		metrics:  coll.Maps["sandbox_metrics"],
		redirect: coll.Maps["redirect_log"],
	}
	if env.fromLo == nil || env.mvmMeta == nil || env.remote == nil ||
		env.egress == nil || env.metrics == nil || env.redirect == nil {
		t.Fatal("loaded from_lo test programs or maps missing")
	}

	env.setSandboxVersion(t, version)
	hostPort := htons(hairpinHostPort)
	mapping := fromlotestMvmPort{Ifindex: hairpinBTapIfidx, ListenPort: htons(hairpinListenPort)}
	if err := env.remote.Put(&hostPort, &mapping); err != nil {
		t.Fatalf("set remote_port_mapping: %v", err)
	}
	return env
}

func (env *fromLoTestEnv) setSandboxVersion(t *testing.T, version uint32) {
	t.Helper()
	tapIfidx := hairpinBTapIfidx
	ipU32 := ipToUint32(net.ParseIP(hairpinVmBIP))
	meta := fromlotestMvmMeta{Version: version, Ip: ipU32}
	if err := env.mvmMeta.Put(&tapIfidx, &meta); err != nil {
		t.Fatalf("set mvm_meta: %v", err)
	}
	var zeroMetrics fromlotestSandboxMetrics
	if err := env.metrics.Put(&ipU32, &zeroMetrics); err != nil {
		t.Fatalf("init sandbox_metrics: %v", err)
	}
}

func (env *fromLoTestEnv) metricsForB(t *testing.T) fromlotestSandboxMetrics {
	t.Helper()
	ipU32 := ipToUint32(net.ParseIP(hairpinVmBIP))
	var m fromlotestSandboxMetrics
	if err := env.metrics.Lookup(&ipU32, &m); err != nil {
		t.Fatalf("read sandbox_metrics: %v", err)
	}
	return m
}

func (env *fromLoTestEnv) portMappingSession(t *testing.T) (fromlotestNatSession, bool) {
	t.Helper()
	key := fromlotestSessionKey{
		SrcIp:    ipToUint32(net.ParseIP(hairpinVmBIP)),
		DstIp:    ipToUint32(net.ParseIP(hairpinNodeIP)),
		SrcPort:  htons(hairpinListenPort),
		DstPort:  htons(loTestEphemPort),
		Protocol: ipprotoTCP,
	}
	var sess fromlotestNatSession
	if err := env.egress.Lookup(&key, &sess); err != nil {
		return fromlotestNatSession{}, false
	}
	return sess, true
}

func (env *fromLoTestEnv) run(t *testing.T, pkt []byte, gsoSegs uint32) (uint32, []byte, fromlotestRedirectRecord) {
	t.Helper()
	zeroKey := uint32(0)
	if err := env.redirect.Put(&zeroKey, &fromlotestRedirectRecord{}); err != nil {
		t.Fatalf("reset redirect_log: %v", err)
	}

	opts := ebpf.RunOptions{Data: pkt, DataOut: make([]byte, len(pkt)+64)}
	if gsoSegs > 0 {
		ctx := make([]byte, skBuffCtxSize)
		binary.LittleEndian.PutUint32(ctx[skBuffGsoSegsOffset:], gsoSegs)
		binary.LittleEndian.PutUint32(ctx[skBuffGsoSizeOffset:], 1448)
		opts.Context = ctx
	}
	ret, err := env.fromLo.Run(&opts)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF test-run unavailable: %v", err)
		}
		t.Fatalf("run from_lo (gsoSegs=%d): %v", gsoSegs, err)
	}
	var rec fromlotestRedirectRecord
	if err := env.redirect.Lookup(&zeroKey, &rec); err != nil {
		t.Fatalf("read redirect_log: %v", err)
	}
	return ret, opts.DataOut, rec
}

// buildLoTCPPacket reuses buildTCPPacket with zeroed L2 MACs (as emitted on lo)
// and an optional TCP payload.
func buildLoTCPPacket(srcIP, dstIP string, sport, dport uint16, seq, ack uint32, flags uint8, payload []byte) []byte {
	pkt := buildTCPPacket(srcIP, dstIP, sport, dport, seq, ack, flags)
	clear(pkt[0:12])
	if len(payload) > 0 {
		binary.BigEndian.PutUint16(pkt[16:18], uint16(40+len(payload)))
		pkt = append(pkt, payload...)
	}
	return pkt
}

func TestFromLoPassthrough(t *testing.T) {
	env := loadFromLoTestEnv(t, 3)

	udpPkt := buildLoTCPPacket(hairpinNodeIP, hairpinNodeIP, loTestEphemPort, hairpinHostPort, 0, 0, 0, nil)[:46]
	udpPkt[23] = 17 // IPPROTO_UDP
	binary.BigEndian.PutUint16(udpPkt[16:18], 32)
	binary.BigEndian.PutUint16(udpPkt[38:40], 12)

	tests := []struct {
		name string
		pkt  []byte
	}{
		{"127.0.0.1 dst on mapped port", buildLoTCPPacket("127.0.0.1", "127.0.0.1", loTestEphemPort, hairpinHostPort, 1000, 0, tcpFlagSYN, nil)},
		{"nodeIP unmapped port", buildLoTCPPacket(hairpinNodeIP, hairpinNodeIP, loTestEphemPort, loTestUnmappedPort, 1000, 0, tcpFlagSYN, nil)},
		{"127.0.0.1 src to nodeIP mapped port", buildLoTCPPacket("127.0.0.1", hairpinNodeIP, loTestEphemPort, hairpinHostPort, 1000, 0, tcpFlagSYN, nil)},
		{"127.0.1.1 src to nodeIP mapped port", buildLoTCPPacket("127.0.1.1", hairpinNodeIP, loTestEphemPort, hairpinHostPort, 1000, 0, tcpFlagSYN, nil)},
		{"UDP to nodeIP mapped port", udpPkt},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if ret, _, rec := env.run(t, tt.pkt, 0); ret != tcActOKRet || rec.Calls != 0 {
				t.Fatalf("ret=%d rec=%+v, want TC_ACT_OK with no redirect", ret, rec)
			}
		})
	}
	if _, ok := env.portMappingSession(t); ok {
		t.Fatal("passthrough traffic must not create a port_mapping session")
	}
}

func TestFromLoMappedPortSYNCreatesSessionAndRedirectsToTAP(t *testing.T) {
	env := loadFromLoTestEnv(t, 5)

	pkt := buildLoTCPPacket(hairpinNodeIP, hairpinNodeIP, loTestEphemPort, hairpinHostPort, 1000, 0, tcpFlagSYN, nil)
	ret, outBytes, rec := env.run(t, pkt, 0)

	if ret != tcActRedirectRet || rec.Calls != 1 || rec.Ifindex != hairpinBTapIfidx || rec.Flags != 0 {
		t.Fatalf("ret=%d rec=%+v, want TC_ACT_REDIRECT to TAP %d egress", ret, rec, hairpinBTapIfidx)
	}
	out := parseTCPPacket(t, outBytes)
	if !bytes.Equal(out.srcMAC, cubegw0MAC) || !bytes.Equal(out.dstMAC, mvmMAC) {
		t.Fatalf("MACs %s->%s, want %s->%s", out.srcMAC, out.dstMAC, net.HardwareAddr(cubegw0MAC), net.HardwareAddr(mvmMAC))
	}
	if out.srcIP.String() != hairpinNodeIP || out.sport != loTestEphemPort ||
		out.dstIP.String() != hairpinInnerIP || out.dport != hairpinListenPort {
		t.Fatalf("tuple=%s:%d->%s:%d, want %s:%d->%s:%d",
			out.srcIP, out.sport, out.dstIP, out.dport, hairpinNodeIP, loTestEphemPort, hairpinInnerIP, hairpinListenPort)
	}

	sess, ok := env.portMappingSession(t)
	if !ok {
		t.Fatal("port_mapping egress session missing")
	}
	if sess.NodeIfindex != loIfindex || sess.VmIfindex != hairpinBTapIfidx ||
		ntohs(sess.NodePort) != hairpinHostPort || ntohs(sess.VmPort) != hairpinListenPort ||
		sess.PacketClass != packetClassPortMapping || sess.State != uint8(tcpCTSynSent) || sess.Gen != 5 {
		t.Fatalf("unexpected session: %+v", sess)
	}
	if m := env.metricsForB(t); m.IngressPackets != 1 || m.IngressDropPackets != 0 {
		t.Fatalf("metrics=%+v, want ingress=1 drop=0", m)
	}
}

func TestFromLoRollbackStaleSession(t *testing.T) {
	openAndRollback := func(t *testing.T) *fromLoTestEnv {
		t.Helper()
		env := loadFromLoTestEnv(t, 5)
		syn := buildLoTCPPacket(hairpinNodeIP, hairpinNodeIP, loTestEphemPort, hairpinHostPort, 1000, 0, tcpFlagSYN, nil)
		if ret, _, _ := env.run(t, syn, 0); ret != tcActRedirectRet {
			t.Fatalf("initial SYN returned %d, want TC_ACT_REDIRECT", ret)
		}
		env.setSandboxVersion(t, 6)
		return env
	}

	t.Run("stale non-GSO ACK reflects RST to lo ingress and deletes session", func(t *testing.T) {
		env := openAndRollback(t)
		ack := buildLoTCPPacket(hairpinNodeIP, hairpinNodeIP, loTestEphemPort, hairpinHostPort, 1001, 5001, tcpFlagACK, []byte("hello"))
		ret, outBytes, rec := env.run(t, ack, 0)

		if ret != tcActRedirectRet || rec.Calls != 1 || rec.Ifindex != loIfindex || rec.Flags != bpfFIngressFlag {
			t.Fatalf("ret=%d rec=%+v, want TC_ACT_REDIRECT to lo ingress", ret, rec)
		}
		out := parseTCPPacket(t, outBytes)
		if !out.rst || !bytes.Equal(out.srcMAC, zeroMAC) || !bytes.Equal(out.dstMAC, zeroMAC) ||
			out.srcIP.String() != hairpinNodeIP || out.sport != hairpinHostPort ||
			out.dstIP.String() != hairpinNodeIP || out.dport != loTestEphemPort {
			t.Fatalf("unexpected RST packet: %+v", out)
		}
		if _, ok := env.portMappingSession(t); ok {
			t.Fatal("stale session must be deleted after reflecting RST")
		}
		if m := env.metricsForB(t); m.IngressDropPackets != 1 {
			t.Fatalf("metrics=%+v, want ingress_drop=1", m)
		}
	})

	t.Run("stale GSO preserves session until non-GSO retransmit reflects RST", func(t *testing.T) {
		env := openAndRollback(t)

		// GSO segment must be dropped without deleting the stale session.
		gsoPkt := buildLoTCPPacket(hairpinNodeIP, hairpinNodeIP, loTestEphemPort, hairpinHostPort, 1001, 5001, tcpFlagACK, make([]byte, 200))
		if ret, _, rec := env.run(t, gsoPkt, 2); ret != tcActShotRet || rec.Calls != 0 {
			t.Fatalf("GSO ret=%d rec=%+v, want TC_ACT_SHOT with no redirect", ret, rec)
		}
		if sess, ok := env.portMappingSession(t); !ok || sess.Gen != 5 {
			t.Fatalf("stale session after GSO drop: found=%v gen=%d, want gen=5", ok, sess.Gen)
		}

		// Subsequent non-GSO RTO retransmit hits the preserved session, reflects RST, and cleans it up.
		retry := buildLoTCPPacket(hairpinNodeIP, hairpinNodeIP, loTestEphemPort, hairpinHostPort, 1001, 5001, tcpFlagACK, []byte("retry"))
		ret, outBytes, rec := env.run(t, retry, 0)
		if ret != tcActRedirectRet || rec.Calls != 1 || rec.Ifindex != loIfindex || rec.Flags != bpfFIngressFlag {
			t.Fatalf("retransmit ret=%d rec=%+v, want TC_ACT_REDIRECT to lo ingress", ret, rec)
		}
		if out := parseTCPPacket(t, outBytes); !out.rst {
			t.Fatalf("retransmit response is not RST: %+v", out)
		}
		if _, ok := env.portMappingSession(t); ok {
			t.Fatal("stale session must be deleted once non-GSO retransmit triggers RST")
		}
	})

	t.Run("stale SYN replaces session and forwards to TAP", func(t *testing.T) {
		env := openAndRollback(t)
		syn := buildLoTCPPacket(hairpinNodeIP, hairpinNodeIP, loTestEphemPort, hairpinHostPort, 2000, 0, tcpFlagSYN, nil)
		ret, outBytes, rec := env.run(t, syn, 0)

		if ret != tcActRedirectRet || rec.Calls != 1 || rec.Ifindex != hairpinBTapIfidx || rec.Flags != 0 {
			t.Fatalf("ret=%d rec=%+v, want TC_ACT_REDIRECT to TAP %d egress", ret, rec, hairpinBTapIfidx)
		}
		if out := parseTCPPacket(t, outBytes); out.dstIP.String() != hairpinInnerIP || out.dport != hairpinListenPort {
			t.Fatalf("replacement SYN dst=%s:%d, want %s:%d", out.dstIP, out.dport, hairpinInnerIP, hairpinListenPort)
		}
		if sess, ok := env.portMappingSession(t); !ok || sess.Gen != 6 || sess.NodeIfindex != loIfindex || sess.State != uint8(tcpCTSynSent) {
			t.Fatalf("replacement session found=%v sess=%+v, want gen=6 lo SYN_SENT", ok, sess)
		}
	})
}
