package cubevs

import (
	"net"
	"slices"
	"testing"
)

func TestExpandAllowOutEntryWritesL7RowsAsTCP56(t *testing.T) {
	addr := ipToUint32(net.IPv4(198, 51, 100, 10))
	entry := allowOutPolicyEntry{
		key:   lpmKey{Prefixlen: 32, IP: addr},
		flags: uint8(netPolicyFlagL7Required | netPolicyFlagL3Allowed),
		ports: []l7PortEntry{
			{Port: htonsPort(8443), Scheme: L7SchemeHTTPS},
			{Port: htonsPort(9080), Scheme: L7SchemeHTTP},
		},
	}
	rows := expandAllowOutEntry(entry)
	if len(rows) != 3 {
		t.Fatalf("rows=%+v, want two /56 L7 rows and the companion /32", rows)
	}
	wantHTTPS := lpmKeyV3{Prefixlen: 56, IP: addr, Port: htonsPort(8443), Proto: ipprotoTCP}
	if rows[0].key != wantHTTPS || rows[0].val.KeyPrefixlen != 56 || rows[0].val.Scheme != L7SchemeHTTPS {
		t.Fatalf("HTTPS row=%+v, want key %+v", rows[0], wantHTTPS)
	}
	wantHTTP := lpmKeyV3{Prefixlen: 56, IP: addr, Port: htonsPort(9080), Proto: ipprotoTCP}
	if rows[1].key != wantHTTP || rows[1].val.KeyPrefixlen != 56 || rows[1].val.Scheme != L7SchemeHTTP {
		t.Fatalf("HTTP row=%+v, want key %+v", rows[1], wantHTTP)
	}
	if rows[2].key != (lpmKeyV3{Prefixlen: 32, IP: addr}) || rows[2].val.Flags != 0 {
		t.Fatalf("companion row=%+v", rows[2])
	}
}

func TestSplitL7ReplacementsWritesReplacementFirst(t *testing.T) {
	ip := ipToUint32(net.IPv4(1, 2, 3, 4))
	l7 := uint8(netPolicyFlagL7Required)
	legacy := lpmKeyV3{Prefixlen: 48, IP: ip, Port: htonsPort(443)}
	repl := allowOutRow{
		key: lpmKeyV3{Prefixlen: 56, IP: ip, Port: htonsPort(443), Proto: ipprotoTCP},
		val: netPolicyValueV3{Flags: l7, Scheme: L7SchemeHTTP, KeyPrefixlen: 56},
	}
	unrelatedL7 := allowOutRow{
		key: lpmKeyV3{Prefixlen: 56, IP: ip, Port: htonsPort(8443), Proto: ipprotoTCP},
		val: netPolicyValueV3{Flags: l7, Scheme: L7SchemeHTTPS, KeyPrefixlen: 56},
	}
	plain := allowOutRow{key: lpmKeyV3{Prefixlen: 32, IP: ip}, val: netPolicyValueV3{KeyPrefixlen: 32}}

	early, rest := splitL7Replacements(allowOutDiff{
		del:    []lpmKeyV3{legacy},
		upsert: []allowOutRow{repl, unrelatedL7, plain},
	})
	if len(early) != 1 || early[0] != repl {
		t.Fatalf("early=%+v, want only the /56 row replacing the deleted /48", early)
	}
	if len(rest) != 2 {
		t.Fatalf("rest=%+v, want the unrelated rows kept for the last step", rest)
	}
}

func TestSplitL7ReplacementsNarrowsSentinelToIPs(t *testing.T) {
	port := l7PortEntry{Port: htonsPort(443), Scheme: L7SchemeHTTPS}
	sentinel := l7Row(0, netPolicyFlagL7Required|netPolicyFlagL7Sentinel, port)
	first := l7Row(1, netPolicyFlagL7Required, port)
	second := l7Row(2, netPolicyFlagL7Required|netPolicyFlagL3Allowed, port)
	other := l7Row(1, netPolicyFlagL7Required, l7PortEntry{Port: htonsPort(8443), Scheme: L7SchemeHTTPS})
	plain := allowOutRow{key: lpmKeyV3{Prefixlen: 56, IP: 3, Port: port.Port, Proto: ipprotoTCP}}
	early, rest := splitL7Replacements(allowOutDiff{
		del:    []lpmKeyV3{sentinel.key},
		upsert: []allowOutRow{other, first, plain, second},
	})
	if !slices.Equal(early, []allowOutRow{first, second}) || !slices.Equal(rest, []allowOutRow{other, plain}) {
		t.Fatalf("only IP-specific L7 replacements should precede sentinel deletion: early=%+v rest=%+v", early, rest)
	}
}

func TestLegacyL7RowsReplacedOnConverge(t *testing.T) {
	const ifindex = uint32(92)
	pinPolicyMaps(t, ifindex)

	l7 := []L7Target{{Host: "198.51.100.11", Port: 443, Scheme: L7SchemeHTTPS}}
	plan, err := buildNetPolicyPlan(MVMOptions{L7AllowOut: &l7})
	if err != nil {
		t.Fatalf("buildNetPolicyPlan: %v", err)
	}
	mgr, err := GetNetPolicyManager(ifindex)
	if err != nil {
		t.Fatalf("GetNetPolicyManager: %v", err)
	}

	addr := ipToUint32(net.IPv4(198, 51, 100, 11))
	legacyKey := lpmKeyV3{Prefixlen: 48, IP: addr, Port: htonsPort(443)}
	legacyVal := netPolicyValueV3{Flags: uint8(netPolicyFlagL7Required), Scheme: L7SchemeHTTPS, KeyPrefixlen: 48}
	inner := mustInner(t, MapNameAllowOutV3, ifindex)
	if err := inner.Put(&legacyKey, &legacyVal); err != nil {
		t.Fatalf("seed /48: %v", err)
	}
	if err := mgr.applyUpdate(plan, false); err != nil {
		t.Fatalf("applyUpdate: %v", err)
	}
	var got netPolicyValueV3
	if err := inner.Lookup(&lpmKeyV3{Prefixlen: 56, IP: addr, Port: htonsPort(443), Proto: ipprotoTCP}, &got); err != nil {
		t.Fatalf("/56 row missing: %v", err)
	}
	if got.Scheme != L7SchemeHTTPS || got.KeyPrefixlen != 56 {
		t.Fatalf("/56 row=%+v", got)
	}
	if err := inner.Lookup(&legacyKey, &got); err == nil {
		t.Fatal("legacy /48 row survived converge")
	}
}
