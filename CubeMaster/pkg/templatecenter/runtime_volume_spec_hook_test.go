// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestSnapshotRestoredDeviceInputsSurviveCreateSpecHook(t *testing.T) {
	db := runtimeVolumeSnapshotTestDB(t)
	require.NoError(t, db.Exec("CREATE UNIQUE INDEX idx_runtime_hook_spec ON t_cube_sandbox_spec(sandbox_id)").Error)
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	var hook sandbox.CreateSandboxSuccessHook
	patches.ApplyFunc(sandbox.SetAfterCreateSandboxSuccessHook, func(registered sandbox.CreateSandboxSuccessHook) { hook = registered })
	patches.ApplyFunc(sandbox.SetTemplateQosLookupHook, func(sandbox.TemplateQosLookupHook) {})
	configureSandboxSpecHooks()
	require.NotNil(t, hook)
	const frozen = `[{"volume_id":"data","volume_record_id":7,"container_path":"/data","readonly":true}]`
	req := &types.CreateCubeSandboxReq{RuntimeVolumeRestoreMounts: frozen, Annotations: map[string]string{
		constants.CubeAnnotationSnapshotRuntimeVolumeMounts: "caller-forged",
		sandbox.AnnotationPluginVolumeSources:               `[{"name":"data","driver":"s3","private_data":"opaque"}]`,
	}}
	require.NoError(t, hook(context.Background(), "restored-sandbox", "node", "127.0.0.1", req))
	stored, err := sandboxspec.Get(t.Context(), "restored-sandbox")
	require.NoError(t, err)
	require.JSONEq(t, frozen, stored.RuntimeVolumeRestoreMounts)
	require.JSONEq(t, frozen, stored.Annotations[constants.CubeAnnotationSnapshotRuntimeVolumeMounts])
	require.NotContains(t, stored.Annotations, sandbox.AnnotationPluginVolumeSources)
	mounts, err := sandboxspec.RuntimeVolumeMountsForCapture(stored, nil)
	require.NoError(t, err)
	require.Equal(t, []sandboxspec.RuntimeVolumeMount{{VolumeID: "data", VolumeRecordID: 7, ContainerPath: "/data", Readonly: true}}, mounts)
	require.Equal(t, "caller-forged", req.Annotations[constants.CubeAnnotationSnapshotRuntimeVolumeMounts])
	require.Contains(t, req.Annotations, sandbox.AnnotationPluginVolumeSources, "the hook must not mutate its caller")
}
