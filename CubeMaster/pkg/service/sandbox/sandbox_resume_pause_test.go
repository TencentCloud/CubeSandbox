// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	dbmodels "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/restoreplace"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/task"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/admission"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"gorm.io/gorm"
)

func TestPauseStaleRepairSkipsResumeClaim(t *testing.T) {
	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFuncReturn(pausesnap.GetBySandbox, &pausesnap.Record{SandboxID: "s", SnapshotID: "snap", NodeIP: "127.0.0.1", Status: "RESUMING"}, nil)
	p.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		t.Fatal("an in-flight resume is not a stale READY binding")
		return nil, nil
	})
	clearStalePauseBindingIfRunning(t.Context(), "request", "s", "127.0.0.1")
}

func TestPausedIdleDeadlineRequiresRemainingEvidence(t *testing.T) {
	for _, raw := range []string{"", "-1", "oops", "1001", "9223372036854775807"} {
		_, ok := pausedIdleDeadline(9000, 1, []byte(raw))
		require.False(t, ok, raw)
	}
	for _, tc := range []struct {
		seconds int
		raw     string
		want    int64
	}{{1, "352", 9352}, {0, "0", 9000}, {1, "1000", 10000}} {
		due, ok := pausedIdleDeadline(9000, tc.seconds, []byte(tc.raw))
		require.True(t, ok)
		require.Equal(t, tc.want, due)
	}
}

func TestNodeResumeDispatchSurvivesUnknownOutcome(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"))
	require.NoError(t, err)
	sql, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sql.Close()) })
	require.NoError(t, db.AutoMigrate(&dbmodels.PauseSnapshotRecord{}))
	pausesnap.Init(db)
	t.Cleanup(func() { pausesnap.Init(nil) })
	for _, scenario := range []string{"not-dispatched", "rejected-by-cubelet", "lost-reply", "publish-failed"} {
		t.Run(scenario, func(t *testing.T) {
			id := scenario
			snap := "snap-" + id
			require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{SandboxID: id, SnapshotID: snap, Status: pausesnap.StatusReady, NodeID: "n", NodeIP: "127.0.0.1", Backend: "xfs"}).Error)
			p := gomonkey.NewPatches()
			defer p.Reset()
			p.ApplyFuncReturn(sandboxspec.Get, nil, sandboxspec.ErrSandboxSpecNotFound)
			p.ApplyFuncReturn(cubelet.GetCubeletAddr, "unused")
			p.ApplyFuncReturn(rebaseResumePolicy, nil)
			p.ApplyFuncReturn(refreshProxyMapAfterResume, errors.New("route unavailable"))
			// Probe returns unreachable on lost-reply/publish-failed so reconciliation stays guarded.
			p.ApplyFuncReturn(probeCubeletSandboxItem, nil, nil, errors.New("probe unavailable"))
			calls := 0
			p.ApplyFunc(cubelet.CreatePrepared, func(ctx context.Context, _ string, req *cubebox.RunCubeSandboxRequest, before func() error) (*cubebox.RunCubeSandboxResponse, error) {
				calls++
				if scenario == "not-dispatched" {
					return nil, errors.New("connect failed before dispatch")
				}
				require.NoError(t, before())
				rec, err := pausesnap.GetBySandbox(ctx, id)
				require.NoError(t, err)
				require.Equal(t, pausesnap.StatusResuming, rec.Status)
				require.Contains(t, rec.LastError, req.RequestID)
				if scenario == "rejected-by-cubelet" {
					return &cubebox.RunCubeSandboxResponse{RequestID: req.RequestID, SandboxID: id, Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_InvalidParamFormat, RetMsg: "node full"}}, nil
				}
				if scenario == "lost-reply" {
					return nil, context.DeadlineExceeded
				}
				return &cubebox.RunCubeSandboxResponse{RequestID: req.RequestID, SandboxID: id, Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success}}, nil
			})
			req := &types.UpdateRequest{SandboxID: id, RequestID: "client", Action: "resume", InstanceType: "cubebox"}
			for i := 0; i < 2; i++ {
				rsp := resumeFromPauseSnapshot(t.Context(), req, "127.0.0.1")
				require.NotEqual(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
				if i == 1 && (scenario == "lost-reply" || scenario == "publish-failed") {
					require.Equal(t, int(errorcode.ErrorCode_Conflict), rsp.Ret.RetCode)
					require.Equal(t, "resume dispatch pending reconciliation", rsp.Ret.RetMsg)
				}
			}
			rec, err := pausesnap.GetBySandbox(t.Context(), id)
			require.NoError(t, err)
			if scenario == "not-dispatched" || scenario == "rejected-by-cubelet" {
				require.Equal(t, 2, calls)
				require.Equal(t, pausesnap.StatusReady, rec.Status)
			} else {
				require.Equal(t, 1, calls)
				require.Equal(t, pausesnap.StatusResuming, rec.Status)
			}
		})
	}
}

