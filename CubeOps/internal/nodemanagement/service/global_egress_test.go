// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
)

func boolPtr(v bool) *bool { return &v }

func TestGlobalEgressBootstrapAndUpgradeSafety(t *testing.T) {
	ctx := context.Background()
	svc, fs := newTestService(t)

	// Fresh install seeds defaults (enabled=true) with source="bootstrap", rev=1.
	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, model.GlobalEgressBootstrapConfig{}); err != nil {
		t.Fatalf("bootstrap fresh: %v", err)
	}
	view, err := svc.GetGlobalEgressView(ctx)
	if err != nil {
		t.Fatalf("get view: %v", err)
	}
	if !view.Spec.Enabled || view.Revision != 1 || view.Source != model.GlobalEgressSourceBootstrap {
		t.Fatalf("unexpected initial view: enabled=%v rev=%d source=%s", view.Spec.Enabled, view.Revision, view.Source)
	}
	if len(view.Spec.DenyOut) != len(model.DefaultGlobalEgressDenyOut()) {
		t.Fatalf("expected default deny_out len=%d, got %d", len(model.DefaultGlobalEgressDenyOut()), len(view.Spec.DenyOut))
	}

	// Re-running with identical config is a no-op (revision stays 1).
	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, model.GlobalEgressBootstrapConfig{}); err != nil {
		t.Fatalf("bootstrap idempotent: %v", err)
	}
	if fs.globalEgressPolicy.Revision != 1 {
		t.Fatalf("expected revision 1 after idempotent bootstrap, got %d", fs.globalEgressPolicy.Revision)
	}

	// Changing bootstrap config updates a source="bootstrap" row (e.g., enabled=false).
	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, model.GlobalEgressBootstrapConfig{
		Enabled:  boolPtr(false),
		AllowOut: []string{"10.20.0.5:443:tcp"},
	}); err != nil {
		t.Fatalf("bootstrap update: %v", err)
	}
	view, err = svc.GetGlobalEgressView(ctx)
	if err != nil {
		t.Fatalf("get view after bootstrap update: %v", err)
	}
	if view.Revision != 2 || view.Spec.Enabled {
		t.Fatalf("expected rev=2 enabled=false, got rev=%d enabled=%v", view.Revision, view.Spec.Enabled)
	}

	// Runtime PUT switches source="runtime" and bumps revision.
	allow := []string{"10.30.0.10:8080:tcp"}
	updated, err := svc.ReplaceGlobalEgressPolicy(ctx, &model.GlobalEgressReplaceRequest{
		Revision: int64Ptr(2),
		Enabled:  boolPtr(true),
		AllowOut: &allow,
	}, "alice")
	if err != nil {
		t.Fatalf("replace runtime: %v", err)
	}
	if updated.Revision != 3 || updated.Source != model.GlobalEgressSourceRuntime || !updated.Spec.Enabled {
		t.Fatalf("unexpected runtime view: rev=%d source=%s enabled=%v", updated.Revision, updated.Source, updated.Spec.Enabled)
	}
	// Audit operation is recorded in t_cube_node_operation.
	if len(fs.ops) == 0 || fs.ops[len(fs.ops)-1].Type != model.OpSetGlobalEgress || fs.ops[len(fs.ops)-1].Operator != "alice" {
		t.Fatalf("expected OpSetGlobalEgress audit record by alice, got %+v", fs.ops)
	}

	// Subsequent restart/upgrade with different bootstrap config MUST NOT overwrite source="runtime".
	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, model.GlobalEgressBootstrapConfig{
		Enabled:  boolPtr(false),
		AllowOut: []string{"192.168.1.1:80:tcp"},
	}); err != nil {
		t.Fatalf("bootstrap after runtime: %v", err)
	}
	after, err := svc.GetGlobalEgressView(ctx)
	if err != nil {
		t.Fatalf("get view after restart: %v", err)
	}
	if after.Revision != 3 || !after.Spec.Enabled || len(after.Spec.AllowOut) != 1 || after.Spec.AllowOut[0] != "10.30.0.10:8080:tcp" {
		t.Fatalf("runtime policy was overwritten by bootstrap: %+v", after)
	}
}

