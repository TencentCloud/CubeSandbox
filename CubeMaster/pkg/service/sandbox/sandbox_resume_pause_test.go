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
	patches.ApplyFunc(cubelet.CreatePrepared, func(ctx context.Context, ep string, req *cubebox.RunCubeSandboxRequest, admit func() error) (*cubebox.RunCubeSandboxResponse, error) {
		require.Equal(t, endpoint, ep)
		require.NotNil(t, admit, "Resume must reserve the volume before dispatch")
		require.NoError(t, admit())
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
		require.Equal(t, "req-resume", req.GetRequestID())
		require.Equal(t, "sb-shared", req.GetSandboxID())
		if req.GetAnnotations()[constants.CubeAnnotationPauseDeleteTombstone] == "true" {
			targetDropCalls++
			require.Equal(t, 1, destroyCalls, "drop the target tombstone only after confirmed cleanup")
		} else {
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
	patches.ApplyFunc(pausesnap.Delete, func(context.Context, string) error {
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
	response.RequestID = "not-this-attempt"
	res = resumeFromPauseSnapshot(ctx, req, "127.0.0.1")
	require.Equal(t, int(errorcode.ErrorCode_Unknown), res.Ret.RetCode)
	response.RequestID = req.RequestID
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

func TestClearStalePauseBindingProbesCurrentAndProxyHosts(t *testing.T) {
	sandboxID := "sb-stale-pause-probe"
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{
			SandboxID:  sandboxID,
			SnapshotID: "snap-stale-failed",
			NodeIP:     "10.0.0.1",
			Status:     pausesnap.StatusFailed,
		}, nil
	})
	deleted := ""
	patches.ApplyFunc(pausesnap.Delete, func(_ context.Context, snapID string) error {
		deleted = snapID
		return nil
	})

	origGet := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGet })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return &proxytypes.SandboxProxyMap{SandboxID: sandboxID, HostID: "node-2", HostIP: "10.0.0.2"}, true
	}
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })

	var probed []string
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(cubelet.ListWithTimeout, func(_ context.Context, addr string, _ *cubebox.ListCubeSandboxRequest, timeout time.Duration) (*cubebox.ListCubeSandboxResponse, error) {
		require.Equal(t, stalePauseProbeTimeout, timeout)
		probed = append(probed, addr)
		if addr != "10.0.0.2" {
			return &cubebox.ListCubeSandboxResponse{}, nil
		}
		return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
			Id:         sandboxID,
			Containers: []*cubebox.Container{{Id: sandboxID, State: cubebox.ContainerState_CONTAINER_RUNNING}},
		}}}, nil
	})

	// Even when both hostIP (10.0.0.1) and rec.NodeIP (10.0.0.1) point at the old
	// node, the shared proxy map host (10.0.0.2) is probed first, deletes the
	// stale binding, and repairs localcache without waiting on stale probes.
	newHostID, newHostIP, ok, clearErr := clearStalePauseBindingIfRunning(context.Background(), "req-probe", sandboxID, "10.0.0.1")
	require.NoError(t, clearErr)
	require.True(t, ok)
	require.Equal(t, "node-2", newHostID)
	require.Equal(t, "10.0.0.2", newHostIP)
	require.Equal(t, "snap-stale-failed", deleted)
	require.Equal(t, []string{"10.0.0.2"}, probed)
	require.Equal(t, "10.0.0.2", localcache.GetSandboxCache(sandboxID).HostIP)
}

