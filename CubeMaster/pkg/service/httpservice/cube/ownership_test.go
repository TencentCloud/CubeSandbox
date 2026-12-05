// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func newOwnershipStores(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "own.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.SandboxStatus{}, &models.SandboxSpec{}))
	require.NoError(t, db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_sandbox_spec_sandbox_id ON t_cube_sandbox_spec (sandbox_id)").Error)
	require.NoError(t, sandboxstatus.Init(db))
	require.NoError(t, sandboxspec.Init(db))
	return db
}

func decideOwnership(t *testing.T, ctx context.Context, nodeID, sandboxID string) ownershipVerdict {
	t.Helper()
	statuses, err := sandboxstatus.BatchGetUnscoped(ctx, []string{sandboxID})
	require.NoError(t, err)
	placements, err := sandboxspec.BatchGetPlacement(ctx, []string{sandboxID})
	require.NoError(t, err)
	return decideOwnershipFromState(nodeID, sandboxID, statuses[sandboxID], placements[sandboxID])
}

func TestDecideOwnershipVerdicts(t *testing.T) {
	newOwnershipStores(t)
	ctx := context.Background()

	// A status row naming another host revokes the old owner.
	require.NoError(t, sandboxstatus.UpdateHost(ctx, "sb-moved", "node-b", "OnFailure"))
	v := decideOwnership(t, ctx, "node-a", "sb-moved")
	require.Equal(t, "revoked", v.Verdict)
	require.Equal(t, "moved", v.Reason)
	require.Equal(t, "owned", decideOwnership(t, ctx, "node-b", "sb-moved").Verdict)

	// The spec placement wins over the status row.
	require.NoError(t, sandboxspec.Put(ctx, "sb-spec", &sandboxtypes.CreateCubeSandboxReq{InstanceType: "cubebox"},
		sandboxspec.PutOptions{HostID: "node-c", HostIP: "10.0.0.3"}))
	require.Equal(t, "owned", decideOwnership(t, ctx, "node-c", "sb-spec").Verdict)
	v = decideOwnership(t, ctx, "node-a", "sb-spec")
	require.Equal(t, "revoked", v.Verdict)
	require.Equal(t, "moved", v.Reason)

	// A tombstoned row revokes.
	require.NoError(t, sandboxstatus.UpdateHost(ctx, "sb-gone", "node-a", "OnFailure"))
	require.NoError(t, sandboxstatus.SoftDelete(ctx, "sb-gone"))
	v = decideOwnership(t, ctx, "node-a", "sb-gone")
	require.Equal(t, "revoked", v.Verdict)
	require.Equal(t, "deleted", v.Reason)

	// No record anywhere stays owned.
	require.Equal(t, "owned", decideOwnership(t, ctx, "node-a", "sb-unknown").Verdict)

	// A spec pointing elsewhere wins over a matching status host.
	require.NoError(t, sandboxstatus.UpdateHost(ctx, "sb-both", "node-a", "OnFailure"))
	require.NoError(t, sandboxspec.Put(ctx, "sb-both", &sandboxtypes.CreateCubeSandboxReq{InstanceType: "cubebox"},
		sandboxspec.PutOptions{HostID: "node-b", HostIP: "10.0.0.4"}))
	v = decideOwnership(t, ctx, "node-a", "sb-both")
	require.Equal(t, "revoked", v.Verdict)
	require.Equal(t, "moved", v.Reason)
}

func TestNodeLostVolumeCandidates(t *testing.T) {
	database := newOwnershipStores(t)
	reqs := map[string]*sandboxtypes.CreateCubeSandboxReq{
		"sb-run": {Volumes: []*sandboxtypes.Volume{
			{Name: "vol-a"},
			{Name: "host-dir", VolumeSource: &sandboxtypes.VolumeSource{
				HostDirVolumeSources: &sandboxtypes.HostDirVolumeSources{},
			}},
		}},
		"sb-paused": {Volumes: []*sandboxtypes.Volume{{Name: "vol-b"}}},
	}
	pauses := map[string]*pausesnap.Record{
		"sb-paused": {SnapshotID: "snap", Status: pausesnap.StatusReady},
	}
	for id, req := range reqs {
		require.NoError(t, sandboxspec.Put(t.Context(), id, req, sandboxspec.PutOptions{HostID: "node-a"}))
	}
	confirmed := `[{"volume_id":"vol-hot","volume_record_id":18,"container_path":"/hot","readonly":false}]`
	require.NoError(t, database.Model(&models.SandboxSpec{}).Where("sandbox_id = ?", "sb-run").
		UpdateColumn("runtime_volume_mounts", confirmed).Error)
	volumes, err := sandboxspec.GetVolumeIDsMany(t.Context(), []string{"sb-run", "sb-paused"})
	require.NoError(t, err)

	out, ok := nodeLostVolumeCandidates([]string{"sb-run", "sb-paused"}, pauses, volumes)
	require.True(t, ok)
	require.Equal(t, []string{"vol-a", "vol-hot"}, out["sb-run"])
	_, hasPaused := out["sb-paused"]
	require.False(t, hasPaused)

	_, ok = nodeLostVolumeCandidates([]string{"sb-run", "sb-missing"}, pauses, volumes)
	require.False(t, ok, "an unreadable selected spec must skip the release")
}

func TestNodeLostVolumeCandidatesPauseStates(t *testing.T) {
	volumes := map[string][]string{
		"sb-failed":   {"vol-b", "vol-d"},
		"sb-creating": {"vol-c"},
	}
	pauses := map[string]*pausesnap.Record{
		"sb-failed": {
			SnapshotID: "snap-b", Status: pausesnap.StatusFailed,
			PluginVolumeIDs: []string{"vol-b"},
		},
		"sb-creating": {SnapshotID: "snap-c", Status: pausesnap.StatusCreating},
	}

	out, ok := nodeLostVolumeCandidates([]string{"sb-failed", "sb-creating"}, pauses, volumes)
	require.True(t, ok)
	require.Equal(t, []string{"vol-d"}, out["sb-failed"])
	require.Equal(t, []string{"vol-c"}, out["sb-creating"])
}
