// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"sync"

	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
)

// GlobalEgressPolicyConf configures platform-wide egress filtering evaluated on
// the CubeVS eBPF datapath before per-sandbox allow_out_v3 / deny_out rules.
type GlobalEgressPolicyConf struct {
	// DenyOut overrides DefaultGlobalDenyOutCIDRs when non-nil (an explicit
	// empty slice disables the built-in RFC 6890 defaults). Nil means use
	// cubevs.DefaultGlobalDenyOutCIDRs.
	DenyOut *[]string `yaml:"deny_out,omitempty"`

	// AllowOut exempts specific IPv4 CIDRs or port-scoped IPv4 targets
	// ("<ipv4>[/32]:<port>:tcp|udp", "<ipv4>[/32]:icmp") from global_deny_out.
	// Sandbox-level policies still apply after a global_allow_out match.
	AllowOut []string `yaml:"allow_out,omitempty"`

	// AutoAllowDefaultDNS expands common.default_dns_servers into <ip>:53:udp
	// and <ip>:53:tcp entries in global_allow_out. Nil defaults to true.
	AutoAllowDefaultDNS *bool `yaml:"auto_allow_default_dns,omitempty"`

	// AutoDenyNodeLocal appends nodenic_ip/32, cube_router_nat_ip/32,
	// sandbox_cidr, and cube_router_cidr into global_deny_out. Nil defaults to true.
	AutoDenyNodeLocal *bool `yaml:"auto_deny_node_local,omitempty"`
}

// EffectiveDenyOut returns the base global deny CIDRs (before node-local
// auto-appends). When DenyOut is nil, returns a copy of the built-in RFC 6890
// defaults.
func (p *GlobalEgressPolicyConf) EffectiveDenyOut() []string {
	if p == nil || p.DenyOut == nil {
		out := make([]string, len(cubevs.DefaultGlobalDenyOutCIDRs))
		copy(out, cubevs.DefaultGlobalDenyOutCIDRs)
		return out
	}
	out := make([]string, len(*p.DenyOut))
	copy(out, *p.DenyOut)
	return out
}

// EffectiveAllowOut returns a copy of the configured allow_out exemptions.
func (p *GlobalEgressPolicyConf) EffectiveAllowOut() []string {
	if p == nil || len(p.AllowOut) == 0 {
		return []string{}
	}
	out := make([]string, len(p.AllowOut))
	copy(out, p.AllowOut)
	return out
}

// EffectiveAutoAllowDefaultDNS reports whether common.default_dns_servers
// should be auto-expanded into global_allow_out (defaults to true).
func (p *GlobalEgressPolicyConf) EffectiveAutoAllowDefaultDNS() bool {
	if p == nil || p.AutoAllowDefaultDNS == nil {
		return true
	}
	return *p.AutoAllowDefaultDNS
}

// EffectiveAutoDenyNodeLocal reports whether node-local IPs/CIDRs should be
// auto-appended into global_deny_out (defaults to true).
func (p *GlobalEgressPolicyConf) EffectiveAutoDenyNodeLocal() bool {
	if p == nil || p.AutoDenyNodeLocal == nil {
		return true
	}
	return *p.AutoDenyNodeLocal
}

func normalizeGlobalEgressPolicy(p *GlobalEgressPolicyConf) {
	if p == nil {
		return
	}
	if p.DenyOut != nil {
		norm := normalizeStringList(*p.DenyOut)
		if norm == nil {
			norm = []string{}
		}
		p.DenyOut = &norm
	}
	p.AllowOut = normalizeStringList(p.AllowOut)
}

