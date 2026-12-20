// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/stretchr/testify/require"
	sandboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/store/sandbox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/rollback"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/semaphore"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	cubeboxpb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type rollbackTestStore struct {
	mu        sync.Mutex
	data      map[string][]byte
	saveErr   error
	removeErr error
	loadErr   error
}

func (s *rollbackTestStore) LoadAll() ([]rollback.Record, map[string]struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return nil, nil, s.loadErr
	}
	out := make([]rollback.Record, 0, len(s.data))
	for _, raw := range s.data {
		var r rollback.Record
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, nil, err
		}
		out = append(out, r)
	}
	return out, nil, nil
}

func (s *rollbackTestStore) Save(r rollback.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saveErr != nil {
		return s.saveErr
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	s.data[r.ID] = raw
	return nil
}

func (s *rollbackTestStore) Remove(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.removeErr != nil {
		return s.removeErr
	}
	delete(s.data, id)
	return nil
}

var rollbackTestStores sync.Map // dir -> *rollbackTestStore

func rollbackStoreForDir(dir string) *rollbackTestStore {
	if v, ok := rollbackTestStores.Load(dir); ok {
		return v.(*rollbackTestStore)
	}
	actual, _ := rollbackTestStores.LoadOrStore(dir, &rollbackTestStore{data: map[string][]byte{}})
	return actual.(*rollbackTestStore)
}

func testRollbackCoordinator(t *testing.T, s *service, dir string) *rollback.Coordinator {
	t.Helper()
	c, err := rollback.New(rollbackStoreForDir(dir), rollback.Options{Context: t.Context(), Timeout: s.config.destroyDeadline, Execute: s.executeResumeRollback})
	require.NoError(t, err)
	s.rollbacks = c
	return c
}

func requireRollbackPendingList(t *testing.T, err error) string {
	t.Helper()
	require.Equal(t, codes.Unavailable, status.Code(err))
	// Rebuild from the wire representation: the business code must survive RPC.
	st := status.FromProto(status.Convert(err).Proto())
	require.Len(t, st.Details(), 1)
	r, ok := st.Details()[0].(*errorcode.Ret)
	require.True(t, ok)
	require.Equal(t, errorcode.ErrorCode_ResumeRollbackPending, r.GetRetCode())
	return r.GetRetMsg()
}

func TestQuarantinedResumeBlocksListAndDeleteWithoutRow(t *testing.T) {
	s, manager, flow := newDestroyLifecycleServiceForTest(nil)
	manager.getErr = utils.ErrorKeyNotFound
	db, err := utils.NewCubeStore(filepath.Join(t.TempDir(), "meta.db"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	id := "sandbox-corrupt"
	require.NoError(t, db.Set(rollback.IntentBucket, id, []byte("{")))
	s.rollbacks, err = rollback.New(rollback.NewBoltStore(db), rollback.Options{Execute: s.executeResumeRollback})
	require.NoError(t, err)

	_, err = s.List(t.Context(), &cubeboxpb.ListCubeSandboxRequest{Id: &id})
	message := requireRollbackPendingList(t, err)
	require.Contains(t, message, "restart Cubelet after repair")
	require.Equal(t, message, status.Convert(err).Message())
	rsp, err := s.Destroy(t.Context(), &cubeboxpb.DestroyCubeSandboxRequest{SandboxID: id, RequestID: "delete"})
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_ResumeRollbackPending, rsp.GetRet().GetRetCode())
	require.Contains(t, message, "operator recovery required")
	require.Equal(t, message, rsp.GetRet().GetRetMsg())
	require.Zero(t, flow.destroyCalls)
	require.Zero(t, flow.cleanupCalls)
}

func TestListReportsCleanupEvenWithoutSandboxRow(t *testing.T) {
	s, manager, flow := newDestroyLifecycleServiceForTest(nil)
	flow.destroyErr = errors.New("cleanup still pending")
	dir := t.TempDir()
	c := testRollbackCoordinator(t, s, dir)
	task, err := c.Prepare("sandbox-cleaning", namespaces.Default, "request", nil)
	require.NoError(t, err)
	require.NoError(t, task.BeginAllocation())
	manager.getErr = utils.ErrorKeyNotFound
	c = testRollbackCoordinator(t, s, dir)
	id := "sandbox-cleaning"
	rsp, err := s.List(t.Context(), &cubeboxpb.ListCubeSandboxRequest{Id: &id})
	requireRollbackPendingList(t, err)
	require.Empty(t, rsp.GetItems())
	require.True(t, c.Pending(id))
	// Genuine absence must still be an empty successful lookup.
	id = "unrelated"
	rsp, err = s.List(t.Context(), &cubeboxpb.ListCubeSandboxRequest{Id: &id})
	require.NoError(t, err)
	require.Empty(t, rsp.GetItems())
}

func TestRecoverSkipsResumeRollbackPending(t *testing.T) {
	cb := restartBox(t, "sandbox-pending", restartpolicy.OnFailure, restartpolicy.StateRunning,
		cubeboxstore.Status{StartedAt: time.Now().Add(-time.Hour).UnixNano()})
	store := newMemBoxSet(cb)
	s, _, _ := newDestroyLifecycleServiceForTest(nil)
	dir := t.TempDir()
	c := testRollbackCoordinator(t, s, dir)
	task, err := c.Prepare(cb.ID, namespaces.Default, "failed-resume", nil)
	require.NoError(t, err)
	require.NoError(t, task.BeginAllocation())
	c = testRollbackCoordinator(t, s, dir)
	m := newRestartMgr(store)
	m.bind(s)
	t.Cleanup(func() { m.Stop(cb.ID) })
	m.Recover()
	m.mu.Lock()
	_, armed := m.runs[cb.ID]
	m.mu.Unlock()
	require.False(t, armed, "recovery must not restart a sandbox owned by rollback cleanup")
	require.Empty(t, store.snapshots(), "recovery must not rewrite pending rollback metadata")
	require.True(t, c.Pending(cb.ID))
}

func TestResumeRetryWaitsForFailedAttemptCleanup(t *testing.T) {
	id := "sandbox-resume"
	flow := &resumeRollbackTestFlow{createErr: errors.New("guest handshake timed out"), started: make(chan *workflow.DestroyContext, 4)}
	s, _, _ := newDestroyLifecycleServiceForTest(nil)
	s.config.destroyDeadline = 50 * time.Millisecond
	c := testRollbackCoordinator(t, s, t.TempDir())
	s.engine.AddCleaupFlow(flow)
	for _, name := range []string{"create", "destroy"} {
		s.engine.AddFlow(name, &workflow.Workflow{Name: name, Limiter: semaphore.NewLimiter(1), Steps: []*workflow.Step{{Name: flow.ID(), Actions: []workflow.Flow{flow}}}})
	}
	req := resumeReplaceRequest(id)
	req.Annotations[constants.MasterAnnotationPauseSnapshotID] = "snap-original"
	task, err := c.Prepare(id, namespaces.Default, "first-resume", nil)
	require.NoError(t, err)
	ctx := namespaces.WithNamespace(t.Context(), namespaces.Default)
	ctx = CubeLog.WithRequestTrace(ctx, &CubeLog.RequestTrace{RequestID: "first-resume"})
	create := &workflow.CreateContext{ReqInfo: req, Failover: true, RollbackTask: task}
	unlock := s.sandboxLifecycleLocks.Lock(id)
	err = s.engine.Create(ctx, create)
	err = s.finishResumeCreate(ctx, create, err)
	s.activateUnfinishedResume(ctx, task)
	require.ErrorIs(t, err, flow.createErr)
	require.True(t, c.Pending(id), "gate must be published before create unlocks")
	unlock()
	select {
	case opts := <-flow.started:
		require.Same(t, task, opts.Rollback)
		require.True(t, opts.IsRollBack)
		require.Empty(t, opts.DestroyInfo.GetAnnotations())
	case <-time.After(time.Second):
		t.Fatal("cleanup did not start")
	}
	rsp, err := s.Create(ctx, req)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_ResumeRollbackPending, rsp.GetRet().GetRetCode())
	list, err := s.List(ctx, &cubeboxpb.ListCubeSandboxRequest{Id: &id})
	requireRollbackPendingList(t, err)
	require.Empty(t, list.GetItems())
	require.Eventually(t, func() bool { return task.Snapshot().Failures == 1 }, time.Second, time.Millisecond)
	flow.allowDestroy.Store(true)
	require.Eventually(t, func() bool { return c.Join(t.Context(), id) == nil && !c.Pending(id) }, time.Second, time.Millisecond)
	require.Zero(t, flow.createFallbackCalls)
}

func TestResumeRollbackEvidenceRecoversWithoutBundleOrCubeBoxRow(t *testing.T) {
	identity := startSleeper(t)
	bundle := t.TempDir()
	withShimBundles(t, bundle)
	s, _, _ := newDestroyLifecycleServiceForTest(nil)
	dir := t.TempDir()
	c := testRollbackCoordinator(t, s, dir)
	task, err := c.Prepare("sandbox", namespaces.Default, "request", nil)
	require.NoError(t, err)
	require.NoError(t, task.BeginAllocation())
	_, err = task.Remember(rollback.Evidence{
		Identities: []rollback.Identity{{PID: identity.Pid, StartTime: identity.StartTime}},
		Unresolved: []rollback.Candidate{{PID: identity.Pid, Source: holderSourceBundle, Trusted: true}},
	})
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(bundle))
	// Recreate the coordinator from disk, with neither original metadata source.
	recovered := testRollbackCoordinator(t, s, dir)
	task = recovered.Task("sandbox")
	require.NotNil(t, task)
	previous := readRuntimeProcessIdentity
	t.Cleanup(func() { readRuntimeProcessIdentity = previous })
	readRuntimeProcessIdentity = func(int) (utils.ProcessIdentity, error) { return utils.ProcessIdentity{}, os.ErrPermission }
	ev, err := (&local{}).collectRollbackEvidence(t.Context(), nil, task)
	require.NoError(t, err)
	require.Empty(t, ev.unresolved, "a saved identity must take precedence over the duplicate bare PID")
	require.Empty(t, task.Snapshot().Evidence.Unresolved)
	readRuntimeProcessIdentity = previous
	ev, err = (&local{}).collectRollbackEvidence(t.Context(), nil, task)
	require.NoError(t, err)
	require.Empty(t, ev.unresolved)
	require.Len(t, ev.identities, 1)
	require.Equal(t, identity.Pid, ev.identities[0].Pid)
	require.Equal(t, identity.StartTime, ev.identities[0].StartTime)
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	require.Error(t, waitSandboxRuntimeGone(ctx, "sandbox", ev), "a live recovered VMM must block resource release")
}

