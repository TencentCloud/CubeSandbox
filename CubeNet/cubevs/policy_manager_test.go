package cubevs

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"testing"

	"github.com/cilium/ebpf"
)

// ---------------------------------------------------------------------------
// Harness
// ---------------------------------------------------------------------------

// newPolicyManagerTest pins fresh policy maps on a scratch bpffs, points
// snapshots at a temp dir, and clears the process-wide registry and inner-map
// cache so each test starts from nothing.
//
// Never touches the real /sys/fs/bpf: a Cubelet may be running on this host.
func newPolicyManagerTest(t *testing.T, ifindex uint32) {
	t.Helper()
	pinPolicyMaps(t, ifindex)
	pinTAPMetadataMaps(t)

	// setDNSPolicyFlags and bumpPolicyVersion do a read-modify-write, so the
	// sandbox needs the metadata row a registered TAP would have.
	if err := UpsertTAPDeviceMetadata(ifindex, net.IPv4(10, 0, 0, 1), "policy-manager-test", 1); err != nil {
		t.Fatalf("seed TAP metadata: %v", err)
	}

	SetPolicySnapshotDir(t.TempDir())
	resetPolicyManagerRegistry(t)
}

func resetPolicyManagerRegistry(t *testing.T) {
	t.Helper()
	clear := func() {
		managerRegistryMu.Lock()
		managerRegistry = map[uint32]*NetPolicyManager{}
		managerInit = map[uint32]chan struct{}{}
		managerRegistryMu.Unlock()
		clearPolicyInnerCacheForTest()
	}
	clear()
	t.Cleanup(clear)
}

// restartProcess simulates a Cubelet restart: the in-memory registry and the
// inner-map cache are lost, while the pinned maps and the snapshot files on
// tmpfs survive.
func restartProcess(t *testing.T) {
	t.Helper()
	managerRegistryMu.Lock()
	managerRegistry = map[uint32]*NetPolicyManager{}
	managerInit = map[uint32]chan struct{}{}
	managerRegistryMu.Unlock()
	clearPolicyInnerCacheForTest()
}

func mvmOptions(allowOut []string, l7 []L7Target, denyOut []string) MVMOptions {
	opts := MVMOptions{}
	if allowOut != nil {
		opts.AllowOut = &allowOut
	}
	if l7 != nil {
		opts.L7AllowOut = &l7
	}
	if denyOut != nil {
		opts.DenyOut = &denyOut
	}
	return opts
}

func learnUnmatched(t *testing.T, ifindex uint32, qname, ip string) {
	t.Helper()
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	err = mgr.LearnDNS(qname, []DNSAnswer{{IP: net.ParseIP(ip), TTLSeconds: 600}})
	if !errors.Is(err, errDNSNoMatchingRule) {
		t.Fatalf("LearnDNS(%q) = %v, want no matching rule", qname, err)
	}
}

// learn drives one DNS response into the manager for ifindex.
func learn(t *testing.T, ifindex uint32, qname string, ips ...string) {
	t.Helper()
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	answers := make([]DNSAnswer, 0, len(ips))
	for _, ip := range ips {
		answers = append(answers, DNSAnswer{IP: net.ParseIP(ip), TTLSeconds: 600})
	}
	if err := mgr.LearnDNS(qname, answers); err != nil {
		t.Fatalf("LearnDNS(%q): %v", qname, err)
	}
}

func mustUpdatePolicy(t *testing.T, ifindex uint32, opts MVMOptions) {
	t.Helper()
	if err := UpdateTAPDevicePolicy(ifindex, opts); err != nil {
		t.Fatalf("UpdateTAPDevicePolicy: %v", err)
	}
}

func allowKey(t *testing.T, ip string, port uint16) lpmKeyV3 {
	t.Helper()
	addr := net.ParseIP(ip).To4()
	if addr == nil {
		t.Fatalf("bad test IP %q", ip)
	}
	key := lpmKeyV3{Prefixlen: 32, IP: ipToUint32(addr)}
	if port != 0 {
		// L7 rows are (ip, port, TCP)/58.
		key.Prefixlen = 58
		key.Port = htonsPort(port)
		key.Proto = ipprotoTCP
	}
	return key
}

// allowRow reports the installed row for (ip, port), if any.
func allowRow(t *testing.T, ifindex uint32, ip string, port uint16) (netPolicyValueV3, bool) {
	t.Helper()
	inner := mustInner(t, MapNameAllowOutV3, ifindex)
	key := allowKey(t, ip, port)
	var value netPolicyValueV3
	err := inner.Lookup(&key, &value)
	if err != nil {
		return netPolicyValueV3{}, false
	}
	// LPM lookups are longest-prefix: a hit under a shorter covering key is
	// not the row we asked about.
	if value.KeyPrefixlen != uint8(key.Prefixlen) {
		return netPolicyValueV3{}, false
	}
	return value, true
}

func requireAllowRow(t *testing.T, ifindex uint32, ip string, port uint16) netPolicyValueV3 {
	t.Helper()
	value, ok := allowRow(t, ifindex, ip, port)
	if !ok {
		t.Fatalf("allow_out_v3 row for %s:%d missing, want present", ip, port)
	}
	return value
}

func requireNoAllowRow(t *testing.T, ifindex uint32, ip string, port uint16) {
	t.Helper()
	if value, ok := allowRow(t, ifindex, ip, port); ok {
		t.Fatalf("allow_out_v3 row for %s:%d still present: %+v", ip, port, value)
	}
}

// ---------------------------------------------------------------------------
// T01 — revoking a domain retires the addresses it taught, immediately
// ---------------------------------------------------------------------------

// TestRevokeDomainRetiresLearnedRowsImmediately is the whole point of moving
// learning to user space: dropping a domain rule must remove the rows it
// taught without waiting for a TTL or a reaper pass.
func TestRevokeDomainRetiresLearnedRowsImmediately(t *testing.T) {
	const ifindex = uint32(701)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"qq.com"}, nil, nil))
	learn(t, ifindex, "qq.com", "1.2.3.4")

	row := requireAllowRow(t, ifindex, "1.2.3.4", 0)
	if row.ExpiresAtNS == 0 {
		t.Fatal("learned row must carry a TTL, not a static zero expiry")
	}

	// No clock advance, no reaper run.
	mustUpdatePolicy(t, ifindex, mvmOptions([]string{}, nil, nil))
	requireNoAllowRow(t, ifindex, "1.2.3.4", 0)
}

// TestRevokeL7DomainRetiresLearnedPortRows is the same guarantee for the /58
// rows an L7 domain rule teaches.
func TestRevokeL7DomainRetiresLearnedPortRows(t *testing.T) {
	const ifindex = uint32(702)
	newPolicyManagerTest(t, ifindex)

	l7 := []L7Target{{Host: "qq.com", Port: 8080, Scheme: L7SchemeHTTP}}
	mustUpdatePolicy(t, ifindex, mvmOptions(nil, l7, nil))
	learn(t, ifindex, "qq.com", "1.2.3.4")

	row := requireAllowRow(t, ifindex, "1.2.3.4", 8080)
	if row.Scheme != L7SchemeHTTP {
		t.Fatalf("scheme = %d, want HTTP", row.Scheme)
	}

	mustUpdatePolicy(t, ifindex, mvmOptions(nil, []L7Target{}, nil))
	requireNoAllowRow(t, ifindex, "1.2.3.4", 8080)
}

// TestRevokeDomainWithL3CoexistenceRetiresBothRowShapes: a host that is both
// plain-allowed and L7-ruled teaches a /32 and one /48 per port. Revoking must
// take all of them.
func TestRevokeDomainWithL3CoexistenceRetiresBothRowShapes(t *testing.T) {
	const ifindex = uint32(703)
	newPolicyManagerTest(t, ifindex)

	l7 := []L7Target{{Host: "qq.com", Port: 8080, Scheme: L7SchemeHTTP}}
	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"qq.com"}, l7, nil))
	learn(t, ifindex, "qq.com", "1.2.3.4")

	requireAllowRow(t, ifindex, "1.2.3.4", 8080)
	plain := requireAllowRow(t, ifindex, "1.2.3.4", 0)
	if plain.Flags&uint8(netPolicyFlagL7Required) != 0 {
		t.Fatalf("plain /32 must not carry the L7 marker: %#x", plain.Flags)
	}

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{}, []L7Target{}, nil))
	requireNoAllowRow(t, ifindex, "1.2.3.4", 8080)
	requireNoAllowRow(t, ifindex, "1.2.3.4", 0)
}

// ---------------------------------------------------------------------------
// T02 — shared addresses
// ---------------------------------------------------------------------------

// TestSharedLearnedIPSurvivesPartialRevoke is the case a per-row provenance
// stamp cannot get right: two domains resolve to one address, so the row must
// live until the last of them is revoked. Any implementation that deletes by
// "the addresses this domain taught" fails here.
func TestSharedLearnedIPSurvivesPartialRevoke(t *testing.T) {
	const ifindex = uint32(704)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"cdn.qq.com", "img.qq.com"}, nil, nil))
	learn(t, ifindex, "cdn.qq.com", "1.2.3.4")
	learn(t, ifindex, "img.qq.com", "1.2.3.4")
	requireAllowRow(t, ifindex, "1.2.3.4", 0)

	// Revoke one holder: the other still authorises the address.
	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"img.qq.com"}, nil, nil))
	requireAllowRow(t, ifindex, "1.2.3.4", 0)

	// Revoke the last holder: now it goes.
	mustUpdatePolicy(t, ifindex, mvmOptions([]string{}, nil, nil))
	requireNoAllowRow(t, ifindex, "1.2.3.4", 0)
}

