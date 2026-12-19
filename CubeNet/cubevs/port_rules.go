// Port- and protocol-scoped allow_out entries.
//
// An allow_out target may name a single destination port and protocol/scheme:
//
//	IP targets (L4 passthrough via allow_out_v3):
//	  "203.0.113.10:993:tcp"   TCP 993 to that IP only
//	  "8.8.8.8:53:udp"         UDP 53 only
//	  "8.8.8.8:icmp"           ICMP echo only (ICMP takes no port)
//
//	Domain targets (L7 steered via allow_out_v3 sentinels + CubeEgress):
//	  "api.example.com:8080:http"
//	  "api.example.com:8443:https"
//	  "*.example.com:8443:https"
//
// Domain targets do NOT support L4 protocols (:tcp, :udp, :icmp) because DNS IP
// learning has been removed; all domain allowlisting is enforced at L7 by
// CubeEgress via static port-based TPROXY steering.
package cubevs

import (
	"fmt"
	"net"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
)

// portRule is one (port, protocol) an IP port-scoped target allows. port is
// host order and 0 for ICMP.
type portRule struct {
	port  uint16
	proto uint8
}

func (r portRule) String() string {
	if r.proto == unix.IPPROTO_ICMP {
		return "icmp"
	}
	return fmt.Sprintf("%d:%s", r.port, protocolName(r.proto))
}

func (r portRule) valid() bool {
	switch r.proto {
	case unix.IPPROTO_TCP, unix.IPPROTO_UDP:
		return r.port != 0
	case unix.IPPROTO_ICMP:
		return r.port == 0
	}
	return false
}

func lessPortRule(a, b portRule) bool {
	if a.proto != b.proto {
		return a.proto < b.proto
	}
	return a.port < b.port
}

// portTarget is one parsed IP port-scoped allow_out entry ("<ip>:<port>:tcp|udp"
// or "<ip>:icmp").
type portTarget struct {
	raw  string
	ip   uint32
	rule portRule
}

// domainPortTarget is one parsed domain allow_out entry:
//   - bare domain ("example.com", "*.example.com"): port == 0, scheme == L7SchemeNone
//   - port-scoped domain ("example.com:8443:https"): port > 0, scheme in {HTTP, HTTPS}
type domainPortTarget struct {
	raw    string
	domain string // normalized lowercase without trailing dot
	port   uint16 // host byte order; 0 = default {80/http, 443/https}
	scheme uint8
}

// isPortScopedTarget reports whether an allow_out entry uses colon port syntax.
// IPv6 literals and CIDRs also contain ':' but are not port-scoped; they keep
// their existing errors.
func isPortScopedTarget(target string) bool {
	addr, _, _ := strings.Cut(target, "/")
	isIPv6 := strings.Contains(addr, ":") && net.ParseIP(addr) != nil
	return strings.Contains(target, ":") && !isIPv6
}

// normalizeDomainName lowercases a domain and strips a single trailing dot.
func normalizeDomainName(domain string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
}

// parseL7SchemeName parses "http" or "https" (case-insensitive).
func parseL7SchemeName(s string) (uint8, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "http":
		return L7SchemeHTTP, true
	case "https":
		return L7SchemeHTTPS, true
	default:
		return L7SchemeNone, false
	}
}

// ParseAllowOutDomainTarget inspects an allow_out entry and returns:
//   - (domain, port, scheme, true, nil) for bare domains ("example.com", "*.example.com",
//     with port=0, scheme=L7SchemeNone) or port-scoped domains ("<domain>:<port>:http|https")
//   - ("", 0, 0, false, nil) for IPv4, IPv4 CIDR, or IPv4 port-scoped targets
//   - ("", 0, 0, false, err) for malformed domain or unsupported domain port-scoped targets
func ParseAllowOutDomainTarget(raw string) (domain string, port uint16, scheme uint8, isDomain bool, err error) {
	target := strings.TrimSpace(raw)
	if target == "" {
		return "", 0, L7SchemeNone, false, fmt.Errorf("invalid allow_out target: empty") //nolint:err113
	}
	if isPortScopedTarget(target) {
		_, dt, perr := parseScopedAllowOutTarget(target)
		if perr != nil {
			return "", 0, L7SchemeNone, false, perr
		}
		if dt != nil {
			return dt.domain, dt.port, dt.scheme, true, nil
		}
		return "", 0, L7SchemeNone, false, nil
	}
	if isIPv4Target(target) {
		_, err := parseAllowCIDR(target)
		return "", 0, L7SchemeNone, false, err
	}
	if strings.Contains(target, "/") {
		return "", 0, L7SchemeNone, false, fmt.Errorf("invalid allow_out CIDR target: %s", target) //nolint:err113
	}
	if net.ParseIP(target) != nil || isDottedDecimalLikeTarget(target) {
		return "", 0, L7SchemeNone, false, fmt.Errorf("unsupported allow_out IP target: %s", target) //nolint:err113
	}
	if !isDNSAllowTarget(target) {
		return "", 0, L7SchemeNone, false, fmt.Errorf("invalid allow_out domain target: %s", target) //nolint:err113
	}
	return normalizeDomainName(target), 0, L7SchemeNone, true, nil
}

