// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"fmt"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestAgentCredentialsAreWriteOnly(t *testing.T) {
	config := &types.CubeNetworkConfig{Credentials: []*cubebox.AgentCredential{{
		Placeholder: "fixture-token", Secret: "fixture-secret", AllowedHosts: []string{"api.test"}, Header: true,
	}}}
	log := SafePrintCreateCubeSandboxReq(&types.CreateCubeSandboxReq{CubeNetworkConfig: config})
	if strings.Contains(log, "fixture-") || len(echoNetworkConfig(config).Credentials) != 0 {
		t.Fatal("credential exposed outside policy delivery")
	}
	wire := mapCubeNetworkConfig(config)
	config.Credentials[0].AllowedHosts[0] = "other.test"
	if wire.Credentials[0].Secret != "fixture-secret" || wire.Credentials[0].AllowedHosts[0] != "api.test" {
		t.Fatal("credential was mutated or shared across policies")
	}
}

func TestNetworkUpdateRestoresOnlyExistingCredentialBindings(t *testing.T) {
	current := &types.CubeNetworkConfig{Credentials: []*cubebox.AgentCredential{{Name: "A", Placeholder: "cube_ph_" + strings.Repeat("a", 64)}, {Name: "B", Placeholder: "cube_ph_" + strings.Repeat("b", 64)}}}
	next := &types.CubeNetworkConfig{Credentials: []*cubebox.AgentCredential{{Name: "B", Placeholder: "untrusted", Secret: "rotated"}}}
	if !restoreCredentialBindings(current, next) || next.Credentials[0].Placeholder != current.Credentials[1].Placeholder || next.Credentials[0].Secret != "rotated" {
		t.Fatal("rotation did not preserve the guest binding")
	}
	if restoreCredentialBindings(next, current) {
		t.Fatal("revoked credential was restored")
	}
}

func credentialRules() []*types.EgressRule {
	host := "api.test"
	return []*types.EgressRule{{Name: "cli", Match: &types.EgressRuleMatch{Host: &host}, Action: &types.EgressRuleAction{Allow: true}}}
}

func credentialNetwork() *types.CubeNetworkConfig {
	return &types.CubeNetworkConfig{Rules: credentialRules(), Credentials: []*cubebox.AgentCredential{{
		Name: "GH_TOKEN", Placeholder: "cube_ph_" + strings.Repeat("a", 64), AllowedHosts: []string{"api.test", "*.example.org"}, Secret: "synthetic-token", Header: true,
	}}}
}

func TestCredentialValidationOnMaster(t *testing.T) {
	cfg := credentialNetwork()
	if err := validateCubeNetworkConfig(cfg); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "bad name", "2BAD", "ld_preload", strings.Repeat("a", 257)} {
		n := cfg.DeepCopy()
		n.Credentials[0].Name = bad
		if validateCubeNetworkConfig(n) == nil {
			t.Fatal("invalid environment variable accepted")
		}
	}
	for _, bad := range []string{"", "*.", "a..test", "bad-.test", "*example.org", "api.test:443", "https://api.test", strings.Repeat("a", 64) + ".test"} {
		n := cfg.DeepCopy()
		n.Credentials[0].AllowedHosts = []string{bad}
		if validateCubeNetworkConfig(n) == nil {
			t.Fatal("invalid credential host accepted")
		}
	}
	for name, edit := range map[string]func(*types.CubeNetworkConfig){
		"nil":           func(c *types.CubeNetworkConfig) { c.Credentials[0] = nil },
		"empty":         func(c *types.CubeNetworkConfig) { c.Credentials[0].Secret = "" },
		"secret length": func(c *types.CubeNetworkConfig) { c.Credentials[0].Secret = strings.Repeat("a", 4097) },
		"control":       func(c *types.CubeNetworkConfig) { c.Credentials[0].Secret += "\r" },
		"no hosts":      func(c *types.CubeNetworkConfig) { c.Credentials[0].AllowedHosts = nil },
		"host count": func(c *types.CubeNetworkConfig) {
			c.Credentials[0].AllowedHosts = strings.Fields(strings.Repeat("api.test ", 65))
		},
		"no location": func(c *types.CubeNetworkConfig) { c.Credentials[0].Header = false },
		"placeholder": func(c *types.CubeNetworkConfig) { c.Credentials[0].Placeholder = "invalid" },
		"no allow":    func(c *types.CubeNetworkConfig) { c.Rules[0].Action.Allow = false },
		"static": func(c *types.CubeNetworkConfig) {
			c.Rules[0].Action.Inject = []*types.EgressRuleInject{{Header: "X-Key", Secret: "other"}}
		},
		"duplicate": func(c *types.CubeNetworkConfig) { c.Credentials = append(c.Credentials, c.Credentials[0]) },
	} {
		t.Run(name, func(t *testing.T) {
			n := cfg.DeepCopy()
			edit(n)
			if err := validateCubeNetworkConfig(n); err == nil || strings.Contains(err.Error(), "synthetic-token") {
				t.Fatalf("invalid policy accepted or echoed: %v", err)
			}
		})
	}
	req := &types.CreateCubeSandboxReq{
		Request:           &types.Request{RequestID: "test"},
		Containers:        []*types.Container{{Name: "main"}},
		CubeNetworkConfig: cfg,
		CreateTimeEnvVars: map[string]string{"GH_TOKEN": "unrelated"},
	}
	if checkParam(req) == nil {
		t.Fatal("unpaired placeholder accepted")
	}
	req.CreateTimeEnvVars["GH_TOKEN"] = cfg.Credentials[0].Placeholder
	if err := checkParam(req); err != nil {
		t.Fatal(err)
	}
	cfg.Credentials[0].Placeholder = ""
	if validateCubeNetworkConfig(cfg) != nil || checkParam(req) == nil {
		t.Fatal("only updates may omit the placeholder")
	}
}

func TestCredentialBindingLimits(t *testing.T) {
	cfg := credentialNetwork()
	cfg.Credentials = nil
	for i := 0; i <= 32; i++ {
		c := &cubebox.AgentCredential{
			Name: fmt.Sprintf("ACCOUNT_%d", i), Placeholder: fmt.Sprintf("cube_ph_%064x", i),
			Secret: strings.Repeat("x", 4096), Body: true, AllowedHosts: []string{"*"},
		}
		cfg.Credentials = append(cfg.Credentials, c)
		if i == 31 {
			if err := validateCubeNetworkConfig(cfg); err != nil {
				t.Fatal(err)
			}
		}
	}
	if validateCubeNetworkConfig(cfg) == nil {
		t.Fatal("33 bindings accepted")
	}
	cfg.Credentials = cfg.Credentials[:2]
	cfg.Credentials[1].Placeholder = cfg.Credentials[0].Placeholder
	if validateCubeNetworkConfig(cfg) == nil {
		t.Fatal("same placeholder accepted for two accounts")
	}
}
