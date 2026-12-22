// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/nodemetric"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/store"
)

func newTestService(t *testing.T) (*service.NodeService, *fakeNodeStore) {
	t.Helper()
	fs := newFakeNodeStore()
	svc := service.NewNodeService(fs, service.DeclaredVersionInfo{
		Primary: map[string]string{"cubelet": "v1.0"},
	})
	if err := svc.Init(context.Background()); err != nil {
		t.Fatalf("init: %v", err)
	}
	return svc, fs
}

func TestRegisterNode(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	req := &model.RegisterNodeRequest{
		NodeID:       "node-1",
		HostIP:       "10.0.0.1",
		Capacity:     model.ResourceSnapshot{MilliCPU: 4000, MemoryMB: 8192},
		Allocatable:  model.ResourceSnapshot{MilliCPU: 4000, MemoryMB: 8192},
		InstanceType: "cubebox",
	}
	snap, err := svc.RegisterNode(ctx, req)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if snap.NodeID != "node-1" {
		t.Errorf("nodeID = %s", snap.NodeID)
	}
	if snap.HostIP != "10.0.0.1" {
		t.Errorf("hostIP = %s", snap.HostIP)
	}
	reg, err := fs.GetRegistration(ctx, "node-1")
	if err != nil {
		t.Fatalf("get reg: %v", err)
	}
	if reg.HostIP != "10.0.0.1" {
		t.Errorf("reg hostIP = %s", reg.HostIP)
	}
	if snap.HeartbeatReceivedAt.IsZero() {
		t.Error("registration must record when CubeOps received it")
	}
}

func TestRegisterNode_RejectsSchedulingLabel(t *testing.T) {
	svc, _ := newTestService(t)
	req := &model.RegisterNodeRequest{
		NodeID: "node-1",
		Labels: map[string]string{model.LabelSchedulingDisabled: "true"},
	}
	if _, err := svc.RegisterNode(context.Background(), req); err != service.ErrSchedulingLabelRejected {
		t.Errorf("got %v, want ErrSchedulingLabelRejected", err)
	}
}

func TestRegisterNode_IsolatedNodeReRegisters(t *testing.T) {
	// Regression: an isolated node re-registering must not be rejected for the
	// reserved scheduling-disabled label, and must keep its isolation mark.
	svc, _ := newTestService(t)
	ctx := context.Background()
	req := &model.RegisterNodeRequest{NodeID: "node-1", HostIP: "node-1"}
	if _, err := svc.RegisterNode(ctx, req); err != nil {
		t.Fatalf("initial register: %v", err)
	}
	if _, err := svc.SetNodeSchedulingDisabled(ctx, "node-1", true, "admin", ""); err != nil {
		t.Fatalf("isolate: %v", err)
	}

	snap, err := svc.RegisterNode(ctx, req)
	if err != nil {
		t.Fatalf("re-register isolated node: %v", err)
	}
	if !snap.SchedulingDisabled {
		t.Error("re-registered node lost scheduling-disabled mark")
	}
}

func TestRegisterNode_RejectsInvalidLabels(t *testing.T) {
	svc, _ := newTestService(t)
	req := &model.RegisterNodeRequest{
		NodeID: "node-1",
		Labels: map[string]string{"": "v"},
	}
	_, err := svc.RegisterNode(context.Background(), req)
	if err == nil {
		t.Fatal("expected error for empty label key")
	}
	if !strings.Contains(err.Error(), "invalid") {
		t.Errorf("err=%v, want contains 'invalid'", err)
	}
}

func TestSnapshotUpdatePreservesHeartbeatReceivedAt(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})
	if err != nil {
		t.Fatal(err)
	}
	receivedAt := time.Now().Add(-time.Hour).Truncate(time.Second)
	stored := &model.NodeSnapshot{NodeID: "node-1", HeartbeatReceivedAt: receivedAt, Labels: map[string]string{}}
	restore := nodemetric.SetNodeSnapshotHooks(
		func(string) (*model.NodeSnapshot, error) { return stored, nil },
		func(snap *model.NodeSnapshot) { stored = snap },
	)
	defer restore()
	if _, err := svc.SetNodeSchedulingDisabled(ctx, "node-1", true, "admin", ""); err != nil {
		t.Fatal(err)
	}
	if !stored.HeartbeatReceivedAt.Equal(receivedAt) {
		t.Fatalf("snapshot update reset heartbeat receive time to %s", stored.HeartbeatReceivedAt)
	}
}

func TestUpdateNodeStatus(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	now := time.Now()
	snap, err := svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		Conditions:    []model.NodeCondition{{Type: "Ready", Status: "True"}},
		HeartbeatTime: now,
	})
	if err != nil {
		t.Fatalf("update status: %v", err)
	}
	if !snap.Healthy {
		t.Errorf("expected healthy")
	}
}

func TestUpdateNodeStatusSkewedCubeletClock(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})
	reported := time.Now().Add(-time.Hour)
	before := time.Now()
	snap, err := svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		Conditions:    []model.NodeCondition{{Type: "Ready", Status: "True"}},
		HeartbeatTime: reported,
	})
	if err != nil {
		t.Fatalf("update status: %v", err)
	}
	if !snap.HeartbeatTime.Equal(reported) || snap.HeartbeatReceivedAt.Before(before) || snap.HeartbeatReceivedAt.After(time.Now()) {
		t.Fatalf("reported=%s received=%s", snap.HeartbeatTime, snap.HeartbeatReceivedAt)
	}
	if snap.Healthy || snap.UnhealthyReason != model.ReasonHeartbeatExpired {
		t.Fatalf("existing health verdict must remain HeartbeatExpired: %+v", snap)
	}
	persisted, err := fs.GetStatus(ctx, "node-1")
	if err != nil || persisted.HeartbeatReceivedUnix != snap.HeartbeatReceivedAt.Unix() {
		t.Fatalf("persisted receive time: status=%+v err=%v", persisted, err)
	}
}

func TestUpdateNodeStatus_NotReady(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	snap, err := svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		Conditions:    []model.NodeCondition{{Type: "Ready", Status: "False"}},
		HeartbeatTime: time.Now(),
	})
	if err != nil {
		t.Fatalf("update status: %v", err)
	}
	if snap.Healthy {
		t.Errorf("expected unhealthy")
	}
	if snap.UnhealthyReason != model.ReasonReportedNotReady {
		t.Errorf("reason = %s", snap.UnhealthyReason)
	}
}

func TestIsolateNode(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	snap, err := svc.SetNodeSchedulingDisabled(ctx, "node-1", true, "admin", "")
	if err != nil {
		t.Fatalf("isolate: %v", err)
	}
	if !snap.SchedulingDisabled {
		t.Errorf("expected scheduling disabled")
	}
	snap, err = svc.SetNodeSchedulingDisabled(ctx, "node-1", false, "admin", "")
	if err != nil {
		t.Fatalf("unisolate: %v", err)
	}
	if snap.SchedulingDisabled {
		t.Errorf("expected scheduling enabled")
	}
}

