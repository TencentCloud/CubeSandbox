// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"
)

const (
	MaxGlobalEgressPolicyEntries = 512

	GlobalEgressSourceBootstrap = "bootstrap"
	GlobalEgressSourceRuntime   = "runtime"
)

// DefaultGlobalDenyOutCIDRs mirrors CubeNet/cubevs.DefaultGlobalDenyOutCIDRs
// (all 14 IANA RFC 6890 non-public IPv4 ranges including RFC 5737).
var DefaultGlobalDenyOutCIDRs = []string{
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

// GlobalEgressSpec is the desired cluster-wide platform egress policy.
type GlobalEgressSpec struct {
	DenyOut             []string  `json:"deny_out"`
	AllowOut            []string  `json:"allow_out"`
	AutoAllowDefaultDNS bool      `json:"auto_allow_default_dns"`
	AutoDenyNodeLocal   bool      `json:"auto_deny_node_local"`
	UpdatedAt           time.Time `json:"updated_at,omitempty"`
}

// GlobalEgressBootstrapConfig carries install-time defaults for startup
// seeding (never overwrites a runtime-managed row).
type GlobalEgressBootstrapConfig struct {
	DenyOut             *[]string
	AllowOut            []string
	AutoAllowDefaultDNS *bool
	AutoDenyNodeLocal   *bool
}

// GlobalEgressReplaceRequest replaces the cluster global egress spec.
// A nil DenyOut or AllowOut keeps the current list. An explicit empty list clears it.
type GlobalEgressReplaceRequest struct {
	DenyOut             *[]string `json:"deny_out"`
	AllowOut            *[]string `json:"allow_out"`
	AutoAllowDefaultDNS *bool     `json:"auto_allow_default_dns,omitempty"`
	AutoDenyNodeLocal   *bool     `json:"auto_deny_node_local,omitempty"`
}

// GlobalEgressPatchRequest applies incremental edits to the cluster policy.
type GlobalEgressPatchRequest struct {
	AddAllowOut         []string `json:"add_allow_out,omitempty"`
	RemoveAllowOut      []string `json:"remove_allow_out,omitempty"`
	AddDenyOut          []string `json:"add_deny_out,omitempty"`
	RemoveDenyOut       []string `json:"remove_deny_out,omitempty"`
	AutoAllowDefaultDNS *bool    `json:"auto_allow_default_dns,omitempty"`
	AutoDenyNodeLocal   *bool    `json:"auto_deny_node_local,omitempty"`
}

// GlobalEgressNodeStatus summarizes one node's convergence against the desired
// cluster policy.
type GlobalEgressNodeStatus struct {
	NodeID     string `json:"node_id"`
	HostIP     string `json:"host_ip"`
	Online     bool   `json:"online"`
	ActualHash string `json:"actual_hash"`
	DenyCount  int    `json:"deny_count"`
	AllowCount int    `json:"allow_count"`
	LastError  string `json:"last_error,omitempty"`
	Status     string `json:"status"` // "synced" | "drifted" | "unknown"
}

// GlobalEgressView is the read model for GET/PUT/PATCH/reset-defaults.
type GlobalEgressView struct {
	Spec         GlobalEgressSpec         `json:"spec"`
	Revision     int64                    `json:"revision"`
	SpecHash     string                   `json:"spec_hash"`
	Source       string                   `json:"source"`
	UpdatedBy    string                   `json:"updated_by"`
	UpdatedAt    time.Time                `json:"updated_at"`
	SyncedCount  int                      `json:"synced_count"`
	DriftedCount int                      `json:"drifted_count"`
	UnknownCount int                      `json:"unknown_count"`
	Nodes        []GlobalEgressNodeStatus `json:"nodes"`
}

// GlobalEgressPropagation reports the synchronous ops-agent fan-out result.
type GlobalEgressPropagation struct {
	Total   int `json:"total"`
	Pushed  int `json:"pushed"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped"`
}

// GlobalEgressHistoryEntry is one audit record returned by GET .../history.
type GlobalEgressHistoryEntry struct {
	Type      string    `json:"type"`
	Operator  string    `json:"operator"`
	Detail    string    `json:"detail"`
	CreatedAt time.Time `json:"created_at"`
}

// OpsAgentGlobalEgressPushRequest is the CubeOps -> ops-agent push payload.
type OpsAgentGlobalEgressPushRequest struct {
	RequestID string            `json:"request_id"`
	Revision  int64             `json:"revision"`
	SpecHash  string            `json:"spec_hash"`
	Spec      *GlobalEgressSpec `json:"spec"`
}

// OpsAgentGlobalEgressSpecResponse is the ops-agent pull payload.
type OpsAgentGlobalEgressSpecResponse struct {
	Managed  bool              `json:"managed"`
	Revision int64             `json:"revision"`
	SpecHash string            `json:"spec_hash"`
	Spec     *GlobalEgressSpec `json:"spec"`
}

// ValidateGlobalDenyTarget validates a strict IPv4 CIDR and returns its
// canonical string representation.
func ValidateGlobalDenyTarget(raw string) (string, error) {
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

// ValidateGlobalAllowTarget validates an IPv4 CIDR or port-scoped IPv4 target
// ("<ipv4>[/32]:<port>:tcp|udp" or "<ipv4>[/32]:icmp") and returns its
// canonical representation.
func ValidateGlobalAllowTarget(raw string) (string, error) {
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
			ip4, err := parseGlobalHostIPv4(parts[0])
			if err != nil {
				return "", err
			}
			return ip4 + ":icmp", nil
		case 3:
			ip4, err := parseGlobalHostIPv4(parts[0])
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
	canonical, err := ValidateGlobalDenyTarget(t)
	if err != nil {
		return "", err
	}
	if strings.HasSuffix(canonical, "/0") {
		return "", fmt.Errorf("/0 CIDR is not allowed in global allow_out")
	}
	return canonical, nil
}

func parseGlobalHostIPv4(raw string) (string, error) {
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

// NormalizeGlobalEgressSpec validates, deduplicates, and sorts a spec.
func NormalizeGlobalEgressSpec(in GlobalEgressSpec) (GlobalEgressSpec, error) {
	if len(in.DenyOut) > MaxGlobalEgressPolicyEntries {
		return GlobalEgressSpec{}, fmt.Errorf("deny_out exceeds max entries (%d)", MaxGlobalEgressPolicyEntries)
	}
	if len(in.AllowOut) > MaxGlobalEgressPolicyEntries {
		return GlobalEgressSpec{}, fmt.Errorf("allow_out exceeds max entries (%d)", MaxGlobalEgressPolicyEntries)
	}
	denySet := make(map[string]struct{}, len(in.DenyOut))
	for _, raw := range in.DenyOut {
		c, err := ValidateGlobalDenyTarget(raw)
		if err != nil {
			return GlobalEgressSpec{}, fmt.Errorf("deny_out %q: %w", raw, err)
		}
		denySet[c] = struct{}{}
	}
	deny := make([]string, 0, len(denySet))
	for c := range denySet {
		deny = append(deny, c)
	}
	sort.Strings(deny)

	allowSet := make(map[string]struct{}, len(in.AllowOut))
	for _, raw := range in.AllowOut {
		c, err := ValidateGlobalAllowTarget(raw)
		if err != nil {
			return GlobalEgressSpec{}, fmt.Errorf("allow_out %q: %w", raw, err)
		}
		allowSet[c] = struct{}{}
	}
	allow := make([]string, 0, len(allowSet))
	for c := range allowSet {
		allow = append(allow, c)
	}
	sort.Strings(allow)

	return GlobalEgressSpec{
		DenyOut:             deny,
		AllowOut:            allow,
		AutoAllowDefaultDNS: in.AutoAllowDefaultDNS,
		AutoDenyNodeLocal:   in.AutoDenyNodeLocal,
		UpdatedAt:           in.UpdatedAt,
	}, nil
}

type canonicalGlobalEgressHashPayload struct {
	DenyOut             []string `json:"deny_out"`
	AllowOut            []string `json:"allow_out"`
	AutoAllowDefaultDNS bool     `json:"auto_allow_default_dns"`
	AutoDenyNodeLocal   bool     `json:"auto_deny_node_local"`
}

// HashNormalizedGlobalEgressSpec computes the canonical SHA-256 hex digest for
// an already-normalized GlobalEgressSpec without re-validating or re-sorting.
func HashNormalizedGlobalEgressSpec(norm GlobalEgressSpec) string {
	deny := norm.DenyOut
	if deny == nil {
		deny = []string{}
	}
	allow := norm.AllowOut
	if allow == nil {
		allow = []string{}
	}
	raw, _ := json.Marshal(canonicalGlobalEgressHashPayload{
		DenyOut:             deny,
		AllowOut:            allow,
		AutoAllowDefaultDNS: norm.AutoAllowDefaultDNS,
		AutoDenyNodeLocal:   norm.AutoDenyNodeLocal,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ComputeGlobalEgressSpecHash produces the exact same canonical SHA-256 hex
// digest as Cubelet/pkg/config.ComputeGlobalEgressSpecHash.
func ComputeGlobalEgressSpecHash(spec GlobalEgressSpec) (string, error) {
	norm, err := NormalizeGlobalEgressSpec(spec)
	if err != nil {
		return "", err
	}
	return HashNormalizedGlobalEgressSpec(norm), nil
}
