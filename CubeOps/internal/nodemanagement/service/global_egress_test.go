// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
)

func boolPtr(v bool) *bool { return &v }

func fullReplaceReq(rev int64, spec globalegress.Spec) *model.GlobalEgressReplaceRequest {
	deny := append([]string(nil), spec.DenyOut...)
	allow := append([]string(nil), spec.AllowOut...)
	return &model.GlobalEgressReplaceRequest{
		Revision: int64Ptr(rev),
		SpecInput: globalegress.SpecInput{
			Enabled:             boolPtr(spec.Enabled),
			DenyOut:             &deny,
			AllowOut:            &allow,
			AutoAllowDefaultDNS: boolPtr(spec.AutoAllowDefaultDNS),
			AutoDenyNodeLocal:   boolPtr(spec.AutoDenyNodeLocal),
		},
	}
}

func TestGlobalEgressBootstrapInitializesOnce(t *testing.T) {
	ctx := context.Background()
	svc, fs := newTestService(t)

	// Fresh install seeds defaults (enabled=false) with rev=1 and 14 RFC 6890 CIDRs.
	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, false); err != nil {
		t.Fatalf("bootstrap fresh: %v", err)
	}
	policy, err := svc.GetGlobalEgressPolicy(ctx)
	if err != nil {
		t.Fatalf("get policy: %v", err)
	}
	if policy.Spec.Enabled || policy.Revision != 1 {
		t.Fatalf("unexpected initial policy: enabled=%v rev=%d", policy.Spec.Enabled, policy.Revision)
	}
	if len(policy.Spec.DenyOut) != len(globalegress.DefaultDenyOutCIDRs) {
		t.Fatalf("expected default deny_out len=%d, got %d", len(globalegress.DefaultDenyOutCIDRs), len(policy.Spec.DenyOut))
	}

	// Subsequent restarts/upgrades with enabled=true NEVER overwrite an existing row.
	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, true); err != nil {
		t.Fatalf("bootstrap on existing row: %v", err)
	}
	after, err := svc.GetGlobalEgressPolicy(ctx)
	if err != nil {
		t.Fatalf("get policy after restart: %v", err)
	}
	if after.Revision != 1 || after.Spec.Enabled {
		t.Fatalf("existing policy was overwritten by bootstrap: %+v", after)
	}

	// Runtime PUT replaces the entire spec and bumps revision.
	nextSpec := globalegress.DefaultSpec()
	nextSpec.Enabled = true
	nextSpec.AllowOut = []string{"10.30.0.10:8080:tcp"}
	updated, err := svc.ReplaceGlobalEgressPolicy(ctx, fullReplaceReq(1, nextSpec), "alice")
	if err != nil {
		t.Fatalf("replace runtime: %v", err)
	}
	if updated.Revision != 2 || !updated.Spec.Enabled || len(updated.Spec.AllowOut) != 1 {
		t.Fatalf("unexpected updated policy: %+v", updated)
	}
	if len(fs.ops) == 0 || fs.ops[len(fs.ops)-1].Type != model.OpSetGlobalEgress || fs.ops[len(fs.ops)-1].Operator != "alice" {
		t.Fatalf("expected OpSetGlobalEgress audit record by alice, got %+v", fs.ops)
	}
}

func TestGlobalEgressReplaceStrictValidationAndCAS(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestService(t)

	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, false); err != nil {
		t.Fatal(err)
	}

	// Missing required fields (partial PUT) is rejected with ErrGlobalEgressValidation (400).
	partialCases := []*model.GlobalEgressReplaceRequest{
		nil,
		{SpecInput: globalegress.SpecInput{Enabled: boolPtr(true)}},
		{Revision: int64Ptr(1), SpecInput: globalegress.SpecInput{Enabled: boolPtr(true)}},
		{Revision: int64Ptr(0), SpecInput: globalegress.SpecInput{Enabled: boolPtr(true), DenyOut: &[]string{}, AllowOut: &[]string{}, AutoAllowDefaultDNS: boolPtr(true), AutoDenyNodeLocal: boolPtr(true)}},
	}
	for i, tc := range partialCases {
		if _, err := svc.ReplaceGlobalEgressPolicy(ctx, tc, "ops-a"); !errors.Is(err, service.ErrGlobalEgressValidation) {
			t.Errorf("case %d: err=%v, want ErrGlobalEgressValidation", i, err)
		}
	}

	// Full replace with matching revision succeeds and advances revision to 2.
	enabledSpec := globalegress.DefaultSpec()
	enabledSpec.Enabled = true
	v2, err := svc.ReplaceGlobalEgressPolicy(ctx, fullReplaceReq(1, enabledSpec), "ops-a")
	if err != nil {
		t.Fatalf("replace rev 1: %v", err)
	}
	if v2.Revision != 2 || !v2.Spec.Enabled {
		t.Fatalf("expected rev=2 enabled=true, got rev=%d enabled=%v", v2.Revision, v2.Spec.Enabled)
	}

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
	if v3.Revision != 3 || v3.Spec.Enabled || len(v3.Spec.DenyOut) != len(globalegress.DefaultDenyOutCIDRs) {
		t.Fatalf("unexpected v3: %+v", v3)
	}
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