func TestSetNodeSchedulingDisabled_DetailLength(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-detail"})
	// Reset to non-isolated state for the test.
	_, _ = svc.SetNodeSchedulingDisabled(ctx, "node-detail", false, "admin", "")

	tests := []struct {
		name    string
		detail  string
		wantErr bool
	}{
		// Pure ASCII letters — 200 chars pass, 201 rejected
		{"english within limit", strings.Repeat("a", 200), false},
		{"english over limit", strings.Repeat("a", 201), true},

		// Pure digits — 200 chars pass, 201 rejected
		{"digits within limit", strings.Repeat("1", 200), false},
		{"digits over limit", strings.Repeat("1", 201), true},

		// Pure CJK — rune-counted, 200 chars pass, 201 rejected
		{"chinese within limit", strings.Repeat("测", 200), false},
		{"chinese over limit", strings.Repeat("测", 201), true},

		// Pure ASCII punctuation
		{"ascii punctuation within limit", strings.Repeat("!", 200), false},
		{"ascii punctuation over limit", strings.Repeat("!", 201), true},

		// Mixed — "abc测试123" = 8 runes, 25x = 200 chars (pass), 26x = 208 chars (reject)
		{"mixed within limit", strings.Repeat("abc测试123", 25), false},
		{"mixed over limit", strings.Repeat("abc测试123", 26), true},

		// Empty — passes (falls back to default detail)
		{"empty detail", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Ensure starting from non-isolated state so each subtest triggers a real change.
			_, _ = svc.SetNodeSchedulingDisabled(ctx, "node-detail", false, "admin", "")
			_, err := svc.SetNodeSchedulingDisabled(ctx, "node-detail", true, "admin", tt.detail)
			if tt.wantErr {
				if !errors.Is(err, service.ErrDetailTooLong) {
					t.Fatalf("expected ErrDetailTooLong, got: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestUpdateLabels(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1", Labels: map[string]string{"zone": "gz"}})

	if err := svc.UpdateNodeLabels(ctx, "node-1", map[string]string{"rack": "r1"}, "admin"); err != nil {
		t.Fatalf("update labels: %v", err)
	}
	snap, err := svc.GetNode(ctx, "node-1")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if snap.Labels["zone"] != "gz" {
		t.Errorf("zone label lost")
	}
	if snap.Labels["rack"] != "r1" {
		t.Errorf("rack label missing")
	}
}

func TestUpdateLabels_ReservedRejected(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	err := svc.UpdateNodeLabels(ctx, "node-1", map[string]string{model.LabelSchedulingDisabled: "true"}, "admin")
	if err == nil {
		t.Errorf("expected error for reserved label")
	}
}

func TestListSchedulerNodes(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1", HostIP: "10.0.0.1"})

	nodes, err := svc.ListSchedulerNodes(ctx)
	if err != nil {
		t.Fatalf("list scheduler nodes: %v", err)
	}
	if len(nodes) != 1 {
		t.Fatalf("len = %d", len(nodes))
	}
	if nodes[0].ID() != "node-1" {
		t.Errorf("id = %s", nodes[0].ID())
	}
	if nodes[0].HostIP() != "10.0.0.1" {
		t.Errorf("ip = %s", nodes[0].HostIP())
	}
}

func TestListNodes_AuthoritativeFromDB(t *testing.T) {
	// Regression: ListNodes must be DB-driven even when no snapshot exists.
	svc, _ := newTestService(t)
	ctx := context.Background()

	for i := 1; i <= 3; i++ {
		if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
			NodeID: fmt.Sprintf("node-%d", i),
			HostIP: fmt.Sprintf("10.0.0.%d", i),
		}); err != nil {
			t.Fatalf("register node-%d: %v", i, err)
		}
	}
	// Isolate one node; it must still appear in the list with the flag set.
	if _, err := svc.SetNodeSchedulingDisabled(ctx, "node-2", true, "admin", ""); err != nil {
		t.Fatalf("isolate node-2: %v", err)
	}

	nodes, err := svc.ListNodes(ctx)
	if err != nil {
		t.Fatalf("list nodes: %v", err)
	}
	if len(nodes) != 3 {
		t.Fatalf("len = %d, want 3", len(nodes))
	}
	byID := map[string]*model.NodeSnapshot{}
	for _, n := range nodes {
		byID[n.NodeID] = n
	}
	if _, ok := byID["node-1"]; !ok {
		t.Error("node-1 missing from list")
	}
	if n2, ok := byID["node-2"]; !ok {
		t.Error("node-2 missing from list")
	} else if !n2.SchedulingDisabled {
		t.Error("node-2 scheduling_disabled should be true")
	}
	if _, ok := byID["node-3"]; !ok {
		t.Error("node-3 missing from list")
	}
}

func TestListNodes_NoRedisPool(t *testing.T) {
	// With no Redis available, ListNodes must still return the full set and
	// must not error out (falls back to rebuilding from DB).
	svc, _ := newTestService(t)
	ctx := context.Background()
	for i := 1; i <= 2; i++ {
		if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
			NodeID: fmt.Sprintf("n%d", i),
		}); err != nil {
			t.Fatalf("register n%d: %v", i, err)
		}
	}
	nodes, err := svc.ListNodes(ctx)
	if err != nil {
		t.Fatalf("list nodes: %v", err)
	}
	if len(nodes) != 2 {
		t.Fatalf("len = %d, want 2", len(nodes))
	}
}

func TestListNodes_PartialRedisSnapshotBackfilled(t *testing.T) {
	// Regression: a node absent from Redis (TTL expired) must be backfilled
	// from DB.
	cleanup := nodemetric.SetScanNodeSnapshotsHook(func() ([]*model.NodeSnapshot, error) {
		// Simulate node-1 and node-3 having live snapshots; node-2's expired.
		return []*model.NodeSnapshot{
			{NodeID: "node-1", HostIP: "10.0.0.1"},
			{NodeID: "node-3", HostIP: "10.0.0.3"},
		}, nil
	})
	defer cleanup()

	svc, _ := newTestService(t)
	ctx := context.Background()
	for i := 1; i <= 3; i++ {
		if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
			NodeID: fmt.Sprintf("node-%d", i),
			HostIP: fmt.Sprintf("10.0.0.%d", i),
		}); err != nil {
			t.Fatalf("register node-%d: %v", i, err)
		}
	}

	nodes, err := svc.ListNodes(ctx)
	if err != nil {
		t.Fatalf("list nodes: %v", err)
	}
	if len(nodes) != 3 {
		t.Fatalf("len = %d, want 3 (node-2 must be backfilled from DB)", len(nodes))
	}
	seen := map[string]bool{}
	for _, n := range nodes {
		seen[n.NodeID] = true
	}
	for i := 1; i <= 3; i++ {
		if !seen[fmt.Sprintf("node-%d", i)] {
			t.Errorf("node-%d missing from list", i)
		}
	}
}

func TestGetNode_NotFound(t *testing.T) {
	svc, _ := newTestService(t)
	_, err := svc.GetNode(context.Background(), "missing")
	if err != store.ErrNotFound {
		t.Errorf("got %v, want ErrNotFound", err)
	}
}

func TestVersionMatrix(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID:   "node-1",
		Versions: []model.ComponentVersion{{Component: "cubelet", Version: "v1.0"}},
	})

	matrix, err := svc.GetVersionMatrix(ctx)
	if err != nil {
		t.Fatalf("matrix: %v", err)
	}
	if matrix.ControlPlane["cubelet"] != "v1.0" {
		t.Errorf("control plane version = %s", matrix.ControlPlane["cubelet"])
	}
	if len(matrix.Components) != 1 {
		t.Errorf("components = %d", len(matrix.Components))
	}
}

func TestRegisterNode_DuplicateID(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	req := &model.RegisterNodeRequest{
		NodeID:       "node-1",
		HostIP:       "10.0.0.1",
		Capacity:     model.ResourceSnapshot{MilliCPU: 4000, MemoryMB: 8192},
		Allocatable:  model.ResourceSnapshot{MilliCPU: 4000, MemoryMB: 8192},
		InstanceType: "cubebox",
	}
	if _, err := svc.RegisterNode(ctx, req); err != nil {
		t.Fatalf("first register: %v", err)
	}

	req.HostIP = "10.0.0.2"
	req.InstanceType = "cubebox-pro"
	snap, err := svc.RegisterNode(ctx, req)
	if err != nil {
		t.Fatalf("duplicate register: %v", err)
	}
	if snap.HostIP != "10.0.0.2" {
		t.Errorf("hostIP = %s, want 10.0.0.2", snap.HostIP)
	}
	if snap.InstanceType != "cubebox-pro" {
		t.Errorf("instanceType = %s, want cubebox-pro", snap.InstanceType)
	}
	reg, err := fs.GetRegistration(ctx, "node-1")
	if err != nil {
		t.Fatalf("get reg: %v", err)
	}
	if reg.HostIP != "10.0.0.2" {
		t.Errorf("reg hostIP = %s, want 10.0.0.2", reg.HostIP)
	}
}

func TestRegisterNode_WithLocalTemplates(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	req := &model.RegisterNodeRequest{
		NodeID:   "node-1",
		HostIP:   "10.0.0.1",
		Capacity: model.ResourceSnapshot{MilliCPU: 4000, MemoryMB: 8192},
	}
	if _, err := svc.RegisterNode(ctx, req); err != nil {
		t.Fatalf("register: %v", err)
	}

	now := time.Now()
	_, err := svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		Conditions:     []model.NodeCondition{{Type: "Ready", Status: "True"}},
		HeartbeatTime:  now,
		LocalTemplates: []model.LocalTemplate{{TemplateID: "tpl-1"}, {TemplateID: "tpl-2"}},
	})
	if err != nil {
		t.Fatalf("update status: %v", err)
	}

	snap, err := svc.GetNode(ctx, "node-1")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if len(snap.LocalTemplates) != 2 {
		t.Fatalf("local templates = %d, want 2", len(snap.LocalTemplates))
	}
	if snap.LocalTemplates[0].TemplateID != "tpl-1" || snap.LocalTemplates[1].TemplateID != "tpl-2" {
		t.Errorf("local templates = %+v", snap.LocalTemplates)
	}
}

