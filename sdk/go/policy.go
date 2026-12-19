// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// L7 egress policy types — host/path/SNI matching, audit, credential
// injection. They are pure data holders; matching happens server-side.
// The JSON tags emit the camelCase shape that nests under network.rules,
// so json.Marshal alone produces the same wire format as the Python SDK.

// Match holds rule match conditions. All fields are optional; an empty Match
// matches any request. Fields are AND-ed; Method values are OR-ed;
// sni/host/scheme are compared case-insensitively server-side.
// IPv4 Host values (including /32) require Scheme "http". SNI accepts
// domains and wildcards with Scheme "https" or no Scheme, never IPs.
//
// Port requires Scheme. Without Port, steering and allow rules use HTTP/80
// or HTTPS/443 (both if Scheme is omitted). A deny without Port also matches
// other ports already steered for that scheme, or all steered ports if Scheme
// is omitted. A Host port suffix does not replace Port: it requires Scheme
// and must equal Port or, if omitted, the scheme default.
// All rules and AllowOut domains sharing a port in one sandbox must agree
// on its scheme, even when the hosts differ.
//
// HTTPS without valid domain SNI is denied by default. It can pass through
// only if no rule covers that HTTPS port and a separate IP grant in AllowOut
// covers the original destination IP and TCP port.
type Match struct {
	SNI    string   `json:"sni,omitempty"`
	Host   string   `json:"host,omitempty"`
	Method []string `json:"method,omitempty"`
	Path   string   `json:"path,omitempty"`
	Scheme string   `json:"scheme,omitempty"`
	Port   int      `json:"port,omitempty"`
}

// validate checks rule targets and their port/scheme before the network round-trip.
func (m Match) validate() error {
	host, sni := targetHost(m.Host), targetHost(m.SNI)
	if host == "0.0.0.0" || sni == "0.0.0.0" {
		return fmt.Errorf("match.host and match.sni cannot target 0.0.0.0")
	}
	if !validMatchCIDR(m.Host) {
		return fmt.Errorf("match.host only supports single IPv4 /32 CIDRs, not subnets")
	}
	if strings.ContainsAny(m.SNI, ":/") || net.ParseIP(sni) != nil {
		return fmt.Errorf("match.sni must be a domain or wildcard, not an IP address or CIDR (including /32)")
	}
	var scheme string
	if m.Scheme != "" {
		scheme = strings.ToLower(strings.TrimSpace(m.Scheme))
		if scheme != "http" && scheme != "https" {
			return fmt.Errorf("match.scheme must be 'http' or 'https', got %q", m.Scheme)
		}
	}
	if m.Port != 0 {
		if m.Port < 1 || m.Port > 65535 {
			return fmt.Errorf("match.port must be in [1, 65535], got %d", m.Port)
		}
		if m.Scheme == "" {
			return fmt.Errorf("match.port requires match.scheme to be set")
		}
	}
	if !validMatchHostPort(m.Host, scheme, m.Port) {
		return fmt.Errorf("match.host port requires match.scheme and must equal match.port or its scheme default")
	}
	if scheme != "http" && net.ParseIP(host) != nil {
		return fmt.Errorf("IPv4 match.host requires explicit match.scheme 'http'")
	}
	if scheme == "http" && m.SNI != "" {
		return fmt.Errorf("match.sni cannot be used with match.scheme 'http'")
	}
	return nil
}

func validMatchCIDR(raw string) bool {
	addr, suffix, found := strings.Cut(strings.TrimSpace(raw), "/")
	if !found {
		return true
	}
	prefix, _, _ := strings.Cut(suffix, ":")
	return prefix == "32" && !strings.Contains(addr, ":") && net.ParseIP(addr) != nil
}

func validMatchHostPort(raw, scheme string, port int) bool {
	name, suffix, found := strings.Cut(raw, ":")
	if !found {
		return true
	}
	if name == "" {
		return false
	}
	if port != 0 {
		return suffix == strconv.Itoa(port)
	}
	return scheme == "http" && suffix == "80" || scheme == "https" && suffix == "443"
}

// normalized returns a copy with Scheme canonicalized (stripped, lowercased)
// so the wire form is consistent regardless of caller casing.
func (m Match) normalized() Match {
	m.Scheme = strings.ToLower(strings.TrimSpace(m.Scheme))
	return m
}

// Inject adds a credential header to allowed requests. HTTP sends injected
// credentials in cleartext. HTTPS injection requires TLS interception (MITM)
// and a Host matching the SNI. TLS passthrough never injects headers.
// Format defaults to "${SECRET}".
type Inject struct {
	Header string `json:"header"`
	Secret string `json:"secret"`
	Format string `json:"format,omitempty"`
}

