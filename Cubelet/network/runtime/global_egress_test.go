// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs/globalegress"
	cubeletconfig "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
)

func newGlobalEgressController(t *testing.T) (*NetworkController, *fakeCubeVSAdapter) {
	t.Helper()
	c := newCreateTestController(t, nil)
	return c, c.cubevsAdapter.(*fakeCubeVSAdapter)
}

func TestGlobalEgressSyncAndRetry(t *testing.T) {
	c, fake := newGlobalEgressController(t)
	spec := globalegress.Spec{
		DenyOut: []string{"10.0.0.0/8"},
	}

	disabled := cubeletconfig.ResolvedGlobalEgressPolicy{
		Spec: spec, OperatorAllowOut: []string{"10.1.0.0/16"},
		DefaultDNSServers: []string{"10.0.0.53", "2001:db8::53"},
	}
	c.syncGlobalEgressPolicy(disabled)
	if len(fake.syncedGlobalPolicies) != 1 || len(fake.syncedGlobalPolicies[0].DenyOut) != 0 || len(fake.syncedGlobalPolicies[0].SkipOut) != 0 {
		t.Fatalf("disabled policy should clear both actions: %+v", fake.syncedGlobalPolicies)
	}

	// An unchanged configuration must still reconcile the actual map.
	enabled := disabled
	enabled.DenyEnabled = true
	c.syncGlobalEgressPolicy(enabled)
	c.syncGlobalEgressPolicy(enabled)
	if len(fake.syncedGlobalPolicies) != 3 || !slices.Equal(fake.syncedGlobalPolicies[2].DenyOut, spec.DenyOut) {
		t.Fatalf("unchanged policy skipped reconciliation: %+v", fake.syncedGlobalPolicies)
	}

	if got := fake.syncedGlobalPolicies[2].SkipOut; !slices.Equal(got, []string{"10.0.0.53:53:udp", "10.0.0.53:53:tcp", "10.1.0.0/16"}) {
		t.Fatalf("unexpected node exceptions: %v", got)
	}

	// Keep explicit exceptions even with an empty denylist. No DNS fallback.
	c.syncGlobalEgressPolicy(cubeletconfig.ResolvedGlobalEgressPolicy{DenyEnabled: true, OperatorAllowOut: []string{"10.2.0.1:icmp"}})
	if len(fake.syncedGlobalPolicies) != 4 || len(fake.syncedGlobalPolicies[3].DenyOut) != 0 ||
		!slices.Equal(fake.syncedGlobalPolicies[3].SkipOut, []string{"10.2.0.1:icmp"}) {
		t.Fatalf("stale or missing node exceptions: %+v", fake.syncedGlobalPolicies)
	}

	// A rollback after partial failure must reconcile the previous policy.
	fake.syncGlobalPolicyErr = errors.New("partial update")
	if err := c.syncGlobalEgressPolicy(disabled); err == nil {
		t.Fatal("failed update must return error")
	}
	if c.globalEgressLastErr == "" {
		t.Fatal("failed update must record error")
	}
	// Startup sync must fail closed when deny_enabled=true, but not block when deny_enabled=false.
	if err := c.syncInitialGlobalEgressPolicy(enabled); err == nil {
		t.Fatal("initial sync must fail closed when deny_enabled=true")
	}
	if err := c.syncInitialGlobalEgressPolicy(disabled); err != nil {
		t.Fatalf("initial sync should not block startup when deny_enabled=false: %v", err)
	}
	fake.syncGlobalPolicyErr = nil
	if err := c.syncInitialGlobalEgressPolicy(enabled); err != nil {
		t.Fatalf("initial sync failed after recovery: %v", err)
	}
	if c.globalEgressLastErr != "" || !slices.Equal(fake.syncedGlobalPolicies[len(fake.syncedGlobalPolicies)-1].DenyOut, spec.DenyOut) {
		t.Fatalf("rollback failed: err=%q syncs=%v", c.globalEgressLastErr, fake.syncedGlobalPolicies)
	}
}

func TestGlobalEgressWatcher(t *testing.T) {
	for name, interval := range map[string]time.Duration{"notification": time.Hour, "periodic": 10 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			c, fake := newGlobalEgressController(t)
			fake.globalPolicySynced = make(chan struct{}, 1)
			ctx, cancel := context.WithCancel(context.Background())
			notifyCh := make(chan struct{}, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				c.watchNodeNetworkConfig(ctx, interval, notifyCh)
			}()
			defer func() { cancel(); <-done }()
			if name == "notification" {
				nodeNetworkConfigWatcher{notifyCh: notifyCh}.OnEvent(nil)
			}
			select {
			case <-fake.globalPolicySynced:
			case <-time.After(2 * time.Second):
				t.Fatal("watcher did not reconcile")
			}
		})
	}
}

