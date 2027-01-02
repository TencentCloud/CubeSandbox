// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package config

import (
	"fmt"

	"gopkg.in/yaml.v3"

	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs/globalegress"
)

// GlobalEgressPolicyConf configures the node-local global egress denylist
// under common.global_egress_policy in dynamicconf/conf.yaml.
type GlobalEgressPolicyConf struct {
	// DenyEnabled enables enforcement of global_egress on this node.
	// When false, DenyOut is inactive.
	DenyEnabled bool `yaml:"deny_enabled"`
	// DenyOut lists the explicit IPv4 CIDRs enforced when DenyEnabled is true.
	// Omitted, null, or [] means no CIDRs are denied.
	DenyOut []string `yaml:"deny_out"`
}

// UnmarshalYAML decodes common.global_egress_policy strictly so typos such as
// "deny_enable" or "denyout" fail validation instead of silently falling back
// to zero values and clearing enforcement.
func (c *GlobalEgressPolicyConf) UnmarshalYAML(value *yaml.Node) error {
	for value != nil && value.Kind == yaml.AliasNode {
		value = value.Alias
	}
	if value == nil || (value.Kind == yaml.ScalarNode && value.Tag == "!!null") {
		*c = GlobalEgressPolicyConf{}
		return nil
	}
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("common.global_egress_policy must be a YAML mapping")
	}

	var parsed GlobalEgressPolicyConf
	seen := make(map[string]struct{}, 2)
	for i := 0; i+1 < len(value.Content); i += 2 {
		keyNode := value.Content[i]
		valNode := value.Content[i+1]
		if keyNode.Kind != yaml.ScalarNode {
			return fmt.Errorf("common.global_egress_policy contains non-scalar key")
		}
		key := keyNode.Value
		if _, dup := seen[key]; dup {
			return fmt.Errorf("duplicate field %q in common.global_egress_policy", key)
		}
		seen[key] = struct{}{}
		switch key {
		case "deny_enabled":
			v := valNode
			for v != nil && v.Kind == yaml.AliasNode {
				v = v.Alias
			}
			if v == nil || v.Kind != yaml.ScalarNode || v.Tag != "!!bool" {
				return fmt.Errorf("invalid common.global_egress_policy.deny_enabled: must be a boolean")
			}
			if err := v.Decode(&parsed.DenyEnabled); err != nil {
				return fmt.Errorf("invalid common.global_egress_policy.deny_enabled: %w", err)
			}
		case "deny_out":
			if err := valNode.Decode(&parsed.DenyOut); err != nil {
				return fmt.Errorf("invalid common.global_egress_policy.deny_out: %w", err)
			}
		default:
			return fmt.Errorf("unknown field %q in common.global_egress_policy (allowed: deny_enabled, deny_out)", key)
		}
	}
	*c = parsed
	return nil
}

// ResolvedGlobalEgressPolicy includes the node exceptions from the same
// configuration snapshot as the denylist. Treat the slices as read-only.
type ResolvedGlobalEgressPolicy struct {
	DenyEnabled       bool
	Spec              globalegress.Spec
	OperatorAllowOut  []string
	DefaultDNSServers []string
}

// ResolveGlobalEgressPolicy validates and normalizes a GlobalEgressPolicyConf.
// Only explicitly configured deny_out CIDRs are returned; omitted, null, or []
// resolves to an empty denylist.
func ResolveGlobalEgressPolicy(conf *GlobalEgressPolicyConf) (ResolvedGlobalEgressPolicy, error) {
	if conf == nil {
		return ResolvedGlobalEgressPolicy{}, nil
	}
	spec, err := globalegress.NormalizeSpec(globalegress.Spec{
		DenyOut: conf.DenyOut,
	})
	if err != nil {
		return ResolvedGlobalEgressPolicy{}, fmt.Errorf("invalid common.global_egress_policy: %w", err)
	}
	return ResolvedGlobalEgressPolicy{
		DenyEnabled: conf.DenyEnabled,
		Spec:        spec,
	}, nil
}

// GetGlobalEgressPolicy returns the active node-local global egress policy
// from dynamicconf/conf.yaml, returning an empty disabled policy when config
// has not been initialized.
func GetGlobalEgressPolicy() ResolvedGlobalEgressPolicy {
	if c := GetConfig(); c != nil && c.Common != nil {
		if resolved, err := ResolveGlobalEgressPolicy(c.Common.GlobalEgressPolicy); err == nil {
			resolved.OperatorAllowOut = c.Common.OperatorAllowOut
			resolved.DefaultDNSServers = c.Common.DefaultDNSServers
			return resolved
		}
	}
	return ResolvedGlobalEgressPolicy{}
}

// GetOperatorAllowOut returns the current read-only grants for sandbox policy
// installation, independently of whether global enforcement is enabled.
func GetOperatorAllowOut() []string {
	if c := GetConfig(); c != nil && c.Common != nil {
		return c.Common.OperatorAllowOut
	}
	return nil
}