// TestL7AndPlainDomainLearnSameIP: an L7 domain and a different plain
// allow_out domain that resolve to the same address must install both row
// shapes. The /58 rows keep named HTTP(S) on the L7 path; the /32 from the
// plain domain is the L3 grant an unnamed identity on that IP falls back to.
func TestL7AndPlainDomainLearnSameIP(t *testing.T) {
	l7 := []L7Target{{Host: "a.vip.com"}}
	plain := []string{"b.vip.com"}
	const ip = "1.2.3.4"

	cases := []struct {
		name    string
		ifindex uint32
		first   string
		second  string
	}{
		{name: "L7 then plain", ifindex: 722, first: "a.vip.com", second: "b.vip.com"},
		{name: "plain then L7", ifindex: 723, first: "b.vip.com", second: "a.vip.com"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			newPolicyManagerTest(t, tc.ifindex)
			mustUpdatePolicy(t, tc.ifindex, mvmOptions(plain, l7, nil))
			learn(t, tc.ifindex, tc.first, ip)
			learn(t, tc.ifindex, tc.second, ip)

			plainRow := requireAllowRow(t, tc.ifindex, ip, 0)
			if plainRow.Flags&uint8(netPolicyFlagL7Required) != 0 {
				t.Fatalf("plain /32 must not carry L7_REQUIRED: %#x", plainRow.Flags)
			}
			if plainRow.ExpiresAtNS == 0 {
				t.Fatal("learned /32 must carry a TTL")
			}
			for _, port := range []uint16{80, 443} {
				row := requireAllowRow(t, tc.ifindex, ip, port)
				if row.Flags&uint8(netPolicyFlagL7Required) == 0 {
					t.Fatalf("L7 row for port %d missing L7_REQUIRED: %#x", port, row.Flags)
				}
			}

			// Revoking the plain domain retires only the /32.
			mustUpdatePolicy(t, tc.ifindex, mvmOptions([]string{}, l7, nil))
			requireNoAllowRow(t, tc.ifindex, ip, 0)
			requireAllowRow(t, tc.ifindex, ip, 80)
			requireAllowRow(t, tc.ifindex, ip, 443)

			// Restore both rules and re-learn: revoking L7 retires only the /58s.
			mustUpdatePolicy(t, tc.ifindex, mvmOptions(plain, l7, nil))
			learn(t, tc.ifindex, "a.vip.com", ip)
			learn(t, tc.ifindex, "b.vip.com", ip)
			requireAllowRow(t, tc.ifindex, ip, 0)
			mustUpdatePolicy(t, tc.ifindex, mvmOptions(plain, []L7Target{}, nil))
			requireAllowRow(t, tc.ifindex, ip, 0)
			requireNoAllowRow(t, tc.ifindex, ip, 80)
			requireNoAllowRow(t, tc.ifindex, ip, 443)
		})
	}
}

// TestWildcardRevokeRetiresAllItsSubdomains: subdomains matched by one wildcard
// all lose their addresses together, since they all stop matching at once.
func TestWildcardRevokeRetiresAllItsSubdomains(t *testing.T) {
	const ifindex = uint32(705)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"*.qq.com"}, nil, nil))
	learn(t, ifindex, "a.qq.com", "1.2.3.4")
	learn(t, ifindex, "b.qq.com", "5.6.7.8")
	requireAllowRow(t, ifindex, "1.2.3.4", 0)
	requireAllowRow(t, ifindex, "5.6.7.8", 0)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{}, nil, nil))
	requireNoAllowRow(t, ifindex, "1.2.3.4", 0)
	requireNoAllowRow(t, ifindex, "5.6.7.8", 0)
}

// ---------------------------------------------------------------------------
// T03 — the rule survives but its L7 port set changes
// ---------------------------------------------------------------------------

// TestL7PortSetChangeRewritesLearnedRows: rows are derived from the *current*
// rule on every apply, so a changed port set moves the learned /48s without
// needing a fresh DNS response.
func TestL7PortSetChangeRewritesLearnedRows(t *testing.T) {
	const ifindex = uint32(706)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions(nil,
		[]L7Target{{Host: "qq.com", Port: 8080, Scheme: L7SchemeHTTP}}, nil))
	learn(t, ifindex, "qq.com", "1.2.3.4")
	requireAllowRow(t, ifindex, "1.2.3.4", 8080)

	mustUpdatePolicy(t, ifindex, mvmOptions(nil,
		[]L7Target{{Host: "qq.com", Port: 9090, Scheme: L7SchemeHTTPS}}, nil))

	requireNoAllowRow(t, ifindex, "1.2.3.4", 8080)
	row := requireAllowRow(t, ifindex, "1.2.3.4", 9090)
	if row.Scheme != L7SchemeHTTPS {
		t.Fatalf("scheme = %d, want HTTPS", row.Scheme)
	}
}

func TestL7PortSetGrowthAddsLearnedRows(t *testing.T) {
	const ifindex = uint32(707)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions(nil,
		[]L7Target{{Host: "qq.com", Port: 8080, Scheme: L7SchemeHTTP}}, nil))
	learn(t, ifindex, "qq.com", "1.2.3.4")

	mustUpdatePolicy(t, ifindex, mvmOptions(nil, []L7Target{
		{Host: "qq.com", Port: 8080, Scheme: L7SchemeHTTP},
		{Host: "qq.com", Port: 9090, Scheme: L7SchemeHTTPS},
	}, nil))

	requireAllowRow(t, ifindex, "1.2.3.4", 8080)
	requireAllowRow(t, ifindex, "1.2.3.4", 9090)
}

// TestL7PortSetResetToDefaultsRewritesLearnedRows: dropping the explicit port
// set falls back to {80, 443}, and the old explicit row must go.
func TestL7PortSetResetToDefaultsRewritesLearnedRows(t *testing.T) {
	const ifindex = uint32(708)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions(nil,
		[]L7Target{{Host: "qq.com", Port: 8080, Scheme: L7SchemeHTTP}}, nil))
	learn(t, ifindex, "qq.com", "1.2.3.4")

	mustUpdatePolicy(t, ifindex, mvmOptions(nil, []L7Target{{Host: "qq.com"}}, nil))

	requireNoAllowRow(t, ifindex, "1.2.3.4", 8080)
	requireAllowRow(t, ifindex, "1.2.3.4", 80)
	requireAllowRow(t, ifindex, "1.2.3.4", 443)
}

// ---------------------------------------------------------------------------
// T06 / T19 — what must not be learned, and what must
// ---------------------------------------------------------------------------

// TestLearnRejectsUnmatchedQName: a response for a name no rule covers must
// touch neither the index nor the maps.
func TestLearnRejectsUnmatchedQName(t *testing.T) {
	const ifindex = uint32(709)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"qq.com"}, nil, nil))
	learnUnmatched(t, ifindex, "evil.com", "9.9.9.9")

	requireNoAllowRow(t, ifindex, "9.9.9.9", 0)

	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	mgr.mu.Lock()
	_, tracked := mgr.snap.DynamicLearned["evil.com"]
	mgr.mu.Unlock()
	if tracked {
		t.Fatal("unmatched QName must not enter the learned index")
	}
}

// TestLearnRejectsApexUnderWildcardOnly: "*.qq.com" does not cover the apex, so
// a reply for "qq.com" must not be learned.
func TestLearnRejectsApexUnderWildcardOnly(t *testing.T) {
	const ifindex = uint32(710)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"*.qq.com"}, nil, nil))
	learnUnmatched(t, ifindex, "qq.com", "1.2.3.4")
	requireNoAllowRow(t, ifindex, "1.2.3.4", 0)

	learn(t, ifindex, "a.qq.com", "5.6.7.8")
	requireAllowRow(t, ifindex, "5.6.7.8", 0)
}

// TestDomainOnlyPolicyStillLearns is a regression guard on the create path.
// A sandbox whose policy names only domains has an empty static allow_out set;
// an install path that skipped its work in that case would leave the sandbox
// without a domain index and silently never learn anything.
func TestDomainOnlyPolicyStillLearns(t *testing.T) {
	const ifindex = uint32(711)
	newPolicyManagerTest(t, ifindex)

	// applyNetPolicy, not UpdateTAPDevicePolicy: this is the create path.
	if err := applyNetPolicy(ifindex, mvmOptions([]string{"qq.com"}, nil, nil)); err != nil {
		t.Fatalf("applyNetPolicy: %v", err)
	}
	learn(t, ifindex, "qq.com", "1.2.3.4")
	requireAllowRow(t, ifindex, "1.2.3.4", 0)
}

// ---------------------------------------------------------------------------
// T20 — a learned row must never demote a static one
// ---------------------------------------------------------------------------

// TestLearnDoesNotExpireStaticRow: when a static rule and a DNS answer name the
// same key, the static (zero) expiry wins. Otherwise the row would age out and
// the reaper would delete a control-plane rule.
func TestLearnDoesNotExpireStaticRow(t *testing.T) {
	const ifindex = uint32(712)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"1.2.3.4", "qq.com"}, nil, nil))
	if row := requireAllowRow(t, ifindex, "1.2.3.4", 0); row.ExpiresAtNS != 0 {
		t.Fatalf("static row expiry = %d, want 0", row.ExpiresAtNS)
	}

	learn(t, ifindex, "qq.com", "1.2.3.4")

	row := requireAllowRow(t, ifindex, "1.2.3.4", 0)
	if row.ExpiresAtNS != 0 {
		t.Fatalf("static row picked up a TTL (%d) from a DNS answer", row.ExpiresAtNS)
	}
}

// TestLearnDoesNotExpireStaticL7Row is the same guarantee on an exact /48.
func TestLearnDoesNotExpireStaticL7Row(t *testing.T) {
	const ifindex = uint32(713)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"qq.com"},
		[]L7Target{
			{Host: "1.2.3.4", Port: 8080, Scheme: L7SchemeHTTP},
			{Host: "qq.com", Port: 8080, Scheme: L7SchemeHTTP},
		}, nil))
	if row := requireAllowRow(t, ifindex, "1.2.3.4", 8080); row.ExpiresAtNS != 0 {
		t.Fatalf("static /48 expiry = %d, want 0", row.ExpiresAtNS)
	}

	learn(t, ifindex, "qq.com", "1.2.3.4")

	if row := requireAllowRow(t, ifindex, "1.2.3.4", 8080); row.ExpiresAtNS != 0 {
		t.Fatalf("static /48 picked up a TTL (%d)", row.ExpiresAtNS)
	}
}

// TestStaticRuleRemovalStillRetiresRowHeldOnlyByStatic: once the static rule is
// gone and no QName holds the key, the row must go.
func TestStaticRuleRemovalStillRetiresRowHeldOnlyByStatic(t *testing.T) {
	const ifindex = uint32(714)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"1.2.3.4"}, nil, nil))
	requireAllowRow(t, ifindex, "1.2.3.4", 0)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{}, nil, nil))
	requireNoAllowRow(t, ifindex, "1.2.3.4", 0)
}