func TestOperatorAllowlistLifecycle(t *testing.T) {
	const id = "sb-platform"
	original := newCreateTestController(t, nil)
	grants := []string{"10.20.0.0/24", "10.20.0.5:443:tcp"}
	original.operatorAllowOut = func() []string { return grants }
	block := false
	caller := &CubeNetworkConfig{AllowInternetAccess: &block, AllowOut: []string{"api.example.com"}}
	if _, err := original.EnsureNetwork(context.Background(), &EnsureNetworkRequest{SandboxID: id, CubeNetworkConfig: caller}); err != nil {
		t.Fatal(err)
	}
	installed := original.cubevsAdapter.(*fakeCubeVSAdapter).installedPolicies
	if len(installed) != 1 || installed[0].AllowOut == nil || !slices.Equal(*installed[0].AllowOut, append(slices.Clone(caller.AllowOut), grants...)) {
		t.Fatalf("initial policy missing operator grants: %+v", installed)
	}

	// Normal startup restores TAP metadata and converges leftover L7 rows,
	// but it does not rewrite the installed sandbox policy from config.
	state := original.states[id]
	original.tapAdapter.Close(state.tap.File)
	c := newRecoverTestController(t)
	grants = []string{"10.204.0.10/32", "10.96.0.10:53:udp", "10.20.0.5:icmp"}
	c.operatorAllowOut = original.operatorAllowOut
	c.store = original.store
	c.tapAdapter.(*fakeTapDeviceAdapter).listResult = map[string]*tapDevice{state.TapName: recoverTap(&state.persistedState)}
	if err := c.recover(); err != nil {
		t.Fatal(err)
	}
	adapter := c.cubevsAdapter.(*fakeCubeVSAdapter)
	if len(adapter.installedPolicies) != 0 || len(adapter.updatedPolicies) != 0 {
		t.Fatal("ordinary restart rewrote an existing sandbox policy")
	}
	if len(adapter.convergedAndBumped) != 1 {
		t.Fatalf("ordinary restart converge-and-bump calls = %#v, want 1", adapter.convergedAndBumped)
	}
	for i, targets := range [][]string{{"203.0.113.0/24"}, {"api.example.com"}, nil} {
		grants = grants[1:]
		if err := c.UpdateNetworkPolicy(context.Background(), &UpdateNetworkPolicyRequest{SandboxID: id, CubeNetworkConfig: &CubeNetworkConfig{AllowInternetAccess: &block, AllowOut: targets}}); err != nil {
			t.Fatal(err)
		}
		want := append(slices.Clone(targets), grants...)
		actual := adapter.updatedPolicies[i].opts.AllowOut
		if (actual == nil && len(want) != 0) || (actual != nil && !slices.Equal(*actual, want)) {
			t.Fatalf("updated policy = %v, want only current grants %v", actual, want)
		}
		if !slices.Equal(c.states[id].CubeNetworkConfig.AllowOut, targets) {
			t.Fatal("operator allowlist leaked into persisted caller policy")
		}
	}
	if len(caller.AllowOut) != 1 {
		t.Fatal("caller policy mutated")
	}
}

func TestOperatorAllowlistPreservesL7Precedence(t *testing.T) {
	host := "10.20.0.5"
	hostCIDR := "10.20.0.6/32"
	scheme := "https"
	port := 443
	cfg := &CubeNetworkConfig{
		Rules: []*EgressRule{
			{
				Name:  "l7-https",
				Match: &EgressRuleMatch{Host: &host, Scheme: &scheme, Port: &port},
			},
			{
				Name:  "l7-cidr32-defaults",
				Match: &EgressRuleMatch{Host: &hostCIDR},
			},
		},
	}
	got := withOperatorAllowOut(cfg, []string{
		"10.20.0.5/32:443:TCP",
		"10.20.0.5:8443:tcp",
		"10.20.0.5:icmp",
		"10.20.0.6:80:tcp",
		"10.20.0.6:443:tcp",
		"10.20.0.6:8080:tcp",
	})
	for _, shadowed := range []string{"10.20.0.5:443:tcp", "10.20.0.6:80:tcp", "10.20.0.6:443:tcp"} {
		if slices.Contains(got.AllowOut, shadowed) {
			t.Fatalf("expected L7-covered port rule %q to be skipped so L7 wins: %v", shadowed, got.AllowOut)
		}
	}
	for _, kept := range []string{"10.20.0.5:8443:tcp", "10.20.0.5:icmp", "10.20.0.6:8080:tcp"} {
		if !slices.Contains(got.AllowOut, kept) {
			t.Fatalf("expected non-conflicting operator rule %q to be preserved: %v", kept, got.AllowOut)
		}
	}
}

func TestOperatorAllowlistEmptyAndNilPolicy(t *testing.T) {
	if withOperatorAllowOut(nil, nil) != nil {
		t.Fatal("empty deployment must preserve nil policy")
	}
	got := withOperatorAllowOut(nil, []string{"10.204.0.10/32", "10.96.0.10/32:53:UDP"})
	if !slices.Contains(got.AllowOut, "10.204.0.10/32") || !slices.Contains(got.AllowOut, "10.96.0.10:53:udp") {
		t.Fatal(got)
	}
}
