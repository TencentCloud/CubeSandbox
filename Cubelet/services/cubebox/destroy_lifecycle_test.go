// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"testing"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc/metadata"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/semaphore"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/telemetry"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// fakeDestroyContainer overrides Task and inherits the unused containerd
// operations from its embedded interface.
type fakeDestroyContainer struct {
	containerd.Container

	task      containerd.Task
	taskErr   error
	taskCalls int
}

func (f *fakeDestroyContainer) Task(context.Context, cio.Attach) (containerd.Task, error) {
	f.taskCalls++
	return f.task, f.taskErr
}

type destroyRecordingFlow struct {
	destroyCalls       int
	cleanupCalls       int
	destroyErr         error
	destroyDeadline    time.Time
	hasDestroyDeadline bool
}

func (f *destroyRecordingFlow) ID() string { return "destroy-recording-flow" }

func (f *destroyRecordingFlow) Init(context.Context, *workflow.InitInfo) error { return nil }

func (f *destroyRecordingFlow) Create(context.Context, *workflow.CreateContext) error { return nil }

func (f *destroyRecordingFlow) Destroy(ctx context.Context, _ *workflow.DestroyContext) error {
	f.destroyCalls++
	f.destroyDeadline, f.hasDestroyDeadline = ctx.Deadline()
	return f.destroyErr
}

func (f *destroyRecordingFlow) CleanUp(context.Context, *workflow.CleanContext) error {
	f.cleanupCalls++
	return nil
}

func newDestroyLifecycleServiceForTest(sb *cubeboxstore.CubeBox) (*service, *fakeCubeboxAPI, *destroyRecordingFlow) {
	flow := &destroyRecordingFlow{}
	engine := &workflow.Engine{}
	engine.AddFlow("destroy", &workflow.Workflow{
		Name:    "destroy",
		Limiter: semaphore.NewLimiter(1),
		Steps: []*workflow.Step{{
			Name:    flow.ID(),
			Actions: []workflow.Flow{flow},
		}},
	})
	engine.AddFlow("cleanup", &workflow.Workflow{
		Name:    "cleanup",
		Limiter: semaphore.NewLimiter(1),
		Steps: []*workflow.Step{{
			Name:    flow.ID(),
			Actions: []workflow.Flow{flow},
		}},
	})
	engine.AddCleaupFlow(flow)

	manager := &fakeCubeboxAPI{cb: sb}
	return &service{
		engine: engine,
		cubeboxMgr: &local{
			config: &CubeConfig{
				DefaultRuntimeName: "io.containerd.cube.v2.task",
			},
			cubeboxManger: manager,
		},
		config: &ServicesConfig{
			destroyDeadline: 30 * time.Second,
		},
		sandboxLifecycleLocks: utils.NewResourceLocks(),
	}, manager, flow
}

func destroySandboxForTest(t *testing.T, s *service, sandboxID string) *cubebox.DestroyCubeSandboxResponse {
	return destroySandboxWithContextForTest(t, s, context.Background(), sandboxID)
}

func destroySandboxWithContextForTest(t *testing.T, s *service, ctx context.Context, sandboxID string) *cubebox.DestroyCubeSandboxResponse {
	t.Helper()
	rsp, err := s.Destroy(ctx, &cubebox.DestroyCubeSandboxRequest{
		SandboxID: sandboxID,
		RequestID: "delete-request",
	})
	require.NoError(t, err)
	return rsp
}

func TestDestroyReturnsRollbackPendingWhileLifecycleLockIsHeld(t *testing.T) {
	for _, missing := range []bool{false, true} {
		name := "stored sandbox"
		if missing {
			name = "missing sandbox row"
		}
		t.Run(name, func(t *testing.T) {
			const id = "rollback-held-lock"
			sb := newCubeboxWithStatusForTest(id, cubeboxstore.Status{})
			if missing {
				sb = nil
			}
			s, manager, flow := newDestroyLifecycleServiceForTest(sb)
			if missing {
				manager.getErr = utils.ErrorKeyNotFound
			}
			unlock := s.sandboxLifecycleLocks.Lock(id)
			defer unlock()
			c := testRollbackCoordinator(t, s, t.TempDir())
			task, err := c.Prepare(id, "default", "request", nil)
			require.NoError(t, err)
			require.NoError(t, task.BeginAllocation())
			// Keep the lock held for the entire public Destroy call, as the
			// background rollback does while waiting for the VMM to exit.
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			rsp := destroySandboxWithContextForTest(t, s, ctx, id)
			require.Equal(t, errorcode.ErrorCode_ResumeRollbackPending, rsp.GetRet().GetRetCode())
			require.Zero(t, flow.destroyCalls)
			require.Zero(t, flow.cleanupCalls)
			require.True(t, s.resumeRollbackPending(id))
		})
	}
}

