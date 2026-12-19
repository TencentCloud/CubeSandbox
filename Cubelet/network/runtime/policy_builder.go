// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package runtime

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs/globalegress"
	"github.com/tencentcloud/CubeSandbox/Cubelet/network/runtime/cubeegress"
)

// cloneCubeNetworkConfig deep-copies the request policy before it is stored in
// managedState. Callers may reuse or mutate their request object after
// EnsureNetwork returns, so the runtime must own an immutable copy.
func cloneCubeNetworkConfig(in *CubeNetworkConfig) *CubeNetworkConfig {
	if in == nil {
		return nil
	}
	out := &CubeNetworkConfig{
		AllowOut: append([]string(nil), in.AllowOut...),
		DenyOut:  append([]string(nil), in.DenyOut...),
		Rules:    cloneEgressRules(in.Rules),
	}
	if in.AllowInternetAccess != nil {
		v := *in.AllowInternetAccess
		out.AllowInternetAccess = &v
	}
	return out
}

// cloneEgressRules deep-copies the nested L7 rule tree and drops nil rule or
// injection entries so downstream renderers can iterate safely.
func cloneEgressRules(in []*EgressRule) []*EgressRule {
	if len(in) == 0 {
		return nil
	}
	out := make([]*EgressRule, 0, len(in))
	for _, r := range in {
		if r == nil {
			continue
		}
		cp := &EgressRule{Name: r.Name}
		if r.Match != nil {
			match := *r.Match
			match.Method = append([]string(nil), r.Match.Method...)
			// The pointer fields must be deep-copied too: a shallow struct copy
			// would alias the caller's request, so a later mutation of the
			// request would leak into the stored (supposedly immutable) copy.
			match.SNI = cloneStringPtr(r.Match.SNI)
			match.Host = cloneStringPtr(r.Match.Host)
			match.Path = cloneStringPtr(r.Match.Path)
			match.Scheme = cloneStringPtr(r.Match.Scheme)
			match.Port = cloneIntPtr(r.Match.Port)
			cp.Match = &match
		}
		if r.Action != nil {
			action := &EgressRuleAction{Allow: r.Action.Allow}
			if r.Action.Audit != nil {
				audit := *r.Action.Audit
				action.Audit = &audit
			}
			if len(r.Action.Inject) > 0 {
				action.Inject = make([]*EgressRuleInject, 0, len(r.Action.Inject))
				for _, inj := range r.Action.Inject {
					if inj == nil {
						continue
					}
					injCopy := *inj
					if inj.Format != nil {
						format := *inj.Format
						injCopy.Format = &format
					}
					action.Inject = append(action.Inject, &injCopy)
				}
			}
			cp.Action = action
		}
		out = append(out, cp)
	}
	return out
}

