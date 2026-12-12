// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/store"
)

// fakePusher stubs OpsAgentPusher.
type fakePusher struct {
	mu               sync.Mutex
	calls            int
	hostIPs          []string
	reqs             []model.OpsAgentPushRequest
	globalEgressReqs []model.OpsAgentGlobalEgressPushRequest
	globalEgressIPs  []string
	applied          bool
	err              error
}

func (f *fakePusher) PushQuota(ctx context.Context, hostIP string, req model.OpsAgentPushRequest) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.hostIPs = append(f.hostIPs, hostIP)
	f.reqs = append(f.reqs, req)
	return f.applied, f.err
}

func (f *fakePusher) PushGlobalEgress(ctx context.Context, hostIP string, req model.OpsAgentGlobalEgressPushRequest) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.globalEgressIPs = append(f.globalEgressIPs, hostIP)
	f.globalEgressReqs = append(f.globalEgressReqs, req)
	return f.applied, f.err
}

// reqByHost pairs each captured request with the hostIP it was sent to
// (hostIPs/reqs are appended together under f.mu, so indices line up).
func (f *fakePusher) reqByHost(hostIP string) model.OpsAgentPushRequest {
	for i, h := range f.hostIPs {
		if h == hostIP {
			return f.reqs[i]
		}
	}
	return model.OpsAgentPushRequest{}
}

func newQuotaTestService(t *testing.T) (*service.NodeService, *fakeNodeStore, *fakePusher) {
	t.Helper()
	svc, fs := newTestService(t)
	fp := &fakePusher{applied: true}
	svc.SetOpsAgentPusher(fp)
	return svc, fs, fp
}

func registerQuotaNode(t *testing.T, svc *service.NodeService) {
	t.Helper()
	_, err := svc.RegisterNode(context.Background(), &model.RegisterNodeRequest{
		NodeID:   "node-q",
		HostIP:   "10.0.0.1",
		Capacity: model.ResourceSnapshot{MilliCPU: 16000, MemoryMB: 39799},
		QuotaCPU: 32000, QuotaMemMB: 49748, MaxMvmNum: 97,
		HostFacts: &model.HostFacts{CPUCount: 16, MemTotalMB: 39799},
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
}

func TestSetNodeQuotaPersistsAuditsPushes(t *testing.T) {
	svc, fs, fp := newQuotaTestService(t)
	ctx := context.Background()
	registerQuotaNode(t, svc)

	view, push, err := svc.ApplyQuotaPatch(ctx, "node-q", &model.QuotaSpecPatch{MCpuLimit: int64Ptr(64000), MemLimit: stringPtr("64Gi"), MvmLimit: int64Ptr(10), CreationConcurrentNum: int64Ptr(5), PausedReleaseRatio: floatPtr(0.5)}, "alice")
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	if !push.Applied {
		t.Fatalf("push result: %+v", push)
	}
	if view.Spec == nil || view.Spec.MCpuLimit != 64000 || view.Spec.Revision != 1 {
		t.Fatalf("view spec: %+v", view.Spec)
	}
	if fp.calls != 1 || fp.hostIPs[0] != "10.0.0.1" {
		t.Fatalf("pusher calls=%d hosts=%v", fp.calls, fp.hostIPs)
	}
	spec, err := fs.GetQuotaSpec(ctx, "node-q")
	if err != nil || spec.MCpuLimit != 64000 || spec.Revision != 1 || spec.UpdatedBy != "alice" {
		t.Fatalf("stored spec: %+v err=%v", spec, err)
	}
	ops, _ := fs.ListOperations(ctx, "node-q", 10)
	if len(ops) != 1 || ops[0].Type != model.OpSetQuota || ops[0].Operator != "alice" {
		t.Fatalf("audit rows: %+v", ops)
	}
	if !strings.Contains(ops[0].Detail, `"paused_release_ratio":0.5`) || !strings.Contains(ops[0].Detail, `"node_managed":true`) {
		t.Fatalf("audit detail must carry ratio and managed flag: %s", ops[0].Detail)
	}
}

func TestApplyQuotaPatchMergesOnlySuppliedFields(t *testing.T) {
	svc, fs, _ := newQuotaTestService(t)
	ctx := context.Background()
	registerQuotaNode(t, svc)

	// Seed a full spec.
	if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", &model.QuotaSpecPatch{
		MCpuLimit: int64Ptr(64000), MemLimit: stringPtr("64Gi"), MvmLimit: int64Ptr(10), CreationConcurrentNum: int64Ptr(5), PausedReleaseRatio: floatPtr(0.5),
	}, "alice"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Patch only mem: other fields must be preserved.
	mem := "32Gi"
	if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", &model.QuotaSpecPatch{MemLimit: &mem}, "bob"); err != nil {
		t.Fatalf("patch mem: %v", err)
	}
	spec, _ := fs.GetQuotaSpec(ctx, "node-q")
	if spec.MCpuLimit != 64000 || spec.MemLimit != "32Gi" || spec.MvmLimit != 10 || spec.CreationConcurrentNum != 5 {
		t.Fatalf("after mem patch: %+v", spec)
	}
	if spec.PausedReleaseRatio == nil || *spec.PausedReleaseRatio != 0.5 {
		t.Fatalf("ratio must survive an unrelated patch: %+v", spec.PausedReleaseRatio)
	}

	// Explicit 0 resets a field to cubelet default.
	zero := int64(0)
	if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", &model.QuotaSpecPatch{MCpuLimit: &zero}, "carol"); err != nil {
		t.Fatalf("patch mcpu=0: %v", err)
	}
	spec, _ = fs.GetQuotaSpec(ctx, "node-q")
	if spec.MCpuLimit != 0 || spec.MemLimit != "32Gi" {
		t.Fatalf("after mcpu=0 patch: %+v", spec)
	}

	// ClearPausedRatio drops the override (inherit the cluster default).
	if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", &model.QuotaSpecPatch{ClearPausedRatio: true}, "dave"); err != nil {
		t.Fatalf("clear ratio: %v", err)
	}
	spec, _ = fs.GetQuotaSpec(ctx, "node-q")
	if spec.PausedReleaseRatio != nil {
		t.Fatalf("ratio must be cleared: %+v", spec.PausedReleaseRatio)
	}
}

