package cubevs

//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -target $GOARCH egresspolicy ../src/egress_policy_test.bpf.c -- -I../vmlinux/$GOARCH

import (
	"encoding/binary"
	"testing"

	"github.com/cilium/ebpf"
)

const (
	egressPolicyTestCaseLen = 16
	flowVerdictReject       = uint8(0)
	flowVerdictSNAT         = uint8(1)
	flowVerdictHTTP         = uint8(2)
	flowVerdictHTTPS        = uint8(3)
	ipprotoICMP             = uint8(1)
	ipprotoTCP              = uint8(6)
	ipprotoUDP              = uint8(17)
)

type egressPolicyTestEnv struct {
	program        *ebpf.Program
	recheckProgram *ebpf.Program
	allowOut       *ebpf.Map
	denyOut        *ebpf.Map
	allowInnerSpec *ebpf.MapSpec
	denyInnerSpec  *ebpf.MapSpec
}

func loadEgressPolicyTestEnv(t *testing.T) *egressPolicyTestEnv {
	t.Helper()

	spec, err := loadEgresspolicy()
	if err != nil {
		t.Fatalf("load egress policy test spec: %v", err)
	}
	allowSpec := spec.Maps["allow_out_v3"]
	denySpec := spec.Maps["deny_out"]
	if allowSpec == nil || allowSpec.InnerMap == nil || denySpec == nil || denySpec.InnerMap == nil {
		t.Fatal("egress policy map specs or inner templates missing")
	}
	allowInnerSpec := allowSpec.InnerMap.Copy()
	denyInnerSpec := denySpec.InnerMap.Copy()

	for name, mapSpec := range spec.Maps {
		switch name {
		case ".rodata", "allow_out_v3", "deny_out", "global_deny_out":
			mapSpec.Pinning = ebpf.PinNone
		default:
			delete(spec.Maps, name)
		}
	}

	coll, err := ebpf.NewCollection(spec)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF policy test unavailable: %v", err)
		}
		t.Fatalf("load egress policy test collection: %v", err)
	}
	t.Cleanup(coll.Close)

	env := &egressPolicyTestEnv{
		program:        coll.Programs["test_classify_egress_flow"],
		recheckProgram: coll.Programs["test_session_policy_revoked"],
		allowOut:       coll.Maps["allow_out_v3"],
		denyOut:        coll.Maps["deny_out"],
		allowInnerSpec: allowInnerSpec,
		denyInnerSpec:  denyInnerSpec,
	}
	if env.program == nil || env.recheckProgram == nil || env.allowOut == nil || env.denyOut == nil {
		t.Fatal("loaded egress policy program or maps missing")
	}
	return env
}

func newEgressPolicyInnerMap(t *testing.T, spec *ebpf.MapSpec, name string) *ebpf.Map {
	t.Helper()

	innerSpec := spec.Copy()
	innerSpec.Name = name
	innerSpec.Pinning = ebpf.PinNone
	inner, err := ebpf.NewMap(innerSpec)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF LPM trie unavailable: %v", err)
		}
		t.Fatalf("create %s: %v", name, err)
	}
	t.Cleanup(func() { _ = inner.Close() })
	return inner
}

func (env *egressPolicyTestEnv) attachInnerMaps(t *testing.T, ifindex uint32) (*ebpf.Map, *ebpf.Map) {
	t.Helper()

	allowInner := newEgressPolicyInnerMap(t, env.allowInnerSpec, "allow_test")
	denyInner := newEgressPolicyInnerMap(t, env.denyInnerSpec, "deny_test")
	if err := env.allowOut.Put(&ifindex, allowInner); err != nil {
		t.Fatalf("attach allow inner map: %v", err)
	}
	if err := env.denyOut.Put(&ifindex, denyInner); err != nil {
		t.Fatalf("attach deny inner map: %v", err)
	}
	return allowInner, denyInner
}

func runEgressPolicyCase(t *testing.T, prog *ebpf.Program, ifindex, daddr uint32,
	dport uint16,
) uint8 {
	t.Helper()
	return runEgressPolicyCaseProto(t, prog, ifindex, daddr, dport, ipprotoTCP)
}

func runEgressPolicyCaseProto(t *testing.T, prog *ebpf.Program, ifindex, daddr uint32,
	dport uint16, protocol uint8,
) uint8 {
	t.Helper()

	data := make([]byte, egressPolicyTestCaseLen)
	binary.LittleEndian.PutUint32(data[0:4], ifindex)
	binary.LittleEndian.PutUint32(data[4:8], daddr)
	binary.LittleEndian.PutUint16(data[8:10], dport)
	data[11] = protocol
	ret, out, err := prog.Test(data)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF policy test-run unavailable: %v", err)
		}
		t.Fatalf("run egress policy test: %v", err)
	}
	if ret != 0 {
		t.Fatalf("test_classify_egress_flow returned %d, want TC_ACT_OK", ret)
	}
	if len(out) < egressPolicyTestCaseLen {
		t.Fatalf("test output length=%d, want >=%d", len(out), egressPolicyTestCaseLen)
	}
	return out[10]
}

func mustParseCIDRForTest(t *testing.T, cidr string) lpmKey {
	t.Helper()

	key, err := parseCIDR(cidr)
	if err != nil {
		t.Fatalf("parse %q: %v", cidr, err)
	}
	return key
}