func TestRecoveredRollbackWithoutCubeBoxRowKeepsUnknownEvidence(t *testing.T) {
	s, _, _ := newDestroyLifecycleServiceForTest(nil)
	dir := t.TempDir()
	c := testRollbackCoordinator(t, s, dir)
	task, err := c.Prepare("sandbox-missing-row", namespaces.Default, "request", nil)
	require.NoError(t, err)
	require.NoError(t, task.BeginAllocation())
	unknownAge := time.Time{}
	saved := rollback.Evidence{
		Unresolved:  []rollback.Candidate{{PID: 123456, Source: holderSourceBundle, Trusted: true}},
		SpawnIntent: &unknownAge,
	}
	_, err = task.Remember(saved)
	require.NoError(t, err)
	recovered := testRollbackCoordinator(t, s, dir)
	task = recovered.Task("sandbox-missing-row")
	require.NotNil(t, task)
	previous := readRuntimeProcessIdentity
	t.Cleanup(func() { readRuntimeProcessIdentity = previous })
	readRuntimeProcessIdentity = func(int) (utils.ProcessIdentity, error) {
		return utils.ProcessIdentity{}, os.ErrPermission
	}
	var ev sandboxRuntimeEvidence
	require.NotPanics(t, func() {
		ev, err = (&local{}).collectRollbackEvidence(t.Context(), nil, task)
	})
	require.NoError(t, err)
	require.NotEmpty(t, ev.unresolved)
	require.ErrorContains(t, waitSandboxRuntimeGone(t.Context(), "sandbox-missing-row", ev), "runtime state unresolved")
	require.Equal(t, saved, task.Snapshot().Evidence, "missing metadata must not discard unknown process/intent evidence")
	require.True(t, recovered.Pending("sandbox-missing-row"))
}

