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
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/restoreplace"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/task"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/admission"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"
)

func TestReconcileResumingPreservesDispatchDuringRollback(t *testing.T) {
	for _, sameNode := range []bool{true, false} {
		t.Run(fmt.Sprintf("same-node=%t", sameNode), func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(":memory:"))
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			require.NoError(t, db.AutoMigrate(&dbmodels.PauseSnapshotRecord{}))
			pausesnap.Init(db)
			t.Cleanup(func() { pausesnap.Init(nil) })
			id := "rollback-reconcile"
			require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{
				SandboxID: id, SnapshotID: "snap", Status: pausesnap.StatusReady,
				NodeID: "origin", NodeIP: "10.0.0.1", Backend: "jfs", RemoteStatus: "ready",
			}).Error)
			targetID, targetIP := "origin", "10.0.0.1"
			if !sameNode {
				targetID, targetIP = "target", "10.0.0.2"
			}
			marker, err := pausesnap.BeginResume(t.Context(), id, "snap", targetID, targetIP, "resume-request")
			require.NoError(t, err)
			rec, err := pausesnap.GetBySandbox(t.Context(), id)
			require.NoError(t, err)
			st, err := status.New(codes.Unavailable, "cleanup pending").WithDetails(&cubeleterrorcode.Ret{
				RetCode: cubeleterrorcode.ErrorCode_ResumeRollbackPending, RetMsg: "cleanup pending",
			})
			require.NoError(t, err)
			p := gomonkey.NewPatches()
			t.Cleanup(p.Reset)
			p.ApplyFunc(localcache.ResolveNodeIP, func(_, fallback string) string { return fallback })
			p.ApplyFunc(cubelet.List, func(_ context.Context, addr string, req *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
				require.Equal(t, cubelet.GetCubeletAddr(targetIP), addr)
				require.Equal(t, id, req.GetId())
				return nil, status.FromProto(st.Proto()).Err()
			})
			rsp := &types.Res{Ret: &types.Ret{}}
			doneRsp, mayRedispatch := reconcileResuming(t.Context(), rsp, &types.UpdateRequest{SandboxID: id}, rec)
			require.Same(t, rsp, doneRsp, "return the pending response before placement can run")
			require.False(t, mayRedispatch)
			require.Equal(t, int(cubeleterrorcode.ErrorCode_ResumeRollbackPending), rsp.Ret.RetCode)
			stored, err := pausesnap.GetBySandbox(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, pausesnap.StatusResuming, stored.Status)
			require.Equal(t, marker, stored.LastError, "retain the original target and attempt")
		})
	}
}

func TestPauseStaleRepairSkipsResumeClaim(t *testing.T) {
	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFuncReturn(pausesnap.GetBySandbox, &pausesnap.Record{SandboxID: "s", SnapshotID: "snap", NodeIP: "127.0.0.1", Status: "RESUMING"}, nil)
	p.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		t.Fatal("an in-flight resume is not a stale READY binding")
		return nil, nil
	})
	rsp, done := reconcileExistingPauseBindingBeforePause(t.Context(), &types.UpdateRequest{RequestID: "request", SandboxID: "s"}, "127.0.0.1")
	require.Nil(t, rsp)
	require.False(t, done)
}

func TestResumeRollbackPreventsCapacityRedispatch(t *testing.T) {
	rsp := &cubebox.RunCubeSandboxResponse{
		Ret:     &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Conflict},
		ExtInfo: map[string][]byte{cubebox.ExtResumeCapacityRejected: []byte("true")},
	}
	require.True(t, resumeCapacityRejected(rsp))
	rsp.ExtInfo[cubebox.ExtResumeRollbackPending] = []byte("true")
	require.False(t, resumeCapacityRejected(rsp))
	delete(rsp.ExtInfo, cubebox.ExtResumeRollbackPending)
	rsp.Ret.RetCode = cubeleterrorcode.ErrorCode_ResumeRollbackPending
	require.False(t, resumeCapacityRejected(rsp))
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
	for _, scenario := range []string{"not-dispatched", "rejected-by-cubelet", "lost-reply", "publish-failed", "pending-retry", "pending-original"} {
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
				if scenario == "pending-retry" {
					return &cubebox.RunCubeSandboxResponse{RequestID: req.RequestID, Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_ResumeRollbackPending}}, nil
				}
				if scenario == "pending-original" {
					return &cubebox.RunCubeSandboxResponse{
						RequestID: req.RequestID, Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_CreateStorageFailed},
						ExtInfo: map[string][]byte{cubebox.ExtResumeRollbackPending: []byte("true")},
					}, nil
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
				if i == 0 && scenario == "pending-original" {
					require.Equal(t, int(cubeleterrorcode.ErrorCode_CreateStorageFailed), rsp.Ret.RetCode)
				}
				if i == 0 && scenario == "pending-retry" {
					require.Equal(t, int(cubeleterrorcode.ErrorCode_ResumeRollbackPending), rsp.Ret.RetCode)
				}
				if i == 1 && (scenario == "lost-reply" || scenario == "publish-failed") {
					require.Equal(t, int(errorcode.ErrorCode_MasterUnavailable), rsp.Ret.RetCode)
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
	require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{SandboxID: id, SnapshotID: snap, Status: pausesnap.StatusReady, NodeID: "node-a", NodeIP: "10.0.0.1", Backend: "jfs", RemoteStatus: "ready"}).Error)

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

