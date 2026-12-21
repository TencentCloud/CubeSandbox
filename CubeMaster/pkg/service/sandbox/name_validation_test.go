// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"strings"
	"testing"
)

func TestValidateSandboxName(t *testing.T) {
	longName := strings.Repeat("a", 64)
	tooLongName := strings.Repeat("a", 65)
	hexID := strings.Repeat("ab", 16) // 32 lowercase hex, the sandbox_id shape

	cases := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "empty means unspecified", input: "", wantErr: false},
		{name: "whitespace means unspecified", input: "   ", wantErr: false},
		{name: "simple name", input: "code-interpreter", wantErr: false},
		{name: "single char", input: "a", wantErr: false},
		{name: "starts with digit", input: "3d-viewer", wantErr: false},
		{name: "max length 64", input: longName, wantErr: false},
		{name: "uppercase rejected", input: "MyApp", wantErr: true},
		{name: "underscore rejected", input: "my_app", wantErr: true},
		{name: "leading hyphen rejected", input: "-my-app", wantErr: true},
		{name: "trailing hyphen allowed (alias contract)", input: "my-app-", wantErr: false},
		{name: "space rejected", input: "my app", wantErr: true},
		{name: "dot rejected", input: "my.app", wantErr: true},
		{name: "reserved tpl- prefix rejected", input: "tpl-custom", wantErr: true},
		{name: "reserved snap- prefix rejected", input: "snap-custom", wantErr: true},
		{name: "65 chars rejected", input: tooLongName, wantErr: true},
		{name: "32-hex sandbox id shape rejected", input: hexID, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateSandboxName(tc.input)
			if tc.wantErr && err == nil {
				t.Fatalf("ValidateSandboxName(%q) = nil, want error", tc.input)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("ValidateSandboxName(%q) = %v, want nil", tc.input, err)
			}
		})
	}
}