func TestUpdateNodeStatus_WritesMetricToRedis(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	var captured *nodemetric.NodeMetric
	cleanup := nodemetric.SetWriteNodeMetricHook(func(m *nodemetric.NodeMetric) error {
		captured = m
		return nil
	})
	defer cleanup()

	metricTime := time.Now().Add(-time.Minute)
	pct := 85.25
	snap, err := svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		HostMetrics:   true,
		CPUUtil:       &pct,
		Conditions:    []model.NodeCondition{{Type: "Ready", Status: "True"}},
		HeartbeatTime: time.Now(),
		Allocated: &model.AllocatedResources{
			MilliCPU: 1000,
			MemoryMB: 2048,
			MvmNum:   5,
		},
		DiskUsage: &model.DiskUsage{
			DataDiskUsagePer: 30.5,
		},
		MetricTime: metricTime,
	})
	if err != nil {
		t.Fatalf("update status: %v", err)
	}
	if captured == nil {
		t.Fatal("expected metric to be written")
	}
	if captured.CPUUtil == nil || *captured.CPUUtil != pct || service.ToSchedulerNode(snap).CpuUtil != pct {
		t.Fatal("host CPU utilization missing from scheduler view or Redis write")
	}
	if captured.NodeID != "node-1" {
		t.Errorf("nodeID = %s", captured.NodeID)
	}
	if !captured.MetricTime.Equal(metricTime) {
		t.Errorf("metricTime = %v, want %v", captured.MetricTime, metricTime)
	}
	if captured.MilliCPUUsage != 1000 || captured.MemoryMBUsage != 2048 || captured.MvmNum != 5 {
		t.Errorf("allocated usage mismatch: %+v", captured)
	}
	if !captured.HasDisk || captured.DataDiskUsagePer != 30.5 {
		t.Errorf("disk usage mismatch: %+v", captured)
	}
}

func TestUpdateNodeStatusCPUUtilSamples(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-cpu"}); err != nil {
		t.Fatal(err)
	}
	var written *nodemetric.NodeMetric
	defer nodemetric.SetWriteNodeMetricHook(func(m *nodemetric.NodeMetric) error { written = m; return nil })()
	var stored *model.NodeSnapshot
	defer nodemetric.SetNodeSnapshotHooks(func(string) (*model.NodeSnapshot, error) { return stored, nil }, func(s *model.NodeSnapshot) { stored = s })()
	high, zero, bad := 91.5, 0.0, 101.0
	for _, tc := range []struct {
		sample *float64
		want   *float64
		view   float64
	}{
		{&high, &high, high},
		{nil, nil, high},
		{&bad, nil, high},
		{&zero, &zero, zero},
	} {
		written = nil
		snap, err := svc.UpdateNodeStatus(ctx, "node-cpu", &model.UpdateNodeStatusRequest{HostMetrics: true, CPUUtil: tc.sample, Allocated: &model.AllocatedResources{MilliCPU: 2000}})
		if err != nil {
			t.Fatal(err)
		}
		if written == nil || written.MilliCPUUsage != 2000 || snap.CPUUtil != tc.view {
			t.Fatalf("unexpected update: %+v, view=%v", written, snap.CPUUtil)
		}
		if (written.CPUUtil == nil) != (tc.want == nil) || tc.want != nil && *written.CPUUtil != *tc.want {
			t.Fatalf("unexpected CPU sample: %v", written.CPUUtil)
		}
	}
}

func TestHostMetricClockAndRollback(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	const id = "node-recovery"
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: id}); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	stored := &model.NodeSnapshot{NodeID: id, HostMetrics: true, MetricUpdate: future, CpuUtilUpdate: future, MemUsageUpdate: future}
	defer nodemetric.SetNodeSnapshotHooks(func(string) (*model.NodeSnapshot, error) { return stored, nil }, func(s *model.NodeSnapshot) { stored = s })()
	cpu, mem := 95.0, int64(7000)
	req := &model.UpdateNodeStatusRequest{HostMetrics: true, MetricTime: future, CPUUtil: &cpu, MemUsage: &mem, Allocated: &model.AllocatedResources{MilliCPU: 9000}}
	snap, err := svc.UpdateNodeStatus(ctx, id, req)
	if err != nil || snap.MetricUpdate.After(time.Now()) || !snap.CpuUtilUpdate.Equal(snap.MetricUpdate) || !snap.MemUsageUpdate.Equal(snap.MetricUpdate) || snap.CPUUtil != cpu || snap.MemUsage != mem {
		t.Fatalf("future sample: %+v, err=%v", snap, err)
	}
	req.MetricTime = snap.MetricUpdate
	legacy := &model.UpdateNodeStatusRequest{MetricTime: snap.MetricUpdate.Add(time.Second), Allocated: &model.AllocatedResources{MilliCPU: 100}}
	for _, report := range []*model.UpdateNodeStatusRequest{legacy, req} {
		snap, err = svc.UpdateNodeStatus(ctx, id, report)
		if err != nil || snap.HostMetrics || snap.QuotaCpuUsage != 100 || snap.CPUUtil != 0 || snap.MemUsage != 0 || !snap.CpuUtilUpdate.IsZero() || !snap.MemUsageUpdate.IsZero() {
			t.Fatalf("legacy allocation: %+v, err=%v", snap, err)
		}
	}
}

func TestUpdateNodeStatus_MetricTimeFallback(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	var captured *nodemetric.NodeMetric
	cleanup := nodemetric.SetWriteNodeMetricHook(func(m *nodemetric.NodeMetric) error {
		captured = m
		return nil
	})
	defer cleanup()

	before := time.Now()
	_, err := svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		Conditions:    []model.NodeCondition{{Type: "Ready", Status: "True"}},
		HeartbeatTime: time.Now(),
		Allocated:     &model.AllocatedResources{MilliCPU: 1000},
		MetricTime:    time.Time{},
	})
	if err != nil {
		t.Fatalf("update status: %v", err)
	}
	after := time.Now()
	if captured == nil {
		t.Fatal("expected metric to be written")
	}
	if captured.MetricTime.Before(before) || captured.MetricTime.After(after) {
		t.Errorf("metricTime fallback out of range: %v", captured.MetricTime)
	}
}

func TestUpdateNodeStatus_LocalTemplatesReconciled(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	_, err := svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		Conditions:     []model.NodeCondition{{Type: "Ready", Status: "True"}},
		HeartbeatTime:  time.Now(),
		LocalTemplates: []model.LocalTemplate{{TemplateID: "tpl-1"}, {TemplateID: "tpl-2"}},
	})
	if err != nil {
		t.Fatalf("first update: %v", err)
	}
	_, err = svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		Conditions:     []model.NodeCondition{{Type: "Ready", Status: "True"}},
		HeartbeatTime:  time.Now(),
		LocalTemplates: []model.LocalTemplate{{TemplateID: "tpl-2"}, {TemplateID: "tpl-3"}},
	})
	if err != nil {
		t.Fatalf("second update: %v", err)
	}

	snap, err := svc.GetNode(ctx, "node-1")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	ids := make([]string, 0, len(snap.LocalTemplates))
	for _, t := range snap.LocalTemplates {
		ids = append(ids, t.TemplateID)
	}
	want := []string{"tpl-2", "tpl-3"}
	if len(ids) != len(want) {
		t.Fatalf("templates = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Errorf("template[%d] = %s, want %s", i, ids[i], want[i])
		}
	}
}

func TestUpdateNodeStatus_PartialHeartbeat(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	var captured *nodemetric.NodeMetric
	cleanup := nodemetric.SetWriteNodeMetricHook(func(m *nodemetric.NodeMetric) error {
		captured = m
		return nil
	})
	defer cleanup()

	_, err := svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		Conditions:    []model.NodeCondition{{Type: "Ready", Status: "True"}},
		HeartbeatTime: time.Now(),
		Allocated:     &model.AllocatedResources{MilliCPU: 1000},
	})
	if err != nil {
		t.Fatalf("update status: %v", err)
	}
	if captured == nil {
		t.Fatal("expected metric to be written")
	}
	if !captured.HasAllocated || captured.HasDisk {
		t.Errorf("hasAllocated=%v, hasDisk=%v", captured.HasAllocated, captured.HasDisk)
	}
}