func TestRecoveredRollbackDoesNotAdoptReusedPID(t *testing.T) {
	current := startSleeper(t)
	old := rollback.Identity{PID: current.Pid, StartTime: current.StartTime + 1}
	for _, source := range []string{"bundle", "status"} {
		t.Run(source, func(t *testing.T) {
			bundle := t.TempDir()
			withShimBundles(t, bundle)
			var sb *cubeboxstore.CubeBox
			if source == "bundle" {
				writeBundlePidFile(t, bundle, shimPidFileName, current.Pid)
			} else {
				sb = newCubeboxWithStatusForTest("sandbox", cubeboxstore.Status{Pid: uint32(current.Pid)})
			}
			s, _, _ := newDestroyLifecycleServiceForTest(nil)
			dir := t.TempDir()
			c := testRollbackCoordinator(t, s, dir)
			task, err := c.Prepare("sandbox", namespaces.Default, "request", nil)
			require.NoError(t, err)
			require.NoError(t, task.BeginAllocation())
			_, err = task.Remember(rollback.Evidence{Identities: []rollback.Identity{old}})
			require.NoError(t, err)
			// A different start time models a recycled PID after restart, while
			// the bare bundle/status entry still points at that number.
			recovered := testRollbackCoordinator(t, s, dir)
			task = recovered.Task("sandbox")
			ev, err := (&local{}).collectRollbackEvidence(t.Context(), sb, task)
			require.NoError(t, err)
			require.Empty(t, ev.unresolved)
			require.Equal(t, []rollback.Identity{old}, task.Snapshot().Evidence.Identities,
				"must not persist the unrelated process as a new holder")
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			require.NoError(t, waitSandboxRuntimeGone(ctx, "sandbox", ev))
			require.Equal(t, utils.LivenessAlive, current.Status(), "cleanup must not affect the unrelated process")
		})
	}
}