func TestClassifyEgressFlowLPMFallback(t *testing.T) {
	env := loadEgressPolicyTestEnv(t)
	tests := []struct {
		name      string
		allowCIDR string
		daddr     string
	}{
		{name: "IP rule", allowCIDR: "203.0.113.9/32", daddr: "203.0.113.9"},
		{name: "subnet rule", allowCIDR: "198.51.100.0/24", daddr: "198.51.100.42"},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ifindex := uint32(100 + i)
			allowInner, denyInner := env.attachInnerMaps(t, ifindex)
			allowKey := mustParseCIDRForTest(t, tt.allowCIDR)
			if err := allowInner.Put(&lpmKeyV3{
				Prefixlen: allowKey.Prefixlen,
				IP:        allowKey.IP,
			}, &netPolicyValueV3{}); err != nil {
				t.Fatalf("insert allow rule %s: %v", tt.allowCIDR, err)
			}

			// A deny-all backstop proves that FLOW_SNAT came from the /48
			// lookup falling back to the allow rule, not from default allow.
			denyAll := mustParseCIDRForTest(t, "0.0.0.0/0")
			denyValue := uint32(1)
			if err := denyInner.Put(&denyAll, &denyValue); err != nil {
				t.Fatalf("insert deny-all rule: %v", err)
			}

			daddr := mustParseCIDRForTest(t, tt.daddr).IP
			got := runEgressPolicyCase(t, env.program, ifindex, daddr, htonsPort(443))
			if got != flowVerdictSNAT {
				t.Fatalf("verdict=%d, want FLOW_SNAT", got)
			}
		})
	}
}

func TestClassifyEgressFlowExactL7Match(t *testing.T) {
	env := loadEgressPolicyTestEnv(t)
	ifindex := uint32(150)
	allowInner, denyInner := env.attachInnerMaps(t, ifindex)
	daddr := mustParseCIDRForTest(t, "192.0.2.20").IP
	dport := htonsPort(8443)
	allowKey := lpmKeyV3{Prefixlen: 48, IP: daddr, Port: dport}
	allowValue := netPolicyValueV3{
		Flags:  uint8(netPolicyFlagL7Required),
		Scheme: L7SchemeHTTPS,
	}
	if err := allowInner.Put(&allowKey, &allowValue); err != nil {
		t.Fatalf("insert exact L7 allow rule: %v", err)
	}

	denyAll := mustParseCIDRForTest(t, "0.0.0.0/0")
	denyValue := uint32(1)
	if err := denyInner.Put(&denyAll, &denyValue); err != nil {
		t.Fatalf("insert deny-all rule: %v", err)
	}

	if got := runEgressPolicyCase(t, env.program, ifindex, daddr, dport); got != flowVerdictHTTPS {
		t.Fatalf("exact-port verdict=%d, want FLOW_HTTPS", got)
	}
	if got := runEgressPolicyCase(t, env.program, ifindex, daddr, htonsPort(443)); got != flowVerdictReject {
		t.Fatalf("different-port verdict=%d, want FLOW_REJECT", got)
	}
}

// TestClassifyEgressFlowExactL7MatchHTTP covers the plaintext HTTP interception
// verdict (FLOW_HTTP) — the primary new data path the HTTPS-only cases did not
// exercise. eBPF returns FLOW_HTTP for an L7 entry whose scheme is http.
func TestClassifyEgressFlowExactL7MatchHTTP(t *testing.T) {
	env := loadEgressPolicyTestEnv(t)
	ifindex := uint32(152)
	allowInner, denyInner := env.attachInnerMaps(t, ifindex)
	daddr := mustParseCIDRForTest(t, "192.0.2.22").IP
	dport := htonsPort(8080)
	allowKey := lpmKeyV3{Prefixlen: 48, IP: daddr, Port: dport}
	allowValue := netPolicyValueV3{
		Flags:  uint8(netPolicyFlagL7Required),
		Scheme: L7SchemeHTTP,
	}
	if err := allowInner.Put(&allowKey, &allowValue); err != nil {
		t.Fatalf("insert exact L7 HTTP allow rule: %v", err)
	}

	denyAll := mustParseCIDRForTest(t, "0.0.0.0/0")
	denyValue := uint32(1)
	if err := denyInner.Put(&denyAll, &denyValue); err != nil {
		t.Fatalf("insert deny-all rule: %v", err)
	}

	if got := runEgressPolicyCase(t, env.program, ifindex, daddr, dport); got != flowVerdictHTTP {
		t.Fatalf("exact-port verdict=%d, want FLOW_HTTP", got)
	}
	if got := runEgressPolicyCase(t, env.program, ifindex, daddr, htonsPort(80)); got != flowVerdictReject {
		t.Fatalf("different-port verdict=%d, want FLOW_REJECT", got)
	}
}

func TestClassifyEgressFlowL7UnknownSchemeFailsClosed(t *testing.T) {
	env := loadEgressPolicyTestEnv(t)
	ifindex := uint32(151)
	allowInner, denyInner := env.attachInnerMaps(t, ifindex)
	daddr := mustParseCIDRForTest(t, "192.0.2.21").IP
	dport := htonsPort(8443)
	// L7_REQUIRED set but scheme is NONE — a corrupt or half-written entry.
	// Must fail closed (FLOW_REJECT) rather than downgrade to FLOW_SNAT and
	// silently bypass the TPROXY intercept the rule asked for.
	allowKey := lpmKeyV3{Prefixlen: 48, IP: daddr, Port: dport}
	allowValue := netPolicyValueV3{
		Flags:  uint8(netPolicyFlagL7Required),
		Scheme: L7SchemeNone,
	}
	if err := allowInner.Put(&allowKey, &allowValue); err != nil {
		t.Fatalf("insert L7 allow rule with unknown scheme: %v", err)
	}

	denyAll := mustParseCIDRForTest(t, "0.0.0.0/0")
	denyValue := uint32(1)
	if err := denyInner.Put(&denyAll, &denyValue); err != nil {
		t.Fatalf("insert deny-all rule: %v", err)
	}

	if got := runEgressPolicyCase(t, env.program, ifindex, daddr, dport); got != flowVerdictReject {
		t.Fatalf("TCP verdict=%d, want FLOW_REJECT (fail closed on unknown scheme)", got)
	}
	if got := runEgressPolicyCaseProto(t, env.program, ifindex, daddr, dport, ipprotoUDP); got != flowVerdictSNAT {
		t.Fatalf("UDP verdict=%d, want FLOW_SNAT", got)
	}
}

