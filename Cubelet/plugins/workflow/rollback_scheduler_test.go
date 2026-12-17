// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package workflow

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/rollback"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/semaphore"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	cubeboxpb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

type fallbackDestroy struct {
	recordingDestroyStep
	called chan string
}

func (f *fallbackDestroy) Destroy(_ context.Context, opts *DestroyContext) error {
	f.called <- opts.SandboxID
	return nil
}

func TestUnownedCreateRetainsGenericFailover(t *testing.T) {
	_, err := config.Init("", true)
	require.NoError(t, err)
	f := &fallbackDestroy{called: make(chan string, 1)}
	e := &Engine{}
	e.AddFlow(flow_destroy, &Workflow{Name: flow_destroy, Limiter: semaphore.NewLimiter(1), Steps: []*Step{{Name: "destroy", Actions: []Flow{f}}}})
	ctx := namespaces.WithNamespace(t.Context(), namespaces.Default)
	ctx = CubeLog.WithRequestTrace(ctx, &CubeLog.RequestTrace{RequestID: "declined"})
	e.failCreate(ctx, &CreateContext{
		BaseWorkflowInfo: BaseWorkflowInfo{SandboxID: "allocated-id"},
		ReqInfo:          &cubeboxpb.RunCubeSandboxRequest{}, Failover: true,
	})
	select {
	case id := <-f.called:
		require.Equal(t, "allocated-id", id)
	case <-time.After(time.Second):
		t.Fatal("unowned create disabled generic cleanup")
	}
}

func TestRollbackSchedulingPreservesVolumeCleanupOwnership(t *testing.T) {
	_, err := config.Init("", true)
	require.NoError(t, err)
	for _, owned := range []bool{false, true} {
		t.Run(map[bool]string{false: "unowned", true: "durable task"}[owned], func(t *testing.T) {
			receipts := make(chan *CreateContext, 1)
			e := newScopeEngine(flow_destroy)
			e.workflows[flow_destroy].AppendStep(&Step{Name: "detach", Actions: []Flow{
				volumeRollbackFlow{stubFlow: stubFlow{id: "detach"}, receipts: receipts},
			}})
			opts := &CreateContext{
				BaseWorkflowInfo: BaseWorkflowInfo{SandboxID: "failed-resume"},
				Failover:         true, PluginVolumeIDs: []string{"vol-a"},
			}
			if owned {
				opts.RollbackTask = &rollback.Task{}
			}
			e.failCreate(namespaces.WithNamespace(tracedCtx(), namespaces.Default), opts)
			select {
			case got := <-receipts:
				require.Same(t, opts, got)
				require.NotNil(t, opts.PluginVolumeRollback)
				require.True(t, opts.RollbackCompleted)
			default:
				t.Fatal("volume rollback receipt must be available before the failed Create response")
			}
		})
	}
}

type durableSynchronousDestroy struct {
	stubFlow
	receipts chan *DestroyContext
	failure  error
}

func (f durableSynchronousDestroy) Destroy(_ context.Context, opts *DestroyContext) error {
	f.receipts <- opts
	return f.failure
}

func TestDurableRollbackHonorsSynchronousCreateCleanup(t *testing.T) {
	_, err := config.Init("", true)
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		force   bool
		failure error
	}{
		{name: "pause resume"},
		{name: "bootstrap failure", force: true},
		{name: "pause cleanup failure", failure: errors.New("detach timed out")},
		{name: "bootstrap cleanup failure", force: true, failure: errors.New("detach timed out")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipts := make(chan *DestroyContext, 1)
			e := newScopeEngine(flow_destroy)
			e.workflows[flow_destroy].AppendStep(&Step{Name: "destroy", Actions: []Flow{
				durableSynchronousDestroy{stubFlow: stubFlow{id: "destroy"}, receipts: receipts, failure: tc.failure},
			}})
			req := &cubeboxpb.RunCubeSandboxRequest{}
			if !tc.force {
				req.Annotations = map[string]string{constants.MasterAnnotationPauseSnapshotID: "original-snapshot"}
			}
			task := &rollback.Task{}
			opts := &CreateContext{
				BaseWorkflowInfo: BaseWorkflowInfo{SandboxID: "failed-resume"},
				ReqInfo:          req, Failover: !tc.force, ForceSynchronousRollback: tc.force, RollbackTask: task,
			}
			e.failCreate(namespaces.WithNamespace(tracedCtx(), namespaces.Default), opts)
			select {
			case destroyed := <-receipts:
				require.Same(t, task, destroyed.Rollback)
				require.Equal(t, tc.failure == nil, opts.RollbackCompleted)
			default:
				t.Fatal("durable ownership skipped required synchronous rollback")
			}
		})
	}
}

func TestRollbackDestroyFailureDoesNotEnqueueGenericCleanup(t *testing.T) {
	_, err := config.Init("", true)
	require.NoError(t, err)
	for _, kind := range []string{"ordinary", "paused tombstone", "durable rollback"} {
		t.Run(kind, func(t *testing.T) {
			failure := errors.New("destroy failed")
			flow := &rollbackCleanupProbe{stubFlow: stubFlow{id: "probe"}, failure: failure}
			e := newScopeEngine(flow_destroy)
			e.workflows[flow_destroy].AppendStep(&Step{Name: "destroy", Actions: []Flow{flow}})
			e.AddCleaupFlow(flow)
			opts := &DestroyContext{BaseWorkflowInfo: BaseWorkflowInfo{SandboxID: "sandbox", IsRollBack: true}}
			switch kind {
			case "paused tombstone":
				opts.RestorePausedTombstone = &cubeboxstore.CubeBox{}
			case "durable rollback":
				opts.Rollback = &rollback.Task{}
			}
			require.ErrorIs(t, e.Destroy(tracedCtx(), opts), failure)
			require.Equal(t, kind == "ordinary", flow.cleanupEnqueued)
		})
	}
}

