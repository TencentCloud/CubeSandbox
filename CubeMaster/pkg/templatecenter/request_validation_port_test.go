// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestTemplateNetworkTargetsRequireDenyAll(t *testing.T) {
	cases := map[string]bool{
		"api.example.com:8443:https": true,
		"api.example.com:8080:http":  true,
		"1.2.3.4:993:tcp":            false,
		"1.2.3.4:icmp":               false,
		"2001:db8::1":                false,
		"2001:db8::/32":              false,
		"api.example.com":            true,
	}
	for in, want := range cases {
		cfg := &types.CubeNetworkConfig{AllowOut: []string{in}}
		if err := validateTemplateCubeNetworkConfig(cfg); (err != nil) != want {
			t.Errorf("target %q: error=%v, want deny-all required=%v", in, err, want)
		}
	}
}

func TestValidateTemplateCubeNetworkConfigSteering(t *testing.T) {
	httpScheme, port, subnet := "http", 8443, "0.0.0.0/0"
	ip, prefix, domain := "198.51.100.1", "198.51.100.1/32", "*.example.com"
	for _, cfg := range []*types.CubeNetworkConfig{
		{AllowOut: []string{"0.0.0.0/32:53:udp"}},
		{AllowOut: []string{"example.com:80:tcp"}},
		{AllowOut: []string{"1.2.3.4:443:https"}},
		{AllowOut: []string{"example.com", "other.com:443:http"}},
		{AllowOut: []string{"example.com:8443:https"}, Rules: []*types.EgressRule{{Name: "http", Match: &types.EgressRuleMatch{Scheme: &httpScheme, Port: &port}}}},
		{Rules: []*types.EgressRule{{Name: "subnet", Match: &types.EgressRuleMatch{Host: &subnet}}}},
		{Rules: []*types.EgressRule{{Name: "ip-without-scheme", Match: &types.EgressRuleMatch{Host: &ip}}}},
		{Rules: []*types.EgressRule{{Name: "ip-sni", Match: &types.EgressRuleMatch{SNI: &prefix}}}},
		{Rules: []*types.EgressRule{{Name: "http-sni", Match: &types.EgressRuleMatch{SNI: &domain, Scheme: &httpScheme}}}},
		{Rules: []*types.EgressRule{{Name: "duplicate"}, {Name: "duplicate"}}},
	} {
		cfg.DenyOut = []string{"0.0.0.0/0"}
		if err := validateTemplateCubeNetworkConfig(cfg); err == nil {
			t.Errorf("accepted invalid template policy: %+v", cfg)
		}
	}
}

func TestValidateTemplateCubeNetworkConfigPortScopedDomain(t *testing.T) {
	cfg := &types.CubeNetworkConfig{AllowOut: []string{"api.example.com:8443:https"}}
	if err := validateTemplateCubeNetworkConfig(cfg); err == nil {
		t.Fatal("port-scoped domain without deny-all accepted")
	}
	cfg.DenyOut = []string{"0.0.0.0/0"}
	if err := validateTemplateCubeNetworkConfig(cfg); err != nil {
		t.Fatalf("port-scoped domain with deny-all rejected: %v", err)
	}
	rulesOnly := &types.CubeNetworkConfig{Rules: []*types.EgressRule{{Name: "r1"}}}
	if err := validateTemplateCubeNetworkConfig(rulesOnly); err != nil {
		t.Fatalf("rules without deny-all rejected: %v", err)
	}
	rulesOnly.DenyOut = []string{"0.0.0.0/0"}
	if err := validateTemplateCubeNetworkConfig(rulesOnly); err != nil {
		t.Fatalf("rules with deny-all rejected: %v", err)
	}
	ipOnly := &types.CubeNetworkConfig{AllowOut: []string{"203.0.113.10:993:tcp"}}
	if err := validateTemplateCubeNetworkConfig(ipOnly); err != nil {
		t.Fatalf("IP port rule rejected: %v", err)
	}
}
