// Copyright (c) 2027 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/capability"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	errorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

const (
	settlePrev    = "snap-prev000000000000000000000001"
	settleAttempt = "snap-attempt00000000000000000001"
)

// interruptedPause is a sandbox as a restarted Cubelet finds it when its Pause
// was cut off: the attempt in the store, the stamp naming the attempt, and the
// state the recovery left.
type interruptedPause struct {
	s    *service
	api  *fakeCubeboxAPI
	sb   *cubeboxstore.CubeBox
	flow *destroyRecordingFlow
	shim *fakeShimExt
	home string

	status     containerd.ProcessStatus
	taskGone   bool
	statusErr  error
	cleanupErr error

	packageCleaned bool
	refreshed      int
	statusAsked    int
}

func newInterruptedPause(t *testing.T, committed, keepVM bool) *interruptedPause {
	t.Helper()
	installCleanupTemplateTestHooks(t)
	origLayout, origStatus, origRefresh := pauseSnapshotLayout, pauseTaskStatus, pauseRefreshStatus
	t.Cleanup(func() {
		pauseSnapshotLayout, pauseTaskStatus, pauseRefreshStatus = origLayout, origStatus, origRefresh
		storage.DeleteSnapshotCatalogFor(cow.BackendXFS, settleAttempt)
	})

	status := cubeboxstore.Status{PausingAt: time.Now().UnixNano()}
	if committed {
		status = cubeboxstore.Status{PausedAt: time.Now().UnixNano()}
	}
	sb := newCubeboxWithStatusForTest("sb-interrupted-pause", status)
	sb.InstanceType = "cubebox"
	stampPauseSnapshotID(sb, settleAttempt)
	sb.BeginPauseAttempt(settleAttempt, settlePrev, cow.BackendXFS)
	if committed {
		sb.CommitPauseAttempt()
		markPauseDestroyPending(sb, "pause-request")
	}
	s, api, flow := newDestroyLifecycleServiceForTest(sb)
	p := &interruptedPause{s: s, api: api, sb: sb, flow: flow, status: containerd.Paused,
		home: filepath.Join(t.TempDir(), settleAttempt)}
	require.NoError(t, os.MkdirAll(filepath.Join(p.home+".tmp", "metadata"), 0o755))

	if keepVM {
		root := installShimArtifactForTest(t, "v1.0.0", map[string]uint32{capability.CapUpdatePauseToSnapshotKeepVM: 1})
		pinShimArtifactForTest(sb, root, "v1.0.0")
		p.shim = newFakeShimExt()
		p.shim.pauseResumed = true
		serveFakeShimExt(t, sb.ID, p.shim)
	}
	pauseSnapshotLayout = func(string, string, string, string, string) (snapshotWorkLayout, error) {
		return snapshotWorkLayout{Home: p.home, TmpHome: p.home + ".tmp"}, nil
	}
	pauseTaskStatus = func(*service, context.Context, *cubeboxstore.CubeBox) (containerd.ProcessStatus, bool, error) {
		p.statusAsked++
		return p.status, !p.taskGone, p.statusErr
	}
	pauseRefreshStatus = func(_ *service, _ context.Context, sb *cubeboxstore.CubeBox) error {
		p.refreshed++
		return sb.GetStatus().Update(func(st cubeboxstore.Status) (cubeboxstore.Status, error) {
			st.StartedAt = time.Now().UnixNano()
			return st, nil
		})
	}
	getLocalSnapshotForFn = storage.GetLocalSnapshotFor
	listCubeboxesForTest = func() []*cubeboxstore.CubeBox { return nil }
	cleanupIsCowBackend = func() bool { return true }
	cleanupTemplateLocalDataFn = func(_ context.Context, id, _ string) error {
		if id != settleAttempt {
			return nil
		}
		p.packageCleaned = true
		if p.cleanupErr != nil {
			return p.cleanupErr
		}
		return os.RemoveAll(p.home)
	}
	return p
}

func (p *interruptedPause) settle() bool {
	ctx := CubeLog.WithRequestTrace(context.Background(), &CubeLog.RequestTrace{RequestID: "settle"})
	return p.s.settlePauseAttempt(ctx, p.sb)
}

func (p *interruptedPause) shimCalls() []string {
	if p.shim == nil {
		return nil
	}
	calls, _, _ := p.shim.snapshot()
	return calls
}

