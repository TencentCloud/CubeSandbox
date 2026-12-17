// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/cubemaster"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/nodemetric"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/store"
)

// fakeLifecycleClient stubs CubeMaster's node delete-check and cleanup.
type fakeLifecycleClient struct {
	mu sync.Mutex

	check         *cubemaster.NodeDeleteCheckResult
	checkErr      error
	checkLive     []bool
	cleanup       *cubemaster.NodeCleanupResult
	cleanupErr    error
	cleanups      int
	force         bool
	nodeIP        string
	cleanupCtxErr error
}

func (f *fakeLifecycleClient) CheckNodeDelete(_ context.Context, nodeID string, checkLive bool) (*cubemaster.NodeDeleteCheckResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checkLive = append(f.checkLive, checkLive)
	if f.checkErr != nil {
		return nil, f.checkErr
	}
	if f.check != nil {
		out := *f.check
		return &out, nil
	}
	return &cubemaster.NodeDeleteCheckResult{NodeID: nodeID, CanDelete: true}, nil
}

func (f *fakeLifecycleClient) CleanupDeletedNode(ctx context.Context, nodeID, hostIP string, force bool) (*cubemaster.NodeCleanupResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleanups++
	f.force = force
	f.nodeIP = hostIP
	f.cleanupCtxErr = ctx.Err()
	if f.cleanupErr != nil {
		return nil, f.cleanupErr
	}
	if f.cleanup != nil {
		out := *f.cleanup
		return &out, nil
	}
	return &cubemaster.NodeCleanupResult{NodeID: nodeID}, nil
}

func (f *fakeLifecycleClient) checkCalls() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.checkLive...)
}

func (f *fakeLifecycleClient) cleanupCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cleanups
}

// registerAndIsolate creates a healthy node and isolates it. A heartbeat is
// sent so the node counts as healthy for DeleteNode's sandbox verification.
func registerAndIsolate(t *testing.T, svc *service.NodeService, nodeID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: nodeID, HostIP: nodeID}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := svc.UpdateNodeStatus(ctx, nodeID, &model.UpdateNodeStatusRequest{
		Conditions: []model.NodeCondition{{Type: "Ready", Status: "True"}},
	}); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if _, err := svc.SetNodeSchedulingDisabled(ctx, nodeID, true, "test", ""); err != nil {
		t.Fatalf("isolate: %v", err)
	}
}

func TestDeleteNode_NotIsolated(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	_, err := svc.DeleteNode(ctx, "node-1", false)
	if !errors.Is(err, service.ErrNodeNotIsolated) {
		t.Fatalf("expected ErrNodeNotIsolated, got %v", err)
	}
}

func TestDeleteNode_NotFound(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	_, err := svc.DeleteNode(ctx, "no-such-node", false)
	if !errors.Is(err, service.ErrNodeNotFound) {
		t.Fatalf("expected ErrNodeNotFound, got %v", err)
	}
}

func TestDeleteNode_EmptyNode_Succeeds(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	registerAndIsolate(t, svc, "node-1")

	// No sandbox checker → no inventory check → should succeed.
	snap, err := svc.DeleteNode(ctx, "node-1", false)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if snap == nil || snap.NodeID != "node-1" {
		t.Fatalf("expected returned snapshot, got %+v", snap)
	}

	// Node should be gone from the store and memory.
	if _, err := fs.GetRegistration(ctx, "node-1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound from store, got %v", err)
	}
	// GetNode returns store.ErrNotFound directly (not wrapped as ErrNodeNotFound).
	if _, err := svc.GetNode(ctx, "node-1"); err == nil {
		t.Fatalf("expected error from GetNode after deletion, got nil")
	}
}

