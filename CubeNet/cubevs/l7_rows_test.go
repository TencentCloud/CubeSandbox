package cubevs

import (
	"net"
	"testing"
)

func TestExpandAllowOutEntryWritesL7RowsAsTCP58(t *testing.T) {
	addr := ipToUint32(net.IPv4(198, 51, 100, 10))
	entry := allowOutPolicyEntry{
		key:   lpmKey{Prefixlen: 32, IP: addr},
		flags: uint8(netPolicyFlagL7Required | netPolicyFlagL3Allowed),
		ports: []l7PortEntry{{Port: htonsPort(8443), Scheme: L7SchemeHTTPS}},
	}
	rows := expandAllowOutEntry(entry)
	if len(rows) != 2 {
		t.Fatalf("rows=%+v, want the /58 L7 row and the companion /32", rows)
	}
	want := lpmKeyV3{Prefixlen: 58, IP: addr, Port: htonsPort(8443), Proto: ipprotoTCP}
	if rows[0].key != want || rows[0].val.KeyPrefixlen != 58 || rows[0].val.Scheme != L7SchemeHTTPS {
		t.Fatalf("L7 row=%+v, want key %+v", rows[0], want)
	}
	if rows[1].key != (lpmKeyV3{Prefixlen: 32, IP: addr}) || rows[1].val.Flags != 0 {
		t.Fatalf("companion row=%+v", rows[1])
	}
}

func TestRewriteAdoptedL7RowConvertsLearnedLeftovers(t *testing.T) {
	l7 := uint8(netPolicyFlagL7Required)
	expires := uint64(1 << 40)

	got := rewriteAdoptedL7Row(allowMirrorEntry{
		IP: "1.2.3.4", Prefixlen: 56, Port: 443, Proto: ipprotoTCP,
		Flags: l7, Scheme: L7SchemeHTTPS, ExpiresAtNs: expires,
	})
	want := allowMirrorEntry{
		IP: "1.2.3.4", Prefixlen: 58, Port: 443, Proto: ipprotoTCP,
		Flags: l7, Scheme: L7SchemeHTTPS, ExpiresAtNs: expires,
	}
	if got != want {
		t.Fatalf("learned /56 = %+v, want %+v", got, want)
	}

	got = rewriteAdoptedL7Row(allowMirrorEntry{
		IP: "1.2.3.4", Prefixlen: 48, Port: 80, Flags: l7,
		Scheme: L7SchemeHTTP, ExpiresAtNs: expires,
	})
	want = allowMirrorEntry{
		IP: "1.2.3.4", Prefixlen: 58, Port: 80, Proto: ipprotoTCP,
		Flags: l7, Scheme: L7SchemeHTTP, ExpiresAtNs: expires,
	}
	if got != want {
		t.Fatalf("learned /48 = %+v, want %+v", got, want)
	}

	keep := []allowMirrorEntry{
		{IP: "1.2.3.4", Prefixlen: 58, Port: 443, Proto: ipprotoTCP, Flags: l7, Scheme: L7SchemeHTTPS, ExpiresAtNs: expires},
		{IP: "1.2.3.4", Prefixlen: 56, Port: 443, Proto: ipprotoTCP, Flags: l7, Scheme: L7SchemeHTTPS},
		{IP: "5.6.7.8", Prefixlen: 56, Port: 993, Proto: ipprotoTCP, ExpiresAtNs: expires},
		{IP: "9.9.9.9", Prefixlen: 32, ExpiresAtNs: expires},
	}
	for _, row := range keep {
		if got := rewriteAdoptedL7Row(row); got != row {
			t.Fatalf("row %+v rewritten to %+v", row, got)
		}
	}
}

func TestAllowOutFromStaticMirrorFoldsL7Forms(t *testing.T) {
	l7 := uint8(netPolicyFlagL7Required)
	rows := []allowMirrorEntry{
		{IP: "1.2.3.4", Prefixlen: 58, Port: 443, Proto: ipprotoTCP, Flags: l7, Scheme: L7SchemeHTTPS},
		{IP: "1.2.3.4", Prefixlen: 56, Port: 443, Proto: ipprotoTCP, Flags: l7, Scheme: L7SchemeHTTPS},
		{IP: "1.2.3.4", Prefixlen: 48, Port: 443, Flags: l7, Scheme: L7SchemeHTTPS},
		{IP: "1.2.3.4", Prefixlen: 58, Port: 80, Proto: ipprotoTCP, Flags: l7, Scheme: L7SchemeHTTP},
	}
	for _, r := range rows {
		if !staticAllowMirrorRow(r) {
			t.Fatalf("row %+v not recognised as static", r)
		}
	}
	got := allowOutFromStaticMirror(rows)
	if len(got) != 1 || got[0].CIDR != "1.2.3.4/32" || len(got[0].Ports) != 2 {
		t.Fatalf("rules=%+v, want one 1.2.3.4/32 rule with ports 80 and 443", got)
	}
	if staticAllowMirrorRow(allowMirrorEntry{IP: "1.2.3.4", Prefixlen: 58, Port: 443, Proto: ipprotoUDP, Flags: l7}) {
		t.Fatal("a /58 UDP row must not be adopted as an L7 rule")
	}
}