func TestClassifyEgressFlowUDPAndICMPOnL7PortAreSNAT(t *testing.T) {
	env := loadEgressPolicyTestEnv(t)
	ifindex := uint32(153)
	allowInner, denyInner := env.attachInnerMaps(t, ifindex)
	daddr := mustParseCIDRForTest(t, "192.0.2.23").IP
	dport := htonsPort(443)
	allowKey := lpmKeyV3{Prefixlen: 48, IP: daddr, Port: dport}
	allowValue := netPolicyValueV3{
		Flags:  uint8(netPolicyFlagL7Required),
		Scheme: L7SchemeHTTPS,
	}
	if err := allowInner.Put(&allowKey, &allowValue); err != nil {
		t.Fatalf("insert exact L7 HTTPS allow rule: %v", err)
	}

	denyAll := mustParseCIDRForTest(t, "0.0.0.0/0")
	denyValue := uint32(1)
	if err := denyInner.Put(&denyAll, &denyValue); err != nil {
		t.Fatalf("insert deny-all rule: %v", err)
	}

	if got := runEgressPolicyCase(t, env.program, ifindex, daddr, dport); got != flowVerdictHTTPS {
		t.Fatalf("TCP verdict=%d, want FLOW_HTTPS", got)
	}
	if got := runEgressPolicyCaseProto(t, env.program, ifindex, daddr, dport, ipprotoUDP); got != flowVerdictSNAT {
		t.Fatalf("UDP verdict=%d, want FLOW_SNAT", got)
	}
	if got := runEgressPolicyCaseProto(t, env.program, ifindex, daddr, dport, ipprotoICMP); got != flowVerdictSNAT {
		t.Fatalf("ICMP verdict=%d, want FLOW_SNAT", got)
	}
}

// TestClassifyEgressFlowProtoExactMatch covers the /56 lookup: an
// (ip, port, proto) row matches only that protocol, and ICMP rows key on
// port 0. Under deny-all, every other protocol or port on the same IP is
// rejected because no shorter row covers it.
func TestClassifyEgressFlowProtoExactMatch(t *testing.T) {
	env := loadEgressPolicyTestEnv(t)
	ifindex := uint32(160)
	allowInner, denyInner := env.attachInnerMaps(t, ifindex)
	daddr := mustParseCIDRForTest(t, "192.0.2.40").IP
	icmpHost := mustParseCIDRForTest(t, "192.0.2.41").IP

	rows := []lpmKeyV3{
		{Prefixlen: 56, IP: daddr, Port: htonsPort(993), Proto: ipprotoTCP},
		{Prefixlen: 56, IP: daddr, Port: htonsPort(53), Proto: ipprotoUDP},
		{Prefixlen: 56, IP: icmpHost, Port: 0, Proto: ipprotoICMP},
	}
	for i := range rows {
		if err := allowInner.Put(&rows[i], &netPolicyValueV3{KeyPrefixlen: 56}); err != nil {
			t.Fatalf("insert /56 row %+v: %v", rows[i], err)
		}
	}
	denyAll := mustParseCIDRForTest(t, "0.0.0.0/0")
	denyValue := uint32(1)
	if err := denyInner.Put(&denyAll, &denyValue); err != nil {
		t.Fatalf("insert deny-all rule: %v", err)
	}

	cases := []struct {
		name  string
		daddr uint32
		port  uint16
		proto uint8
		want  uint8
	}{
		{"tcp 993 allowed", daddr, 993, ipprotoTCP, flowVerdictSNAT},
		{"udp 993 rejected", daddr, 993, ipprotoUDP, flowVerdictReject},
		{"tcp 22 rejected", daddr, 22, ipprotoTCP, flowVerdictReject},
		{"udp 53 allowed", daddr, 53, ipprotoUDP, flowVerdictSNAT},
		{"tcp 53 rejected", daddr, 53, ipprotoTCP, flowVerdictReject},
		{"icmp on port-rule host rejected", daddr, 0, ipprotoICMP, flowVerdictReject},
		{"icmp allowed", icmpHost, 0, ipprotoICMP, flowVerdictSNAT},
		{"tcp to icmp-only host rejected", icmpHost, 0, ipprotoTCP, flowVerdictReject},
		{"udp to icmp-only host rejected", icmpHost, 0, ipprotoUDP, flowVerdictReject},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runEgressPolicyCaseProto(t, env.program, ifindex, tc.daddr, htonsPort(tc.port), tc.proto)
			if got != tc.want {
				t.Fatalf("verdict=%d, want %d", got, tc.want)
			}
		})
	}
}