func TestRecoveredRollbackPreservesUnknownSpawnIntentAge(t *testing.T) {
	s, _, _ := newDestroyLifecycleServiceForTest(nil)
	c := testRollbackCoordinator(t, s, t.TempDir())
	task, err := c.Prepare("sandbox", namespaces.Default, "request", nil)
	require.NoError(t, err)
	require.NoError(t, task.BeginAllocation())
	unknown := time.Time{}
	_, err = task.Remember(rollback.Evidence{SpawnIntent: &unknown})
	require.NoError(t, err)
	sb := newCubeboxWithStatusForTest("sandbox", cubeboxstore.Status{})
	sb.Endpoint = sandboxstore.Endpoint{ShimSpawned: true, ShimSpawnedAt: time.Now()}
	ev, err := localWithIntentTTL(time.Minute).collectRollbackEvidence(t.Context(), sb, task)
	require.NoError(t, err)
	require.NotNil(t, task.Snapshot().Evidence.SpawnIntent)
	require.True(t, task.Snapshot().Evidence.SpawnIntent.IsZero(), "metadata backfill must not replace saved unknown age")
	require.Error(t, waitSandboxRuntimeGone(t.Context(), sb.ID, ev))
}

// breakRollbackStore makes the next store write or removal fail.
func breakRollbackStore(t *testing.T, dir string) {
	t.Helper()
	st := rollbackStoreForDir(dir)
	st.mu.Lock()
	defer st.mu.Unlock()
	err := errors.New("injected rollback store failure")
	st.saveErr = err
	st.removeErr = err
}

func TestResumeRollbackEvidenceWriteFailureStopsTeardown(t *testing.T) {
	const id = "sandbox"
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing-row=%t", missing), func(t *testing.T) {
			sb := newCubeboxWithStatusForTest(id, cubeboxstore.Status{StartedAt: 1})
			s, manager, _ := newDestroyLifecycleServiceForTest(sb)
			if missing {
				manager.getErr = utils.ErrorKeyNotFound
			}
			dir := filepath.Join(t.TempDir(), "store")
			c := testRollbackCoordinator(t, s, dir)
			task, err := c.Prepare(id, namespaces.Default, "request", nil)
			require.NoError(t, err)
			require.NoError(t, task.BeginAllocation())
			breakRollbackStore(t, dir)
			opts := &workflow.DestroyContext{
				BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: id, IsRollBack: true},
				DestroyInfo:      &cubeboxpb.DestroyCubeSandboxRequest{SandboxID: id}, Rollback: task,
			}
			// cbriManager is absent: teardown must stop before DestroySandbox.
			require.ErrorContains(t, s.cubeboxMgr.Destroy(t.Context(), opts), "persist rollback runtime evidence")
			require.True(t, c.Pending(id))
		})
	}
}

func TestDeleteJoinsResumeRollbackAndContinuesTombstoneDelete(t *testing.T) {
	s, manager, flow := newDestroyLifecycleServiceForTest(nil)
	manager.getErr = utils.ErrorKeyNotFound
	dir := t.TempDir()
	c := testRollbackCoordinator(t, s, dir)
	task, err := c.Prepare("sandbox", namespaces.Default, "request", nil)
	require.NoError(t, err)
	require.NoError(t, task.BeginAllocation())
	// Recover a failed attempt into cleanup, rather than letting DELETE take
	// over the Preparing phase of a still-running Resume.
	c = testRollbackCoordinator(t, s, dir)
	rsp, err := s.Destroy(t.Context(), &cubeboxpb.DestroyCubeSandboxRequest{
		SandboxID: "sandbox", RequestID: "delete",
		Annotations: map[string]string{constants.AnnotationPauseDeleteTombstone: "true"},
	})
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode())
	require.False(t, c.Pending("sandbox"))
	require.Equal(t, 1, flow.destroyCalls)
}