// parseScopedAllowOutTarget parses either:
//   - IP port-scoped: "<ip>[/32]:<port>:tcp|udp" or "<ip>[/32]:icmp"
//   - Domain port-scoped: "<domain>:<port>:http|https"
func parseScopedAllowOutTarget(target string) (*portTarget, *domainPortTarget, error) {
	parts := strings.Split(target, ":")
	if len(parts) != 2 && len(parts) != 3 {
		return nil, nil, fmt.Errorf("invalid allow_out target %q: want <ip>:<port>:tcp|udp, <ip>:icmp, or <domain>:<port>:http|https", target) //nolint:err113
	}

	host := parts[0]
	if host == "" {
		return nil, nil, fmt.Errorf("invalid allow_out target %q: empty host", target) //nolint:err113
	}

	if addr, prefix, ok := strings.Cut(host, "/"); ok {
		if ip := net.ParseIP(addr); prefix != "32" || ip == nil || ip.To4() == nil || strings.Contains(addr, ":") {
			return nil, nil, fmt.Errorf("invalid allow_out target %q: a port-scoped target must be a single IPv4 address (optionally /32) or a domain, not a CIDR", target) //nolint:err113
		}
		host = addr
	}

	isIP := false
	var ipVal uint32
	switch {
	case net.ParseIP(host) != nil:
		key, err := parseAllowCIDR(host)
		if err != nil {
			return nil, nil, err
		}
		isIP = true
		ipVal = key.IP
	case isDottedDecimalLikeTarget(host):
		return nil, nil, fmt.Errorf("unsupported allow_out IP target: %s", target) //nolint:err113
	case isDNSAllowTarget(host):
		isIP = false
	default:
		return nil, nil, fmt.Errorf("invalid allow_out domain target: %s", target) //nolint:err113
	}

	if isIP {
		var rule portRule
		switch len(parts) {
		case 2:
			if !strings.EqualFold(parts[1], "icmp") {
				return nil, nil, fmt.Errorf("invalid allow_out target %q: want <ip>:<port>:tcp, <ip>:<port>:udp or <ip>:icmp", target) //nolint:err113
			}
			rule = portRule{proto: unix.IPPROTO_ICMP}
		case 3:
			switch {
			case strings.EqualFold(parts[2], "tcp"):
				rule.proto = unix.IPPROTO_TCP
			case strings.EqualFold(parts[2], "udp"):
				rule.proto = unix.IPPROTO_UDP
			case strings.EqualFold(parts[2], "icmp"):
				return nil, nil, fmt.Errorf("invalid allow_out target %q: icmp takes no port, use <ip>:icmp", target) //nolint:err113
			default:
				return nil, nil, fmt.Errorf("invalid allow_out target %q: IP port-scoped protocol must be tcp or udp", target) //nolint:err113
			}
			port, ok := parsePortNumber(parts[1])
			if !ok {
				return nil, nil, fmt.Errorf("invalid allow_out target %q: port must be a decimal number in 1-65535", target) //nolint:err113
			}
			rule.port = port
		}
		return &portTarget{raw: target, ip: ipVal, rule: rule}, nil, nil
	}

	// Domain port-scoped target: must be "<domain>:<port>:http|https".
	if len(parts) != 3 {
		return nil, nil, fmt.Errorf("invalid allow_out target %q: domain port-scoped targets must be <domain>:<port>:http|https", target) //nolint:err113
	}
	port, ok := parsePortNumber(parts[1])
	if !ok {
		return nil, nil, fmt.Errorf("invalid allow_out target %q: port must be a decimal number in 1-65535", target) //nolint:err113
	}
	scheme, ok := parseL7SchemeName(parts[2])
	if !ok {
		return nil, nil, fmt.Errorf("invalid allow_out target %q: domain port-scoped protocol must be http or https (L4 protocols tcp/udp/icmp are not supported for domains)", target) //nolint:err113
	}
	return nil, &domainPortTarget{
		raw:    target,
		domain: normalizeDomainName(host),
		port:   port,
		scheme: scheme,
	}, nil
}

// parsePortNumber accepts a canonical decimal port in 1-65535: digits only and
// no leading zero.
func parsePortNumber(s string) (uint16, bool) {
	if s == "" || len(s) > 5 || s[0] == '0' {
		return 0, false
	}
	n := 0
	for _, ch := range s {
		if ch < '0' || ch > '9' {
			return 0, false
		}
		n = n*10 + int(ch-'0')
	}
	if n > 65535 {
		return 0, false
	}
	return uint16(n), true
}

// allowOutPortEntry is the port rules of one static IPv4 target.
type allowOutPortEntry struct {
	ip     uint32
	rules  []portRule
	source string
}