// TestClassifyEgressFlowProtoRowCoexistsWithShorterRows locks in the
// backward-compatible fallback the /56 lookup relies on: an existing
// (ip, port)/48 L7 row and an ip/32 row keep matching, and a /56 row wins
// only for its own protocol.
func TestClassifyEgressFlowProtoRowCoexistsWithShorterRows(t *testing.T) {
	env := loadEgressPolicyTestEnv(t)
	ifindex := uint32(161)
	allowInner, denyInner := env.attachInnerMaps(t, ifindex)
	l7Host := mustParseCIDRForTest(t, "192.0.2.50").IP
	plainHost := mustParseCIDRForTest(t, "192.0.2.51").IP

	l7Key := lpmKeyV3{Prefixlen: 48, IP: l7Host, Port: htonsPort(443)}
	if err := allowInner.Put(&l7Key, &netPolicyValueV3{
		Flags: uint8(netPolicyFlagL7Required), Scheme: L7SchemeHTTPS, KeyPrefixlen: 48,
	}); err != nil {
		t.Fatalf("insert /48 L7 row: %v", err)
	}
	udpOnL7 := lpmKeyV3{Prefixlen: 56, IP: l7Host, Port: htonsPort(443), Proto: ipprotoUDP}
	if err := allowInner.Put(&udpOnL7, &netPolicyValueV3{KeyPrefixlen: 56}); err != nil {
		t.Fatalf("insert /56 udp row: %v", err)
	}
	plainKey := lpmKeyV3{Prefixlen: 32, IP: plainHost}
	if err := allowInner.Put(&plainKey, &netPolicyValueV3{KeyPrefixlen: 32}); err != nil {
		t.Fatalf("insert /32 row: %v", err)
	}
	denyAll := mustParseCIDRForTest(t, "0.0.0.0/0")
	denyValue := uint32(1)
	if err := denyInner.Put(&denyAll, &denyValue); err != nil {
		t.Fatalf("insert deny-all rule: %v", err)
	}

	cases := []struct {
		name  string
		daddr uint32
		port  uint16
		proto uint8
		want  uint8
	}{
		{"tcp 443 falls back to /48 L7", l7Host, 443, ipprotoTCP, flowVerdictHTTPS},
		{"udp 443 hits /56", l7Host, 443, ipprotoUDP, flowVerdictSNAT},
		{"icmp falls back to /48 as SNAT", l7Host, 443, ipprotoICMP, flowVerdictSNAT},
		{"tcp other port rejected", l7Host, 8443, ipprotoTCP, flowVerdictReject},
		{"plain host tcp via /32", plainHost, 22, ipprotoTCP, flowVerdictSNAT},
		{"plain host udp via /32", plainHost, 53, ipprotoUDP, flowVerdictSNAT},
		{"plain host icmp via /32", plainHost, 0, ipprotoICMP, flowVerdictSNAT},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runEgressPolicyCaseProto(t, env.program, ifindex, tc.daddr, htonsPort(tc.port), tc.proto)
			if got != tc.want {
				t.Fatalf("verdict=%d, want %d", got, tc.want)
			}
		})
	}
}

// TestClassifyEgressFlowL7RowsAreTCPOnly: L7 rows are (ip, port, TCP)/56, so
// UDP/ICMP to the same (ip, port) never hits them and is judged by whatever
// plain row covers the address (an L3_ALLOWED companion /32 or a subnet), and
// is rejected under deny-all when there is none. A legacy (ip, port)/48 L7 row
// kept from an older release keeps its old verdict: UDP/ICMP that hits it is
// SNAT.
func TestClassifyEgressFlowL7RowsAreTCPOnly(t *testing.T) {
	env := loadEgressPolicyTestEnv(t)
	ifindex := uint32(162)
	allowInner, denyInner := env.attachInnerMaps(t, ifindex)
	l7Only := mustParseCIDRForTest(t, "192.0.2.70").IP
	withCompanion := mustParseCIDRForTest(t, "192.0.2.71").IP
	inSubnet := mustParseCIDRForTest(t, "198.51.100.70").IP
	legacy := mustParseCIDRForTest(t, "192.0.2.72").IP
	dport := htonsPort(443)

	l7Val := netPolicyValueV3{Flags: uint8(netPolicyFlagL7Required), Scheme: L7SchemeHTTPS, KeyPrefixlen: 56}
	for _, ip := range []uint32{l7Only, withCompanion, inSubnet} {
		k := lpmKeyV3{Prefixlen: 56, IP: ip, Port: dport, Proto: ipprotoTCP}
		if err := allowInner.Put(&k, &l7Val); err != nil {
			t.Fatalf("insert /56 L7 row: %v", err)
		}
	}
	legacyKey := lpmKeyV3{Prefixlen: 48, IP: legacy, Port: dport}
	if err := allowInner.Put(&legacyKey, &netPolicyValueV3{
		Flags: uint8(netPolicyFlagL7Required), Scheme: L7SchemeHTTPS, KeyPrefixlen: 48,
	}); err != nil {
		t.Fatalf("insert legacy /48 L7 row: %v", err)
	}
	companion := lpmKeyV3{Prefixlen: 32, IP: withCompanion}
	if err := allowInner.Put(&companion, &netPolicyValueV3{KeyPrefixlen: 32}); err != nil {
		t.Fatalf("insert companion /32: %v", err)
	}
	subnet := mustParseCIDRForTest(t, "198.51.100.0/24")
	subnetKey := lpmKeyV3{Prefixlen: subnet.Prefixlen, IP: subnet.IP}
	if err := allowInner.Put(&subnetKey, &netPolicyValueV3{KeyPrefixlen: uint8(subnet.Prefixlen)}); err != nil {
		t.Fatalf("insert subnet row: %v", err)
	}
	denyAll := mustParseCIDRForTest(t, "0.0.0.0/0")
	denyValue := uint32(1)
	if err := denyInner.Put(&denyAll, &denyValue); err != nil {
		t.Fatalf("insert deny-all rule: %v", err)
	}

	cases := []struct {
		name  string
		daddr uint32
		port  uint16
		proto uint8
		want  uint8
	}{
		{"l7-only tcp", l7Only, 443, ipprotoTCP, flowVerdictHTTPS},
		{"l7-only udp rejected", l7Only, 443, ipprotoUDP, flowVerdictReject},
		{"l7-only icmp rejected", l7Only, 0, ipprotoICMP, flowVerdictReject},
		{"companion tcp", withCompanion, 443, ipprotoTCP, flowVerdictHTTPS},
		{"companion udp via /32", withCompanion, 443, ipprotoUDP, flowVerdictSNAT},
		{"companion icmp via /32", withCompanion, 0, ipprotoICMP, flowVerdictSNAT},
		{"subnet tcp", inSubnet, 443, ipprotoTCP, flowVerdictHTTPS},
		{"subnet udp via subnet row", inSubnet, 443, ipprotoUDP, flowVerdictSNAT},
		{"legacy /48 tcp", legacy, 443, ipprotoTCP, flowVerdictHTTPS},
		{"legacy /48 udp keeps old SNAT", legacy, 443, ipprotoUDP, flowVerdictSNAT},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := runEgressPolicyCaseProto(t, env.program, ifindex, tc.daddr, htonsPort(tc.port), tc.proto); got != tc.want {
				t.Fatalf("verdict=%d, want %d", got, tc.want)
			}
		})
	}
}