// ---------------------------------------------------------------------------
// T04 — the index has to survive a Cubelet restart
// ---------------------------------------------------------------------------

// TestRevokeAfterRestartStillRetiresLearnedRows: the pinned maps outlive the
// process, so if the learned index did not, an update after a restart could
// only manage static rows — exactly the gap this work closes.
func TestRevokeAfterRestartStillRetiresLearnedRows(t *testing.T) {
	const ifindex = uint32(715)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"qq.com"}, nil, nil))
	learn(t, ifindex, "qq.com", "1.2.3.4")
	requireAllowRow(t, ifindex, "1.2.3.4", 0)

	restartProcess(t)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{}, nil, nil))
	requireNoAllowRow(t, ifindex, "1.2.3.4", 0)
}

// TestRestartPreservesLearnedRowsWhenRuleSurvives is the other half: a restart
// must not blow away learning that is still authorised.
func TestRestartPreservesLearnedRowsWhenRuleSurvives(t *testing.T) {
	const ifindex = uint32(716)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"qq.com"}, nil, nil))
	learn(t, ifindex, "qq.com", "1.2.3.4")

	restartProcess(t)

	// Touching the manager triggers load + reconcile.
	if _, err := GetNetPolicyManager(ifindex); err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	requireAllowRow(t, ifindex, "1.2.3.4", 0)
}

// TestRestartWithoutSnapshotKeepsStaticRows (T28): a lost or corrupt snapshot
// must never present "desired is empty" to the diff and wipe the sandbox's
// policy. reconcile adopts the live maps as its mirror instead.
func TestRestartWithoutSnapshotKeepsStaticRows(t *testing.T) {
	const ifindex = uint32(717)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"1.2.3.4", "qq.com"}, nil, nil))
	learn(t, ifindex, "qq.com", "5.6.7.8")

	// Destroy the snapshot, then restart.
	dir := currentPolicySnapshotDir()
	if err := os.WriteFile(filepath.Join(dir, "717.json"), []byte("{ this is not json"), 0o600); err != nil {
		t.Fatalf("corrupt snapshot: %v", err)
	}
	restartProcess(t)

	if _, err := GetNetPolicyManager(ifindex); err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	// Everything the sandbox had must still be there.
	requireAllowRow(t, ifindex, "1.2.3.4", 0)
	requireAllowRow(t, ifindex, "5.6.7.8", 0)
}

// TestRestartWithoutSnapshotLearnsNewAddress: a lost snapshot must rebuild the
// domain index from dns_allow_v2. The datapath keeps tracking those names, so
// LearnDNS has to install the new address, and the converge that installs it
// must not delete the static rows or the addresses learned before the loss.
// Those older addresses have no QName anymore; they stay until their own TTL,
// including across a later policy push that drops the domain.
func TestRestartWithoutSnapshotLearnsNewAddress(t *testing.T) {
	const ifindex = uint32(882)
	newPolicyManagerTest(t, ifindex)

	l7 := []L7Target{{Host: "qq.com", Port: 8080, Scheme: L7SchemeHTTP}}
	opts := mvmOptions(
		[]string{"198.51.100.9", "example.com"},
		l7,
		[]string{"203.0.113.0/24"},
	)
	mustUpdatePolicy(t, ifindex, opts)
	learn(t, ifindex, "example.com", "198.51.100.20")
	learn(t, ifindex, "qq.com", "198.51.100.21")

	before := mustAllowMirror(t, ifindex)
	denyBefore := mustDenyCIDRs(t, ifindex)
	dnsBefore := mustDNSDomains(t, ifindex)

	dir := currentPolicySnapshotDir()
	if err := os.WriteFile(filepath.Join(dir, "882.json"), []byte("{ this is not json"), 0o600); err != nil {
		t.Fatalf("corrupt snapshot: %v", err)
	}
	restartProcess(t)

	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	mgr.mu.Lock()
	var domains []string
	for _, r := range mgr.snap.DomainRules {
		domains = append(domains, r.Domain)
	}
	adopted := len(mgr.snap.AdoptedDynamic)
	mgr.mu.Unlock()
	sort.Strings(domains)
	if got, want := domains, []string{"example.com", "qq.com"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("rebuilt domain rules = %v, want %v", got, want)
	}
	if adopted == 0 {
		t.Fatal("learned rows were not adopted")
	}

	// A second restart loads the rebuilt snapshot and converges. The maps
	// must still match what was installed before the loss.
	restartProcess(t)
	if _, err := GetNetPolicyManager(ifindex); err != nil {
		t.Fatalf("GetNetPolicyManager after rebuilt snapshot: %v", err)
	}
	if got := mustAllowMirror(t, ifindex); !reflect.DeepEqual(got, before) {
		t.Fatalf("allow_out_v3 changed while reloading the rebuilt snapshot:\n got %v\nwant %v", got, before)
	}

	learn(t, ifindex, "example.com", "198.51.100.30")
	learn(t, ifindex, "qq.com", "198.51.100.31")

	after := mustAllowMirror(t, ifindex)
	for _, row := range before {
		if !allowMirrorHas(after, row) {
			t.Fatalf("pre-loss row dropped by the learn: %+v", row)
		}
	}
	requireAllowRow(t, ifindex, "198.51.100.30", 0)
	requireAllowRow(t, ifindex, "198.51.100.31", 8080)
	if got := mustDenyCIDRs(t, ifindex); !reflect.DeepEqual(got, denyBefore) {
		t.Fatalf("deny_out changed:\n got %v\nwant %v", got, denyBefore)
	}
	if got := mustDNSDomains(t, ifindex); !reflect.DeepEqual(got, dnsBefore) {
		t.Fatalf("dns_allow_v2 changed:\n got %v\nwant %v", got, dnsBefore)
	}

	// The control plane drops both domains. Addresses learned after recovery
	// are bound to a QName and leave with the rule. Addresses adopted from
	// the map have no QName and stay until expiry.
	mustUpdatePolicy(t, ifindex, mvmOptions(
		[]string{"198.51.100.9"}, nil, []string{"203.0.113.0/24"}))
	requireAllowRow(t, ifindex, "198.51.100.9", 0)
	requireAllowRow(t, ifindex, "198.51.100.20", 0)
	requireAllowRow(t, ifindex, "198.51.100.21", 8080)
	requireNoAllowRow(t, ifindex, "198.51.100.30", 0)
	requireNoAllowRow(t, ifindex, "198.51.100.31", 8080)
}

// TestRestartWithoutSnapshotRewritesLearnedPreviousL7Rows: a lost snapshot
// must rewrite leftover learned /56 L7 rows to /58, keeping IP, port, flags,
// scheme and TTL. Port-scoped /56 rows without L7_REQUIRED stay /56.
func TestRestartWithoutSnapshotRewritesLearnedPreviousL7Rows(t *testing.T) {
	const ifindex = uint32(883)
	newPolicyManagerTest(t, ifindex)

	nowNs, err := currentNS()
	if err != nil {
		t.Fatalf("currentNS: %v", err)
	}
	expires := nowNs + 600*nsecPerSec
	l7 := uint8(netPolicyFlagL7Required)
	learned := allowMirrorEntry{
		IP: "198.51.100.40", Prefixlen: 56, Port: 443, Proto: ipprotoTCP,
		Flags: l7, Scheme: L7SchemeHTTPS, ExpiresAtNs: expires,
	}
	legacy := allowMirrorEntry{
		IP: "198.51.100.41", Prefixlen: 48, Port: 80,
		Flags: l7, Scheme: L7SchemeHTTP, ExpiresAtNs: expires,
	}
	port := allowMirrorEntry{
		IP: "198.51.100.42", Prefixlen: 56, Port: 993, Proto: ipprotoTCP,
		ExpiresAtNs: expires,
	}
	plain := allowMirrorEntry{
		IP: "198.51.100.43", Prefixlen: 32, ExpiresAtNs: expires,
	}
	inner := mustInner(t, MapNameAllowOutV3, ifindex)
	for _, row := range []allowMirrorEntry{learned, legacy, port, plain} {
		key, val, err := row.row()
		if err != nil {
			t.Fatal(err)
		}
		if err := inner.Put(&key, &val); err != nil {
			t.Fatalf("seed %+v: %v", row, err)
		}
	}

	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	mgr.mu.Lock()
	adopted := append([]allowMirrorEntry(nil), mgr.snap.AdoptedDynamic...)
	mgr.mu.Unlock()

	wantAdopted := map[allowMirrorEntry]struct{}{
		{IP: "198.51.100.40", Prefixlen: 58, Port: 443, Proto: ipprotoTCP, Flags: l7, Scheme: L7SchemeHTTPS, ExpiresAtNs: expires}: {},
		{IP: "198.51.100.41", Prefixlen: 58, Port: 80, Proto: ipprotoTCP, Flags: l7, Scheme: L7SchemeHTTP, ExpiresAtNs: expires}:   {},
		port:  {},
		plain: {},
	}
	if len(adopted) != len(wantAdopted) {
		t.Fatalf("AdoptedDynamic=%+v, want %d rewritten leftovers", adopted, len(wantAdopted))
	}
	for _, row := range adopted {
		if _, ok := wantAdopted[row]; !ok {
			t.Fatalf("unexpected adopted row %+v", row)
		}
	}

	got := requireAllowRow(t, ifindex, "198.51.100.40", 443)
	if got.KeyPrefixlen != 58 || got.Flags != l7 || got.Scheme != L7SchemeHTTPS || got.ExpiresAtNS != expires {
		t.Fatalf("rewritten learned row=%+v", got)
	}
	got = requireAllowRow(t, ifindex, "198.51.100.41", 80)
	if got.KeyPrefixlen != 58 || got.Flags != l7 || got.Scheme != L7SchemeHTTP || got.ExpiresAtNS != expires {
		t.Fatalf("rewritten legacy row=%+v", got)
	}

	prevKey := lpmKeyV3{Prefixlen: 56, IP: ipToUint32(net.IPv4(198, 51, 100, 40)), Port: htonsPort(443), Proto: ipprotoTCP}
	var prevVal netPolicyValueV3
	if err := inner.Lookup(&prevKey, &prevVal); err == nil && prevVal.KeyPrefixlen == 56 {
		t.Fatal("learned /56 L7 row survived snapshot-loss adoption")
	}
	legacyKey := lpmKeyV3{Prefixlen: 48, IP: ipToUint32(net.IPv4(198, 51, 100, 41)), Port: htonsPort(80)}
	if err := inner.Lookup(&legacyKey, &prevVal); err == nil && prevVal.KeyPrefixlen == 48 {
		t.Fatal("learned /48 L7 row survived snapshot-loss adoption")
	}

	portKey := lpmKeyV3{Prefixlen: 56, IP: ipToUint32(net.IPv4(198, 51, 100, 42)), Port: htonsPort(993), Proto: ipprotoTCP}
	var portVal netPolicyValueV3
	if err := inner.Lookup(&portKey, &portVal); err != nil || portVal.KeyPrefixlen != 56 || portVal.Flags&l7 != 0 {
		t.Fatalf("port-scoped /56 row=%+v err=%v, want unchanged", portVal, err)
	}
	requireAllowRow(t, ifindex, "198.51.100.43", 0)
}