func TestClearStalePauseBindingRedirectsPauseBeforeStaleRPC(t *testing.T) {
	sandboxID := "sb-pause-stale-redirect"
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{SandboxID: sandboxID, SnapshotID: "snap-stale", NodeIP: "10.0.0.1", Status: "FAILED"}, nil
	})
	patches.ApplyFunc(pausesnap.Delete, func(context.Context, string) error { return nil })
	patches.ApplyFunc(pausesnap.Begin, func(_ context.Context, _ string, nodeID string, hostIP string, _ string, _ string) (string, error) {
		require.Equal(t, "node-2", nodeID)
		require.Equal(t, "10.0.0.2", hostIP)
		return "snap-new", nil
	})
	patches.ApplyFunc(pausesnap.Complete, func(context.Context, string, string, string, string, string, []string, string) error { return nil })
	patches.ApplyFunc(refcount.ApplyFromExtInfo, func(context.Context, map[string][]byte) {})
	patches.ApplyFunc(runAfterUpdateSandboxSuccessHook, func(context.Context, string, string, string, string) {})

	origGet := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGet })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return &proxytypes.SandboxProxyMap{SandboxID: sandboxID, HostID: "node-2", HostIP: "10.0.0.2"}, true
	}
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })

	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(cubelet.ListWithTimeout, func(_ context.Context, addr string, _ *cubebox.ListCubeSandboxRequest, _ time.Duration) (*cubebox.ListCubeSandboxResponse, error) {
		if addr != "10.0.0.2" {
			return &cubebox.ListCubeSandboxResponse{}, nil
		}
		return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
			Id:         sandboxID,
			Containers: []*cubebox.Container{{Id: sandboxID, State: cubebox.ContainerState_CONTAINER_RUNNING}},
		}}}, nil
	})
	var updateHosts []string
	patches.ApplyFunc(cubelet.UpdateWithTimeout, func(_ context.Context, addr string, _ *cubebox.UpdateCubeSandboxRequest, _ time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
		updateHosts = append(updateHosts, addr)
		return &cubebox.UpdateCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success}}, nil
	})

	rsp := pauseSandbox(context.Background(), &types.UpdateRequest{
		RequestID:    "req-redirect",
		SandboxID:    sandboxID,
		InstanceType: "default",
		Action:       "pause",
	}, "node-1", "10.0.0.1")

	require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
	require.Equal(t, []string{"10.0.0.2"}, updateHosts)
}

func TestPauseSandboxReroutesOnKeyNotFound(t *testing.T) {
	sandboxID := "sb-pause-reroute"
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return nil, pausesnap.ErrNotFound
	})
	var begunHosts []string
	var aborted []string
	var completedHost string
	markFailedCalled := false
	seq := 0
	patches.ApplyFunc(pausesnap.Begin, func(_ context.Context, _ string, _ string, hostIP string, _ string, _ string) (string, error) {
		seq++
		begunHosts = append(begunHosts, hostIP)
		return fmt.Sprintf("snap-%d", seq), nil
	})
	patches.ApplyFunc(pausesnap.Abort, func(_ context.Context, _ string, snapID string) {
		aborted = append(aborted, snapID)
	})
	patches.ApplyFunc(pausesnap.MarkFailed, func(context.Context, string, string, string) {
		markFailedCalled = true
	})
	patches.ApplyFunc(pausesnap.Complete, func(_ context.Context, _ string, _ string, _ string, hostIP string, _ string, _ []string, _ string) error {
		completedHost = hostIP
		return nil
	})
	patches.ApplyFunc(refcount.ApplyFromExtInfo, func(context.Context, map[string][]byte) {})
	patches.ApplyFunc(runAfterUpdateSandboxSuccessHook, func(context.Context, string, string, string, string) {})

	origGet := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGet })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return &proxytypes.SandboxProxyMap{SandboxID: sandboxID, HostID: "node-2", HostIP: "10.0.0.2"}, true
	}
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{SandboxID: sandboxID, HostID: "node-1", HostIP: "10.0.0.1"})

	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(cubelet.ListWithTimeout, func(_ context.Context, addr string, _ *cubebox.ListCubeSandboxRequest, _ time.Duration) (*cubebox.ListCubeSandboxResponse, error) {
		if addr != "10.0.0.2" {
			return &cubebox.ListCubeSandboxResponse{}, nil
		}
		return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
			Id:         sandboxID,
			Containers: []*cubebox.Container{{Id: sandboxID, State: cubebox.ContainerState_CONTAINER_RUNNING}},
		}}}, nil
	})

	var updateHosts []string
	patches.ApplyFunc(cubelet.UpdateWithTimeout, func(_ context.Context, addr string, _ *cubebox.UpdateCubeSandboxRequest, _ time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
		updateHosts = append(updateHosts, addr)
		if addr == "10.0.0.1" {
			return &cubebox.UpdateCubeSandboxResponse{
				Ret: &cubeleterrorcode.Ret{
					RetCode: cubeleterrorcode.ErrorCode_InvalidParamFormat,
					RetMsg:  "key not found",
				},
			}, nil
		}
		return &cubebox.UpdateCubeSandboxResponse{
			Ret: &cubeleterrorcode.Ret{
				RetCode: cubeleterrorcode.ErrorCode_Success,
			},
		}, nil
	})

	rsp := pauseSandbox(context.Background(), &types.UpdateRequest{
		RequestID:    "req-reroute",
		SandboxID:    sandboxID,
		InstanceType: "default",
		Action:       "pause",
	}, "node-1", "10.0.0.1")

	require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
	require.Equal(t, []string{"10.0.0.1", "10.0.0.2"}, updateHosts)
	require.Equal(t, []string{"10.0.0.1", "10.0.0.2"}, begunHosts)
	require.Equal(t, []string{"snap-1"}, aborted)
	require.False(t, markFailedCalled)
	require.Equal(t, "10.0.0.2", completedHost)
	require.Equal(t, "10.0.0.2", localcache.GetSandboxCache(sandboxID).HostIP)
}

