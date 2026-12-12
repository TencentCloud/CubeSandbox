// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func evacuationVolumeDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newEvacuationSpecStore(t)
	require.NoError(t, db.AutoMigrate(&models.VolumeRecord{}, &models.SandboxStatus{}, &models.PauseSnapshotRecord{}))
	require.NoError(t, sandboxstatus.Init(db))
	pausesnap.Init(db)
	t.Cleanup(func() {
		_ = sandboxstatus.Init(nil)
		pausesnap.Init(nil)
	})
	return db
}

func TestEvacuateToTargetSkipsUnconfirmedResume(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := t.Context()
	require.NoError(t, db.Create(&models.PauseSnapshotRecord{
		SandboxID: "sb", SnapshotID: "snap", Status: pausesnap.StatusResuming, NodeID: "node-a",
	}).Error)
	p := gomonkey.NewPatches()
	defer p.Reset()
	calls := stubMoveEnv(t, db, p)
	item, err := evacuateToTarget(ctx, "node-a", sandboxspec.SpecRow{SandboxID: "sb", HostID: "node-a"},
		restoreSourceTemplate, nil, false, nil, nil, nil, "")
	require.NoError(t, err)
	require.Equal(t, EvacuateSkipped, item.State)
	require.Equal(t, "pause_binding_active", item.Reason)
	require.Zero(t, *calls)
}

func putEvacuationVolumeSpec(t *testing.T, sandboxID, hostID, volumeID string) {
	t.Helper()
	require.NoError(t, sandboxspec.Put(context.Background(), sandboxID, &types.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Volumes:      []*types.Volume{{Name: volumeID}},
	}, sandboxspec.PutOptions{HostID: hostID}))
}

func evacuationVolumeCount(t *testing.T, db *gorm.DB, volumeID string) int64 {
	t.Helper()
	var row models.VolumeRecord
	require.NoError(t, db.Where("volume_id = ?", volumeID).First(&row).Error)
	return row.RefCount
}

func TestCommitSandboxMoveRollsBackPlacementOnStatusFailure(t *testing.T) {
	db := newEvacuationSpecStore(t) // no sandbox_status table
	ctx := context.Background()
	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })

	err := commitSandboxMove(ctx, "sb", "node-b", "node-b-ip", "OnFailure", "", nil, nil, nil)
	require.Error(t, err)
	place, err := sandboxspec.GetPlacement(ctx, "sb")
	require.NoError(t, err)
	require.Equal(t, "node-a", place.HostID, "placement must roll back with the failed status update")
}

// A retry after a failed commit must record the move, not create again.
func TestEvacuateToTargetCommitsExistingInstance(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	require.NoError(t, sandboxstatus.UpdateHost(ctx, "sb", "node-a", "OnFailure"))
	t.Cleanup(func() { localcache.DeleteSandboxCache("sb") })
	stubEvacuationTargetRoute(t)

	origCreate := evacuateCreateFn
	t.Cleanup(func() { evacuateCreateFn = origCreate })
	calls := 0
	evacuateCreateFn = func(context.Context, *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		calls++
		return &types.CreateCubeSandboxRes{
			Ret:    &types.Ret{RetCode: int(cubeleterrorcode.ErrorCode_PreConditionFailed), RetMsg: "already exists"},
			HostID: "node-b", HostIP: "node-b-ip",
		}
	}

	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	p.ApplyFunc(sandboxlock.WithLock,
		func(_ context.Context, _ string, _ sandboxlock.Options, fn func(context.Context) error) error {
			return fn(context.Background())
		})
	p.ApplyFunc(cubelet.GetCubeletAddr, func(hostIP string) string { return hostIP })
	p.ApplyFunc(cubelet.List, func(_ context.Context, addr string, req *cubebox.ListCubeSandboxRequest) (*cubebox.ListCubeSandboxResponse, error) {
		require.Equal(t, "node-b-ip", addr)
		return &cubebox.ListCubeSandboxResponse{Items: []*cubebox.CubeSandbox{{Id: req.GetId()}}}, nil
	})

	item, err := evacuateToTarget(ctx, "node-a", sandboxspec.SpecRow{SandboxID: "sb", HostID: "node-a"},
		restoreSourceTemplate, nil, false, nil, nil, nil, "")
	require.NoError(t, err)
	require.Equal(t, EvacuateSucceeded, item.State)
	require.Equal(t, "node-b", item.TargetNodeID)
	require.Equal(t, 1, calls, "the replay must not issue a second create")

	place, err := sandboxspec.GetPlacement(ctx, "sb")
	require.NoError(t, err)
	require.Equal(t, "node-b", place.HostID)
	st, err := sandboxstatus.Get(ctx, "sb")
	require.NoError(t, err)
	require.Equal(t, "node-b", st.HostID)
}

func TestCommitSandboxMoveReleasesSourceVolumeOnce(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	require.NoError(t, db.Create(&models.VolumeRecord{VolumeID: "vol-a", Name: "vol-a", RefCount: 2}).Error)
	putEvacuationVolumeSpec(t, "sb-a", "node-a", "vol-a")
	putEvacuationVolumeSpec(t, "sb-keep", "node-a", "vol-a")
	putEvacuationVolumeSpec(t, "sb-target", "node-b", "vol-a")
	require.NoError(t, sandboxstatus.UpdateHost(ctx, "sb-a", "node-a", "OnFailure"))

	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })

	require.NoError(t, commitSandboxMove(ctx, "sb-a", "node-b", "node-b-ip", "OnFailure",
		"node-a", []string{"vol-a"}, nil, nil))
	place, err := sandboxspec.GetPlacement(ctx, "sb-a")
	require.NoError(t, err)
	require.Equal(t, "node-b", place.HostID)
	st, err := sandboxstatus.Get(ctx, "sb-a")
	require.NoError(t, err)
	require.Equal(t, "node-b", st.HostID)
	require.Equal(t, int64(2), evacuationVolumeCount(t, db, "vol-a"), "a remaining source spec blocks the release")

	require.NoError(t, commitSandboxMove(ctx, "sb-keep", "node-b", "node-b-ip", "OnFailure",
		"node-a", []string{"vol-a"}, nil, nil))
	require.Equal(t, int64(1), evacuationVolumeCount(t, db, "vol-a"))
}
