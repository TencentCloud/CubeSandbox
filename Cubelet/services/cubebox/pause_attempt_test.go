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
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	errorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

type pauseRunTask struct {
	pauseFailureTask
	err error
}

func (p *pauseRunTask) Update(ctx context.Context, opts ...containerd.UpdateTaskOpts) error {
	if p.err != nil {
		return p.err
	}
	return p.pauseFailureTask.Update(ctx, opts...)
}

// pauseRun drives updateWithPauseCow from its first step to its last over
// temp dirs and fakes. fail names the one step that is made to fail.
type pauseRun struct {
	s      *service
	api    *fakeCubeboxAPI
	sb     *cubeboxstore.CubeBox
	flow   *destroyRecordingFlow
	layout snapshotWorkLayout
	snapID string
	fail   string

	specCalled bool
}

func newPauseRun(t *testing.T, id, snapID, prev, fail string) *pauseRun {
	t.Helper()
	installCleanupTemplateTestHooks(t)
	origSpec, origLayout, origRootfs := pauseSnapshotSpec, pauseSnapshotLayout, pauseSnapshotRootfs
	origMemory, origPrepare := pauseSnapshotMemory, pausePrepareMetadata
	origCleanup, origCommit, origDeactivate := pauseCleanupObjects, pauseCommitRootfs, pauseDeactivateObjects
	t.Cleanup(func() {
		pauseSnapshotSpec, pauseSnapshotLayout, pauseSnapshotRootfs = origSpec, origLayout, origRootfs
		pauseSnapshotMemory, pausePrepareMetadata = origMemory, origPrepare
		pauseCleanupObjects, pauseCommitRootfs, pauseDeactivateObjects = origCleanup, origCommit, origDeactivate
		preflightPauseNotBusyForTest = nil
		storage.DeleteSnapshotCatalogFor(cow.BackendXFS, snapID)
	})

	sb := newCubeboxWithStatusForTest(id, cubeboxstore.Status{StartedAt: time.Now().UnixNano()})
	sb.FirstContainer().Config = &cubebox.ContainerConfig{
		VolumeMounts: []*cubebox.VolumeMounts{{Name: "root", ContainerPath: "/"}},
	}
	if prev != "" {
		stampPauseSnapshotID(sb, prev)
	}
	s, api, flow := newDestroyLifecycleServiceForTest(sb)
	home := filepath.Join(t.TempDir(), snapID)
	r := &pauseRun{s: s, api: api, sb: sb, flow: flow, snapID: snapID, fail: fail, layout: snapshotWorkLayout{
		Backend: cow.BackendXFS, Kind: storage.SnapshotKindPause, SnapshotID: snapID,
		Home: home, TmpHome: home + ".tmp",
		MetaDir:  filepath.Join(home, "metadata"),
		MetaWork: filepath.Join(home+".tmp", "metadata"),
	}}
	task := &pauseRunTask{pauseFailureTask: pauseFailureTask{metaWork: r.layout.MetaWork, writeSnapshotDir: true}}
	if fail == "shim" {
		task.err = errors.New("injected shim failure")
	}
	sb.FirstContainer().Container = &pauseFailureContainer{fakeDestroyContainer{task: task}}
	if fail == "vm-removal" {
		flow.destroyErr = errors.New("injected destroy failure")
	}

	preflightPauseNotBusyForTest = func(context.Context, *cubeboxstore.CubeBox) error {
		if fail == "busy" {
			return errors.New(pauseBusyRejectMessage)
		}
		return nil
	}
	pauseSnapshotSpec = func(*service, context.Context, string) (*CubeboxSnapshotSpec, error) {
		r.specCalled = true
		if fail == "spec" {
			return nil, errors.New("injected spec failure")
		}
		return &CubeboxSnapshotSpec{Resource: []byte(`{"cpu":1,"memory":128}`)}, nil
	}
	pauseSnapshotLayout = func(string, string, string, string, string) (snapshotWorkLayout, error) { return r.layout, nil }
	pauseSnapshotRootfs = func(context.Context, string, string, string) (*storage.CowSnapshotObject, error) {
		return &storage.CowSnapshotObject{Name: "live-rootfs", Kind: "volume"}, nil
	}
	pausePrepareMetadata = func(l snapshotWorkLayout, _ context.Context) error { return os.MkdirAll(l.MetaWork, 0o755) }
	pauseSnapshotMemory = func(_ context.Context, _ *log.CubeWrapperLogEntry, _ *cubeboxstore.CubeBox, _, _ string, size uint64, _ string) (*storage.CowSnapshotObject, string, error) {
		return &storage.CowSnapshotObject{Name: "tpl-" + snapID + "-memory", Kind: "volume", DevPath: "/dev/fake-memory", SizeBytes: size}, "full", nil
	}
	pauseCleanupObjects = func(context.Context, *log.CubeWrapperLogEntry, string, *storage.CowSnapshotObject, *storage.CowSnapshotObject) bool {
		return true
	}
	pauseCommitRootfs = func(context.Context, string, *storage.CowSnapshotObject, string) (*storage.CowSnapshotObject, error) {
		if fail == "rootfs-commit" {
			return nil, errors.New("injected rootfs failure")
		}
		return &storage.CowSnapshotObject{Name: "tpl-" + snapID + "-rootfs", Kind: "snapshot"}, nil
	}
	pauseDeactivateObjects = func(context.Context, *log.CubeWrapperLogEntry, string, *storage.CowSnapshotObject, *storage.CowSnapshotObject) error {
		return nil
	}
	getLocalSnapshotForFn = storage.GetLocalSnapshotFor
	listCubeboxesForTest = func() []*cubeboxstore.CubeBox { return nil }
	cleanupIsCowBackend = func() bool { return true }
	cleanupTemplateLocalDataFn = func(_ context.Context, id, _ string) error {
		if id != snapID {
			return nil
		}
		return os.RemoveAll(home)
	}
	return r
}