// TestClassifyEgressFlowL7VerdictByRowForm: an L7 verdict on a /56 row does
// not look at the protocol (the key already did), while a legacy /48 L7 row
// sends only TCP to L7 and keeps UDP as SNAT.
func TestClassifyEgressFlowL7VerdictByRowForm(t *testing.T) {
	env := loadEgressPolicyTestEnv(t)
	ifindex := uint32(163)
	allowInner, denyInner := env.attachInnerMaps(t, ifindex)
	exact := mustParseCIDRForTest(t, "192.0.2.80").IP
	legacy := mustParseCIDRForTest(t, "192.0.2.81").IP
	dport := htonsPort(8443)

	// A /56 L7 row keyed on UDP is never written today; it pins the rule
	// that a /56 L7 hit is L7 whatever the protocol.
	udp56 := lpmKeyV3{Prefixlen: 56, IP: exact, Port: dport, Proto: ipprotoUDP}
	if err := allowInner.Put(&udp56, &netPolicyValueV3{
		Flags: uint8(netPolicyFlagL7Required), Scheme: L7SchemeHTTPS, KeyPrefixlen: 56,
	}); err != nil {
		t.Fatalf("insert /56 udp L7 row: %v", err)
	}
	legacyKey := lpmKeyV3{Prefixlen: 48, IP: legacy, Port: dport}
	if err := allowInner.Put(&legacyKey, &netPolicyValueV3{
		Flags: uint8(netPolicyFlagL7Required), Scheme: L7SchemeHTTPS, KeyPrefixlen: 48,
	}); err != nil {
		t.Fatalf("insert /48 L7 row: %v", err)
	}
	denyAll := mustParseCIDRForTest(t, "0.0.0.0/0")
	denyValue := uint32(1)
	if err := denyInner.Put(&denyAll, &denyValue); err != nil {
		t.Fatalf("insert deny-all rule: %v", err)
	}

	cases := []struct {
		name  string
		daddr uint32
		proto uint8
		want  uint8
	}{
		{"/56 L7 hit by udp is L7", exact, ipprotoUDP, flowVerdictHTTPS},
		{"/56 udp row not hit by tcp", exact, ipprotoTCP, flowVerdictReject},
		{"/48 L7 tcp is L7", legacy, ipprotoTCP, flowVerdictHTTPS},
		{"/48 L7 udp is SNAT", legacy, ipprotoUDP, flowVerdictSNAT},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := runEgressPolicyCaseProto(t, env.program, ifindex, tc.daddr, dport, tc.proto); got != tc.want {
				t.Fatalf("verdict=%d, want %d", got, tc.want)
			}
		})
	}
}

const sessionRecheckCaseLen = 28

// sessionRecheckCase mirrors struct session_recheck_case in
// egress_policy_test.bpf.c.
type sessionRecheckCase struct {
	ifindex           uint32
	daddr             uint32
	sessPolicyVersion uint32
	metaPolicyVersion uint32
	dport             uint16
	packetClass       uint8
	l7Scheme          uint8
	protocol          uint8
}

type sessionRecheckResult struct {
	revoked           bool
	sessPolicyVersion uint32
}

func runSessionRecheckCase(t *testing.T, prog *ebpf.Program, tc sessionRecheckCase) sessionRecheckResult {
	t.Helper()

	data := make([]byte, sessionRecheckCaseLen)
	binary.LittleEndian.PutUint32(data[0:4], tc.ifindex)
	binary.LittleEndian.PutUint32(data[4:8], tc.daddr)
	binary.LittleEndian.PutUint32(data[8:12], tc.sessPolicyVersion)
	binary.LittleEndian.PutUint32(data[12:16], tc.metaPolicyVersion)
	binary.LittleEndian.PutUint16(data[20:22], tc.dport)
	data[22] = tc.packetClass
	data[23] = tc.l7Scheme
	data[25] = tc.protocol

	ret, out, err := prog.Test(data)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF policy test-run unavailable: %v", err)
		}
		t.Fatalf("run session recheck test: %v", err)
	}
	if ret != 0 {
		t.Fatalf("test_session_policy_revoked returned %d, want TC_ACT_OK", ret)
	}
	if len(out) < sessionRecheckCaseLen {
		t.Fatalf("test output length=%d, want >=%d", len(out), sessionRecheckCaseLen)
	}
	return sessionRecheckResult{
		revoked:           out[24] != 0,
		sessPolicyVersion: binary.LittleEndian.Uint32(out[16:20]),
	}
}

