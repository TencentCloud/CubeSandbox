// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package globalegress implements the platform-wide global egress policy task
// domain: validating a desired spec and rewriting the common.global_egress_policy
// block inside cubelet dynamicconf/conf.yaml while preserving unrelated sections
// and comments byte-for-byte.
package globalegress

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/goccy/go-yaml"
)

const maxPolicyEntries = 512

// ErrValidation marks spec rejections (a control-plane decision), distinct
// from node-side I/O failures that should surface as 5xx.
var ErrValidation = errors.New("global egress spec validation failed")

// Spec is the desired cluster-wide global egress policy carried on push/pull.
type Spec struct {
	DenyOut             []string  `json:"deny_out"`
	AllowOut            []string  `json:"allow_out"`
	AutoAllowDefaultDNS bool      `json:"auto_allow_default_dns"`
	AutoDenyNodeLocal   bool      `json:"auto_deny_node_local"`
	UpdatedAt           time.Time `json:"updated_at,omitempty"`
}

// Normalized returns a copy of s with sorted, deduplicated canonical entries.
func (s *Spec) Normalized() (*Spec, error) {
	if s == nil {
		return nil, fmt.Errorf("%w: spec is nil", ErrValidation)
	}
	if len(s.DenyOut) > maxPolicyEntries {
		return nil, fmt.Errorf("%w: deny_out exceeds max entries (%d)", ErrValidation, maxPolicyEntries)
	}
	if len(s.AllowOut) > maxPolicyEntries {
		return nil, fmt.Errorf("%w: allow_out exceeds max entries (%d)", ErrValidation, maxPolicyEntries)
	}

	denySet := make(map[string]struct{}, len(s.DenyOut))
	for _, raw := range s.DenyOut {
		c, err := validateDenyTarget(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: deny_out %q: %v", ErrValidation, raw, err)
		}
		denySet[c] = struct{}{}
	}
	deny := make([]string, 0, len(denySet))
	for c := range denySet {
		deny = append(deny, c)
	}
	sort.Strings(deny)

	allowSet := make(map[string]struct{}, len(s.AllowOut))
	for _, raw := range s.AllowOut {
		c, err := validateAllowTarget(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: allow_out %q: %v", ErrValidation, raw, err)
		}
		allowSet[c] = struct{}{}
	}
	allow := make([]string, 0, len(allowSet))
	for c := range allowSet {
		allow = append(allow, c)
	}
	sort.Strings(allow)

	return &Spec{
		DenyOut:             deny,
		AllowOut:            allow,
		AutoAllowDefaultDNS: s.AutoAllowDefaultDNS,
		AutoDenyNodeLocal:   s.AutoDenyNodeLocal,
		UpdatedAt:           s.UpdatedAt,
	}, nil
}

// Validate checks every entry in s against the CubeVS LPM policy syntax.
func (s *Spec) Validate() error {
	_, err := s.Normalized()
	return err
}

func validateDenyTarget(raw string) (string, error) {
	t := strings.TrimSpace(raw)
	if t == "" {
		return "", fmt.Errorf("empty CIDR")
	}
	if strings.Contains(t, ":") {
		return "", fmt.Errorf("must be a strict IPv4 CIDR")
	}
	ip, ipNet, err := net.ParseCIDR(t)
	if err != nil {
		return "", fmt.Errorf("must be a strict IPv4 CIDR")
	}
	_, bits := ipNet.Mask.Size()
	if ip.To4() == nil || bits != 32 {
		return "", fmt.Errorf("must be a strict IPv4 CIDR")
	}
	return ipNet.String(), nil
}

