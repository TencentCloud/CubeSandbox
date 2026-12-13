// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package globalegress defines the shared, pure-Go data model, defaults,
// validation, normalization, and policy file codec for the platform-wide
// global egress policy across CubeOps, OpsAgent, Cubelet, and CubeNet.
package globalegress

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	// MaxKernelEntries is the kernel LPM map capacity for both global_allow_out
	// and global_deny_out (kept in sync with MAX_GLOBAL_POLICY_ENTRIES in cubevs.h).
	MaxKernelEntries = 4096

	// MaxUserEntries bounds operator-configured deny_out and allow_out lists.
	MaxUserEntries = 512

	// PolicyFileName is the dedicated policy file managed by OpsAgent and
	// watched by Cubelet inside the dynamicconf directory.
	PolicyFileName = "global-egress.json"
)

// ErrValidation marks policy validation failures so callers can distinguish
// invalid specs from I/O errors.
var ErrValidation = errors.New("global egress policy validation failed")

// DefaultDenyOutCIDRs is the built-in platform-wide egress denylist covering
// all 14 IANA RFC 6890 non-public IPv4 ranges (including RFC 5737).
var DefaultDenyOutCIDRs = []string{
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"224.0.0.0/4",
	"240.0.0.0/4",
}

// Proto represents the IP protocol encoded in a port-scoped global allow target.
type Proto uint8

const (
	ProtoAny  Proto = 0
	ProtoICMP Proto = 1
	ProtoTCP  Proto = 6
	ProtoUDP  Proto = 17
)

// Spec is the cluster-wide platform global egress policy specification.
type Spec struct {
	Enabled             bool      `json:"enabled"`
	DenyOut             []string  `json:"deny_out"`
	AllowOut            []string  `json:"allow_out"`
	AutoAllowDefaultDNS bool      `json:"auto_allow_default_dns"`
	AutoDenyNodeLocal   bool      `json:"auto_deny_node_local"`
	UpdatedAt           time.Time `json:"updated_at,omitempty"`
}

// SpecInput holds required pointer fields for strict JSON decoding (shared by
// global-egress.json and CubeOps full-replace PUT).
type SpecInput struct {
	Enabled             *bool      `json:"enabled"`
	DenyOut             *[]string  `json:"deny_out"`
	AllowOut            *[]string  `json:"allow_out"`
	AutoAllowDefaultDNS *bool      `json:"auto_allow_default_dns"`
	AutoDenyNodeLocal   *bool      `json:"auto_deny_node_local"`
	UpdatedAt           *time.Time `json:"updated_at,omitempty"`
}

// ValidateAndNormalize checks all required fields are present and normalizes the spec.
func (in *SpecInput) ValidateAndNormalize() (Spec, error) {
	if in == nil {
		return Spec{}, fmt.Errorf("%w: missing spec", ErrValidation)
	}
	if in.Enabled == nil {
		return Spec{}, fmt.Errorf("%w: enabled is required", ErrValidation)
	}
	if in.DenyOut == nil {
		return Spec{}, fmt.Errorf("%w: deny_out is required", ErrValidation)
	}
	if in.AllowOut == nil {
		return Spec{}, fmt.Errorf("%w: allow_out is required", ErrValidation)
	}
	if in.AutoAllowDefaultDNS == nil {
		return Spec{}, fmt.Errorf("%w: auto_allow_default_dns is required", ErrValidation)
	}
	if in.AutoDenyNodeLocal == nil {
		return Spec{}, fmt.Errorf("%w: auto_deny_node_local is required", ErrValidation)
	}
	var updatedAt time.Time
	if in.UpdatedAt != nil {
		updatedAt = *in.UpdatedAt
	}
	return NormalizeSpec(Spec{
		Enabled:             *in.Enabled,
		DenyOut:             *in.DenyOut,
		AllowOut:            *in.AllowOut,
		AutoAllowDefaultDNS: *in.AutoAllowDefaultDNS,
		AutoDenyNodeLocal:   *in.AutoDenyNodeLocal,
		UpdatedAt:           updatedAt,
	})
}

// PolicyFile is the on-disk envelope written atomically by OpsAgent and read
// by Cubelet from dynamicconf/global-egress.json.
type PolicyFile struct {
	Revision int64 `json:"revision"`
	Spec     Spec  `json:"spec"`
}

// ParsedDenyTarget is a validated IPv4 CIDR entry for global_deny_out.
type ParsedDenyTarget struct {
	Canonical string
	IP        [4]byte
	PrefixLen uint8
}

// ParsedAllowTarget is a validated IPv4 CIDR or port-scoped entry for
// global_allow_out / operator_allow_out.
type ParsedAllowTarget struct {
	Canonical  string
	IP         [4]byte
	PrefixLen  uint8
	PortScoped bool
	Port       uint16
	Proto      Proto
}