func TestResumeCancellationAtVolumeDispatch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		beforeSend  bool
		failRelease bool
		wantStatus  string
		wantPending int64
	}{
		{"after marker before send", true, false, pausesnap.StatusReady, 0},
		{"release failed", true, true, pausesnap.StatusResuming, 1},
		{"after send", false, false, pausesnap.StatusResuming, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			db, id, _ := newGuardedCreateFixture(t, patches)
			rec := dbmodels.PauseSnapshotRecord{
				SandboxID: "sb", SnapshotID: "snap", Status: pausesnap.StatusReady,
				NodeID: "n", NodeIP: "127.0.0.1", Backend: "xfs", PluginVolumeIDs: `["shared"]`,
			}
			require.NoError(t, db.AutoMigrate(&rec))
			require.NoError(t, db.Create(&rec).Error)
			pausesnap.Init(db)
			defer pausesnap.Init(nil)
			patches.ApplyFuncReturn(sandboxspec.Get, nil, sandboxspec.ErrSandboxSpecNotFound)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var row dbmodels.VolumeRecord
			if tc.failRelease {
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:fail-release", func(tx *gorm.DB) {
					if ctx.Err() != nil && tx.Statement.Table == row.TableName() {
						tx.AddError(errors.New("internal database detail"))
					}
				}))
			}
			if tc.beforeSend {
				require.NoError(t, db.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("test:cancel-after-resume", func(tx *gorm.DB) {
					if tx.Statement.Table == rec.TableName() && tx.RowsAffected == 1 {
						cancel()
					}
				}))
			}
			sent := false
			patches.ApplyFunc(cubelet.CreatePrepared, func(ctx context.Context, _ string, _ *cubebox.RunCubeSandboxRequest, admit func() error) (*cubebox.RunCubeSandboxResponse, error) {
				if err := admit(); err != nil {
					return nil, err
				}
				sent = true
				if !tc.beforeSend {
					cancel()
				}
				return nil, ctx.Err()
			})

			req := &types.UpdateRequest{SandboxID: rec.SandboxID, RequestID: "client", Action: "resume", InstanceType: "cubebox"}
			rsp := resumeFromPauseSnapshot(ctx, req, rec.NodeIP)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			if tc.failRelease {
				require.Equal(t, int(errorcode.ErrorCode_DBError), rsp.Ret.RetCode)
				require.NotContains(t, rsp.Ret.RetMsg, "internal database detail")
			} else {
				require.Equal(t, int(errorcode.ErrorCode_ReqCubeAPIFailed), rsp.Ret.RetCode)
			}
			require.NoError(t, db.First(&row, id).Error)
			require.Equal(t, tc.wantPending, row.InFlightCreates)
			stored, err := pausesnap.GetBySandbox(t.Context(), rec.SandboxID)
			require.NoError(t, err)
			require.Equal(t, tc.wantStatus, stored.Status)
			require.Equal(t, !tc.beforeSend, sent)
		})
	}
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
	t.Cleanup(localcache.ResetRouteBreakerForTest())
	// This fixture has no shared route; keep the normal placement path.
	patches.ApplyFunc(localcache.GetSandboxProxyMap, func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return nil, false
	})
	patches.ApplyFunc(localcache.ProxyRouteGone, func(context.Context, string) bool { return true })
	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{SnapshotID: "snap-shared", Status: "READY", NodeIP: "127.0.0.1", Backend: "jfs", RemoteStatus: "ready"}, nil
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
		{"sandbox sb-1 is not running", true},
		{"task pause failed: oom", false},
		{"", false},
	} {
		require.Equal(t, tc.want, isPauseBusyReject(tc.msg), tc.msg)
	}
	require.True(t, rejectUserCubeMasterAnnotation(idleAnnoPolicyID))
	require.True(t, rejectUserCubeMasterAnnotation(idleAnnoTimeoutSeconds))
	require.True(t, rejectUserCubeMasterAnnotation(idleAnnoNodeID))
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
		`Others("Other: update sandbox failed:sandbox pause forbidding, terminate exec tasks first")`, false)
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

	finalizePauseCubeletFailure(context.Background(), "sb-2", "snap-2", "rootfs commit failed", false)
	require.Empty(t, aborted)
	require.Equal(t, []string{"sb-2/snap-2"}, failed)
}

func TestFinalizePauseCubeletFailureRolledBackAborts(t *testing.T) {
	var aborted, failed []string
	patches := gomonkey.ApplyFunc(pausesnap.Abort, func(_ context.Context, sandboxID, snapshotID string) {
		aborted = append(aborted, sandboxID+"/"+snapshotID)
	})
	defer patches.Reset()
	patches.ApplyFunc(pausesnap.MarkFailed, func(_ context.Context, sandboxID, snapshotID, _ string) {
		failed = append(failed, sandboxID+"/"+snapshotID)
	})

	finalizePauseCubeletFailure(context.Background(), "sb-3", "snap-3", "failed to create pause rootfs snapshot", true)
	require.Equal(t, []string{"sb-3/snap-3"}, aborted)
	require.Empty(t, failed)
	require.True(t, isPauseRolledBack(map[string][]byte{cubebox.ExtPauseRolledBack: []byte("true")}))
	require.False(t, isPauseRolledBack(nil))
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
	require.True(t, pauseNeedsRemoteStatusWatch("cubestor"))
	require.False(t, pauseNeedsRemoteStatusWatch("s3"), "removed backend is no longer polled")
	require.False(t, pauseNeedsRemoteStatusWatch("xfs"))
	require.False(t, pauseNeedsRemoteStatusWatch(""))
}

func TestPausePackageNodes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, originID, record, targetID, target, backend, origin, pkg string
	}{
		{"same node", "", "10.0.0.1", "", "10.0.0.1", "jfs", "", "10.0.0.1"},
		{"same node after IP change", "node-1", "10.0.0.1", "node-1", "10.0.0.2", "xfs", "", "10.0.0.2"},
		{"blank origin", "", " ", "", "10.0.0.1", "jfs", "", "10.0.0.1"},
		{"cross node xfs", "node-2", " 10.0.0.2 ", "node-1", "10.0.0.1", "xfs", "10.0.0.2", "10.0.0.2"},
		{"cross node jfs", "node-2", "10.0.0.2", "node-1", "10.0.0.1", "jfs", "10.0.0.2", "10.0.0.1"},
		{"cross node juicefs", "node-2", "10.0.0.2", "node-1", "10.0.0.1", "juicefs", "10.0.0.2", "10.0.0.1"},
		{"cross node cubestor", "node-2", "10.0.0.2", "node-1", "10.0.0.1", "cubestor", "10.0.0.2", "10.0.0.1"},
	} {
		origin, pkg := pausePackageNodes(tc.originID, tc.record, tc.targetID, tc.target, tc.backend)
		require.Equal(t, tc.origin, origin, tc.name)
		require.Equal(t, tc.pkg, pkg, tc.name)
	}
}