func TestSplitL7ReplacementsWritesReplacementFirst(t *testing.T) {
	ip := ipToUint32(net.IPv4(1, 2, 3, 4))
	l7 := uint8(netPolicyFlagL7Required)
	legacy := lpmKeyV3{Prefixlen: 48, IP: ip, Port: htonsPort(443)}
	repl := allowOutRow{
		key: lpmKeyV3{Prefixlen: 58, IP: ip, Port: htonsPort(443), Proto: ipprotoTCP},
		val: netPolicyValueV3{Flags: l7, Scheme: L7SchemeHTTP, KeyPrefixlen: 58},
	}
	unrelatedL7 := allowOutRow{
		key: lpmKeyV3{Prefixlen: 58, IP: ip, Port: htonsPort(8443), Proto: ipprotoTCP},
		val: netPolicyValueV3{Flags: l7, Scheme: L7SchemeHTTPS, KeyPrefixlen: 58},
	}
	plain := allowOutRow{key: lpmKeyV3{Prefixlen: 32, IP: ip}, val: netPolicyValueV3{KeyPrefixlen: 32}}

	early, rest := splitL7Replacements(allowOutDiff{
		del:    []lpmKeyV3{legacy},
		upsert: []allowOutRow{repl, unrelatedL7, plain},
	})
	if len(early) != 1 || early[0] != repl {
		t.Fatalf("early=%+v, want only the /58 row replacing the deleted /48", early)
	}
	if len(rest) != 2 {
		t.Fatalf("rest=%+v, want the unrelated rows kept for the last step", rest)
	}

	prev := lpmKeyV3{Prefixlen: 56, IP: ip, Port: htonsPort(443), Proto: ipprotoTCP}
	early, rest = splitL7Replacements(allowOutDiff{
		del:    []lpmKeyV3{prev},
		upsert: []allowOutRow{repl, unrelatedL7, plain},
	})
	if len(early) != 1 || early[0] != repl {
		t.Fatalf("early=%+v, want only the /58 row replacing the deleted /56 L7 row", early)
	}
	if len(rest) != 2 {
		t.Fatalf("rest=%+v, want the unrelated rows kept for the last step", rest)
	}
}

// TestLegacyL7RowsReplacedOnConverge: a sandbox upgraded from a release that
// wrote (ip, port)/48 L7 rows gets them replaced by (ip, port, TCP)/58 rows on
// its first converge, with the /58 row written before the /48 row is deleted.
func TestLegacyL7RowsReplacedOnConverge(t *testing.T) {
	const ifindex = uint32(92)
	newPolicyManagerTest(t, ifindex)

	l7 := []L7Target{{Host: "198.51.100.11", Port: 443, Scheme: L7SchemeHTTPS}}
	plan, err := buildNetPolicyPlan(MVMOptions{L7AllowOut: &l7})
	if err != nil {
		t.Fatalf("buildNetPolicyPlan: %v", err)
	}
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	// The state an older Cubelet leaves behind: inputs plus a /48-only map.
	addr := ipToUint32(net.IPv4(198, 51, 100, 11))
	legacy := allowMirrorEntry{IP: "198.51.100.11", Prefixlen: 48, Port: 443, Flags: uint8(netPolicyFlagL7Required), Scheme: L7SchemeHTTPS}
	legacyKey, legacyVal, err := legacy.row()
	if err != nil {
		t.Fatal(err)
	}
	inner, err := mgr.innerMap(MapNameAllowOutV3)
	if err != nil {
		t.Fatalf("inner map: %v", err)
	}
	if err := inner.Put(&legacyKey, &legacyVal); err != nil {
		t.Fatalf("seed /48: %v", err)
	}
	mgr.mu.Lock()
	mgr.snap.AllowOut = allowOutRulesFromPlan(plan.allowOutEntries)
	mgr.snap.AllowMirror = []allowMirrorEntry{legacy}
	mgr.mu.Unlock()

	if err := mgr.apply(func(*PolicySnapshot) error { return nil }); err != nil {
		t.Fatalf("converge: %v", err)
	}
	var got netPolicyValueV3
	if err := inner.Lookup(&lpmKeyV3{Prefixlen: 58, IP: addr, Port: htonsPort(443), Proto: ipprotoTCP}, &got); err != nil {
		t.Fatalf("/58 row missing: %v", err)
	}
	if got.Scheme != L7SchemeHTTPS || got.KeyPrefixlen != 58 {
		t.Fatalf("/58 row=%+v", got)
	}
	if err := inner.Lookup(&legacyKey, &got); err == nil {
		t.Fatal("legacy /48 row survived converge")
	}
	mgr.mu.Lock()
	mirror := append([]allowMirrorEntry(nil), mgr.snap.AllowMirror...)
	mgr.mu.Unlock()
	for _, e := range mirror {
		if e.Prefixlen == 48 {
			t.Fatalf("mirror still holds /48 row %+v", e)
		}
	}
}