func (i Inject) validate() error {
	if len(i.Secret) > secretMaxBytes {
		return fmt.Errorf("inject.secret exceeds %d bytes", secretMaxBytes)
	}
	return nil
}

// Render returns the final injected header value (preview helper).
func (i Inject) Render() string {
	format := i.Format
	if format == "" {
		format = "${SECRET}"
	}
	return strings.ReplaceAll(format, "${SECRET}", i.Secret)
}

// Action is a rule action. Allow permits optional credential injection;
// !Allow rejects the request with HTTP 403. Audit defaults to "metadata"
// server-side when empty.
type Action struct {
	Allow  bool     `json:"allow"`
	Inject []Inject `json:"inject,omitempty"`
	Audit  string   `json:"audit,omitempty"`
}

// Rule is one L7 egress rule. Name is a human-readable audit label.
type Rule struct {
	Name   string `json:"name"`
	Match  Match  `json:"match"`
	Action Action `json:"action"`
}

const (
	// secretMaxBytes matches e2b maxNetworkRuleHeaderValueLen and sits under
	// nginx's default large_client_header_buffers (8k).
	secretMaxBytes                = 2048
	denyAllIPv4CIDR               = "0.0.0.0/0"
	allowOutDomainRequiresDenyAll = "When specifying allowed domains in allow_out, you must disable public " +
		"outbound traffic or include '0.0.0.0/0' in deny_out to block all other traffic."
)

// buildNetworkPayload translates NetworkOptions into the API's camelCase
// network object, validating it the same way the server will. Shared by sandbox
// creation and Sandbox.UpdateNetwork so both accept identical input.
func buildNetworkPayload(opts NetworkOptions, internetAccessDisabled bool) (map[string]any, error) {
	// Mirror the server-side contract: domain allowOut requires either
	// allowInternetAccess=false or an explicit deny-all CIDR in denyOut.
	if err := validateAllowOutDomainsRequireDenyAll(opts.AllowOut, opts.DenyOut, internetAccessDisabled); err != nil {
		return nil, err
	}

	network := map[string]any{}
	if opts.AllowPublicTraffic != nil {
		network["allowPublicTraffic"] = *opts.AllowPublicTraffic
	}
	if opts.MaskRequestHost != nil {
		network["maskRequestHost"] = *opts.MaskRequestHost
	}
	if len(opts.AllowOut) > 0 {
		network["allowOut"] = opts.AllowOut
	}
	if len(opts.DenyOut) > 0 {
		network["denyOut"] = opts.DenyOut
	}
	if len(opts.Rules) > 0 {
		rules := make([]Rule, len(opts.Rules))
		for i, rule := range opts.Rules {
			if err := rule.Match.validate(); err != nil {
				return nil, fmt.Errorf("network.rules[%d] %q: %w", i, rule.Name, err)
			}
			for j, inj := range rule.Action.Inject {
				if err := inj.validate(); err != nil {
					return nil, fmt.Errorf("network.rules[%d] %q: inject[%d]: %w", i, rule.Name, j, err)
				}
			}
			rule.Match = rule.Match.normalized()
			rules[i] = rule
		}
		network["rules"] = rules
	}
	return network, nil
}

// targetHost strips port/protocol suffixes and /32 for single-address checks.
func targetHost(target string) string {
	host, _, _ := strings.Cut(target, ":")
	host = strings.TrimSpace(host)
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return strings.TrimRight(strings.TrimSuffix(host, "/32"), ".")
}

// validateAllowOutDomainsRequireDenyAll checks scoped targets and requires
// allowInternetAccess=false or 0.0.0.0/0 in denyOut for domain grants.
func validateAllowOutDomainsRequireDenyAll(allowOut, denyOut []string, defaultDenyAll bool) error {
	for _, target := range allowOut {
		if targetHost(target) == "0.0.0.0" {
			return badRequestError(fmt.Sprintf("invalid allow_out target '%s': cannot target 0.0.0.0", target))
		}
		if t := strings.TrimSpace(target); isPortScopedTarget(t) {
			if _, err := parsePortScopedTarget(t); err != nil {
				return err
			}
		}
	}
	for _, target := range denyOut {
		if t := strings.TrimSpace(target); isPortScopedTarget(t) {
			return badRequestError(fmt.Sprintf("invalid deny_out target '%s': deny_out does not support port-scoped targets", t))
		}
	}
	hasDomain := false
	for _, target := range allowOut {
		if isDomainAllowOutTarget(target) {
			hasDomain = true
			break
		}
	}
	if !hasDomain || defaultDenyAll {
		return nil
	}
	for _, target := range denyOut {
		if strings.TrimSpace(target) == denyAllIPv4CIDR {
			return nil
		}
	}
	return badRequestError(allowOutDomainRequiresDenyAll)
}

func badRequestError(message string) error {
	return &APIError{StatusCode: 400, Message: message, Kind: apiErrorKindAPI}
}

