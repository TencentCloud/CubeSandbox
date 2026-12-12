// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package task

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
)

func newNodeLostTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "node-lost.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.SandboxSpec{}, &models.VolumeRecord{}))
	require.NoError(t, db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_sandbox_spec_sandbox_id ON t_cube_sandbox_spec (sandbox_id)").Error)
	require.NoError(t, sandboxspec.Init(db))
	t.Cleanup(func() { _ = sandboxspec.Init(nil) })
	return db
}

func putNodeLostSpec(t *testing.T, sandboxID, hostID, volumeID string) {
	t.Helper()
	require.NoError(t, sandboxspec.Put(context.Background(), sandboxID, &sandboxtypes.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Volumes:      []*sandboxtypes.Volume{{Name: volumeID}},
	}, sandboxspec.PutOptions{HostID: hostID}))
}

func volumeRefCount(t *testing.T, db *gorm.DB, volumeID string) int64 {
	t.Helper()
	var row models.VolumeRecord
	require.NoError(t, db.Where("volume_id = ?", volumeID).First(&row).Error)
	return row.RefCount
}

func TestReleaseUnreferencedNodeVolumesOnce(t *testing.T) {
	db := newNodeLostTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.Create(&models.VolumeRecord{VolumeID: "vol-a", Name: "vol-a", RefCount: 2}).Error)
	putNodeLostSpec(t, "sb-a", "node-a", "vol-a")
	putNodeLostSpec(t, "sb-b", "node-a", "vol-a")
	putNodeLostSpec(t, "sb-c", "node-b", "vol-a")

	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })

	// Still referenced by another source spec.
	ReleaseUnreferencedNodeVolumes(ctx, "node-a", []string{"vol-a"}, nil, nil)
	require.Equal(t, int64(2), volumeRefCount(t, db, "vol-a"))

	// One move is not enough.
	require.NoError(t, sandboxspec.UpdatePlacement(ctx, "sb-a", "node-b", ""))
	ReleaseUnreferencedNodeVolumes(ctx, "node-a", []string{"vol-a"}, nil, nil)
	require.Equal(t, int64(2), volumeRefCount(t, db, "vol-a"))

	// The last source spec releases one node contribution.
	require.NoError(t, sandboxspec.UpdatePlacement(ctx, "sb-b", "node-b", ""))
	ReleaseUnreferencedNodeVolumes(ctx, "node-a", []string{"vol-a"}, nil, nil)
	require.Equal(t, int64(1), volumeRefCount(t, db, "vol-a"))

	// No candidates is a no-op.
	ReleaseUnreferencedNodeVolumes(ctx, "node-a", nil, nil, nil)
	require.Equal(t, int64(1), volumeRefCount(t, db, "vol-a"))
}

func TestReleaseUnreferencedNodeVolumesIgnoresPausedSpec(t *testing.T) {
	db := newNodeLostTestDB(t)
	ctx := context.Background()
	require.NoError(t, db.Create(&models.VolumeRecord{VolumeID: "vol-b", Name: "vol-b", RefCount: 2}).Error)
	putNodeLostSpec(t, "sb-paused", "node-a", "vol-b")
	putNodeLostSpec(t, "sb-running", "node-a", "vol-b")

	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })

	require.NoError(t, sandboxspec.UpdatePlacement(ctx, "sb-running", "node-b", ""))
	ReleaseUnreferencedNodeVolumes(ctx, "node-a", []string{"vol-b"}, []string{"sb-paused"}, nil)
	require.Equal(t, int64(1), volumeRefCount(t, db, "vol-b"))
}

func TestReleaseNodeLostPauseBindingRespectsLiveResumeTarget(t *testing.T) {
	db := newNodeLostTestDB(t)
	require.NoError(t, db.AutoMigrate(&models.PauseSnapshotRecord{}))
	pausesnap.Init(db)
	t.Cleanup(func() { pausesnap.Init(nil) })
	ctx := context.Background()

	// 1. Cross-node RESUMING dispatched to a still-live target must NOT be deleted when origin is lost.
	require.NoError(t, db.Create(&models.PauseSnapshotRecord{
		SandboxID: "sb-live-target", SnapshotID: "snap-live", Status: pausesnap.StatusReady, NodeID: "node-a", NodeIP: "10.0.0.1",
	}).Error)
	_, err := pausesnap.BeginResume(ctx, "sb-live-target", "snap-live", "node-b", "10.0.0.2", "req-1")
	require.NoError(t, err)

	// 2. Same-node RESUMING on the lost node itself MUST be deleted.
	require.NoError(t, db.Create(&models.PauseSnapshotRecord{
		SandboxID: "sb-same-lost", SnapshotID: "snap-lost", Status: pausesnap.StatusReady, NodeID: "node-a", NodeIP: "10.0.0.1",
	}).Error)
	_, err = pausesnap.BeginResume(ctx, "sb-same-lost", "snap-lost", "node-a", "10.0.0.1", "req-2")
	require.NoError(t, err)

	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(taskNodeMarkedDown, func(nodeID, _ string) bool { return nodeID == "node-a" })

	require.True(t, releaseNodeLostPauseBinding(ctx, "sb-live-target", "node-a", "10.0.0.1"))
	rec, err := pausesnap.GetBySandbox(ctx, "sb-live-target")
	require.NoError(t, err)
	require.Equal(t, pausesnap.StatusResuming, rec.Status)

	require.False(t, releaseNodeLostPauseBinding(ctx, "sb-same-lost", "node-a", "10.0.0.1"))
	_, err = pausesnap.GetBySandbox(ctx, "sb-same-lost")
	require.ErrorIs(t, err, pausesnap.ErrNotFound)
}
