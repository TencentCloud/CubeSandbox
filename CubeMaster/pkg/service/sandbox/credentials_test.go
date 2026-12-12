// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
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
	current := &types.CubeNetworkConfig{Credentials: []*cubebox.AgentCredential{{Name: "A", Placeholder: "first"}, {Name: "B", Placeholder: "second"}}}
	next := &types.CubeNetworkConfig{Credentials: []*cubebox.AgentCredential{{Name: "B", Placeholder: "untrusted", Secret: "rotated"}}}
	if !restoreCredentialBindings(current, next) || next.Credentials[0].Placeholder != "second" || next.Credentials[0].Secret != "rotated" {
		t.Fatal("rotation did not preserve the guest binding")
	}
	if restoreCredentialBindings(next, current) {
		t.Fatal("revoked credential was restored")
	}
}