func TestPreviousL7RowsReplacedOnConverge(t *testing.T) {
	const ifindex = uint32(94)
	newPolicyManagerTest(t, ifindex)

	l7 := []L7Target{{Host: "198.51.100.13", Port: 443, Scheme: L7SchemeHTTPS}}
	plan, err := buildNetPolicyPlan(MVMOptions{L7AllowOut: &l7})
	if err != nil {
		t.Fatalf("buildNetPolicyPlan: %v", err)
	}
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	addr := ipToUint32(net.IPv4(198, 51, 100, 13))
	prev := allowMirrorEntry{
		IP: "198.51.100.13", Prefixlen: 56, Port: 443, Proto: ipprotoTCP,
		Flags: uint8(netPolicyFlagL7Required), Scheme: L7SchemeHTTPS,
	}
	prevKey, prevVal, err := prev.row()
	if err != nil {
		t.Fatal(err)
	}
	inner, err := mgr.innerMap(MapNameAllowOutV3)
	if err != nil {
		t.Fatalf("inner map: %v", err)
	}
	if err := inner.Put(&prevKey, &prevVal); err != nil {
		t.Fatalf("seed /56: %v", err)
	}
	mgr.mu.Lock()
	mgr.snap.AllowOut = allowOutRulesFromPlan(plan.allowOutEntries)
	mgr.snap.AllowMirror = []allowMirrorEntry{prev}
	mgr.mu.Unlock()

	if err := mgr.apply(func(*PolicySnapshot) error { return nil }); err != nil {
		t.Fatalf("converge: %v", err)
	}
	var got netPolicyValueV3
	if err := inner.Lookup(&lpmKeyV3{Prefixlen: 58, IP: addr, Port: htonsPort(443), Proto: ipprotoTCP}, &got); err != nil {
		t.Fatalf("/58 row missing: %v", err)
	}
	if got.Scheme != L7SchemeHTTPS || got.KeyPrefixlen != 58 {
		t.Fatalf("/58 row=%+v", got)
	}
	if err := inner.Lookup(&prevKey, &got); err == nil {
		t.Fatal("previous /56 L7 row survived converge")
	}
}

func TestConvergeAndBumpPolicyVersionRewritesPreviousL7Rows(t *testing.T) {
	const ifindex = uint32(98)
	newPolicyManagerTest(t, ifindex)

	l7 := []L7Target{{Host: "198.51.100.14", Port: 443, Scheme: L7SchemeHTTPS}}
	plan, err := buildNetPolicyPlan(MVMOptions{L7AllowOut: &l7})
	if err != nil {
		t.Fatalf("buildNetPolicyPlan: %v", err)
	}
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	addr := ipToUint32(net.IPv4(198, 51, 100, 14))
	prev := allowMirrorEntry{
		IP: "198.51.100.14", Prefixlen: 56, Port: 443, Proto: ipprotoTCP,
		Flags: uint8(netPolicyFlagL7Required), Scheme: L7SchemeHTTPS,
	}
	prevKey, prevVal, err := prev.row()
	if err != nil {
		t.Fatal(err)
	}
	inner, err := mgr.innerMap(MapNameAllowOutV3)
	if err != nil {
		t.Fatalf("inner map: %v", err)
	}
	if err := inner.Put(&prevKey, &prevVal); err != nil {
		t.Fatalf("seed /56: %v", err)
	}
	mgr.mu.Lock()
	mgr.snap.AllowOut = allowOutRulesFromPlan(plan.allowOutEntries)
	mgr.snap.AllowMirror = []allowMirrorEntry{prev}
	mgr.mu.Unlock()

	before := readPolicyVersion(t, ifindex)
	if err := ConvergeAndBumpPolicyVersion(ifindex); err != nil {
		t.Fatalf("ConvergeAndBumpPolicyVersion: %v", err)
	}
	var got netPolicyValueV3
	if err := inner.Lookup(&lpmKeyV3{Prefixlen: 58, IP: addr, Port: htonsPort(443), Proto: ipprotoTCP}, &got); err != nil {
		t.Fatalf("/58 row missing: %v", err)
	}
	if err := inner.Lookup(&prevKey, &got); err == nil {
		t.Fatal("previous /56 L7 row survived converge-and-bump")
	}
	if got := readPolicyVersion(t, ifindex); got != before+1 {
		t.Fatalf("policy_version=%d, want %d", got, before+1)
	}

	if err := ConvergeAndBumpPolicyVersion(ifindex); err != nil {
		t.Fatalf("second ConvergeAndBumpPolicyVersion: %v", err)
	}
	if got := readPolicyVersion(t, ifindex); got != before+1 {
		t.Fatalf("policy_version after already-converged recover=%d, want %d", got, before+1)
	}
}