// isPortScopedTarget reports whether an allowOut entry uses the port-scoped
// syntax. IPv6 literals and CIDRs also contain ':' but are not port-scoped.
func isPortScopedTarget(target string) bool {
	addr, _, _ := strings.Cut(target, "/")
	isIPv6 := strings.Contains(addr, ":") && net.ParseIP(addr) != nil
	return strings.Contains(target, ":") && !isIPv6
}

// parsePortScopedTarget parses "<ip>:<port>:tcp|udp", "<ip>:icmp", or
// "<domain>:<port>:http|https" and returns the host.
func parsePortScopedTarget(target string) (string, error) {
	bad := func(reason string) error {
		return badRequestError(fmt.Sprintf("invalid allow_out target '%s': %s", target, reason))
	}
	const wantSyntax = "want <ip>:<port>:tcp|udp, <ip>:icmp, or <domain>:<port>:http|https"
	parts := strings.Split(target, ":")
	if len(parts) != 2 && len(parts) != 3 {
		return "", bad(wantSyntax)
	}

	host := parts[0]
	if addr, prefix, ok := strings.Cut(host, "/"); ok {
		// "<ip>/32" names the same single address; anything wider cannot carry a port.
		if ip := net.ParseIP(addr); prefix != "32" || ip == nil || ip.To4() == nil {
			return "", bad("a port-scoped target must be a single IPv4 address (optionally /32) or a domain, not a CIDR")
		}
		host = addr
	}
	isIP := false
	switch {
	case host == "":
		return "", bad("empty host")
	case net.ParseIP(host) != nil:
		if net.ParseIP(host).To4() == nil {
			return "", badRequestError("unsupported allow_out IP target: " + target)
		}
		isIP = true
	case isDottedDecimalLike(host):
		return "", badRequestError("unsupported allow_out IP target: " + target)
	case !isDomainAllowOutTarget(host):
		return "", badRequestError("invalid allow_out domain target: " + target)
	}

	if isIP {
		switch len(parts) {
		case 2:
			if !strings.EqualFold(parts[1], "icmp") {
				return "", bad("want <ip>:<port>:tcp, <ip>:<port>:udp or <ip>:icmp")
			}
			return host, nil
		case 3:
			switch proto := strings.ToLower(parts[2]); {
			case proto == "icmp":
				return "", bad("icmp takes no port, use <ip>:icmp")
			case proto != "tcp" && proto != "udp":
				return "", bad("IP port-scoped protocol must be tcp or udp")
			case !isCanonicalPort(parts[1]):
				return "", bad("port must be a decimal number in 1-65535")
			}
			return host, nil
		}
	}

	if len(parts) != 3 {
		return "", bad("domain port-scoped targets must be <domain>:<port>:http|https")
	}
	proto := strings.ToLower(parts[2])
	if proto != "http" && proto != "https" {
		return "", bad("domain port-scoped protocol must be http or https")
	}
	if !isCanonicalPort(parts[1]) {
		return "", bad("port must be a decimal number in 1-65535")
	}
	return host, nil
}

// isCanonicalPort accepts a decimal port in 1-65535 without a sign or leading zero.
func isCanonicalPort(s string) bool {
	if s == "" || len(s) > 5 || s[0] == '0' {
		return false
	}
	n := 0
	for _, ch := range s {
		if ch < '0' || ch > '9' {
			return false
		}
		n = n*10 + int(ch-'0')
	}
	return n <= 65535
}

// isDomainAllowOutTarget reports whether target is a DNS name (vs. an IP or
// CIDR), port-scoped ones included. "*." wildcards are accepted; bare IPs and
// dotted-decimal-like values are not domains.
func isDomainAllowOutTarget(target string) bool {
	target = strings.TrimSpace(target)
	if isPortScopedTarget(target) {
		host, err := parsePortScopedTarget(target)
		return err == nil && net.ParseIP(host) == nil
	}
	if target == "" || strings.Contains(target, "/") {
		return false
	}
	if net.ParseIP(target) != nil {
		return false
	}
	domain := strings.ToLower(strings.TrimRight(target, "."))
	if isDottedDecimalLike(domain) {
		return false
	}
	if strings.HasPrefix(domain, "*.") {
		domain = domain[2:]
	} else if strings.Contains(domain, "*") {
		return false
	}
	return isValidDNSDomainName(domain)
}

func isDottedDecimalLike(target string) bool {
	parts := strings.Split(strings.TrimRight(target, "."), ".")
	if len(parts) != 4 {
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

func isValidDNSDomainName(domain string) bool {
	if domain == "" || len(domain) >= 255 {
		return false
	}
	for _, label := range strings.Split(domain, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, ch := range label {
			if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-') {
				return false
			}
		}
	}
	return true
}