func TestRecordPausedIdleExpiryRequiresObservationEvidence(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"))
	require.NoError(t, err)
	sql, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sql.Close()) })
	require.NoError(t, db.AutoMigrate(&dbmodels.PauseSnapshotRecord{}))
	pausesnap.Init(db)
	t.Cleanup(func() { pausesnap.Init(nil) })

	nowMS := time.Now().UnixMilli()
	// 1. On-demand live BPF idle_age_ms (observation-ready node, before first scan) arms expiry.
	t.Run("on-demand idle_age_ms without cached policy_id", func(t *testing.T) {
		id, snap := "sb-ondemand", "snap-ondemand"
		require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{SandboxID: id, SnapshotID: snap, Status: pausesnap.StatusReady, NodeID: "n", NodeIP: "127.0.0.1", Backend: "xfs"}).Error)
		SetTimeoutProvider(&connectTimeoutProvider{
			policy: IdlePolicy{SandboxID: id, PolicyID: "p-auth", TimeoutSeconds: 60, OnTimeout: "kill", CreatedAtMS: nowMS - 100},
			held:   func(context.Context) {},
		})
		t.Cleanup(func() { SetTimeoutProvider(nil) })
		require.NoError(t, recordPausedIdleExpiry(t.Context(), id, snap, map[string][]byte{idleAnnoAgeMS: []byte("71")}))
		rec, err := pausesnap.GetBySandbox(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, "p-auth", rec.IdlePolicyID)
		require.NotNil(t, rec.IdleKillDueAtMS)
		require.Greater(t, *rec.IdleKillDueAtMS, nowMS+50_000)
		require.LessOrEqual(t, *rec.IdleKillDueAtMS, nowMS+65_000)
	})

	// 2. When observation is off (no evidence returned), manual pause must NOT arm expiry from CreatedAt.
	t.Run("no evidence leaves deadline unset", func(t *testing.T) {
		id, snap := "sb-no-obs", "snap-no-obs"
		require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{SandboxID: id, SnapshotID: snap, Status: pausesnap.StatusReady, NodeID: "n", NodeIP: "127.0.0.1", Backend: "xfs"}).Error)
		SetTimeoutProvider(&connectTimeoutProvider{
			policy: IdlePolicy{SandboxID: id, PolicyID: "p-auth", TimeoutSeconds: 60, OnTimeout: "kill", CreatedAtMS: nowMS - 3_600_000},
			held:   func(context.Context) {},
		})
		t.Cleanup(func() { SetTimeoutProvider(nil) })
		require.NoError(t, recordPausedIdleExpiry(t.Context(), id, snap, nil))
		rec, err := pausesnap.GetBySandbox(t.Context(), id)
		require.NoError(t, err)
		require.Empty(t, rec.IdlePolicyID)
		require.Nil(t, rec.IdleKillDueAtMS)
	})
}

func TestResumeReconcilesRunningAttemptAfterPostCreateFailure(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"))
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&dbmodels.PauseSnapshotRecord{}))
	pausesnap.Init(db)
	t.Cleanup(func() { pausesnap.Init(nil) })

	const id, snap = "sb-reconcile-run", "snap-reconcile-run"
	require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{SandboxID: id, SnapshotID: snap, Status: pausesnap.StatusReady, NodeID: "n", NodeIP: "127.0.0.1", Backend: "xfs"}).Error)

	var dispatchedReqID string
	routeCalls := 0
	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFuncReturn(sandboxspec.Get, nil, sandboxspec.ErrSandboxSpecNotFound)
	p.ApplyFuncReturn(cubelet.GetCubeletAddr, "unused")
	p.ApplyFuncReturn(rebaseResumePolicy, nil)
	p.ApplyFuncReturn(localcache.ReadPublishedRoute, map[string]string{"HostID": "n"}, nil)
	p.ApplyFuncReturn(finishResume, &types.Res{Ret: &types.Ret{RetCode: int(errorcode.ErrorCode_Success), RetMsg: "ok"}})
	p.ApplyFunc(refreshProxyMapAfterResume, func(_ context.Context, _ string, _ string, _ string, rsp *cubebox.RunCubeSandboxResponse) error {
		routeCalls++
		if routeCalls == 1 {
			return errors.New("transient redis error")
		}
		require.Equal(t, "10.30.0.55", rsp.GetSandboxIP())
		return nil
	})
	createCalls := 0
	p.ApplyFunc(cubelet.CreatePrepared, func(_ context.Context, _ string, req *cubebox.RunCubeSandboxRequest, before func() error) (*cubebox.RunCubeSandboxResponse, error) {
		createCalls++
		require.NoError(t, before())
		dispatchedReqID = req.RequestID
		return &cubebox.RunCubeSandboxResponse{RequestID: req.RequestID, SandboxID: id, SandboxIP: "10.30.0.55", Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success}}, nil
	})
	p.ApplyFunc(probeCubeletSandboxItem, func(_ context.Context, _ string, _ string) (*cubebox.CubeSandbox, *cubebox.Container, error) {
		return &cubebox.CubeSandbox{
			Id:     id,
			Labels: map[string]string{resumeRequestIDLabel: dispatchedReqID, cubeletSandboxIPLabel: "10.30.0.55"},
		}, &cubebox.Container{Id: id, State: cubebox.ContainerState_CONTAINER_RUNNING}, nil
	})

	req := &types.UpdateRequest{SandboxID: id, RequestID: "client", Action: "resume", InstanceType: "cubebox"}
	first := resumeFromPauseSnapshot(t.Context(), req, "127.0.0.1")
	require.Equal(t, int(errorcode.ErrorCode_DBError), first.Ret.RetCode)
	rec, err := pausesnap.GetBySandbox(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, pausesnap.StatusResuming, rec.Status)

	// Retry sees the exact same RequestID running on target and completes
	// bookkeeping without issuing a second Create.
	second := resumeFromPauseSnapshot(t.Context(), req, "127.0.0.1")
	require.Equal(t, int(errorcode.ErrorCode_Success), second.Ret.RetCode)
	require.Equal(t, 1, createCalls)
	require.Equal(t, 2, routeCalls)
}

