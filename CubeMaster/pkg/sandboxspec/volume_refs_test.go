// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandboxspec

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"gorm.io/gorm"
)

func putSpecWithVolumes(t *testing.T, sandboxID, hostID string, volumes ...string) {
	t.Helper()
	req := &sandboxtypes.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Annotations:  map[string]string{},
	}
	for _, name := range volumes {
		req.Volumes = append(req.Volumes, &sandboxtypes.Volume{Name: name})
	}
	require.NoError(t, Put(context.Background(), sandboxID, req, PutOptions{HostID: hostID}))
}

func TestUnreferencedVolumeIDs(t *testing.T) {
	setupSpecStore(t)
	ctx := context.Background()
	putSpecWithVolumes(t, "sb-a", "node-a", "vol-a", "vol-b")
	putSpecWithVolumes(t, "sb-b", "node-a", "vol-b")
	putSpecWithVolumes(t, "sb-c", "node-b", "vol-c")

	// vol-b is still referenced; vol-c is not.
	got, err := UnreferencedVolumeIDs(ctx, "node-a", []string{"vol-a", "vol-b", "vol-c", "vol-a"}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"vol-c"}, got)

	// Moving sb-a away releases only vol-a.
	require.NoError(t, UpdatePlacement(ctx, "sb-a", "node-b", ""))
	got, err = UnreferencedVolumeIDs(ctx, "node-a", []string{"vol-a", "vol-b"}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"vol-a"}, got)

	// An ignored paused spec does not count.
	got, err = UnreferencedVolumeIDs(ctx, "node-a", []string{"vol-b"}, []string{"sb-b"}, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"vol-b"}, got)

	// The last live spec releases the shared volume.
	require.NoError(t, UpdatePlacement(ctx, "sb-b", "node-b", ""))
	got, err = UnreferencedVolumeIDs(ctx, "node-a", []string{"vol-b"}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"vol-b"}, got)

	empty, err := UnreferencedVolumeIDs(ctx, "", []string{"vol-a"}, nil, nil)
	require.NoError(t, err)
	require.Nil(t, empty)
	empty, err = UnreferencedVolumeIDs(ctx, "node-a", nil, nil, nil)
	require.NoError(t, err)
	require.Nil(t, empty)
}

func TestUnreferencedVolumeIDsIgnoresSelectedVolumes(t *testing.T) {
	setupSpecStore(t)
	ctx := context.Background()
	putSpecWithVolumes(t, "sb-a", "node-a", "vol-a", "vol-b")

	got, err := UnreferencedVolumeIDs(ctx, "node-a", []string{"vol-a", "vol-b"}, nil,
		map[string]map[string]struct{}{"sb-a": {"vol-a": {}}})
	require.NoError(t, err)
	require.Equal(t, []string{"vol-a"}, got)
}

func TestUnreferencedVolumeIDsRequiresStore(t *testing.T) {
	setupSpecStore(t)
	dbMu.Lock()
	orig := db
	db = nil
	dbMu.Unlock()
	t.Cleanup(func() {
		dbMu.Lock()
		db = orig
		dbMu.Unlock()
	})

	_, err := UnreferencedVolumeIDs(context.Background(), "node-a", []string{"vol-a"}, nil, nil)
	require.ErrorIs(t, err, ErrSandboxSpecStoreNotReady)
	_, err = GetVolumeIDsMany(context.Background(), []string{"sb-a"})
	require.ErrorIs(t, err, ErrSandboxSpecStoreNotReady)
}