func TestUpdateNodeStatus_NoMetricWriteOnEmptyAllocated(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	var captured bool
	cleanup := nodemetric.SetWriteNodeMetricHook(func(m *nodemetric.NodeMetric) error {
		captured = true
		return nil
	})
	defer cleanup()

	_, err := svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		Conditions:    []model.NodeCondition{{Type: "Ready", Status: "True"}},
		HeartbeatTime: time.Now(),
	})
	if err != nil {
		t.Fatalf("update status: %v", err)
	}
	if captured {
		t.Error("expected no Redis metric write when metrics are empty")
	}
}

func TestUpdateNodeStatus_EmptyConditions(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	snap, err := svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		HeartbeatTime: time.Now(),
	})
	if err != nil {
		t.Fatalf("update status: %v", err)
	}
	if snap.Healthy {
		t.Error("expected unhealthy with empty conditions")
	}
	if snap.UnhealthyReason != model.ReasonReportedNotReady {
		t.Errorf("reason = %s, want %s", snap.UnhealthyReason, model.ReasonReportedNotReady)
	}
}

func TestUpdateNodeStatus_Concurrent(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	const workers = 20
	done := make(chan struct{}, workers)
	for i := range workers {
		go func() {
			defer func() { done <- struct{}{} }()
			_, _ = svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
				Conditions:    []model.NodeCondition{{Type: "Ready", Status: "True"}},
				HeartbeatTime: time.Now(),
				Allocated:     &model.AllocatedResources{MilliCPU: int64(i * 100)},
			})
		}()
	}
	for range workers {
		<-done
	}

	_, err := svc.GetNode(ctx, "node-1")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
}

func TestListSchedulerNodes_Concurrent(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	for i := range 10 {
		_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{
			NodeID: fmt.Sprintf("node-%d", i),
			HostIP: fmt.Sprintf("10.0.0.%d", i),
		})
	}

	const workers = 20
	done := make(chan struct{}, workers)
	for i := range workers {
		go func() {
			defer func() { done <- struct{}{} }()
			if i%2 == 0 {
				_, _ = svc.ListSchedulerNodes(ctx)
			} else {
				_, _ = svc.UpdateNodeStatus(ctx, fmt.Sprintf("node-%d", i%10), &model.UpdateNodeStatusRequest{
					Conditions:    []model.NodeCondition{{Type: "Ready", Status: "True"}},
					HeartbeatTime: time.Now(),
				})
			}
		}()
	}
	for range workers {
		<-done
	}
}

func TestRegisterNode_HostFacts(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()

	facts := &model.HostFacts{
		CPUVendor:         "AuthenticAMD",
		CPUModel:          "AMD EPYC 7K62",
		CPUIDHash:         "sha256:abc",
		HostKernelRelease: "5.15.0",
		KVMAPIVersion:     12,
	}
	req := &model.RegisterNodeRequest{
		NodeID:    "node-hf",
		HostIP:    "10.0.0.1",
		HostFacts: facts,
	}
	snap, err := svc.RegisterNode(ctx, req)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if snap.HostFacts == nil {
		t.Fatal("snap.HostFacts is nil")
	}
	if snap.HostFacts.CPUIDHash != "sha256:abc" {
		t.Errorf("cpuid_hash = %s", snap.HostFacts.CPUIDHash)
	}

	// Verify HostFacts persisted to store.
	reg, err := fs.GetRegistration(ctx, "node-hf")
	if err != nil {
		t.Fatalf("get reg: %v", err)
	}
	if reg.HostFactsJSON == "" {
		t.Error("HostFactsJSON is empty")
	}
	if reg.CPUIDHash != "sha256:abc" {
		t.Errorf("reg.CPUIDHash = %s", reg.CPUIDHash)
	}
	if reg.HostKernelRelease != "5.15.0" {
		t.Errorf("reg.HostKernelRelease = %s", reg.HostKernelRelease)
	}
}

func TestRegisterNode_ReregisterPreservesPhysicalAndRatio(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()

	// First register: a current cubelet reports physical capacity and ratio.
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID:             "node-rr",
		HostIP:             "10.0.0.1",
		PausedReleaseRatio: floatPtr(0.5),
		HostFacts:          &model.HostFacts{CPUIDHash: "sha256:cpu", CPUCount: 16, MemTotalMB: 65536},
	}); err != nil {
		t.Fatalf("first register: %v", err)
	}

	// Re-register with an old cubelet: physical is 0 and ratio is nil ("unknown").
	snap, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID:    "node-rr",
		HostIP:    "10.0.0.1",
		HostFacts: &model.HostFacts{CPUIDHash: "sha256:cpu", CPUCount: 0, MemTotalMB: 0},
	})
	if err != nil {
		t.Fatalf("re-register: %v", err)
	}

	reg, err := fs.GetRegistration(ctx, "node-rr")
	if err != nil {
		t.Fatalf("get reg: %v", err)
	}
	if reg.CPUCount != 16 || reg.MemTotalMB != 65536 {
		t.Fatalf("physical clobbered on re-register: cpu=%d mem=%d", reg.CPUCount, reg.MemTotalMB)
	}
	if reg.PausedReleaseRatio == nil || *reg.PausedReleaseRatio != 0.5 {
		t.Fatalf("ratio clobbered on re-register: %v", reg.PausedReleaseRatio)
	}
	// The response snapshot must reflect the preserved value, not the nil request.
	if snap.PausedReleaseRatio == nil || *snap.PausedReleaseRatio != 0.5 {
		t.Fatalf("response ratio does not match persisted value: %v", snap.PausedReleaseRatio)
	}
}

func TestUpdateNodeStatus_HostFacts(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	// Register first.
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-hf"})

	// Update with HostFacts.
	facts := &model.HostFacts{
		CPUVendor:         "AuthenticAMD",
		CPUIDHash:         "sha256:xyz",
		HostKernelRelease: "6.6.0",
		KVMAPIVersion:     12,
	}
	snap, err := svc.UpdateNodeStatus(ctx, "node-hf", &model.UpdateNodeStatusRequest{
		HostFacts:     facts,
		HeartbeatTime: time.Now(),
	})
	if err != nil {
		t.Fatalf("update status: %v", err)
	}
	if snap.HostFacts == nil {
		t.Fatal("snap.HostFacts is nil after update")
	}
	if snap.HostFacts.CPUIDHash != "sha256:xyz" {
		t.Errorf("cpuid_hash = %s", snap.HostFacts.CPUIDHash)
	}
}

func TestUpdateNodeStatus_NilHostFactsPreservesExisting(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	// Register with HostFacts.
	facts := &model.HostFacts{CPUIDHash: "sha256:original", HostKernelRelease: "5.15.0", KVMAPIVersion: 12}
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-hf", HostFacts: facts})

	// Heartbeat without HostFacts (nil) should NOT wipe existing facts.
	snap, err := svc.UpdateNodeStatus(ctx, "node-hf", &model.UpdateNodeStatusRequest{
		HeartbeatTime: time.Now(),
	})
	if err != nil {
		t.Fatalf("update status: %v", err)
	}
	if snap.HostFacts == nil {
		t.Fatal("snap.HostFacts was wiped by nil heartbeat")
	}
	if snap.HostFacts.CPUIDHash != "sha256:original" {
		t.Errorf("cpuid_hash = %s, want sha256:original", snap.HostFacts.CPUIDHash)
	}
}

func TestToSchedulerNode_HostFacts(t *testing.T) {
	facts := &model.HostFacts{
		CPUVendor:         "AuthenticAMD",
		CPUIDHash:         "sha256:abc",
		HostKernelRelease: "5.15.0",
		KVMAPIVersion:     12,
	}
	snap := &model.NodeSnapshot{
		NodeID:    "node-1",
		HostIP:    "10.0.0.1",
		HostFacts: facts,
	}
	n := service.ToSchedulerNode(snap)
	if n == nil {
		t.Fatal("expected node")
	}
	if n.HostFacts == nil {
		t.Fatal("HostFacts is nil")
	}
	if n.HostFacts.CPUIDHash != "sha256:abc" {
		t.Errorf("cpuid_hash = %s", n.HostFacts.CPUIDHash)
	}
	if n.HostFacts.CPUVendor != "AuthenticAMD" {
		t.Errorf("cpu_vendor = %s", n.HostFacts.CPUVendor)
	}
}