func TestGlobalEgressReplaceOptimisticConcurrency(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestService(t)

	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, model.GlobalEgressBootstrapConfig{}); err != nil {
		t.Fatal(err)
	}

	// Matching revision succeeds and advances revision to 2.
	v2, err := svc.ReplaceGlobalEgressPolicy(ctx, &model.GlobalEgressReplaceRequest{
		Revision: int64Ptr(1),
		Enabled:  boolPtr(false),
	}, "ops-a")
	if err != nil {
		t.Fatalf("replace rev 1: %v", err)
	}
	if v2.Revision != 2 || v2.Spec.Enabled {
		t.Fatalf("expected rev=2 enabled=false, got rev=%d enabled=%v", v2.Revision, v2.Spec.Enabled)
	}

	// Stale revision 1 fails with ErrGlobalEgressRevisionConflict (HTTP 409).
	_, err = svc.ReplaceGlobalEgressPolicy(ctx, &model.GlobalEgressReplaceRequest{
		Revision: int64Ptr(1),
		Enabled:  boolPtr(true),
	}, "ops-b")
	if !errors.Is(err, service.ErrGlobalEgressRevisionConflict) {
		t.Fatalf("expected ErrGlobalEgressRevisionConflict, got %v", err)
	}

	// Nil revision preserves stored rules while applying requested change.
	v3, err := svc.ReplaceGlobalEgressPolicy(ctx, &model.GlobalEgressReplaceRequest{
		Enabled: boolPtr(true),
	}, "ops-b")
	if err != nil {
		t.Fatalf("replace without revision: %v", err)
	}
	if v3.Revision != 3 || !v3.Spec.Enabled || len(v3.Spec.DenyOut) != len(model.DefaultGlobalEgressDenyOut()) {
		t.Fatalf("unexpected v3: %+v", v3)
	}
}

func TestGlobalEgressConvergenceByRevision(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestService(t)

	if err := svc.BootstrapClusterGlobalEgressPolicy(ctx, model.GlobalEgressBootstrapConfig{}); err != nil {
		t.Fatal(err)
	}
	// Bump to revision 2.
	v2, err := svc.ReplaceGlobalEgressPolicy(ctx, &model.GlobalEgressReplaceRequest{
		Revision: int64Ptr(1),
		Enabled:  boolPtr(true),
	}, "alice")
	if err != nil {
		t.Fatal(err)
	}

	// Register 3 nodes: synced (rev=2), drifted (rev=1), unknown (nil report).
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "node-synced",
		HostIP: "10.0.0.1",
		GlobalEgress: &model.GlobalEgressReport{
			AppliedRevision: v2.Revision,
			DenyCount:       16,
			AllowCount:      2,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "node-drifted",
		HostIP: "10.0.0.2",
		GlobalEgress: &model.GlobalEgressReport{
			AppliedRevision: 1,
			DenyCount:       16,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "node-unknown",
		HostIP: "10.0.0.3",
	}); err != nil {
		t.Fatal(err)
	}

	view, err := svc.GetGlobalEgressView(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if view.SyncedCount != 1 || view.DriftedCount != 1 || view.UnknownCount != 1 {
		t.Fatalf("unexpected counts: synced=%d drifted=%d unknown=%d",
			view.SyncedCount, view.DriftedCount, view.UnknownCount)
	}

	// Heartbeat with last_error flips synced node to drifted even when revision matches.
	if _, err := svc.UpdateNodeStatus(ctx, "node-synced", &model.UpdateNodeStatusRequest{
		GlobalEgress: &model.GlobalEgressReport{
			AppliedRevision: v2.Revision,
			DenyCount:       16,
			LastError:       "bpf map full",
		},
	}); err != nil {
		t.Fatal(err)
	}
	view, err = svc.GetGlobalEgressView(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if view.SyncedCount != 0 || view.DriftedCount != 2 || view.UnknownCount != 1 {
		t.Fatalf("expected synced=0 drifted=2 unknown=1 after error heartbeat, got %d/%d/%d",
			view.SyncedCount, view.DriftedCount, view.UnknownCount)
	}

	// OpsAgent pull spec returns Managed=true, Revision=2, Spec.Enabled=true.
	pull, err := svc.GetOpsAgentGlobalEgressSpec(ctx, "node-synced")
	if err != nil {
		t.Fatalf("pull spec: %v", err)
	}
	if !pull.Managed || pull.Revision != v2.Revision || pull.Spec == nil || !pull.Spec.Enabled {
		t.Fatalf("unexpected pull response: %+v", pull)
	}
}
