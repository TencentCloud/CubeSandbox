package cubevs

import (
	"golang.org/x/sys/unix"
)

// L7 allow rows are keyed (ip, port, IPPROTO_TCP)/56: CubeEgress is a TCP
// transparent proxy, so an L7 rule authorizes TCP only.
//
// Cubelet's first policy update replaces old /48 and DNS-learned rows
// with static IP-specific rows and zero-IP steering sentinels.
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

func isL7Sentinel(key lpmKeyV3, val netPolicyValueV3) bool {
	const flags = netPolicyFlagL7Required | netPolicyFlagL7Sentinel
	return key.IP == 0 && key.Port != 0 && key.Proto == unix.IPPROTO_TCP &&
		key.Prefixlen == l7RowPrefixlen && val.KeyPrefixlen == l7RowPrefixlen &&
		val.Flags&flags == flags && val.ExpiresAtNS == 0
}

// Install new sentinels and IP-specific L7 rows before removing the legacy
// /48 or whole-port sentinel they replace, when the trie has room.
func splitL7Replacements(a allowOutDiff) (replacements, rest []allowOutRow) {
	if len(a.del) == 0 {
		return nil, a.upsert
	}
	deleted := make(map[lpmKeyV3]struct{})
	deletedPorts := make(map[uint16]struct{})
	for _, k := range a.del {
		if k.Prefixlen == legacyL7RowPrefixlen && k.Port != 0 {
			deleted[k] = struct{}{}
		} else if k.IP == 0 && k.Port != 0 && k.Prefixlen == l7RowPrefixlen && k.Proto == unix.IPPROTO_TCP {
			deletedPorts[k.Port] = struct{}{}
		}
	}
	rest = make([]allowOutRow, 0, len(a.upsert))
	for _, r := range a.upsert {
		twin := lpmKeyV3{Prefixlen: legacyL7RowPrefixlen, IP: r.key.IP, Port: r.key.Port}
		_, replacesLegacy := deleted[twin]
		_, replacesSentinel := deletedPorts[r.key.Port]
		ipL7 := r.key.IP != 0 && r.key.Prefixlen == l7RowPrefixlen &&
			r.key.Proto == unix.IPPROTO_TCP && r.val.Flags&netPolicyFlagL7Required != 0
		if isL7Sentinel(r.key, r.val) || (ipL7 && (replacesLegacy || replacesSentinel)) {
			replacements = append(replacements, r)
			continue
		}
		rest = append(rest, r)
	}
	return replacements, rest
}