func validateGlobalEgressPolicy(p *GlobalEgressPolicyConf) error {
	if p == nil {
		return nil
	}
	if p.DenyOut != nil {
		if len(*p.DenyOut) > cubevs.MaxGlobalUserPolicyEntries {
			return fmt.Errorf("common.global_egress_policy.deny_out exceeds max entries (%d)", cubevs.MaxGlobalUserPolicyEntries)
		}
		for _, raw := range *p.DenyOut {
			if _, err := cubevs.ValidateGlobalDenyTarget(raw); err != nil {
				return fmt.Errorf("invalid common.global_egress_policy.deny_out entry %q: %w", raw, err)
			}
		}
	}
	if len(p.AllowOut) > cubevs.MaxGlobalUserPolicyEntries {
		return fmt.Errorf("common.global_egress_policy.allow_out exceeds max entries (%d)", cubevs.MaxGlobalUserPolicyEntries)
	}
	for _, raw := range p.AllowOut {
		if _, err := cubevs.ValidateGlobalAllowTarget(raw); err != nil {
			return fmt.Errorf("invalid common.global_egress_policy.allow_out entry %q: %w", raw, err)
		}
	}
	return nil
}

// canonicalGlobalEgressHashPayload is the wire-stable JSON payload hashed by
// both Cubelet and CubeOps to detect per-node global egress policy drift.
// Field names and ordering must stay identical across Cubelet and CubeOps.
type canonicalGlobalEgressHashPayload struct {
	DenyOut             []string `json:"deny_out"`
	AllowOut            []string `json:"allow_out"`
	AutoAllowDefaultDNS bool     `json:"auto_allow_default_dns"`
	AutoDenyNodeLocal   bool     `json:"auto_deny_node_local"`
}

// ComputeGlobalEgressSpecHash returns a deterministic SHA-256 hex digest of
// the canonical global egress policy spec (excluding node-local auto-appends
// and default_dns_servers/operator_allow_out which are node-specific).
func ComputeGlobalEgressSpecHash(p *GlobalEgressPolicyConf) (string, error) {
	denySet := make(map[string]struct{})
	for _, raw := range p.EffectiveDenyOut() {
		canonical, err := cubevs.ValidateGlobalDenyTarget(raw)
		if err != nil {
			return "", fmt.Errorf("invalid global_egress_policy.deny_out entry %q: %w", raw, err)
		}
		denySet[canonical] = struct{}{}
	}
	deny := make([]string, 0, len(denySet))
	for c := range denySet {
		deny = append(deny, c)
	}
	sort.Strings(deny)

	allowSet := make(map[string]struct{})
	for _, raw := range p.EffectiveAllowOut() {
		canonical, err := cubevs.ValidateGlobalAllowTarget(raw)
		if err != nil {
			return "", fmt.Errorf("invalid global_egress_policy.allow_out entry %q: %w", raw, err)
		}
		allowSet[canonical] = struct{}{}
	}
	allow := make([]string, 0, len(allowSet))
	for c := range allowSet {
		allow = append(allow, c)
	}
	sort.Strings(allow)

	payload := canonicalGlobalEgressHashPayload{
		DenyOut:             deny,
		AllowOut:            allow,
		AutoAllowDefaultDNS: p.EffectiveAutoAllowDefaultDNS(),
		AutoDenyNodeLocal:   p.EffectiveAutoDenyNodeLocal(),
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// GlobalEgressAppliedStatus records the most recent global egress policy sync
// result on this node, published to CubeOps on registration and heartbeats.
type GlobalEgressAppliedStatus struct {
	SpecHash   string
	DenyCount  int
	AllowCount int
	LastError  string
}

var (
	globalEgressStatusMu sync.RWMutex
	globalEgressStatus   GlobalEgressAppliedStatus
)

// SetGlobalEgressAppliedStatus records the latest global egress sync status.
func SetGlobalEgressAppliedStatus(status GlobalEgressAppliedStatus) {
	globalEgressStatusMu.Lock()
	globalEgressStatus = status
	globalEgressStatusMu.Unlock()
}

// RecordGlobalEgressError records a reload/validation/sync error without
// clobbering the last successfully applied SpecHash or entry counts.
func RecordGlobalEgressError(err error) {
	if err == nil {
		return
	}
	globalEgressStatusMu.Lock()
	globalEgressStatus.LastError = err.Error()
	globalEgressStatusMu.Unlock()
}

// GetGlobalEgressAppliedStatus returns a snapshot of the last sync status.
func GetGlobalEgressAppliedStatus() GlobalEgressAppliedStatus {
	globalEgressStatusMu.RLock()
	defer globalEgressStatusMu.RUnlock()
	return globalEgressStatus
}