func TestReconcileResumingSameNodeAfterIPChange(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"))
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&dbmodels.PauseSnapshotRecord{}))
	pausesnap.Init(db)
	t.Cleanup(func() { pausesnap.Init(nil) })

	const id, snap = "sb-ip-change", "snap-ip-change"
	require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{
		SandboxID:  id,
		SnapshotID: snap,
		Status:     pausesnap.StatusReady,
		NodeID:     "node-1",
		NodeIP:     "10.0.0.1",
		Backend:    "xfs",
	}).Error)
	marker, err := pausesnap.BeginResume(t.Context(), id, snap, "node-1", "10.0.0.1", "req-1")
	require.NoError(t, err)

	// Simulate a Record loaded before node-1 registered its new IP 10.0.0.2.
	rec := &pausesnap.Record{
		SandboxID:  id,
		SnapshotID: snap,
		NodeID:     "node-1",
		NodeIP:     "10.0.0.1",
		Status:     pausesnap.StatusResuming,
		LastError:  marker,
		Backend:    "xfs",
	}

	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(localcache.ResolveNodeIP, func(nodeID, fallback string) string {
		if nodeID == "node-1" {
			return "10.0.0.2"
		}
		return fallback
	})
	var probedIP string
	p.ApplyFunc(probeCubeletSandboxItem, func(_ context.Context, ip, _ string) (*cubebox.CubeSandbox, *cubebox.Container, error) {
		probedIP = ip
		return &cubebox.CubeSandbox{Id: id}, &cubebox.Container{Id: id, State: cubebox.ContainerState_CONTAINER_PAUSED}, nil
	})

	rsp := &types.Res{Ret: &types.Ret{}}
	doneRsp, ok := reconcileResuming(t.Context(), rsp, &types.UpdateRequest{SandboxID: id}, rec)
	require.Nil(t, doneRsp)
	require.True(t, ok, "same-node PAUSED container after IP change must revert RESUMING -> READY")
	require.Equal(t, "10.0.0.2", probedIP)
	require.Equal(t, pausesnap.StatusReady, rec.Status)

	stored, err := pausesnap.GetBySandbox(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, pausesnap.StatusReady, stored.Status)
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

func TestUpdateRejectsBlankDistributionScope(t *testing.T) {
	t.Parallel()
	rsp := Update(context.Background(), &types.UpdateRequest{
		SandboxID:         "sbx-1",
		InstanceType:      "cubebox",
		Action:            "resume",
		DistributionScope: []string{"node-a", "   "},
	})
	require.Equal(t, int(errorcode.ErrorCode_MasterParamsError), rsp.Ret.RetCode)
	require.Contains(t, rsp.Ret.RetMsg, "distribution_scope")
}

func TestPauseResumePlacementUsesFrozenMachineTypeAfterOriginRemoved(t *testing.T) {
	restore := localcache.ResetNodeCacheForTest()
	t.Cleanup(restore)
	localcache.SetNodeForTest(&node.Node{
		InsID:      "node-b",
		IP:         "10.0.0.2",
		Healthy:    true,
		NodeLabels: map[string]string{constants.LabelMachineType: "intel-k66"},
		HostFacts: &nodemeta.HostFacts{
			CPUIDHash:         "sha256:cpu",
			HostKernelRelease: "6.6.2",
		},
	})
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(scheduler.Select, func(*selctx.SelectorCtx) (*node.Node, error) {
		return &node.Node{InsID: "node-b", IP: "10.0.0.2", Healthy: true}, nil
	})

	rec := &pausesnap.Record{
		SnapshotID:          "snap-1",
		Backend:             constants.SnapshotBackendCubestor,
		RemoteStatus:        constants.RemoteStatusReady,
		NodeID:              "node-a",
		NodeIP:              "10.0.0.1",
		OriginHostFactsJSON: `{"cpuid_hash":"sha256:cpu","host_kernel_release":"6.6.1"}`,
		OriginMachineType:   "intel-k66",
	}
	in := pauseResumePlacementInput(rec, "cubebox", nil, nil)
	require.Equal(t, "intel-k66", in.SourceMachineType)
	got, err := resumePlacement(context.Background(), in)
	require.NoError(t, err)
	require.True(t, got.CrossNode)
	require.Equal(t, "node-b", got.NodeID)
	require.Equal(t, "10.0.0.2", got.NodeIP)

	// Without the frozen label the origin is gone and only the strict kernel
	// match remains, so the newer-kernel peer must be rejected.
	rec.OriginMachineType = ""
	_, err = resumePlacement(context.Background(), pauseResumePlacementInput(rec, "cubebox", nil, nil))
	require.ErrorContains(t, err, "cpuid_hash/kernel match")
}

func TestPauseResumePlacementInputPinsHostMount(t *testing.T) {
	t.Parallel()
	rec := &pausesnap.Record{
		SnapshotID:   "snap-1",
		Backend:      "jfs",
		RemoteStatus: "ready",
		NodeID:       "node-a",
		NodeIP:       "10.0.0.1",
	}
	got := pauseResumePlacementInput(rec, "cubebox", &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			AnnotationHostDirMount: `[{"hostPath":"/data/shared/a","mountPath":"/mnt"}]`,
		},
	}, []string{"node-b"})
	if !got.PinToOrigin {
		t.Fatal("host-mount spec must pin resume to origin")
	}
	require.Equal(t, []string{"node-b"}, got.RequestedScope)
	plain := pauseResumePlacementInput(rec, "cubebox", &types.CreateCubeSandboxReq{}, nil)
	if plain.PinToOrigin {
		t.Fatal("spec without host-mount must not pin")
	}
	require.Nil(t, plain.RequestedScope)
	missing := pauseResumePlacementInput(rec, "cubebox", nil, []string{})
	if missing.PinToOrigin {
		t.Fatal("missing spec must not pin")
	}
	require.Nil(t, missing.RequestedScope)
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
	got, err := resumePlacement(context.Background(), pauseResumePlacementInput(rec, "cubebox", nil, nil))
	require.NoError(t, err)
	require.Equal(t, "node-a", got.NodeID)
	require.Equal(t, "10.0.0.1", got.NodeIP)
	require.False(t, got.CrossNode)

	// Explicit scope matching origin node ID or IP is permitted without Decide.
	got, err = resumePlacement(context.Background(), pauseResumePlacementInput(rec, "cubebox", nil, []string{"10.0.0.1"}))
	require.NoError(t, err)
	require.Equal(t, "node-a", got.NodeID)
	require.False(t, got.CrossNode)

	// Explicit scope matching live resolved IP/ID in localcache (e.g. after node
	// IP change or missing identifier in pause record) is permitted.
	const liveNodeID = "node-live-ip-test"
	patches := gomonkey.ApplyFunc(localcache.ResolveNodeIdentity, func(id, ip string) (string, string) {
		if id == liveNodeID || ip == "10.99.0.2" {
			return liveNodeID, "10.99.0.2"
		}
		return id, ip
	})
	defer patches.Reset()
	liveRec := &pausesnap.Record{
		SnapshotID: "snap-live",
		Backend:    "xfs",
		NodeID:     liveNodeID,
		NodeIP:     "10.99.0.1", // stale IP in pause record
	}
	got, err = resumePlacement(context.Background(), pauseResumePlacementInput(liveRec, "cubebox", nil, []string{"10.99.0.2"}))
	require.NoError(t, err)
	require.Equal(t, liveNodeID, got.NodeID)
	require.False(t, got.CrossNode)

	// Stale pre-change IP in the pause record must not falsely match once live IP changed.
	_, err = resumePlacement(context.Background(), pauseResumePlacementInput(liveRec, "cubebox", nil, []string{"10.99.0.1"}))
	require.Error(t, err)
	require.ErrorIs(t, err, restoreplace.ErrScopeUnsatisfiable)

	// Explicit scope matching live resolved NodeID when pause record only had NodeIP is permitted.
	ipOnlyRec := &pausesnap.Record{
		SnapshotID: "snap-ip-only",
		Backend:    "xfs",
		NodeIP:     "10.99.0.2",
	}
	got, err = resumePlacement(context.Background(), pauseResumePlacementInput(ipOnlyRec, "cubebox", nil, []string{liveNodeID}))
	require.NoError(t, err)
	require.False(t, got.CrossNode)

	// Explicit scope excluding origin must fail with ErrScopeUnsatisfiable.
	_, err = resumePlacement(context.Background(), pauseResumePlacementInput(rec, "cubebox", nil, []string{"node-b"}))
	require.Error(t, err)
	require.ErrorIs(t, err, restoreplace.ErrScopeUnsatisfiable)
	require.Contains(t, err.Error(), "pinned to origin node")

	// Blank-only scope passed directly without Update validation must fail closed, not fail open.
	_, err = resumePlacement(context.Background(), pauseResumePlacementInput(rec, "cubebox", nil, []string{"   "}))
	require.Error(t, err)
	require.ErrorIs(t, err, restoreplace.ErrScopeUnsatisfiable)

	rec.Backend = "jfs"
	rec.RemoteStatus = "inprogress"
	got, err = resumePlacement(context.Background(), pauseResumePlacementInput(rec, "cubebox", nil, nil))
	require.NoError(t, err)
	require.Equal(t, "10.0.0.1", got.NodeIP)
	require.False(t, got.CrossNode)

	_, err = resumePlacement(context.Background(), pauseResumePlacementInput(rec, "cubebox", nil, []string{"10.0.0.2"}))
	require.Error(t, err)
	require.ErrorIs(t, err, restoreplace.ErrScopeUnsatisfiable)
	require.Contains(t, err.Error(), "remote_status=inprogress")

	// Host-mount pinned sandbox must also reject scopes excluding origin.
	rec.RemoteStatus = "ready"
	hostMountReq := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			AnnotationHostDirMount: `[{"hostPath":"/data/shared/a","mountPath":"/mnt"}]`,
		},
	}
	_, err = resumePlacement(context.Background(), pauseResumePlacementInput(rec, "cubebox", hostMountReq, []string{"node-b"}))
	require.Error(t, err)
	require.ErrorIs(t, err, restoreplace.ErrScopeUnsatisfiable)
	require.Contains(t, err.Error(), "host-mount")
}