func TestDeleteDoesNotTakeOverPreparingResume(t *testing.T) {
	for _, allocated := range []bool{false, true} {
		t.Run(fmt.Sprintf("allocation-started=%t", allocated), func(t *testing.T) {
			s, manager, flow := newDestroyLifecycleServiceForTest(nil)
			manager.getErr = utils.ErrorKeyNotFound
			c := testRollbackCoordinator(t, s, t.TempDir())
			task, err := c.Prepare("sandbox", namespaces.Default, "request", nil)
			require.NoError(t, err)
			if allocated {
				require.NoError(t, task.BeginAllocation())
			}
			rsp, err := s.Destroy(t.Context(), &cubeboxpb.DestroyCubeSandboxRequest{
				SandboxID: "sandbox", RequestID: "delete",
				Annotations: map[string]string{constants.AnnotationPauseDeleteTombstone: "true"},
			})
			require.NoError(t, err)
			require.Equal(t, errorcode.ErrorCode_ResumeRollbackPending, rsp.GetRet().GetRetCode())
			require.True(t, c.Current(task))
			require.True(t, task.Preparing())
			require.Zero(t, flow.destroyCalls)
			require.Zero(t, flow.cleanupCalls)
		})
	}
}

func TestDeleteDoesNotJoinRollbackWhenFilterDoesNotMatch(t *testing.T) {
	sb := newCubeboxWithStatusForTest("sandbox", cubeboxstore.Status{StartedAt: 1})
	sb.Labels = map[string]string{"owner": "alice"}
	s, _, flow := newDestroyLifecycleServiceForTest(sb)
	c := testRollbackCoordinator(t, s, t.TempDir())
	_, err := c.Prepare(sb.ID, namespaces.Default, "request", nil)
	require.NoError(t, err)
	rsp, err := s.Destroy(t.Context(), &cubeboxpb.DestroyCubeSandboxRequest{
		SandboxID: sb.ID, Filter: &cubeboxpb.CubeSandboxFilter{LabelSelector: map[string]string{"owner": "bob"}},
	})
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_PreConditionFailed, rsp.GetRet().GetRetCode())
	require.Zero(t, flow.destroyCalls)
	require.True(t, c.Pending(sb.ID))
}

func TestDeleteJoinReservesTimeForRPCResponse(t *testing.T) {
	s, _, flow := newDestroyLifecycleServiceForTest(nil)
	c := testRollbackCoordinator(t, s, t.TempDir())
	task, err := c.Prepare("sandbox", namespaces.Default, "request", nil)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), deleteLifecycleResponseReserve/2)
	defer cancel()
	require.ErrorIs(t, s.joinResumeRollback(ctx, "sandbox"), context.DeadlineExceeded)
	require.True(t, task.Preparing(), "insufficient response budget must not start a takeover")
	require.Zero(t, flow.destroyCalls)
}

func TestResumeRollbackSchedulingFailuresDoNotConsumeBudget(t *testing.T) {
	for _, busy := range []string{"lifecycle lock", "destroy limiter"} {
		t.Run(busy, func(t *testing.T) {
			s, _, flow := newDestroyLifecycleServiceForTest(nil)
			s.config.destroyDeadline = 30 * time.Millisecond
			dir := t.TempDir()
			c := testRollbackCoordinator(t, s, dir)
			task, err := c.Prepare("sandbox", namespaces.Default, "request", nil)
			require.NoError(t, err)
			require.NoError(t, task.BeginAllocation())
			if busy == "lifecycle lock" {
				unlock := s.sandboxLifecycleLocks.Lock("sandbox")
				defer unlock()
			} else {
				limiter := semaphore.NewLimiter(1)
				require.True(t, limiter.TryAcquire())
				defer limiter.Release()
				s.engine.AddFlow("destroy", &workflow.Workflow{Name: "destroy", Limiter: limiter})
			}
			c = testRollbackCoordinator(t, s, dir)
			task = c.Task(task.ID())
			for range 2 {
				require.Error(t, c.Join(t.Context(), "sandbox"))
			}
			require.Zero(t, task.Snapshot().Failures)
			require.True(t, task.Snapshot().NextRetry.IsZero())
			require.Zero(t, flow.destroyCalls)
		})
	}
}

func TestFinishedResumeIsNotReactivated(t *testing.T) {
	s, _, flow := newDestroyLifecycleServiceForTest(nil)
	c := testRollbackCoordinator(t, s, t.TempDir())
	task, err := c.Prepare("completed", namespaces.Default, "request", nil)
	require.NoError(t, err)
	require.NoError(t, c.Complete(task))
	s.activateUnfinishedResume(t.Context(), task)
	require.False(t, c.Pending("completed"))
	require.Zero(t, flow.destroyCalls)
}