func parseCanonicalPort(s string) (uint16, bool) {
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

func validateAllowTarget(raw string) (string, error) {
	t := strings.TrimSpace(raw)
	if t == "" {
		return "", fmt.Errorf("empty target")
	}
	if strings.Contains(t, ":") {
		parts := strings.Split(t, ":")
		switch len(parts) {
		case 2:
			if !strings.EqualFold(parts[1], "icmp") {
				return "", fmt.Errorf("2-part target must use :icmp")
			}
			ip4, err := parseHostIPv4(parts[0])
			if err != nil {
				return "", err
			}
			return ip4 + ":icmp", nil
		case 3:
			ip4, err := parseHostIPv4(parts[0])
			if err != nil {
				return "", err
			}
			port, ok := parseCanonicalPort(parts[1])
			if !ok {
				return "", fmt.Errorf("port must be a canonical decimal number in 1..65535")
			}
			proto := strings.ToLower(parts[2])
			if proto != "tcp" && proto != "udp" {
				return "", fmt.Errorf("protocol must be tcp or udp")
			}
			return fmt.Sprintf("%s:%d:%s", ip4, port, proto), nil
		default:
			return "", fmt.Errorf("invalid port-scoped IPv4 target")
		}
	}
	canonical, err := validateDenyTarget(t)
	if err != nil {
		return "", err
	}
	if strings.HasSuffix(canonical, "/0") {
		return "", fmt.Errorf("/0 CIDR is not allowed in global allow_out")
	}
	return canonical, nil
}

func parseHostIPv4(raw string) (string, error) {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.Contains(raw, ":") {
		return "", fmt.Errorf("invalid IPv4 host %q", raw)
	}
	if addr, prefix, ok := strings.Cut(raw, "/"); ok {
		ip := net.ParseIP(addr)
		if prefix != "32" || ip == nil || ip.To4() == nil || strings.Contains(addr, ":") {
			return "", fmt.Errorf("port-scoped target requires /32 IPv4 host, got %q", raw)
		}
		return ip.To4().String(), nil
	}
	ip := net.ParseIP(raw)
	if ip == nil || ip.To4() == nil {
		return "", fmt.Errorf("invalid IPv4 address %q", raw)
	}
	return ip.To4().String(), nil
}

type parsedYAMLPolicy struct {
	DenyOut             *[]string `yaml:"deny_out"`
	AllowOut            []string  `yaml:"allow_out"`
	AutoAllowDefaultDNS *bool     `yaml:"auto_allow_default_dns"`
	AutoDenyNodeLocal   *bool     `yaml:"auto_deny_node_local"`
}

// Effective parses common.global_egress_policy from dynamicconf content.
// Returns (nil, nil) if the subsection is absent.
func Effective(content string) (*Spec, error) {
	var doc struct {
		Common struct {
			GlobalEgressPolicy *parsedYAMLPolicy `yaml:"global_egress_policy"`
		} `yaml:"common"`
	}
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		return nil, fmt.Errorf("parse dynamicconf: %w", err)
	}
	p := doc.Common.GlobalEgressPolicy
	if p == nil || p.DenyOut == nil || p.AutoAllowDefaultDNS == nil || p.AutoDenyNodeLocal == nil {
		return nil, nil
	}
	raw := &Spec{
		DenyOut:             append([]string(nil), (*p.DenyOut)...),
		AllowOut:            append([]string(nil), p.AllowOut...),
		AutoAllowDefaultDNS: *p.AutoAllowDefaultDNS,
		AutoDenyNodeLocal:   *p.AutoDenyNodeLocal,
	}
	return raw.Normalized()
}

// Matches reports whether common.global_egress_policy in content already equals
// spec (making an apply a no-op).
func Matches(content string, spec *Spec) (bool, error) {
	want, err := spec.Normalized()
	if err != nil {
		return false, err
	}
	return matchesNormalized(content, want)
}

func matchesNormalized(content string, want *Spec) (bool, error) {
	got, err := Effective(content)
	if err != nil {
		// If the YAML document itself is valid but the existing
		// global_egress_policy subsection contains invalid entries (e.g. a
		// manual typo), treat it as non-matching so mergeNormalized can
		// self-heal the file instead of deadlocking push/reconcile forever.
		if errors.Is(err, ErrValidation) {
			return false, nil
		}
		return false, err
	}
	if got == nil {
		return false, nil
	}
	return got.AutoAllowDefaultDNS == want.AutoAllowDefaultDNS &&
		got.AutoDenyNodeLocal == want.AutoDenyNodeLocal &&
		slices.Equal(got.DenyOut, want.DenyOut) &&
		slices.Equal(got.AllowOut, want.AllowOut), nil
}

// Merge rewrites or inserts common.global_egress_policy inside dynamicconf
// content while leaving all other sections and comments untouched.
func Merge(content string, spec *Spec) (string, error) {
	norm, err := spec.Normalized()
	if err != nil {
		return "", err
	}
	return mergeNormalized(content, norm)
}

