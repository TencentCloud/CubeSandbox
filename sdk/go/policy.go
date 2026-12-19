// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"fmt"
	"net"
	"strings"
)

// L7 egress policy types — host/path/SNI matching, audit, credential
// injection. They are pure data holders; matching happens server-side.
// The JSON tags emit the camelCase shape that nests under network.rules,
// so json.Marshal alone produces the same wire format as the Python SDK.

// Match holds rule match conditions. All fields are optional; an empty Match
// matches any request. Fields are AND-ed; Method values are OR-ed;
// sni/host/scheme are compared case-insensitively server-side.
//
// Port + Scheme together drive which TCP port CubeEgress intercepts on the
// sandbox side. Both must be set together or both omitted:
//   - Both omitted → default set {80/http, 443/https} (backward compatible).
//   - Both set → CubeEgress intercepts only that (host, port, scheme) tuple.
//
// Every rule sharing the same (host, port) MUST agree on Scheme — a port can
// only route to one nginx listener. The server rejects the whole policy on
// mismatch.
type Match struct {
	SNI    string   `json:"sni,omitempty"`
	Host   string   `json:"host,omitempty"`
	Method []string `json:"method,omitempty"`
	Path   string   `json:"path,omitempty"`
	Scheme string   `json:"scheme,omitempty"`
	Port   int      `json:"port,omitempty"`
}

// validate checks the port/scheme pair, mirroring the Python and TypeScript
// SDKs and the CubeAPI/CubeMaster server-side contract: a set Port must be in
// [1, 65535] and must be paired with Scheme, and a set Scheme must be http or
// https (case-insensitive). Client-side validation catches typos before the
// network round-trip; the server rejects the same shapes.
func (m Match) validate() error {
	if m.Scheme != "" {
		scheme := strings.ToLower(strings.TrimSpace(m.Scheme))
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
	return nil
}

// normalized returns a copy with Scheme canonicalized (stripped, lowercased)
// so the wire form is consistent regardless of caller casing.
func (m Match) normalized() Match {
	m.Scheme = strings.ToLower(strings.TrimSpace(m.Scheme))
	return m
}

// Inject injects a credential header on an allowed HTTPS request whose
// SNI/Host matches (server-enforced). Format defaults to "${SECRET}".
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
	// Substitute only the first placeholder, matching CubeEgress
	// (`string.gsub(fmt, "%${SECRET}", escaped, 1)` in
	// CubeEgress/lua/access_phase.lua). Replacing every occurrence would
	// preview a credential the sandbox's upstream never receives.
	return strings.Replace(format, "${SECRET}", i.Secret, 1)
}

// Action is a rule action. Allow passes the request through (optionally
// injecting credentials); !Allow rejects it with HTTP 403. Audit defaults to
// "metadata" server-side when empty.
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

// validateAllowOutDomainsRequireDenyAll mirrors the current server contract.
// Port-scoped allowOut entries ("<host>:<port>:tcp", "<host>:<port>:udp",
// "<host>:icmp") must be well formed and denyOut takes none. Allowing specific
// domains (port-scoped ones included) is meaningful only when all other egress
// is denied, either by allowInternetAccess=false (defaultDenyAll) or by listing
// 0.0.0.0/0 in denyOut. Mirrors the Python and Node SDKs.
func validateAllowOutDomainsRequireDenyAll(allowOut, denyOut []string, defaultDenyAll bool) error {
	for _, target := range allowOut {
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

// parsePortScopedTarget parses "<host>:<port>:tcp|udp" or "<host>:icmp" and
// returns the host. Mirrors the server: a port requires tcp or udp, icmp takes
// no port, and the host is a single IPv4 address (optionally "<ip>/32") or a
// domain, not a CIDR.
func parsePortScopedTarget(target string) (string, error) {
	bad := func(reason string) error {
		return badRequestError(fmt.Sprintf("invalid allow_out target '%s': %s", target, reason))
	}
	const wantSyntax = "want <host>:<port>:tcp, <host>:<port>:udp or <host>:icmp"
	parts := strings.Split(target, ":")
	switch len(parts) {
	case 2:
		if !strings.EqualFold(parts[1], "icmp") {
			return "", bad(wantSyntax)
		}
	case 3:
		switch proto := strings.ToLower(parts[2]); {
		case proto == "icmp":
			return "", bad("icmp takes no port, use <host>:icmp")
		case proto != "tcp" && proto != "udp":
			return "", bad("protocol must be tcp or udp")
		case !isCanonicalPort(parts[1]):
			return "", bad("port must be a decimal number in 1-65535")
		}
	default:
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
	switch {
	case host == "":
		return "", bad("empty host")
	case net.ParseIP(host) != nil:
		if net.ParseIP(host).To4() == nil {
			return "", badRequestError("unsupported allow_out IP target: " + target)
		}
		return host, nil
	case isDottedDecimalLike(host):
		return "", badRequestError("unsupported allow_out IP target: " + target)
	case !isDomainAllowOutTarget(host):
		return "", badRequestError("invalid allow_out domain target: " + target)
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
