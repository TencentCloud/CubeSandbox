// Port- and protocol-scoped allow_out entries.
//
// An allow_out target may name a single destination port and protocol:
//
//	"203.0.113.10:993:tcp"   TCP 993 to that IP only
//	"imap.example.com:993:tcp"
//	"8.8.8.8:53:udp"         UDP 53 only
//	"8.8.8.8:icmp"           ICMP echo only (ICMP takes no port)
//
// Each becomes an exact (ip, port, proto)/56 allow_out_v3 row without L7
// flags, so the datapath passes it through as plain SNAT and nothing shorter
// is installed for the host: under deny-all every other port and protocol to
// it stays denied. A domain target installs the same rows for each address
// DNS learning resolves it to, with the answer's TTL.
//
// Port rules are kept apart from the plain/L7 inputs on purpose:
//
//   - they never take part in the plain-cover marking (netPolicyFlagL3Allowed),
//     which would add an any-port /32 row and widen the rule to every port;
//   - they are persisted in their own snapshot fields, which an older binary
//     ignores, so a rollback drops them (fail closed) instead of reading them
//     as an any-port rule.
//
// A port rule on the same (host, port, tcp) as an L7 rule is rejected when
// both are spelled on the same host. The L7 row is /58 and the port row is
// /56, but a TCP passthrough on an L7 port would still skip CubeEgress for
// that flow if the L7 intercept were ever missed, so the combination stays
// rejected. When they only meet at run time (an L7 domain and a port-ruled
// IP that DNS resolves it to, or a wildcard and an exact name), the /58 L7
// row wins the datapath lookup, so L7 wins.

package cubevs

import (
	"fmt"
	"net"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
)

// netPolicyFlagPortRule marks a dns_allow_v2 entry installed only so queries
// for a port-ruled domain are tracked. It carries no plain or L7 access of its
// own; the learner takes the rows from the domain's port rules. Must match
// NET_POLICY_FLAG_PORT_RULE in src/cubevs.h.
const netPolicyFlagPortRule = 1 << 2

// Only DNS-learned targets need a per-domain limit. Static IP port rules
// count directly against the allow_out_v3 map budget.
const maxPortRulesPerDomain = maxL7PortsPerHost

// portRule is one (port, protocol) a port-scoped target allows. port is host
// order and 0 for ICMP.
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

// portTarget is one parsed port-scoped allow_out entry.
type portTarget struct {
	raw    string
	domain string // normalized; empty for an IP target
	ip     uint32
	rule   portRule
}

// isPortScopedTarget reports whether an allow_out entry uses the port syntax.
// IPv6 literals and CIDRs also contain ':' but are not port-scoped; they keep
// their existing errors.
func isPortScopedTarget(target string) bool {
	addr, _, _ := strings.Cut(target, "/")
	isIPv6 := strings.Contains(addr, ":") && net.ParseIP(addr) != nil
	return strings.Contains(target, ":") && !isIPv6
}