func TestResumeVolumeReportFailedKeepsResumingWhenCleanupFails(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"))
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&dbmodels.PauseSnapshotRecord{}))
	pausesnap.Init(db)
	t.Cleanup(func() { pausesnap.Init(nil) })

	const id, snap = "sb-vol-cleanup-fail", "snap-vol-cleanup-fail"
	require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{SandboxID: id, SnapshotID: snap, Status: pausesnap.StatusReady, NodeID: "n", NodeIP: "127.0.0.1", Backend: "xfs"}).Error)

	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFuncReturn(sandboxspec.Get, nil, sandboxspec.ErrSandboxSpecNotFound)
	p.ApplyFuncReturn(cubelet.GetCubeletAddr, "unused")
	p.ApplyFuncReturn(cleanupFailedPauseResume, false)
	p.ApplyFunc(createWithDispatchGuard, func(_ context.Context, _ string, req *cubebox.RunCubeSandboxRequest, _ []string, before func() error) (volumeCreateResult, error) {
		require.NoError(t, before())
		return volumeCreateResult{
			rsp:              &cubebox.RunCubeSandboxResponse{RequestID: req.RequestID, SandboxID: id, Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Unknown, RetMsg: "volume report failed"}},
			guarded:          true,
			createdSandboxID: id,
		}, nil
	})

	rsp := resumeFromPauseSnapshot(t.Context(), &types.UpdateRequest{SandboxID: id, RequestID: "r", Action: "resume", InstanceType: "cubebox"}, "127.0.0.1")
	require.NotEqual(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
	rec, err := pausesnap.GetBySandbox(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, pausesnap.StatusResuming, rec.Status, "must not revert to READY when cleanup of createdSandboxID failed")
}

func TestResumePeerAdoptionFailureRevertsResuming(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"))
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&dbmodels.PauseSnapshotRecord{}))
	pausesnap.Init(db)
	t.Cleanup(func() { pausesnap.Init(nil) })

	const id, snap = "sb-adopt-fail", "snap-adopt-fail"
	require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{SandboxID: id, SnapshotID: snap, Status: pausesnap.StatusReady, NodeID: "node-a", NodeIP: "10.0.0.1", Backend: "s3", RemoteStatus: "ready"}).Error)

	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFuncReturn(sandboxspec.Get, nil, sandboxspec.ErrSandboxSpecNotFound)
	p.ApplyFuncReturn(existingCrossNodeResumeTarget, "node-b", "10.0.0.2", true, nil)
	p.ApplyFuncReturn(localcache.ReadPublishedRoute, map[string]string{"HostID": "node-b", "SandboxIP": "10.30.0.1"}, nil)
	p.ApplyFuncReturn(commitResumeMove, errors.New("db hiccup"))

	rsp := resumeFromPauseSnapshot(t.Context(), &types.UpdateRequest{SandboxID: id, RequestID: "r", Action: "resume", InstanceType: "cubebox"}, "10.0.0.2")
	require.Equal(t, int(errorcode.ErrorCode_DBError), rsp.Ret.RetCode)
	rec, err := pausesnap.GetBySandbox(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, pausesnap.StatusReady, rec.Status, "peer adoption failure must revert RESUMING back to READY")
}