// TestRestartWithSnapshotRewritesAdoptedPreviousL7Rows: a present snapshot
// that already persisted leftover learned /56 or /48 L7 rows must rewrite
// those AdoptedDynamic rows to /58 on load and converge. Port-scoped /56
// rows without L7_REQUIRED stay /56.
func TestRestartWithSnapshotRewritesAdoptedPreviousL7Rows(t *testing.T) {
	const ifindex = uint32(884)
	newPolicyManagerTest(t, ifindex)

	nowNs, err := currentNS()
	if err != nil {
		t.Fatalf("currentNS: %v", err)
	}
	expires := nowNs + 600*nsecPerSec
	l7 := uint8(netPolicyFlagL7Required)
	learned := allowMirrorEntry{
		IP: "198.51.100.50", Prefixlen: 56, Port: 443, Proto: ipprotoTCP,
		Flags: l7, Scheme: L7SchemeHTTPS, ExpiresAtNs: expires,
	}
	legacy := allowMirrorEntry{
		IP: "198.51.100.51", Prefixlen: 48, Port: 80,
		Flags: l7, Scheme: L7SchemeHTTP, ExpiresAtNs: expires,
	}
	port := allowMirrorEntry{
		IP: "198.51.100.52", Prefixlen: 56, Port: 993, Proto: ipprotoTCP,
		ExpiresAtNs: expires,
	}
	plain := allowMirrorEntry{
		IP: "198.51.100.53", Prefixlen: 32, ExpiresAtNs: expires,
	}
	inner := mustInner(t, MapNameAllowOutV3, ifindex)
	for _, row := range []allowMirrorEntry{learned, legacy, port, plain} {
		key, val, err := row.row()
		if err != nil {
			t.Fatal(err)
		}
		if err := inner.Put(&key, &val); err != nil {
			t.Fatalf("seed %+v: %v", row, err)
		}
	}

	snap := &PolicySnapshot{
		SchemaVersion:  policySnapshotSchemaV1,
		Ifindex:        ifindex,
		Generation:     1,
		DomainRules:    []DomainRule{{Domain: "a.example", Flags: l7}},
		DynamicLearned: map[string]*DNSEntry{},
		AdoptedDynamic: []allowMirrorEntry{learned, legacy, port, plain},
	}
	data, err := marshalSnapshot(snap)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	if err := os.WriteFile(policySnapshotPath(ifindex), data, 0o600); err != nil {
		t.Fatalf("write snapshot: %v", err)
	}
	restartProcess(t)

	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	mgr.mu.Lock()
	adopted := append([]allowMirrorEntry(nil), mgr.snap.AdoptedDynamic...)
	mgr.mu.Unlock()

	wantAdopted := map[allowMirrorEntry]struct{}{
		{IP: "198.51.100.50", Prefixlen: 58, Port: 443, Proto: ipprotoTCP, Flags: l7, Scheme: L7SchemeHTTPS, ExpiresAtNs: expires}: {},
		{IP: "198.51.100.51", Prefixlen: 58, Port: 80, Proto: ipprotoTCP, Flags: l7, Scheme: L7SchemeHTTP, ExpiresAtNs: expires}:   {},
		port:  {},
		plain: {},
	}
	if len(adopted) != len(wantAdopted) {
		t.Fatalf("AdoptedDynamic=%+v, want %d rewritten leftovers", adopted, len(wantAdopted))
	}
	for _, row := range adopted {
		if _, ok := wantAdopted[row]; !ok {
			t.Fatalf("unexpected adopted row %+v", row)
		}
	}

	got := requireAllowRow(t, ifindex, "198.51.100.50", 443)
	if got.KeyPrefixlen != 58 || got.Flags != l7 || got.Scheme != L7SchemeHTTPS || got.ExpiresAtNS != expires {
		t.Fatalf("rewritten learned row=%+v", got)
	}
	got = requireAllowRow(t, ifindex, "198.51.100.51", 80)
	if got.KeyPrefixlen != 58 || got.Flags != l7 || got.Scheme != L7SchemeHTTP || got.ExpiresAtNS != expires {
		t.Fatalf("rewritten legacy row=%+v", got)
	}

	inner = mustInner(t, MapNameAllowOutV3, ifindex)
	prevKey := lpmKeyV3{Prefixlen: 56, IP: ipToUint32(net.IPv4(198, 51, 100, 50)), Port: htonsPort(443), Proto: ipprotoTCP}
	var prevVal netPolicyValueV3
	if err := inner.Lookup(&prevKey, &prevVal); err == nil && prevVal.KeyPrefixlen == 56 {
		t.Fatal("learned /56 L7 row survived snapshot-present converge")
	}
	legacyKey := lpmKeyV3{Prefixlen: 48, IP: ipToUint32(net.IPv4(198, 51, 100, 51)), Port: htonsPort(80)}
	if err := inner.Lookup(&legacyKey, &prevVal); err == nil && prevVal.KeyPrefixlen == 48 {
		t.Fatal("learned /48 L7 row survived snapshot-present converge")
	}

	portKey := lpmKeyV3{Prefixlen: 56, IP: ipToUint32(net.IPv4(198, 51, 100, 52)), Port: htonsPort(993), Proto: ipprotoTCP}
	var portVal netPolicyValueV3
	if err := inner.Lookup(&portKey, &portVal); err != nil || portVal.KeyPrefixlen != 56 || portVal.Flags&l7 != 0 {
		t.Fatalf("port-scoped /56 row=%+v err=%v, want unchanged", portVal, err)
	}
	requireAllowRow(t, ifindex, "198.51.100.53", 0)

	persisted, err := os.ReadFile(policySnapshotPath(ifindex))
	if err != nil {
		t.Fatalf("read persisted snapshot: %v", err)
	}
	loaded, err := unmarshalSnapshot(persisted)
	if err != nil {
		t.Fatalf("decode persisted snapshot: %v", err)
	}
	if len(loaded.AdoptedDynamic) != len(wantAdopted) {
		t.Fatalf("persisted AdoptedDynamic=%+v, want rewritten leftovers", loaded.AdoptedDynamic)
	}
	for _, row := range loaded.AdoptedDynamic {
		if _, ok := wantAdopted[row]; !ok {
			t.Fatalf("persisted unexpected adopted row %+v", row)
		}
	}
}

func mustAllowMirror(t *testing.T, ifindex uint32) []allowMirrorEntry {
	t.Helper()
	rows, err := dumpAllowOutMirror(ifindex)
	if err != nil {
		t.Fatalf("dump %s: %v", MapNameAllowOutV3, err)
	}
	return rows
}

func allowMirrorHas(rows []allowMirrorEntry, want allowMirrorEntry) bool {
	for _, row := range rows {
		if row == want {
			return true
		}
	}
	return false
}

// TestRestartRepairsStaticDrift (T26): the snapshot's static plan is what the
// control plane last installed, and nothing re-pushes it after a restart —
// recovery is the only thing that can repair the maps. So a static row the
// plan does not name must go, and one it names that the map has lost must
// come back.
func TestRestartRepairsStaticDrift(t *testing.T) {
	const ifindex = uint32(718)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"198.51.100.7", "qq.com"}, nil, nil))
	learn(t, ifindex, "qq.com", "1.2.3.4")
	restartProcess(t)

	// Drift in both directions: a row nothing installed, and a planned row
	// that vanished from the map.
	inner := mustInner(t, MapNameAllowOutV3, ifindex)
	foreign := allowKey(t, "203.0.113.9", 0)
	if err := inner.Update(&foreign, &netPolicyValueV3{KeyPrefixlen: 32}, ebpf.UpdateAny); err != nil {
		t.Fatalf("seed foreign static row: %v", err)
	}
	planned := allowKey(t, "198.51.100.7", 0)
	if err := inner.Delete(&planned); err != nil {
		t.Fatalf("drop planned static row: %v", err)
	}

	// Touching the manager triggers load + reconcile, which converges both.
	if _, err := GetNetPolicyManager(ifindex); err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	requireNoAllowRow(t, ifindex, "203.0.113.9", 0)
	requireAllowRow(t, ifindex, "198.51.100.7", 0)
	requireAllowRow(t, ifindex, "1.2.3.4", 0)
}

// TestRestartKeepsDenyAndDomainRows: deny_out and dns_allow_v2 are entirely
// static, so recovery must reproduce them exactly from the persisted plan. A
// converge from an empty desired set would drop both the sandbox's explicit
// deny rules and the domain rules needed for DNS learning.
func TestRestartKeepsDenyAndDomainRows(t *testing.T) {
	const ifindex = uint32(719)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions(
		[]string{"qq.com"}, nil, []string{"198.51.100.0/24"}))
	learn(t, ifindex, "qq.com", "1.2.3.4")

	denyBefore := mustDenyCIDRs(t, ifindex)
	dnsBefore := mustDNSDomains(t, ifindex)

	restartProcess(t)

	// The sequence a DNS event takes after a restart: load, reconcile against
	// the live maps, then this learn's apply.
	learn(t, ifindex, "qq.com", "1.2.3.5")

	if got := mustDenyCIDRs(t, ifindex); !reflect.DeepEqual(got, denyBefore) {
		t.Errorf("deny_out changed across a restart+learn:\n got %v\nwant %v", got, denyBefore)
	}
	if got := mustDNSDomains(t, ifindex); !reflect.DeepEqual(got, dnsBefore) {
		t.Errorf("dns_allow_v2 changed across a restart+learn:\n got %v\nwant %v", got, dnsBefore)
	}
	// The learn itself still landed.
	requireAllowRow(t, ifindex, "1.2.3.5", 0)
}