func TestDestroyContinuesIncomingTrace(t *testing.T) {
	rec, flush := setupSnapshotTracer(t)
	sb := newCubeboxWithStatusForTest("traced-delete", cubeboxstore.Status{
		StartedAt: time.Now().Add(-time.Minute).UnixNano(),
	})
	sb.FirstContainer().Container = &fakeDestroyContainer{}
	s, _, _ := newDestroyLifecycleServiceForTest(sb)
	ctx := metadata.NewIncomingContext(context.Background(),
		metadata.Pairs("traceparent", rollbackTraceparent))

	rsp := destroySandboxWithContextForTest(t, s, ctx, sb.ID)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode())
	flush()

	spans := rec.named(telemetry.SpanDelete)
	require.Len(t, spans, 1)
	assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", spans[0].Parent().TraceID().String())
	assert.Equal(t, "00f067aa0ba902b7", spans[0].Parent().SpanID().String())
	assert.Contains(t, spans[0].Attributes(), attribute.String(telemetry.AttrSandboxID, sb.ID))
	code, ok := retCodeAttr(spans[0])
	require.True(t, ok)
	assert.Equal(t, int(rsp.GetRet().GetRetCode()), code)
}

func TestDestroyRunningSandboxDoesNotResume(t *testing.T) {
	sb := newCubeboxWithStatusForTest("running-delete", cubeboxstore.Status{
		StartedAt: time.Now().Add(-time.Minute).UnixNano(),
	})
	container := &fakeDestroyContainer{}
	sb.FirstContainer().Container = container
	s, manager, flow := newDestroyLifecycleServiceForTest(sb)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	requestDeadline, ok := ctx.Deadline()
	require.True(t, ok)

	rsp := destroySandboxWithContextForTest(t, s, ctx, sb.ID)

	assert.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode)
	assert.Zero(t, container.taskCalls, "a running sandbox must take the existing destroy path directly")
	assert.Equal(t, 1, flow.destroyCalls)
	require.True(t, flow.hasDestroyDeadline)
	assert.Equal(t, requestDeadline, flow.destroyDeadline,
		"running DELETE must keep its existing deadline")
	require.NotNil(t, sb.UserMarkDeletedTime)
	assert.Equal(t, "delete-request", sb.DeleteRequestID)
	assert.Equal(t, []string{sb.ID}, manager.syncIDs, "only the normal delete marker is persisted")
}

func TestDestroyPausedSandboxDoesNotResume(t *testing.T) {
	sb := newCubeboxWithStatusForTest("paused-delete", cubeboxstore.Status{
		PausedAt: time.Now().Add(-time.Minute).UnixNano(),
	})
	task := &fakeDestroyTask{}
	container := &fakeDestroyContainer{task: task}
	sb.FirstContainer().Container = container
	s, manager, flow := newDestroyLifecycleServiceForTest(sb)

	rsp := destroySandboxForTest(t, s, sb.ID)

	assert.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode)
	assert.Zero(t, task.resumeCalls, "CoW pause has no shim; Destroy must not resume before delete")
	assert.Zero(t, container.taskCalls)
	assert.Equal(t, 1, flow.destroyCalls)
	require.NotNil(t, sb.UserMarkDeletedTime)
	assert.Equal(t, "delete-request", sb.DeleteRequestID)
	assert.Equal(t, []string{sb.ID}, manager.syncIDs)
}

func TestDestroyPausedKeepTombstoneDoesNotResume(t *testing.T) {
	sb := newCubeboxWithStatusForTest("paused-keep-tombstone", cubeboxstore.Status{
		PausedAt: time.Now().Add(-time.Minute).UnixNano(),
	})
	task := &fakeDestroyTask{}
	container := &fakeDestroyContainer{task: task}
	sb.FirstContainer().Container = container
	s, manager, flow := newDestroyLifecycleServiceForTest(sb)

	rsp, err := s.Destroy(context.Background(), &cubebox.DestroyCubeSandboxRequest{
		SandboxID: sb.ID,
		RequestID: "pause-cleanup-request",
		Annotations: map[string]string{
			constants.AnnotationPauseKeepTombstone: "true",
		},
	})
	require.NoError(t, err)

	assert.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode)
	assert.Zero(t, task.resumeCalls)
	assert.Equal(t, 1, flow.destroyCalls)
	assert.Nil(t, sb.UserMarkDeletedTime, "keep_tombstone clears the temporary delete marker after wipe")
	assert.Equal(t, []string{sb.ID, sb.ID}, manager.syncIDs)
	assert.NotZero(t, sb.GetStatus().Get().PausedAt, "keep_tombstone must leave PAUSED metadata")
}