func TestApplyQuotaPatchRatioOnlyKeepsClusterManaged(t *testing.T) {
	svc, fs, _ := newQuotaTestService(t)
	ctx := context.Background()
	registerQuotaNode(t, svc)

	// A cluster-managed row: ratio only, overcommit fields unmanaged.
	fs.mu.Lock()
	fs.specs["node-q"] = &store.NodeQuotaSpec{NodeID: "node-q", Revision: 3, NodeManaged: false}
	fs.mu.Unlock()

	// Ratio-only override must NOT flip the row to node-managed.
	if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", &model.QuotaSpecPatch{
		PausedReleaseRatio: floatPtr(0.5),
	}, "alice"); err != nil {
		t.Fatalf("ratio override: %v", err)
	}
	spec, _ := fs.GetQuotaSpec(ctx, "node-q")
	if spec.NodeManaged {
		t.Fatalf("ratio-only patch must keep node_managed=false: %+v", spec)
	}
	if spec.PausedReleaseRatio == nil || *spec.PausedReleaseRatio != 0.5 {
		t.Fatalf("ratio must be 0.5: %+v", spec.PausedReleaseRatio)
	}

	// inherit must also keep the row cluster-managed.
	if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", &model.QuotaSpecPatch{
		ClearPausedRatio: true,
	}, "bob"); err != nil {
		t.Fatalf("inherit: %v", err)
	}
	spec, _ = fs.GetQuotaSpec(ctx, "node-q")
	if spec.NodeManaged {
		t.Fatalf("inherit must keep node_managed=false: %+v", spec)
	}
	if spec.PausedReleaseRatio != nil {
		t.Fatalf("inherit must clear the ratio: %+v", spec.PausedReleaseRatio)
	}

	// Writing an overcommit field promotes the row to node-managed.
	if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", fullOvercommitPatch(64000, "64Gi", 10, 5), "carol"); err != nil {
		t.Fatalf("mcpu patch: %v", err)
	}
	spec, _ = fs.GetQuotaSpec(ctx, "node-q")
	if !spec.NodeManaged {
		t.Fatalf("overcommit write must set node_managed=true: %+v", spec)
	}
}

func TestApplyQuotaPatchRejectsClearWithRatio(t *testing.T) {
	svc, _, _ := newQuotaTestService(t)
	ctx := context.Background()
	registerQuotaNode(t, svc)

	_, _, err := svc.ApplyQuotaPatch(ctx, "node-q", &model.QuotaSpecPatch{
		PausedReleaseRatio: floatPtr(0.5), ClearPausedRatio: true,
	}, "alice")
	if err == nil || !errors.Is(err, service.ErrQuotaValidation) {
		t.Fatalf("want validation error, got %v", err)
	}
}

func TestSetNodeQuotaRevisionBumpsAndCAS(t *testing.T) {
	svc, _, _ := newQuotaTestService(t)
	ctx := context.Background()
	registerQuotaNode(t, svc)

	if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", fullOvercommitPatch(64000, "64Gi", 10, 5), "a"); err != nil {
		t.Fatalf("first set: %v", err)
	}
	if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", &model.QuotaSpecPatch{MvmLimit: int64Ptr(20)}, "b"); err != nil {
		t.Fatalf("second set: %v", err)
	}
	view, _ := svc.GetNodeQuotaView(ctx, "node-q")
	if view.Spec.Revision != 2 {
		t.Fatalf("revision = %d, want 2", view.Spec.Revision)
	}

	// CAS with a stale revision must fail without touching the row.
	_, _, err := svc.ApplyQuotaPatch(ctx, "node-q", &model.QuotaSpecPatch{MvmLimit: int64Ptr(30), ExpectedRevision: int64Ptr(1)}, "c")
	if !errors.Is(err, service.ErrQuotaRevisionConflict) {
		t.Fatalf("want revision conflict, got %v", err)
	}
	view, _ = svc.GetNodeQuotaView(ctx, "node-q")
	if view.Spec.MvmLimit != 20 {
		t.Fatalf("conflicting write must not change the spec: %+v", view.Spec)
	}
}

// A client that read no spec sends expected_revision=0; if a concurrent writer
// created the row first, the write must conflict instead of silently overwriting.
func TestSetNodeQuotaZeroExpectedRevisionConflictsWhenRowExists(t *testing.T) {
	svc, fs, _ := newQuotaTestService(t)
	ctx := context.Background()
	registerQuotaNode(t, svc)

	// Simulate B creating the row after A read "no spec".
	if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", fullOvercommitPatch(64000, "64Gi", 10, 5), "b"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// A submits expected_revision=0 believing there is no row.
	zero := int64(0)
	_, _, err := svc.ApplyQuotaPatch(ctx, "node-q", &model.QuotaSpecPatch{MemLimit: stringPtr("32Gi"), ExpectedRevision: &zero}, "a")
	if !errors.Is(err, service.ErrQuotaRevisionConflict) {
		t.Fatalf("want revision conflict for expected_revision=0 against an existing row, got %v", err)
	}
	spec, _ := fs.GetQuotaSpec(ctx, "node-q")
	if spec.MemLimit != "64Gi" {
		t.Fatalf("A must not overwrite B: mem=%q", spec.MemLimit)
	}
}

func TestSetNodeQuotaRejectsOvercommit(t *testing.T) {
	svc, _, _ := newQuotaTestService(t)
	ctx := context.Background()
	registerQuotaNode(t, svc)

	cases := []struct {
		name  string
		patch *model.QuotaSpecPatch
	}{
		{"cpu over guard", &model.QuotaSpecPatch{MCpuLimit: int64Ptr(16000 * 1000 * 21)}}, // 16 cores, guard 20
		{"mem just over guard", &model.QuotaSpecPatch{MemLimit: stringPtr("119398Mi")}},   // 39799MB * 3 + 1
		{"mem over guard", &model.QuotaSpecPatch{MemLimit: stringPtr("512Gi")}},           // 39799MB * 3 < 524288
		{"bad mem", &model.QuotaSpecPatch{MemLimit: stringPtr("lots")}},
		{"ratio out of range", &model.QuotaSpecPatch{PausedReleaseRatio: floatPtr(2)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", tc.patch, "a"); err == nil {
				t.Fatal("expected rejection")
			}
		})
	}
}

func TestSetNodeQuotaPushFailureStillPersists(t *testing.T) {
	svc, fs, fp := newQuotaTestService(t)
	fp.err = errors.New("agent down")
	ctx := context.Background()
	registerQuotaNode(t, svc)

	_, push, err := svc.ApplyQuotaPatch(ctx, "node-q", fullOvercommitPatch(32000, "64Gi", 10, 5), "a")
	if err != nil {
		t.Fatalf("set must survive push failure: %v", err)
	}
	if push.Applied || push.SkipReason == "" {
		t.Fatalf("push result: %+v", push)
	}
	if _, err := fs.GetQuotaSpec(ctx, "node-q"); err != nil {
		t.Fatalf("spec must be persisted for pull reconcile: %v", err)
	}
}