// requireUntouched: the attempt is still open and nothing was changed.
func (p *interruptedPause) requireUntouched(t *testing.T) {
	t.Helper()
	require.NotNil(t, p.sb.PauseAttemptCopy())
	require.Equal(t, settleAttempt, stampedPauseSnapshotID(p.sb))
	require.DirExists(t, p.home+".tmp")
	require.False(t, p.packageCleaned)
	require.Empty(t, p.api.syncIDs)
	require.Zero(t, p.flow.destroyCalls)
	require.NotZero(t, p.sb.GetStatus().Get().PausingAt)
}

// requireUndone: the sandbox runs on as before the pause and nothing of the attempt is left.
func (p *interruptedPause) requireUndone(t *testing.T) {
	t.Helper()
	require.Nil(t, p.sb.PauseAttemptCopy())
	require.Equal(t, settlePrev, stampedPauseSnapshotID(p.sb))
	require.NoDirExists(t, p.home+".tmp")
	require.True(t, p.packageCleaned)
	require.Equal(t, 1, p.refreshed)
	require.Equal(t, []string{p.sb.ID}, p.api.syncIDs)
	require.Nil(t, p.api.syncSnapshots[0].pauseAttempt)
	require.Zero(t, p.flow.destroyCalls)
	st := p.sb.GetStatus().Get()
	require.Equal(t, cubebox.ContainerState_CONTAINER_RUNNING, st.State())
	require.NotEqual(t, pauseFailedReason, st.Reason)
}

// requireFailed: the sandbox is marked PauseFailed, as a Pause that cannot be undone leaves it.
func (p *interruptedPause) requireFailed(t *testing.T) {
	t.Helper()
	require.Nil(t, p.sb.PauseAttemptCopy())
	require.Equal(t, settleAttempt, stampedPauseSnapshotID(p.sb), "the stamp stays for Destroy GC")
	require.Equal(t, []string{p.sb.ID}, p.api.syncIDs)
	require.Zero(t, p.refreshed)
	require.Zero(t, p.flow.destroyCalls)
	st := p.sb.GetStatus().Get()
	require.True(t, st.Unknown)
	require.Equal(t, pauseFailedReason, st.Reason)
	require.Zero(t, st.PausingAt)
	require.Zero(t, st.PausedAt)
}

func TestSettlePauseAttemptNotCommitted(t *testing.T) {
	for _, tc := range []struct {
		name      string
		keepVM    bool
		status    containerd.ProcessStatus
		taskGone  bool
		statusErr error
		shimErr   error
		want      string // undone, failed or later
		wantShim  bool   // the shim was told to resume
	}{
		{name: "keep_vm shim holds the guest paused", keepVM: true, status: containerd.Paused, want: "undone", wantShim: true},
		{name: "keep_vm shim already resumed the guest", keepVM: true, status: containerd.Running, want: "undone", wantShim: true},
		{name: "keep_vm shim cannot resume yet", keepVM: true, status: containerd.Paused, shimErr: errors.New("injected busy shim"), want: "later", wantShim: true},
		{name: "shim does not answer", keepVM: true, statusErr: errors.New("injected ttrpc timeout"), want: "later"},
		{name: "shim is still pausing", keepVM: true, status: containerd.Pausing, want: "later"},
		{name: "task is gone", keepVM: true, taskGone: true, want: "failed"},
		{name: "task has stopped", keepVM: true, status: containerd.Stopped, want: "failed"},
		{name: "shim without keep_vm has dropped the guest", status: containerd.Paused, want: "failed"},
		{name: "shim without keep_vm is still inside PauseToSnapshot", statusErr: errors.New("injected ttrpc timeout"), want: "later"},
		{name: "shim without keep_vm never froze the guest", status: containerd.Running, want: "undone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newInterruptedPause(t, false, tc.keepVM)
			p.status, p.taskGone, p.statusErr = tc.status, tc.taskGone, tc.statusErr
			if p.shim != nil {
				p.shim.pauseErr = tc.shimErr
			}

			settled := p.settle()
			require.Equal(t, tc.want != "later", settled)
			switch tc.want {
			case "undone":
				p.requireUndone(t)
				require.Empty(t, abortedPauseSnapshotID(p.sb))
			case "failed":
				p.requireFailed(t)
				require.NoDirExists(t, p.home+".tmp")
				require.True(t, p.packageCleaned)
			default:
				p.requireUntouched(t)
			}
			if tc.wantShim {
				require.Equal(t, []string{"PauseSnapshotResume"}, p.shimCalls())
			} else {
				require.Empty(t, p.shimCalls())
			}

			// Settling again changes nothing once the attempt is closed.
			if settled {
				syncs := len(p.api.syncIDs)
				require.True(t, p.settle())
				require.Len(t, p.api.syncIDs, syncs)
			}
		})
	}
}