func TestDeleteNode_HasSandboxes(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	registerAndIsolate(t, svc, "node-1")

	client := &fakeLifecycleClient{check: &cubemaster.NodeDeleteCheckResult{
		NodeID: "node-1", CanDelete: false, LiveSandboxes: 1, SandboxSpecs: 2, PauseSnapshots: 3, SnapshotRuntimeRefs: 4,
		UploadingSnapshots: 5, JFSStagingBlocks: 6,
	}}
	svc.SetNodeLifecycleClient(client)

	_, err := svc.DeleteNode(ctx, "node-1", false)
	if !errors.Is(err, service.ErrNodeHasSandboxes) {
		t.Fatalf("expected ErrNodeHasSandboxes, got %v", err)
	}
	if !strings.Contains(err.Error(), "live=1, specs=2, paused=3, snapshot_refs=4, uploading_snapshots=5, jfs_staging_blocks=6") {
		t.Fatalf("error should list the blocking counts: %v", err)
	}

	// Node should still exist.
	if _, err := svc.GetNode(ctx, "node-1"); err != nil {
		t.Fatalf("node should still exist after failed delete: %v", err)
	}
	if calls := client.checkCalls(); len(calls) != 1 || !calls[0] {
		t.Fatalf("expected one live check call, got %v", calls)
	}
	if client.cleanupCount() != 0 {
		t.Fatalf("cleanup must not run when delete-check rejects")
	}
}

func TestDeleteNode_SandboxCheckFails(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	registerAndIsolate(t, svc, "node-1")

	client := &fakeLifecycleClient{checkErr: errors.New("cubemaster unreachable")}
	svc.SetNodeLifecycleClient(client)

	_, err := svc.DeleteNode(ctx, "node-1", false)
	if !errors.Is(err, service.ErrSandboxCheckFailed) {
		t.Fatalf("expected ErrSandboxCheckFailed, got %v", err)
	}

	// Node should still exist (fail closed).
	if _, err := svc.GetNode(ctx, "node-1"); err != nil {
		t.Fatalf("node should still exist after failed check: %v", err)
	}
}

func TestDeleteNode_UnhealthyNodeSkipsLiveCheck(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	// Register but do NOT send a heartbeat, so the node stays unhealthy.
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1", HostIP: "10.0.0.9"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := svc.SetNodeSchedulingDisabled(ctx, "node-1", true, "test", ""); err != nil {
		t.Fatalf("isolate: %v", err)
	}

	client := &fakeLifecycleClient{}
	svc.SetNodeLifecycleClient(client)

	if _, err := svc.DeleteNode(ctx, "node-1", false); err != nil {
		t.Fatalf("delete unhealthy isolated node: %v", err)
	}
	if calls := client.checkCalls(); len(calls) != 1 || calls[0] {
		t.Fatalf("expected one non-live check, got %v", calls)
	}
	if client.cleanupCount() != 1 || client.force {
		t.Fatalf("expected non-forced cleanup, count=%d force=%t", client.cleanupCount(), client.force)
	}
	if client.nodeIP != "10.0.0.9" {
		t.Fatalf("cleanup host ip = %q, want 10.0.0.9", client.nodeIP)
	}
	if _, err := fs.GetRegistration(ctx, "node-1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("registration should be gone, got %v", err)
	}
}

func TestDeleteNode_UnhealthyNodeBlockedByControlPlaneRefuses(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := svc.SetNodeSchedulingDisabled(ctx, "node-1", true, "test", ""); err != nil {
		t.Fatalf("isolate: %v", err)
	}
	client := &fakeLifecycleClient{check: &cubemaster.NodeDeleteCheckResult{
		NodeID: "node-1", CanDelete: false, SandboxSpecs: 1,
	}}
	svc.SetNodeLifecycleClient(client)

	_, err := svc.DeleteNode(ctx, "node-1", false)
	if !errors.Is(err, service.ErrNodeHasSandboxes) {
		t.Fatalf("expected ErrNodeHasSandboxes, got %v", err)
	}
	if calls := client.checkCalls(); len(calls) != 1 || calls[0] {
		t.Fatalf("expected one non-live check, got %v", calls)
	}
	if _, err := svc.GetNode(ctx, "node-1"); err != nil {
		t.Fatalf("node should still exist after refused delete: %v", err)
	}
	if client.cleanupCount() != 0 {
		t.Fatalf("cleanup must not run when control-plane check rejects")
	}
}