func TestVolumeReferencesIncludeConfirmedAndInheritedRuntimeMounts(t *testing.T) {
	database := setupSpecStore(t)
	ctx := t.Context()
	const sandboxID = "sb-runtime"
	inherit := `[{"volume_id":"vol-inherited","volume_record_id":17,"container_path":"/inherited","readonly":true}]`
	confirmed := `[{"volume_id":"vol-hot","volume_record_id":18,"container_path":"/hot","readonly":false}]`
	req := &sandboxtypes.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Volumes: []*sandboxtypes.Volume{
			{Name: "vol-base"},
		},
		RuntimeVolumeRestoreMounts: inherit,
	}
	require.NoError(t, Put(ctx, sandboxID, req, PutOptions{HostID: "node-a"}))
	require.NoError(t, database.Model(&models.SandboxSpec{}).Where("sandbox_id = ?", sandboxID).
		Updates(map[string]any{"runtime_volume_mounts": confirmed, "pending_runtime_attach": "later-attach"}).Error)
	putSpecWithVolumes(t, "sb-empty", "node-a")
	putSpecWithVolumes(t, "sb-deleted", "node-a", "vol-deleted")
	require.NoError(t, Delete(ctx, "sb-deleted"))
	putSpecWithVolumes(t, "sb-other-node", "node-b", "vol-unused")

	volumes, err := GetVolumeIDsMany(ctx, []string{" " + sandboxID + " ", "sb-empty", "sb-missing", "sb-deleted", sandboxID})
	require.NoError(t, err)
	require.Equal(t, map[string][]string{
		sandboxID:  {"vol-base", "vol-hot", "vol-inherited"},
		"sb-empty": nil,
	}, volumes)
	// Canonical readers remain create-time inputs; only the reference view adds hot-plugs.
	canonical, err := Get(ctx, sandboxID)
	require.NoError(t, err)
	require.Equal(t, []string{"vol-base"}, VolumeIDs(canonical))

	candidates := []string{"vol-base", "vol-hot", "vol-inherited", "vol-pending", "vol-unused"}
	got, err := UnreferencedVolumeIDs(ctx, "node-a", candidates, nil, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"vol-pending", "vol-unused"}, got, "pending is not a confirmed mount")
	require.NoError(t, database.Transaction(func(tx *gorm.DB) error {
		got, err = UnreferencedVolumeIDsTx(ctx, tx, "node-a", candidates, nil,
			map[string]map[string]struct{}{sandboxID: {"vol-hot": {}}})
		require.NoError(t, err)
		require.Equal(t, []string{"vol-hot", "vol-pending", "vol-unused"}, got)
		return nil
	}))
}

func TestVolumeReferencesRejectCorruptRuntimeMounts(t *testing.T) {
	database := setupSpecStore(t)
	ctx := t.Context()
	putSpecWithVolumes(t, "sb-runtime", "node-a", "vol-base")
	for _, raw := range []string{
		"{",
		`[{"volume_id":"vol-hot","volume_record_id":18,"container_path":"/hot"}]`,
		`[{"volume_id":"vol-hot","volume_record_id":18,"container_path":"/hot","readonly":false},{"volume_id":"vol-hot","volume_record_id":19,"container_path":"/other","readonly":false}]`,
	} {
		require.NoError(t, database.Model(&models.SandboxSpec{}).Where("sandbox_id = ?", "sb-runtime").
			UpdateColumn("runtime_volume_mounts", raw).Error)
		volumes, err := GetVolumeIDsMany(ctx, []string{"sb-runtime"})
		require.Error(t, err)
		require.Nil(t, volumes)
		got, err := UnreferencedVolumeIDs(ctx, "node-a", []string{"vol-hot"}, nil, nil)
		require.Error(t, err)
		require.Nil(t, got, "unreadable mounts cannot authorize a release")
		require.NoError(t, database.Transaction(func(tx *gorm.DB) error {
			got, err = UnreferencedVolumeIDsTx(ctx, tx, "node-a", []string{"vol-hot"}, nil, nil)
			require.Error(t, err)
			require.Nil(t, got)
			return nil
		}))
	}
}

func TestGetVolumeIDsManyRejectsPartialRead(t *testing.T) {
	database := setupSpecStore(t)
	putSpecWithVolumes(t, "sb-a", "node-a", "vol-a")
	putSpecWithVolumes(t, "sb-b", "node-a", "vol-b")
	previous := getManyBatchSize
	getManyBatchSize = 1
	t.Cleanup(func() { getManyBatchSize = previous })
	readErr := errors.New("volume reference read failed")
	queries := 0
	require.NoError(t, database.Callback().Query().Before("gorm:query").Register("fail_second_volume_reference_batch", func(tx *gorm.DB) {
		queries++
		if queries == 2 {
			_ = tx.AddError(readErr)
		}
	}))
	volumes, err := GetVolumeIDsMany(t.Context(), []string{"sb-a", "sb-b"})
	require.ErrorIs(t, err, readErr)
	require.Nil(t, volumes, "partial reference data cannot authorize a release")
	require.Equal(t, 2, queries)
}