func TestResumeFromPauseReservesSharedPluginVolume(t *testing.T) {
	ctx := t.Context()
	db, err := gorm.Open(sqlite.Open(":memory:"))
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&dbmodels.VolumeRecord{}))
	row := dbmodels.VolumeRecord{VolumeID: "shared", Name: "shared", Driver: "s3", PrivateData: "current"}
	require.NoError(t, db.Create(&row).Error)

	// A non-last Pause produced no release event. The other sandbox has
	// since detached, so only the Resume reservation can stop Delete now.
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{SnapshotID: "snap-shared", Status: "READY", NodeIP: "127.0.0.1", Backend: "s3", RemoteStatus: "ready"}, nil
	})
	patches.ApplyFuncReturn(pausesnap.BeginResume, "reserved", nil)
	patches.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
		return &types.CreateCubeSandboxReq{
			Volumes: []*types.Volume{{Name: row.VolumeID}},
		}, nil
	})
	patches.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	response := &cubebox.RunCubeSandboxResponse{
		RequestID: "req-resume", SandboxID: "sb-shared",
		Ret:     &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_InvalidParamFormat},
		ExtInfo: map[string][]byte{cubebox.ExtVolumeAttachNotStarted: []byte("true")},
	}
	endpoint := cubelet.GetCubeletAddr("127.0.0.2")
	oldPlacement := decidePauseResumePlacementFn
	t.Cleanup(func() { decidePauseResumePlacementFn = oldPlacement })
	decidePauseResumePlacementFn = func(context.Context, restoreplace.Input) (*restoreplace.Placement, error) {
		return &restoreplace.Placement{NodeIP: "127.0.0.2", CrossNode: true}, nil
	}
	var createErr error
	var dispatchedID string
	staleReceipt := false
	patches.ApplyFunc(cubelet.CreatePrepared, func(ctx context.Context, ep string, req *cubebox.RunCubeSandboxRequest, admit func() error) (*cubebox.RunCubeSandboxResponse, error) {
		require.Equal(t, endpoint, ep)
		require.NotNil(t, admit, "Resume must reserve the volume before dispatch")
		require.NoError(t, admit())
		dispatchedID = req.RequestID
		require.NotEmpty(t, dispatchedID)
		require.NotEqual(t, "req-resume", dispatchedID)
		if !staleReceipt {
			response.RequestID = dispatchedID
		}
		require.Empty(t, req.GetVolumes(), "Resume sends a thin request")
		require.JSONEq(t, `[{"name":"shared","driver":"s3","private_data":"current"}]`, req.GetAnnotations()[AnnotationPluginVolumeSources])
		_, err := admission.BeginDelete(ctx, db, row.ID)
		require.ErrorIs(t, err, admission.ErrBusy)
		return response, createErr
	})
	patches.ApplyFunc(task.AddAsyncTask, func(*task.Task) error {
		t.Error("thin Resume must not queue the user-Delete worker for a paused sandbox")
		return nil
	})
	destroyCalls, targetDropCalls := 0, 0
	var destroyErr error
	patches.ApplyFunc(cubelet.Destroy, func(ctx context.Context, ep string, req *cubebox.DestroyCubeSandboxRequest) (*cubebox.DestroyCubeSandboxResponse, error) {
		require.NoError(t, ctx.Err())
		require.Equal(t, endpoint, ep, "cleanup must target the resumed guest, not the snapshot origin")
		require.Equal(t, "sb-shared", req.GetSandboxID())
		if req.GetAnnotations()[constants.CubeAnnotationPauseDeleteTombstone] == "true" {
			require.Equal(t, "req-resume", req.GetRequestID())
			targetDropCalls++
			require.Equal(t, 1, destroyCalls, "drop the target tombstone only after confirmed cleanup")
		} else {
			require.Equal(t, dispatchedID, req.GetRequestID())
			destroyCalls++
			require.Equal(t, "true", req.GetAnnotations()[constants.CubeAnnotationPauseKeepTombstone])
			if destroyErr != nil {
				return nil, destroyErr
			}
		}
		return &cubebox.DestroyCubeSandboxResponse{
			Ret:     &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success},
			ExtInfo: map[string][]byte{refcount.ExtInfoKey: []byte(`[{"volume_id":"shared","referenced":0}]`)},
		}, nil
	})
	patches.ApplyFunc(pausesnap.FinishResume, func(context.Context, string, string, string) error {
		t.Error("thin Resume failure must retain the snapshot binding")
		return nil
	})
	oldSetProxy := rewriteSandboxProxyMapFn
	t.Cleanup(func() { rewriteSandboxProxyMapFn = oldSetProxy })
	rewriteSandboxProxyMapFn = func(context.Context, *proxytypes.SandboxProxyMap) error {
		t.Error("thin Resume failure must retain the proxy route")
		return nil
	}

	req := &types.UpdateRequest{RequestID: "req-resume", SandboxID: "sb-shared"}
	res := resumeFromPauseSnapshot(ctx, req, "127.0.0.1")
	require.Equal(t, int(cubeleterrorcode.ErrorCode_InvalidParamFormat), res.Ret.RetCode)
	require.Zero(t, destroyCalls, "pre-attach failure did not start a guest")
	require.NoError(t, db.First(&row, row.ID).Error)
	require.Zero(t, row.InFlightCreates, "the proven pre-attach failure releases the reservation")
	require.NoError(t, db.Model(&row).UpdateColumn("refcount", 1).Error) // another node holds the volume

	response.Ret.RetCode = cubeleterrorcode.ErrorCode_Success
	response.ExtInfo = map[string][]byte{refcount.ExtInfoKey: []byte("{")}
	res = resumeFromPauseSnapshot(ctx, req, "127.0.0.1")
	require.Equal(t, int(errorcode.ErrorCode_DBError), res.Ret.RetCode)
	require.Equal(t, 1, destroyCalls, "settlement failure must clean up the confirmed guest")
	require.Equal(t, 1, targetDropCalls)

	response.Ret.RetCode = cubeleterrorcode.ErrorCode_Unknown
	response.ExtInfo = map[string][]byte{cubebox.ExtVolumeCreateReportFailed: []byte("true")}
	destroyErr = errors.New("lost cleanup reply")
	res = resumeFromPauseSnapshot(ctx, req, "127.0.0.1")
	require.Equal(t, int(cubeleterrorcode.ErrorCode_Unknown), res.Ret.RetCode)
	require.Equal(t, 2, destroyCalls, "report failure must also clean up the confirmed guest")
	require.Equal(t, 1, targetDropCalls, "an uncertain cleanup cannot drop the target tombstone")
	require.NoError(t, db.First(&row, row.ID).Error)
	require.EqualValues(t, 2, row.InFlightCreates)
	require.EqualValues(t, 1, row.RefCount, "cleanup cannot consume another node's reference")

	response.Ret.RetCode = cubeleterrorcode.ErrorCode_Success
	response.ExtInfo = nil
	staleReceipt = true
	response.RequestID = "not-this-attempt"
	res = resumeFromPauseSnapshot(ctx, req, "127.0.0.1")
	require.Equal(t, int(errorcode.ErrorCode_Unknown), res.Ret.RetCode)
	staleReceipt = false
	createErr = errors.New("lost Create reply")
	res = resumeFromPauseSnapshot(ctx, req, "127.0.0.1")
	require.Equal(t, int(errorcode.ErrorCode_ReqCubeAPIFailed), res.Ret.RetCode)
	require.Equal(t, 2, destroyCalls, "an unmatched or lost reply cannot identify a guest to destroy")
	_, err = admission.BeginDelete(ctx, db, row.ID)
	require.ErrorIs(t, err, admission.ErrBusy)
}