// mustDenyCIDRs returns the sorted CIDRs installed in deny_out[ifindex].
func mustDenyCIDRs(t *testing.T, ifindex uint32) []string {
	t.Helper()
	rows, err := dumpDenyOutMirror(ifindex)
	if err != nil {
		t.Fatalf("dump %s: %v", MapNameDenyOut, err)
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.CIDR)
	}
	sort.Strings(out)
	return out
}

// mustDNSDomains returns the sorted domain patterns installed in
// dns_allow_v2[ifindex].
func mustDNSDomains(t *testing.T, ifindex uint32) []string {
	t.Helper()
	rows, err := dumpDNSAllowMirror(ifindex)
	if err != nil {
		t.Fatalf("dump %s: %v", MapNameDNSAllowV2, err)
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Domain)
	}
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------------------
// T05 — concurrency
// ---------------------------------------------------------------------------

// TestConcurrentLearnAndUpdateNeverResurrectsRevokedIP: learning and updating
// share the per-ifindex lock, so a response in flight when the rule is revoked
// either lands before the update (and is diffed away) or after it (and fails to
// match). Both orders must converge to "not allowed".
func TestConcurrentLearnAndUpdateNeverResurrectsRevokedIP(t *testing.T) {
	const ifindex = uint32(719)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"qq.com"}, nil, nil))
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		answers := []DNSAnswer{{IP: net.ParseIP("1.2.3.4"), TTLSeconds: 600}}
		for {
			select {
			case <-stop:
				return
			default:
				_ = mgr.LearnDNS("qq.com", answers)
			}
		}
	}()

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{}, nil, nil))
	close(stop)
	wg.Wait()

	// The revoking update is the last control-plane word; any learn that raced
	// it saw the new (empty) index and did not write.
	requireNoAllowRow(t, ifindex, "1.2.3.4", 0)
}

// ---------------------------------------------------------------------------
// T23 — a torn-down TAP must not be resurrected
// ---------------------------------------------------------------------------

// TestLearnAfterCleanupIsNoOp: a DNS event can arrive after teardown. It must
// not recreate the snapshot or write rows.
func TestLearnAfterCleanupIsNoOp(t *testing.T) {
	const ifindex = uint32(720)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"qq.com"}, nil, nil))
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}

	if err := CleanupTAPDevicePolicy(ifindex); err != nil {
		t.Fatalf("CleanupTAPDevicePolicy: %v", err)
	}

	// The poller may still hold the old manager reference.
	if err := mgr.LearnDNS("qq.com", []DNSAnswer{
		{IP: net.ParseIP("1.2.3.4"), TTLSeconds: 600},
	}); err != nil {
		t.Fatalf("late LearnDNS should be a benign no-op, got %v", err)
	}
	requireNoAllowRow(t, ifindex, "1.2.3.4", 0)

	if _, err := os.Stat(filepath.Join(currentPolicySnapshotDir(), "720.json")); !os.IsNotExist(err) {
		t.Fatal("snapshot must be removed on cleanup")
	}
}

// TestIfindexReuseStartsClean (T11): a recycled ifindex must not inherit the
// previous sandbox's learned addresses.
func TestIfindexReuseStartsClean(t *testing.T) {
	const ifindex = uint32(721)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"qq.com"}, nil, nil))
	learn(t, ifindex, "qq.com", "1.2.3.4")
	requireAllowRow(t, ifindex, "1.2.3.4", 0)

	if err := CleanupTAPDevicePolicy(ifindex); err != nil {
		t.Fatalf("CleanupTAPDevicePolicy: %v", err)
	}

	// A new sandbox lands on the same ifindex.
	if err := applyNetPolicy(ifindex, mvmOptions([]string{"other.com"}, nil, nil)); err != nil {
		t.Fatalf("applyNetPolicy: %v", err)
	}
	requireNoAllowRow(t, ifindex, "1.2.3.4", 0)

	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	mgr.mu.Lock()
	_, stale := mgr.snap.DynamicLearned["qq.com"]
	mgr.mu.Unlock()
	if stale {
		t.Fatal("recycled ifindex inherited the previous sandbox's learned QName")
	}
}

// ---------------------------------------------------------------------------
// T25 — the three control-plane paths must agree
// ---------------------------------------------------------------------------

// TestApplyPathsAgree: create, recovery-replace and update are one operation
// now, so the same options must produce byte-identical map contents whichever
// entry point installs them.
func TestApplyPathsAgree(t *testing.T) {
	opts := mvmOptions(
		[]string{"198.51.100.7", "qq.com"},
		[]L7Target{{Host: "203.0.113.5", Port: 8443, Scheme: L7SchemeHTTPS}},
		[]string{"203.0.113.0/24"},
	)

	paths := map[string]func(uint32) error{
		"applyNetPolicy":        func(i uint32) error { return applyNetPolicy(i, opts) },
		"replaceNetPolicy":      func(i uint32) error { return replaceNetPolicy(i, opts) },
		"UpdateTAPDevicePolicy": func(i uint32) error { return UpdateTAPDevicePolicy(i, opts) },
	}

	var reference []allowMirrorEntry
	var refName string
	for name, apply := range paths {
		ifindex := uint32(730)
		t.Run(name, func(t *testing.T) {
			newPolicyManagerTest(t, ifindex)
			if err := apply(ifindex); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			got, err := dumpAllowOutMirror(ifindex)
			if err != nil {
				t.Fatalf("dump mirror: %v", err)
			}
			if reference == nil {
				reference, refName = got, name
				return
			}
			if len(got) != len(reference) {
				t.Fatalf("%s installed %d rows, %s installed %d", name, len(got), refName, len(reference))
			}
			for i := range got {
				if got[i] != reference[i] {
					t.Fatalf("%s row %d = %+v, %s has %+v", name, i, got[i], refName, reference[i])
				}
			}
		})
	}
}

// TestReapplyIsIdempotent: applying the same plan twice must produce an empty
// second diff. This is what makes retry-on-failure safe, and it also proves the
// desired state has no nondeterministic ordering.
func TestReapplyIsIdempotent(t *testing.T) {
	const ifindex = uint32(731)
	newPolicyManagerTest(t, ifindex)

	opts := mvmOptions([]string{"198.51.100.7", "qq.com"},
		[]L7Target{{Host: "qq.com", Port: 8443, Scheme: L7SchemeHTTPS}}, nil)
	mustUpdatePolicy(t, ifindex, opts)
	learn(t, ifindex, "qq.com", "1.2.3.4")

	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	mgr.mu.Lock()
	before := append([]allowMirrorEntry(nil), mgr.snap.AllowMirror...)
	mgr.mu.Unlock()

	mustUpdatePolicy(t, ifindex, opts)

	mgr.mu.Lock()
	after := append([]allowMirrorEntry(nil), mgr.snap.AllowMirror...)
	mgr.mu.Unlock()

	if len(before) != len(after) {
		t.Fatalf("mirror size changed on reapply: %d -> %d", len(before), len(after))
	}
	for i := range before {
		if before[i] != after[i] {
			t.Fatalf("mirror row %d changed on reapply: %+v -> %+v", i, before[i], after[i])
		}
	}
	if diff := diffAllowOut(before, after); !diff.empty() {
		t.Fatalf("reapply produced a non-empty diff: %+v", diff)
	}
}

// ---------------------------------------------------------------------------
// T16 — deterministic conflict resolution
// ---------------------------------------------------------------------------

// TestSharedKeySchemeConflictIsDeterministic: two domains can claim the same
// (ip, port) with different schemes, which buildL7Plan cannot catch because it
// only checks within one host. allow_out_v3 has a single slot, so one loses —
// but the outcome must not depend on Go's map iteration order, or every apply
// would rewrite the row.
func TestSharedKeySchemeConflictIsDeterministic(t *testing.T) {
	rs := buildDomainRuleSetFromPersisted([]DomainRule{
		{
			Domain: "a.example.com", Flags: uint8(netPolicyFlagL7Required),
			Ports: []L7Port{{Port: 8080, Scheme: L7SchemeHTTP}},
		},
		{
			Domain: "b.example.com", Flags: uint8(netPolicyFlagL7Required),
			Ports: []L7Port{{Port: 8080, Scheme: L7SchemeHTTPS}},
		},
	})
	snap := newEmptySnapshot(1)
	snap.DynamicLearned = map[string]*DNSEntry{
		"a.example.com": {IPs: map[string]DNSIPTTL{"1.2.3.4": {ExpiresAtNs: 1 << 40}}},
		"b.example.com": {IPs: map[string]DNSIPTTL{"1.2.3.4": {ExpiresAtNs: 1 << 40}}},
	}

	// Repeat: map iteration order is randomised per range, so a dependency on
	// it shows up across runs.
	var first []allowMirrorEntry
	for i := 0; i < 32; i++ {
		got := computeEffective(snap, rs, 0).allowOut
		if first == nil {
			first = got
			continue
		}
		if len(got) != len(first) {
			t.Fatalf("row count varies across runs: %d vs %d", len(got), len(first))
		}
		for j := range got {
			if got[j] != first[j] {
				t.Fatalf("run %d row %d = %+v, first run had %+v", i, j, got[j], first[j])
			}
		}
	}

	var row *allowMirrorEntry
	for i := range first {
		if first[i].Port == 8080 {
			row = &first[i]
		}
	}
	if row == nil {
		t.Fatal("no /48 row for port 8080")
	}
	// "a.example.com" sorts first, so its scheme wins.
	if row.Scheme != L7SchemeHTTP {
		t.Fatalf("scheme = %d, want HTTP (lexicographically first QName)", row.Scheme)
	}
}

// ---------------------------------------------------------------------------
// T18 — persistence
// ---------------------------------------------------------------------------

