// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandboxspec

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"gorm.io/gorm"
)

func TestRestoredRuntimeVolumeCaptureSurvivesSpecRoundTrip(t *testing.T) {
	database := setupSpecStore(t)
	ctx := t.Context()
	const sandboxID = "sb-restored-runtime-capture"
	inherited := RuntimeVolumeMount{VolumeID: "dataset", VolumeRecordID: 17, ContainerPath: "/data", Readonly: true}
	data, err := json.Marshal([]RuntimeVolumeMount{inherited})
	require.NoError(t, err)
	req := &sandboxtypes.CreateCubeSandboxReq{RuntimeVolumeRestoreMounts: string(data)}
	require.NoError(t, Put(ctx, sandboxID, req, PutOptions{}))
	stored, err := GetWithRuntimeVolumeMounts(ctx, sandboxID)
	require.NoError(t, err)
	require.Empty(t, stored.Mounts, "inherited devices are part of the base spec, not new attach rows")
	require.JSONEq(t, string(data), stored.Request.RuntimeVolumeRestoreMounts)
	require.JSONEq(t, string(data), stored.Request.Annotations[constants.CubeAnnotationSnapshotRuntimeVolumeMounts])

	added := RuntimeVolumeMount{VolumeID: "logs", VolumeRecordID: 18, ContainerPath: "/logs"}
	require.NoError(t, recordRuntimeVolumeMountForTest(ctx, sandboxID, stored.RowID, added))
	// A later ordinary spec rewrite must retain the inherited device marker.
	stored.Request.NetworkType = "updated-network"
	require.NoError(t, Put(ctx, sandboxID, stored.Request, PutOptions{}))
	stored, err = GetWithRuntimeVolumeMounts(ctx, sandboxID)
	require.NoError(t, err)
	require.Equal(t, []RuntimeVolumeMount{added}, stored.Mounts)
	mounts, err := RuntimeVolumeMountsForCapture(stored.Request, stored.Mounts)
	require.NoError(t, err)
	require.Equal(t, []RuntimeVolumeMount{inherited, added}, mounts)
	lock := func(expected []RuntimeVolumeMount) error {
		return database.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return LockRuntimeMountsForCaptureInTx(tx, sandboxID, expected)
		})
	}
	require.NoError(t, lock(mounts))
	require.ErrorIs(t, lock([]RuntimeVolumeMount{added}), ErrRuntimeMountsChanged)

	// Identity changes after the frozen read must reject capture under the lock.
	inherited.VolumeRecordID = 19
	data, err = json.Marshal([]RuntimeVolumeMount{inherited})
	require.NoError(t, err)
	stored.Request.RuntimeVolumeRestoreMounts = string(data)
	require.NoError(t, Put(ctx, sandboxID, stored.Request, PutOptions{}))
	require.ErrorIs(t, lock(mounts), ErrRuntimeMountsChanged)
	require.NoError(t, lock([]RuntimeVolumeMount{inherited, added}))
	require.NoError(t, database.Model(&models.SandboxSpec{}).Where("id = ?", stored.RowID).
		UpdateColumn("pending_runtime_attach", "pending").Error)
	require.ErrorIs(t, lock([]RuntimeVolumeMount{inherited, added}), ErrRuntimeAttachPending)
}

func TestRuntimeVolumeCaptureTrustBoundary(t *testing.T) {
	setupSpecStore(t)
	ctx := t.Context()
	const raw = `[{"volume_id":"dataset","volume_record_id":17,"container_path":"/data","readonly":true}]`
	for _, trusted := range []bool{false, true} {
		t.Run(map[bool]string{false: "caller annotation", true: "trusted restore"}[trusted], func(t *testing.T) {
			req := &sandboxtypes.CreateCubeSandboxReq{Annotations: map[string]string{
				constants.CubeAnnotationSnapshotRuntimeVolumeMounts: "forged",
			}}
			if trusted {
				req.RuntimeVolumeRestoreMounts = raw
			}
			sandboxID := "sb-capture-" + t.Name()
			require.NoError(t, Put(ctx, sandboxID, req, PutOptions{}))
			stored, err := Get(ctx, sandboxID)
			require.NoError(t, err)
			if trusted {
				require.JSONEq(t, raw, stored.RuntimeVolumeRestoreMounts)
				require.JSONEq(t, raw, stored.Annotations[constants.CubeAnnotationSnapshotRuntimeVolumeMounts])
			} else {
				require.Empty(t, stored.RuntimeVolumeRestoreMounts)
				require.NotContains(t, stored.Annotations, constants.CubeAnnotationSnapshotRuntimeVolumeMounts)
			}
			require.Equal(t, "forged", req.Annotations[constants.CubeAnnotationSnapshotRuntimeVolumeMounts], "Put must not mutate its caller")
		})
	}
}

func TestRuntimeVolumeCaptureRejectsInvalidIdentity(t *testing.T) {
	const valid = `[{"volume_id":"dataset","volume_record_id":17,"container_path":"/data","readonly":true}]`
	mount := RuntimeVolumeMount{VolumeID: "dataset", VolumeRecordID: 17, ContainerPath: "/data", Readonly: true}
	for _, test := range []struct {
		name      string
		raw       string
		additions []RuntimeVolumeMount
		valid     bool
	}{
		{name: "same binding deduplicates", raw: valid, additions: []RuntimeVolumeMount{mount}, valid: true},
		{name: "missing array", raw: "null"},
		{name: "readonly missing", raw: `[{"volume_id":"dataset","volume_record_id":17,"container_path":"/data"}]`},
		{name: "row ID missing", raw: `[{"volume_id":"dataset","container_path":"/data","readonly":true}]`},
		{name: "noncanonical path", raw: `[{"volume_id":"dataset","volume_record_id":17,"container_path":"/data/../other","readonly":true}]`},
		{name: "NUL path", raw: `[{"volume_id":"dataset","volume_record_id":17,"container_path":"/data\u0000","readonly":true}]`},
		{name: "reused volume ID", raw: valid, additions: []RuntimeVolumeMount{{VolumeID: "dataset", VolumeRecordID: 18, ContainerPath: "/other", Readonly: true}}},
		{name: "overlapping target", raw: valid, additions: []RuntimeVolumeMount{{VolumeID: "logs", VolumeRecordID: 18, ContainerPath: "/data/logs"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := &sandboxtypes.CreateCubeSandboxReq{Annotations: map[string]string{
				constants.CubeAnnotationSnapshotRuntimeVolumeMounts: test.raw,
			}}
			mounts, err := RuntimeVolumeMountsForCapture(req, test.additions)
			if test.valid {
				require.NoError(t, err)
				require.Equal(t, []RuntimeVolumeMount{mount}, mounts)
			} else {
				require.Error(t, err)
				require.Nil(t, mounts)
			}
		})
	}
}