// DefaultSpec returns a fresh copy of the built-in default global egress spec.
// Enforcement is disabled by default (Enabled: false) so fresh installs let
// operators configure allow_out/deny_out exemptions before turning it on.
func DefaultSpec() Spec {
	deny := append([]string(nil), DefaultDenyOutCIDRs...)
	sort.Strings(deny)
	return Spec{
		Enabled:             false,
		DenyOut:             deny,
		AllowOut:            []string{},
		AutoAllowDefaultDNS: true,
		AutoDenyNodeLocal:   true,
	}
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

// ParseAllowTarget parses and validates a global_allow_out / operator_allow_out
// entry: either an IPv4 CIDR (excluding /0) or a port-scoped IPv4 target
// ("<ipv4>[/32]:<port>:tcp|udp" or "<ipv4>[/32]:icmp").
func ParseAllowTarget(raw string) (ParsedAllowTarget, error) {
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
	if deny.PrefixLen == 0 {
		return ParsedAllowTarget{}, fmt.Errorf("%w: /0 CIDR is not allowed in global allow_out", ErrValidation)
	}
	return ParsedAllowTarget{
		Canonical: deny.Canonical,
		IP:        deny.IP,
		PrefixLen: deny.PrefixLen,
		Proto:     ProtoAny,
	}, nil
}

// ValidateAllowTarget validates a global_allow_out / operator_allow_out entry
// and returns its canonical string representation.
func ValidateAllowTarget(raw string) (string, error) {
	parsed, err := ParseAllowTarget(raw)
	if err != nil {
		return "", err
	}
	return parsed.Canonical, nil
}

// ParseAllowTCPPort reports whether raw is a port-scoped TCP target
// ("<ipv4>[/32]:<port>:tcp") and returns its canonical IPv4 string and port.
func ParseAllowTCPPort(raw string) (string, uint16, bool) {
	parsed, err := ParseAllowTarget(raw)
	if err != nil || !parsed.PortScoped || parsed.Proto != ProtoTCP {
		return "", 0, false
	}
	return net.IPv4(parsed.IP[0], parsed.IP[1], parsed.IP[2], parsed.IP[3]).String(), parsed.Port, true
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
	if len(raw) > MaxUserEntries {
		return nil, fmt.Errorf("%w: %s exceeds max entries (%d)", ErrValidation, field, MaxUserEntries)
	}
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
	sort.Strings(out)
	return out, nil
}

// NormalizeSpec validates, deduplicates, and sorts a Spec.
func NormalizeSpec(in Spec) (Spec, error) {
	deny, err := normalizeTargetList("deny_out", in.DenyOut, ValidateDenyTarget)
	if err != nil {
		return Spec{}, err
	}
	allow, err := normalizeTargetList("allow_out", in.AllowOut, ValidateAllowTarget)
	if err != nil {
		return Spec{}, err
	}
	return Spec{
		Enabled:             in.Enabled,
		DenyOut:             deny,
		AllowOut:            allow,
		AutoAllowDefaultDNS: in.AutoAllowDefaultDNS,
		AutoDenyNodeLocal:   in.AutoDenyNodeLocal,
		UpdatedAt:           in.UpdatedAt,
	}, nil
}

// NormalizePolicyFile validates and normalizes a PolicyFile envelope.
func NormalizePolicyFile(in PolicyFile) (PolicyFile, error) {
	if in.Revision < 0 {
		return PolicyFile{}, fmt.Errorf("%w: revision must be >= 0, got %d", ErrValidation, in.Revision)
	}
	spec, err := NormalizeSpec(in.Spec)
	if err != nil {
		return PolicyFile{}, err
	}
	return PolicyFile{Revision: in.Revision, Spec: spec}, nil
}

// EncodePolicyFile renders a pre-normalized PolicyFile as deterministic indented JSON.
func EncodePolicyFile(norm PolicyFile) ([]byte, error) {
	raw, err := json.MarshalIndent(norm, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// MarshalPolicyFile normalizes pf and renders deterministic indented JSON.
func MarshalPolicyFile(pf PolicyFile) ([]byte, error) {
	norm, err := NormalizePolicyFile(pf)
	if err != nil {
		return nil, err
	}
	return EncodePolicyFile(norm)
}

// ParsePolicyFile strictly decodes and validates a global-egress.json file.
func ParsePolicyFile(data []byte) (PolicyFile, error) {
	var raw struct {
		Revision *int64     `json:"revision"`
		Spec     *SpecInput `json:"spec"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return PolicyFile{}, fmt.Errorf("%w: decode policy file: %v", ErrValidation, err)
	}
	if raw.Revision == nil {
		return PolicyFile{}, fmt.Errorf("%w: missing revision", ErrValidation)
	}
	spec, err := raw.Spec.ValidateAndNormalize()
	if err != nil {
		return PolicyFile{}, err
	}
	return NormalizePolicyFile(PolicyFile{Revision: *raw.Revision, Spec: spec})
}

// EqualSpec reports whether two normalized specs have identical enforcement
// semantics (ignoring UpdatedAt metadata).
func EqualSpec(a, b Spec) bool {
	return a.Enabled == b.Enabled &&
		a.AutoAllowDefaultDNS == b.AutoAllowDefaultDNS &&
		a.AutoDenyNodeLocal == b.AutoDenyNodeLocal &&
		slices.Equal(a.DenyOut, b.DenyOut) &&
		slices.Equal(a.AllowOut, b.AllowOut)
}

// EqualPolicyFile reports whether two normalized PolicyFiles carry the same
// revision and enforcement spec.
func EqualPolicyFile(a, b PolicyFile) bool {
	return a.Revision == b.Revision && EqualSpec(a.Spec, b.Spec)
}