func TestHostFacts_IsZero(t *testing.T) {
	if !(*model.HostFacts)(nil).IsZero() {
		t.Error("nil should be zero")
	}
	if !(&model.HostFacts{}).IsZero() {
		t.Error("empty should be zero")
	}
	if (&model.HostFacts{CPUVendor: "x"}).IsZero() {
		t.Error("vendor set should not be zero")
	}
	if (&model.HostFacts{KVMAPIVersion: 12}).IsZero() {
		t.Error("kvm set should not be zero")
	}
	if (&model.HostFacts{CPUCount: 16}).IsZero() {
		t.Error("cpu_count set should not be zero")
	}
	if (&model.HostFacts{MemTotalMB: 65536}).IsZero() {
		t.Error("mem_total_mb set should not be zero")
	}
	if (&model.HostFacts{CpuOvercommitFactor: 1.0}).IsZero() {
		t.Error("cpu_overcommit_factor set should not be zero")
	}
	if (&model.HostFacts{MemOvercommitFactor: 1.25}).IsZero() {
		t.Error("mem_overcommit_factor set should not be zero")
	}
}

// --- T1: DeleteNodeLabel ---

func TestDeleteNodeLabel(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "node-1",
		Labels: map[string]string{"zone": "gz", "rack": "r1"},
	})

	if err := svc.DeleteNodeLabel(ctx, "node-1", "rack", "admin"); err != nil {
		t.Fatalf("delete label: %v", err)
	}
	snap, _ := svc.GetNode(ctx, "node-1")
	if _, ok := snap.Labels["rack"]; ok {
		t.Error("rack label should be deleted")
	}
	if snap.Labels["zone"] != "gz" {
		t.Error("zone label should remain")
	}
}

func TestDeleteNodeLabel_RejectsReservedLabel(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	err := svc.DeleteNodeLabel(ctx, "node-1", model.LabelSchedulingDisabled, "admin")
	if err == nil {
		t.Fatal("expected error for reserved label")
	}
	if !strings.Contains(err.Error(), "reserved") {
		t.Errorf("err=%v, want contains 'reserved'", err)
	}
}

func TestDeleteNodeLabel_RejectsInvalidKey(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	if err := svc.DeleteNodeLabel(ctx, "node-1", "", "admin"); err == nil {
		t.Fatal("expected error for empty key")
	}
}

func TestDeleteNodeLabel_NodeNotFound(t *testing.T) {
	svc, _ := newTestService(t)
	err := svc.DeleteNodeLabel(context.Background(), "missing", "zone", "admin")
	if err == nil {
		t.Fatal("expected error for missing node")
	}
}

// --- T2: DB failure injection ---

func TestDeleteNodeLabel_StoreFailure(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1", Labels: map[string]string{"zone": "gz"}})

	dbErr := errors.New("db connection lost")
	fs.failOnGetRegistration = dbErr
	err := svc.DeleteNodeLabel(ctx, "node-1", "zone", "admin")
	if !errors.Is(err, dbErr) {
		t.Errorf("err=%v, want dbErr", err)
	}
}

func TestUpdateLabels_StoreFailure(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	dbErr := errors.New("db write failed")
	fs.failOnUpdateLabels = dbErr
	err := svc.UpdateNodeLabels(ctx, "node-1", map[string]string{"zone": "gz"}, "admin")
	if !errors.Is(err, dbErr) {
		t.Errorf("err=%v, want dbErr", err)
	}
}

// --- T3: label limit boundary ---

func TestRegisterNode_LabelLimitBoundary(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	// 64 labels should succeed.
	labels := make(map[string]string, 64)
	for i := range 64 {
		labels[fmt.Sprintf("key-%d", i)] = "v"
	}
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-64", Labels: labels}); err != nil {
		t.Fatalf("64 labels should succeed: %v", err)
	}

	// 65 labels should fail.
	labels["overflow"] = "v"
	_, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-65", Labels: labels})
	if err == nil {
		t.Fatal("65 labels should fail")
	}
}

// The label API lets an operator fill all 64 operator labels while the node
// keeps machine-type, isolation and data-plane keys. The register path must
// accept that same node, otherwise its next Cubelet re-registration fails and
// the node stops refreshing capacity and labels.
func TestRegisterNode_AcceptsLabelsFilledByAPIWithReservedKeys(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	seedMachineTypeLabel(t, fs, "node-1", "intel-k66")
	if _, err := svc.SetNodeSchedulingDisabled(ctx, "node-1", true, "admin", ""); err != nil {
		t.Fatalf("isolate: %v", err)
	}

	user := make(map[string]string, maxLabelsForTest())
	for i := 0; i < maxLabelsForTest(); i++ {
		user[fmt.Sprintf("k-%d", i)] = "v"
	}
	if err := svc.ReplaceNodeLabels(ctx, "node-1", user, "admin"); err != nil {
		t.Fatalf("replace 64 user labels: %v", err)
	}

	// Cubelet re-registers with its own data-plane labels on top of that state.
	cubelet := map[string]string{
		"kubernetes.io/arch":     "amd64",
		"beta.kubernetes.io/os":  "linux",
		"kubernetes.io/hostname": "node-1",
	}
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1", Labels: cubelet}); err != nil {
		t.Fatalf("re-register after the API filled the budget: %v", err)
	}

	snap, err := svc.GetNode(ctx, "node-1")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if snap.Labels[model.LabelMachineType] != "intel-k66" {
		t.Fatalf("machine-type = %q, want preserved", snap.Labels[model.LabelMachineType])
	}
	if snap.Labels[model.LabelSchedulingDisabled] != model.LabelSchedulingDisabledValue {
		t.Fatalf("isolation = %q, want preserved", snap.Labels[model.LabelSchedulingDisabled])
	}
}

// --- T4: surviving exported functions ---

func TestGetNodeComponentVersions(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})
	_, _ = svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		Versions: []model.ComponentVersion{
			{Component: "guest-image", Version: "v2.0"},
			{Component: "cube-agent", Version: "v1.5"},
		},
		HeartbeatTime: time.Now(),
	})

	snap, err := svc.GetNode(ctx, "node-1")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if len(snap.Versions) != 2 {
		t.Errorf("versions count=%d, want 2", len(snap.Versions))
	}
}

func TestGetVersionMatrix(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})
	_, _ = svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		Versions:      []model.ComponentVersion{{Component: "guest-image", Version: "v2.0"}},
		HeartbeatTime: time.Now(),
	})

	vm, err := svc.GetVersionMatrix(ctx)
	if err != nil {
		t.Fatalf("get version matrix: %v", err)
	}
	if vm == nil {
		t.Fatal("version matrix should not be nil")
	}
}

func TestListOperations(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})
	_, _ = svc.SetNodeSchedulingDisabled(ctx, "node-1", true, "admin", "test")

	ops, err := svc.ListOperations(ctx, "node-1", 10)
	if err != nil {
		t.Fatalf("list operations: %v", err)
	}
	if len(ops) == 0 {
		t.Fatal("expected at least one operation")
	}
}

func TestListOperationsByTypes(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})
	for _, op := range []*store.NodeOperation{
		{NodeID: "node-1", Type: model.OpIsolate, Operator: "a"},
		{NodeID: "node-1", Type: model.OpSetQuota, Operator: "a"},
		{NodeID: "node-1", Type: model.OpSetQuota, Operator: "b"},
	} {
		fs.ops = append(fs.ops, op)
	}

	ops, err := svc.ListOperationsByTypes(ctx, "node-1", []string{model.OpSetQuota}, 10)
	if err != nil {
		t.Fatalf("list operations by types: %v", err)
	}
	if len(ops) != 2 {
		t.Fatalf("expected 2 quota ops, got %d", len(ops))
	}
	for _, op := range ops {
		if op.Type != model.OpSetQuota {
			t.Fatalf("unexpected op type %q", op.Type)
		}
	}
}

