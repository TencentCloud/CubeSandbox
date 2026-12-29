package cubevs

import (
	"golang.org/x/sys/unix"
)

// L7 allow rows are keyed (ip, port, IPPROTO_TCP)/58: CubeEgress is a TCP
// transparent proxy, so an L7 rule authorizes TCP only. The longer prefix
// keeps L7 rows out of the /56 LPM lookup used for L3 fallback.
//
// Rows written by the previous release are (ip, port, TCP)/56, and older
// releases wrote (ip, port)/48. They are not kept: recover converges each
// restored sandbox to /58 after the new TAP program is attached, then bumps
// policy_version only when leftover L7 rows were rewritten so established
// L7 flows restamp. Snapshot load and every converge rewrite leftover
// learned /56 and /48 L7 rows in AdoptedDynamic to /58 as well, keeping
// the same IP, port, flags, scheme and TTL. Until that rewrite the new
// program still honours leftover /56 and /48 L7 rows (see
// classify_egress_flow), and mirror adoption still recognises them.
const l7RowPrefixlen = 58

// previousL7RowPrefixlen is the (ip, port, TCP)/56 L7 row the previous
// release wrote.
const previousL7RowPrefixlen = 56

// legacyL7RowPrefixlen is the (ip, port)/48 L7 row older releases wrote.
const legacyL7RowPrefixlen = 48

// l3PortRowPrefixlen is the (ip, port, proto)/56 row used by port-scoped
// allow_out entries. It stays shorter than L7 rows so a /56 lookup can
// recover the L3 verdict without seeing L7 intercepts.
const l3PortRowPrefixlen = 56

// l7Row returns the allow_out_v3 row for one L7 (port, scheme) tuple.
func l7Row(ip uint32, flags uint8, p l7PortEntry) allowOutRow {
	return allowOutRow{
		key: lpmKeyV3{Prefixlen: l7RowPrefixlen, IP: ip, Port: p.Port, Proto: unix.IPPROTO_TCP},
		val: netPolicyValueV3{Flags: flags, Scheme: p.Scheme, KeyPrefixlen: l7RowPrefixlen},
	}
}

// isL7AllowRow reports whether a mirror row is an L7 port row in any form.
func isL7AllowRow(e allowMirrorEntry) bool {
	if e.Port == 0 {
		return false
	}
	switch e.Prefixlen {
	case l7RowPrefixlen, previousL7RowPrefixlen:
		return e.Proto == unix.IPPROTO_TCP && e.Flags&netPolicyFlagL7Required != 0
	case legacyL7RowPrefixlen:
		return true
	}
	return false
}

// rewriteAdoptedL7Row converts a leftover learned L7 row to the current /58
// form. AdoptedDynamic has no QName, but the prefix rewrite does not need
// one: the row keeps its IP, port, flags, scheme and TTL. Current /58 rows,
// port-scoped /56 rows without L7_REQUIRED, and static rows are left
// unchanged.
func rewriteAdoptedL7Row(e allowMirrorEntry) allowMirrorEntry {
	if e.ExpiresAtNs == 0 || !isL7AllowRow(e) || e.Prefixlen == l7RowPrefixlen {
		return e
	}
	e.Prefixlen = l7RowPrefixlen
	e.Proto = unix.IPPROTO_TCP
	return e
}

// rewriteAdoptedDynamicL7 rewrites leftover learned L7 rows in AdoptedDynamic.
// Snapshot-present converge copies those rows into the desired set as-is, so
// a previous-release snapshot that already persisted leftover /56 or /48 L7
// would otherwise keep writing the old keys after upgrade. Returns true when
// any row changed.
func rewriteAdoptedDynamicL7(s *PolicySnapshot) bool {
	if s == nil {
		return false
	}
	changed := false
	for i := range s.AdoptedDynamic {
		next := rewriteAdoptedL7Row(s.AdoptedDynamic[i])
		if next != s.AdoptedDynamic[i] {
			changed = true
		}
		s.AdoptedDynamic[i] = next
	}
	return changed
}

func isLegacyL7Key(k lpmKeyV3) bool {
	if k.Port == 0 {
		return false
	}
	return k.Prefixlen == previousL7RowPrefixlen || k.Prefixlen == legacyL7RowPrefixlen
}

// splitL7Replacements pulls out of a.upsert the /58 L7 rows whose previous
// /56 or legacy /48 L7 row a.del removes. applyDiffs tries to write those
// before its deletions, so on a TAP already running the current program the
// TCP flow to that (ip, port) never loses its match; everything else keeps
// the close-doors-first order.
func splitL7Replacements(a allowOutDiff) (replacements, rest []allowOutRow) {
	deleted := make(map[lpmKeyV3]struct{}, len(a.del))
	for _, k := range a.del {
		if isLegacyL7Key(k) {
			deleted[k] = struct{}{}
		}
	}
	if len(deleted) == 0 {
		return nil, a.upsert
	}
	rest = make([]allowOutRow, 0, len(a.upsert))
	for _, r := range a.upsert {
		replaced := false
		if r.key.Prefixlen == l7RowPrefixlen && r.key.Proto == unix.IPPROTO_TCP &&
			r.val.Flags&netPolicyFlagL7Required != 0 {
			prev := lpmKeyV3{Prefixlen: previousL7RowPrefixlen, IP: r.key.IP, Port: r.key.Port, Proto: unix.IPPROTO_TCP}
			legacy := lpmKeyV3{Prefixlen: legacyL7RowPrefixlen, IP: r.key.IP, Port: r.key.Port}
			_, hitPrev := deleted[prev]
			_, hitLegacy := deleted[legacy]
			replaced = hitPrev || hitLegacy
		}
		if replaced {
			replacements = append(replacements, r)
			continue
		}
		rest = append(rest, r)
	}
	return replacements, rest
}
