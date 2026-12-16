// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/config"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/store"
	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
)

func boolPtr(v bool) *bool { return &v }

// Simulate a second instance whose initial read happened before the first insert.
type staleBootstrapStore struct{ *fakeNodeStore }

func (staleBootstrapStore) GetClusterGlobalEgressPolicy(context.Context) (*store.ClusterGlobalEgressPolicy, error) {
	return nil, store.ErrNotFound
}

func fullReplaceReq(rev int64, spec globalegress.Spec) *model.GlobalEgressReplaceRequest {
	deny := append([]string(nil), spec.DenyOut...)
	allow := append([]string(nil), spec.AllowOut...)
	return &model.GlobalEgressReplaceRequest{
		Revision: int64Ptr(rev),
		SpecInput: globalegress.SpecInput{
			DenyEnabled: boolPtr(spec.DenyEnabled),
			DenyOut:     &deny,
			AllowOut:    &allow,
		},
	}
}

func TestGlobalEgressBootstrapInitializesOnce(t *testing.T) {
	ctx := context.Background()
	svc, fs := newTestService(t)

	// GET must not race startup by inserting an unconfigured policy.
	_, err := svc.GetGlobalEgressPolicy(ctx)
	require.ErrorIs(t, err, store.ErrNotFound)
	require.Nil(t, fs.globalEgressPolicy)

	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, config.GlobalEgressConfig{}); err != nil {
		t.Fatalf("bootstrap fresh: %v", err)
	}
	policy, err := svc.GetGlobalEgressPolicy(ctx)
	if err != nil {
		t.Fatalf("get policy: %v", err)
	}
	require.Equal(t, int64(1), policy.Revision)
	require.Equal(t, globalegress.DefaultSpec(), policy.Spec)
	require.Len(t, policy.Spec.DenyOut, 14)

	// Subsequent restarts ignore even malformed bootstrap lists.
	cfg := config.GlobalEgressConfig{DenyOutEnabled: true, InitialDenyOut: "bad"}
	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, cfg); err != nil {
		t.Fatalf("bootstrap on existing row: %v", err)
	}
	after, err := svc.GetGlobalEgressPolicy(ctx)
	if err != nil {
		t.Fatalf("get policy after restart: %v", err)
	}
	require.Equal(t, policy, after)

	// Runtime PUT replaces the entire spec and bumps revision.
	nextSpec := globalegress.DefaultSpec()
	nextSpec.DenyEnabled = true
	nextSpec.AllowOut = []string{"10.30.0.10:8080:tcp"}
	updated, err := svc.ReplaceGlobalEgressPolicy(ctx, fullReplaceReq(1, nextSpec), "alice")
	if err != nil {
		t.Fatalf("replace runtime: %v", err)
	}
	if updated.Revision != 2 || !updated.Spec.DenyEnabled || len(updated.Spec.AllowOut) != 1 {
		t.Fatalf("unexpected updated policy: %+v", updated)
	}
	if len(fs.ops) == 0 || fs.ops[len(fs.ops)-1].Type != model.OpSetGlobalEgress || fs.ops[len(fs.ops)-1].Operator != "alice" {
		t.Fatalf("expected OpSetGlobalEgress audit record by alice, got %+v", fs.ops)
	}
	require.NoError(t, svc.BootstrapClusterGlobalEgressPolicy(ctx, config.GlobalEgressConfig{}))
	second := service.NewNodeService(staleBootstrapStore{fs}, service.DeclaredVersionInfo{})
	require.NoError(t, second.BootstrapClusterGlobalEgressPolicy(ctx, config.GlobalEgressConfig{}))
	after, err = svc.GetGlobalEgressPolicy(ctx)
	require.NoError(t, err)
	require.Equal(t, updated, after)
}

func TestGlobalEgressBootstrapOverrides(t *testing.T) {
	ctx := context.Background()
	for csv, want := range map[string][]string{
		"[]":                                    {},
		"10.1.2.3/8, 10.0.0.0/8,192.168.0.0/16": {"10.0.0.0/8", "192.168.0.0/16"},
	} {
		svc, _ := newTestService(t)
		cfg := config.GlobalEgressConfig{
			DenyOutEnabled: true, InitialDenyOut: csv,
			InitialAllowOut: "10.0.0.2:53:udp, 10.0.0.2/32:53:UDP,10.1.0.0/16,10.0.0.2:53:tcp",
		}
		require.NoError(t, svc.BootstrapClusterGlobalEgressPolicy(ctx, cfg))
		got, err := svc.GetGlobalEgressPolicy(ctx)
		require.NoError(t, err)
		require.True(t, got.Spec.DenyEnabled)
		require.Equal(t, want, got.Spec.DenyOut)
		require.Equal(t, []string{"10.0.0.2:53:tcp", "10.0.0.2:53:udp", "10.1.0.0/16"}, got.Spec.AllowOut)
	}
}