// TestGetNode_DBRebuildRestoresMetricFromRedis verifies a DB rebuild (Redis
// snapshot miss) overlays real-time metric from the Redis metric hash.
func TestGetNode_DBRebuildRestoresMetricFromRedis(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	// Register a node.
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID:       "node-metric",
		HostIP:       "10.0.0.1",
		InstanceType: "cubebox",
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	// Simulate a heartbeat that carries allocated + disk metrics.
	if _, err := svc.UpdateNodeStatus(ctx, "node-metric", &model.UpdateNodeStatusRequest{
		HeartbeatTime: time.Now(),
		Conditions:    []model.NodeCondition{{Type: "Ready", Status: "True"}},
		Allocated: &model.AllocatedResources{
			MilliCPU:  2000,
			MemoryMB:  2048,
			MvmNum:    1,
			NicQueues: 2,
		},
		DiskUsage: &model.DiskUsage{
			DataDiskUsagePer:    55.5,
			StorageDiskUsagePer: 66.6,
			SysDiskUsagePer:     77.7,
		},
	}); err != nil {
		t.Fatalf("update status: %v", err)
	}

	// Inject a metric-hash read returning the live metric.
	cleanup := nodemetric.SetReadNodeMetricHook(func(nodeID string) (*nodemetric.NodeMetric, error) {
		if nodeID != "node-metric" {
			t.Errorf("metric hook nodeID = %q, want node-metric", nodeID)
		}
		pct := 83.5
		return &nodemetric.NodeMetric{
			CPUUtil:             &pct,
			NodeID:              nodeID,
			MetricTime:          time.Now(),
			HasAllocated:        true,
			MilliCPUUsage:       2000,
			MemoryMBUsage:       2048,
			MvmNum:              1,
			NicQueues:           2,
			HasDisk:             true,
			DataDiskUsagePer:    55.5,
			StorageDiskUsagePer: 66.6,
			SysDiskUsagePer:     77.7,
		}, nil
	})
	defer cleanup()

	// fakeNodeStore has no Redis snapshot, so GetNode does a DB rebuild.
	snap, err := svc.GetNode(ctx, "node-metric")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if snap == nil {
		t.Fatal("expected non-nil snapshot")
	}

	// Verify the metric fields were restored from the metric hash.
	if service.ToSchedulerNode(snap).CpuUtil != 83.5 {
		t.Fatalf("restored CPU utilization = %v", snap.CPUUtil)
	}
	if snap.MvmNum != 1 {
		t.Errorf("MvmNum = %d, want 1", snap.MvmNum)
	}
	if snap.QuotaCpuUsage != 2000 {
		t.Errorf("QuotaCpuUsage = %d, want 2000", snap.QuotaCpuUsage)
	}
	if snap.QuotaMemUsage != 2048 {
		t.Errorf("QuotaMemUsage = %d, want 2048", snap.QuotaMemUsage)
	}
	if snap.DataDiskUsagePer != 55.5 {
		t.Errorf("DataDiskUsagePer = %f, want 55.5", snap.DataDiskUsagePer)
	}
	if snap.SysDiskUsagePer != 77.7 {
		t.Errorf("SysDiskUsagePer = %f, want 77.7", snap.SysDiskUsagePer)
	}
	if snap.MetricUpdate.IsZero() {
		t.Error("MetricUpdate should be non-zero after restore")
	}
}

// TestGetNode_DBRebuildMetricMissLeavesZeroMetric verifies a DB rebuild with
// both snapshot and metric hash missing stays valid with zero metrics.
func TestGetNode_DBRebuildMetricMissLeavesZeroMetric(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID:       "node-nometric",
		HostIP:       "10.0.0.2",
		InstanceType: "cubebox",
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	// Metric hash also misses.
	cleanup := nodemetric.SetReadNodeMetricHook(func(nodeID string) (*nodemetric.NodeMetric, error) {
		return nil, nil // miss
	})
	defer cleanup()

	snap, err := svc.GetNode(ctx, "node-nometric")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if snap == nil {
		t.Fatal("expected non-nil snapshot")
	}
	if snap.MvmNum != 0 {
		t.Errorf("MvmNum = %d, want 0 on metric miss", snap.MvmNum)
	}
	if !snap.MetricUpdate.IsZero() {
		t.Error("MetricUpdate should be zero on metric miss")
	}
}

func TestUpdateNodeStatus_HostFactsUnchangedSkipsPersist(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	facts := &model.HostFacts{CPUIDHash: "sha256:abc", HostKernelRelease: "5.15.0", KVMAPIVersion: 12}
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-hf-diff", HostFacts: facts}); err != nil {
		t.Fatalf("register: %v", err)
	}

	heartbeat := func(f *model.HostFacts) {
		t.Helper()
		if _, err := svc.UpdateNodeStatus(ctx, "node-hf-diff", &model.UpdateNodeStatusRequest{HostFacts: f}); err != nil {
			t.Fatalf("heartbeat: %v", err)
		}
	}

	// Same facts as registered: no rewrite expected.
	heartbeat(&model.HostFacts{CPUIDHash: "sha256:abc", HostKernelRelease: "5.15.0", KVMAPIVersion: 12})
	// Repeated identical reports: still no writes.
	heartbeat(&model.HostFacts{CPUIDHash: "sha256:abc", HostKernelRelease: "5.15.0", KVMAPIVersion: 12})
	fs.mu.Lock()
	calls := fs.updateHostFactsCalls
	fs.mu.Unlock()
	if calls != 0 {
		t.Fatalf("unchanged host facts must skip persist, got %d calls", calls)
	}

	// A changed fact must persist exactly once.
	heartbeat(&model.HostFacts{CPUIDHash: "sha256:changed", HostKernelRelease: "5.15.0", KVMAPIVersion: 12})
	fs.mu.Lock()
	calls = fs.updateHostFactsCalls
	fs.mu.Unlock()
	if calls != 1 {
		t.Fatalf("changed host facts must persist once, got %d calls", calls)
	}

	// The returned view reflects the update even though the writer is diffed.
	snap, err := svc.GetNode(ctx, "node-hf-diff")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if snap.HostFacts == nil || snap.HostFacts.CPUIDHash != "sha256:changed" {
		t.Fatalf("host facts = %+v, want sha256:changed", snap.HostFacts)
	}
}

func TestUpdateNodeStatus_QuotaPersistsOnChange(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "node-q", QuotaCPU: 4000, QuotaMemMB: 8192, MaxMvmNum: 16,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	q := &model.QuotaReport{MilliCPU: 8000, MemMB: 16384, MaxMvmNum: 32, CreateConcurrentNum: 5}
	snap, err := svc.UpdateNodeStatus(ctx, "node-q", &model.UpdateNodeStatusRequest{Quota: q})
	if err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if snap.QuotaCPU != q.MilliCPU || snap.QuotaMemMB != q.MemMB ||
		snap.MaxMvmNum != q.MaxMvmNum || snap.CreateConcurrentNum != q.CreateConcurrentNum {
		t.Fatalf("returned snapshot quota = %+v, want %+v", snap, q)
	}
	reg, err := fs.GetRegistration(ctx, "node-q")
	if err != nil {
		t.Fatalf("get reg: %v", err)
	}
	if reg.QuotaCPU != q.MilliCPU || reg.QuotaMemMB != q.MemMB || reg.MaxMvmNum != q.MaxMvmNum {
		t.Fatalf("registration quota not persisted: %+v", reg)
	}

	// Same quota again: diff-then-write must skip the DB update.
	if _, err := svc.UpdateNodeStatus(ctx, "node-q", &model.UpdateNodeStatusRequest{Quota: q}); err != nil {
		t.Fatalf("second heartbeat: %v", err)
	}
	fs.mu.Lock()
	calls := fs.updateQuotaCalls
	fs.mu.Unlock()
	if calls != 1 {
		t.Fatalf("expected exactly 1 UpdateQuota call, got %d", calls)
	}

	// The refreshed view must expose the new quota to CubeMaster.
	nodes, err := svc.ListNodes(ctx)
	if err != nil {
		t.Fatalf("list nodes: %v", err)
	}
	for _, n := range nodes {
		if n.NodeID == "node-q" && n.QuotaCPU != q.MilliCPU {
			t.Fatalf("listed node quota = %d, want %d", n.QuotaCPU, q.MilliCPU)
		}
	}
}

