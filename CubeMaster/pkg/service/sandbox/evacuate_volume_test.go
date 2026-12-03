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
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
)

func evacuationVolumeDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newEvacuationSpecStore(t)
	require.NoError(t, db.AutoMigrate(&models.VolumeRecord{}, &models.SandboxStatus{}))
	require.NoError(t, sandboxstatus.Init(db))
	t.Cleanup(func() { _ = sandboxstatus.Init(nil) })
	return db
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