func TestGetNodeQuotaViewDrift(t *testing.T) {
	svc, _, _ := newQuotaTestService(t)
	ctx := context.Background()
	registerQuotaNode(t, svc)

	// No spec yet.
	view, err := svc.GetNodeQuotaView(ctx, "node-q")
	if err != nil || view.Drift != model.DriftNoSpec {
		t.Fatalf("initial view: %+v err=%v", view, err)
	}

	// Spec matching the heartbeat actual: no drift.
	if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", fullOvercommitPatch(32000, "49748Mi", 97, 0), "a"); err != nil {
		t.Fatalf("set: %v", err)
	}
	view, _ = svc.GetNodeQuotaView(ctx, "node-q")
	if view.Drift != model.DriftNone {
		t.Fatalf("matching spec should not drift: %+v", view)
	}

	// Heartbeat reports a different cpu quota: drift detected.
	if _, err := svc.UpdateNodeStatus(ctx, "node-q", &model.UpdateNodeStatusRequest{
		Quota: &model.QuotaReport{MilliCPU: 16000, MemMB: 49748, MaxMvmNum: 97},
	}); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	view, _ = svc.GetNodeQuotaView(ctx, "node-q")
	if view.Drift != model.DriftDetected || view.Message == "" {
		t.Fatalf("expected drift with message: %+v", view)
	}
}

func TestGetNodeQuotaViewDriftMemFloorsLikeCubelet(t *testing.T) {
	svc, _, _ := newQuotaTestService(t)
	ctx := context.Background()
	registerQuotaNode(t, svc)

	// 1536Ki floors to 1MiB in cubelet's reporting; the drift check must
	// truncate the same way instead of using the guard's round-up (2).
	if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", fullOvercommitPatch(32000, "1536Ki", 97, 0), "a"); err != nil {
		t.Fatalf("set: %v", err)
	}
	if _, err := svc.UpdateNodeStatus(ctx, "node-q", &model.UpdateNodeStatusRequest{
		Quota: &model.QuotaReport{MilliCPU: 32000, MemMB: 1, MaxMvmNum: 97},
	}); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	view, _ := svc.GetNodeQuotaView(ctx, "node-q")
	if view.Drift != model.DriftNone {
		t.Fatalf("sub-MiB mem must drift-check with cubelet's truncation: %+v", view)
	}
}

// A zero/empty spec field means "fall back to the cubelet default" (see model.QuotaSpec), not "unmanaged".
// A stale hand-edited actual that predates the push must surface as drift instead of being skipped into a false "none".
func TestGetNodeQuotaViewDriftZeroFieldsUseDefaults(t *testing.T) {
	svc, fs := newTestService(t)
	fs.regs["node-a"] = &store.NodeRegistration{
		NodeID:        "node-a",
		HostFactsJSON: `{"cpu_count":16,"mem_total_mb":39799}`,
		QuotaCPU:      8000, QuotaMemMB: 2000, MaxMvmNum: 3,
	}
	fs.specs["node-a"] = &store.NodeQuotaSpec{NodeID: "node-a", Revision: 1, NodeManaged: true}

	view, err := svc.GetNodeQuotaView(context.Background(), "node-a")
	if err != nil {
		t.Fatalf("get view: %v", err)
	}
	if view.Drift != model.DriftDetected {
		t.Fatalf("stale actual vs computed defaults must drift: %+v", view)
	}
}

// Once the heartbeat actually converges to the values cubelet itself derives
// from physical capacity (cpu*1000*2, ceil(mem*5/4), mem/512), drift clears.
func TestGetNodeQuotaViewDriftZeroFieldsConvergeToDefaults(t *testing.T) {
	svc, fs := newTestService(t)
	fs.regs["node-a"] = &store.NodeRegistration{
		NodeID:        "node-a",
		HostFactsJSON: `{"cpu_count":16,"mem_total_mb":39799}`,
		QuotaCPU:      32000, QuotaMemMB: 49749, MaxMvmNum: 97,
	}
	fs.specs["node-a"] = &store.NodeQuotaSpec{NodeID: "node-a", Revision: 1, NodeManaged: true}

	view, err := svc.GetNodeQuotaView(context.Background(), "node-a")
	if err != nil {
		t.Fatalf("get view: %v", err)
	}
	if view.Drift != model.DriftNone {
		t.Fatalf("actual converged to the computed default: want none, got %+v", view)
	}
}

// Decimal factors that are not binary-exact must not produce a permanent
// ±1MiB drift against Cubelet's scaleCeilMB result.
func TestGetNodeQuotaViewDriftDecimalMemFactorNoOvershoot(t *testing.T) {
	svc, fs := newTestService(t)
	fs.regs["node-a"] = &store.NodeRegistration{
		NodeID: "node-a",
		HostFactsJSON: `{"cpu_count":4,"mem_total_mb":102400,` +
			`"cpu_overcommit_factor":1.0,"mem_overcommit_factor":1.1}`,
		QuotaCPU: 4000, QuotaMemMB: 112640, MaxMvmNum: 220,
	}
	fs.specs["node-a"] = &store.NodeQuotaSpec{NodeID: "node-a", Revision: 1, NodeManaged: true}

	view, err := svc.GetNodeQuotaView(context.Background(), "node-a")
	if err != nil {
		t.Fatalf("get view: %v", err)
	}
	if view.Drift != model.DriftNone {
		t.Fatalf("mem factor 1.1 must match Cubelet without +1MiB overshoot: %+v", view)
	}
}

// Cubelet-reported overcommit factors must drive the zero-spec default so a
// node with cpu/mem_overcommit_factor=1.0 does not permanently look drifted
// against the historical 2.0 / 1.25 expectations.
func TestGetNodeQuotaViewDriftHonorsReportedOvercommitFactors(t *testing.T) {
	svc, fs := newTestService(t)
	fs.regs["node-a"] = &store.NodeRegistration{
		NodeID: "node-a",
		HostFactsJSON: `{"cpu_count":16,"mem_total_mb":39799,` +
			`"cpu_overcommit_factor":1.0,"mem_overcommit_factor":1.0}`,
		QuotaCPU: 16000, QuotaMemMB: 39799, MaxMvmNum: 77,
	}
	fs.specs["node-a"] = &store.NodeQuotaSpec{NodeID: "node-a", Revision: 1, NodeManaged: true}

	view, err := svc.GetNodeQuotaView(context.Background(), "node-a")
	if err != nil {
		t.Fatalf("get view: %v", err)
	}
	if view.Drift != model.DriftNone {
		t.Fatalf("factor=1.0 heartbeat must not drift against 2.0/1.25 defaults: %+v", view)
	}
}