func TestIdlePauseFailureKeepsExecutionEvidence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		code     cubeleterrorcode.ErrorCode
		abort    bool
		healable bool
	}{
		{"busy", cubeleterrorcode.ErrorCode_TaskPauseFailed, true, false},
		{"deadline", 0, false, true},
		{"pre-freeze-certified", cubeleterrorcode.ErrorCode_PreConditionFailed, true, false},
		{"post-freeze-precondition", cubeleterrorcode.ErrorCode_PreConditionFailed, false, false},
		{"wrong-attempt", cubeleterrorcode.ErrorCode_PreConditionFailed, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const sensitive = "private-detail"
			c := IdleCandidate{NodeID: "n", SandboxID: "s", PolicyID: "p", Ifindex: "1", LockToken: sensitive}
			ctx := context.WithValue(t.Context(), idleContextKey{}, c)
			patch := gomonkey.NewPatches()
			defer patch.Reset()
			patch.ApplyFuncReturn(pausesnap.GetBySandbox, nil, pausesnap.ErrNotFound)
			patch.ApplyFuncReturn(pausesnap.Begin, "snap", nil)
			patch.ApplyFuncReturn(sandboxspec.Get, nil, sandboxspec.ErrSandboxSpecNotFound)
			patch.ApplyFuncReturn(cubelet.GetCubeletAddr, "unused")
			patch.ApplyFuncReturn(idleMayCommit, true)
			aborted, failed := false, ""
			patch.ApplyFunc(pausesnap.Abort, func(context.Context, string, string) { aborted = true })
			patch.ApplyFunc(pausesnap.MarkFailed, func(_ context.Context, _, _, msg string) { failed = msg })
			patch.ApplyFunc(cubelet.UpdateWithTimeout, func(_ context.Context, _ string, req *cubebox.UpdateCubeSandboxRequest, _ time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
				if tc.healable {
					return nil, fmt.Errorf("%s: %w", sensitive, context.DeadlineExceeded)
				}
				r := &cubebox.UpdateCubeSandboxResponse{RequestID: req.RequestID, Ret: &cubeleterrorcode.Ret{RetCode: tc.code, RetMsg: sensitive}}
				switch tc.name {
				case "busy":
					r.Ret.RetMsg += ": sandbox pause forbidding, terminate exec tasks first"
				case "wrong-attempt", "pre-freeze-certified":
					r.ExtInfo = map[string][]byte{"cube.master.idle.policy_id": []byte("p"), "cube.master.idle.ifindex": []byte("1"), "cube.master.idle.not_started": []byte("true")}
					if tc.name == "wrong-attempt" {
						r.RequestID = "old"
					}
				}
				return r, nil
			})
			rsp := pauseSandbox(ctx, &types.UpdateRequest{RequestID: "req", SandboxID: "s", InstanceType: "cubebox", Action: "pause"}, "n", "127.0.0.1")
			require.NotEqual(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
			require.Equal(t, tc.abort, aborted)
			require.Equal(t, tc.abort, failed == "")
			require.Equal(t, tc.healable, isPauseTimeoutFailure(&pausesnap.Record{LastError: failed}))
			require.NotContains(t, rsp.Ret.RetMsg+failed, sensitive)
		})
	}
}

func TestIsPauseBusyReject(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		msg  string
		want bool
	}{
		{"sandbox pause forbidding, terminate exec tasks first", true},
		{`Others("Other: update sandbox failed:sandbox pause forbidding, terminate exec tasks first")`, true},
		{"PAUSE FORBIDDING", true},
		{"terminate exec tasks first", true},
		{"task pause failed: oom", false},
		{"", false},
	} {
		require.Equal(t, tc.want, isPauseBusyReject(tc.msg), tc.msg)
	}
}

func TestFinalizePauseCubeletFailureBusyAborts(t *testing.T) {
	var aborted, failed []string
	patches := gomonkey.ApplyFunc(pausesnap.Abort, func(_ context.Context, sandboxID, snapshotID string) {
		aborted = append(aborted, sandboxID+"/"+snapshotID)
	})
	defer patches.Reset()
	patches.ApplyFunc(pausesnap.MarkFailed, func(_ context.Context, sandboxID, snapshotID, _ string) {
		failed = append(failed, sandboxID+"/"+snapshotID)
	})

	finalizePauseCubeletFailure(context.Background(), "sb-1", "snap-1",
		`Others("Other: update sandbox failed:sandbox pause forbidding, terminate exec tasks first")`)
	require.Equal(t, []string{"sb-1/snap-1"}, aborted)
	require.Empty(t, failed)
}

func TestFinalizePauseCubeletFailureOtherMarksFailed(t *testing.T) {
	var aborted, failed []string
	patches := gomonkey.ApplyFunc(pausesnap.Abort, func(_ context.Context, sandboxID, snapshotID string) {
		aborted = append(aborted, sandboxID+"/"+snapshotID)
	})
	defer patches.Reset()
	patches.ApplyFunc(pausesnap.MarkFailed, func(_ context.Context, sandboxID, snapshotID, _ string) {
		failed = append(failed, sandboxID+"/"+snapshotID)
	})

	finalizePauseCubeletFailure(context.Background(), "sb-2", "snap-2", "rootfs commit failed")
	require.Empty(t, aborted)
	require.Equal(t, []string{"sb-2/snap-2"}, failed)
}