func TestConvergeAndBumpPolicyVersionSkipsAlreadyCurrentRows(t *testing.T) {
	const ifindex = uint32(99)
	newPolicyManagerTest(t, ifindex)

	l7 := []L7Target{{Host: "198.51.100.15", Port: 443, Scheme: L7SchemeHTTPS}}
	if err := applyPolicyPlan(ifindex, MVMOptions{L7AllowOut: &l7}); err != nil {
		t.Fatalf("applyPolicyPlan: %v", err)
	}

	before := readPolicyVersion(t, ifindex)
	if err := ConvergeAndBumpPolicyVersion(ifindex); err != nil {
		t.Fatalf("ConvergeAndBumpPolicyVersion: %v", err)
	}
	if got := readPolicyVersion(t, ifindex); got != before {
		t.Fatalf("policy_version=%d, want unchanged %d", got, before)
	}
}

// TestLegacyL7RowReplacementFallsBackWhenTrieFull: a sandbox whose inner trie
// is full cannot hold the /58 row next to the /48 row it replaces, so the early
// write fails and the row is written after the deletions instead.
func TestLegacyL7RowReplacementFallsBackWhenTrieFull(t *testing.T) {
	const ifindex = uint32(93)
	newPolicyManagerTest(t, ifindex)

	allow := make([]string, 0, maxNetPolicyEntries-1)
	for i := 0; i < maxNetPolicyEntries-1; i++ {
		allow = append(allow, uint32ToIP(uint32(0x0a000000+i)).String())
	}
	l7 := []L7Target{{Host: "198.51.100.12", Port: 443, Scheme: L7SchemeHTTPS}}
	if err := applyPolicyPlan(ifindex, MVMOptions{AllowOut: &allow, L7AllowOut: &l7}); err != nil {
		t.Fatalf("applyPolicyPlan: %v", err)
	}
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}
	inner, err := mgr.innerMap(MapNameAllowOutV3)
	if err != nil {
		t.Fatalf("inner map: %v", err)
	}

	// Turn the full trie into what an older Cubelet left: /48 instead of /58.
	addr := ipToUint32(net.IPv4(198, 51, 100, 12))
	key58 := lpmKeyV3{Prefixlen: 58, IP: addr, Port: htonsPort(443), Proto: ipprotoTCP}
	legacy := allowMirrorEntry{IP: "198.51.100.12", Prefixlen: 48, Port: 443, Flags: uint8(netPolicyFlagL7Required), Scheme: L7SchemeHTTPS}
	legacyKey, legacyVal, err := legacy.row()
	if err != nil {
		t.Fatal(err)
	}
	if err := inner.Delete(&key58); err != nil {
		t.Fatalf("delete /58: %v", err)
	}
	if err := inner.Put(&legacyKey, &legacyVal); err != nil {
		t.Fatalf("seed /48: %v", err)
	}
	probe := lpmKeyV3{Prefixlen: 32, IP: ipToUint32(net.IPv4(203, 0, 113, 1))}
	if err := inner.Put(&probe, &netPolicyValueV3{KeyPrefixlen: 32}); err == nil {
		t.Fatal("trie not full; the test would not exercise the fallback")
	}
	mgr.mu.Lock()
	for i, e := range mgr.snap.AllowMirror {
		if e.Prefixlen == 58 && e.Port == 443 {
			mgr.snap.AllowMirror[i] = legacy
		}
	}
	sortAllowMirror(mgr.snap.AllowMirror)
	mgr.mu.Unlock()

	if err := mgr.apply(func(*PolicySnapshot) error { return nil }); err != nil {
		t.Fatalf("converge with a full trie: %v", err)
	}
	var got netPolicyValueV3
	if err := inner.Lookup(&key58, &got); err != nil || got.Scheme != L7SchemeHTTPS {
		t.Fatalf("/58 row=%+v err=%v", got, err)
	}
	if err := inner.Lookup(&legacyKey, &got); err == nil && got.KeyPrefixlen == 48 {
		t.Fatal("legacy /48 row survived converge")
	}
}