// mvm's cubelet default is derived from the *effective* mem (the explicit
// mem_limit when set), not straight from physical memory.
func TestGetNodeQuotaViewDriftMvmDefaultUsesExplicitMemNotPhysical(t *testing.T) {
	svc, fs := newTestService(t)
	fs.regs["node-a"] = &store.NodeRegistration{
		NodeID:        "node-a",
		HostFactsJSON: `{"cpu_count":16,"mem_total_mb":39799}`,
		QuotaCPU:      32000, QuotaMemMB: 4096, MaxMvmNum: 97,
	}
	fs.specs["node-a"] = &store.NodeQuotaSpec{
		NodeID: "node-a", Revision: 1, NodeManaged: true,
		MCpuLimit: 32000, MemLimit: "4096Mi",
	}

	view, err := svc.GetNodeQuotaView(context.Background(), "node-a")
	if err != nil {
		t.Fatalf("get view: %v", err)
	}
	if view.Drift != model.DriftDetected || !strings.Contains(view.Message, "mvm") {
		t.Fatalf("mvm default must follow explicit mem_limit (8), not physical mem (97): %+v", view)
	}

	fs.regs["node-a"].MaxMvmNum = 8
	view, err = svc.GetNodeQuotaView(context.Background(), "node-a")
	if err != nil {
		t.Fatalf("get view: %v", err)
	}
	if view.Drift != model.DriftNone {
		t.Fatalf("mvm=8 derived from the explicit mem_limit must match: %+v", view)
	}
}

// Unknown physical capacity (no HostFacts yet) must never be reported as
// "none": the defaults cannot be computed, so the fields are unverified.
func TestGetNodeQuotaViewDriftUnknownPhysicalNeverReportsNone(t *testing.T) {
	svc, fs := newTestService(t)
	fs.regs["node-a"] = &store.NodeRegistration{NodeID: "node-a"}
	fs.specs["node-a"] = &store.NodeQuotaSpec{NodeID: "node-a", Revision: 1, NodeManaged: true}

	view, err := svc.GetNodeQuotaView(context.Background(), "node-a")
	if err != nil {
		t.Fatalf("get view: %v", err)
	}
	if view.Drift == model.DriftNone {
		t.Fatalf("unknown physical must never report none: %+v", view)
	}
	if !strings.Contains(view.Message, "unverified") {
		t.Fatalf("expected an unverified diff, got message=%q", view.Message)
	}
}

func TestGetOpsAgentSpec(t *testing.T) {
	svc, _, _ := newQuotaTestService(t)
	ctx := context.Background()
	registerQuotaNode(t, svc)

	resp, err := svc.GetOpsAgentSpec(ctx, "node-q")
	if err != nil || resp.Managed || resp.Spec != nil {
		t.Fatalf("unmanaged response: %+v err=%v", resp, err)
	}
	// Physical is no longer served: the agent measures its own host capacity,
	// so the field stays zero-valued.
	if resp.Physical.CpuTotal != 0 || resp.Physical.MemMBTotal != 0 {
		t.Fatalf("physical should be zero-valued, got %+v", resp.Physical)
	}

	if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", fullOvercommitPatch(64000, "64Gi", 10, 5), "a"); err != nil {
		t.Fatalf("set: %v", err)
	}
	resp, _ = svc.GetOpsAgentSpec(ctx, "node-q")
	if !resp.Managed || resp.Spec == nil || resp.Spec.MCpuLimit != 64000 || resp.Revision != 1 {
		t.Fatalf("managed response: %+v", resp)
	}
}

func TestSetNodeQuotaUnknownNode(t *testing.T) {
	svc, _, _ := newQuotaTestService(t)
	if _, _, err := svc.ApplyQuotaPatch(context.Background(), "ghost", &model.QuotaSpecPatch{}, "a"); err == nil {
		t.Fatal("expected not-found error")
	}
}
func floatPtr(v float64) *float64 { return &v }
func int64Ptr(v int64) *int64     { return &v }
func stringPtr(v string) *string  { return &v }

// fullOvercommitPatch builds a complete four-field patch, satisfying the
// adoption guard that requires all overcommit fields on first write.
func fullOvercommitPatch(mcpu int64, mem string, mvm, concurrent int64) *model.QuotaSpecPatch {
	return &model.QuotaSpecPatch{
		MCpuLimit:             int64Ptr(mcpu),
		MemLimit:              stringPtr(mem),
		MvmLimit:              int64Ptr(mvm),
		CreationConcurrentNum: int64Ptr(concurrent),
	}
}

func TestResolvePausedRatio(t *testing.T) {
	cases := []struct {
		name      string
		node      *float64
		cluster   *float64
		want      float64
		inherited bool
	}{
		{"explicit override", floatPtr(0.6), floatPtr(0.5), 0.6, false},
		{"explicit zero", floatPtr(0), floatPtr(0.5), 0, false},
		{"inherit cluster default", nil, floatPtr(0.5), 0.5, true},
		{"inherit unset cluster default", nil, nil, 0, true},
		{"explicit wins over nil cluster", floatPtr(1), nil, 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, inherited := service.ResolvePausedRatioForTest(tc.node, tc.cluster)
			if got != tc.want || inherited != tc.inherited {
				t.Fatalf("resolvePausedRatio(%v, %v) = (%v, %v), want (%v, %v)",
					tc.node, tc.cluster, got, inherited, tc.want, tc.inherited)
			}
		})
	}
}

func setClusterDefault(t *testing.T, svc *service.NodeService, fs *fakeNodeStore, v *float64) {
	t.Helper()
	if _, _, err := svc.SetClusterQuotaDefaults(context.Background(), v, "test"); err != nil {
		t.Fatalf("set cluster default: %v", err)
	}
	_ = fs
}