func TestCleanupDeferredDoesNotHidePermanentErrors(t *testing.T) {
	pending := &shimIntentPendingError{sandboxID: "sandbox"}
	require.True(t, rollback.IsDeferred(pending))
	require.True(t, rollback.IsDeferred(statusErr(errorcode.ErrorCode_RemoveContainerFailed, pending)))
	require.False(t, rollback.IsDeferred(errors.Join(pending, errors.New("storage failed"))))
}

type resumeRollbackTestFlow struct {
	fakeCreateFlow
	createErr           error
	started             chan *workflow.DestroyContext
	allowDestroy        atomic.Bool
	createFallbackCalls int
}

func (f *resumeRollbackTestFlow) Create(_ context.Context, opts *workflow.CreateContext) error {
	if opts.ReqInfo == nil {
		f.createFallbackCalls++
		return nil
	}
	opts.SandboxID = resumeFromPauseSandboxID(opts.ReqInfo)
	return f.createErr
}

func (f *resumeRollbackTestFlow) Destroy(ctx context.Context, opts *workflow.DestroyContext) error {
	f.started <- opts
	if f.allowDestroy.Load() {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestMissingPausedRowRollbackStillWaitsForSavedIntentRuntime(t *testing.T) {
	identity := startSleeper(t)
	withShimBundles(t, t.TempDir())
	paused := resumableForCreateTest("sandbox-evidence-first", "1000m", "2Gi")
	s, manager, flow := newDestroyLifecycleServiceForTest(paused)
	s.config.destroyDeadline = 20 * time.Millisecond
	dir := t.TempDir()
	coordinator := testRollbackCoordinator(t, s, dir)
	task, err := s.prepareResumeRollback(t.Context(), paused.ID, "request", nil)
	require.NoError(t, err)
	// Model the workflow entry before recording a partially created runtime.
	require.NoError(t, task.BeginAllocation())
	_, err = task.Remember(rollback.Evidence{Identities: []rollback.Identity{{PID: identity.Pid, StartTime: identity.StartTime}}})
	require.NoError(t, err)
	manager.cb = nil
	manager.getErr = utils.ErrorKeyNotFound
	coordinator = testRollbackCoordinator(t, s, dir)
	require.Error(t, coordinator.Join(t.Context(), paused.ID))
	require.Zero(t, flow.destroyCalls, "a missing metadata row must not let storage cleanup run while the saved intent's VM is alive")
	require.True(t, coordinator.Pending(paused.ID))
}

func TestPrepareRollbackDestroyIntentRetryBudget(t *testing.T) {
	for _, missingRow := range []bool{false, true} {
		for _, unknownAge := range []bool{false, true} {
			name := fmt.Sprintf("missing-row=%t/unknown-age=%t", missingRow, unknownAge)
			t.Run(name, func(t *testing.T) {
				withShimBundles(t, t.TempDir())
				paused := resumableForCreateTest("sandbox-intent-budget", "1000m", "2Gi")
				s, manager, flow := newDestroyLifecycleServiceForTest(paused)
				s.cubeboxMgr.SetShimIntentTTL(time.Hour)
				dir := t.TempDir()
				c := testRollbackCoordinator(t, s, dir)
				task, err := s.prepareResumeRollback(t.Context(), paused.ID, "request", nil)
				require.NoError(t, err)
				// A shim-spawn intent belongs to a create that entered allocation.
				require.NoError(t, task.BeginAllocation())
				intent := time.Now()
				if unknownAge {
					intent = time.Time{}
				}
				_, err = task.Remember(rollback.Evidence{SpawnIntent: &intent})
				require.NoError(t, err)
				if missingRow {
					manager.cb = nil
					manager.getErr = utils.ErrorKeyNotFound
				}
				c = testRollbackCoordinator(t, s, dir)
				task = c.Task(task.ID())
				for range 2 {
					err = c.Join(t.Context(), paused.ID)
					require.Error(t, err)
					if !unknownAge {
						var pending *shimIntentPendingError
						require.ErrorAs(t, err, &pending)
					}
				}
				if unknownAge {
					require.Equal(t, 2, task.Snapshot().Failures, "an undated intent is a real cleanup failure")
				} else {
					require.Zero(t, task.Snapshot().Failures, "waiting for intent TTL must not consume the retry budget")
				}
				require.True(t, task.Snapshot().NextRetry.IsZero())
				require.True(t, c.Pending(paused.ID))
				require.Zero(t, flow.destroyCalls, "unresolved intent must still block resource cleanup")
			})
		}
	}
}

func TestSynchronousRollbackRemovalFailureSurvivesRestart(t *testing.T) {
	s, _, flow := newDestroyLifecycleServiceForTest(nil)
	dir := t.TempDir()
	c := testRollbackCoordinator(t, s, dir)
	task, err := c.Prepare("sandbox", namespaces.Default, "request", nil)
	require.NoError(t, err)
	require.NoError(t, task.BeginAllocation())
	store := rollbackStoreForDir(dir)
	store.removeErr = errors.New("remove failed")
	create := &workflow.CreateContext{RollbackTask: task, RollbackCompleted: true}
	original := errors.New("resume failed")
	require.Same(t, original, s.finishResumeCreate(t.Context(), create, original))
	require.True(t, c.Pending(task.ID()))

	store.removeErr = nil
	recovered := testRollbackCoordinator(t, s, dir)
	require.True(t, recovered.Cleaning(task.ID()))
	require.NoError(t, recovered.Join(t.Context(), task.ID()))
	require.Zero(t, flow.destroyCalls)
	require.False(t, recovered.Pending(task.ID()))
}

func TestFinishResumeCreatePreservesOriginalErrorOnCommitFailure(t *testing.T) {
	for _, phase := range []string{"tombstone restore", "intent removal"} {
		for _, code := range []errorcode.ErrorCode{errorcode.ErrorCode_PreConditionFailed, errorcode.ErrorCode_ExecCommandInSandboxFailed} {
			t.Run(phase+"/"+code.String(), func(t *testing.T) {
				s, manager, _ := newDestroyLifecycleServiceForTest(nil)
				dir := filepath.Join(t.TempDir(), "store")
				c := testRollbackCoordinator(t, s, dir)
				task, err := c.Prepare("sandbox", namespaces.Default, "request", nil)
				require.NoError(t, err)
				require.NoError(t, task.BeginAllocation())
				create := &workflow.CreateContext{RollbackTask: task, RollbackCompleted: true}
				if phase == "tombstone restore" {
					create.PausedTombstone = resumableForCreateTest("sandbox", "1000m", "2Gi")
					manager.saveErr = errors.New("tombstone store unavailable")
				} else {
					breakRollbackStore(t, dir)
				}
				original := ret.Err(code, "original create failure")
				require.Same(t, original, s.finishResumeCreate(t.Context(), create, original))
				require.True(t, c.Current(task))
			})
		}
	}
}

func TestResumeVisibilityAndPendingDiagnostics(t *testing.T) {
	sb := newCubeboxWithStatusForTest("sandbox", cubeboxstore.Status{StartedAt: 1})
	s, _, flow := newDestroyLifecycleServiceForTest(sb)
	flow.destroyErr = errors.New("detach timed out at /private/host/volume: internal-storage-backend")
	c := testRollbackCoordinator(t, s, t.TempDir())
	task, err := c.Prepare(sb.ID, namespaces.Default, "request", nil)
	require.NoError(t, err)
	require.NoError(t, task.BeginAllocation())
	id := sb.ID
	for _, req := range []*cubeboxpb.ListCubeSandboxRequest{{}, {Id: &id}} {
		rsp, err := s.List(t.Context(), req)
		require.NoError(t, err)
		require.Len(t, rsp.Items, 1, "a normal resume remains visible")
	}
	rspRet := &errorcode.Ret{}
	s.setResumeRollbackPending(rspRet, id)
	require.Contains(t, rspRet.RetMsg, "a resume is in progress")
	require.NoError(t, c.Activate(id))
	require.Error(t, c.Join(t.Context(), id))
	for _, req := range []*cubeboxpb.ListCubeSandboxRequest{{}, {Id: &id}} {
		rsp, err := s.List(t.Context(), req)
		if req.GetId() == "" {
			require.NoError(t, err)
		} else {
			requireRollbackPendingList(t, err)
		}
		require.Empty(t, rsp.Items, "a failed runtime remains hidden during cleanup")
	}
	s.setResumeRollbackPending(rspRet, id)
	require.Contains(t, rspRet.RetMsg, "cleanup_failed")
	require.NotContains(t, rspRet.RetMsg, "detach timed out")
	require.NotContains(t, rspRet.RetMsg, "/private/host/volume")
	require.NotContains(t, rspRet.RetMsg, "internal-storage-backend")
	require.Contains(t, c.Task(id).Snapshot().LastError, "/private/host/volume")
	require.Equal(t, errorcode.ErrorCode_ResumeRollbackPending, rspRet.RetCode)
}

func TestCommitFailureDoesNotRunSynchronousDestroy(t *testing.T) {
	for _, sameNode := range []bool{false, true} {
		t.Run(fmt.Sprintf("same-node=%t", sameNode), func(t *testing.T) {
			sb := pausedTombstoneForTest()
			s, manager, _ := newDestroyLifecycleServiceForTest(sb)
			if !sameNode {
				manager.getErr = utils.ErrorKeyNotFound
			}
			dir := filepath.Join(t.TempDir(), "store")
			c := testRollbackCoordinator(t, s, dir)
			task, err := s.prepareResumeRollback(t.Context(), sb.ID, "request", nil)
			require.NoError(t, err)
			require.NoError(t, task.BeginAllocation())
			release := &resumeVolumeReceiptFlow{}
			s.engine.AddFlow("destroy", &workflow.Workflow{Name: "destroy", Limiter: semaphore.NewLimiter(1),
				Steps: []*workflow.Step{{Name: "release", Actions: []workflow.Flow{release}}}})
			create := &workflow.CreateContext{RollbackTask: task, PluginVolumeIDs: []string{"vol-a"}}
			breakRollbackStore(t, dir)
			unlock := s.sandboxLifecycleLocks.Lock(sb.ID)
			defer unlock()
			status, ok := ret.FromError(s.finishResumeCreate(t.Context(), create, nil))
			require.True(t, ok)
			require.Equal(t, errorcode.ErrorCode_CreateStorageFailed, status.Code())
			require.Equal(t, "failed to commit resume completion", status.Message())
			require.True(t, c.Current(task))
			require.Zero(t, release.calls)
			require.Nil(t, create.PluginVolumeRollback)
			require.False(t, create.RollbackCompleted)
		})
	}
}

func TestAllocatedPreconditionFailureRetainsUnfinishedRollback(t *testing.T) {
	for _, admitted := range []bool{false, true} {
		for _, completed := range []bool{false, true} {
			t.Run(fmt.Sprintf("admitted=%t/completed=%t", admitted, completed), func(t *testing.T) {
				s, _, _ := newDestroyLifecycleServiceForTest(nil)
				c := testRollbackCoordinator(t, s, t.TempDir())
				task, err := c.Prepare("sandbox", namespaces.Default, "request", nil)
				require.NoError(t, err)
				require.NoError(t, task.BeginAllocation())
				create := &workflow.CreateContext{RollbackTask: task, RollbackCompleted: completed}
				if admitted {
					create.ReserveResources = func(*cubeboxstore.ResourceWithOverHead) error { return nil }
				}
				rejected := ret.Err(errorcode.ErrorCode_PreConditionFailed, "late workflow rejection")
				require.Same(t, rejected, s.finishResumeCreate(t.Context(), create, rejected))
				require.Equal(t, !completed, c.Current(task), "partial allocations still need persisted cleanup regardless of admission")
			})
		}
	}
}

type prefixRollbackStore struct{ *fakeCubeboxAPI }

func (f prefixRollbackStore) Get(context.Context, string) (*cubeboxstore.CubeBox, error) {
	return f.cb, nil
}

func TestRecoveredRollbackRejectsPrefixBeforeCollectingEvidence(t *testing.T) {
	paused := pausedTombstoneForTest()
	s, manager, flow := newDestroyLifecycleServiceForTest(paused)
	dir := t.TempDir()
	testRollbackCoordinator(t, s, dir)
	task, err := s.prepareResumeRollback(t.Context(), paused.ID, "request", nil)
	require.NoError(t, err)
	require.NoError(t, task.BeginAllocation())
	manager.cb = newCubeboxWithStatusForTest(paused.ID+"-other", cubeboxstore.Status{StartedAt: 1})
	s.cubeboxMgr.cubeboxManger = prefixRollbackStore{manager}
	c := testRollbackCoordinator(t, s, dir)
	require.ErrorContains(t, c.Join(t.Context(), paused.ID), "different sandbox")
	require.True(t, c.Pending(paused.ID))
	require.Zero(t, flow.destroyCalls)
	require.Zero(t, manager.saveCalls)
}

func TestDebugCleanupCannotBypassResumeOwnership(t *testing.T) {
	sb := pausedTombstoneForTest()
	s, _, flow := newDestroyLifecycleServiceForTest(sb)
	c := testRollbackCoordinator(t, s, t.TempDir())
	_, err := c.Prepare(sb.ID, namespaces.Default, "request", nil)
	require.NoError(t, err)
	rsp, err := s.Destroy(t.Context(), &cubeboxpb.DestroyCubeSandboxRequest{
		SandboxID: sb.ID, Annotations: map[string]string{"cube.debug.cleanup": "true"},
	})
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_ResumeRollbackPending, rsp.GetRet().GetRetCode())
	require.Zero(t, flow.cleanupCalls)
	require.Nil(t, sb.UserMarkDeletedTime)
}