func TestResumePlacementCallsDecideWhenS3Ready(t *testing.T) {
	orig := decidePauseResumePlacementFn
	t.Cleanup(func() { decidePauseResumePlacementFn = orig })
	called := false
	var gotScope []string
	decidePauseResumePlacementFn = func(ctx context.Context, in restoreplace.Input) (*restoreplace.Placement, error) {
		called = true
		gotScope = append([]string(nil), in.RequestedScope...)
		return &restoreplace.Placement{NodeID: "node-b", NodeIP: "10.0.0.2", CrossNode: true}, nil
	}

	got, err := resumePlacement(context.Background(), pauseResumePlacementInput(&pausesnap.Record{
		SnapshotID:   "snap-1",
		Backend:      "jfs",
		RemoteStatus: "ready",
		NodeID:       "node-a",
		NodeIP:       "10.0.0.1",
	}, "cubebox", nil, []string{"node-b", "10.0.0.2"}))
	require.NoError(t, err)
	require.True(t, called)
	require.Equal(t, []string{"node-b", "10.0.0.2"}, gotScope)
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

func newPauseSnapTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"))
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&dbmodels.PauseSnapshotRecord{}))
	pausesnap.Init(db)
	t.Cleanup(func() { pausesnap.Init(nil) })
	return db
}

func TestPauseCompleteRetryAndKeepCreatingOnDBFailure(t *testing.T) {
	for _, tc := range []struct {
		name         string
		failAttempts int
		wantCode     int
		wantStatus   string
	}{
		{name: "transient db error recovers on retry", failAttempts: 1, wantCode: int(errorcode.ErrorCode_Success), wantStatus: pausesnap.StatusReady},
		{name: "persistent db error keeps CREATING instead of FAILED", failAttempts: 10, wantCode: int(errorcode.ErrorCode_DBError), wantStatus: pausesnap.StatusCreating},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newPauseSnapTestDB(t)
			patches := gomonkey.NewPatches()
			defer patches.Reset()

			patches.ApplyFuncReturn(sandboxspec.Get, &types.CreateCubeSandboxReq{Backend: "cubestor"}, nil)
			patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
			patches.ApplyFunc(cubelet.UpdateWithTimeout, func(context.Context, string, *cubebox.UpdateCubeSandboxRequest, time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
				return &cubebox.UpdateCubeSandboxResponse{
					Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success},
				}, nil
			})
			patches.ApplyFunc(releasePausedSandboxRoute, func(context.Context, string, string, string) {})

			attempts := 0
			require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:fail-complete", func(tx *gorm.DB) {
				if tx.Statement.Table != constants.PauseSnapshotTableName {
					return
				}
				attempts++
				if attempts <= tc.failAttempts {
					tx.AddError(errors.New("Error 1053: Server shutdown in progress"))
				}
			}))

			rsp := pauseSandbox(t.Context(), &types.UpdateRequest{
				RequestID:    "req-pause",
				SandboxID:    "sb-meta-fail",
				Action:       "pause",
				InstanceType: "cubebox",
			}, "node-1", "10.0.0.1")
			require.Equal(t, tc.wantCode, rsp.Ret.RetCode)

			rec, err := pausesnap.GetBySandbox(t.Context(), "sb-meta-fail")
			require.NoError(t, err)
			require.Equal(t, tc.wantStatus, rec.Status)
		})
	}
}