// buildPortRulePlan groups parsed IP port targets by IP, dropping duplicates.
func buildPortRulePlan(targets []portTarget) ([]allowOutPortEntry, error) {
	var ipEntries []allowOutPortEntry
	ipIndex := map[uint32]int{}
	seen := map[uint32]map[portRule]struct{}{}

	for _, t := range targets {
		if seen[t.ip] == nil {
			seen[t.ip] = map[portRule]struct{}{}
		}
		if _, dup := seen[t.ip][t.rule]; dup {
			continue
		}
		seen[t.ip][t.rule] = struct{}{}
		idx, ok := ipIndex[t.ip]
		if !ok {
			idx = len(ipEntries)
			ipIndex[t.ip] = idx
			ipEntries = append(ipEntries, allowOutPortEntry{ip: t.ip, source: uint32ToIP(t.ip).String()})
		}
		ipEntries[idx].rules = append(ipEntries[idx].rules, t.rule)
	}
	for i := range ipEntries {
		sort.Slice(ipEntries[i].rules, func(a, b int) bool { return lessPortRule(ipEntries[i].rules[a], ipEntries[i].rules[b]) })
	}
	return ipEntries, nil
}

// l7HostPorts returns the host-order ports an L7 entry intercepts: its own set,
// or the default {80, 443} when it carries none.
func l7HostPorts(ports []l7PortEntry) map[uint16]struct{} {
	if len(ports) == 0 {
		ports = expandDefaultPortSet()
	}
	out := make(map[uint16]struct{}, len(ports))
	for _, p := range ports {
		out[ntohsPort(p.Port)] = struct{}{}
	}
	return out
}

// checkPortRuleL7Conflicts rejects a tcp port rule spelled on the same IP
// and port as an L7 IP rule. Both would write the (ip, port, TCP)/56 key.
func checkPortRuleL7Conflicts(ipEntries []allowOutPortEntry, allowOut []allowOutPolicyEntry) error {
	l7ByIP := map[uint32]map[uint16]struct{}{}
	for _, e := range allowOut {
		if e.flags&netPolicyFlagL7Required != 0 && e.key.Prefixlen == 32 {
			l7ByIP[e.key.IP] = l7HostPorts(e.ports)
		}
	}
	for _, e := range ipEntries {
		ports := l7ByIP[e.ip]
		for _, r := range e.rules {
			if _, clash := ports[r.port]; clash && r.proto == unix.IPPROTO_TCP {
				return fmt.Errorf("allow_out %s:%d:tcp conflicts with an L7 rule on the same host and port", e.source, r.port) //nolint:err113
			}
		}
	}
	return nil
}

// portRuleRows materialises the allow_out_v3 rows of one IP address's port
// rules: one (ip, port, proto)/56 passthrough row each.
func portRuleRows(ip uint32, rules []portRule) []allowOutRow {
	rows := make([]allowOutRow, 0, len(rules))
	for _, r := range rules {
		if !r.valid() {
			continue
		}
		rows = append(rows, allowOutRow{
			key: lpmKeyV3{Prefixlen: l7RowPrefixlen, IP: ip, Port: htonsPort(r.port), Proto: r.proto},
			val: netPolicyValueV3{KeyPrefixlen: l7RowPrefixlen},
		})
	}
	return rows
}

func portRuleRowCount(entries []allowOutPortEntry) int {
	n := 0
	for _, e := range entries {
		n += len(e.rules)
	}
	return n
}

// isPortRuleMirrorRow reports whether a mirror row is a port-rule row:
// an exact /56 row without L7 flags.
func isPortRuleMirrorRow(e allowMirrorEntry) bool {
	return e.Prefixlen == l7RowPrefixlen && e.Flags&netPolicyFlagL7Required == 0
}

// ---------------------------------------------------------------------------
// Persisted form
// ---------------------------------------------------------------------------

// PortRule is the JSON form of one (port, protocol). Port is host order and
// omitted for ICMP; Proto is an IPPROTO_* value.
type PortRule struct {
	Port  uint16 `json:"port,omitempty"`
	Proto uint8  `json:"proto"`
}

// AllowOutPortRule is the JSON form of one static IPv4 address's port rules.
type AllowOutPortRule struct {
	IP    string     `json:"ip"`
	Rules []PortRule `json:"rules"`
}

func portRulesToJSON(rules []portRule) []PortRule {
	if len(rules) == 0 {
		return nil
	}
	out := make([]PortRule, len(rules))
	for i, r := range rules {
		out[i] = PortRule{Port: r.port, Proto: r.proto}
	}
	return out
}

func portRulesFromJSON(rules []PortRule) []portRule {
	if len(rules) == 0 {
		return nil
	}
	out := make([]portRule, 0, len(rules))
	for _, r := range rules {
		pr := portRule{port: r.Port, proto: r.Proto}
		if pr.valid() {
			out = append(out, pr)
		}
	}
	return out
}

func allowOutPortEntriesToJSON(entries []allowOutPortEntry) []AllowOutPortRule {
	if len(entries) == 0 {
		return nil
	}
	out := make([]AllowOutPortRule, 0, len(entries))
	for _, e := range entries {
		out = append(out, AllowOutPortRule{
			IP:    uint32ToIP(e.ip).String(),
			Rules: portRulesToJSON(e.rules),
		})
	}
	return out
}