func TestUpdateNodeStatus_QuotaIgnoredWhenNilOrZero(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "node-q", QuotaCPU: 4000,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	reqs := []*model.UpdateNodeStatusRequest{
		{Quota: nil},
		{Quota: &model.QuotaReport{}},
	}
	for i, req := range reqs {
		if _, err := svc.UpdateNodeStatus(ctx, "node-q", req); err != nil {
			t.Fatalf("heartbeat %d: %v", i, err)
		}
	}
	fs.mu.Lock()
	calls := fs.updateQuotaCalls
	fs.mu.Unlock()
	if calls != 0 {
		t.Fatalf("nil/zero quota must not touch the registration row, got %d calls", calls)
	}
	reg, err := fs.GetRegistration(ctx, "node-q")
	if err != nil {
		t.Fatalf("get reg: %v", err)
	}
	if reg.QuotaCPU != 4000 {
		t.Fatalf("registration quota = %d, want unchanged 4000", reg.QuotaCPU)
	}
}

func TestUpdateNodeStatus_RatioOnlyQuotaIsApplied(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "node-q", QuotaCPU: 4000,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	// A ratio-only report (all counters zero) must not be discarded as empty.
	if _, err := svc.UpdateNodeStatus(ctx, "node-q", &model.UpdateNodeStatusRequest{
		Quota: &model.QuotaReport{PausedReleaseRatio: floatPtr(0.5)},
	}); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	fs.mu.Lock()
	calls := fs.updateQuotaCalls
	fs.mu.Unlock()
	if calls == 0 {
		t.Fatal("ratio-only quota must reach the store")
	}
	reg, err := fs.GetRegistration(ctx, "node-q")
	if err != nil {
		t.Fatalf("get reg: %v", err)
	}
	if reg.PausedReleaseRatio == nil || *reg.PausedReleaseRatio != 0.5 {
		t.Fatalf("registration ratio = %v, want 0.5", reg.PausedReleaseRatio)
	}
}

func TestUpdateNodeStatus_QuotaStoreFailureKeepsSnapshot(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "node-q", QuotaCPU: 4000,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	fs.mu.Lock()
	fs.failOnUpdateQuota = errors.New("db down")
	fs.mu.Unlock()

	q := &model.QuotaReport{MilliCPU: 9000}
	snap, err := svc.UpdateNodeStatus(ctx, "node-q", &model.UpdateNodeStatusRequest{Quota: q})
	if err != nil {
		t.Fatalf("heartbeat should survive quota store failure: %v", err)
	}
	if snap.QuotaCPU != 4000 {
		t.Fatalf("snapshot quota = %d, want stale 4000 while store fails", snap.QuotaCPU)
	}

	// Store recovers: the next heartbeat retries the same diff and succeeds.
	fs.mu.Lock()
	fs.failOnUpdateQuota = nil
	fs.mu.Unlock()
	snap, err = svc.UpdateNodeStatus(ctx, "node-q", &model.UpdateNodeStatusRequest{Quota: q})
	if err != nil {
		t.Fatalf("heartbeat after recovery: %v", err)
	}
	if snap.QuotaCPU != 9000 {
		t.Fatalf("snapshot quota = %d, want 9000 after recovery", snap.QuotaCPU)
	}
}

// TestUpdateNodeStatus_QuotaSyncsCapacity verifies that a heartbeat-driven
// quota change updates Capacity/Allocatable (in the returned snapshot and in
// the persisted registration row) to the same numbers as QuotaCPU/QuotaMemMB,
// so the scheduler never sees a stale ceiling after a quota hot reload.
func TestUpdateNodeStatus_QuotaSyncsCapacity(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID:      "node-q",
		Capacity:    model.ResourceSnapshot{MilliCPU: 4000, MemoryMB: 8192},
		Allocatable: model.ResourceSnapshot{MilliCPU: 4000, MemoryMB: 8192},
		QuotaCPU:    4000, QuotaMemMB: 8192,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	q := &model.QuotaReport{MilliCPU: 4000, MemMB: 16384}
	snap, err := svc.UpdateNodeStatus(ctx, "node-q", &model.UpdateNodeStatusRequest{Quota: q})
	if err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	want := model.ResourceSnapshot{MilliCPU: q.MilliCPU, MemoryMB: q.MemMB}
	if snap.Capacity != want || snap.Allocatable != want {
		t.Fatalf("snapshot capacity=%+v allocatable=%+v, want %+v", snap.Capacity, snap.Allocatable, want)
	}

	reg, err := fs.GetRegistration(ctx, "node-q")
	if err != nil {
		t.Fatalf("get reg: %v", err)
	}
	var gotCap, gotAlloc model.ResourceSnapshot
	if err := json.Unmarshal([]byte(reg.CapacityJSON), &gotCap); err != nil {
		t.Fatalf("unmarshal capacity_json: %v", err)
	}
	if err := json.Unmarshal([]byte(reg.AllocatableJSON), &gotAlloc); err != nil {
		t.Fatalf("unmarshal allocatable_json: %v", err)
	}
	if gotCap != want || gotAlloc != want {
		t.Fatalf("persisted capacity=%+v allocatable=%+v, want %+v", gotCap, gotAlloc, want)
	}
	if reg.QuotaMemMB != want.MemoryMB {
		t.Fatalf("persisted quota_mem_mb = %d, want %d", reg.QuotaMemMB, want.MemoryMB)
	}
}

// TestUpdateNodeStatus_QuotaSelfHealsDriftedCapacity verifies that a node
// whose capacity_json/allocatable_json drifted from quota_cpu/quota_mem_mb
// before this fix (e.g. a pre-fix row) is corrected by the next heartbeat,
// even when the reported quota numbers themselves are unchanged.
func TestUpdateNodeStatus_QuotaSelfHealsDriftedCapacity(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "node-q", QuotaCPU: 4000, QuotaMemMB: 8192,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	// Simulate the pre-fix drift: capacity_json stuck at registration time
	// while quota_cpu/quota_mem_mb already moved on.
	fs.mu.Lock()
	fs.regs["node-q"].CapacityJSON = model.MustJSON(model.ResourceSnapshot{MilliCPU: 2000, MemoryMB: 4096})
	fs.regs["node-q"].AllocatableJSON = fs.regs["node-q"].CapacityJSON
	fs.mu.Unlock()

	// Same quota numbers as already stored: without the drift check this
	// heartbeat would be skipped by the diff-then-write short-circuit.
	q := &model.QuotaReport{MilliCPU: 4000, MemMB: 8192}
	snap, err := svc.UpdateNodeStatus(ctx, "node-q", &model.UpdateNodeStatusRequest{Quota: q})
	if err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	want := model.ResourceSnapshot{MilliCPU: 4000, MemoryMB: 8192}
	if snap.Capacity != want || snap.Allocatable != want {
		t.Fatalf("snapshot capacity=%+v allocatable=%+v, want %+v", snap.Capacity, snap.Allocatable, want)
	}
	reg, err := fs.GetRegistration(ctx, "node-q")
	if err != nil {
		t.Fatalf("get reg: %v", err)
	}
	var gotCap model.ResourceSnapshot
	if err := json.Unmarshal([]byte(reg.CapacityJSON), &gotCap); err != nil {
		t.Fatalf("unmarshal capacity_json: %v", err)
	}
	if gotCap != want {
		t.Fatalf("persisted capacity=%+v, want %+v", gotCap, want)
	}
}

// --- label semantics: merge vs replace, control-plane owned keys ---

func TestReplaceNodeLabels_RemovesUnlistedUserLabels(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "node-1",
		Labels: map[string]string{"zone": "gz", "rack": "r1"},
	})

	if err := svc.ReplaceNodeLabels(ctx, "node-1", map[string]string{"zone": "sh"}, "admin"); err != nil {
		t.Fatalf("replace labels: %v", err)
	}
	snap, err := svc.GetNode(ctx, "node-1")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	if snap.Labels["zone"] != "sh" {
		t.Errorf("zone = %q, want sh", snap.Labels["zone"])
	}
	if _, ok := snap.Labels["rack"]; ok {
		t.Error("rack should be removed by replace")
	}
}

func TestUpdateNodeLabels_MachineTypeIsReserved(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "node-1",
		Labels: map[string]string{"zone": "gz"},
	})
	seedMachineTypeLabel(t, fs, "node-1", "intel-k66")
	if err := svc.UpdateNodeLabels(ctx, "node-1", map[string]string{model.LabelMachineType: "amd-k66"}, "admin"); !errors.Is(err, service.ErrReservedLabel) {
		t.Fatalf("machine-type write = %v, want ErrReservedLabel", err)
	}
	if err := svc.UpdateNodeLabels(ctx, "node-1", map[string]string{"zone": "sh"}, "admin"); err != nil {
		t.Fatalf("update labels: %v", err)
	}
	snap, _ := svc.GetNode(ctx, "node-1")
	if snap.Labels[model.LabelMachineType] != "intel-k66" {
		t.Fatalf("machine-type = %q, want intel-k66", snap.Labels[model.LabelMachineType])
	}
}