func TestPauseSandboxMissingWithoutRerouteAbortsBinding(t *testing.T) {
	sandboxID := "sb-pause-missing-abort"
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return nil, pausesnap.ErrNotFound
	})
	var aborted []string
	markFailedCalled := false
	patches.ApplyFunc(pausesnap.Begin, func(context.Context, string, string, string, string, string) (string, error) {
		return "snap-missing", nil
	})
	patches.ApplyFunc(pausesnap.Abort, func(_ context.Context, _ string, snapID string) {
		aborted = append(aborted, snapID)
	})
	patches.ApplyFunc(pausesnap.MarkFailed, func(context.Context, string, string, string) {
		markFailedCalled = true
	})
	patches.ApplyFunc(refcount.ApplyFromExtInfo, func(context.Context, map[string][]byte) {})

	origGet := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGet })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return nil, false
	}

	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(cubelet.UpdateWithTimeout, func(context.Context, string, *cubebox.UpdateCubeSandboxRequest, time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
		return &cubebox.UpdateCubeSandboxResponse{
			Ret: &cubeleterrorcode.Ret{
				RetCode: cubeleterrorcode.ErrorCode_InvalidParamFormat,
				RetMsg:  "key not found",
			},
		}, nil
	})

	rsp := pauseSandbox(context.Background(), &types.UpdateRequest{
		RequestID:    "req-missing",
		SandboxID:    sandboxID,
		InstanceType: "default",
		Action:       "pause",
	}, "node-1", "10.0.0.1")

	require.Equal(t, int(errorcode.MasterCode(cubeleterrorcode.ErrorCode_InvalidParamFormat)), rsp.Ret.RetCode)
	require.Equal(t, []string{"snap-missing"}, aborted)
	require.False(t, markFailedCalled)
}

func TestClearStalePauseBindingRedirectsToRecNodeWhenProxyMapAbsent(t *testing.T) {
	sandboxID := "sb-pause-stale-rec-node"
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{
			SandboxID:  sandboxID,
			SnapshotID: "snap-stale-rec",
			NodeID:     "node-3",
			NodeIP:     "10.0.0.3",
			Status:     pausesnap.StatusFailed,
		}, nil
	})
	deleted := ""
	patches.ApplyFunc(pausesnap.Delete, func(_ context.Context, snapID string) error {
		deleted = snapID
		return nil
	})

	origGet := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGet })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return nil, false
	}
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })

	var probed []string
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(cubelet.ListWithTimeout, func(ctx context.Context, addr string, _ *cubebox.ListCubeSandboxRequest, timeout time.Duration) (*cubebox.ListCubeSandboxResponse, error) {
		_, hasDeadline := ctx.Deadline()
		require.True(t, hasDeadline, "stale pause probe must bound list ctx deadline")
		require.Equal(t, stalePauseProbeTimeout, timeout)
		probed = append(probed, addr)
		if addr != "10.0.0.3" {
			return &cubebox.ListCubeSandboxResponse{}, nil
		}
		return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
			Id:         sandboxID,
			Containers: []*cubebox.Container{{Id: sandboxID, State: cubebox.ContainerState_CONTAINER_RUNNING}},
		}}}, nil
	})

	newHostID, newHostIP, ok, clearErr := clearStalePauseBindingIfRunning(context.Background(), "req-rec-redirect", sandboxID, "10.0.0.1")
	require.NoError(t, clearErr)
	require.True(t, ok)
	require.Equal(t, "node-3", newHostID)
	require.Equal(t, "10.0.0.3", newHostIP)
	require.Equal(t, "snap-stale-rec", deleted)
	require.Equal(t, []string{"10.0.0.1", "10.0.0.3"}, probed)
	require.Equal(t, "10.0.0.3", localcache.GetSandboxCache(sandboxID).HostIP)
	require.Equal(t, "node-3", localcache.GetSandboxCache(sandboxID).HostID)
}