func mergeNormalized(content string, norm *Spec) (string, error) {
	lines := strings.Split(content, "\n")

	commonIdx := findSectionKey(lines, 0, "", "common")
	if commonIdx < 0 {
		return "", fmt.Errorf("dynamicconf has no top-level common section")
	}
	// Expand inline empty mapping "common: {}" so child keys can be inserted.
	if val := valueAfterColon(lines[commonIdx]); val == "{}" {
		lines[commonIdx] = "common:"
	}

	// Determine the bounds of the top-level common section.
	commonEnd := len(lines)
	for i := commonIdx + 1; i < len(lines); i++ {
		if leadingSpaces(lines[i]) == 0 && isKeyLine(lines[i], "") {
			commonEnd = i
			break
		}
	}

	// Detect existing child indentation under common: (default 2 spaces).
	childIndent := 2
	for i := commonIdx + 1; i < commonEnd; i++ {
		if isKeyLine(lines[i], "") && leadingSpaces(lines[i]) > 0 {
			childIndent = leadingSpaces(lines[i])
			break
		}
	}

	// Locate existing global_egress_policy key directly inside common:.
	subIdx := -1
	for i := commonIdx + 1; i < commonEnd; i++ {
		if isKeyLine(lines[i], "") && leadingSpaces(lines[i]) == childIndent && keyOfLine(lines[i], "") == "global_egress_policy" {
			subIdx = i
			break
		}
	}

	block := renderBlock(norm, childIndent)

	var out []string
	if subIdx >= 0 {
		subEnd := commonEnd
		for i := subIdx + 1; i < commonEnd; i++ {
			if isKeyLine(lines[i], "") && leadingSpaces(lines[i]) <= childIndent {
				subEnd = i
				break
			}
		}
		// Keep trailing blank lines and comments belonging to the following
		// sibling key or top-level section outside the replaced block.
		for subEnd > subIdx+1 && isTrailingBlankOrAdjacentComment(lines[subEnd-1], childIndent) {
			subEnd--
		}
		out = make([]string, 0, len(lines)-(subEnd-subIdx)+len(block))
		out = append(out, lines[:subIdx]...)
		out = append(out, block...)
		out = append(out, lines[subEnd:]...)
	} else {
		// Insert at the end of common:, right before trailing blank lines or
		// top-level section header comments preceding the next section.
		insertAt := commonEnd
		for insertAt > commonIdx+1 && isTrailingBlankOrAdjacentComment(lines[insertAt-1], 0) {
			insertAt--
		}
		out = make([]string, 0, len(lines)+len(block))
		out = append(out, lines[:insertAt]...)
		out = append(out, block...)
		out = append(out, lines[insertAt:]...)
	}

	merged := strings.Join(out, "\n")
	ok, err := matchesNormalized(merged, norm)
	if err != nil {
		return "", fmt.Errorf("merged dynamicconf does not parse: %w", err)
	}
	if !ok {
		return "", fmt.Errorf("merged dynamicconf does not carry global_egress_policy values")
	}
	return merged, nil
}

func isTrailingBlankOrAdjacentComment(line string, maxCommentIndent int) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return true
	}
	return strings.HasPrefix(trimmed, "#") && leadingSpaces(line) <= maxCommentIndent
}

func valueAfterColon(line string) string {
	idx := strings.Index(line, ":")
	if idx < 0 {
		return ""
	}
	rest := line[idx+1:]
	if c := strings.Index(rest, "#"); c >= 0 {
		rest = rest[:c]
	}
	return strings.TrimSpace(rest)
}

func renderBlock(spec *Spec, indentSpaces int) []string {
	p0 := strings.Repeat(" ", indentSpaces)
	p1 := p0 + "  "
	p2 := p1 + "  "
	lines := []string{p0 + "global_egress_policy:"}
	if len(spec.DenyOut) == 0 {
		lines = append(lines, p1+"deny_out: []")
	} else {
		lines = append(lines, p1+"deny_out:")
		for _, item := range spec.DenyOut {
			lines = append(lines, fmt.Sprintf("%s- %q", p2, item))
		}
	}
	if len(spec.AllowOut) == 0 {
		lines = append(lines, p1+"allow_out: []")
	} else {
		lines = append(lines, p1+"allow_out:")
		for _, item := range spec.AllowOut {
			lines = append(lines, fmt.Sprintf("%s- %q", p2, item))
		}
	}
	lines = append(lines, fmt.Sprintf("%sauto_allow_default_dns: %t", p1, spec.AutoAllowDefaultDNS))
	lines = append(lines, fmt.Sprintf("%sauto_deny_node_local: %t", p1, spec.AutoDenyNodeLocal))
	return lines
}

func findSectionKey(lines []string, from int, indent, name string) int {
	for i := from; i < len(lines); i++ {
		if leadingSpaces(lines[i]) == len(indent) &&
			isKeyLine(lines[i], indent) &&
			keyOfLine(lines[i], indent) == name {
			return i
		}
	}
	return -1
}

func leadingSpaces(s string) int {
	return len(s) - len(strings.TrimLeft(s, " "))
}

func isKeyLine(line, indent string) bool {
	if indent != "" && !strings.HasPrefix(line, indent) {
		return false
	}
	if indent != "" && strings.HasPrefix(strings.TrimPrefix(line, indent), " ") {
		return false
	}
	trimmed := strings.TrimSpace(strings.TrimPrefix(line, indent))
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "-") {
		return false
	}
	return strings.Contains(trimmed, ":")
}

func keyOfLine(line, indent string) string {
	trimmed := strings.TrimSpace(strings.TrimPrefix(line, indent))
	if i := strings.Index(trimmed, ":"); i > 0 {
		return strings.TrimSpace(trimmed[:i])
	}
	return ""
}