func TestSnapshotRoundTrip(t *testing.T) {
	const ifindex = uint32(740)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"198.51.100.7", "qq.com"},
		[]L7Target{{Host: "qq.com", Port: 8443, Scheme: L7SchemeHTTPS}}, []string{"203.0.113.0/24"}))
	learn(t, ifindex, "qq.com", "1.2.3.4")

	path := filepath.Join(currentPolicySnapshotDir(), "740.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat snapshot: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("snapshot mode = %o, want 0600", perm)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	snap, err := unmarshalSnapshot(data)
	if err != nil {
		t.Fatalf("unmarshalSnapshot: %v", err)
	}
	if snap.SchemaVersion != policySnapshotSchemaV1 || snap.Ifindex != ifindex {
		t.Fatalf("snapshot header = %+v", snap)
	}
	entry := snap.DynamicLearned["qq.com"]
	if entry == nil || len(entry.IPs) != 1 {
		t.Fatalf("learned state not persisted: %+v", snap.DynamicLearned)
	}
	if _, ok := entry.IPs["1.2.3.4"]; !ok {
		t.Fatalf("learned IP not persisted: %+v", entry.IPs)
	}
	if len(snap.DomainRules) == 0 || len(snap.AllowOut) == 0 || len(snap.DenyOut) == 0 {
		t.Fatalf("static plan not persisted: %+v", snap)
	}
}

// TestSnapshotPreservesUnknownFields: a newer binary may write fields this one
// does not know. Round-tripping through here must not drop them, or a rollback
// followed by a roll-forward would lose them permanently.
func TestSnapshotPreservesUnknownFields(t *testing.T) {
	raw := []byte(`{
		"schema_version": 1,
		"ifindex": 750,
		"future_field": {"nested": [1, 2, 3]}
	}`)
	snap, err := unmarshalSnapshot(raw)
	if err != nil {
		t.Fatalf("unmarshalSnapshot: %v", err)
	}
	if _, ok := snap.Extra["future_field"]; !ok {
		t.Fatalf("unknown field dropped: %+v", snap.Extra)
	}

	out, err := marshalSnapshot(snap)
	if err != nil {
		t.Fatalf("marshalSnapshot: %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("decode re-marshalled snapshot: %v", err)
	}
	if _, ok := decoded["future_field"]; !ok {
		t.Fatalf("unknown field not re-emitted: %s", out)
	}
}

func TestLoadRejectsUnknownSchema(t *testing.T) {
	dir := t.TempDir()
	SetPolicySnapshotDir(dir)
	path := filepath.Join(dir, "760.json")
	if err := os.WriteFile(path, []byte(`{"schema_version": 999, "ifindex": 760}`), 0o600); err != nil {
		t.Fatalf("write snapshot: %v", err)
	}
	m := &NetPolicyManager{ifindex: 760, path: path}
	if err := m.load(); err == nil {
		t.Fatal("an unknown schema version must be rejected so the caller starts clean")
	}
}

// ---------------------------------------------------------------------------
// T14 — derived rows must match the retired BPF learner
// ---------------------------------------------------------------------------

// TestLearnedAllowOutRowsMatchRetiredDatapath is the golden-vector test for the
// port: these are the exact rows dns_learn_response_ip used to write.
func TestLearnedAllowOutRowsMatchRetiredDatapath(t *testing.T) {
	const ip = "1.2.3.4"
	const expires = uint64(12345)
	addr := ipToUint32(net.ParseIP(ip).To4())

	cases := []struct {
		name string
		rule domainRule
		want []allowOutRow
	}{
		{
			name: "plain domain learns one any-port row",
			rule: domainRule{},
			want: []allowOutRow{{
				key: lpmKeyV3{Prefixlen: 32, IP: addr},
				val: netPolicyValueV3{ExpiresAtNS: expires, KeyPrefixlen: 32},
			}},
		},
		{
			name: "L7 explicit port",
			rule: domainRule{
				flags: uint8(netPolicyFlagL7Required),
				ports: []l7PortEntry{{Port: htonsPort(8080), Scheme: L7SchemeHTTP}},
			},
			want: []allowOutRow{{
				key: lpmKeyV3{Prefixlen: 58, IP: addr, Port: htonsPort(8080), Proto: ipprotoTCP},
				val: netPolicyValueV3{
					ExpiresAtNS: expires, Flags: uint8(netPolicyFlagL7Required),
					Scheme: L7SchemeHTTP, KeyPrefixlen: 58,
				},
			}},
		},
		{
			name: "L7 with no explicit ports falls back to 80/443",
			rule: domainRule{flags: uint8(netPolicyFlagL7Required)},
			want: []allowOutRow{
				{
					key: lpmKeyV3{Prefixlen: 58, IP: addr, Port: htonsPort(80), Proto: ipprotoTCP},
					val: netPolicyValueV3{
						ExpiresAtNS: expires, Flags: uint8(netPolicyFlagL7Required),
						Scheme: L7SchemeHTTP, KeyPrefixlen: 58,
					},
				},
				{
					key: lpmKeyV3{Prefixlen: 58, IP: addr, Port: htonsPort(443), Proto: ipprotoTCP},
					val: netPolicyValueV3{
						ExpiresAtNS: expires, Flags: uint8(netPolicyFlagL7Required),
						Scheme: L7SchemeHTTPS, KeyPrefixlen: 58,
					},
				},
			},
		},
		{
			name: "L7 plus plain cover also learns the any-port row with markers stripped",
			rule: domainRule{
				flags: uint8(netPolicyFlagL7Required | netPolicyFlagL3Allowed),
				ports: []l7PortEntry{{Port: htonsPort(8080), Scheme: L7SchemeHTTP}},
			},
			want: []allowOutRow{
				{
					key: lpmKeyV3{Prefixlen: 58, IP: addr, Port: htonsPort(8080), Proto: ipprotoTCP},
					val: netPolicyValueV3{
						ExpiresAtNS: expires,
						Flags:       uint8(netPolicyFlagL7Required | netPolicyFlagL3Allowed),
						Scheme:      L7SchemeHTTP, KeyPrefixlen: 58,
					},
				},
				{
					key: lpmKeyV3{Prefixlen: 32, IP: addr},
					val: netPolicyValueV3{ExpiresAtNS: expires, KeyPrefixlen: 32},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := learnedAllowOutRows(ip, &tc.rule, expires)
			if len(got) != len(tc.want) {
				t.Fatalf("rows = %d, want %d: %+v", len(got), len(tc.want), got)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("row %d = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestAdoptLiveRoundTripsMirrors: rebuilding inputs from a live mirror must
// reproduce the same allow, deny and dns rows, and an expired adopted row
// must leave the desired set.
func TestAdoptLiveRoundTripsMirrors(t *testing.T) {
	const now = uint64(1_000_000)
	const expires = now + 5_000_000_000

	plain := expandAllowOutEntry(allowOutPolicyEntry{
		key: lpmKey{Prefixlen: 24, IP: ipToUint32(net.ParseIP("198.51.100.0").To4())},
	})
	l7 := expandAllowOutEntry(allowOutPolicyEntry{
		key:   lpmKey{Prefixlen: 32, IP: ipToUint32(net.ParseIP("203.0.113.9").To4())},
		flags: uint8(netPolicyFlagL7Required | netPolicyFlagL3Allowed),
		ports: []l7PortEntry{{Port: htonsPort(8080), Scheme: L7SchemeHTTP}},
	})
	learned := learnedAllowOutRows("192.0.2.10", &domainRule{
		flags: uint8(netPolicyFlagL7Required),
		ports: []l7PortEntry{{Port: htonsPort(443), Scheme: L7SchemeHTTPS}},
	}, expires)

	var allow []allowMirrorEntry
	for _, row := range append(append(plain, l7...), learned...) {
		allow = append(allow, allowMirrorEntryFromRow(row.key, row.val))
	}
	rules, adopted := adoptAllowInputs(allow)
	if len(adopted) != len(learned) {
		t.Fatalf("adopted rows = %d, want %d", len(adopted), len(learned))
	}

	prevLearned := allowMirrorEntry{
		IP: "192.0.2.11", Prefixlen: 56, Port: 443, Proto: ipprotoTCP,
		Flags: uint8(netPolicyFlagL7Required), Scheme: L7SchemeHTTPS, ExpiresAtNs: expires,
	}
	_, rewritten := adoptAllowInputs([]allowMirrorEntry{prevLearned})
	if len(rewritten) != 1 || rewritten[0].Prefixlen != 58 || rewritten[0].Proto != ipprotoTCP ||
		rewritten[0].ExpiresAtNs != expires || rewritten[0].Flags != prevLearned.Flags {
		t.Fatalf("adopted leftover /56 = %+v, want the same row at /58", rewritten)
	}

	qqKey, qqVal, err := dnsAllowRuleForDomain("qq.com", uint8(netPolicyFlagL7Required), []L7Port{
		{Port: 8080, Scheme: L7SchemeHTTP},
	})
	if err != nil {
		t.Fatalf("dnsAllowRuleForDomain: %v", err)
	}
	starKey, starVal, err := dnsAllowRuleForDomain("*", uint8(netPolicyFlagL7Required), nil)
	if err != nil {
		t.Fatalf("catch-all rule: %v", err)
	}
	dnsMirror := []dnsMirrorEntry{
		{
			Key:    dnsAllowKeyBytes(qqKey),
			Domain: "qq.com",
			Flags:  qqVal.Flags,
			Ports:  []L7Port{{Port: 8080, Scheme: L7SchemeHTTP}},
		},
		{
			Key:    dnsAllowKeyBytes(starKey),
			Domain: "*",
			Flags:  starVal.Flags,
		},
	}
	denyMirror := []denyMirrorEntry{{CIDR: "10.0.0.0/8"}, {CIDR: "203.0.113.0/24"}}

	snap := &PolicySnapshot{
		AllowOut:       rules,
		DenyOut:        denyOutFromMirror(denyMirror),
		DomainRules:    domainRulesFromDNSMirror(dnsMirror),
		DynamicLearned: map[string]*DNSEntry{},
		AdoptedDynamic: adopted,
	}
	rs := buildDomainRuleSetFromPersisted(snap.DomainRules)
	qq := rs.lookup("qq.com")
	other := rs.lookup("other.example")
	if qq == nil || qq.kind != domainRuleExact || other == nil || other.kind != domainRuleCatchAll {
		t.Fatal("rebuilt domain index does not match the live dns rules")
	}
	desired := computeEffective(snap, rs, now)
	if diff := diffAllowOut(allow, desired.allowOut); !diff.empty() {
		t.Fatalf("allow diff after adopt: %+v", diff)
	}
	if diff := diffDenyOut(denyMirror, desired.denyOut); !diff.empty() {
		t.Fatalf("deny diff after adopt: %+v", diff)
	}
	if diff := diffDNSAllow(dnsMirror, desired.dnsAllow); !diff.empty() {
		t.Fatalf("dns diff after adopt: %+v", diff)
	}

	for i := range snap.AdoptedDynamic {
		snap.AdoptedDynamic[i].ExpiresAtNs = now
	}
	dropExpiredAdopted(snap, now)
	if len(snap.AdoptedDynamic) != 0 {
		t.Fatalf("expired adopted rows kept: %+v", snap.AdoptedDynamic)
	}
	desired = computeEffective(snap, rs, now)
	if diff := diffAllowOut(allow, desired.allowOut); diff.empty() {
		t.Fatal("expired adopted row still in the desired allow set")
	}
}

func TestClampAdoptedExpiryCapsLongTTL(t *testing.T) {
	const now = uint64(1_000_000_000_000)
	ceiling := now + uint64(dnsMaxTTL)*nsecPerSec
	rows := []allowMirrorEntry{
		{IP: "1.2.3.4", Prefixlen: 32, ExpiresAtNs: ceiling + nsecPerSec},
		{IP: "5.6.7.8", Prefixlen: 32, ExpiresAtNs: now + 600*nsecPerSec},
		{IP: "9.9.9.9", Prefixlen: 32, ExpiresAtNs: 0},
	}
	clampAdoptedExpiry(rows, now)
	if rows[0].ExpiresAtNs != ceiling {
		t.Fatalf("long TTL = %d, want ceiling %d", rows[0].ExpiresAtNs, ceiling)
	}
	if rows[1].ExpiresAtNs != now+600*nsecPerSec {
		t.Fatalf("short TTL changed: %d", rows[1].ExpiresAtNs)
	}
	if rows[2].ExpiresAtNs != 0 {
		t.Fatalf("static zero expiry changed: %d", rows[2].ExpiresAtNs)
	}
}

func TestLearnedAllowOutRowsRejectsBadIP(t *testing.T) {
	if rows := learnedAllowOutRows("not-an-ip", &domainRule{}, 1); rows != nil {
		t.Fatalf("expected no rows for a malformed address, got %+v", rows)
	}
}

// ---------------------------------------------------------------------------
// T29 — diff ordering and determinism
// ---------------------------------------------------------------------------

// TestDiffAllowOutOrdersMoreSpecificFirst: within a phase the operations are
// sorted by prefix length descending, so the more specific rows land first and
// the sequence is reproducible.
func TestDiffAllowOutOrdersMoreSpecificFirst(t *testing.T) {
	next := []allowMirrorEntry{
		{IP: "1.2.3.4", Prefixlen: 32},
		{IP: "1.2.3.4", Prefixlen: 58, Port: 443, Proto: ipprotoTCP, Flags: uint8(netPolicyFlagL7Required), Scheme: L7SchemeHTTPS},
		{IP: "1.2.3.4", Prefixlen: 58, Port: 80, Proto: ipprotoTCP, Flags: uint8(netPolicyFlagL7Required), Scheme: L7SchemeHTTP},
	}
	diff := diffAllowOut(nil, next)
	if len(diff.upsert) != 3 {
		t.Fatalf("upserts = %d, want 3", len(diff.upsert))
	}
	if diff.upsert[0].key.Prefixlen != 58 || diff.upsert[1].key.Prefixlen != 58 {
		t.Fatalf("expected the /58 rows first: %+v", diff.upsert)
	}
	if diff.upsert[2].key.Prefixlen != 32 {
		t.Fatalf("expected the /32 row last: %+v", diff.upsert)
	}
	// Ports ascending within the same prefix length keeps it fully ordered.
	if ntohsPort(diff.upsert[0].key.Port) != 80 || ntohsPort(diff.upsert[1].key.Port) != 443 {
		t.Fatalf("expected ports ascending: %+v", diff.upsert)
	}
}

func TestDiffAllowOutDetectsValueChange(t *testing.T) {
	prev := []allowMirrorEntry{{IP: "1.2.3.4", Prefixlen: 32, ExpiresAtNs: 100}}
	same := diffAllowOut(prev, prev)
	if !same.empty() {
		t.Fatalf("identical states must diff empty: %+v", same)
	}

	next := []allowMirrorEntry{{IP: "1.2.3.4", Prefixlen: 32, ExpiresAtNs: 200}}
	renewed := diffAllowOut(prev, next)
	if len(renewed.del) != 0 || len(renewed.upsert) != 1 {
		t.Fatalf("a renewed TTL must be one upsert and no delete: %+v", renewed)
	}
}

func TestDiffDenyOutConverges(t *testing.T) {
	prev := []denyMirrorEntry{{CIDR: "10.0.0.0/8"}, {CIDR: "192.168.0.0/16"}}
	next := []denyMirrorEntry{{CIDR: "10.0.0.0/8"}, {CIDR: "172.16.0.0/12"}}
	diff := diffDenyOut(prev, next)
	if len(diff.del) != 1 || len(diff.upsert) != 1 {
		t.Fatalf("diff = %+v, want one delete and one insert", diff)
	}
	if formatLPMKey(diff.del[0]) != "192.168.0.0/16" {
		t.Fatalf("deleted %s, want 192.168.0.0/16", formatLPMKey(diff.del[0]))
	}
	if formatLPMKey(diff.upsert[0]) != "172.16.0.0/12" {
		t.Fatalf("inserted %s, want 172.16.0.0/12", formatLPMKey(diff.upsert[0]))
	}
}

// ---------------------------------------------------------------------------
// Invariants preserved from before the port
// ---------------------------------------------------------------------------

// TestDefaultDenyRangesSurviveUpdate: the private and link-local ranges are an
// invariant, so an update that names no deny_out rules must still keep them.
func TestDefaultDenyRangesSurviveUpdate(t *testing.T) {
	const ifindex = uint32(770)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"qq.com"}, nil, nil))

	inner := mustInner(t, MapNameDenyOut, ifindex)
	for _, cidr := range alwaysDeniedSandboxCIDRs {
		key, err := parseCIDR(cidr)
		if err != nil {
			t.Fatalf("parseCIDR(%q): %v", cidr, err)
		}
		var value uint32
		if err := inner.Lookup(&key, &value); err != nil {
			t.Fatalf("invariant deny rule %s missing after update: %v", cidr, err)
		}
	}
}

// TestUpdateBumpsPolicyVersion / TestLearnDoesNotBumpPolicyVersion (T27) are
// the two halves of the rule that keeps DNS learning off the flow-recheck path.
func TestUpdateBumpsPolicyVersion(t *testing.T) {
	const ifindex = uint32(771)
	newPolicyManagerTest(t, ifindex)

	before := readPolicyVersion(t, ifindex)
	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"qq.com"}, nil, nil))
	if got := readPolicyVersion(t, ifindex); got != before+1 {
		t.Fatalf("policy_version = %d, want %d", got, before+1)
	}
}

// TestLearnDoesNotBumpPolicyVersion: a bump forces every established flow on
// the node to re-evaluate. At DNS rates that would be continuous, and learning
// a new address cannot change the verdict of any flow that already exists.
func TestLearnDoesNotBumpPolicyVersion(t *testing.T) {
	const ifindex = uint32(772)
	newPolicyManagerTest(t, ifindex)

	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"qq.com"}, nil, nil))
	before := readPolicyVersion(t, ifindex)

	learn(t, ifindex, "qq.com", "1.2.3.4")
	learn(t, ifindex, "qq.com", "5.6.7.8")

	now, err := currentNS()
	if err != nil {
		t.Fatalf("currentNS: %v", err)
	}
	ageAllManagers(now)

	if got := readPolicyVersion(t, ifindex); got != before {
		t.Fatalf("policy_version moved from %d to %d on the learning path", before, got)
	}
}

