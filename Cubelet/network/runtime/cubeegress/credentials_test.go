// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubeegress

import (
	"encoding/json"
	"strings"
	"testing"

	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestCredentialWire(t *testing.T) {
	in := &PolicyInput{Rules: []RuleInput{{Name: "api", Action: &ActionInput{Allow: true}}},
		Credentials: []*cubebox.AgentCredential{{Placeholder: "cube_ph_" + strings.Repeat("a", 64), Secret: "fixture", AllowedHosts: []string{"api.test"}, Body: true}}}
	raw, err := RenderEgressPolicy("sandbox", in)
	if err != nil {
		t.Fatal(err)
	}
	var policy struct {
		Credentials []map[string]any `json:"credentials"`
	}
	if err := json.Unmarshal(raw, &policy); err != nil {
		t.Fatal(err)
	}
	c := policy.Credentials[0]
	if c["body"] != true || c["allowed_hosts"].([]any)[0] != "api.test" || c["header"] != nil {
		t.Fatal("bad binding scope")
	}
	in.Credentials = nil
	if _, exists := BuildPolicyBody("sandbox", in)["credentials"]; exists {
		t.Fatal("revoked binding survived")
	}
}