// cloneStringPtr returns a copy of a *string, or nil. Mirrors the CubeMaster
// helper of the same name (pkg/service/sandbox/types/types.go).
func cloneStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// cloneIntPtr returns a copy of a *int, or nil. Mirrors the CubeMaster helper
// of the same name (pkg/service/sandbox/types/types.go).
func cloneIntPtr(value *int) *int {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// formatCubeNetworkConfig renders a compact log-only view of the policy. It
// deliberately avoids dumping full L7 rule bodies, which may contain secrets in
// header-injection rules.
func formatCubeNetworkConfig(in *CubeNetworkConfig) string {
	if in == nil {
		return "allow_internet_access=default(true) allow_out=[] deny_out=[] rules=0"
	}
	allowInternetAccess := "default(true)"
	if in.AllowInternetAccess != nil {
		allowInternetAccess = fmt.Sprintf("%t", *in.AllowInternetAccess)
	}
	return fmt.Sprintf("allow_internet_access=%s allow_out=%v deny_out=%v rules=%d", allowInternetAccess, in.AllowOut, in.DenyOut, len(in.Rules))
}

// WithDNSResolverAllowOut copies the caller policy and grants resolver
// access only for domain targets. Creation and replacement share this path.
func WithDNSResolverAllowOut(in *CubeNetworkConfig, resolverCIDRs []string) *CubeNetworkConfig {
	cfg := cloneCubeNetworkConfig(in)
	if cfg == nil || len(resolverCIDRs) == 0 || !needsDNSResolution(cfg) {
		return cfg
	}
	for _, target := range ResolverAllowOutTargets(resolverCIDRs) {
		if !slices.Contains(cfg.AllowOut, target) {
			cfg.AllowOut = append(cfg.AllowOut, target)
		}
	}
	return cfg
}

// ResolverAllowOutTargets grants only UDP and TCP port 53 on each IPv4 resolver.
func ResolverAllowOutTargets(resolverCIDRs []string) []string {
	out := make([]string, 0, 2*len(resolverCIDRs))
	for _, cidr := range resolverCIDRs {
		addr := strings.TrimSuffix(strings.TrimSpace(cidr), "/32")
		ip := net.ParseIP(addr)
		if ip == nil || ip.To4() == nil {
			continue
		}
		out = append(out, ip.To4().String()+":53:udp", ip.To4().String()+":53:tcp")
	}
	return out
}

// Resolver grants follow domain targets, including scoped domains and catch-all rules.
func needsDNSResolution(cfg *CubeNetworkConfig) bool {
	if slices.ContainsFunc(cfg.AllowOut, cubevs.IsAllowOutDomainTarget) {
		return true
	}
	for _, r := range cfg.Rules {
		if r != nil && matchIsCatchAll(r.Match) {
			return true
		}
	}
	targets, err := extractL7AllowOutTargetsFromRules(cfg.Rules)
	return err == nil && slices.ContainsFunc(targets, func(t cubevs.L7Target) bool {
		return cubevs.IsAllowOutDomainTarget(t.Host)
	})
}

func isCatchAllToken(raw string) bool {
	return strings.TrimSuffix(strings.TrimSpace(raw), ".") == "*"
}

func reservedSteeringIP(raw string) bool {
	host, _, _ := strings.Cut(strings.TrimSpace(raw), ":")
	return host == "0.0.0.0" || host == "0.0.0.0/32"
}

type allowOutDomainSpec struct {
	raw    string
	domain string
	port   uint16
	scheme uint8
}

func splitAllowOutDomainsAndIPs(allowOut []string) (ipTargets []string, domains []allowOutDomainSpec, err error) {
	for _, raw := range allowOut {
		if reservedSteeringIP(raw) {
			return nil, nil, fmt.Errorf("allow_out target %q: exact 0.0.0.0 is reserved for L7 steering", raw)
		}
		dom, port, scheme, isDom, perr := cubevs.ParseAllowOutDomainTarget(raw)
		if perr != nil {
			return nil, nil, perr
		}
		if isDom {
			domains = append(domains, allowOutDomainSpec{
				raw:    raw,
				domain: dom,
				port:   port,
				scheme: scheme,
			})
		} else {
			ipTargets = append(ipTargets, raw)
		}
	}
	return ipTargets, domains, nil
}

func ruleEffectivePorts(match *EgressRuleMatch) ([]cubevs.L7Port, error) {
	if match == nil {
		match = &EgressRuleMatch{}
	}
	port, scheme, err := extractL7PortScheme(match)
	if err != nil {
		return nil, err
	}
	if port == 0 && scheme == cubevs.L7SchemeNone {
		return []cubevs.L7Port{
			{Port: 80, Scheme: cubevs.L7SchemeHTTP},
			{Port: 443, Scheme: cubevs.L7SchemeHTTPS},
		}, nil
	}
	return []cubevs.L7Port{{Port: port, Scheme: scheme}}, nil
}

// Check both identities before catch-all projection. A wildcard on one field
// must not hide an incompatible constraint on the other.
func validateMatchTargets(host, sni, scheme *string) (ipHost bool, err error) {
	http := scheme != nil && strings.EqualFold(strings.TrimSpace(*scheme), "http")
	if sni != nil {
		if http {
			return false, errors.New("match.sni is not allowed with scheme=http")
		}
		if *sni != strings.TrimSpace(*sni) || !validProxyDomain(*sni) {
			return false, errors.New("match.sni must be a domain or wildcard, not an IP address")
		}
	}
	if host == nil {
		return false, nil
	}
	if *host == strings.TrimSpace(*host) && validProxyDomain(*host) {
		return false, nil
	}
	ip, err := netip.ParseAddr(strings.TrimSuffix(*host, "/32"))
	if err != nil || !ip.Is4() {
		return false, errors.New("match.host must be a domain, wildcard or single IPv4 address")
	}
	if ip.IsUnspecified() {
		return false, errors.New("exact 0.0.0.0 is reserved for L7 steering")
	}
	if !http {
		return false, errors.New("IP match.host requires explicit scheme=http")
	}
	return true, nil
}

func validateRuleTargets(i int, r *EgressRule) (bool, error) {
	m := r.Match
	if m == nil {
		return false, nil
	}
	host := m.Host
	if host != nil {
		// toEgressInput checks the suffix against the effective port.
		name, _, _ := strings.Cut(*host, ":")
		host = &name
	}
	ipHost, err := validateMatchTargets(host, m.SNI, m.Scheme)
	if err != nil {
		return false, fmt.Errorf("network.rules[%d] %q: %w", i, r.Name, err)
	}
	return ipHost, nil
}

// extractL7SteerPorts computes the deduplicated per-sandbox static L7 steering
// table. Specific IP targets participate in scheme validation but do not
// cause interception of other addresses on the same port.
func extractL7SteerPorts(domains []allowOutDomainSpec, rules []*EgressRule) ([]cubevs.L7Port, error) {
	byPort := map[uint16]uint8{}
	wildcard := map[uint16]bool{}
	add := func(src string, port uint16, scheme uint8, steer bool) error {
		if steer {
			wildcard[port] = true
		}
		if existing, ok := byPort[port]; ok {
			if existing != scheme {
				return fmt.Errorf("%s: conflicting L7 scheme on port %d (%s vs %s)",
					src, port, l7SchemeName(existing), l7SchemeName(scheme))
			}
			return nil
		}
		byPort[port] = scheme
		return nil
	}

	for _, d := range domains {
		if d.port == 0 {
			if err := add(fmt.Sprintf("allow_out %q", d.raw), 80, cubevs.L7SchemeHTTP, true); err != nil {
				return nil, err
			}
			if err := add(fmt.Sprintf("allow_out %q", d.raw), 443, cubevs.L7SchemeHTTPS, true); err != nil {
				return nil, err
			}
		} else {
			if err := add(fmt.Sprintf("allow_out %q", d.raw), d.port, d.scheme, true); err != nil {
				return nil, err
			}
		}
	}

	for i, r := range rules {
		if r == nil {
			continue
		}
		ipHost, err := validateRuleTargets(i, r)
		if err != nil {
			return nil, err
		}
		ports, err := ruleEffectivePorts(r.Match)
		if err != nil {
			return nil, fmt.Errorf("network.rules[%d] %q: %w", i, r.Name, err)
		}
		for _, p := range ports {
			if err := add(fmt.Sprintf("network.rules[%d] %q", i, r.Name), p.Port, p.Scheme, !ipHost); err != nil {
				return nil, err
			}
		}
	}

	if len(wildcard) == 0 {
		return nil, nil
	}
	keys := make([]uint16, 0, len(wildcard))
	for port := range wildcard {
		keys = append(keys, port)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	out := make([]cubevs.L7Port, 0, len(keys))
	for _, port := range keys {
		out = append(out, cubevs.L7Port{Port: port, Scheme: byPort[port]})
	}
	return out, nil
}

func l7SchemeName(scheme uint8) string {
	switch scheme {
	case cubevs.L7SchemeHTTP:
		return "http"
	case cubevs.L7SchemeHTTPS:
		return "https"
	default:
		return fmt.Sprintf("unknown(%d)", scheme)
	}
}

// cubeVSTapRegistration translates a CubeNetworkConfig into the cubevs MVM
// options consumed by the eBPF datapath. IP allow_out stays on allow_out_v3.
// Domain allow_out and L7 rules steer by destination port through CubeEgress.
func cubeVSTapRegistration(cfg *CubeNetworkConfig) (cubevs.MVMOptions, error) {
	if cfg == nil {
		allowInternetAccess := true
		return cubevs.MVMOptions{AllowInternetAccess: &allowInternetAccess}, nil
	}
	opts := cubevs.MVMOptions{}
	if cfg.AllowInternetAccess != nil {
		v := *cfg.AllowInternetAccess
		opts.AllowInternetAccess = &v
	} else {
		allowInternetAccess := true
		opts.AllowInternetAccess = &allowInternetAccess
	}

	ipAllowOut, allowDomains, err := splitAllowOutDomainsAndIPs(cfg.AllowOut)
	if err != nil {
		return cubevs.MVMOptions{}, err
	}
	if len(ipAllowOut) > 0 {
		opts.AllowOut = &ipAllowOut
	}

	l7AllowOut, err := extractL7AllowOutTargetsFromRules(cfg.Rules)
	if err != nil {
		return cubevs.MVMOptions{}, err
	}
	if len(l7AllowOut) > 0 {
		opts.L7AllowOut = &l7AllowOut
	}

	steerPorts, err := extractL7SteerPorts(allowDomains, cfg.Rules)
	if err != nil {
		return cubevs.MVMOptions{}, err
	}
	if len(steerPorts) > 0 {
		opts.L7SteerPorts = &steerPorts
	}

	if len(cfg.DenyOut) > 0 {
		denyOut := append([]string(nil), cfg.DenyOut...)
		opts.DenyOut = &denyOut
	}
	return opts, nil
}

// Domain grants are independent of ordered network.rules. A bare domain
// covers exactly HTTP/80 and HTTPS/443, never arbitrary ports.
func domainGrants(domains []allowOutDomainSpec) []cubeegress.DomainGrant {
	seen := make(map[cubeegress.DomainGrant]bool)
	var out []cubeegress.DomainGrant
	add := func(domain string, port uint16, scheme uint8) {
		g := cubeegress.DomainGrant{Domain: domain, Port: port, Scheme: l7SchemeName(scheme)}
		if !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	for _, d := range domains {
		if d.port == 0 {
			add(d.domain, 80, cubevs.L7SchemeHTTP)
			add(d.domain, 443, cubevs.L7SchemeHTTPS)
		} else {
			add(d.domain, d.port, d.scheme)
		}
	}
	return out
}

// Only TCP can reach the proxy. CubeVS has already validated port syntax
// and limited scoped grants to a single IPv4 address.
func ipGrants(targets []string) ([]cubeegress.IPGrant, error) {
	var grants []cubeegress.IPGrant
	for _, raw := range targets {
		host, scoped, hasPort := strings.Cut(strings.TrimSpace(raw), ":")
		if !strings.Contains(host, "/") {
			host += "/32"
		}
		prefix, err := netip.ParsePrefix(host)
		if err != nil || !prefix.Addr().Is4() {
			return nil, fmt.Errorf("invalid IPv4 target %q", raw)
		}
		grant := cubeegress.IPGrant{CIDR: prefix.Masked().String(), Proto: "any"}
		if hasPort {
			port, proto, _ := strings.Cut(scoped, ":")
			if !strings.EqualFold(proto, "tcp") {
				continue
			}
			n, err := strconv.ParseUint(port, 10, 16)
			if err != nil || n == 0 || prefix.Bits() != 32 {
				return nil, fmt.Errorf("invalid TCP target %q", raw)
			}
			grant.Port, grant.Proto = uint16(n), "tcp"
		}
		grants = append(grants, grant)
	}
	return grants, nil
}

// extractL7AllowOutTargetsFromRules retains distinct per-host tuples for
// CubeVS, including exact IPv4 L7 entries. It never resolves DNS names.
func extractL7AllowOutTargetsFromRules(rules []*EgressRule) ([]cubevs.L7Target, error) {
	type key struct {
		host   string
		port   uint16
		scheme uint8
	}
	seen := make(map[key]struct{})
	targets := make([]cubevs.L7Target, 0, len(rules))
	add := func(host string, port uint16, scheme uint8) {
		k := key{host, port, scheme}
		if _, exists := seen[k]; exists {
			return
		}
		seen[k] = struct{}{}
		targets = append(targets, cubevs.L7Target{Host: host, Port: port, Scheme: scheme})
	}

	for i, rule := range rules {
		if rule == nil || rule.Match == nil {
			continue
		}
		if _, err := validateRuleTargets(i, rule); err != nil {
			return nil, err
		}
		port, scheme, err := extractL7PortScheme(rule.Match)
		if err != nil {
			return nil, fmt.Errorf("network.rules[%d] %q: %w", i, rule.Name, err)
		}
		// A "*" host or SNI is a catch-all, not a per-name target.
		// The other field on the same rule is not extracted either.
		if matchIsCatchAll(rule.Match) {
			continue
		}
		// A rule carrying both SNI and Host projects BOTH as L7 targets (SNI
		// first, then Host), not Host alone.
		for _, target := range []*string{rule.Match.SNI, rule.Match.Host} {
			if target != nil {
				host, _, _ := strings.Cut(*target, ":")
				add(strings.ToLower(strings.TrimSuffix(host, ".")), port, scheme)
			}
		}
	}
	return targets, nil
}

func matchIsCatchAll(match *EgressRuleMatch) bool {
	if match == nil {
		return false
	}
	if match.SNI != nil && isCatchAllToken(*match.SNI) {
		return true
	}
	if match.Host == nil {
		return false
	}
	// Host may carry a port; the proxy matches the name alone.
	host, _, _ := strings.Cut(*match.Host, ":")
	return isCatchAllToken(host)
}

// extractL7PortScheme reads Match.Port + Match.Scheme and normalises them into
// cubevs.L7Target's numeric representation.
//
//   - Port set, Scheme nil → invalid (port without scheme cannot decide the
//     nginx listener); reject.
//   - Port nil, Scheme set  → fill in the scheme's default port (http → 80,
//     https → 443).
//   - Port set, Scheme set  → port-scoped feature: exact tuple.
//   - Both nil              → legacy: buildL7Plan expands to
//     {80/http, 443/https}.
//
// Any recognised, non-empty Scheme string is normalised to lowercase and
// stripped of surrounding whitespace before comparison — the wire form is
// case-insensitive.
func extractL7PortScheme(match *EgressRuleMatch) (uint16, uint8, error) {
	if match.Port == nil && match.Scheme == nil {
		// Legacy: buildL7Plan will expand to {80/http, 443/https}.
		return 0, cubevs.L7SchemeNone, nil
	}

	// Scheme presence guides port validation. Decode it first (nil is fine).
	var schemeValue uint8 = cubevs.L7SchemeNone
	if match.Scheme != nil {
		switch strings.ToLower(strings.TrimSpace(*match.Scheme)) {
		case "http":
			schemeValue = cubevs.L7SchemeHTTP
		case "https":
			schemeValue = cubevs.L7SchemeHTTPS
		default:
			return 0, 0, fmt.Errorf("scheme must be http or https, got %q", *match.Scheme)
		}
	}

	if match.Port == nil {
		// Scheme only → fill in scheme's canonical default port.
		return defaultPortForScheme(schemeValue), schemeValue, nil
	}

	if match.Scheme == nil {
		return 0, 0, errors.New("port requires scheme")
	}

	p := *match.Port
	if p <= 0 || p > 65535 {
		return 0, 0, fmt.Errorf("port must be in [1, 65535], got %d", p)
	}
	return uint16(p), schemeValue, nil
}

// defaultPortForScheme returns the conventional port for a bare scheme.
// http → 80, https → 443. Any other scheme value returns 0 (should never be
// reached: extractL7PortScheme rejects unknown schemes before calling this).
func defaultPortForScheme(scheme uint8) uint16 {
	switch scheme {
	case cubevs.L7SchemeHTTP:
		return 80
	case cubevs.L7SchemeHTTPS:
		return 443
	default:
		return 0
	}
}

// normalizeL7DomainTarget canonicalizes a DNS name or wildcard suffix for the
// eBPF-side allow list. Dotted-decimal strings are rejected here so malformed
// IPv4 values do not get treated as domains.
func normalizeL7DomainTarget(raw string) (string, bool) {
	domain := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
	if isDottedDecimalLikeL7Target(domain) || !isValidL7DomainName(domain) {
		return "", false
	}
	return domain, true
}

// isDottedDecimalLikeL7Target catches strings such as "999.1.2.3" so they are
// not accidentally accepted as domain names after net.ParseIP rejects them.
func isDottedDecimalLikeL7Target(target string) bool {
	parts := strings.Split(strings.TrimSuffix(target, "."), ".")
	if len(parts) != net.IPv4len {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, ch := range part {
			if ch < '0' || ch > '9' {
				return false
			}
		}
	}
	return true
}

// isValidL7DomainName validates the conservative subset supported by the
// datapath allow list: ordinary labels plus a single leading wildcard label.
func isValidL7DomainName(domain string) bool {
	if domain == "" || len(domain) >= 254 {
		return false
	}
	if strings.Contains(domain, "*") {
		if strings.Count(domain, "*") != 1 || !strings.HasPrefix(domain, "*.") || len(domain) <= len("*.") {
			return false
		}
		domain = domain[2:]
	}
	labels := strings.Split(domain, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 {
			return false
		}
		for i, ch := range label {
			isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')
			if !isAlphaNum && ch != '-' {
				return false
			}
			if ch == '-' && (i == 0 || i == len(label)-1) {
				return false
			}
		}
	}
	return true
}

// nonEmpty returns value unless it is empty, in which case fallback is used.
func nonEmpty(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

// cloneStringMap makes response metadata independent from the stored map.
func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// withOperatorAllowOut composes node-local IPv4 CIDR and port-scoped grants
// ("<ip>[/32]:<port>:tcp|udp", "<ip>[/32]:icmp") onto each sandbox policy at
// installation time. Keep these grants out of persisted caller policy so
// updates and reinstalls use the current list. Ordinary startup recovery
// leaves installed policies intact. If an L7 rule covers the same (ip, port, tcp)
// tuple, skip the redundant operator TCP port passthrough so CubeEgress L7
// interception retains precedence without triggering a port/L7 conflict error.
func withOperatorAllowOut(cfg *CubeNetworkConfig, targets []string) *CubeNetworkConfig {
	if len(targets) == 0 {
		return cfg
	}
	out := cloneCubeNetworkConfig(cfg)
	if out == nil {
		out = &CubeNetworkConfig{}
	}
	l7PortsByIP := map[string]map[uint16]struct{}{}
	if len(out.Rules) > 0 {
		if l7Targets, err := extractL7AllowOutTargetsFromRules(out.Rules); err == nil {
			for _, t := range l7Targets {
				ip := net.ParseIP(strings.TrimSuffix(t.Host, "/32"))
				if ip == nil || ip.To4() == nil {
					continue
				}
				ipStr := ip.To4().String()
				if l7PortsByIP[ipStr] == nil {
					l7PortsByIP[ipStr] = map[uint16]struct{}{}
				}
				l7PortsByIP[ipStr][t.Port] = struct{}{}
			}
		}
	}
	for _, raw := range targets {
		target := raw
		if parsed, err := globalegress.ParseAllowTarget(raw); err == nil {
			target = parsed.Canonical
			if parsed.PortScoped && parsed.Proto == globalegress.ProtoTCP {
				ipStr := net.IP(parsed.IP[:]).String()
				if _, shadowed := l7PortsByIP[ipStr][parsed.Port]; shadowed {
					continue
				}
			}
		}
		if !slices.Contains(out.AllowOut, target) {
			out.AllowOut = append(out.AllowOut, target)
		}
	}
	return out
}
