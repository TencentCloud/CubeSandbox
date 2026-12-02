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
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
)

func evacuationVolumeDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newEvacuationSpecStore(t)
	require.NoError(t, db.AutoMigrate(&models.VolumeRecord{}))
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

func TestReleaseEvacuatedSourceVolumes(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	require.NoError(t, db.Create(&models.VolumeRecord{VolumeID: "vol-a", Name: "vol-a", RefCount: 2}).Error)
	putEvacuationVolumeSpec(t, "sb-a", "node-a", "vol-a")
	putEvacuationVolumeSpec(t, "sb-keep", "node-a", "vol-a")
	putEvacuationVolumeSpec(t, "sb-target", "node-b", "vol-a")
	require.NoError(t, sandboxspec.UpdatePlacement(ctx, "sb-a", "node-b", ""))

	prefetch := &dispositionPrefetch{
		reqs:     map[string]*types.CreateCubeSandboxReq{"sb-a": {Volumes: []*types.Volume{{Name: "vol-a"}}}},
		pauses:   map[string]*pausesnap.Record{},
		statuses: map[string]*models.SandboxStatus{},
	}
	items := []EvacuateItem{{SandboxID: "sb-a", State: EvacuateSucceeded}}
	specs := []sandboxspec.SpecRow{{SandboxID: "sb-keep"}, {SandboxID: "sb-a"}}

	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	p.ApplyFunc(pausesnap.ListBySandboxes, func(context.Context, []string) (map[string]*pausesnap.Record, error) {
		return map[string]*pausesnap.Record{}, nil
	})

	releaseEvacuatedSourceVolumes(ctx, "node-a", items, prefetch, specs)
	require.Equal(t, int64(2), evacuationVolumeCount(t, db, "vol-a"), "a remaining source spec blocks the release")

	require.NoError(t, sandboxspec.UpdatePlacement(ctx, "sb-keep", "node-b", ""))
	releaseEvacuatedSourceVolumes(ctx, "node-a", items, prefetch, specs)
	require.Equal(t, int64(1), evacuationVolumeCount(t, db, "vol-a"))
}

func TestReleaseEvacuatedSourceVolumesIgnoresPausedSpec(t *testing.T) {
	db := evacuationVolumeDB(t)
	ctx := context.Background()
	require.NoError(t, db.Create(&models.VolumeRecord{VolumeID: "vol-b", Name: "vol-b", RefCount: 2}).Error)
	putEvacuationVolumeSpec(t, "sb-paused", "node-a", "vol-b")
	putEvacuationVolumeSpec(t, "sb-target", "node-b", "vol-b")

	paused := &pausesnap.Record{SnapshotID: "snap-paused"}
	prefetch := &dispositionPrefetch{
		reqs:     map[string]*types.CreateCubeSandboxReq{"sb-evac": {Volumes: []*types.Volume{{Name: "vol-b"}}}},
		pauses:   map[string]*pausesnap.Record{"sb-paused": paused},
		statuses: map[string]*models.SandboxStatus{},
	}
	items := []EvacuateItem{{SandboxID: "sb-evac", State: EvacuateSucceeded}}
	specs := []sandboxspec.SpecRow{{SandboxID: "sb-paused"}}

	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(dao.Default, func() *gorm.DB { return db })
	p.ApplyFunc(pausesnap.ListBySandboxes, func(context.Context, []string) (map[string]*pausesnap.Record, error) {
		return map[string]*pausesnap.Record{"sb-paused": paused}, nil
	})

	releaseEvacuatedSourceVolumes(ctx, "node-a", items, prefetch, specs)
	require.Equal(t, int64(1), evacuationVolumeCount(t, db, "vol-b"))
}