func (r *pauseRun) pause(t *testing.T) *cubebox.UpdateCubeSandboxResponse {
	t.Helper()
	ctx := CubeLog.WithRequestTrace(context.Background(), &CubeLog.RequestTrace{RequestID: "pause-run"})
	rsp, err := r.s.updateWithPauseCow(ctx, &cubebox.UpdateCubeSandboxRequest{
		SandboxID: r.sb.ID, RequestID: "pause-run",
		Annotations: map[string]string{
			constants.MasterAnnotationPauseSnapshotID: r.snapID,
			constants.MasterAnnotationStorageBackend:  cow.BackendXFS,
		},
	}, r.sb)
	require.NoError(t, err)
	return rsp
}

// written lists the PauseAttempt each store write carried, in order.
func (r *pauseRun) written() []*cubeboxstore.PauseAttempt {
	out := make([]*cubeboxstore.PauseAttempt, 0, len(r.api.syncSnapshots))
	for _, snap := range r.api.syncSnapshots {
		out = append(out, snap.pauseAttempt)
	}
	return out
}

// The attempt is on disk from the first write of a Pause, says "committed"
// from the write that marks PAUSED, and is gone with the last write, whichever
// way the Pause ends.
func TestPauseAttemptFollowsThePause(t *testing.T) {
	const (
		prev    = "snap-prev000000000000000000000001"
		attempt = "snap-attempt00000000000000000001"
	)
	started := &cubeboxstore.PauseAttempt{SnapshotID: attempt, PrevSnapshotID: prev, Backend: cow.BackendXFS}
	committed := &cubeboxstore.PauseAttempt{SnapshotID: attempt, PrevSnapshotID: prev, Backend: cow.BackendXFS, Committed: true}
	// A Pause that completes over an earlier snapshot removes that one in the
	// background, so the completing case starts without one.
	firstStarted := &cubeboxstore.PauseAttempt{SnapshotID: attempt, Backend: cow.BackendXFS}
	firstCommitted := &cubeboxstore.PauseAttempt{SnapshotID: attempt, Backend: cow.BackendXFS, Committed: true}

	for _, tc := range []struct {
		fail       string
		keepVM     bool // the shim keeps the paused VM: a failure after the freeze is rolled back
		wantCode   errorcode.ErrorCode
		wantWrites []*cubeboxstore.PauseAttempt
		rolledBack bool // the sandbox runs on and Master may try again
		failed     bool // the sandbox is marked PauseFailed
	}{
		{fail: "", wantCode: errorcode.ErrorCode_Success, wantWrites: []*cubeboxstore.PauseAttempt{firstStarted, firstCommitted, nil}},
		{fail: "spec", wantCode: errorcode.ErrorCode_Unknown, wantWrites: []*cubeboxstore.PauseAttempt{started, nil}, rolledBack: true},
		{fail: "busy", wantCode: errorcode.ErrorCode_TaskPauseFailed, wantWrites: []*cubeboxstore.PauseAttempt{started, nil}},
		{fail: "shim", wantCode: errorcode.ErrorCode_TaskPauseFailed, wantWrites: []*cubeboxstore.PauseAttempt{started, nil}, failed: true},
		{fail: "shim", keepVM: true, wantCode: errorcode.ErrorCode_TaskPauseFailed, wantWrites: []*cubeboxstore.PauseAttempt{started, nil}, rolledBack: true},
		{fail: "rootfs-commit", wantCode: errorcode.ErrorCode_Unknown, wantWrites: []*cubeboxstore.PauseAttempt{started, nil}, failed: true},
		{fail: "rootfs-commit", keepVM: true, wantCode: errorcode.ErrorCode_Unknown, wantWrites: []*cubeboxstore.PauseAttempt{started, nil}, rolledBack: true},
		{fail: "vm-removal", wantCode: errorcode.ErrorCode_Unknown, wantWrites: []*cubeboxstore.PauseAttempt{started, committed, nil}, failed: true},
	} {
		name := tc.fail
		if name == "" {
			name = "pause completes"
		}
		if tc.keepVM {
			name += "-keep-vm"
		}
		t.Run(name, func(t *testing.T) {
			prev := prev
			if tc.fail == "" {
				prev = ""
			}
			r := newPauseRun(t, "sb-pause-attempt", attempt, prev, tc.fail)
			if tc.keepVM {
				root := installShimArtifactForTest(t, "v1.0.0", map[string]uint32{capability.CapUpdatePauseToSnapshotKeepVM: 1})
				pinShimArtifactForTest(r.sb, root, "v1.0.0")
				shim := newFakeShimExt()
				shim.pauseResumed = true
				serveFakeShimExt(t, r.sb.ID, shim)
			}

			rsp := r.pause(t)
			require.Equal(t, tc.wantCode, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
			require.Equal(t, tc.wantWrites, r.written())
			require.Nil(t, r.sb.PauseAttemptCopy())

			st := r.sb.GetStatus().Get()
			require.Equal(t, tc.failed, st.Reason == pauseFailedReason)
			if tc.rolledBack {
				require.Equal(t, "true", string(rsp.ExtInfo[cubebox.ExtPauseRolledBack]))
			}
			if tc.rolledBack || tc.fail == "busy" {
				require.Equal(t, prev, stampedPauseSnapshotID(r.sb))
				require.Zero(t, st.PausingAt)
				require.Zero(t, st.PausedAt)
			}
			if tc.fail == "" {
				require.NotZero(t, st.PausedAt)
				require.Nil(t, r.sb.UserMarkDeletedTime)
				// The commit write is the one that says PAUSED and carries the delete marker.
				require.NotZero(t, r.api.syncSnapshots[1].pausedAt)
				require.True(t, r.api.syncSnapshots[1].userMarkedDeleted)
				require.DirExists(t, r.layout.Home)
			}
		})
	}
}

// A Pause whose attempt cannot be written stops before it touches anything.
func TestPauseStopsWhenAttemptCannotBePersisted(t *testing.T) {
	const (
		prev    = "snap-prev000000000000000000000001"
		attempt = "snap-attempt00000000000000000001"
	)
	r := newPauseRun(t, "sb-pause-attempt-store", attempt, prev, "")
	r.api.syncErr = errors.New("injected store failure")

	rsp := r.pause(t)
	require.Equal(t, errorcode.ErrorCode_UpdateLocalMetaDataFailed, rsp.GetRet().GetRetCode())
	require.Contains(t, rsp.GetRet().GetRetMsg(), "failed to persist pause attempt")
	require.Equal(t, "true", string(rsp.ExtInfo[cubebox.ExtPauseRolledBack]))

	require.False(t, r.specCalled, "nothing may run after the failed write")
	require.NoDirExists(t, r.layout.TmpHome)
	require.Equal(t, prev, stampedPauseSnapshotID(r.sb))
	require.Nil(t, r.sb.PauseAttemptCopy())
	require.Zero(t, r.flow.destroyCalls)
	st := r.sb.GetStatus().Get()
	require.Zero(t, st.PausingAt)
	require.False(t, st.Unknown)
}