func TestPauseReconcilesPendingCreatingBinding(t *testing.T) {
	t.Run("paused with matching snap completes idempotently without new Update RPC", func(t *testing.T) {
		db := newPauseSnapTestDB(t)
		require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{
			SandboxID: "sb-idem", SnapshotID: "snap-idem", Status: pausesnap.StatusCreating,
			NodeID: "node-1", NodeIP: "10.0.0.1", InstanceType: "cubebox", Backend: "cubestor", RemoteStatus: constants.RemoteStatusPending,
		}).Error)

		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetNode, func(id string) (*node.Node, bool) {
			return &node.Node{InsID: id, IP: "10.0.0.1", Healthy: true}, true
		})
		patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
		patches.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
			return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
				Id:         "sb-idem",
				Labels:     map[string]string{constants.CubeAnnotationPauseSnapshotID: "snap-idem"},
				Containers: []*cubebox.Container{{Id: "sb-idem", State: cubebox.ContainerState_CONTAINER_PAUSED}},
			}}}, nil
		})
		patches.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
			return &types.CreateCubeSandboxReq{Backend: "cubestor", Volumes: []*types.Volume{{Name: "vol-1"}}}, nil
		})
		patches.ApplyFunc(releasePausedSandboxRoute, func(context.Context, string, string, string) {})
		patches.ApplyFunc(cubelet.UpdateWithTimeout, func(context.Context, string, *cubebox.UpdateCubeSandboxRequest, time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
			t.Fatal("idempotent pause reconciliation must not issue a second Update RPC")
			return nil, nil
		})

		rsp := pauseSandbox(t.Context(), &types.UpdateRequest{
			RequestID: "req-retry", SandboxID: "sb-idem", Action: "pause", InstanceType: "cubebox",
		}, "node-1", "10.0.0.1")
		require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)

		rec, err := pausesnap.GetBySandbox(t.Context(), "sb-idem")
		require.NoError(t, err)
		require.Equal(t, pausesnap.StatusReady, rec.Status)
		require.Equal(t, constants.RemoteStatusInProgress, rec.RemoteStatus)
		require.Equal(t, []string{"vol-1"}, rec.PluginVolumeIDs)
	})

	t.Run("running drops stale CREATING and proceeds with fresh pause", func(t *testing.T) {
		db := newPauseSnapTestDB(t)
		require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{
			SandboxID: "sb-run", SnapshotID: "snap-old", Status: pausesnap.StatusCreating,
			NodeID: "node-1", NodeIP: "10.0.0.1", InstanceType: "cubebox", Backend: "xfs",
		}).Error)

		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetNode, func(id string) (*node.Node, bool) {
			return &node.Node{InsID: id, IP: "10.0.0.1", Healthy: true}, true
		})
		patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
		patches.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
			return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
				Id:         "sb-run",
				Containers: []*cubebox.Container{{Id: "sb-run", State: cubebox.ContainerState_CONTAINER_RUNNING}},
			}}}, nil
		})
		patches.ApplyFuncReturn(sandboxspec.Get, &types.CreateCubeSandboxReq{Backend: "xfs"}, nil)
		patches.ApplyFunc(releasePausedSandboxRoute, func(context.Context, string, string, string) {})
		updateCalled := false
		patches.ApplyFunc(cubelet.UpdateWithTimeout, func(context.Context, string, *cubebox.UpdateCubeSandboxRequest, time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
			updateCalled = true
			return &cubebox.UpdateCubeSandboxResponse{
				Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success},
			}, nil
		})

		rsp := pauseSandbox(t.Context(), &types.UpdateRequest{
			RequestID: "req-fresh", SandboxID: "sb-run", Action: "pause", InstanceType: "cubebox",
		}, "node-1", "10.0.0.1")
		require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
		require.True(t, updateCalled)

		rec, err := pausesnap.GetBySandbox(t.Context(), "sb-run")
		require.NoError(t, err)
		require.Equal(t, pausesnap.StatusReady, rec.Status)
		require.NotEqual(t, "snap-old", rec.SnapshotID)
	})

	t.Run("pausing returns Conflict without mutating CREATING", func(t *testing.T) {
		db := newPauseSnapTestDB(t)
		require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{
			SandboxID: "sb-ing", SnapshotID: "snap-ing", Status: pausesnap.StatusCreating,
			NodeID: "node-1", NodeIP: "10.0.0.1", InstanceType: "cubebox", Backend: "xfs",
		}).Error)

		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetNode, func(id string) (*node.Node, bool) {
			return &node.Node{InsID: id, IP: "10.0.0.1", Healthy: true}, true
		})
		patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
		patches.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
			return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
				Id:         "sb-ing",
				Containers: []*cubebox.Container{{Id: "sb-ing", State: cubebox.ContainerState_CONTAINER_PAUSING}},
			}}}, nil
		})

		rsp := pauseSandbox(t.Context(), &types.UpdateRequest{
			RequestID: "req-ing", SandboxID: "sb-ing", Action: "pause", InstanceType: "cubebox",
		}, "node-1", "10.0.0.1")
		require.Equal(t, int(errorcode.ErrorCode_Conflict), rsp.Ret.RetCode)

		rec, err := pausesnap.GetBySandbox(t.Context(), "sb-ing")
		require.NoError(t, err)
		require.Equal(t, pausesnap.StatusCreating, rec.Status)
	})

	t.Run("reconcile complete DB error returns DBError with cannot pause prefix", func(t *testing.T) {
		db := newPauseSnapTestDB(t)
		require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{
			SandboxID: "sb-dberr", SnapshotID: "snap-dberr", Status: pausesnap.StatusCreating,
			NodeID: "node-1", NodeIP: "10.0.0.1", InstanceType: "cubebox", Backend: "cubestor", RemoteStatus: constants.RemoteStatusPending,
		}).Error)
		require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:reconcile-db-err", func(tx *gorm.DB) {
			if tx.Statement.Table == constants.PauseSnapshotTableName {
				tx.AddError(errors.New("Error 1053: Server shutdown in progress"))
			}
		}))

		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetNode, func(id string) (*node.Node, bool) {
			return &node.Node{InsID: id, IP: "10.0.0.1", Healthy: true}, true
		})
		patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
		patches.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
			return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
				Id:         "sb-dberr",
				Labels:     map[string]string{constants.CubeAnnotationPauseSnapshotID: "snap-dberr"},
				Containers: []*cubebox.Container{{Id: "sb-dberr", State: cubebox.ContainerState_CONTAINER_PAUSED}},
			}}}, nil
		})
		patches.ApplyFuncReturn(sandboxspec.Get, &types.CreateCubeSandboxReq{Backend: "cubestor"}, nil)
		patches.ApplyFunc(releasePausedSandboxRoute, func(context.Context, string, string, string) {})

		rsp := pauseSandbox(t.Context(), &types.UpdateRequest{
			RequestID: "req-dberr", SandboxID: "sb-dberr", Action: "pause", InstanceType: "cubebox",
		}, "node-1", "10.0.0.1")
		require.Equal(t, int(errorcode.ErrorCode_DBError), rsp.Ret.RetCode)
		require.Contains(t, rsp.Ret.RetMsg, "cannot pause:")
		require.NotContains(t, rsp.Ret.RetMsg, "cannot resume:")

		rec, err := pausesnap.GetBySandbox(t.Context(), "sb-dberr")
		require.NoError(t, err)
		require.Equal(t, pausesnap.StatusCreating, rec.Status)
	})

	t.Run("initial GetBySandbox DB error returns DBError without allocating snapshot", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
			return nil, errors.New("db connection refused")
		})
		patches.ApplyFunc(pausesnap.Begin, func(context.Context, string, string, string, string, string) (string, error) {
			t.Fatal("Begin must not run when GetBySandbox fails with a DB error")
			return "", nil
		})
		patches.ApplyFunc(cubelet.UpdateWithTimeout, func(context.Context, string, *cubebox.UpdateCubeSandboxRequest, time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
			t.Fatal("UpdateWithTimeout must not run when GetBySandbox fails with a DB error")
			return nil, nil
		})

		rsp := pauseSandbox(t.Context(), &types.UpdateRequest{
			RequestID: "req-get-err", SandboxID: "sb-get-err", Action: "pause", InstanceType: "cubebox",
		}, "node-1", "10.0.0.1")
		require.Equal(t, int(errorcode.ErrorCode_DBError), rsp.Ret.RetCode)
		require.Contains(t, rsp.Ret.RetMsg, "read pause snapshot:")
	})

	t.Run("mismatched PAUSED snap and PauseFailed mark FAILED with cannot pause prefix", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			item *cubebox.CubeSandbox
		}{
			{
				name: "mismatch",
				item: &cubebox.CubeSandbox{
					Id:         "sb-pfail",
					Labels:     map[string]string{constants.CubeAnnotationPauseSnapshotID: "snap-other"},
					Containers: []*cubebox.Container{{Id: "sb-pfail", State: cubebox.ContainerState_CONTAINER_PAUSED}},
				},
			},
			{
				name: "pause failed",
				item: &cubebox.CubeSandbox{
					Id:          "sb-pfail",
					ErrorReason: cubeletPauseFailedReason,
					Containers:  []*cubebox.Container{{Id: "sb-pfail", State: cubebox.ContainerState_CONTAINER_UNKNOWN}},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db := newPauseSnapTestDB(t)
				require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{
					SandboxID: "sb-pfail", SnapshotID: "snap-cur", Status: pausesnap.StatusCreating,
					NodeID: "node-1", NodeIP: "10.0.0.1", InstanceType: "cubebox", Backend: "xfs",
				}).Error)

				patches := gomonkey.NewPatches()
				defer patches.Reset()
				patches.ApplyFunc(localcache.GetNode, func(id string) (*node.Node, bool) {
					return &node.Node{InsID: id, IP: "10.0.0.1", Healthy: true}, true
				})
				patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
				patches.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
					return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{tc.item}}, nil
				})

				rsp := pauseSandbox(t.Context(), &types.UpdateRequest{
					RequestID: "req-pfail", SandboxID: "sb-pfail", Action: "pause", InstanceType: "cubebox",
				}, "node-1", "10.0.0.1")
				require.Equal(t, int(errorcode.ErrorCode_MasterParamsError), rsp.Ret.RetCode)
				require.Contains(t, rsp.Ret.RetMsg, "cannot pause:")
				require.NotContains(t, rsp.Ret.RetMsg, "cannot resume:")

				rec, err := pausesnap.GetBySandbox(t.Context(), "sb-pfail")
				require.NoError(t, err)
				require.Equal(t, pausesnap.StatusFailed, rec.Status)
			})
		}
	})
}

