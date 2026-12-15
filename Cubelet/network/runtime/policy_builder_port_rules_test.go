// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package runtime

import (
	"slices"
	"testing"
)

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
// update replaying a config that already carries it) adds nothing.
func TestWithDNSResolverAllowOutIsIdempotent(t *testing.T) {
	request := &CubeNetworkConfig{AllowOut: []string{"api.example.com"}}
	cfg := WithDNSResolverAllowOut(request, []string{"8.8.8.8/32"})
	cfg = WithDNSResolverAllowOut(cfg, []string{"8.8.8.8/32"})
	if len(request.AllowOut) != 1 {
		t.Fatalf("mutated request: %v", request.AllowOut)
	}
	want := []string{"api.example.com", "8.8.8.8:53:udp", "8.8.8.8:53:tcp"}
	if !slices.Equal(cfg.AllowOut, want) {
		t.Fatalf("AllowOut=%v, want %v", cfg.AllowOut, want)
	}
}