func TestSetClusterQuotaDefaults_MaterializesAndPropagates(t *testing.T) {
	svc, fs := newTestService(t)
	fp := &fakePusher{applied: true}
	svc.SetOpsAgentPusher(fp)
	ctx := context.Background()

	// node-a: no row yet. node-b: node-managed with explicit ratio.
	fs.regs["node-a"] = &store.NodeRegistration{NodeID: "node-a", HostIP: "10.0.0.1"}
	fs.regs["node-b"] = &store.NodeRegistration{NodeID: "node-b", HostIP: "10.0.0.2"}
	fs.specs["node-b"] = &store.NodeQuotaSpec{NodeID: "node-b", Revision: 1, NodeManaged: true, PausedReleaseRatio: floatPtr(0.8)}

	defaults, prop, err := svc.SetClusterQuotaDefaults(ctx, floatPtr(0.5), "alice")
	if err != nil {
		t.Fatalf("set defaults: %v", err)
	}
	if defaults.PausedReleaseRatio == nil || *defaults.PausedReleaseRatio != 0.5 {
		t.Fatalf("defaults = %+v", defaults)
	}

	// Sentinel row stores the default.
	sentinel := fs.specs["*"]
	if sentinel == nil || sentinel.PausedReleaseRatio == nil || *sentinel.PausedReleaseRatio != 0.5 {
		t.Fatalf("sentinel = %+v", sentinel)
	}
	// node-a got a cluster-managed row; node-b keeps its explicit ratio.
	rowA := fs.specs["node-a"]
	if rowA == nil || rowA.NodeManaged || rowA.Revision != 2 {
		t.Fatalf("node-a row = %+v", rowA)
	}
	if fs.specs["node-b"].PausedReleaseRatio == nil || *fs.specs["node-b"].PausedReleaseRatio != 0.8 {
		t.Fatalf("node-b ratio = %+v", fs.specs["node-b"].PausedReleaseRatio)
	}
	// Both followers were bumped; only node-a is pushed (node-b has an
	// explicit ratio and is not a follower).
	if prop.Bumped != 1 || prop.Pushed != 1 || prop.Failed != 0 {
		t.Fatalf("propagation = %+v", prop)
	}
	if fp.calls != 1 || fp.hostIPs[0] != "10.0.0.1" {
		t.Fatalf("pusher calls=%d hosts=%v", fp.calls, fp.hostIPs)
	}
	// The cluster-level change is audited on the sentinel row.
	ops, err := fs.ListOperations(ctx, "*", 10)
	if err != nil || len(ops) != 1 || ops[0].Type != model.OpSetClusterQuota || ops[0].Operator != "alice" {
		t.Fatalf("cluster audit rows: %+v err=%v", ops, err)
	}
	if !strings.Contains(ops[0].Detail, `"new":0.5`) || !strings.Contains(ops[0].Detail, `"bumped":1`) {
		t.Fatalf("cluster audit detail: %s", ops[0].Detail)
	}
}

// pushQuotaRow's OnlyPausedRatio must follow row.NodeManaged, not be
// forgotten: a cluster-managed follower gets ratio-only, a node-managed one
// (NULL ratio, so still a follower) keeps its full overcommit push.
func TestSetClusterQuotaDefaultsPushesOnlyPausedRatioByNodeManaged(t *testing.T) {
	svc, fs := newTestService(t)
	fp := &fakePusher{applied: true}
	svc.SetOpsAgentPusher(fp)
	ctx := context.Background()

	// node-a: no row yet -> becomes cluster-managed. node-c: node-managed
	// with a NULL ratio, so it is also a cluster-default follower.
	fs.regs["node-a"] = &store.NodeRegistration{NodeID: "node-a", HostIP: "10.0.0.1"}
	fs.regs["node-c"] = &store.NodeRegistration{NodeID: "node-c", HostIP: "10.0.0.3"}
	fs.specs["node-c"] = &store.NodeQuotaSpec{NodeID: "node-c", Revision: 1, NodeManaged: true, MCpuLimit: 64000}

	if _, _, err := svc.SetClusterQuotaDefaults(ctx, floatPtr(0.5), "alice"); err != nil {
		t.Fatalf("set defaults: %v", err)
	}

	if req := fp.reqByHost("10.0.0.1"); !req.OnlyPausedRatio {
		t.Fatalf("cluster-managed node-a must push ratio-only: %+v", req)
	}
	if req := fp.reqByHost("10.0.0.3"); req.OnlyPausedRatio {
		t.Fatalf("node-managed node-c must not be downgraded to ratio-only: %+v", req)
	}
}

func TestGetOpsAgentSpec_ClusterRowIsOnlyRatio(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	fs.regs["node-a"] = &store.NodeRegistration{NodeID: "node-a"}
	fs.specs["node-a"] = &store.NodeQuotaSpec{NodeID: "node-a", Revision: 2, NodeManaged: false}
	fs.specs["*"] = &store.NodeQuotaSpec{NodeID: "*", Revision: 1, PausedReleaseRatio: floatPtr(0.25)}

	resp, err := svc.GetOpsAgentSpec(ctx, "node-a")
	if err != nil {
		t.Fatalf("get spec: %v", err)
	}
	if !resp.Managed || !resp.OnlyPausedRatio {
		t.Fatalf("managed=%t onlyRatio=%t", resp.Managed, resp.OnlyPausedRatio)
	}
	if resp.Spec == nil || resp.Spec.PausedReleaseRatio == nil || *resp.Spec.PausedReleaseRatio != 0.25 {
		t.Fatalf("spec ratio not resolved: %+v", resp.Spec)
	}
	if resp.Spec.MCpuLimit != 0 || resp.Spec.MemLimit != "" || resp.Spec.MvmLimit != 0 || resp.Spec.CreationConcurrentNum != 0 {
		t.Fatalf("cluster row must not carry resource fields: %+v", resp.Spec)
	}
}

func TestGetNodeQuotaView_ResolvesInheritedRatio(t *testing.T) {
	svc, fs := newTestService(t)
	fs.regs["node-a"] = &store.NodeRegistration{NodeID: "node-a"}
	fs.specs["node-a"] = &store.NodeQuotaSpec{NodeID: "node-a", Revision: 2, NodeManaged: true}
	fs.specs["*"] = &store.NodeQuotaSpec{NodeID: "*", Revision: 1, PausedReleaseRatio: floatPtr(0.7)}

	view, err := svc.GetNodeQuotaView(context.Background(), "node-a")
	if err != nil {
		t.Fatalf("get view: %v", err)
	}
	if !view.PausedRatioInherited || view.EffectivePausedRatio != 0.7 {
		t.Fatalf("view ratio = %+v (inherited=%t)", view.EffectivePausedRatio, view.PausedRatioInherited)
	}
}

// A cluster-managed row (ratio only) must report ratio_only, not none: the
// overcommit fields are node-local and must not look "synced".
func TestGetNodeQuotaView_RatioOnly(t *testing.T) {
	svc, fs := newTestService(t)
	fs.regs["node-a"] = &store.NodeRegistration{NodeID: "node-a"}
	fs.specs["node-a"] = &store.NodeQuotaSpec{NodeID: "node-a", Revision: 2, NodeManaged: false}
	fs.specs["*"] = &store.NodeQuotaSpec{NodeID: "*", Revision: 1, PausedReleaseRatio: floatPtr(0.7)}

	view, err := svc.GetNodeQuotaView(context.Background(), "node-a")
	if err != nil {
		t.Fatalf("get view: %v", err)
	}
	if view.Drift != model.DriftRatioOnly {
		t.Fatalf("drift = %s, want ratio_only", view.Drift)
	}
}