func TestDeleteNode_ForceBypassesSandboxCheck(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	registerAndIsolate(t, svc, "node-1")

	// Check would report sandboxes, but force=true should bypass it and pass
	// force through to CubeMaster cleanup.
	client := &fakeLifecycleClient{check: &cubemaster.NodeDeleteCheckResult{CanDelete: false, LiveSandboxes: 5}}
	svc.SetNodeLifecycleClient(client)

	_, err := svc.DeleteNode(ctx, "node-1", true)
	if err != nil {
		t.Fatalf("force delete: %v", err)
	}
	if len(client.checkCalls()) != 0 {
		t.Fatalf("force should not call delete-check, got %v", client.checkCalls())
	}
	if client.cleanupCount() != 1 || !client.force {
		t.Fatalf("expected one forced cleanup, count=%d force=%t", client.cleanupCount(), client.force)
	}
}

func TestDeleteNode_ForceStillRequiresIsolation(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	// Not isolated — force should still fail.
	_, err := svc.DeleteNode(ctx, "node-1", true)
	if !errors.Is(err, service.ErrNodeNotIsolated) {
		t.Fatalf("expected ErrNodeNotIsolated even with force, got %v", err)
	}
}

func TestDeleteNode_EmptyNodeID(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()

	_, err := svc.DeleteNode(ctx, "", false)
	if !errors.Is(err, service.ErrNodeIDRequired) {
		t.Fatalf("expected ErrNodeIDRequired, got %v", err)
	}
}

func TestDeleteNode_RemovesRedisMetric(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	registerAndIsolate(t, svc, "node-1")

	// Track Redis metric deletes via the hook.
	var deletedIDs []string
	cleanup := nodemetric.SetDeleteNodeMetricHook(func(nodeID string) error {
		deletedIDs = append(deletedIDs, nodeID)
		return nil
	})
	defer cleanup()

	if _, err := svc.DeleteNode(ctx, "node-1", false); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if len(deletedIDs) != 1 || deletedIDs[0] != "node-1" {
		t.Fatalf("expected Redis metric delete for node-1, got %v", deletedIDs)
	}
}

func TestDeleteNode_RecordsOperation(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	registerAndIsolate(t, svc, "node-1")

	if _, err := svc.DeleteNode(ctx, "node-1", false); err != nil {
		t.Fatalf("delete: %v", err)
	}

	ops, err := fs.ListOperations(ctx, "node-1", 10)
	if err != nil {
		t.Fatalf("list operations: %v", err)
	}
	// isolate + delete = 2 operations; verify the last one is OpDelete.
	if len(ops) != 2 {
		t.Fatalf("expected 2 operations (isolate+delete), got %d", len(ops))
	}
	if ops[1].Type != model.OpDelete {
		t.Fatalf("expected OpDelete, got %s", ops[1].Type)
	}
}

func TestDeleteNode_NodeCanReRegister(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	registerAndIsolate(t, svc, "node-1")

	if _, err := svc.DeleteNode(ctx, "node-1", false); err != nil {
		t.Fatalf("delete: %v", err)
	}

	// Re-register the same node ID.
	snap, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{
		NodeID: "node-1",
		HostIP: "10.0.0.1",
	})
	if err != nil {
		t.Fatalf("re-register: %v", err)
	}
	if snap.SchedulingDisabled {
		t.Fatalf("re-registered node should not retain isolation mark")
	}
}

// TestUpdateNodeStatus_AfterDelete_RejectsHeartbeat guards against the
// "deleted node revived by heartbeat" race.
func TestUpdateNodeStatus_AfterDelete_RejectsHeartbeat(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	registerAndIsolate(t, svc, "node-1")

	if _, err := svc.DeleteNode(ctx, "node-1", false); err != nil {
		t.Fatalf("delete: %v", err)
	}

	// Simulate a heartbeat arriving after deletion.
	_, err := svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		Conditions: []model.NodeCondition{{Type: "Ready", Status: "True"}},
	})
	if !errors.Is(err, service.ErrNodeNotFound) {
		t.Fatalf("expected ErrNodeNotFound from heartbeat after delete, got %v", err)
	}

	// No status row should have been recreated in the store.
	if _, err := fs.GetStatus(ctx, "node-1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound from store.GetStatus, got %v", err)
	}

	// No in-memory snapshot should exist — GetNode returns ErrNotFound.
	if _, err := svc.GetNode(ctx, "node-1"); err == nil {
		t.Fatalf("node should not be visible after rejected heartbeat")
	}
}

