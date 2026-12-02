// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package constants

import "testing"

func TestIsCubeboxProductInstanceType(t *testing.T) {
	tests := []struct {
		instanceType string
		want         bool
	}{
		{"", true},
		{"cubebox", true},
		{"cubebox-kvm", true},
		{" cubebox-kvm ", true},
		{"cubebox-pvm", false},
		{"other", false},
	}
	for _, tc := range tests {
		if got := IsCubeboxProductInstanceType(tc.instanceType); got != tc.want {
			t.Errorf("IsCubeboxProductInstanceType(%q) = %v, want %v", tc.instanceType, got, tc.want)
		}
	}
}

func TestCubeletProductInstanceType(t *testing.T) {
	tests := []struct {
		instanceType string
		want         string
	}{
		{"", CubeboxInstanceType},
		{"cubebox", CubeboxInstanceType},
		{"cubebox-kvm", CubeboxInstanceType},
		{" cubebox-kvm ", CubeboxInstanceType},
		{"cubebox-pvm", "cubebox-pvm"},
		{"other", "other"},
	}
	for _, tc := range tests {
		if got := CubeletProductInstanceType(tc.instanceType); got != tc.want {
			t.Errorf("CubeletProductInstanceType(%q) = %q, want %q", tc.instanceType, got, tc.want)
		}
	}
}