func TestPauseRPCUnknownOutcomeKeepsCreating(t *testing.T) {
	cases := []struct {
		name    string
		cubeRsp *cubebox.UpdateCubeSandboxResponse
		rpcErr  error
	}{
		{"timeout", nil, context.DeadlineExceeded},
		{"transport error", nil, errors.New("connection reset by peer")},
		{"nil response", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			newPauseSnapTestDB(t)
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFuncReturn(sandboxspec.Get, &types.CreateCubeSandboxReq{Backend: "xfs"}, nil)
			patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
			patches.ApplyFunc(cubelet.UpdateWithTimeout, func(context.Context, string, *cubebox.UpdateCubeSandboxRequest, time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
				return tc.cubeRsp, tc.rpcErr
			})

			rsp := pauseSandbox(t.Context(), &types.UpdateRequest{
				RequestID: "req-unk", SandboxID: "sb-unk", Action: "pause", InstanceType: "cubebox",
			}, "node-1", "10.0.0.1")
			require.Equal(t, int(errorcode.ErrorCode_ReqCubeAPIFailed), rsp.Ret.RetCode)

			rec, err := pausesnap.GetBySandbox(t.Context(), "sb-unk")
			require.NoError(t, err)
			require.Equal(t, pausesnap.StatusCreating, rec.Status)
		})
	}
}

func TestPauseExpectedSnapshotIDIsReconcileOnly(t *testing.T) {
	t.Run("missing binding returns Conflict without starting new pause", func(t *testing.T) {
		newPauseSnapTestDB(t)
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(pausesnap.Begin, func(context.Context, string, string, string, string, string) (string, error) {
			t.Fatal("Begin must not run when expected_pause_snapshot_id is missing")
			return "", nil
		})
		patches.ApplyFunc(cubelet.UpdateWithTimeout, func(context.Context, string, *cubebox.UpdateCubeSandboxRequest, time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
			t.Fatal("UpdateWithTimeout must not run when expected_pause_snapshot_id is missing")
			return nil, nil
		})

		rsp := pauseSandbox(t.Context(), &types.UpdateRequest{
			RequestID: "req-exp-miss", SandboxID: "sb-exp-miss", Action: "pause", InstanceType: "cubebox",
			ExpectedPauseSnapshotID: "snap-old",
		}, "node-1", "10.0.0.1")
		require.Equal(t, int(errorcode.ErrorCode_Conflict), rsp.Ret.RetCode)
	})

	t.Run("mismatched snapshot ID returns Conflict without starting new pause", func(t *testing.T) {
		db := newPauseSnapTestDB(t)
		require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{
			SandboxID: "sb-exp-diff", SnapshotID: "snap-new", Status: pausesnap.StatusCreating,
			NodeID: "node-1", NodeIP: "10.0.0.1", InstanceType: "cubebox", Backend: "xfs",
		}).Error)
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(pausesnap.Begin, func(context.Context, string, string, string, string, string) (string, error) {
			t.Fatal("Begin must not run on snapshot mismatch")
			return "", nil
		})

		rsp := pauseSandbox(t.Context(), &types.UpdateRequest{
			RequestID: "req-exp-diff", SandboxID: "sb-exp-diff", Action: "pause", InstanceType: "cubebox",
			ExpectedPauseSnapshotID: "snap-old",
		}, "node-1", "10.0.0.1")
		require.Equal(t, int(errorcode.ErrorCode_Conflict), rsp.Ret.RetCode)
	})

	t.Run("already READY returns Success without touching binding", func(t *testing.T) {
		db := newPauseSnapTestDB(t)
		require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{
			SandboxID: "sb-exp-ready", SnapshotID: "snap-r", Status: pausesnap.StatusReady,
			NodeID: "node-1", NodeIP: "10.0.0.1", InstanceType: "cubebox", Backend: "xfs",
		}).Error)
		rsp := pauseSandbox(t.Context(), &types.UpdateRequest{
			RequestID: "req-exp-ready", SandboxID: "sb-exp-ready", Action: "pause", InstanceType: "cubebox",
			ExpectedPauseSnapshotID: "snap-r",
		}, "node-1", "10.0.0.1")
		require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
	})

	t.Run("RUNNING sandbox returns Conflict without re-freezing", func(t *testing.T) {
		db := newPauseSnapTestDB(t)
		require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{
			SandboxID: "sb-exp-run", SnapshotID: "snap-run", Status: pausesnap.StatusCreating,
			NodeID: "node-1", NodeIP: "10.0.0.1", InstanceType: "cubebox", Backend: "xfs",
		}).Error)
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetNode, func(id string) (*node.Node, bool) {
			return &node.Node{InsID: id, IP: "10.0.0.1", Healthy: true}, true
		})
		patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
		patches.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
			return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
				Id:         "sb-exp-run",
				Containers: []*cubebox.Container{{Id: "sb-exp-run", State: cubebox.ContainerState_CONTAINER_RUNNING}},
			}}}, nil
		})
		patches.ApplyFunc(cubelet.UpdateWithTimeout, func(context.Context, string, *cubebox.UpdateCubeSandboxRequest, time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
			t.Fatal("UpdateWithTimeout must not re-freeze a running sandbox during reconcile")
			return nil, nil
		})

		rsp := pauseSandbox(t.Context(), &types.UpdateRequest{
			RequestID: "req-exp-run", SandboxID: "sb-exp-run", Action: "pause", InstanceType: "cubebox",
			ExpectedPauseSnapshotID: "snap-run",
		}, "node-1", "10.0.0.1")
		require.Equal(t, int(errorcode.ErrorCode_Conflict), rsp.Ret.RetCode)
	})
}