func TestValidatePauseResumeVolumesEmptyOK(t *testing.T) {
	t.Parallel()
	require.NoError(t, validatePauseResumeVolumes(nil))
	require.NoError(t, validatePauseResumeVolumes([]string{"", "  "}))
}

func TestPauseNeedsRemoteStatusWatch(t *testing.T) {
	t.Parallel()
	require.True(t, pauseNeedsRemoteStatusWatch("jfs"))
	require.True(t, pauseNeedsRemoteStatusWatch("juicefs"))
	require.True(t, pauseNeedsRemoteStatusWatch("s3"))
	require.False(t, pauseNeedsRemoteStatusWatch("xfs"))
	require.False(t, pauseNeedsRemoteStatusWatch(""))
}

func TestPausePackageNodes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, record, target, backend, origin, pkg string
	}{
		{"same node", "10.0.0.1", "10.0.0.1", "jfs", "", "10.0.0.1"},
		{"blank origin", " ", "10.0.0.1", "jfs", "", "10.0.0.1"},
		{"cross node xfs", " 10.0.0.2 ", "10.0.0.1", "xfs", "10.0.0.2", "10.0.0.2"},
		{"cross node s3", "10.0.0.2", "10.0.0.1", "s3", "10.0.0.2", "10.0.0.2"},
		{"cross node jfs", "10.0.0.2", "10.0.0.1", "jfs", "10.0.0.2", "10.0.0.1"},
		{"cross node juicefs", "10.0.0.2", "10.0.0.1", "juicefs", "10.0.0.2", "10.0.0.1"},
	} {
		origin, pkg := pausePackageNodes(tc.record, tc.target, tc.backend)
		require.Equal(t, tc.origin, origin, tc.name)
		require.Equal(t, tc.pkg, pkg, tc.name)
	}
}

func TestCleanupPausePackageAfterResumeOutlivesCaller(t *testing.T) {
	type call struct {
		ctxErr                  error
		node, snapshot, backend string
	}
	got := make(chan call, 1)
	patches := gomonkey.ApplyFunc(pausesnap.CleanupPauseSnapshot,
		func(ctx context.Context, _, nodeIP, snapshotID, backend string) error {
			got <- call{ctx.Err(), nodeIP, snapshotID, backend}
			return nil
		})
	defer patches.Reset()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cleanupPausePackageAfterResume(ctx, "req-1", "sb-1", "10.0.0.2", "snap-1", "jfs")
	select {
	case c := <-got:
		require.NoError(t, c.ctxErr)
		require.Equal(t, call{nil, "10.0.0.2", "snap-1", "jfs"}, c)
	case <-time.After(5 * time.Second):
		t.Fatal("pause package cleanup never ran")
	}
}

func TestValidatePauseResumeVolumesMissing(t *testing.T) {
	patches := gomonkey.ApplyFunc(resolveVolumeRecord, func(volumeID string) (*dbmodels.VolumeRecord, error) {
		return nil, fmt.Errorf("%w: %s", errVolumeNotFound, volumeID)
	})
	defer patches.Reset()

	err := validatePauseResumeVolumes([]string{"vol-gone"})
	require.ErrorIs(t, err, errVolumeNotFound)
	require.Contains(t, err.Error(), "cannot resume")
	require.Contains(t, err.Error(), "vol-gone")
}

func TestResumeReportsOnlyUnrecoverableVolumeErrors(t *testing.T) {
	for _, test := range []struct {
		name, mounts, reason string
		lookupErr            error
	}{
		{name: "missing", lookupErr: errVolumeNotFound, reason: resumeUnrecoverable},
		{name: "invalid spec", mounts: "{", reason: resumeUnrecoverable},
		{name: "database unavailable", lookupErr: errors.New("database unavailable")},
	} {
		t.Run(test.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
				return &pausesnap.Record{Status: pausesnap.StatusReady, PluginVolumeIDs: []string{"volume"}}, nil
			})
			patches.ApplyFunc(loadResumeSandboxSpec, func(context.Context, string) *types.CreateCubeSandboxReq {
				return &types.CreateCubeSandboxReq{Annotations: map[string]string{AnnotationPluginVolumeMounts: test.mounts}}
			})
			patches.ApplyFunc(resolveVolumeRecord, func(string) (*dbmodels.VolumeRecord, error) {
				return nil, test.lookupErr
			})
			response := resumeFromPauseSnapshot(context.Background(), &types.UpdateRequest{SandboxID: "sandbox"}, "")
			require.Equal(t, int(errorcode.ErrorCode_MasterParamsError), response.Ret.RetCode)
			require.Equal(t, test.reason, response.Ret.RetReason)
		})
	}
}

func TestValidatePauseResumeVolumesPresent(t *testing.T) {
	patches := gomonkey.ApplyFunc(resolveVolumeRecord, func(volumeID string) (*dbmodels.VolumeRecord, error) {
		return &dbmodels.VolumeRecord{VolumeID: volumeID}, nil
	})
	defer patches.Reset()

	require.NoError(t, validatePauseResumeVolumes([]string{"vol-ok", "  vol-ok2  "}))
}

