// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package runtime

import (
	"slices"
	"testing"
)

func TestNeedsDNSResolutionPortScopedTargets(t *testing.T) {
	cases := []struct {
		allowOut []string
		want     bool
	}{
		{[]string{"api.example.com:8443:https"}, true},
		{[]string{"*.example.com:80:http"}, true},
		{[]string{"203.0.113.10:993:tcp"}, false},
		{[]string{"203.0.113.10:icmp"}, false},
	}
	for _, tc := range cases {
		if got := needsDNSResolution(&CubeNetworkConfig{AllowOut: tc.allowOut}); got != tc.want {
			t.Errorf("needsDNSResolution(%v)=%v, want %v", tc.allowOut, got, tc.want)
		}
	}
}

func TestResolverAllowOutTargets(t *testing.T) {
	got := ResolverAllowOutTargets([]string{"169.254.0.53/32", "8.8.8.8", "10.0.0.0/24", "2001:db8::1"})
	want := []string{
		"169.254.0.53:53:udp", "169.254.0.53:53:tcp",
		"8.8.8.8:53:udp", "8.8.8.8:53:tcp",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ResolverAllowOutTargets=%v, want %v", got, want)
	}
}

// TestWithDNSResolverAllowOutIsIdempotent: folding the resolver twice (an
// update replaying a config that already carries it) adds nothing, while a
// policy without domain rules receives no resolver allowance.
func TestWithDNSResolverAllowOutIsIdempotent(t *testing.T) {
	cfg := &CubeNetworkConfig{AllowOut: []string{"api.example.com"}}
	caller := cfg
	cfg = WithDNSResolverAllowOut(caller, []string{"8.8.8.8/32"})
	if len(caller.AllowOut) != 1 {
		t.Fatal("resolver grants mutated caller policy")
	}
	cfg = WithDNSResolverAllowOut(cfg, []string{"8.8.8.8/32"})
	want := []string{"api.example.com", "8.8.8.8:53:udp", "8.8.8.8:53:tcp"}
	if !slices.Equal(cfg.AllowOut, want) {
		t.Fatalf("AllowOut=%v, want %v", cfg.AllowOut, want)
	}

	ipOnly := &CubeNetworkConfig{AllowOut: []string{"203.0.113.10:443:tcp"}}
	got := WithDNSResolverAllowOut(ipOnly, []string{"8.8.8.8/32"})
	if !slices.Equal(got.AllowOut, []string{"203.0.113.10:443:tcp"}) {
		t.Fatalf("IP-only policy got DNS resolver entries: %v", got.AllowOut)
	}
}
