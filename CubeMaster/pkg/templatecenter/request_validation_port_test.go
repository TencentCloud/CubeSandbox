// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestIsDomainAllowOutTargetPortScoped(t *testing.T) {
	cases := map[string]bool{
		"imap.qq.com:993:tcp": true,
		"*.qq.com:icmp":       true,
		"1.2.3.4:993:tcp":     false,
		"1.2.3.4:icmp":        false,
		"2001:db8::1":         false,
		"2001:db8::/32":       false,
		"api.example.com":     true,
	}
	for in, want := range cases {
		if got := isDomainAllowOutTarget(in); got != want {
			t.Errorf("isDomainAllowOutTarget(%q)=%v, want %v", in, got, want)
		}
	}
}

func TestValidateTemplateCubeNetworkConfigPortScopedDomain(t *testing.T) {
	cfg := &types.CubeNetworkConfig{AllowOut: []string{"imap.qq.com:993:tcp"}}
	if err := validateTemplateCubeNetworkConfig(cfg); err == nil {
		t.Fatal("port-scoped domain without deny-all accepted")
	}
	cfg.DenyOut = []string{"0.0.0.0/0"}
	if err := validateTemplateCubeNetworkConfig(cfg); err != nil {
		t.Fatalf("port-scoped domain with deny-all rejected: %v", err)
	}
	ipOnly := &types.CubeNetworkConfig{AllowOut: []string{"203.0.113.10:993:tcp"}}
	if err := validateTemplateCubeNetworkConfig(ipOnly); err != nil {
		t.Fatalf("IP port rule rejected: %v", err)
	}
}