type rollbackCleanupProbe struct {
	stubFlow
	failure         error
	cleanupEnqueued bool
}

func (f *rollbackCleanupProbe) Destroy(context.Context, *DestroyContext) error { return f.failure }
func (f *rollbackCleanupProbe) Create(context.Context, *CreateContext) error {
	f.cleanupEnqueued = true
	return nil
}

func TestDurableTaskSkipsGenericCreateFailover(t *testing.T) {
	e := &Engine{cleanupFlow: &rollbackCleanupProbe{}}
	// No destroy workflow is registered: a durable owner must leave teardown
	// to the service rather than entering generic failover.
	e.failCreate(tracedCtx(), &CreateContext{Failover: true, RollbackTask: &rollback.Task{}})
}

func TestFailedSynchronousVolumeRollbackKeepsDurableCleanupOwner(t *testing.T) {
	_, err := config.Init("", true)
	require.NoError(t, err)
	failure := errors.New("cross-node resume cleanup failed")
	probe := &rollbackCleanupProbe{stubFlow: stubFlow{id: "cleanup"}, failure: failure}
	e := newScopeEngine(flow_destroy)
	e.workflows[flow_destroy].AppendStep(&Step{Name: "detach", Actions: []Flow{probe}})
	e.AddCleaupFlow(probe)
	for _, durable := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy GC fallback", true: "durable owner"}[durable], func(t *testing.T) {
			probe.cleanupEnqueued = false
			opts := &CreateContext{
				BaseWorkflowInfo: BaseWorkflowInfo{SandboxID: "cross-node-resume"},
				Failover:         true, PluginVolumeIDs: []string{"vol-a"},
			}
			if durable {
				opts.RollbackTask = &rollback.Task{}
			}
			require.Nil(t, opts.PausedTombstone, "cross-node restore has no original local row")
			e.failCreate(namespaces.WithNamespace(tracedCtx(), namespaces.Default), opts)
			require.Equal(t, !durable, probe.cleanupEnqueued)
			require.False(t, opts.RollbackCompleted)
			require.Nil(t, opts.PluginVolumeRollback, "failed cleanup must not claim a volume release")
		})
	}
}

type allocationCheckingFlow struct {
	stubFlow
	calls int
}

func (f *allocationCheckingFlow) Create(_ context.Context, opts *CreateContext) error {
	f.calls++
	if !opts.RollbackTask.AllocationStarted() {
		return errors.New("allocation was not persisted before workflow entry")
	}
	return nil
}

func TestCreatePersistsAllocationBeforeAnyWorkflowStep(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(map[bool]string{false: "persisted", true: "store failure"}[broken], func(t *testing.T) {
			db, err := utils.NewCubeStore(filepath.Join(t.TempDir(), "meta.db"), nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			store := rollback.NewBoltStore(db)
			c, err := rollback.New(store, rollback.Options{Execute: func(context.Context, *rollback.Task) error { return nil }})
			require.NoError(t, err)
			task, err := c.Prepare("sandbox", "default", "request", nil)
			require.NoError(t, err)
			if broken {
				require.NoError(t, db.Close())
			}
			flow := &allocationCheckingFlow{stubFlow: stubFlow{id: "first allocation"}}
			e := newScopeEngine(flow_create)
			e.workflows[flow_create].AppendStep(&Step{Name: flow.id, Actions: []Flow{flow}})
			err = e.Create(tracedCtx(), &CreateContext{BaseWorkflowInfo: BaseWorkflowInfo{SandboxID: "sandbox"}, RollbackTask: task})
			if broken {
				require.Error(t, err)
				require.Zero(t, flow.calls)
				require.False(t, task.AllocationStarted())
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, flow.calls)
				var calls int
				recovered, err := rollback.New(store, rollback.Options{Execute: func(context.Context, *rollback.Task) error { calls++; return nil }})
				require.NoError(t, err)
				require.NoError(t, recovered.Join(t.Context(), "sandbox"))
				require.Equal(t, 1, calls)
			}
		})
	}
}

type admittedRollbackProbe struct {
	rollbackCleanupProbe
	calls int
}

func (f *admittedRollbackProbe) Destroy(context.Context, *DestroyContext) error {
	f.calls++
	return f.failure
}

func TestAdmittedDurableCreateAttemptsSynchronousRollback(t *testing.T) {
	_, err := config.Init("", true)
	require.NoError(t, err)
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "retry required"}[failed], func(t *testing.T) {
			probe := &admittedRollbackProbe{rollbackCleanupProbe: rollbackCleanupProbe{stubFlow: stubFlow{id: "destroy"}}}
			if failed {
				probe.failure = errors.New("transient destroy failure")
			}
			e := newScopeEngine(flow_destroy)
			e.workflows[flow_destroy].AppendStep(&Step{Name: "destroy", Actions: []Flow{probe}})
			e.AddCleaupFlow(probe)
			opts := &CreateContext{BaseWorkflowInfo: BaseWorkflowInfo{SandboxID: "sandbox"}, Failover: true, RollbackTask: &rollback.Task{}, ReserveResources: func(*cubeboxstore.ResourceWithOverHead) error { return nil }}
			e.failCreate(namespaces.WithNamespace(tracedCtx(), namespaces.Default), opts)
			require.Equal(t, 1, probe.calls, "reservation must outlive the synchronous cleanup attempt")
			require.Equal(t, !failed, opts.RollbackCompleted)
			require.False(t, probe.cleanupEnqueued, "failed durable cleanup must not start generic GC")
		})
	}
}