// parsePortScopedTarget parses "<host>:<port>:tcp|udp" or "<host>:icmp".
// host is a single IPv4 address (optionally written "<ip>/32") or a domain as
// accepted elsewhere in allow_out (a leading "*." wildcard included). Wider
// CIDRs are rejected: an LPM key shorter than /32 never reaches the port and
// protocol bits.
func parsePortScopedTarget(target string) (portTarget, error) {
	parts := strings.Split(target, ":")
	var rule portRule
	switch len(parts) {
	case 2:
		if !strings.EqualFold(parts[1], "icmp") {
			return portTarget{}, fmt.Errorf("invalid allow_out target %q: want <host>:<port>:tcp, <host>:<port>:udp or <host>:icmp", target) //nolint:err113
		}
		rule = portRule{proto: unix.IPPROTO_ICMP}
	case 3:
		switch {
		case strings.EqualFold(parts[2], "tcp"):
			rule.proto = unix.IPPROTO_TCP
		case strings.EqualFold(parts[2], "udp"):
			rule.proto = unix.IPPROTO_UDP
		case strings.EqualFold(parts[2], "icmp"):
			return portTarget{}, fmt.Errorf("invalid allow_out target %q: icmp takes no port, use <host>:icmp", target) //nolint:err113
		default:
			return portTarget{}, fmt.Errorf("invalid allow_out target %q: protocol must be tcp or udp", target) //nolint:err113
		}
		port, ok := parsePortNumber(parts[1])
		if !ok {
			return portTarget{}, fmt.Errorf("invalid allow_out target %q: port must be a decimal number in 1-65535", target) //nolint:err113
		}
		rule.port = port
	default:
		return portTarget{}, fmt.Errorf("invalid allow_out target %q: want <host>:<port>:tcp, <host>:<port>:udp or <host>:icmp", target) //nolint:err113
	}

	host := parts[0]
	if addr, prefix, ok := strings.Cut(host, "/"); ok {
		// "<ip>/32" names the same single address; anything wider cannot
		// reach the port and protocol bits of the key.
		if ip := net.ParseIP(addr); prefix != "32" || ip == nil || ip.To4() == nil || strings.Contains(addr, ":") {
			return portTarget{}, fmt.Errorf("invalid allow_out target %q: a port-scoped target must be a single IPv4 address (optionally /32) or a domain, not a CIDR", target) //nolint:err113
		}
		host = addr
	}
	out := portTarget{raw: target, rule: rule}
	switch {
	case host == "":
		return portTarget{}, fmt.Errorf("invalid allow_out target %q: empty host", target) //nolint:err113
	case net.ParseIP(host) != nil:
		ip := net.ParseIP(host).To4()
		if ip == nil {
			return portTarget{}, fmt.Errorf("unsupported allow_out IP target: %s", target) //nolint:err113
		}
		out.ip = ipToUint32(ip)
	case isDottedDecimalLikeTarget(host):
		return portTarget{}, fmt.Errorf("unsupported allow_out IP target: %s", target) //nolint:err113
	case isDNSAllowTarget(host):
		out.domain = normalizeQName(host)
	default:
		return portTarget{}, fmt.Errorf("invalid allow_out domain target: %s", target) //nolint:err113
	}
	return out, nil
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

// dnsPortRule is the port rules of one domain pattern.
type dnsPortRule struct {
	domain string
	rules  []portRule
}

// buildPortRulePlan groups parsed port targets by host, dropping duplicates.
func buildPortRulePlan(targets []portTarget) ([]allowOutPortEntry, []dnsPortRule, error) {
	var ipEntries []allowOutPortEntry
	ipIndex := map[uint32]int{}
	var domainRules []dnsPortRule
	domainIndex := map[string]int{}
	seen := map[string]map[portRule]struct{}{}

	for _, t := range targets {
		host := t.domain
		if host == "" {
			host = uint32ToIP(t.ip).String()
		}
		if seen[host] == nil {
			seen[host] = map[portRule]struct{}{}
		}
		if _, dup := seen[host][t.rule]; dup {
			continue
		}
		seen[host][t.rule] = struct{}{}
		if t.domain != "" {
			if len(seen[host]) > maxPortRulesPerDomain {
				return nil, nil, fmt.Errorf("allow_out host %s has more than %d port rules", host, maxPortRulesPerDomain) //nolint:err113
			}
			idx, ok := domainIndex[t.domain]
			if !ok {
				idx = len(domainRules)
				domainIndex[t.domain] = idx
				domainRules = append(domainRules, dnsPortRule{domain: t.domain})
			}
			domainRules[idx].rules = append(domainRules[idx].rules, t.rule)
			continue
		}
		idx, ok := ipIndex[t.ip]
		if !ok {
			idx = len(ipEntries)
			ipIndex[t.ip] = idx
			ipEntries = append(ipEntries, allowOutPortEntry{ip: t.ip, source: host})
		}
		ipEntries[idx].rules = append(ipEntries[idx].rules, t.rule)
	}
	for i := range ipEntries {
		sort.Slice(ipEntries[i].rules, func(a, b int) bool { return lessPortRule(ipEntries[i].rules[a], ipEntries[i].rules[b]) })
	}
	for i := range domainRules {
		sort.Slice(domainRules[i].rules, func(a, b int) bool { return lessPortRule(domainRules[i].rules[a], domainRules[i].rules[b]) })
	}
	return ipEntries, domainRules, nil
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

// checkPortRuleL7Conflicts rejects a tcp port rule spelled on the same host
// and port as an L7 rule. The L7 row is /58 and the port row is /56, but a
// TCP passthrough on an L7 port would still skip CubeEgress for that flow
// if the L7 intercept were ever missed, so the combination stays rejected.
func checkPortRuleL7Conflicts(ipEntries []allowOutPortEntry, domains []dnsPortRule,
	allowOut []allowOutPolicyEntry, dnsRules []dnsAllowRule) error {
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

	l7ByDomain := map[string]map[uint16]struct{}{}
	for i := range dnsRules {
		r := &dnsRules[i]
		if r.value.Flags&netPolicyFlagL7Required == 0 {
			continue
		}
		ports := make([]l7PortEntry, 0, r.value.PortCount)
		for j := uint8(0); j < r.value.PortCount && j < maxL7PortsPerHost; j++ {
			ports = append(ports, r.value.Ports[j])
		}
		l7ByDomain[normalizeQName(r.domain)] = l7HostPorts(ports)
	}
	for _, d := range domains {
		ports := l7ByDomain[d.domain]
		for _, r := range d.rules {
			if _, clash := ports[r.port]; clash && r.proto == unix.IPPROTO_TCP {
				return fmt.Errorf("allow_out %s:%d:tcp conflicts with an L7 rule on the same host and port", d.domain, r.port) //nolint:err113
			}
		}
	}
	return nil
}

// portRuleRows materialises the allow_out_v3 rows of one address's port
// rules: one (ip, port, proto)/56 passthrough row each.
func portRuleRows(ip uint32, rules []portRule, expires uint64) []allowOutRow {
	rows := make([]allowOutRow, 0, len(rules))
	for _, r := range rules {
		if !r.valid() {
			continue
		}
		rows = append(rows, allowOutRow{
			key: lpmKeyV3{Prefixlen: l3PortRowPrefixlen, IP: ip, Port: htonsPort(r.port), Proto: r.proto},
			val: netPolicyValueV3{KeyPrefixlen: l3PortRowPrefixlen, ExpiresAtNS: expires},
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
	return e.Prefixlen == l3PortRowPrefixlen && e.Flags&netPolicyFlagL7Required == 0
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

// AllowOutPortRule is the persisted port rules of one static IPv4 target.
type AllowOutPortRule struct {
	IP    string     `json:"ip"`
	Ports []PortRule `json:"ports"`
}

// DomainPortRule is the persisted port rules of one domain pattern.
type DomainPortRule struct {
	Domain string     `json:"domain"`
	Ports  []PortRule `json:"ports"`
}

func portRulesToJSON(rules []portRule) []PortRule {
	out := make([]PortRule, 0, len(rules))
	for _, r := range rules {
		out = append(out, PortRule{Port: r.port, Proto: r.proto})
	}
	return out
}

func portRulesFromJSON(rules []PortRule) []portRule {
	out := make([]portRule, 0, len(rules))
	for _, r := range rules {
		pr := portRule{port: r.Port, proto: r.Proto}
		if pr.valid() {
			out = append(out, pr)
		}
	}
	return out
}

func allowOutPortRulesFromPlan(entries []allowOutPortEntry) []AllowOutPortRule {
	if len(entries) == 0 {
		return nil
	}
	out := make([]AllowOutPortRule, 0, len(entries))
	for _, e := range entries {
		out = append(out, AllowOutPortRule{IP: uint32ToIP(e.ip).String(), Ports: portRulesToJSON(e.rules)})
	}
	return out
}

func domainPortRulesFromPlan(rules []dnsPortRule) []DomainPortRule {
	if len(rules) == 0 {
		return nil
	}
	out := make([]DomainPortRule, 0, len(rules))
	for _, r := range rules {
		out = append(out, DomainPortRule{Domain: r.domain, Ports: portRulesToJSON(r.rules)})
	}
	return out
}

// rows expands a persisted static port rule. A malformed entry (a
// hand-edited snapshot) yields nothing.
func (r AllowOutPortRule) rows() []allowOutRow {
	ip := parseIPv4(r.IP)
	if ip == nil {
		return nil
	}
	return portRuleRows(ipToUint32(ip), portRulesFromJSON(r.Ports), 0)
}

// adoptPortRuleRows pulls the static port-rule rows out of a live allow
// mirror and folds them back into AllowOutPortRule inputs, so a later
// control-plane push replaces them like any other static rule.
func adoptPortRuleRows(rows []allowMirrorEntry) ([]AllowOutPortRule, []allowMirrorEntry) {
	var rest []allowMirrorEntry
	byIP := map[string]int{}
	var out []AllowOutPortRule
	for _, e := range rows {
		pr := portRule{port: e.Port, proto: e.Proto}
		if e.ExpiresAtNs != 0 || !isPortRuleMirrorRow(e) || !pr.valid() {
			rest = append(rest, e)
			continue
		}
		idx, ok := byIP[e.IP]
		if !ok {
			idx = len(out)
			byIP[e.IP] = idx
			out = append(out, AllowOutPortRule{IP: e.IP})
		}
		out[idx].Ports = append(out[idx].Ports, PortRule{Port: pr.port, Proto: pr.proto})
	}
	return out, rest
}

// ---------------------------------------------------------------------------
// Learner index
// ---------------------------------------------------------------------------

// domainPortRuleSet indexes domain port rules for the DNS learner. Unlike the
// plain/L7 index, where the most specific rule wins, port rules add up: a
// name gets the rules of its exact pattern and of every "*." wildcard that
// covers it.
type domainPortRuleSet struct {
	exact     map[string][]portRule
	wildcards map[string][]portRule // keyed by wildcard suffix
}

func buildDomainPortRuleSet(rules []DomainPortRule) *domainPortRuleSet {
	if len(rules) == 0 {
		return nil
	}
	s := &domainPortRuleSet{exact: map[string][]portRule{}, wildcards: map[string][]portRule{}}
	for _, r := range rules {
		pat := normalizeQName(r.Domain)
		if !isDNSAllowTarget(pat) {
			continue
		}
		prs := portRulesFromJSON(r.Ports)
		if strings.HasPrefix(pat, "*.") {
			s.wildcards[pat[2:]] = append(s.wildcards[pat[2:]], prs...)
			continue
		}
		s.exact[pat] = append(s.exact[pat], prs...)
	}
	return s
}

func (s *domainPortRuleSet) lookup(qname string) []portRule {
	if s == nil {
		return nil
	}
	qname = normalizeQName(qname)
	if qname == "" {
		return nil
	}
	var out []portRule
	seen := map[portRule]struct{}{}
	add := func(rules []portRule) {
		for _, r := range rules {
			if _, dup := seen[r]; !dup {
				seen[r] = struct{}{}
				out = append(out, r)
			}
		}
	}
	add(s.exact[qname])
	for suffix, rules := range s.wildcards {
		if strings.HasSuffix(qname, "."+suffix) {
			add(rules)
		}
	}
	sort.Slice(out, func(i, j int) bool { return lessPortRule(out[i], out[j]) })
	return out
}

// buildDomainIndex builds the learner's index from both persisted domain
// rule lists.
func buildDomainIndex(rules []DomainRule, portRules []DomainPortRule) *domainRuleSet {
	rs := buildDomainRuleSetFromPersisted(rules)
	rs.portRules = buildDomainPortRuleSet(portRules)
	return rs
}

// portRulesFor returns the port rules a learned answer for qname installs.
func (rs *domainRuleSet) portRulesFor(qname string) []portRule {
	if rs == nil {
		return nil
	}
	return rs.portRules.lookup(qname)
}

// matches reports whether any domain rule, plain/L7 or port, covers qname.
func (rs *domainRuleSet) matches(qname string) bool {
	return rs.lookup(qname) != nil || len(rs.portRulesFor(qname)) > 0
}

// stampPortRulesGeneration records the generation the snapshot's port rules
// are current at (see PolicySnapshot.PortRulesGeneration).
func stampPortRulesGeneration(s *PolicySnapshot) {
	if hasPortRules(s) {
		s.PortRulesGeneration = s.Generation
		return
	}
	s.PortRulesGeneration = 0
}

// appendPortRuleTracking adds a dns_allow_v2 tracking entry for each
// port-ruled domain that has no plain/L7 entry of its own, so its queries are
// tracked and their answers reach the learner.
func appendPortRuleTracking(entries []dnsMirrorEntry, rules []DomainPortRule) []dnsMirrorEntry {
	if len(rules) == 0 {
		return entries
	}
	have := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		have[string(e.Key)] = struct{}{}
	}
	for _, r := range rules {
		key, value, err := dnsAllowRuleForDomain(r.Domain, netPolicyFlagPortRule, nil)
		if err != nil {
			continue
		}
		kb := dnsAllowKeyBytes(key)
		if _, ok := have[string(kb)]; ok {
			continue
		}
		have[string(kb)] = struct{}{}
		entries = append(entries, dnsMirrorEntry{Key: kb, Domain: r.Domain, Flags: value.Flags})
	}
	return entries
}
