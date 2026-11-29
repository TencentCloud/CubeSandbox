// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package runtime

import "testing"

func TestNeedsDNSResolutionPortScopedTargets(t *testing.T) {
	cases := []struct {
		allowOut []string
		want     bool
	}{
		{[]string{"imap.example.com:993:tcp"}, true},
		{[]string{"*.example.com:icmp"}, true},
		{[]string{"203.0.113.10:993:tcp"}, false},
		{[]string{"203.0.113.10:icmp"}, false},
	}
	for _, tc := range cases {
		if got := needsDNSResolution(&CubeNetworkConfig{AllowOut: tc.allowOut}); got != tc.want {
			t.Errorf("needsDNSResolution(%v)=%v, want %v", tc.allowOut, got, tc.want)
		}
	}
}