func TestSettlePauseAttemptKeepsAbortedIDWhenCleanupFails(t *testing.T) {
	p := newInterruptedPause(t, false, true)
	p.cleanupErr = errors.New("injected cleanup failure")

	require.True(t, p.settle())
	require.Nil(t, p.sb.PauseAttemptCopy())
	require.Equal(t, settlePrev, stampedPauseSnapshotID(p.sb))
	require.Equal(t, settleAttempt, abortedPauseSnapshotID(p.sb), "kept for Destroy GC")
	require.Equal(t, cubebox.ContainerState_CONTAINER_RUNNING, p.sb.GetStatus().Get().State())
}

// A package that was already published is the only copy left once the VM is
// gone. It is not removed.
func TestSettlePauseAttemptKeepsPublishedPackageWhenVMIsGone(t *testing.T) {
	p := newInterruptedPause(t, false, true)
	p.taskGone = true
	require.NoError(t, os.RemoveAll(p.home+".tmp"))
	require.NoError(t, storage.WriteSnapshotCatalogFor(cow.BackendXFS, &storage.SnapshotCatalogEntry{
		SnapshotID: settleAttempt, SnapshotPath: p.home,
	}))

	require.True(t, p.settle())
	p.requireFailed(t)
	require.False(t, p.packageCleaned)
	require.DirExists(t, p.home)
}

func TestSettlePauseAttemptCommitted(t *testing.T) {
	for _, tc := range []struct {
		name       string
		destroyErr error
	}{
		{name: "the live VM is removed"},
		{name: "the removal fails", destroyErr: errors.New("injected destroy failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newInterruptedPause(t, true, true)
			p.flow.destroyErr = tc.destroyErr
			pausedAt := p.sb.GetStatus().Get().PausedAt

			require.True(t, p.settle())
			require.Nil(t, p.sb.PauseAttemptCopy())
			require.Equal(t, 1, p.flow.destroyCalls)
			require.Empty(t, p.shimCalls(), "a committed pause is never undone")
			require.Equal(t, settleAttempt, stampedPauseSnapshotID(p.sb))
			require.False(t, p.packageCleaned)
			require.Zero(t, p.refreshed)
			last := p.api.syncSnapshots[len(p.api.syncSnapshots)-1]
			require.Nil(t, last.pauseAttempt)

			st := p.sb.GetStatus().Get()
			if tc.destroyErr != nil {
				require.Equal(t, pauseFailedReason, st.Reason)
				return
			}
			require.Equal(t, pausedAt, st.PausedAt)
			require.Equal(t, cubebox.ContainerState_CONTAINER_PAUSED, st.State())
			require.Nil(t, p.sb.UserMarkDeletedTime)
			require.False(t, last.userMarkedDeleted)
		})
	}
}

// A sandbox that settle puts back to running gets its probes, as a live
// sandbox does after a Cubelet restart.
func TestSettlePauseAttemptStartsProbesAfterUndo(t *testing.T) {
	for _, undone := range []bool{true, false} {
		p := newInterruptedPause(t, false, true)
		p.taskGone = !undone
		require.NoError(t, p.sb.SetOriginalRequest(&cubebox.RunCubeSandboxRequest{
			RestartPolicy:  restartpolicy.OnFailure,
			RestartBackoff: &cubebox.RestartBackoffConfig{InitialIntervalSecond: 1, Multiplier: 1},
		}))
		p.s.restarts = newRestartMgr(p.api)
		t.Cleanup(func() { p.s.restarts.Stop(p.sb.ID) })

		require.True(t, p.settle())
		p.s.restarts.mu.Lock()
		armed := p.s.restarts.runs[p.sb.ID] != nil
		p.s.restarts.mu.Unlock()
		require.Equal(t, undone, armed)
	}
}

