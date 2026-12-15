// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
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
		c.syncGlobalEgressPolicy()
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
	for _, data := range []string{`{"revision":`, `{"revision":0,"spec":{"deny_enabled":false,"allow_out":[],"deny_out":[]}}`} {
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
	c.syncGlobalEgressPolicy()
	if _, err := c.EnsureNetwork(ctx, &EnsureNetworkRequest{SandboxID: "new"}); err != nil {
		t.Fatalf("valid empty policy should admit new networks: %v", err)
	}
}

func TestGlobalEgressSyncAndRetry(t *testing.T) {
	c, fake := newGlobalEgressController(t)
	path := c.cfg.GlobalEgressPolicyPath
	spec := globalegress.Spec{DenyEnabled: true, DenyOut: []string{"10.0.0.0/8"}, AllowOut: []string{"10.0.0.5:443:tcp"}}
	writeGlobalPolicy(t, path, 2, spec)
	c.syncGlobalEgressPolicy()
	c.syncGlobalEgressPolicy()
	if len(fake.syncedGlobalPolicies) != 1 || !slices.Equal(fake.syncedGlobalPolicies[0].AllowOut, spec.AllowOut) ||
		!slices.Equal(fake.syncedGlobalPolicies[0].DenyOut, spec.DenyOut) {
		t.Fatalf("expected one sync without implicit rules: %+v", fake.syncedGlobalPolicies)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	c.syncGlobalEgressPolicy()
	if st := cubeletconfig.GetGlobalEgressAppliedStatus(); st.LastError == "" || st.AppliedRevision != 2 || len(fake.syncedGlobalPolicies) != 1 {
		t.Fatalf("runtime file loss must preserve previous policy: %+v", st)
	}
	writeGlobalPolicy(t, path, 2, spec)
	c.syncGlobalEgressPolicy()
	fake.syncGlobalPolicyErr = errors.New("partial update")
	writeGlobalPolicy(t, path, 3, globalegress.Spec{})
	c.syncGlobalEgressPolicy()
	if st := cubeletconfig.GetGlobalEgressAppliedStatus(); st.AppliedRevision != 2 || st.LastError == "" {
		t.Fatalf("failed update must not advance revision: %+v", st)
	}
	fake.syncGlobalPolicyErr = nil
	writeGlobalPolicy(t, path, 2, spec)
	c.syncGlobalEgressPolicy()
	if st := cubeletconfig.GetGlobalEgressAppliedStatus(); st.LastError != "" || len(fake.syncedGlobalPolicies) != 4 {
		t.Fatalf("rollback after partial update must reconcile the maps: %+v", st)
	}
	spec.DenyEnabled = false
	writeGlobalPolicy(t, path, 4, spec)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.watchGlobalEgressPolicy(ctx, 10*time.Millisecond)
	}()
	defer func() { cancel(); <-done }()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		if st := cubeletconfig.GetGlobalEgressAppliedStatus(); st.AppliedRevision == 4 {
			if st.DenyCount != 0 || st.AllowCount != 1 || st.LastError != "" {
				t.Fatalf("disabling deny must keep allow rules: %+v", st)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("watcher did not converge")
}