func TestFindRunningRerouteHostUsesBoundedProbeTimeout(t *testing.T) {
	sandboxID := "sb-pause-reroute-bounded"
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	origGet := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGet })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return &proxytypes.SandboxProxyMap{SandboxID: sandboxID, HostID: "node-2", HostIP: "10.0.0.2"}, true
	}

	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(cubelet.ListWithTimeout, func(ctx context.Context, addr string, _ *cubebox.ListCubeSandboxRequest, timeout time.Duration) (*cubebox.ListCubeSandboxResponse, error) {
		require.Equal(t, "10.0.0.2", addr)
		_, hasDeadline := ctx.Deadline()
		require.True(t, hasDeadline, "reroute probe must bound ctx deadline")
		require.Equal(t, stalePauseProbeTimeout, timeout)
		return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
			Id:         sandboxID,
			Containers: []*cubebox.Container{{Id: sandboxID, State: cubebox.ContainerState_CONTAINER_RUNNING}},
		}}}, nil
	})

	hostID, hostIP, ok := findRunningRerouteHost(context.WithoutCancel(context.Background()), sandboxID, "10.0.0.1")
	require.True(t, ok)
	require.Equal(t, "node-2", hostID)
	require.Equal(t, "10.0.0.2", hostIP)
}

func TestClearStalePauseBindingDeleteErrorFailsPauseExplicitly(t *testing.T) {
	sandboxID := "sb-pause-stale-del-err"
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{SandboxID: sandboxID, SnapshotID: "snap-stale", NodeIP: "10.0.0.1", Status: "FAILED"}, nil
	})
	patches.ApplyFunc(pausesnap.Delete, func(context.Context, string) error {
		return errors.New("db delete locked")
	})
	patches.ApplyFunc(pausesnap.Begin, func(context.Context, string, string, string, string, string) (string, error) {
		t.Fatal("pausesnap.Begin must not be called when clearing stale binding fails")
		return "", nil
	})

	origGet := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGet })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return &proxytypes.SandboxProxyMap{SandboxID: sandboxID, HostID: "node-2", HostIP: "10.0.0.2"}, true
	}
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })

	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(cubelet.ListWithTimeout, func(_ context.Context, addr string, _ *cubebox.ListCubeSandboxRequest, _ time.Duration) (*cubebox.ListCubeSandboxResponse, error) {
		if addr != "10.0.0.2" {
			return &cubebox.ListCubeSandboxResponse{}, nil
		}
		return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
			Id:         sandboxID,
			Containers: []*cubebox.Container{{Id: sandboxID, State: cubebox.ContainerState_CONTAINER_RUNNING}},
		}}}, nil
	})

	rsp := pauseSandbox(context.Background(), &types.UpdateRequest{
		RequestID:    "req-del-err",
		SandboxID:    sandboxID,
		InstanceType: "default",
	}, "node-1", "10.0.0.1")
	require.NotNil(t, rsp)
	require.NotNil(t, rsp.Ret)
	require.Equal(t, int(errorcode.ErrorCode_DBError), rsp.Ret.RetCode)
	require.Contains(t, rsp.Ret.RetMsg, "delete stale pause binding")
	require.Contains(t, rsp.Ret.RetMsg, "db delete locked")
}