func TestSettlePauseAttemptWithoutAttempt(t *testing.T) {
	p := newInterruptedPause(t, false, true)
	p.sb.ClearPauseAttempt()

	require.True(t, p.settle())
	require.Empty(t, p.api.syncIDs)
	require.Empty(t, p.shimCalls())
	require.DirExists(t, p.home+".tmp")
}

// The background pass leaves a sandbox alone while its lifecycle lock is
// held: that Pause is still running.
func TestSettleInterruptedPauseSkipsRunningPause(t *testing.T) {
	p := newInterruptedPause(t, false, true)
	ctx := CubeLog.WithRequestTrace(context.Background(), &CubeLog.RequestTrace{RequestID: "settle"})

	unlock := p.s.sandboxLifecycleLocks.Lock(p.sb.ID)
	require.True(t, p.s.settleInterruptedPause(ctx, p.sb), "the attempt is still open")
	p.requireUntouched(t)
	require.Empty(t, p.shimCalls())
	unlock()

	require.False(t, p.s.settleInterruptedPause(ctx, p.sb))
	p.requireUndone(t)

	require.False(t, p.s.settleInterruptedPause(ctx, p.sb), "nothing is open any more")
}

// A Pause that arrives while an interrupted one cannot be settled yet is
// turned away as retryable, before it touches the sandbox.
func TestPauseWaitsForInterruptedPause(t *testing.T) {
	p := newInterruptedPause(t, false, true)
	p.statusErr = errors.New("injected ttrpc timeout")

	rsp, err := p.s.Update(context.Background(), &cubebox.UpdateCubeSandboxRequest{
		SandboxID: p.sb.ID, RequestID: "pause-again",
		Annotations: map[string]string{
			constants.MasterAnnotationsUpdateAction:   constants.UpdateActionPause,
			constants.MasterAnnotationPauseSnapshotID: "snap-second0000000000000000000001",
			constants.MasterAnnotationStorageBackend:  cow.BackendXFS,
		},
	})
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_TaskStateInvalid, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
	require.Contains(t, rsp.GetRet().GetRetMsg(), "interrupted pause")
	require.Equal(t, "true", string(rsp.ExtInfo[cubebox.ExtPauseRolledBack]))
	p.requireUntouched(t)
}

// A Resume that arrives while an interrupted pause cannot be settled yet is
// turned away as retryable, before it restores anything.
func TestResumeWaitsForInterruptedPause(t *testing.T) {
	p := newInterruptedPause(t, false, true)
	p.statusErr = errors.New("injected ttrpc timeout")

	rsp, err := p.s.Create(context.Background(), &cubebox.RunCubeSandboxRequest{
		RequestID: "resume",
		Annotations: map[string]string{
			constants.MasterAnnotationPauseSnapshotID:  settleAttempt,
			constants.MasterAnnotationDesiredSandboxID: p.sb.ID,
		},
	})
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_TaskStateInvalid, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
	require.Contains(t, rsp.GetRet().GetRetMsg(), "interrupted pause")
	p.requireUntouched(t)
}

type stubTicker chan time.Time

func (t stubTicker) C() <-chan time.Time { return t }
func (t stubTicker) Stop()               {}

// The dead-container pass tries to settle an interrupted pause, and leaves the
// sandbox out of its scan while the pause is still open.
func TestDeadContainerPassSettlesInterruptedPause(t *testing.T) {
	p := newInterruptedPause(t, false, true)
	p.statusErr = errors.New("injected ttrpc timeout")
	ticks := make(stubTicker, 1)
	p.s.cleaner = &deadContainerCleaner{heartbeat: ticks, TTL: time.Hour}
	ticks <- time.Now()
	close(ticks)

	p.s.destroyDeadContainers()

	require.Equal(t, 1, p.statusAsked)
	p.requireUntouched(t)
}

// Destroy of a sandbox whose interrupted pause was never settled takes the
// attempt's work dir with it.
func TestDestroyRemovesWorkDirOfInterruptedPause(t *testing.T) {
	p := newInterruptedPause(t, false, true)

	rsp := destroySandboxForTest(t, p.s, p.sb.ID)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
	require.NoDirExists(t, p.home+".tmp")
}