func TestResumeReconcilesCreatingBinding(t *testing.T) {
	alreadyRunning := int(errorcode.MasterCode(cubeleterrorcode.ErrorCode_TaskStateInvalid))

	t.Run("CREATING with PAUSED matching snap heals to READY and resumes", func(t *testing.T) {
		db := newPauseSnapTestDB(t)
		require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{
			SandboxID: "sb-heal-resume", SnapshotID: "snap-heal", Status: pausesnap.StatusCreating,
			NodeID: "node-1", NodeIP: "10.0.0.1", InstanceType: "cubebox", Backend: "xfs",
		}).Error)

		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetNode, func(id string) (*node.Node, bool) {
			return &node.Node{InsID: id, IP: "10.0.0.1", Healthy: true}, true
		})
		patches.ApplyFunc(localcache.ResolveNodeIP, func(_, fallback string) string { return fallback })
		patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
		patches.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
			return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
				Id:         "sb-heal-resume",
				Labels:     map[string]string{constants.CubeAnnotationPauseSnapshotID: "snap-heal"},
				Containers: []*cubebox.Container{{Id: "sb-heal-resume", State: cubebox.ContainerState_CONTAINER_PAUSED}},
			}}}, nil
		})
		patches.ApplyFuncReturn(sandboxspec.Get, &types.CreateCubeSandboxReq{Backend: "xfs"}, nil)
		patches.ApplyFunc(releasePausedSandboxRoute, func(context.Context, string, string, string) {})
		patches.ApplyFunc(cubelet.CreatePrepared, func(_ context.Context, _ string, req *cubebox.RunCubeSandboxRequest, admit func() error) (*cubebox.RunCubeSandboxResponse, error) {
			if err := admit(); err != nil {
				return nil, err
			}
			return &cubebox.RunCubeSandboxResponse{
				RequestID: req.GetRequestID(),
				SandboxID: "sb-heal-resume",
				SandboxIP: "10.30.0.9",
				Ret:       &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success},
			}, nil
		})
		patches.ApplyFuncReturn(rebaseResumePolicyWithRetry, nil)
		patches.ApplyFuncReturn(refreshProxyMapAfterResume, nil)
		patches.ApplyFunc(syncNodeIdleTimerFromStore, func(context.Context, string, string, string, string) {})
		patches.ApplyFuncReturn(cubeproxy.InvalidateBackendCache, nil)
		origCleanup := cleanupPausePackageAfterResume
		t.Cleanup(func() { cleanupPausePackageAfterResume = origCleanup })
		cleanupPausePackageAfterResume = func(context.Context, string, string, string, string, string) {}

		rsp := resumeFromPauseSnapshot(t.Context(), &types.UpdateRequest{
			RequestID: "req-res", SandboxID: "sb-heal-resume", Action: "resume", InstanceType: "cubebox",
		}, "10.0.0.1")
		require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)

		_, err := pausesnap.GetBySandbox(t.Context(), "sb-heal-resume")
		require.ErrorIs(t, err, pausesnap.ErrNotFound)
	})

	t.Run("CREATING with PAUSED Complete DB error returns DBError without resume_unrecoverable", func(t *testing.T) {
		db := newPauseSnapTestDB(t)
		require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{
			SandboxID: "sb-res-dberr", SnapshotID: "snap-res-dberr", Status: pausesnap.StatusCreating,
			NodeID: "node-1", NodeIP: "10.0.0.1", InstanceType: "cubebox", Backend: "xfs",
		}).Error)
		require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:resume-complete-db-err", func(tx *gorm.DB) {
			if tx.Statement.Table == constants.PauseSnapshotTableName {
				tx.AddError(errors.New("Error 1053: Server shutdown in progress"))
			}
		}))

		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetNode, func(id string) (*node.Node, bool) {
			return &node.Node{InsID: id, IP: "10.0.0.1", Healthy: true}, true
		})
		patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
		patches.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
			return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
				Id:         "sb-res-dberr",
				Labels:     map[string]string{constants.CubeAnnotationPauseSnapshotID: "snap-res-dberr"},
				Containers: []*cubebox.Container{{Id: "sb-res-dberr", State: cubebox.ContainerState_CONTAINER_PAUSED}},
			}}}, nil
		})
		patches.ApplyFuncReturn(sandboxspec.Get, &types.CreateCubeSandboxReq{Backend: "xfs"}, nil)
		patches.ApplyFunc(releasePausedSandboxRoute, func(context.Context, string, string, string) {})

		rsp := resumeFromPauseSnapshot(t.Context(), &types.UpdateRequest{
			RequestID: "req-res-dberr", SandboxID: "sb-res-dberr", Action: "resume", InstanceType: "cubebox",
		}, "10.0.0.1")
		require.Equal(t, int(errorcode.ErrorCode_DBError), rsp.Ret.RetCode)
		require.Empty(t, rsp.Ret.RetReason)
		require.Contains(t, rsp.Ret.RetMsg, "cannot resume:")

		rec, err := pausesnap.GetBySandbox(t.Context(), "sb-res-dberr")
		require.NoError(t, err)
		require.Equal(t, pausesnap.StatusCreating, rec.Status)
	})

	t.Run("legacy FAILED timeout with Cubelet PauseFailed UNKNOWN marks FAILED unrecoverable", func(t *testing.T) {
		db := newPauseSnapTestDB(t)
		require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{
			SandboxID: "sb-legacy-pf", SnapshotID: "snap-legacy-pf", Status: pausesnap.StatusFailed,
			LastError: "pause RPC deadline exceeded",
			NodeID:    "node-1", NodeIP: "10.0.0.1", InstanceType: "cubebox", Backend: "xfs",
		}).Error)

		patches := gomonkey.NewPatches()
		defer patches.Reset()
		patches.ApplyFunc(localcache.GetNode, func(id string) (*node.Node, bool) {
			return &node.Node{InsID: id, IP: "10.0.0.1", Healthy: true}, true
		})
		patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
		patches.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
			return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
				Id:          "sb-legacy-pf",
				ErrorReason: cubeletPauseFailedReason,
				Containers:  []*cubebox.Container{{Id: "sb-legacy-pf", State: cubebox.ContainerState_CONTAINER_UNKNOWN}},
			}}}, nil
		})

		rsp := resumeFromPauseSnapshot(t.Context(), &types.UpdateRequest{
			RequestID: "req-legacy-pf", SandboxID: "sb-legacy-pf", Action: "resume", InstanceType: "cubebox",
		}, "10.0.0.1")
		require.Equal(t, int(errorcode.ErrorCode_MasterParamsError), rsp.Ret.RetCode)
		require.Equal(t, resumeUnrecoverable, rsp.Ret.RetReason)
		require.Contains(t, rsp.Ret.RetMsg, "cannot resume:")

		rec, err := pausesnap.GetBySandbox(t.Context(), "sb-legacy-pf")
		require.NoError(t, err)
		require.Equal(t, pausesnap.StatusFailed, rec.Status)
		require.Contains(t, rec.LastError, "PauseFailed")
	})

	cases := []struct {
		name           string
		item           *cubebox.CubeSandbox
		probeErr       error
		wantCode       int
		wantReason     string
		wantFinalState string // empty means deleted
	}{
		{
			name: "CREATING with RUNNING clears binding and reports already running",
			item: &cubebox.CubeSandbox{
				Id:         "sb-c",
				Containers: []*cubebox.Container{{Id: "sb-c", State: cubebox.ContainerState_CONTAINER_RUNNING}},
			},
			wantCode:       alreadyRunning,
			wantFinalState: "",
		},
		{
			name: "CREATING with mismatched PAUSED snap marks FAILED unrecoverable",
			item: &cubebox.CubeSandbox{
				Id:         "sb-c",
				Labels:     map[string]string{constants.CubeAnnotationPauseSnapshotID: "snap-other"},
				Containers: []*cubebox.Container{{Id: "sb-c", State: cubebox.ContainerState_CONTAINER_PAUSED}},
			},
			wantCode:       int(errorcode.ErrorCode_MasterParamsError),
			wantReason:     resumeUnrecoverable,
			wantFinalState: pausesnap.StatusFailed,
		},
		{
			name: "CREATING with Cubelet PauseFailed UNKNOWN marks FAILED unrecoverable",
			item: &cubebox.CubeSandbox{
				Id:          "sb-c",
				ErrorReason: cubeletPauseFailedReason,
				Containers:  []*cubebox.Container{{Id: "sb-c", State: cubebox.ContainerState_CONTAINER_UNKNOWN}},
			},
			wantCode:       int(errorcode.ErrorCode_MasterParamsError),
			wantReason:     resumeUnrecoverable,
			wantFinalState: pausesnap.StatusFailed,
		},
		{
			name:           "CREATING missing on healthy source marks FAILED unrecoverable",
			item:           nil,
			wantCode:       int(errorcode.ErrorCode_MasterParamsError),
			wantReason:     resumeUnrecoverable,
			wantFinalState: pausesnap.StatusFailed,
		},
		{
			name: "CREATING with PAUSING stays CREATING retryable",
			item: &cubebox.CubeSandbox{
				Id:         "sb-c",
				Containers: []*cubebox.Container{{Id: "sb-c", State: cubebox.ContainerState_CONTAINER_PAUSING}},
			},
			wantCode:       int(errorcode.ErrorCode_MasterParamsError),
			wantReason:     "",
			wantFinalState: pausesnap.StatusCreating,
		},
		{
			name:           "CREATING with probe error stays CREATING retryable",
			probeErr:       errors.New("node restarting"),
			wantCode:       int(errorcode.ErrorCode_MasterParamsError),
			wantReason:     "",
			wantFinalState: pausesnap.StatusCreating,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newPauseSnapTestDB(t)
			require.NoError(t, db.Create(&dbmodels.PauseSnapshotRecord{
				SandboxID: "sb-c", SnapshotID: "snap-c", Status: pausesnap.StatusCreating,
				NodeID: "node-1", NodeIP: "10.0.0.1", InstanceType: "cubebox", Backend: "xfs",
			}).Error)

			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFunc(localcache.GetNode, func(id string) (*node.Node, bool) {
				return &node.Node{InsID: id, IP: "10.0.0.1", Healthy: true}, true
			})
			patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
			patches.ApplyFunc(cubelet.List, func(context.Context, string, *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
				if tc.probeErr != nil {
					return nil, tc.probeErr
				}
				if tc.item == nil {
					return &cubebox.ListCubeSandboxResponse{}, nil
				}
				return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{tc.item}}, nil
			})

			rsp := resumeFromPauseSnapshot(t.Context(), &types.UpdateRequest{
				RequestID: "req-c", SandboxID: "sb-c", Action: "resume", InstanceType: "cubebox",
			}, "10.0.0.1")
			require.Equal(t, tc.wantCode, rsp.Ret.RetCode)
			require.Equal(t, tc.wantReason, rsp.Ret.RetReason)

			rec, err := pausesnap.GetBySandbox(t.Context(), "sb-c")
			if tc.wantFinalState == "" {
				require.ErrorIs(t, err, pausesnap.ErrNotFound)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.wantFinalState, rec.Status)
			}
		})
	}
}