func readPolicyVersion(t *testing.T, ifindex uint32) uint32 {
	t.Helper()
	m, err := loadPinnedMap(MapNameIfindexToMVMMetadata)
	if err != nil {
		t.Fatalf("load metadata map: %v", err)
	}
	defer m.Close()
	var meta mvmMetadata
	if err := m.Lookup(&ifindex, &meta); err != nil {
		t.Fatalf("lookup metadata: %v", err)
	}
	return meta.PolicyVersion
}

// TestCatchAllIsWrittenAndLearned pins master's "*" rule onto the userspace
// writer. The plan carries the catch-all, but makeDNSAllowRule rejects "*",
// so both the dns_allow_v2 row and the learned allow_out_v3 rows have to come
// from the catch-all path or the rule is installed nowhere.
func TestCatchAllIsWrittenAndLearned(t *testing.T) {
	rules := []DomainRule{
		{
			Domain: "api.example.com",
			Flags:  uint8(netPolicyFlagL7Required),
			Ports:  []L7Port{{Port: 8080, Scheme: L7SchemeHTTP}},
		},
		{Domain: "*", Flags: uint8(netPolicyFlagL7Required)},
	}
	rs := buildDomainRuleSetFromPersisted(rules)
	snap := newEmptySnapshot(1)
	snap.DomainRules = rules
	snap.DynamicLearned = map[string]*DNSEntry{
		"api.example.com":   {IPs: map[string]DNSIPTTL{"1.2.3.4": {ExpiresAtNs: 1 << 40}}},
		"other.example.com": {IPs: map[string]DNSIPTTL{"5.6.7.8": {ExpiresAtNs: 1 << 40}}},
	}

	got := computeEffective(snap, rs, 0)

	var catchAll *dnsMirrorEntry
	for i := range got.dnsAllow {
		if got.dnsAllow[i].Domain == "*" {
			catchAll = &got.dnsAllow[i]
		}
	}
	if catchAll == nil {
		t.Fatalf("dns_allow rules=%+v, want a * entry", got.dnsAllow)
	}
	key := dnsAllowKeyFromBytes(catchAll.Key)
	if key.Prefixlen != 0 || catchAll.Flags != uint8(netPolicyFlagL7Required) || len(catchAll.Ports) != 0 {
		t.Fatalf("catch-all key prefixlen=%d flags=%#x ports=%+v, want prefixlen 0, L7, default ports",
			key.Prefixlen, catchAll.Flags, catchAll.Ports)
	}

	portsByIP := map[string][]uint16{}
	for _, row := range got.allowOut {
		portsByIP[row.IP] = append(portsByIP[row.IP], row.Port)
		if row.Prefixlen != 58 || row.Proto != ipprotoTCP || row.Flags&uint8(netPolicyFlagL3Allowed) != 0 {
			t.Fatalf("learned row %+v, want a /58 TCP L7 row without L3_ALLOWED", row)
		}
	}
	if !samePorts(portsByIP["1.2.3.4"], []uint16{8080}) {
		t.Fatalf("api.example.com ports=%v, want [8080] (exact rule wins)", portsByIP["1.2.3.4"])
	}
	if !samePorts(portsByIP["5.6.7.8"], []uint16{80, 443}) {
		t.Fatalf("other.example.com ports=%v, want default 80 and 443", portsByIP["5.6.7.8"])
	}

	// Dropping the catch-all revokes names that only it covered. The exact
	// rule's addresses stay.
	narrow := buildDomainRuleSetFromPersisted(rules[:1])
	rematchDynamic(snap, narrow, 0)
	if _, ok := snap.DynamicLearned["other.example.com"]; ok {
		t.Fatal("catch-all removal left other.example.com learned")
	}
	if _, ok := snap.DynamicLearned["api.example.com"]; !ok {
		t.Fatal("catch-all removal dropped the exact rule's addresses")
	}
}