func TestGetNodeQuotaView_RatioDriftDetected(t *testing.T) {
	svc, fs := newTestService(t)
	fs.regs["node-a"] = &store.NodeRegistration{NodeID: "node-a", PausedReleaseRatio: floatPtr(0.3)}
	fs.specs["node-a"] = &store.NodeQuotaSpec{NodeID: "node-a", Revision: 2, NodeManaged: true}
	fs.specs["*"] = &store.NodeQuotaSpec{NodeID: "*", Revision: 1, PausedReleaseRatio: floatPtr(0.5)}

	view, err := svc.GetNodeQuotaView(context.Background(), "node-a")
	if err != nil {
		t.Fatalf("get view: %v", err)
	}
	if view.Drift != model.DriftDetected {
		t.Fatalf("drift = %s, want detected", view.Drift)
	}
	if view.Actual.PausedReleaseRatio == nil || *view.Actual.PausedReleaseRatio != 0.3 {
		t.Fatalf("actual ratio = %+v", view.Actual.PausedReleaseRatio)
	}
}

// NodeManaged must mirror the stored mode, independent of drift: a refused
// ratio lag only changes the drift enum, never the management mode.
func TestGetNodeQuotaView_NodeManagedIndependentOfDrift(t *testing.T) {
	cases := []struct {
		name         string
		nodeManaged  bool
		actualRatio  *float64
		wantDrift    model.DriftState
		wantNodeMgmt bool
	}{
		{"cluster-managed, ratio lagging", false, floatPtr(0.3), model.DriftDetected, false},
		{"cluster-managed, ratio synced", false, floatPtr(0.5), model.DriftRatioOnly, false},
		{"node-managed, ratio lagging", true, floatPtr(0.3), model.DriftDetected, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, fs := newTestService(t)
			fs.regs["node-a"] = &store.NodeRegistration{NodeID: "node-a", PausedReleaseRatio: tc.actualRatio}
			fs.specs["node-a"] = &store.NodeQuotaSpec{NodeID: "node-a", Revision: 2, NodeManaged: tc.nodeManaged}
			fs.specs["*"] = &store.NodeQuotaSpec{NodeID: "*", Revision: 1, PausedReleaseRatio: floatPtr(0.5)}

			view, err := svc.GetNodeQuotaView(context.Background(), "node-a")
			if err != nil {
				t.Fatalf("get view: %v", err)
			}
			if view.Drift != tc.wantDrift {
				t.Fatalf("drift = %s, want %s", view.Drift, tc.wantDrift)
			}
			if view.NodeManaged != tc.wantNodeMgmt {
				t.Fatalf("node_managed = %t, want %t (drift must not drive it)", view.NodeManaged, tc.wantNodeMgmt)
			}
		})
	}
}

// TestSetNodeQuotaRejectsSSRFTargets verifies hostile host_ip skips the push.
func TestSetNodeQuotaRejectsSSRFTargets(t *testing.T) {
	hostile := []string{
		"127.0.0.1",       // loopback
		"169.254.169.254", // link-local (cloud metadata)
		"0.0.0.0",         // unspecified
		"224.0.0.1",       // multicast
		"node-1",          // not an IP literal
		"10.0.0.1:8890",   // IP with port
		"",                // empty
	}
	for _, host := range hostile {
		t.Run(host, func(t *testing.T) {
			svc, fs, fp := newQuotaTestService(t)
			ctx := context.Background()
			if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
				NodeID: "node-ssrf", HostIP: host,
				HostFacts: &model.HostFacts{CPUCount: 16, MemTotalMB: 39799},
			}); err != nil {
				t.Fatalf("register: %v", err)
			}
			_, push, err := svc.ApplyQuotaPatch(ctx, "node-ssrf", fullOvercommitPatch(32000, "64Gi", 10, 5), "a")
			if err != nil {
				t.Fatalf("set must survive skip: %v", err)
			}
			if push.Applied || push.SkipReason == "" {
				t.Fatalf("hostile target %q must skip push, got %+v", host, push)
			}
			if fp.calls != 0 {
				t.Fatalf("push must not be issued for %q, calls=%d", host, fp.calls)
			}
			if _, err := fs.GetQuotaSpec(ctx, "node-ssrf"); err != nil {
				t.Fatalf("spec must persist for pull reconcile: %v", err)
			}
		})
	}
}