// TestSessionPolicyRevoked exercises the datapath re-check an update relies on:
// an established flow is judged against the current policy the first time it is
// seen under a new generation, and the decision is then cached.
func TestSessionPolicyRevoked(t *testing.T) {
	const (
		ifindex     = uint32(700)
		snatPort    = uint16(0x5000) // 80, network byte order on little-endian
		otherPort   = uint16(0xBB01) // 443
		packetSNAT  = packetClassSNAT
		packetL7    = packetClassL7Proxy
		schemeNone  = uint8(0)
		schemeHTTP  = uint8(1)
		schemeHTTPS = uint8(2)
		protoTCP    = uint8(6)
		protoUDP    = uint8(17)
		protoICMP   = uint8(1)
	)

	env := loadEgressPolicyTestEnv(t)
	allowInner, denyInner := env.attachInnerMaps(t, ifindex)

	allowed := mustParseCIDRForTest(t, "192.0.2.30")
	l7Host := mustParseCIDRForTest(t, "192.0.2.31")
	denied := mustParseCIDRForTest(t, "192.0.2.32")

	// classify_egress_flow defaults to SNAT, so "no longer allowed" has to be
	// expressed as an explicit deny rather than the absence of an allow.
	denyKey := lpmKey{Prefixlen: 32, IP: denied.IP}
	denyVal := uint32(netPolicyValueStatic)
	if err := denyInner.Update(&denyKey, &denyVal, ebpf.UpdateAny); err != nil {
		t.Fatalf("seed deny: %v", err)
	}

	// A plain allow for one host, and an HTTPS-only L7 rule for another.
	plainKey := lpmKeyV3{Prefixlen: 32, IP: allowed.IP}
	if err := allowInner.Update(&plainKey, &netPolicyValueV3{KeyPrefixlen: 32}, ebpf.UpdateAny); err != nil {
		t.Fatalf("seed plain allow: %v", err)
	}
	l7Key := lpmKeyV3{Prefixlen: 48, IP: l7Host.IP, Port: otherPort}
	if err := allowInner.Update(&l7Key, &netPolicyValueV3{
		Flags: netPolicyFlagL7Required, Scheme: L7SchemeHTTPS, KeyPrefixlen: 48,
	}, ebpf.UpdateAny); err != nil {
		t.Fatalf("seed L7 allow: %v", err)
	}
	// An L7-only host that deny_out also covers. Its rule is a TCP-only /56
	// row, so a UDP session created while a legacy (ip, port)/48 row let UDP
	// through is retired on the next generation.
	l7Denied := mustParseCIDRForTest(t, "192.0.2.33")
	l7DeniedKey := lpmKeyV3{Prefixlen: 56, IP: l7Denied.IP, Port: otherPort, Proto: ipprotoTCP}
	if err := allowInner.Update(&l7DeniedKey, &netPolicyValueV3{
		Flags: netPolicyFlagL7Required, Scheme: L7SchemeHTTPS, KeyPrefixlen: 56,
	}, ebpf.UpdateAny); err != nil {
		t.Fatalf("seed L7 allow for denied host: %v", err)
	}
	l7DeniedDeny := lpmKey{Prefixlen: 32, IP: l7Denied.IP}
	if err := denyInner.Update(&l7DeniedDeny, &denyVal, ebpf.UpdateAny); err != nil {
		t.Fatalf("seed deny for L7 host: %v", err)
	}

	tests := []struct {
		name        string
		tc          sessionRecheckCase
		wantRevoked bool
		wantVersion uint32
	}{
		{
			// Denied by the current policy, but the generation matches, so the
			// flow keeps running on its cached verdict.
			name: "same generation is not re-evaluated",
			tc: sessionRecheckCase{
				ifindex: ifindex, daddr: denied.IP, dport: snatPort,
				sessPolicyVersion: 5, metaPolicyVersion: 5,
			},
			wantRevoked: false,
			wantVersion: 5,
		},
		{
			name: "still allowed under the new generation is restamped",
			tc: sessionRecheckCase{
				ifindex: ifindex, daddr: allowed.IP, dport: snatPort,
				sessPolicyVersion: 5, metaPolicyVersion: 6,
			},
			wantRevoked: false,
			wantVersion: 6,
		},
		{
			name: "no longer allowed is revoked",
			tc: sessionRecheckCase{
				ifindex: ifindex, daddr: denied.IP, dport: snatPort,
				sessPolicyVersion: 5, metaPolicyVersion: 6,
			},
			wantRevoked: true,
			wantVersion: 5,
		},
		{
			// SNAT and L7 disagree on the reply tuple and on who terminates
			// the connection, so a flow cannot migrate between them.
			name: "verdict change SNAT to L7 is revoked",
			tc: sessionRecheckCase{
				ifindex: ifindex, daddr: l7Host.IP, dport: otherPort,
				packetClass: packetSNAT, l7Scheme: schemeNone, protocol: protoTCP,
				sessPolicyVersion: 5, metaPolicyVersion: 6,
			},
			wantRevoked: true,
			wantVersion: 5,
		},
		{
			name: "verdict change L7 scheme is revoked",
			tc: sessionRecheckCase{
				ifindex: ifindex, daddr: l7Host.IP, dport: otherPort,
				packetClass: packetL7, l7Scheme: schemeHTTP, protocol: protoTCP,
				sessPolicyVersion: 5, metaPolicyVersion: 6,
			},
			wantRevoked: true,
			wantVersion: 5,
		},
		{
			name: "unchanged L7 verdict is restamped",
			tc: sessionRecheckCase{
				ifindex: ifindex, daddr: l7Host.IP, dport: otherPort,
				packetClass: packetL7, l7Scheme: schemeHTTPS, protocol: protoTCP,
				sessPolicyVersion: 5, metaPolicyVersion: 6,
			},
			wantRevoked: false,
			wantVersion: 6,
		},
		{
			name: "UDP SNAT against an L7 dest is restamped",
			tc: sessionRecheckCase{
				ifindex: ifindex, daddr: l7Host.IP, dport: otherPort,
				packetClass: packetSNAT, l7Scheme: schemeNone, protocol: protoUDP,
				sessPolicyVersion: 5, metaPolicyVersion: 6,
			},
			wantRevoked: false,
			wantVersion: 6,
		},
		{
			name: "UDP SNAT against a denied L7-only dest is revoked",
			tc: sessionRecheckCase{
				ifindex: ifindex, daddr: l7Denied.IP, dport: otherPort,
				packetClass: packetSNAT, l7Scheme: schemeNone, protocol: protoUDP,
				sessPolicyVersion: 5, metaPolicyVersion: 6,
			},
			wantRevoked: true,
			wantVersion: 5,
		},
		{
			name: "TCP L7 against a denied L7-only dest is restamped",
			tc: sessionRecheckCase{
				ifindex: ifindex, daddr: l7Denied.IP, dport: otherPort,
				packetClass: packetL7, l7Scheme: schemeHTTPS, protocol: protoTCP,
				sessPolicyVersion: 5, metaPolicyVersion: 6,
			},
			wantRevoked: false,
			wantVersion: 6,
		},
		{
			name: "ICMP SNAT against an L7 dest is restamped",
			tc: sessionRecheckCase{
				ifindex: ifindex, daddr: l7Host.IP, dport: otherPort,
				packetClass: packetSNAT, l7Scheme: schemeNone, protocol: protoICMP,
				sessPolicyVersion: 5, metaPolicyVersion: 6,
			},
			wantRevoked: false,
			wantVersion: 6,
		},
		{
			// 0 is an ordinary generation, not a sentinel. A fresh TAP and the
			// sessions it stamps both sit at 0, as does everything written before
			// the field existed, so an upgrade must re-evaluate none of it: this
			// destination is denied by the current policy and still survives.
			name: "generation 0 on both sides is not re-evaluated",
			tc: sessionRecheckCase{
				ifindex: ifindex, daddr: denied.IP, dport: snatPort,
				sessPolicyVersion: 0, metaPolicyVersion: 0,
			},
			wantRevoked: false,
			wantVersion: 0,
		},
		{
			name: "generation 0 against a newer one is re-evaluated",
			tc: sessionRecheckCase{
				ifindex: ifindex, daddr: allowed.IP, dport: snatPort,
				sessPolicyVersion: 0, metaPolicyVersion: 1,
			},
			wantRevoked: false,
			wantVersion: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := runSessionRecheckCase(t, env.recheckProgram, tt.tc)
			if got.revoked != tt.wantRevoked {
				t.Errorf("revoked=%v, want %v", got.revoked, tt.wantRevoked)
			}
			if got.sessPolicyVersion != tt.wantVersion {
				t.Errorf("session policy_version=%d, want %d", got.sessPolicyVersion, tt.wantVersion)
			}
		})
	}
}