func TestCatchAllPolicyInstallsTrieAndLearns(t *testing.T) {
	const ifindex = uint32(880)
	newPolicyManagerTest(t, ifindex)

	allowInternet := false
	opts := MVMOptions{
		AllowInternetAccess: &allowInternet,
		DNSCatchAll: &DNSCatchAll{Ports: []DNSCatchAllPort{
			{Port: 80, Scheme: L7SchemeHTTP},
			{Port: 443, Scheme: L7SchemeHTTPS},
		}},
		L7AllowOut: &[]L7Target{{
			Host: "httpbun.com", Port: 443, Scheme: L7SchemeHTTPS,
		}},
	}
	mustUpdatePolicy(t, ifindex, opts)

	question, _, err := makeDNSAllowRule("example.com", 0)
	if err != nil {
		t.Fatalf("question key: %v", err)
	}
	var matched dnsAllowValue
	if err := mustInner(t, MapNameDNSAllowV2, ifindex).Lookup(&question, &matched); err != nil {
		t.Fatalf("LPM lookup example.com = %v, want the prefixlen-0 catch-all", err)
	}
	if matched.NameLen != 1 || matched.Flags != uint8(netPolicyFlagL7Required) || matched.PortCount != 2 {
		t.Fatalf("matched value=%+v, want name_len 1, L7, two ports", matched)
	}

	specific, _, err := makeDNSAllowRule("httpbun.com", 0)
	if err != nil {
		t.Fatalf("specific key: %v", err)
	}
	var specificVal dnsAllowValue
	if err := mustInner(t, MapNameDNSAllowV2, ifindex).Lookup(&specific, &specificVal); err != nil {
		t.Fatalf("LPM lookup httpbun.com = %v, want the exact rule", err)
	}
	if specificVal.NameLen == 1 {
		t.Fatalf("httpbun.com matched the catch-all, want the longer exact rule")
	}

	learn(t, ifindex, "example.com", "9.9.9.9")
	learn(t, ifindex, "httpbun.com", "1.2.3.4")

	http, ok := allowRow(t, ifindex, "9.9.9.9", 80)
	if !ok || http.Scheme != L7SchemeHTTP || http.Flags&uint8(netPolicyFlagL7Required) == 0 {
		t.Fatalf("example.com:80 row=%+v present=%v, want L7 http", http, ok)
	}
	https, ok := allowRow(t, ifindex, "9.9.9.9", 443)
	if !ok || https.Scheme != L7SchemeHTTPS {
		t.Fatalf("example.com:443 row=%+v present=%v, want L7 https", https, ok)
	}
	if _, ok := allowRow(t, ifindex, "9.9.9.9", 22); ok {
		t.Fatal("catch-all learned port 22")
	}
	if _, ok := allowRow(t, ifindex, "9.9.9.9", 0); ok {
		t.Fatal("catch-all learned a /32 any-port row")
	}
	if _, ok := allowRow(t, ifindex, "1.2.3.4", 80); ok {
		t.Fatal("exact https rule also opened port 80")
	}
	bun, ok := allowRow(t, ifindex, "1.2.3.4", 443)
	if !ok || bun.Scheme != L7SchemeHTTPS {
		t.Fatalf("httpbun.com:443 row=%+v present=%v, want L7 https", bun, ok)
	}
}

func samePorts(got, want []uint16) bool {
	if len(got) != len(want) {
		return false
	}
	seen := map[uint16]int{}
	for _, p := range got {
		seen[p]++
	}
	for _, p := range want {
		seen[p]--
	}
	for _, n := range seen {
		if n != 0 {
			return false
		}
	}
	return true
}

// TestPartialApplyRollsBackToMirror: a failed diff must not leave rows that
// the mirror does not know about. The next policy is a different one, so a
// retry of the same diff would not catch the leak.
func TestPartialApplyRollsBackToMirror(t *testing.T) {
	const ifindex = uint32(881)
	newPolicyManagerTest(t, ifindex)
	mustUpdatePolicy(t, ifindex, mvmOptions([]string{"qq.com"}, nil, nil))
	learn(t, ifindex, "qq.com", "1.2.3.4")
	requireAllowRow(t, ifindex, "1.2.3.4", 0)

	inner := mustInner(t, MapNameAllowOutV3, ifindex)
	// One free slot: the first new address is inserted, the second fails.
	filler := lpmKeyV3{Prefixlen: 32, IP: 0x0a000001}
	val := netPolicyValueV3{KeyPrefixlen: 32}
	filled := 1 // 1.2.3.4 is already installed
	for filled < maxNetPolicyEntries-1 {
		filler.IP++
		if err := inner.Update(&filler, &val, ebpf.UpdateAny); err != nil {
			t.Fatalf("fill allow_out_v3 at %d: %v", filled, err)
		}
		filled++
	}

	err := func() error {
		mgr, gerr := GetNetPolicyManager(ifindex)
		if gerr != nil {
			t.Fatalf("GetNetPolicyManager: %v", gerr)
		}
		return mgr.LearnDNS("qq.com", []DNSAnswer{
			{IP: net.ParseIP("5.6.7.8"), TTLSeconds: 600},
			{IP: net.ParseIP("9.9.9.9"), TTLSeconds: 600},
		})
	}()
	if err == nil {
		t.Fatal("LearnDNS succeeded, want a partial map update failure")
	}

	requireAllowRow(t, ifindex, "1.2.3.4", 0)
	if _, ok := allowRow(t, ifindex, "5.6.7.8", 0); ok {
		t.Fatal("partial insert 5.6.7.8 survived the rollback")
	}
	if _, ok := allowRow(t, ifindex, "9.9.9.9", 0); ok {
		t.Fatal("partial insert 9.9.9.9 survived the rollback")
	}
	if _, ok := allowRow(t, ifindex, "10.0.0.2", 0); ok {
		t.Fatal("filler row survived the rollback")
	}
	var deny uint32
	denyKey, err := parseCIDR("10.0.0.0/8")
	if err != nil {
		t.Fatalf("parseCIDR: %v", err)
	}
	if err := mustInner(t, MapNameDenyOut, ifindex).Lookup(&denyKey, &deny); err != nil {
		t.Fatalf("deny mirror was not restored: %v", err)
	}
	dnsKey, _, err := makeDNSAllowRule("qq.com", 0)
	if err != nil {
		t.Fatalf("makeDNSAllowRule: %v", err)
	}
	var dnsVal dnsAllowValue
	if err := mustInner(t, MapNameDNSAllowV2, ifindex).Lookup(&dnsKey, &dnsVal); err != nil {
		t.Fatalf("dns mirror was not restored: %v", err)
	}

	// A different policy must not keep the address the failed learn inserted,
	// and must drop the address the previous mirror still held.
	denyAll := false
	mustUpdatePolicy(t, ifindex, MVMOptions{AllowInternetAccess: &denyAll})
	if _, ok := allowRow(t, ifindex, "1.2.3.4", 0); ok {
		t.Fatal("previous mirror row remained after a different policy")
	}
	if _, ok := allowRow(t, ifindex, "5.6.7.8", 0); ok {
		t.Fatal("rolled-back address reappeared")
	}
}

// TestAllowMirrorProtoRoundTrip ensures Proto is part of a mirror row's
// identity: two /56 rows differing only in protocol stay distinct through
// row()/allowMirrorEntryFromRow and the allow diff.
func TestAllowMirrorProtoRoundTrip(t *testing.T) {
	addr := ipToUint32(net.IPv4(192, 0, 2, 60))
	tcpKey := lpmKeyV3{Prefixlen: 56, IP: addr, Port: htonsPort(53), Proto: ipprotoTCP}
	udpKey := lpmKeyV3{Prefixlen: 56, IP: addr, Port: htonsPort(53), Proto: ipprotoUDP}
	val := netPolicyValueV3{KeyPrefixlen: 56}

	tcp := allowMirrorEntryFromRow(tcpKey, val)
	udp := allowMirrorEntryFromRow(udpKey, val)
	if tcp.Proto != ipprotoTCP || udp.Proto != ipprotoUDP {
		t.Fatalf("proto not mirrored: tcp=%+v udp=%+v", tcp, udp)
	}
	for _, e := range []allowMirrorEntry{tcp, udp} {
		key, gotVal, err := e.row()
		if err != nil {
			t.Fatalf("row(): %v", err)
		}
		if key.Proto != e.Proto || key.Prefixlen != 56 || gotVal.KeyPrefixlen != 56 {
			t.Fatalf("row() lost identity: key=%+v val=%+v", key, gotVal)
		}
	}

	d := diffAllowOut([]allowMirrorEntry{tcp}, []allowMirrorEntry{tcp, udp})
	if len(d.del) != 0 || len(d.upsert) != 1 || d.upsert[0].key != udpKey {
		t.Fatalf("diff did not treat protocols as distinct rows: %+v", d)
	}
	d = diffAllowOut([]allowMirrorEntry{tcp, udp}, []allowMirrorEntry{udp})
	if len(d.upsert) != 0 || len(d.del) != 1 || d.del[0] != tcpKey {
		t.Fatalf("diff did not delete only the tcp row: %+v", d)
	}
}