// TestSetNodeQuotaConcurrentRevisionNoLostUpdate verifies concurrent writers
// produce strictly increasing revisions via the atomic CAS update.
func TestSetNodeQuotaConcurrentRevisionNoLostUpdate(t *testing.T) {
	svc, fs, _ := newQuotaTestService(t)
	ctx := context.Background()
	registerQuotaNode(t, svc)

	const n = 20
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, err := svc.ApplyQuotaPatch(ctx, "node-q", fullOvercommitPatch(int64(1000+i), "64Gi", 10, 5), "a")
			if err != nil && !errors.Is(err, service.ErrQuotaRevisionConflict) {
				t.Errorf("set %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	spec, err := fs.GetQuotaSpec(ctx, "node-q")
	if err != nil {
		t.Fatalf("get spec: %v", err)
	}
	// Successes = revision (first insert is 1, then +1 per successful update).
	if spec.Revision < 1 {
		t.Fatalf("revision must be positive: %d", spec.Revision)
	}
}

// TestSetNodeQuotaConcurrentFirstWrite verifies the first-write path has the
// same conflict contract as the update path (no silent overwrite, 409 on race).
func TestSetNodeQuotaConcurrentFirstWrite(t *testing.T) {
	svc, fs, _ := newQuotaTestService(t)
	ctx := context.Background()
	registerQuotaNode(t, svc)

	const n = 20
	var wg sync.WaitGroup
	var succeeded, conflicted int64
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, err := svc.ApplyQuotaPatch(ctx, "node-q", fullOvercommitPatch(int64(1000+i), "64Gi", 10, 5), "a")
			switch {
			case err == nil:
				atomic.AddInt64(&succeeded, 1)
			case errors.Is(err, service.ErrQuotaRevisionConflict):
				atomic.AddInt64(&conflicted, 1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	wg.Wait()

	// final revision == successful writes; a silent overwrite would collapse it.
	spec, err := fs.GetQuotaSpec(ctx, "node-q")
	if err != nil {
		t.Fatalf("get spec: %v", err)
	}
	if spec.Revision != succeeded {
		t.Fatalf("revision %d != successful writes %d: a write was silently overwritten", spec.Revision, succeeded)
	}
	if succeeded+conflicted != n {
		t.Fatalf("succeeded(%d) + conflicted(%d) != %d", succeeded, conflicted, n)
	}
}

func TestSetNodeQuotaRejectsUnreportedCapacity(t *testing.T) {
	svc, fs, _ := newQuotaTestService(t)
	ctx := context.Background()
	registerQuotaNode(t, svc)

	// No physical capacity reported: the write must fail closed, not derive the
	// guard from a quota-derived snapshot.
	fs.regs["node-q"].CPUCount = 0
	fs.regs["node-q"].MemTotalMB = 0

	_, _, err := svc.ApplyQuotaPatch(ctx, "node-q", &model.QuotaSpecPatch{MCpuLimit: int64Ptr(999999999)}, "a")
	if err == nil {
		t.Fatal("unreported capacity must reject the write")
	}
	if !errors.Is(err, service.ErrQuotaValidation) {
		t.Fatalf("want ErrQuotaValidation, got %v", err)
	}
	if _, err := fs.GetQuotaSpec(ctx, "node-q"); err == nil {
		t.Fatal("no spec must be persisted on unreported capacity")
	}
}

func TestSetNodeQuotaRejectsPartialPhysical(t *testing.T) {
	svc, fs, _ := newQuotaTestService(t)
	ctx := context.Background()
	registerQuotaNode(t, svc)

	// CPU reported but memory missing (e.g. /proc/meminfo unreadable): the write
	// must fail closed instead of silently skipping the memory guard.
	fs.regs["node-q"].MemTotalMB = 0

	_, _, err := svc.ApplyQuotaPatch(ctx, "node-q", &model.QuotaSpecPatch{MemLimit: stringPtr("512Gi")}, "a")
	if err == nil {
		t.Fatal("partial physical capacity must reject the write")
	}
	if !errors.Is(err, service.ErrQuotaValidation) {
		t.Fatalf("want ErrQuotaValidation, got %v", err)
	}
	if _, err := fs.GetQuotaSpec(ctx, "node-q"); err == nil {
		t.Fatal("no spec must be persisted on partial physical capacity")
	}
}

// Adopting an unmanaged node (no row, or a cluster-managed row) with a partial
// overcommit patch must be rejected instead of pushing the omitted fields as zeros.
func TestApplyQuotaPatchRejectsPartialAdoption(t *testing.T) {
	svc, fs, _ := newQuotaTestService(t)
	ctx := context.Background()
	registerQuotaNode(t, svc)

	// First write (no spec row) with only mcpu: rejected.
	if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", &model.QuotaSpecPatch{MCpuLimit: int64Ptr(64000)}, "a"); err == nil {
		t.Fatal("partial first write must be rejected")
	} else if !errors.Is(err, service.ErrQuotaValidation) {
		t.Fatalf("want ErrQuotaValidation, got %v", err)
	}

	// A cluster-managed row promoted with only mem: rejected.
	fs.mu.Lock()
	fs.specs["node-q"] = &store.NodeQuotaSpec{NodeID: "node-q", Revision: 1, NodeManaged: false}
	fs.mu.Unlock()
	if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", &model.QuotaSpecPatch{MemLimit: stringPtr("32Gi")}, "b"); err == nil {
		t.Fatal("partial promotion of a cluster-managed row must be rejected")
	} else if !errors.Is(err, service.ErrQuotaValidation) {
		t.Fatalf("want ErrQuotaValidation, got %v", err)
	}

	// A complete four-field patch (explicit 0 for unused fields) is accepted.
	if _, _, err := svc.ApplyQuotaPatch(ctx, "node-q", fullOvercommitPatch(64000, "32Gi", 0, 0), "c"); err != nil {
		t.Fatalf("full adoption patch must be accepted: %v", err)
	}
	spec, _ := fs.GetQuotaSpec(ctx, "node-q")
	if !spec.NodeManaged {
		t.Fatal("full adoption must set node_managed=true")
	}
}

func TestBootstrapClusterPausedRatio_FreshClusterSeedsAndIsIdempotent(t *testing.T) {
	svc, fs, fp := newQuotaTestService(t)
	ctx := context.Background()

	if err := svc.BootstrapClusterPausedRatio(ctx, floatPtr(1.0)); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	sentinel := fs.specs[store.ClusterQuotaSentinelID]
	if sentinel == nil || sentinel.PausedReleaseRatio == nil || *sentinel.PausedReleaseRatio != 1.0 {
		t.Fatalf("sentinel = %+v, want ratio=1.0", sentinel)
	}
	if sentinel.UpdatedBy != "bootstrap" {
		t.Fatalf("sentinel updated_by = %q, want bootstrap", sentinel.UpdatedBy)
	}
	ops, err := fs.ListOperations(ctx, store.ClusterQuotaSentinelID, 10)
	if err != nil || len(ops) != 1 || ops[0].Operator != "bootstrap" {
		t.Fatalf("bootstrap audit = %+v err=%v", ops, err)
	}

	// Second call (restart or peer replica) must be a no-op with no extra audit.
	if err := svc.BootstrapClusterPausedRatio(ctx, floatPtr(0.5)); err != nil {
		t.Fatalf("second bootstrap: %v", err)
	}
	if *fs.specs[store.ClusterQuotaSentinelID].PausedReleaseRatio != 1.0 {
		t.Fatalf("sentinel overwritten on second bootstrap: %v", *fs.specs[store.ClusterQuotaSentinelID].PausedReleaseRatio)
	}
	ops, _ = fs.ListOperations(ctx, store.ClusterQuotaSentinelID, 10)
	if len(ops) != 1 {
		t.Fatalf("want 1 audit row after idempotent bootstrap, got %d", len(ops))
	}

	// Registering a new node creates a cluster-managed row and pushes ratio=1.0 asynchronously.
	registerQuotaNode(t, svc)
	row := fs.specs["node-q"]
	if row == nil || row.NodeManaged || row.PausedReleaseRatio != nil {
		t.Fatalf("registered node spec = %+v, want cluster-managed inherited row", row)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		fp.mu.Lock()
		calls := fp.calls
		fp.mu.Unlock()
		if calls >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	fp.mu.Lock()
	defer fp.mu.Unlock()
	if fp.calls != 1 {
		t.Fatalf("expected 1 async push on first registration, got %d", fp.calls)
	}
	if !fp.reqs[0].OnlyPausedRatio || fp.reqs[0].Spec == nil || fp.reqs[0].Spec.PausedReleaseRatio == nil || *fp.reqs[0].Spec.PausedReleaseRatio != 1.0 {
		t.Fatalf("unexpected initial push request: %+v", fp.reqs[0])
	}
}

func TestBootstrapClusterPausedRatio_ExistingClusterPreservesZero(t *testing.T) {
	svc, fs, _ := newQuotaTestService(t)
	ctx := context.Background()

	// Simulate an upgraded cluster that already has registered nodes and no sentinel.
	fs.regs["legacy-1"] = &store.NodeRegistration{NodeID: "legacy-1", HostIP: "10.0.0.10"}

	if err := svc.BootstrapClusterPausedRatio(ctx, floatPtr(1.0)); err != nil {
		t.Fatalf("bootstrap on existing cluster: %v", err)
	}
	sentinel := fs.specs[store.ClusterQuotaSentinelID]
	if sentinel == nil || sentinel.PausedReleaseRatio != nil || sentinel.UpdatedBy != "upgrade-preserve" {
		t.Fatalf("sentinel = %+v, want upgrade-preserve with nil ratio", sentinel)
	}
	ops, err := fs.ListOperations(ctx, store.ClusterQuotaSentinelID, 10)
	if err != nil || len(ops) != 1 || ops[0].Operator != "upgrade-preserve" {
		t.Fatalf("upgrade-preserve audit = %+v err=%v", ops, err)
	}
	defaults, err := svc.GetClusterQuotaDefaults(ctx)
	if err != nil || defaults.PausedReleaseRatio != nil {
		t.Fatalf("defaults = %+v err=%v, want unset", defaults, err)
	}
	// Even if all legacy nodes are later removed and CubeOps restarts, the
	// preserved NULL sentinel keeps the cluster at 0 instead of flipping to 1.0.
	delete(fs.regs, "legacy-1")
	if err := svc.BootstrapClusterPausedRatio(ctx, floatPtr(1.0)); err != nil {
		t.Fatalf("restart bootstrap: %v", err)
	}
	if fs.specs[store.ClusterQuotaSentinelID].PausedReleaseRatio != nil {
		t.Fatalf("preserved cluster flipped after node removal: %+v", fs.specs[store.ClusterQuotaSentinelID])
	}
	ops, _ = fs.ListOperations(ctx, store.ClusterQuotaSentinelID, 10)
	if len(ops) != 1 {
		t.Fatalf("want 1 audit row after idempotent restart, got %d", len(ops))
	}
}

func TestBootstrapClusterPausedRatio_RespectsClearedAndExplicitSentinel(t *testing.T) {
	svc, fs, _ := newQuotaTestService(t)
	ctx := context.Background()

	// Operator previously ran `cluster quota-defaults set clear`: sentinel exists with nil ratio.
	fs.specs[store.ClusterQuotaSentinelID] = &store.NodeQuotaSpec{
		NodeID:             store.ClusterQuotaSentinelID,
		PausedReleaseRatio: nil,
		Revision:           3,
		UpdatedBy:          "alice",
	}
	if err := svc.BootstrapClusterPausedRatio(ctx, floatPtr(1.0)); err != nil {
		t.Fatalf("bootstrap after clear: %v", err)
	}
	if fs.specs[store.ClusterQuotaSentinelID].PausedReleaseRatio != nil {
		t.Fatalf("cleared sentinel must not be re-bootstrapped: %+v", fs.specs[store.ClusterQuotaSentinelID])
	}

	// Operator previously set an explicit value (0.6): bootstrap must not overwrite it.
	fs.specs[store.ClusterQuotaSentinelID].PausedReleaseRatio = floatPtr(0.6)
	if err := svc.BootstrapClusterPausedRatio(ctx, floatPtr(1.0)); err != nil {
		t.Fatalf("bootstrap with explicit sentinel: %v", err)
	}
	if got := fs.specs[store.ClusterQuotaSentinelID].PausedReleaseRatio; got == nil || *got != 0.6 {
		t.Fatalf("explicit sentinel overwritten: %+v, want 0.6", got)
	}
}

func TestRegisterNode_RetriesPushOnDriftAndSkipsWhenConverged(t *testing.T) {
	svc, _, fp := newQuotaTestService(t)
	ctx := context.Background()

	if err := svc.BootstrapClusterPausedRatio(ctx, floatPtr(1.0)); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	waitCalls := func(want int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			fp.mu.Lock()
			got := fp.calls
			fp.mu.Unlock()
			if got >= want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		fp.mu.Lock()
		defer fp.mu.Unlock()
		t.Fatalf("push calls = %d, want >= %d", fp.calls, want)
	}

	// 1st registration: node reports 0.0 (ops-agent unreachable yet) -> async push #1 fails.
	fp.mu.Lock()
	fp.applied = false
	fp.err = errors.New("connection refused")
	fp.mu.Unlock()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID:             "node-r",
		HostIP:             "10.0.0.5",
		PausedReleaseRatio: floatPtr(0.0),
	}); err != nil {
		t.Fatalf("1st register: %v", err)
	}
	waitCalls(1)

	// 2nd registration: node still reports 0.0 -> retries async push #2 (now succeeds).
	fp.mu.Lock()
	fp.applied = true
	fp.err = nil
	fp.mu.Unlock()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID:             "node-r",
		HostIP:             "10.0.0.5",
		PausedReleaseRatio: floatPtr(0.0),
	}); err != nil {
		t.Fatalf("2nd register: %v", err)
	}
	waitCalls(2)

	// 3rd registration: node reports converged 1.0 -> no redundant push.
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID:             "node-r",
		HostIP:             "10.0.0.5",
		PausedReleaseRatio: floatPtr(1.0),
	}); err != nil {
		t.Fatalf("3rd register: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	fp.mu.Lock()
	defer fp.mu.Unlock()
	if fp.calls != 2 {
		t.Fatalf("expected no extra push once converged, got calls=%d", fp.calls)
	}
}

func TestBootstrapClusterPausedRatio_NilZeroAndValidation(t *testing.T) {
	svc, fs, _ := newQuotaTestService(t)
	ctx := context.Background()

	if err := svc.BootstrapClusterPausedRatio(ctx, nil); err != nil {
		t.Fatalf("nil ratio: %v", err)
	}
	if err := svc.BootstrapClusterPausedRatio(ctx, floatPtr(0)); err != nil {
		t.Fatalf("zero ratio: %v", err)
	}
	if fs.specs[store.ClusterQuotaSentinelID] != nil {
		t.Fatalf("nil/zero must not create sentinel: %+v", fs.specs[store.ClusterQuotaSentinelID])
	}
	for _, bad := range []float64{-0.1, 1.1, math.NaN(), math.Inf(1)} {
		v := bad
		if err := svc.BootstrapClusterPausedRatio(ctx, &v); !errors.Is(err, service.ErrQuotaValidation) {
			t.Fatalf("bad ratio %v: want ErrQuotaValidation, got %v", bad, err)
		}
	}
}
