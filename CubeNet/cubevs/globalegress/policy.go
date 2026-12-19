// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package globalegress defines the shared, pure-Go data model, validation,
// and normalization for the node-local platform global egress policy shared
// by Cubelet and CubeNet/cubevs.
package globalegress

import (
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
)

const (
	// MaxKernelEntries is the kernel LPM map capacity for global_deny_out
	// (kept in sync with MAX_GLOBAL_POLICY_ENTRIES in cubevs.h).
	MaxKernelEntries = 4096

	// MaxUserEntries bounds operator-configured deny_out and operator_allow_out lists.
	MaxUserEntries = 512
)

// ErrValidation marks policy validation failures so callers can distinguish
// invalid specs from I/O errors.
var ErrValidation = errors.New("global egress policy validation failed")

// Proto represents the IP protocol encoded in a port-scoped allow target.
type Proto uint8

const (
	ProtoAny  Proto = 0
	ProtoICMP Proto = 1
	ProtoTCP  Proto = 6
	ProtoUDP  Proto = 17
)

// Spec is the normalized node-local global egress deny policy.
type Spec struct {
	DenyOut []string `json:"deny_out" yaml:"deny_out"`
}

// ParsedDenyTarget is a validated IPv4 CIDR entry for global_deny_out.
type ParsedDenyTarget struct {
	Canonical string
	IP        [4]byte
	PrefixLen uint8
}

// ParsedAllowTarget is a validated IPv4 CIDR or port-scoped entry for
// operator_allow_out.
type ParsedAllowTarget struct {
	Canonical  string
	IP         [4]byte
	PrefixLen  uint8
	PortScoped bool
	Port       uint16
	Proto      Proto
}

// ParseDenyTarget parses and validates a strict IPv4 CIDR target.
func ParseDenyTarget(raw string) (ParsedDenyTarget, error) {
	t := strings.TrimSpace(raw)
	if t == "" || strings.Contains(t, ":") {
		return ParsedDenyTarget{}, fmt.Errorf("%w: must be a strict IPv4 CIDR", ErrValidation)
	}
	ip, ipNet, err := net.ParseCIDR(t)
	if err != nil {
		return ParsedDenyTarget{}, fmt.Errorf("%w: must be a strict IPv4 CIDR: %v", ErrValidation, err)
	}
	ones, bits := ipNet.Mask.Size()
	ip4 := ipNet.IP.To4()
	if ip.To4() == nil || ip4 == nil || bits != 32 {
		return ParsedDenyTarget{}, fmt.Errorf("%w: must be a strict IPv4 CIDR", ErrValidation)
	}
	var out [4]byte
	copy(out[:], ip4)
	return ParsedDenyTarget{Canonical: ipNet.String(), IP: out, PrefixLen: uint8(ones)}, nil
}

// ValidateDenyTarget validates a strict IPv4 CIDR and returns its canonical form.
func ValidateDenyTarget(raw string) (string, error) {
	parsed, err := ParseDenyTarget(raw)
	if err != nil {
		return "", err
	}
	return parsed.Canonical, nil
}

// ParseAllowTarget validates an IPv4 CIDR or a port-scoped IPv4 target
// ("<ipv4>[/32]:<port>:tcp|udp" or "<ipv4>[/32]:icmp").
func ParseAllowTarget(raw string) (ParsedAllowTarget, error) {
	target, err := parseAllowTarget(raw)
	if target.PrefixLen == 32 && target.IP == [4]byte{} {
		return ParsedAllowTarget{}, fmt.Errorf("%w: 0.0.0.0 is reserved for L7 steering", ErrValidation)
	}
	return target, err
}