func TestPauseResumePlacementInputPinsHostMount(t *testing.T) {
	t.Parallel()
	rec := &pausesnap.Record{
		SnapshotID:   "snap-1",
		Backend:      "s3",
		RemoteStatus: "ready",
		NodeID:       "node-a",
		NodeIP:       "10.0.0.1",
	}
	got := pauseResumePlacementInput(rec, "cubebox", &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			AnnotationHostDirMount: `[{"hostPath":"/data/shared/a","mountPath":"/mnt"}]`,
		},
	})
	if !got.PinToOrigin {
		t.Fatal("host-mount spec must pin resume to origin")
	}
	plain := pauseResumePlacementInput(rec, "cubebox", &types.CreateCubeSandboxReq{})
	if plain.PinToOrigin {
		t.Fatal("spec without host-mount must not pin")
	}
	missing := pauseResumePlacementInput(rec, "cubebox", nil)
	if missing.PinToOrigin {
		t.Fatal("missing spec must not pin")
	}
}

func TestResumePlacementHomesWhenCannotCrossNode(t *testing.T) {
	orig := decidePauseResumePlacementFn
	t.Cleanup(func() { decidePauseResumePlacementFn = orig })
	decidePauseResumePlacementFn = func(ctx context.Context, in restoreplace.Input) (*restoreplace.Placement, error) {
		t.Fatal("Decide must not run when resume cannot leave origin")
		return nil, fmt.Errorf("Decide must not run")
	}

	rec := &pausesnap.Record{
		SnapshotID: "snap-1",
		Backend:    "xfs",
		NodeID:     "node-a",
		NodeIP:     "10.0.0.1",
	}
	got, err := resumePlacement(context.Background(), rec, "cubebox", nil)
	require.NoError(t, err)
	require.Equal(t, "node-a", got.NodeID)
	require.Equal(t, "10.0.0.1", got.NodeIP)
	require.False(t, got.CrossNode)

	rec.Backend = "s3"
	rec.RemoteStatus = "inprogress"
	got, err = resumePlacement(context.Background(), rec, "cubebox", nil)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.1", got.NodeIP)
	require.False(t, got.CrossNode)
}

func TestResumePlacementCallsDecideWhenS3Ready(t *testing.T) {
	orig := decidePauseResumePlacementFn
	t.Cleanup(func() { decidePauseResumePlacementFn = orig })
	called := false
	decidePauseResumePlacementFn = func(ctx context.Context, in restoreplace.Input) (*restoreplace.Placement, error) {
		called = true
		return &restoreplace.Placement{NodeID: "node-b", NodeIP: "10.0.0.2", CrossNode: true}, nil
	}

	got, err := resumePlacement(context.Background(), &pausesnap.Record{
		SnapshotID:   "snap-1",
		Backend:      "s3",
		RemoteStatus: "ready",
		NodeID:       "node-a",
		NodeIP:       "10.0.0.1",
	}, "cubebox", nil)
	require.NoError(t, err)
	require.True(t, called)
	require.Equal(t, "node-b", got.NodeID)
	require.True(t, got.CrossNode)
}

func TestResumeAfterPauseTimeout(t *testing.T) {
	const sandboxID = "sandbox"
	alreadyRunning := int(errorcode.MasterCode(cubeleterrorcode.ErrorCode_TaskStateInvalid))
	cases := []struct {
		name         string
		state        cubebox.ContainerState
		restartState string
		noNode       bool
		missing      bool
		probeError   bool
		deleteError  bool
		definiteFail bool
		wantDelete   bool
		wantReason   string
		wantRunning  bool
	}{
		{name: "running clears binding", state: cubebox.ContainerState_CONTAINER_RUNNING, wantDelete: true, wantRunning: true},
		{name: "running with delete error", state: cubebox.ContainerState_CONTAINER_RUNNING, deleteError: true, wantDelete: true},
		{name: "exited", state: cubebox.ContainerState_CONTAINER_EXITED, restartState: "Failed", wantReason: resumeUnrecoverable},
		{name: "exited with restart pending", state: cubebox.ContainerState_CONTAINER_EXITED, restartState: "BackOff"},
		{name: "pausing", state: cubebox.ContainerState_CONTAINER_PAUSING},
		{name: "unknown", state: cubebox.ContainerState_CONTAINER_UNKNOWN},
		{name: "probe error", probeError: true},
		{name: "missing from registered source", missing: true, wantReason: resumeUnrecoverable},
		{name: "missing from last known address", missing: true, noNode: true},
		{name: "definite failure", definiteFail: true, wantReason: resumeUnrecoverable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			lastError := "rpc deadline exceeded"
			if tc.definiteFail {
				lastError = "snapshot creation failed"
			}
			patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
				return &pausesnap.Record{SnapshotID: "snapshot", Status: pausesnap.StatusFailed, LastError: lastError, NodeID: "worker", NodeIP: "old-address"}, nil
			})
			patches.ApplyFunc(localcache.GetNode, func(id string) (*node.Node, bool) {
				require.Equal(t, "worker", id)
				return &node.Node{IP: "current-address", Healthy: true}, !tc.noNode
			})
			patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
			probed := false
			patches.ApplyFunc(cubelet.List, func(_ context.Context, address string, req *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
				require.False(t, probed)
				probed = true
				wantAddress := "current-address"
				if tc.noNode {
					wantAddress = "old-address"
				}
				require.Equal(t, wantAddress, address)
				require.Equal(t, sandboxID, req.GetId())
				if tc.probeError {
					return nil, errors.New("probe unavailable")
				}
				if tc.missing {
					return &cubebox.ListCubeSandboxResponse{}, nil
				}
				container := &cubebox.Container{Id: sandboxID, State: tc.state, RestartStats: &cubebox.RestartStats{RestartState: tc.restartState}}
				return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{Id: sandboxID, Containers: []*cubebox.Container{container}}}}, nil
			})
			deleted := false
			patches.ApplyFunc(pausesnap.Delete, func(_ context.Context, id string) error {
				require.Equal(t, "snapshot", id)
				deleted = true
				if tc.deleteError {
					return errors.New("DB unavailable")
				}
				return nil
			})
			ret := resumeFromPauseSnapshot(t.Context(), &types.UpdateRequest{SandboxID: sandboxID}, "fallback-address").Ret
			wantCode := int(errorcode.ErrorCode_MasterParamsError)
			if tc.wantRunning {
				wantCode = alreadyRunning
				require.Equal(t, "sandbox sandbox is already running", ret.RetMsg)
			}
			require.Equal(t, wantCode, ret.RetCode)
			require.Equal(t, tc.wantReason, ret.RetReason)
			require.Equal(t, !tc.definiteFail, probed)
			require.Equal(t, tc.wantDelete, deleted)
		})
	}
}