func TestPauseRerouteCapsRPCTimeoutToRemainingLockBudget(t *testing.T) {
	sandboxID := "sb-pause-reroute-budget"
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return nil, pausesnap.ErrNotFound
	})
	patches.ApplyFunc(pausesnap.Begin, func(context.Context, string, string, string, string, string) (string, error) {
		return "snap-reroute-budget", nil
	})
	patches.ApplyFunc(pausesnap.Abort, func(context.Context, string, string) {})
	patches.ApplyFunc(pausesnap.Complete, func(context.Context, string, string, string, string, string, []string, string) error {
		return nil
	})
	patches.ApplyFunc(refcount.ApplyFromExtInfo, func(context.Context, map[string][]byte) {})

	origGet := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGet })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return &proxytypes.SandboxProxyMap{SandboxID: sandboxID, HostID: "node-2", HostIP: "10.0.0.2"}, true
	}
	t.Cleanup(func() { localcache.DeleteSandboxCache(sandboxID) })

	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(cubelet.ListWithTimeout, func(_ context.Context, addr string, _ *cubebox.ListCubeSandboxRequest, _ time.Duration) (*cubebox.ListCubeSandboxResponse, error) {
		if addr != "10.0.0.2" {
			return &cubebox.ListCubeSandboxResponse{}, nil
		}
		return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
			Id:         sandboxID,
			Containers: []*cubebox.Container{{Id: sandboxID, State: cubebox.ContainerState_CONTAINER_RUNNING}},
		}}}, nil
	})

	var timeouts []time.Duration
	patches.ApplyFunc(cubelet.UpdateWithTimeout, func(_ context.Context, ep string, _ *cubebox.UpdateCubeSandboxRequest, timeout time.Duration) (*cubebox.UpdateCubeSandboxResponse, error) {
		timeouts = append(timeouts, timeout)
		if ep == "10.0.0.1" {
			return &cubebox.UpdateCubeSandboxResponse{
				Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_InvalidParamFormat, RetMsg: "key not found"},
			}, nil
		}
		return &cubebox.UpdateCubeSandboxResponse{Ret: &cubeleterrorcode.Ret{RetCode: cubeleterrorcode.ErrorCode_Success}}, nil
	})

	rsp := pauseSandboxAttempt(context.Background(), &types.UpdateRequest{
		RequestID:    "req-reroute-budget",
		SandboxID:    sandboxID,
		InstanceType: "default",
		Action:       "pause",
	}, "node-1", "10.0.0.1", true, time.Now().Add(45*time.Second))
	require.NotNil(t, rsp)
	require.NotNil(t, rsp.Ret)
	require.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
	require.Len(t, timeouts, 2)
	require.LessOrEqual(t, timeouts[1], 45*time.Second)
	require.Greater(t, timeouts[1], 30*time.Second)
}

func TestClearStalePauseBindingPreservesReadyBindingWhenAllCandidatesReportPaused(t *testing.T) {
	sandboxID := "sb-pause-ready-paused"
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(pausesnap.GetBySandbox, func(context.Context, string) (*pausesnap.Record, error) {
		return &pausesnap.Record{
			SandboxID:    sandboxID,
			SnapshotID:   "snap-ready-paused",
			NodeID:       "node-3",
			NodeIP:       "10.0.0.3",
			Status:       "READY",
			Backend:      "s3",
			RemoteStatus: "ready",
		}, nil
	})
	deleteCalled := false
	patches.ApplyFunc(pausesnap.Delete, func(context.Context, string) error {
		deleteCalled = true
		return nil
	})

	origGet := getSandboxProxyMapFn
	t.Cleanup(func() { getSandboxProxyMapFn = origGet })
	getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
		return &proxytypes.SandboxProxyMap{SandboxID: sandboxID, HostID: "node-2", HostIP: "10.0.0.2"}, true
	}

	var probed []string
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	patches.ApplyFunc(cubelet.ListWithTimeout, func(_ context.Context, addr string, _ *cubebox.ListCubeSandboxRequest, _ time.Duration) (*cubebox.ListCubeSandboxResponse, error) {
		probed = append(probed, addr)
		return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{
			Id:         sandboxID,
			Containers: []*cubebox.Container{{Id: sandboxID, State: cubebox.ContainerState_CONTAINER_PAUSED}},
		}}}, nil
	})

	newHostID, newHostIP, ok, clearErr := clearStalePauseBindingIfRunning(context.Background(), "req-ready-paused", sandboxID, "10.0.0.1")
	require.NoError(t, clearErr)
	require.False(t, ok)
	require.Empty(t, newHostID)
	require.Empty(t, newHostIP)
	require.False(t, deleteCalled)
	require.Equal(t, []string{"10.0.0.2", "10.0.0.1", "10.0.0.3"}, probed)
}