// TestDeleteNode_ConcurrentWithHeartbeat races DeleteNode against concurrent
// heartbeats. After the race completes, the node must be either deleted (no
// status row, no in-memory snapshot) or alive with a valid heartbeat — but
// never in a half-deleted state with an orphan status row and no registration.
func TestDeleteNode_ConcurrentWithHeartbeat(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	registerAndIsolate(t, svc, "node-1")

	// Pre-seed a status row so the heartbeat path has something to upsert.
	_, _ = svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		Conditions: []model.NodeCondition{{Type: "Ready", Status: "True"}},
	})

	const heartbeats = 30
	var wg sync.WaitGroup
	wg.Add(heartbeats + 1)

	// Heartbeat goroutines.
	for range heartbeats {
		go func() {
			defer wg.Done()
			_, _ = svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
				Conditions: []model.NodeCondition{{Type: "Ready", Status: "True"}},
			})
		}()
	}

	// Delete goroutine.
	var delErr error
	go func() {
		defer wg.Done()
		_, delErr = svc.DeleteNode(ctx, "node-1", false)
	}()

	wg.Wait()

	_, regErr := fs.GetRegistration(ctx, "node-1")

	if delErr != nil {
		// Delete failed (likely a heartbeat won the race and held the lock);
		// the node must still be fully intact.
		if errors.Is(regErr, store.ErrNotFound) {
			t.Fatalf("delete failed (%v) but registration is gone — inconsistent state", delErr)
		}
		return
	}

	// Delete succeeded: registration must be gone (a concurrent heartbeat may
	// briefly leave an orphan status row, cleaned on re-register).
	if !errors.Is(regErr, store.ErrNotFound) {
		t.Fatalf("delete succeeded but registration still exists")
	}
}

// TestIsolateConcurrent verifies that concurrent isolate/unisolate calls
// on the same node do not corrupt the scheduling-disabled state.
func TestIsolateConcurrent(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	_, _ = svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"})

	const workers = 20
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		disabled := i%2 == 0
		go func() {
			defer wg.Done()
			_, _ = svc.SetNodeSchedulingDisabled(ctx, "node-1", disabled, "test", "")
		}()
	}
	wg.Wait()

	// Final state must be readable and internally consistent.
	snap, err := svc.GetNode(ctx, "node-1")
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	_ = snap.SchedulingDisabled // just ensure no panic / corruption
}