// A resume that lost the race to another resume finds no pause binding. If
// Cubelet reports the sandbox RUNNING the outcome is "already running"
// (TaskStateInvalid), not a hard params error.
func TestResumeWithoutBindingReportsAlreadyRunning(t *testing.T) {
	cases := []struct {
		name     string
		state    cubebox.ContainerState
		listErr  error
		wantCode int
		wantMsg  string
	}{
		{"running", cubebox.ContainerState_CONTAINER_RUNNING, nil,
			int(errorcode.MasterCode(cubeleterrorcode.ErrorCode_TaskStateInvalid)), "is already running"},
		{"paused", cubebox.ContainerState_CONTAINER_PAUSED, nil,
			int(errorcode.ErrorCode_MasterParamsError), "no pause snapshot"},
		{"cubelet error", cubebox.ContainerState_CONTAINER_RUNNING, errors.New("cubelet down"),
			int(errorcode.ErrorCode_MasterParamsError), "no pause snapshot"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const sandboxID = "sb-resume-race"
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
				return nil, pausesnap.ErrNotFound
			})
			origGet := getSandboxProxyMapFn
			t.Cleanup(func() { getSandboxProxyMapFn = origGet })
			getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
				return &proxytypes.SandboxProxyMap{SandboxID: sandboxID, HostIP: "10.0.0.1"}, true
			}
			patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP + ":50051" })
			patches.ApplyFunc(cubelet.List, func(_ context.Context, addr string, _ *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
				require.Equal(t, "10.0.0.1:50051", addr)
				if tc.listErr != nil {
					return nil, tc.listErr
				}
				return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
					Id:         sandboxID,
					Containers: []*cubebox.Container{{Id: sandboxID, State: tc.state}},
				}}}, nil
			})

			rsp := resumeFromPauseSnapshot(context.Background(),
				&types.UpdateRequest{SandboxID: sandboxID, Action: "resume"}, "10.0.0.1")
			require.Equal(t, tc.wantCode, rsp.Ret.RetCode)
			require.Contains(t, rsp.Ret.RetMsg, tc.wantMsg)
			if tc.wantCode == int(errorcode.ErrorCode_MasterParamsError) {
				require.Equal(t, resumeUnrecoverable, rsp.Ret.RetReason)
			}
		})
	}
}

// On a multi-replica CubeMaster the losing resume can hold a process-local
// host that still names the pre-pause node while the winner resumed the
// sandbox on another node. The shared proxy map names the new node, so the
// sandbox is found RUNNING there, reported as already running, and this
// replica's cache is corrected.
func TestResumeWithoutBindingFindsSandboxResumedOnAnotherNode(t *testing.T) {
	const sandboxID = "sb-resume-race-cross"
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return nil, pausesnap.ErrNotFound
	})
	origGet := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGet })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return &proxytypes.SandboxProxyMap{SandboxID: sandboxID, HostIP: "10.0.0.2"}, true
	}
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostIP: "10.0.0.1"})

	var probed []string
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(cubelet.List, func(_ context.Context, addr string, _ *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		probed = append(probed, addr)
		if addr != "10.0.0.2" {
			return &cubebox.ListCubeSandboxResponse{}, nil
		}
		return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
			Id:         sandboxID,
			Containers: []*cubebox.Container{{Id: sandboxID, State: cubebox.ContainerState_CONTAINER_RUNNING}},
		}}}, nil
	})

	rsp := resumeFromPauseSnapshot(context.Background(),
		&types.UpdateRequest{SandboxID: sandboxID, Action: "resume"}, "10.0.0.1")
	require.Equal(t, int(errorcode.MasterCode(cubeleterrorcode.ErrorCode_TaskStateInvalid)), rsp.Ret.RetCode)
	require.Contains(t, rsp.Ret.RetMsg, "is already running")
	require.Equal(t, []string{"10.0.0.1", "10.0.0.2"}, probed)
	require.Equal(t, "10.0.0.2", localcache.GetSandboxCache(sandboxID).HostIP)
}
