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
	"github.com/tencentcloud/CubeSandbox/Cubelet/network/runtime/cubeegress"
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

	// Default deny_enabled=false: deny_out is skipped.
	disabled := cubeletconfig.ResolvedGlobalEgressPolicy{DenyEnabled: false, Spec: spec}
	c.syncGlobalEgressPolicy(disabled)
	if len(fake.syncedGlobalPolicies) != 1 || len(fake.syncedGlobalPolicies[0].DenyOut) != 0 {
		t.Fatalf("expected deny_out skipped when deny_enabled=false: %+v", fake.syncedGlobalPolicies)
	}

	// An unchanged configuration must still reconcile the actual map.
	enabled := cubeletconfig.ResolvedGlobalEgressPolicy{DenyEnabled: true, Spec: spec}
	c.syncGlobalEgressPolicy(enabled)
	c.syncGlobalEgressPolicy(enabled)
	if len(fake.syncedGlobalPolicies) != 3 || !slices.Equal(fake.syncedGlobalPolicies[2].DenyOut, spec.DenyOut) {
		t.Fatalf("unchanged policy skipped reconciliation: %+v", fake.syncedGlobalPolicies)
	}

	// Enabled with an empty deny_out clears global_deny_out.
	c.syncGlobalEgressPolicy(cubeletconfig.ResolvedGlobalEgressPolicy{DenyEnabled: true})
	if len(fake.syncedGlobalPolicies) != 4 || len(fake.syncedGlobalPolicies[3].DenyOut) != 0 {
		t.Fatalf("expected empty deny_out when enabled with no entries: %+v", fake.syncedGlobalPolicies)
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
				c.watchGlobalEgressPolicy(ctx, interval, notifyCh)
			}()
			defer func() { cancel(); <-done }()
			if name == "notification" {
				globalEgressConfigWatcher{notifyCh: notifyCh}.OnEvent(nil)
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
	original.cfg.OperatorAllowOut = []string{"10.20.0.0/24", "10.20.0.5:443:tcp"}
	block := false
	caller := &CubeNetworkConfig{AllowInternetAccess: &block, AllowOut: []string{"api.example.com"}}
	if _, err := original.EnsureNetwork(context.Background(), &EnsureNetworkRequest{SandboxID: id, CubeNetworkConfig: caller}); err != nil {
		t.Fatal(err)
	}
	installed := original.cubevsAdapter.(*fakeCubeVSAdapter).installedPolicies
	if len(installed) != 1 || installed[0].AllowOut == nil || !slices.Equal(*installed[0].AllowOut, original.cfg.OperatorAllowOut) {
		t.Fatalf("initial policy missing operator grants: %+v", installed)
	}

	// Restart with a different operator list and missing TAP metadata.
	state := original.states[id]
	original.tapAdapter.Close(state.tap.File)
	c := newRecoverTestController(t)
	c.cfg.OperatorAllowOut = []string{"10.204.0.10/32", "10.96.0.10:53:udp", "10.20.0.5:icmp"}
	c.store = original.store
	c.tapAdapter.(*fakeTapDeviceAdapter).listResult = map[string]*tapDevice{state.TapName: recoverTap(&state.persistedState)}
	if err := c.recover(); err != nil {
		t.Fatal(err)
	}
	adapter := c.cubevsAdapter.(*fakeCubeVSAdapter)
	// The fake has no pinned metadata. Stage deny-all without operator
	// grants until the restored steering policy can be confirmed.
	assertBootstrapDeny(t, adapter)
	ctx := context.Background()
	c.reconcilePolicies(ctx, false)
	checkInstalled := func(grants []string, revision uint64) {
		t.Helper()
		installed := adapter.updatedPolicies[len(adapter.updatedPolicies)-1].opts.AllowOut
		if installed == nil || !slices.Equal(*installed, grants) {
			t.Fatalf("TAP grants = %v, want %v", installed, grants)
		}
		saved, err := c.store.Load(id, StateFileSuccess)
		if err != nil || !slices.Equal(saved.OperatorAllowOut, grants) || !slices.Equal(saved.CubeNetworkConfig.AllowOut, caller.AllowOut) {
			t.Fatalf("incorrect saved grants: %+v err=%v", saved, err)
		}
		want, err := toEgressInput(withOperatorAllowOut(caller, grants))
		if err != nil {
			t.Fatal(err)
		}
		version := cubeegress.PolicyVersion{PolicyID: id, Revision: revision, Digest: want.Version(id).Digest}
		dump, err := c.DumpEgressPolicies(ctx)
		body := dump[state.SandboxIP]
		proxy := c.cubeEgressAdapter.(*fakeCubeEgressAdapter).status
		if err != nil || saved.PolicyRevision != revision || saved.PolicyDigest != version.Digest ||
			body["digest"] != version.Digest || body["revision"] != revision ||
			proxy.PolicyVersion != version || proxy.StreamDigest != version.Digest || proxy.StreamRevision != revision {
			t.Fatalf("policy mismatch after replay: saved=%d dump=%v proxy=%+v err=%v", saved.PolicyRevision, body, proxy, err)
		}
	}
	checkInstalled(original.cfg.OperatorAllowOut, state.PolicyRevision)
	// Even a replacement with identical caller input picks up new node grants.
	if err := c.UpdateNetworkPolicy(ctx, &UpdateNetworkPolicyRequest{SandboxID: id, CubeNetworkConfig: caller}); err != nil {
		t.Fatal(err)
	}
	checkInstalled(c.cfg.OperatorAllowOut, state.PolicyRevision+1)
	adapter.updatedPolicies = nil
	for i, targets := range [][]string{{"203.0.113.0/24"}, {"api.example.com"}, nil} {
		if err := c.UpdateNetworkPolicy(context.Background(), &UpdateNetworkPolicyRequest{SandboxID: id, CubeNetworkConfig: &CubeNetworkConfig{AllowInternetAccess: &block, AllowOut: targets}}); err != nil {
			t.Fatal(err)
		}
		want := c.cfg.OperatorAllowOut
		if i == 0 {
			want = append(slices.Clone(targets), want...)
		}
		actual := adapter.updatedPolicies[i].opts.AllowOut
		if actual == nil || !slices.Equal(*actual, want) {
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
	scheme := "http"
	port := 8080
	cfg := &CubeNetworkConfig{
		Rules: []*EgressRule{
			{
				Name:  "l7-http",
				Match: &EgressRuleMatch{Host: &host, Scheme: &scheme, Port: &port},
			},
			{
				Name:  "l7-cidr32-default-http",
				Match: &EgressRuleMatch{Host: &hostCIDR, Scheme: &scheme},
			},
		},
	}
	got := withOperatorAllowOut(cfg, []string{
		"10.20.0.5/32:8080:TCP",
		"10.20.0.5:8443:tcp",
		"10.20.0.5:icmp",
		"10.20.0.6:80:tcp",
		"10.20.0.6:443:tcp",
		"10.20.0.6:8080:tcp",
	})
	for _, shadowed := range []string{"10.20.0.5:8080:tcp", "10.20.0.6:80:tcp"} {
		if slices.Contains(got.AllowOut, shadowed) {
			t.Fatalf("expected L7-covered port rule %q to be skipped so L7 wins: %v", shadowed, got.AllowOut)
		}
	}
	for _, kept := range []string{"10.20.0.5:8443:tcp", "10.20.0.5:icmp", "10.20.0.6:443:tcp", "10.20.0.6:8080:tcp"} {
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