func TestClassifyEgressFlowStaticL7SteerPorts(t *testing.T) {
	env := loadEgressPolicyTestEnv(t)
	ifindex := uint32(707)
	allowInner, denyInner := env.attachInnerMaps(t, ifindex)

	// deny-all 0.0.0.0/0
	denyAll := mustParseCIDRForTest(t, "0.0.0.0/0")
	staticVal := uint32(netPolicyValueStatic)
	if err := denyInner.Update(&denyAll, &staticVal, ebpf.UpdateAny); err != nil {
		t.Fatalf("install deny_out 0.0.0.0/0: %v", err)
	}

	// Steering must take precedence over both /32 and exact /56 IP allows.
	explicitIP := mustParseCIDRForTest(t, "198.51.100.10/32")
	explicitKey := lpmKeyV3{Prefixlen: 32, IP: explicitIP.IP}
	explicitVal := netPolicyValueV3{KeyPrefixlen: 32}
	if err := allowInner.Update(&explicitKey, &explicitVal, ebpf.UpdateAny); err != nil {
		t.Fatalf("install allow_out_v3 explicit IP: %v", err)
	}

	exact := lpmKeyV3{Prefixlen: 56, IP: explicitIP.IP, Port: htonsPort(9443), Proto: ipprotoTCP}
	if err := allowInner.Put(exact, netPolicyValueV3{KeyPrefixlen: 56}); err != nil {
		t.Fatal(err)
	}
	snap := PolicySnapshot{L7SteerPorts: []L7Port{
		{Port: 80, Scheme: L7SchemeHTTP}, {Port: 443, Scheme: L7SchemeHTTPS}, {Port: 9443, Scheme: L7SchemeHTTPS},
	}}
	for k, v := range computeEffectiveAllowOut(&snap) {
		if err := allowInner.Put(k, v); err != nil {
			t.Fatal(err)
		}
	}

	anyPublicIP := mustParseCIDRForTest(t, "93.184.216.34/32").IP
	tests := []struct {
		name  string
		daddr uint32
		dport uint16
		proto uint8
		want  uint8
	}{
		{"TCP 80 -> FLOW_HTTP", anyPublicIP, htonsPort(80), ipprotoTCP, flowVerdictHTTP},
		{"TCP 443 -> FLOW_HTTPS", anyPublicIP, htonsPort(443), ipprotoTCP, flowVerdictHTTPS},
		{"TCP 9443 -> FLOW_HTTPS", anyPublicIP, htonsPort(9443), ipprotoTCP, flowVerdictHTTPS},
		{"TCP 22 unsteered -> FLOW_REJECT", anyPublicIP, htonsPort(22), ipprotoTCP, flowVerdictReject},
		{"UDP 443 never steered -> FLOW_REJECT", anyPublicIP, htonsPort(443), ipprotoUDP, flowVerdictReject},
		{"ICMP never steered -> FLOW_REJECT", anyPublicIP, 0, ipprotoICMP, flowVerdictReject},
		{"HTTPS steering beats IP allow", explicitIP.IP, htonsPort(443), ipprotoTCP, flowVerdictHTTPS},
		{"HTTPS steering beats exact TCP allow", explicitIP.IP, htonsPort(9443), ipprotoTCP, flowVerdictHTTPS},
		{"UDP uses real IP allow", explicitIP.IP, htonsPort(443), ipprotoUDP, flowVerdictSNAT},
		{"TCP 22 uses real IP allow", explicitIP.IP, htonsPort(22), ipprotoTCP, flowVerdictSNAT},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := runEgressPolicyCaseProto(t, env.program, ifindex, tt.daddr, tt.dport, tt.proto)
			if got != tt.want {
				t.Fatalf("verdict=%d, want %d", got, tt.want)
			}
		})
	}
	if got := runSessionRecheckCase(t, env.recheckProgram, sessionRecheckCase{
		ifindex: ifindex, daddr: explicitIP.IP, dport: htonsPort(9443), protocol: ipprotoTCP,
		sessPolicyVersion: 2, metaPolicyVersion: 3, packetClass: packetClassSNAT,
	}); !got.revoked {
		t.Fatal("old direct session should be revoked after HTTPS steering is installed")
	}
}

