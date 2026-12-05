// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"encoding/json"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

func TestGetEffectiveSandboxSpecIncludesRestoredDeviceIdentity(t *testing.T) {
	ensureSandboxTestConfig(t)
	database := runtimeVolumeTestDB(t)
	ctx := t.Context()
	const sandboxID = "sb-restored-device-identity"
	const inherited = `[{"volume_id":"dataset","volume_record_id":17,"container_path":"/data","readonly":true}]`
	base := &types.CreateCubeSandboxReq{
		InstanceType:               "cubebox",
		RuntimeVolumeRestoreMounts: inherited,
		Volumes:                    []*types.Volume{{Name: "dataset"}},
		Containers: []*types.Container{{Name: "main", Resources: &types.Resource{Cpu: "1", Mem: "1Gi"}, Image: &types.ImageSpec{Image: "busybox:latest"}, VolumeMounts: []*cubebox.VolumeMounts{
			{Name: "dataset", ContainerPath: "/data", Readonly: true},
		}}},
		Annotations: map[string]string{AnnotationPluginVolumeMounts: `[{"name":"dataset","container_path":"/data","readonly":true}]`},
	}
	require.NoError(t, sandboxspec.Put(ctx, sandboxID, base, sandboxspec.PutOptions{}))
	stored, err := sandboxspec.GetWithRuntimeVolumeMounts(ctx, sandboxID)
	require.NoError(t, err)
	added := sandboxspec.RuntimeVolumeMount{VolumeID: "logs", VolumeRecordID: 18, ContainerPath: "/logs"}
	require.NoError(t, recordRuntimeVolumeMountForTest(ctx, database, sandboxID, stored.RowID, added))

	effective, mounts, err := GetEffectiveSandboxSpec(ctx, sandboxID)
	require.NoError(t, err)
	require.Equal(t, []sandboxspec.RuntimeVolumeMount{
		{VolumeID: "dataset", VolumeRecordID: 17, ContainerPath: "/data", Readonly: true}, added,
	}, mounts)
	require.Len(t, effective.Volumes, 2, "inherited volumes must not be declared twice")
	require.Equal(t, []*cubebox.VolumeMounts{
		{Name: "dataset", ContainerPath: "/data", Readonly: true},
		{Name: "logs", ContainerPath: "/logs"},
	}, effective.Containers[0].VolumeMounts)
	unchanged, err := sandboxspec.GetWithRuntimeVolumeMounts(ctx, sandboxID)
	require.NoError(t, err)
	require.Len(t, unchanged.Request.Volumes, 1)
	require.Len(t, unchanged.Request.Containers[0].VolumeMounts, 1)
	require.Equal(t, []sandboxspec.RuntimeVolumeMount{added}, unchanged.Mounts)

	// Follow the internal rebuild through its JSON copy and wire conversion.
	payload, err := json.Marshal(mounts)
	require.NoError(t, err)
	effective.RuntimeVolumeRestoreMounts = string(payload)
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(resolveVolumeRecord, func(id string) (*models.VolumeRecord, error) {
		rowID := uint(17)
		if id == "logs" {
			rowID = 18
		}
		return &models.VolumeRecord{ID: rowID, VolumeID: id, Driver: "s3"}, nil
	})
	for _, mode := range []snapshotmode.Mode{snapshotmode.Full, snapshotmode.FsOnly} {
		t.Run("evacuation "+mode.String(), func(t *testing.T) {
			snap := candidate(mode, snapshotmode.CaptureVMPaused, "jfs")
			replay, err := buildEvacuationRequest(effective, sandboxID, 1, &snap)
			require.NoError(t, err)
			require.JSONEq(t, string(payload), replay.RuntimeVolumeRestoreMounts)
			wire, err := ConstructCubeletReq(withEvacuationReplay(ctx), replay)
			require.NoError(t, err)
			require.JSONEq(t, string(payload), wire.Annotations[cubebox.AnnotationRuntimeVolumeRestoreMounts])
			require.Equal(t, []*cubebox.VolumeMounts{
				{Name: "dataset", ContainerPath: "/data", Readonly: true},
				{Name: "logs", ContainerPath: "/logs"},
			}, wire.GetContainers()[0].GetVolumeMounts())
			require.Equal(t, mode.String(), wire.GetSnapshotMode())
			require.Equal(t, mode.HasMemory(), wire.Annotations[constants.CubeAnnotationRestoreRootfsOnly] == "true")
		})
	}
}