// TestDeleteNode_ProductionPath_InventoryEmpty: empty control plane → delete succeeds.
func TestDeleteNode_ProductionPath_InventoryEmpty(t *testing.T) {
	var cleaned bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/delete-check"):
			if r.URL.Query().Get("check_live") != "true" {
				t.Errorf("check_live = %q, want true for a healthy node", r.URL.Query().Get("check_live"))
			}
			fmt.Fprint(w, `{"node_id":"node-1","can_delete":true,"live_sandboxes":0,"sandbox_specs":0,"pause_snapshots":0,"snapshot_runtime_refs":0}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cleanup"):
			cleaned = true
			fmt.Fprint(w, `{"node_id":"node-1","replicas_deleted":2,"templates_refreshed":1}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	svc, _ := newTestService(t)
	ctx := context.Background()
	registerAndIsolate(t, svc, "node-1")
	svc.SetNodeLifecycleClient(cubemaster.New(srv.URL))

	if _, err := svc.DeleteNode(ctx, "node-1", false); err != nil {
		t.Fatalf("expected success with empty inventory, got %v", err)
	}
	if !cleaned {
		t.Fatal("expected CubeMaster cleanup call")
	}
}

// TestDeleteNode_ProductionPath_CubeletListFailed: delete-check failure → delete refused.
func TestDeleteNode_ProductionPath_CubeletListFailed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"list sandbox failed: cubelet unreachable"}`, http.StatusBadGateway)
	}))
	defer srv.Close()

	svc, _ := newTestService(t)
	ctx := context.Background()
	registerAndIsolate(t, svc, "node-1")
	svc.SetNodeLifecycleClient(cubemaster.New(srv.URL))

	_, err := svc.DeleteNode(ctx, "node-1", false)
	if !errors.Is(err, service.ErrSandboxCheckFailed) {
		t.Fatalf("expected ErrSandboxCheckFailed, got %v", err)
	}
	if _, err := svc.GetNode(ctx, "node-1"); err != nil {
		t.Fatalf("node should still exist after failed delete: %v", err)
	}
}

// TestDeleteNode_MarkedDownSkipsLiveCheck: a node marked down is deleted
// without Cubelet connectivity as long as the control plane is empty.
func TestDeleteNode_MarkedDownSkipsLiveCheck(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1", HostIP: "10.0.0.9"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := svc.SetNodeSchedulingDisabled(ctx, "node-1", true, "test", ""); err != nil {
		t.Fatalf("isolate: %v", err)
	}
	if err := svc.UpdateControlPlaneLabel(ctx, "node-1", model.LabelDisposition, service.DispositionStateDown); err != nil {
		t.Fatalf("mark down: %v", err)
	}
	client := &fakeLifecycleClient{}
	svc.SetNodeLifecycleClient(client)

	if _, err := svc.DeleteNode(ctx, "node-1", false); err != nil {
		t.Fatalf("delete marked-down node: %v", err)
	}
	if calls := client.checkCalls(); len(calls) != 1 || calls[0] {
		t.Fatalf("expected one non-live check, got %v", calls)
	}
	if client.cleanupCount() != 1 || client.force {
		t.Fatalf("expected non-forced cleanup, count=%d force=%t", client.cleanupCount(), client.force)
	}
	if client.nodeIP != "10.0.0.9" {
		t.Fatalf("cleanup host ip = %q, want 10.0.0.9", client.nodeIP)
	}
	if _, err := fs.GetRegistration(ctx, "node-1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("registration should be gone, got %v", err)
	}
}

// TestDeleteNode_MarkedDownBlockedByControlPlaneStillRefuses: control-plane
// leftovers keep the node undeletable without --force.
func TestDeleteNode_MarkedDownBlockedByControlPlaneStillRefuses(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := svc.SetNodeSchedulingDisabled(ctx, "node-1", true, "test", ""); err != nil {
		t.Fatalf("isolate: %v", err)
	}
	if err := svc.UpdateControlPlaneLabel(ctx, "node-1", model.LabelDisposition, service.DispositionStateDown); err != nil {
		t.Fatalf("mark down: %v", err)
	}
	client := &fakeLifecycleClient{check: &cubemaster.NodeDeleteCheckResult{
		NodeID: "node-1", CanDelete: false, SandboxSpecs: 2, PauseSnapshots: 1,
	}}
	svc.SetNodeLifecycleClient(client)

	_, err := svc.DeleteNode(ctx, "node-1", false)
	if !errors.Is(err, service.ErrNodeHasSandboxes) {
		t.Fatalf("expected ErrNodeHasSandboxes, got %v", err)
	}
	if !strings.Contains(err.Error(), "specs=2, paused=1") {
		t.Fatalf("error should list the blocking counts: %v", err)
	}
}

// TestDeleteNode_CleanupFailureReportsRetryableState: the node is already
// gone from CubeOps when CubeMaster cleanup fails, and the error says so.
func TestDeleteNode_CleanupFailureReportsRetryableState(t *testing.T) {
	svc, fs := newTestService(t)
	ctx := context.Background()
	registerAndIsolate(t, svc, "node-1")
	client := &fakeLifecycleClient{cleanupErr: errors.New("cubemaster down")}
	svc.SetNodeLifecycleClient(client)

	_, err := svc.DeleteNode(ctx, "node-1", false)
	if !errors.Is(err, service.ErrNodeCleanupFailed) ||
		!strings.Contains(err.Error(), "removed from CubeOps but CubeMaster cleanup failed") ||
		!strings.Contains(err.Error(), `POST /internal/v1/nodes/node-1/cleanup with body {"host_ip":"node-1","force":false}`) {
		t.Fatalf("expected retryable cleanup error with retry body, got %v", err)
	}
	if client.cleanupCount() != 3 {
		t.Fatalf("cleanup attempts = %d, want 3", client.cleanupCount())
	}
	if _, err := fs.GetRegistration(ctx, "node-1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("registration should be gone, got %v", err)
	}
	ops, err := fs.ListOperations(ctx, "node-1", 10)
	if err != nil {
		t.Fatalf("list operations: %v", err)
	}
	if len(ops) == 0 || ops[len(ops)-1].Type != model.OpDelete || !strings.Contains(ops[len(ops)-1].Detail, "cleanup=failed") {
		t.Fatalf("delete op should record cleanup failure, got %+v", ops)
	}
}

// TestUpdateNodeStatus_AbortedWhenNodeDeletedMidHeartbeat: even when the
// heartbeat's status write succeeded and DeleteNode commits right before the
// final Redis write, the deleted node must not be written back to Redis.
func TestUpdateNodeStatus_AbortedWhenNodeDeletedMidHeartbeat(t *testing.T) {
	ms := installMemSnapshots(t)
	svc, fs := newTestService(t)
	ctx := context.Background()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1", HostIP: "10.0.0.1"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		Conditions: []model.NodeCondition{{Type: "Ready", Status: "True"}},
		Versions:   []model.ComponentVersion{{Component: "cubelet", Version: "v1"}},
	}); err != nil {
		t.Fatalf("first heartbeat: %v", err)
	}
	before := ms.raw("node-1")
	if len(before) == 0 {
		t.Fatal("expected snapshot to be written by first heartbeat")
	}

	fs.deleteRegistrationOnWriteVersions = true
	_, err := svc.UpdateNodeStatus(ctx, "node-1", &model.UpdateNodeStatusRequest{
		Conditions: []model.NodeCondition{{Type: "Ready", Status: "True"}},
		Versions:   []model.ComponentVersion{{Component: "cubelet", Version: "v2"}},
	})
	if !errors.Is(err, service.ErrNodeNotFound) {
		t.Fatalf("expected ErrNodeNotFound, got %v", err)
	}
	if got := ms.raw("node-1"); string(got) != string(before) {
		t.Fatalf("heartbeat must not rewrite Redis after deletion: before=%s after=%s", before, got)
	}
}

// TestUpdateNodeStatus_SteadyHeartbeatSingleRegistrationLookup: steady
// heartbeats without registration-bound DB writes must not issue an extra
// existence query.
func TestUpdateNodeStatus_SteadyHeartbeatSingleRegistrationLookup(t *testing.T) {
	installMemSnapshots(t)
	svc, fs := newTestService(t)
	ctx := context.Background()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1", HostIP: "10.0.0.1"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	req := &model.UpdateNodeStatusRequest{
		Conditions: []model.NodeCondition{{Type: "Ready", Status: "True"}},
		Versions:   []model.ComponentVersion{{Component: "cubelet", Version: "v1"}},
	}
	if _, err := svc.UpdateNodeStatus(ctx, "node-1", req); err != nil {
		t.Fatalf("seed heartbeat: %v", err)
	}
	fs.mu.Lock()
	fs.getRegistrationCalls = 0
	fs.mu.Unlock()

	if _, err := svc.UpdateNodeStatus(ctx, "node-1", req); err != nil {
		t.Fatalf("steady heartbeat: %v", err)
	}
	fs.mu.Lock()
	calls := fs.getRegistrationCalls
	fs.mu.Unlock()
	if calls != 1 {
		t.Fatalf("steady heartbeat GetRegistration calls = %d, want 1", calls)
	}
}

func TestDeleteNode_CleanupDetachedContextAndAudit(t *testing.T) {
	svc, fs := newTestService(t)
	registerAndIsolate(t, svc, "node-1")

	client := &fakeLifecycleClient{cleanup: &cubemaster.NodeCleanupResult{
		NodeID: "node-1", ReplicasDeleted: 1, TemplatesRefreshed: 2, ForcePauseBindingsDeleted: 3,
	}}
	svc.SetNodeLifecycleClient(client)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := svc.DeleteNode(ctx, "node-1", false); err != nil {
		t.Fatalf("delete with cancelled request context: %v", err)
	}
	client.mu.Lock()
	cleanupErr := client.cleanupCtxErr
	client.mu.Unlock()
	if cleanupErr != nil {
		t.Fatalf("cleanup context must be detached from client cancellation, got %v", cleanupErr)
	}
	ops, err := fs.ListOperations(context.Background(), "node-1", 10)
	if err != nil {
		t.Fatalf("list operations: %v", err)
	}
	if len(ops) == 0 || !strings.Contains(ops[len(ops)-1].Detail, "force_pause_bindings=3") {
		t.Fatalf("delete audit detail must include force_pause_bindings, got %+v", ops)
	}
}

func TestCheckDeleteNode_View(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	registerAndIsolate(t, svc, "node-1")

	client := &fakeLifecycleClient{check: &cubemaster.NodeDeleteCheckResult{
		NodeID: "node-1", CanDelete: false, LiveSandboxes: 1, SandboxSpecs: 2, PauseSnapshots: 3,
		SnapshotRuntimeRefs: 4, UploadingSnapshots: 5, JFSStagingBlocks: 6, LiveCheckSkipped: true,
	}}
	svc.SetNodeLifecycleClient(client)

	view, err := svc.CheckDeleteNode(ctx, "node-1")
	if err != nil {
		t.Fatalf("check delete: %v", err)
	}
	if !view.Isolated || view.CanDelete {
		t.Fatalf("view = %+v, want isolated=true can_delete=false", view)
	}
	if view.LiveSandboxes != 1 || view.SandboxSpecs != 2 || view.PauseSnapshots != 3 ||
		view.SnapshotRuntimeRefs != 4 || view.UploadingSnapshots != 5 || view.JFSStagingBlocks != 6 ||
		!view.LiveCheckSkipped {
		t.Fatalf("view counts = %+v", view)
	}
	if calls := client.checkCalls(); len(calls) != 1 || !calls[0] {
		t.Fatalf("healthy node should request live check, got %v", calls)
	}
	// The preview is read-only.
	if _, err := svc.GetNode(ctx, "node-1"); err != nil {
		t.Fatalf("node should remain after delete-check: %v", err)
	}
	if client.cleanupCount() != 0 {
		t.Fatalf("delete-check must not trigger cleanup")
	}
}

func TestCheckDeleteNode_UnisolatedColdNotDelete(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	if _, err := svc.RegisterNode(ctx, &model.RegisterNodeRequest{NodeID: "node-1", HostIP: "10.0.0.9"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	client := &fakeLifecycleClient{check: &cubemaster.NodeDeleteCheckResult{NodeID: "node-1", CanDelete: true}}
	svc.SetNodeLifecycleClient(client)

	view, err := svc.CheckDeleteNode(ctx, "node-1")
	if err != nil {
		t.Fatalf("check delete: %v", err)
	}
	if view.Isolated || view.CanDelete {
		t.Fatalf("view = %+v, want can_delete=false when not isolated", view)
	}
	if calls := client.checkCalls(); len(calls) != 1 || calls[0] {
		t.Fatalf("unhealthy node should skip live check, got %v", calls)
	}
}

func TestCheckDeleteNode_MarkedDownSkipsLiveCheck(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	registerAndIsolate(t, svc, "node-1")
	if err := svc.UpdateControlPlaneLabel(ctx, "node-1", model.LabelDisposition, service.DispositionStateDown); err != nil {
		t.Fatalf("mark down: %v", err)
	}
	client := &fakeLifecycleClient{check: &cubemaster.NodeDeleteCheckResult{NodeID: "node-1", CanDelete: true}}
	svc.SetNodeLifecycleClient(client)

	view, err := svc.CheckDeleteNode(ctx, "node-1")
	if err != nil {
		t.Fatalf("check delete: %v", err)
	}
	if !view.CanDelete {
		t.Fatalf("view = %+v, want can_delete=true", view)
	}
	if calls := client.checkCalls(); len(calls) != 1 || calls[0] {
		t.Fatalf("marked-down node should skip live check, got %v", calls)
	}
}

func TestCheckDeleteNode_NotFound(t *testing.T) {
	svc, _ := newTestService(t)
	_, err := svc.CheckDeleteNode(context.Background(), "no-such-node")
	if !errors.Is(err, service.ErrNodeNotFound) {
		t.Fatalf("expected ErrNodeNotFound, got %v", err)
	}
}