func TestClassifyEgressFlowSentinelProbeAndLegacyExpiry(t *testing.T) {
	env := loadEgressPolicyTestEnv(t)
	daddr := mustParseCIDRForTest(t, "192.0.2.20").IP
	port := htonsPort(443)
	const flags = netPolicyFlagL7Required | netPolicyFlagL7Sentinel
	for i, tc := range []struct {
		name string
		key  lpmKeyV3
		val  netPolicyValueV3
		want uint8
	}{
		{"ordinary /0 is a real allow", lpmKeyV3{}, netPolicyValueV3{}, flowVerdictSNAT},
		{"marked /0 never steers", lpmKeyV3{}, netPolicyValueV3{Flags: flags, Scheme: L7SchemeHTTP}, flowVerdictReject},
		{"zero subnet never steers", lpmKeyV3{Prefixlen: 8}, netPolicyValueV3{KeyPrefixlen: 8, Flags: flags, Scheme: L7SchemeHTTPS}, flowVerdictReject},
		{"zero /48 never steers", lpmKeyV3{Prefixlen: 48, Port: port}, netPolicyValueV3{KeyPrefixlen: 48, Flags: flags, Scheme: L7SchemeHTTP}, flowVerdictReject},
		{"missing marker", lpmKeyV3{Prefixlen: 56, Port: port, Proto: ipprotoTCP}, netPolicyValueV3{KeyPrefixlen: 56, Flags: netPolicyFlagL7Required, Scheme: L7SchemeHTTPS}, flowVerdictReject},
		{"missing L7 required", lpmKeyV3{Prefixlen: 56, Port: port, Proto: ipprotoTCP}, netPolicyValueV3{KeyPrefixlen: 56, Flags: netPolicyFlagL7Sentinel, Scheme: L7SchemeHTTPS}, flowVerdictReject},
		{"non-static sentinel", lpmKeyV3{Prefixlen: 56, Port: port, Proto: ipprotoTCP}, netPolicyValueV3{KeyPrefixlen: 56, Flags: flags, Scheme: L7SchemeHTTPS, ExpiresAtNS: ^uint64(0)}, flowVerdictReject},
		{"expired learned allow", lpmKeyV3{Prefixlen: 32, IP: daddr}, netPolicyValueV3{KeyPrefixlen: 32, ExpiresAtNS: 1}, flowVerdictReject},
		{"expired learned L7", lpmKeyV3{Prefixlen: 48, IP: daddr, Port: port}, netPolicyValueV3{KeyPrefixlen: 48, Flags: netPolicyFlagL7Required, Scheme: L7SchemeHTTPS, ExpiresAtNS: 1}, flowVerdictReject},
		{"live learned L7", lpmKeyV3{Prefixlen: 48, IP: daddr, Port: port}, netPolicyValueV3{KeyPrefixlen: 48, Flags: netPolicyFlagL7Required, Scheme: L7SchemeHTTPS, ExpiresAtNS: ^uint64(0)}, flowVerdictHTTPS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ifindex := uint32(801 + i)
			allow, deny := env.attachInnerMaps(t, ifindex)
			if err := deny.Put(lpmKey{}, uint32(1)); err != nil {
				t.Fatal(err)
			}
			if err := allow.Put(tc.key, tc.val); err != nil {
				t.Fatal(err)
			}
			if got := runEgressPolicyCase(t, env.program, ifindex, daddr, port); got != tc.want {
				t.Fatalf("got verdict %d, want %d", got, tc.want)
			}
		})
	}
}
