package cubevs

import (
	"golang.org/x/sys/unix"
)

// L7 allow rows are keyed (ip, port, IPPROTO_TCP)/56: CubeEgress is a TCP
// transparent proxy, so an L7 rule authorizes TCP only.
//
// Rows written by older releases are (ip, port)/48. They are not kept: the
// first converge of a sandbox after an upgrade (on its next policy write, DNS
// learn or reaper visit, typically within one reaper tick of a Cubelet
// restart) diffs them away and writes the /56 rows instead. A TAP still
// running the previous program looks up at /48 and cannot match /56 rows, so
// its L7 traffic is interrupted until Cubelet re-attaches it with the new
// program; that is accepted. Until a sandbox is converged the new program
// still honours its /48 rows (TCP to L7, UDP/ICMP to SNAT, see
// classify_egress_flow), and mirror adoption still recognises them.
const l7RowPrefixlen = 56

// legacyL7RowPrefixlen is the (ip, port)/48 L7 row older releases wrote.
const legacyL7RowPrefixlen = 48

// l7Row returns the allow_out_v3 row for one L7 (port, scheme) tuple.
func l7Row(ip uint32, flags uint8, p l7PortEntry) allowOutRow {
	return allowOutRow{
		key: lpmKeyV3{Prefixlen: l7RowPrefixlen, IP: ip, Port: p.Port, Proto: unix.IPPROTO_TCP},
		val: netPolicyValueV3{Flags: flags, Scheme: p.Scheme, KeyPrefixlen: l7RowPrefixlen},
	}
}

// isL7AllowRow reports whether a mirror row is an L7 port row in either form.
func isL7AllowRow(e allowMirrorEntry) bool {
	if e.Port == 0 {
		return false
	}
	switch e.Prefixlen {
	case l7RowPrefixlen:
		return e.Proto == unix.IPPROTO_TCP && e.Flags&netPolicyFlagL7Required != 0
	case legacyL7RowPrefixlen:
		return true
	}
	return false
}

// splitL7Replacements pulls out of a.upsert the /56 L7 rows whose legacy
// (ip, port)/48 row a.del removes. applyDiffs tries to write those before its
// deletions, so on a TAP already running the current program the TCP flow to
// that (ip, port) never loses its match; everything else keeps the
// close-doors-first order.
func splitL7Replacements(a allowOutDiff) (replacements, rest []allowOutRow) {
	deleted := make(map[lpmKeyV3]struct{}, len(a.del))
	for _, k := range a.del {
		if k.Prefixlen == legacyL7RowPrefixlen && k.Port != 0 {
			deleted[k] = struct{}{}
		}
	}
	if len(deleted) == 0 {
		return nil, a.upsert
	}
	rest = make([]allowOutRow, 0, len(a.upsert))
	for _, r := range a.upsert {
		twin := lpmKeyV3{Prefixlen: legacyL7RowPrefixlen, IP: r.key.IP, Port: r.key.Port}
		_, replaces := deleted[twin]
		if replaces && r.key.Prefixlen == l7RowPrefixlen && r.key.Proto == unix.IPPROTO_TCP &&
			r.val.Flags&netPolicyFlagL7Required != 0 {
			replacements = append(replacements, r)
			continue
		}
		rest = append(rest, r)
	}
	return replacements, rest
}