func parseAllowTarget(raw string) (ParsedAllowTarget, error) {
	t := strings.TrimSpace(raw)
	if t == "" {
		return ParsedAllowTarget{}, fmt.Errorf("%w: empty target", ErrValidation)
	}
	if strings.Contains(t, ":") {
		parts := strings.Split(t, ":")
		switch len(parts) {
		case 2:
			if !strings.EqualFold(parts[1], "icmp") {
				return ParsedAllowTarget{}, fmt.Errorf("%w: 2-part target must use :icmp", ErrValidation)
			}
			ip4, ipStr, err := parseHostIPv4(parts[0])
			if err != nil {
				return ParsedAllowTarget{}, err
			}
			return ParsedAllowTarget{Canonical: ipStr + ":icmp", IP: ip4, PrefixLen: 32, PortScoped: true, Proto: ProtoICMP}, nil
		case 3:
			ip4, ipStr, err := parseHostIPv4(parts[0])
			if err != nil {
				return ParsedAllowTarget{}, err
			}
			port, ok := parseCanonicalPort(parts[1])
			if !ok {
				return ParsedAllowTarget{}, fmt.Errorf("%w: port must be a canonical decimal number in 1..65535", ErrValidation)
			}
			var proto Proto
			var protoStr string
			switch strings.ToLower(parts[2]) {
			case "tcp":
				proto, protoStr = ProtoTCP, "tcp"
			case "udp":
				proto, protoStr = ProtoUDP, "udp"
			default:
				return ParsedAllowTarget{}, fmt.Errorf("%w: protocol must be tcp or udp", ErrValidation)
			}
			return ParsedAllowTarget{
				Canonical:  fmt.Sprintf("%s:%d:%s", ipStr, port, protoStr),
				IP:         ip4,
				PrefixLen:  32,
				PortScoped: true,
				Port:       port,
				Proto:      proto,
			}, nil
		default:
			return ParsedAllowTarget{}, fmt.Errorf("%w: invalid port-scoped IPv4 target", ErrValidation)
		}
	}

	deny, err := ParseDenyTarget(t)
	if err != nil {
		return ParsedAllowTarget{}, err
	}
	return ParsedAllowTarget{
		Canonical: deny.Canonical,
		IP:        deny.IP,
		PrefixLen: deny.PrefixLen,
		Proto:     ProtoAny,
	}, nil
}

// ValidateAllowTarget validates an operator_allow_out entry (IPv4 CIDR or
// port-scoped target) and returns its canonical string representation.
func ValidateAllowTarget(raw string) (string, error) {
	parsed, err := ParseAllowTarget(raw)
	if err != nil {
		return "", err
	}
	return parsed.Canonical, nil
}

func parseHostIPv4(raw string) ([4]byte, string, error) {
	var zero [4]byte
	if raw == "" || strings.TrimSpace(raw) != raw || strings.Contains(raw, ":") {
		return zero, "", fmt.Errorf("%w: invalid IPv4 host %q", ErrValidation, raw)
	}
	addr := raw
	if a, prefix, ok := strings.Cut(raw, "/"); ok {
		if prefix != "32" {
			return zero, "", fmt.Errorf("%w: port-scoped target requires /32 IPv4 host, got %q", ErrValidation, raw)
		}
		addr = a
	}
	ip := net.ParseIP(addr)
	ip4 := ip.To4()
	if ip == nil || ip4 == nil {
		return zero, "", fmt.Errorf("%w: invalid IPv4 address %q", ErrValidation, raw)
	}
	var out [4]byte
	copy(out[:], ip4)
	return out, ip4.String(), nil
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

func normalizeTargetList(field string, raw []string, validate func(string) (string, error)) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		c, err := validate(item)
		if err != nil {
			return nil, fmt.Errorf("%s %q: %w", field, item, err)
		}
		if _, dup := seen[c]; !dup {
			seen[c] = struct{}{}
			out = append(out, c)
		}
	}
	return out, nil
}

// NormalizeOperatorAllowOut counts distinct grants, as Cubelet does at startup.
func NormalizeOperatorAllowOut(raw []string) ([]string, error) {
	out, err := normalizeTargetList("operator_allow_out", raw, ValidateAllowTarget)
	if len(out) > MaxUserEntries {
		return nil, fmt.Errorf("%w: operator_allow_out exceeds max entries (%d)", ErrValidation, MaxUserEntries)
	}
	return out, err
}

// NormalizeSpec validates, deduplicates, and sorts a Spec.
func NormalizeSpec(in Spec) (Spec, error) {
	if len(in.DenyOut) > MaxUserEntries {
		return Spec{}, fmt.Errorf("%w: deny_out exceeds max entries (%d)", ErrValidation, MaxUserEntries)
	}
	deny, err := normalizeTargetList("deny_out", in.DenyOut, ValidateDenyTarget)
	if err != nil {
		return Spec{}, err
	}
	sort.Strings(deny)
	return Spec{
		DenyOut: deny,
	}, nil
}
