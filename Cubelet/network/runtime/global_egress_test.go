// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	cubeletconfig "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
)

func newGlobalEgressController(t *testing.T) (*NetworkController, *fakeCubeVSAdapter) {
	t.Helper()
	cubeletconfig.ResetGlobalEgressAppliedStatus()
	t.Cleanup(cubeletconfig.ResetGlobalEgressAppliedStatus)
	c := newCreateTestController(t, nil)
	c.cfg.GlobalEgressPolicyPath = filepath.Join(t.TempDir(), globalegress.PolicyFileName)
	return c, c.cubevsAdapter.(*fakeCubeVSAdapter)
}

func writeGlobalPolicy(t *testing.T, path string, rev int64, spec globalegress.Spec) {
	t.Helper()
	policy, err := globalegress.NormalizePolicyFile(globalegress.PolicyFile{Revision: rev, Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := globalegress.EncodePolicyFile(policy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".tmp", raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
}

func TestGlobalEgressGatesOnlyNewNetworksUntilApplied(t *testing.T) {
	c, fake := newGlobalEgressController(t)
	ctx := context.Background()
	path := c.cfg.GlobalEgressPolicyPath
	registerActiveSandbox(t, c, "existing", nil, nil)
	checkWaiting := func() {
		t.Helper()
		c.syncGlobalEgressPolicy(false)
		if st := cubeletconfig.GetGlobalEgressAppliedStatus(); st.AppliedRevision != 0 || st.LastError == "" {
			t.Fatalf("expected waiting status, got %+v", st)
		}
		if _, err := c.EnsureNetwork(ctx, &EnsureNetworkRequest{SandboxID: "new"}); !errors.Is(err, cubeletconfig.ErrGlobalEgressNotReady) {
			t.Fatalf("expected admission to wait, got %v", err)
		}
		if _, err := c.EnsureNetwork(ctx, &EnsureNetworkRequest{SandboxID: "existing"}); err != nil {
			t.Fatalf("existing network must still be returned: %v", err)
		}
	}
	checkWaiting()
	for _, data := range []string{`{"revision":`, `{"revision":0,"spec":{"allow_out":[],"deny_out":[]}}`} {
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		checkWaiting()
	}
	if len(fake.syncedGlobalPolicies) != 0 {
		t.Fatal("missing/invalid files must not clear pinned maps")
	}
	writeGlobalPolicy(t, path, 1, globalegress.Spec{})
	fake.syncGlobalPolicyErr = errors.New("map busy")
	checkWaiting()
	fake.syncGlobalPolicyErr = nil
	c.syncGlobalEgressPolicy(false)
	if _, err := c.EnsureNetwork(ctx, &EnsureNetworkRequest{SandboxID: "new"}); err != nil {
		t.Fatalf("valid empty policy should admit new networks: %v", err)
	}
}

func TestGlobalEgressSyncAndRetry(t *testing.T) {
	c, fake := newGlobalEgressController(t)
	path := c.cfg.GlobalEgressPolicyPath
	spec := globalegress.Spec{DenyOut: []string{"10.0.0.0/8"}, AllowOut: []string{"10.0.0.5:443:tcp"}}

	// Default node-local toggle is false: allow_out is applied, deny_out is skipped.
	writeGlobalPolicy(t, path, 1, spec)
	c.syncGlobalEgressPolicy(false)
	c.syncGlobalEgressPolicy(false)
	if len(fake.syncedGlobalPolicies) != 1 || !slices.Equal(fake.syncedGlobalPolicies[0].AllowOut, spec.AllowOut) ||
		len(fake.syncedGlobalPolicies[0].DenyOut) != 0 {
		t.Fatalf("expected deny_out skipped when local toggle is false: %+v", fake.syncedGlobalPolicies)
	}
	if st := cubeletconfig.GetGlobalEgressAppliedStatus(); st.DenyEnabled || st.DenyCount != 0 || st.AllowCount != 1 {
		t.Fatalf("unexpected status when deny disabled: %+v", st)
	}

	// Flipping local toggle to true with unchanged policy file must trigger re-sync.
	c.syncGlobalEgressPolicy(true)
	c.syncGlobalEgressPolicy(true)
	if len(fake.syncedGlobalPolicies) != 2 || !slices.Equal(fake.syncedGlobalPolicies[1].AllowOut, spec.AllowOut) ||
		!slices.Equal(fake.syncedGlobalPolicies[1].DenyOut, spec.DenyOut) {
		t.Fatalf("expected re-sync on local toggle enable: %+v", fake.syncedGlobalPolicies)
	}
	if st := cubeletconfig.GetGlobalEgressAppliedStatus(); !st.DenyEnabled || st.DenyCount != 1 || st.AllowCount != 1 {
		t.Fatalf("unexpected status when deny enabled: %+v", st)
	}

	writeGlobalPolicy(t, path, 2, spec)
	c.syncGlobalEgressPolicy(true)
	if len(fake.syncedGlobalPolicies) != 3 {
		t.Fatalf("expected revision update sync, got %d syncs", len(fake.syncedGlobalPolicies))
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	c.syncGlobalEgressPolicy(true)
	if st := cubeletconfig.GetGlobalEgressAppliedStatus(); st.LastError == "" || st.AppliedRevision != 2 || len(fake.syncedGlobalPolicies) != 3 {
		t.Fatalf("runtime file loss must preserve previous policy: %+v", st)
	}
	writeGlobalPolicy(t, path, 2, spec)
	c.syncGlobalEgressPolicy(true)
	fake.syncGlobalPolicyErr = errors.New("partial update")
	writeGlobalPolicy(t, path, 3, globalegress.Spec{})
	c.syncGlobalEgressPolicy(false)
	if st := cubeletconfig.GetGlobalEgressAppliedStatus(); st.AppliedRevision != 2 || !st.DenyEnabled || st.LastError == "" {
		t.Fatalf("failed update must not advance revision: %+v", st)
	}
	fake.syncGlobalPolicyErr = nil
	writeGlobalPolicy(t, path, 2, spec)
	c.syncGlobalEgressPolicy(true)
	if st := cubeletconfig.GetGlobalEgressAppliedStatus(); st.LastError != "" || len(fake.syncedGlobalPolicies) != 6 {
		t.Fatalf("rollback after partial update must reconcile the maps: %+v", st)
	}

	// Polling loop reconciles local toggle disable without policy file changes.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.watchGlobalEgressPolicy(ctx, 10*time.Millisecond)
	}()
	defer func() { cancel(); <-done }()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		if st := cubeletconfig.GetGlobalEgressAppliedStatus(); !st.DenyEnabled && st.DenyCount == 0 && st.AllowCount == 1 && st.LastError == "" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("watcher did not converge on local toggle disable")
}

func TestOperatorAllowlistLifecycle(t *testing.T) {
	c := newCreateTestController(t, nil)
	c.cfg.OperatorAllowOut = []string{"10.204.0.10/32", "10.20.0.0/24"}
	block := false
	caller := &CubeNetworkConfig{AllowInternetAccess: &block, AllowOut: []string{"api.example.com"}}
	// Both first installation and recovery replacement must layer the same grant.
	if err := c.registerCubeVSTap(77, net.ParseIP("10.30.0.7"), "sb-platform", caller); err != nil {
		t.Fatal(err)
	}
	if err := c.replaceCubeVSTap(77, net.ParseIP("10.30.0.7"), "sb-platform", caller); err != nil {
		t.Fatal(err)
	}
	for _, installed := range c.cubevsAdapter.(*fakeCubeVSAdapter).installedPolicies {
		if installed.AllowOut == nil || !slices.Contains(*installed.AllowOut, "10.204.0.10/32") || !slices.Contains(*installed.AllowOut, "10.20.0.0/24") {
			t.Fatal("create/recovery lost operator allowlist", installed.AllowOut)
		}
	}
	state := registerActiveSandbox(t, c, "sb-platform", caller, []string{"10.204.0.10/32"})
	for _, targets := range [][]string{{"203.0.113.0/24"}, {"api.example.com"}, nil} {
		if err := c.UpdateNetworkPolicy(context.Background(), &UpdateNetworkPolicyRequest{SandboxID: "sb-platform", CubeNetworkConfig: &CubeNetworkConfig{AllowInternetAccess: &block, AllowOut: targets}}); err != nil {
			t.Fatal(err)
		}
		updates := c.cubevsAdapter.(*fakeCubeVSAdapter).updatedPolicies
		actual := *updates[len(updates)-1].opts.AllowOut
		for _, cidr := range c.cfg.OperatorAllowOut {
			if !slices.Contains(actual, cidr) {
				t.Fatalf("operator allowlist missing after update: %v", actual)
			}
		}
		if slices.Contains(state.CubeNetworkConfig.AllowOut, "10.20.0.0/24") {
			t.Fatal("operator allowlist leaked into persisted caller policy")
		}
	}
	// Revocation on restart/recovery must not replay a formerly configured grant.
	c.cfg.OperatorAllowOut = nil
	if err := c.updateCubeVSTapPolicy(77, "sb-platform", state.CubeNetworkConfig); err != nil {
		t.Fatal(err)
	}
	updates := c.cubevsAdapter.(*fakeCubeVSAdapter).updatedPolicies
	actual := updates[len(updates)-1].opts.AllowOut
	if actual != nil && slices.Contains(*actual, "10.20.0.0/24") {
		t.Fatal("revoked operator CIDR survived")
	}
	if len(caller.AllowOut) != 1 {
		t.Fatal("caller policy mutated")
	}
}

func TestOperatorAllowlistEmptyAndNilPolicy(t *testing.T) {
	if withOperatorAllowOut(nil, nil) != nil {
		t.Fatal("empty deployment must preserve nil policy")
	}
	got := withOperatorAllowOut(nil, []string{"10.204.0.10/32"})
	if !slices.Contains(got.AllowOut, "10.204.0.10/32") {
		t.Fatal(got)
	}
}