func TestGlobalEgressBootstrapRejectsInvalidEntries(t *testing.T) {
	tooMany := strings.Repeat("10.0.0.0/8,", globalegress.MaxUserEntries) + "10.0.0.0/8"
	for _, cfg := range []config.GlobalEgressConfig{
		{InitialDenyOut: "10.0.0.1"},
		{InitialDenyOut: "10.0.0.0/8,"},
		{InitialAllowOut: "10.0.0.1:53"},
		{InitialAllowOut: "10.0.0.1:53:udp,,10.1.0.0/16"},
		{InitialAllowOut: tooMany},
		{InitialDenyOut: tooMany},
	} {
		svc, fs := newTestService(t)
		err := svc.BootstrapClusterGlobalEgressPolicy(context.Background(), cfg)
		require.ErrorIs(t, err, globalegress.ErrValidation)
		require.Nil(t, fs.globalEgressPolicy)
	}
}

func TestGlobalEgressReplaceStrictValidationAndCAS(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestService(t)

	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, config.GlobalEgressConfig{}); err != nil {
		t.Fatal(err)
	}

	// Missing required fields (partial PUT) is rejected with ErrGlobalEgressValidation (400).
	partialCases := []*model.GlobalEgressReplaceRequest{
		nil,
		{SpecInput: globalegress.SpecInput{DenyEnabled: boolPtr(true)}},
		{Revision: int64Ptr(1), SpecInput: globalegress.SpecInput{DenyEnabled: boolPtr(true)}},
		{Revision: int64Ptr(1), SpecInput: globalegress.SpecInput{DenyOut: &[]string{}, AllowOut: &[]string{}}},
		fullReplaceReq(0, globalegress.DefaultSpec()),
		fullReplaceReq(1, globalegress.Spec{AllowOut: []string{"10.1.0.1:53"}}),
	}
	for i, tc := range partialCases {
		if _, err := svc.ReplaceGlobalEgressPolicy(ctx, tc, "ops-a"); !errors.Is(err, service.ErrGlobalEgressValidation) {
			t.Errorf("case %d: err=%v, want ErrGlobalEgressValidation", i, err)
		}
	}

	// Full replace with matching revision succeeds and advances revision to 2.
	enabledSpec := globalegress.DefaultSpec()
	enabledSpec.DenyEnabled = true
	enabledSpec.AllowOut = []string{"10.1.2.3/0"}
	v2, err := svc.ReplaceGlobalEgressPolicy(ctx, fullReplaceReq(1, enabledSpec), "ops-a")
	if err != nil {
		t.Fatalf("replace rev 1: %v", err)
	}
	require.Equal(t, int64(2), v2.Revision)
	require.True(t, v2.Spec.DenyEnabled)
	require.Equal(t, []string{"0.0.0.0/0"}, v2.Spec.AllowOut)

	// Stale revision 1 fails immediately with ErrGlobalEgressRevisionConflict (409).
	disabledSpec := globalegress.DefaultSpec()
	if _, err := svc.ReplaceGlobalEgressPolicy(ctx, fullReplaceReq(1, disabledSpec), "ops-b"); !errors.Is(err, service.ErrGlobalEgressRevisionConflict) {
		t.Fatalf("expected ErrGlobalEgressRevisionConflict, got %v", err)
	}

	// Updated revision 2 succeeds and advances revision to 3.
	v3, err := svc.ReplaceGlobalEgressPolicy(ctx, fullReplaceReq(2, disabledSpec), "ops-b")
	if err != nil {
		t.Fatalf("replace rev 2: %v", err)
	}
	require.Equal(t, int64(3), v3.Revision)
	require.Equal(t, disabledSpec, v3.Spec)
}

func TestGlobalEgressHeartbeatInMemorySnapshot(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestService(t)

	regSnap, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "node-1",
		HostIP: "10.0.0.1",
		GlobalEgress: &model.GlobalEgressReport{
			AppliedRevision: 2,
			DenyCount:       16,
			AllowCount:      2,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if regSnap.GlobalEgress == nil || regSnap.GlobalEgress.AppliedRevision != 2 || regSnap.GlobalEgress.LastError != "" {
		t.Fatalf("unexpected register snapshot global egress: %+v", regSnap.GlobalEgress)
	}

	// Heartbeat with last_error updates the returned snapshot in memory.
	hbSnap, err := svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		GlobalEgress: &model.GlobalEgressReport{
			AppliedRevision: 2,
			DenyCount:       16,
			LastError:       "bpf map full",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if hbSnap.GlobalEgress == nil || hbSnap.GlobalEgress.LastError != "bpf map full" {
		t.Fatalf("expected last_error on heartbeat snapshot, got %+v", hbSnap.GlobalEgress)
	}
}