func TestDestroyRunningSandboxReturnsRetryableErrorWhenLifecycleLockIsBusy(t *testing.T) {
	sb := newCubeboxWithStatusForTest("locked-running-delete", cubeboxstore.Status{
		StartedAt: time.Now().Add(-time.Minute).UnixNano(),
	})
	s, _, flow := newDestroyLifecycleServiceForTest(sb)
	unlock := s.sandboxLifecycleLocks.Lock(sb.ID)
	defer unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rsp, err := s.Destroy(ctx, &cubebox.DestroyCubeSandboxRequest{
		SandboxID: sb.ID,
		RequestID: "locked-delete-request",
	})
	require.NoError(t, err)

	assert.Equal(t, errorcode.ErrorCode_TaskStateInvalid, rsp.Ret.RetCode)
	assert.Equal(t, "sandbox lifecycle operation is in progress; retry DELETE after 2 seconds", rsp.Ret.RetMsg)
	assert.Zero(t, flow.destroyCalls)
	assert.Nil(t, sb.UserMarkDeletedTime)
}

func TestDestroyReturnsRetryWhenResponseReserveIsExhausted(t *testing.T) {
	sb := newCubeboxWithStatusForTest("deadline-exhausted-delete", cubeboxstore.Status{
		PausedAt: time.Now().Add(-time.Minute).UnixNano(),
	})
	s, _, flow := newDestroyLifecycleServiceForTest(sb)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	rsp, err := s.Destroy(ctx, &cubebox.DestroyCubeSandboxRequest{
		SandboxID: sb.ID,
		RequestID: "deadline-exhausted-delete-request",
	})
	require.NoError(t, err)

	assert.Equal(t, errorcode.ErrorCode_TaskStateInvalid, rsp.Ret.RetCode)
	assert.Equal(t,
		"cannot start delete: insufficient time remains for the Cubelet RPC response; retry DELETE after 5 seconds",
		rsp.Ret.RetMsg)
	assert.Zero(t, flow.destroyCalls)
	assert.Nil(t, sb.UserMarkDeletedTime)
}

func TestDestroyDebugCleanupPreservesDeleteMarker(t *testing.T) {
	sb := newCubeboxWithStatusForTest("debug-cleanup", cubeboxstore.Status{
		StartedAt: time.Now().Add(-time.Minute).UnixNano(),
	})
	s, manager, flow := newDestroyLifecycleServiceForTest(sb)

	rsp, err := s.Destroy(context.Background(), &cubebox.DestroyCubeSandboxRequest{
		SandboxID: sb.ID,
		RequestID: "debug-cleanup-request",
		Annotations: map[string]string{
			"cube.debug.cleanup": "true",
		},
	})
	require.NoError(t, err)

	assert.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode)
	assert.Equal(t, 1, flow.cleanupCalls)
	assert.Zero(t, flow.destroyCalls)
	require.NotNil(t, sb.UserMarkDeletedTime)
	assert.Equal(t, "debug-cleanup-request", sb.DeleteRequestID)
	assert.Equal(t, []string{sb.ID}, manager.syncIDs)
}

func TestDestroyDetachesCubestorRuntimeSnapshotMemorySynchronously(t *testing.T) {
	origGet := getLocalSnapshotForFn
	origList := listCubeboxesForTest
	origDeactivate := deactivateSnapshotMemoryForFn
	t.Cleanup(func() {
		getLocalSnapshotForFn = origGet
		listCubeboxesForTest = origList
		deactivateSnapshotMemoryForFn = origDeactivate
	})

	snapID := "snap-destroy-sync-00000001"
	sb := newCubeboxWithStatusForTest("sb-destroy-sync", cubeboxstore.Status{
		StartedAt: time.Now().Add(-time.Minute).UnixNano(),
	})
	sb.BindRestoreBase(snapID)
	sb.AddAnnotations(map[string]string{
		constants.MasterAnnotationStorageBackend: "cubestor",
	})
	s, _, flow := newDestroyLifecycleServiceForTest(sb)

	listCubeboxesForTest = func() []*cubeboxstore.CubeBox { return nil }
	getLocalSnapshotForFn = func(_ context.Context, _, id string) (*storage.SnapshotCatalogEntry, error) {
		return &storage.SnapshotCatalogEntry{
			SnapshotID: id,
			Kind:       storage.CatalogKindRuntimeSnapshot,
			MemoryVol:  "tpl-" + id + "-memory",
			MemoryKind: storage.CowKindSnapshot,
		}, nil
	}
	var detached []string
	deactivateSnapshotMemoryForFn = func(_ context.Context, backend, name, kind string) error {
		detached = append(detached, backend+":"+name+":"+kind)
		return nil
	}

	rsp, err := s.Destroy(context.Background(), &cubebox.DestroyCubeSandboxRequest{
		SandboxID: sb.ID,
		RequestID: "destroy-sync-detach-req",
	})
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode)
	require.Equal(t, 1, flow.destroyCalls)
	require.Equal(t, []string{"cubestor:tpl-" + snapID + "-memory:snapshot"}, detached)
}