func TestReplaceNodeLabels_RejectsReservedKeys(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	if err := svc.ReplaceNodeLabels(ctx, "node-1", map[string]string{model.LabelSchedulingDisabled: "true"}, "admin"); err == nil {
		t.Error("replace must reject the isolation reserved key")
	}
}

func TestRegisterNode_PreservesControlPlaneLabels(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	// Simulate the admin path writing machine-type.
	reg, _ := fs.GetRegistration(ctx, "node-1")
	if err := fs.UpdateLabels(ctx, "node-1", map[string]string{
		model.LabelMachineType:        "intel-k66",
		model.LabelSchedulingDisabled: "true",
	}); err != nil {
		t.Fatalf("seed labels: %v", err)
	}
	_ = reg

	// A Cubelet re-registration must not clear or overwrite control-plane
	// owned labels.
	_, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "node-1",
		Labels: map[string]string{"zone": "gz", model.LabelMachineType: "amd-k66"},
	})
	if err != nil {
		t.Fatalf("re-register: %v", err)
	}
	snap, _ := svc.GetNode(ctx, "node-1")
	if snap.Labels[model.LabelMachineType] != "intel-k66" {
		t.Errorf("machine-type = %q, want preserved intel-k66", snap.Labels[model.LabelMachineType])
	}
	if snap.Labels[model.LabelSchedulingDisabled] != "true" {
		t.Errorf("scheduling-disabled = %q, want preserved true", snap.Labels[model.LabelSchedulingDisabled])
	}
}

func TestDeleteNodeLabel_RejectsMachineType(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})
	seedMachineTypeLabel(t, fs, "node-1", "intel-k66")
	if err := svc.DeleteNodeLabel(ctx, "node-1", model.LabelMachineType, "admin"); !errors.Is(err, service.ErrReservedLabel) {
		t.Fatalf("delete machine-type = %v, want ErrReservedLabel", err)
	}
	snap, _ := svc.GetNode(ctx, "node-1")
	if snap.Labels[model.LabelMachineType] != "intel-k66" {
		t.Fatalf("machine-type = %q, want preserved", snap.Labels[model.LabelMachineType])
	}
}

func TestReplaceNodeLabels_LabelLimit(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})
	labels := make(map[string]string, 65)
	for i := 0; i < 65; i++ {
		labels[fmt.Sprintf("k-%d", i)] = "v"
	}
	if err := svc.ReplaceNodeLabels(ctx, "node-1", labels, "admin"); err == nil {
		t.Fatal("replace must enforce the per-node label limit")
	}
}

func TestReplaceNodeLabels_KeepsMachineType(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "node-1",
		Labels: map[string]string{"team": "infra"},
	})
	seedMachineTypeLabel(t, fs, "node-1", "intel-k66")
	if err := svc.ReplaceNodeLabels(ctx, "node-1", map[string]string{"zone": "gz"}, "admin"); err != nil {
		t.Fatalf("replace: %v", err)
	}
	snap, _ := svc.GetNode(ctx, "node-1")
	if snap.Labels[model.LabelMachineType] != "intel-k66" {
		t.Errorf("machine-type must survive replace, got %q", snap.Labels[model.LabelMachineType])
	}
	if _, ok := snap.Labels["team"]; ok {
		t.Error("team should be removed by replace")
	}
	if err := svc.UpdateNodeLabels(ctx, "node-1", map[string]string{model.LabelMachineType: "amd-k66"}, "admin"); !errors.Is(err, service.ErrReservedLabel) {
		t.Fatalf("update machine-type = %v, want ErrReservedLabel", err)
	}
	if err := svc.DeleteNodeLabel(ctx, "node-1", model.LabelMachineType, "admin"); !errors.Is(err, service.ErrReservedLabel) {
		t.Fatalf("delete machine-type = %v, want ErrReservedLabel", err)
	}
}

func TestReplaceNodeLabels_RejectsMachineTypeInPayload(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})
	seedMachineTypeLabel(t, fs, "node-1", "intel-k66")
	// replace must not silently ignore a supplied machine-type.
	if err := svc.ReplaceNodeLabels(ctx, "node-1", map[string]string{
		model.LabelMachineType: "amd-k66",
		"zone":                 "gz",
	}, "admin"); err == nil {
		t.Fatal("replace must reject machine-type in the payload")
	}
	snap, _ := svc.GetNode(ctx, "node-1")
	if snap.Labels[model.LabelMachineType] != "intel-k66" {
		t.Errorf("machine-type changed to %q", snap.Labels[model.LabelMachineType])
	}
}

func TestReplaceNodeLabels_RejectsNilBody(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "node-1",
		Labels: map[string]string{"zone": "gz"},
	})
	if err := svc.ReplaceNodeLabels(ctx, "node-1", nil, "admin"); err == nil {
		t.Fatal("nil labels must be rejected instead of clearing everything")
	}
	snap, _ := svc.GetNode(ctx, "node-1")
	if snap.Labels["zone"] != "gz" {
		t.Error("labels must survive a rejected nil replace")
	}
}

func TestReplaceNodeLabels_MachineTypeDoesNotConsumeLimit(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})
	seedMachineTypeLabel(t, fs, "node-1", "intel-k66")
	labels := make(map[string]string, maxLabelsForTest())
	for i := 0; i < maxLabelsForTest(); i++ {
		labels[fmt.Sprintf("k-%d", i)] = "v"
	}
	// machine-type is reserved and does not consume the 64-label operator budget.
	if err := svc.ReplaceNodeLabels(ctx, "node-1", labels, "admin"); err != nil {
		t.Fatalf("64 user labels plus machine-type must be accepted: %v", err)
	}
	snap, _ := svc.GetNode(ctx, "node-1")
	if snap.Labels[model.LabelMachineType] != "intel-k66" {
		t.Fatalf("machine-type = %q, want preserved", snap.Labels[model.LabelMachineType])
	}
	labels["extra"] = "v"
	if err := svc.ReplaceNodeLabels(ctx, "node-1", labels, "admin"); err == nil {
		t.Fatal("65 user labels must still be rejected")
	}
}

func maxLabelsForTest() int { return 64 }

func TestUpdateNodeLabels_RejectsMachineTypeValue(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})
	for _, value := range []string{"", "Intel-K66", "intel_k66", "-abc", "intel-k66"} {
		if err := svc.UpdateNodeLabels(ctx, "node-1", map[string]string{model.LabelMachineType: value}, "admin"); !errors.Is(err, service.ErrReservedLabel) {
			t.Errorf("machine-type %q: err = %v, want ErrReservedLabel", value, err)
		}
	}
}

func TestUpdateNodeLabels_NotFoundDoesNotWriteSnapshot(t *testing.T) {
	svc, _ := newTestService(t)
	if err := svc.UpdateNodeLabels(context.Background(), "missing", map[string]string{"a": "b"}, "admin"); err == nil {
		t.Fatal("expected error for missing node")
	}
}

func TestSchedulerPhysicalTotalsAfterQuotaReconciliation(t *testing.T) {
	snap := &model.NodeSnapshot{Capacity: model.ResourceSnapshot{MilliCPU: 16000, MemoryMB: 16384}, QuotaCPU: 16000, QuotaMemMB: 16384,
		HostFacts: &model.HostFacts{CPUCount: 8, MemTotalMB: 8192}, MemUsage: 6144}
	n := service.ToSchedulerNode(snap)
	if n.CpuTotal != 8 || n.MemMBTotal != 8192 || n.MemUsage != 6144 || n.QuotaCpu != 16000 || n.QuotaMem != 16384 {
		t.Fatalf("unexpected scheduler resources: %+v", n)
	}
	snap.HostFacts = nil
	snap.HostMetrics = true
	if got := service.ToSchedulerNode(snap); got.MemMBTotal != 0 || got.QuotaMem != 16384 {
		t.Fatalf("quota used as physical memory: %+v", got)
	}
	snap.HostMetrics = false
	if got := service.ToSchedulerNode(snap); got.MemMBTotal != 16384 {
		t.Fatalf("legacy capacity lost: %+v", got)
	}
}
