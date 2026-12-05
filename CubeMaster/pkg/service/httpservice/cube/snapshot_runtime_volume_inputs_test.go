// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

func runtimeVolumeSnapshotInputFixture() *types.CreateCubeSandboxReq {
	return &types.CreateCubeSandboxReq{Backend: "xfs", Annotations: map[string]string{
		constants.CubeAnnotationSnapshotRuntimeVolumeMounts: `[{"volume_id":"data","volume_record_id":7,"container_path":"/data","readonly":true}]`,
		sandbox.AnnotationPluginVolumeMounts:                `[{"name":"data","container_path":"/data","readonly":true}]`,
	}, Volumes: []*types.Volume{{Name: "data"}}, Containers: []*types.Container{{Name: "main",
		Resources:    &types.Resource{Cpu: "1000m", Mem: "512Mi"},
		VolumeMounts: []*cubebox.VolumeMounts{{Name: "data", ContainerPath: "/data", Readonly: true}}}}}
}

func TestSnapshotRuntimeVolumeInputsMatchSavedMounts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*types.CreateCubeSandboxReq)
	}{
		{name: "valid"},
		{name: "missing readonly", change: func(req *types.CreateCubeSandboxReq) {
			req.Annotations[constants.CubeAnnotationSnapshotRuntimeVolumeMounts] = `[{"volume_id":"data","volume_record_id":7,"container_path":"/data"}]`
		}},
		{name: "different plugin path", change: func(req *types.CreateCubeSandboxReq) {
			req.Annotations[sandbox.AnnotationPluginVolumeMounts] = `[{"name":"data","container_path":"/other","readonly":true}]`
		}},
		{name: "different container mode", change: func(req *types.CreateCubeSandboxReq) { req.Containers[0].VolumeMounts[0].Readonly = false }},
		{name: "missing volume", change: func(req *types.CreateCubeSandboxReq) { req.Volumes = nil }},
		{name: "non-plugin source", change: func(req *types.CreateCubeSandboxReq) {
			req.Volumes[0].VolumeSource = &types.VolumeSource{EmptyDir: &types.EmptyDirVolumeSource{}}
		}},
		{name: "missing container", change: func(req *types.CreateCubeSandboxReq) { req.Containers = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := runtimeVolumeSnapshotInputFixture()
			if tc.change != nil {
				tc.change(req)
			}
			raw, err := sandbox.SnapshotRuntimeVolumeRestoreInputs(req)
			if tc.change != nil {
				require.Error(t, err)
				require.Empty(t, raw)
			} else {
				require.NoError(t, err)
				require.JSONEq(t, req.Annotations[constants.CubeAnnotationSnapshotRuntimeVolumeMounts], raw)
			}
		})
	}
}

func TestSnapshotRuntimeVolumeInputsUseTrustedTemplateBranch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    snapshotmode.Mode
		invalid bool
	}{
		{name: "full", mode: snapshotmode.Full},
		{name: "filesystem-only", mode: snapshotmode.FsOnly},
		{name: "invalid full binding keeps conflict classification", mode: snapshotmode.Full, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(templatecenter.GetTemplateRequest, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
				req := runtimeVolumeSnapshotInputFixture()
				if tc.invalid {
					req.Containers[0].VolumeMounts[0].Readonly = false
				}
				return req, nil
			})
			patches.ApplyFunc(templatecenter.GetTemplateKind, func(context.Context, string) (string, error) {
				return templatecenter.TemplateKindSnapshot, nil
			})
			patches.ApplyFunc(templatecenter.EnsureTemplateLocalityReady, func(context.Context, string, string) error { return nil })
			oldSource, oldReady, oldReplica := getSnapshotRestoreSourceFn, ensureSnapshotReadyForNewUseFn, resolveSnapshotReadyReplicaFn
			t.Cleanup(func() {
				getSnapshotRestoreSourceFn, ensureSnapshotReadyForNewUseFn, resolveSnapshotReadyReplicaFn = oldSource, oldReady, oldReplica
			})
			getSnapshotRestoreSourceFn = func(context.Context, string) (*templatecenter.RestoreSource, error) {
				return &templatecenter.RestoreSource{Mode: tc.mode, Backend: "xfs", OriginNodeID: "node-a", OriginNodeIP: "127.0.0.1"}, nil
			}
			ensureSnapshotReadyForNewUseFn = func(context.Context, string) error { return nil }
			resolveSnapshotReadyReplicaFn = func(context.Context, string, string) (templatecenter.ReplicaStatus, error) {
				return templatecenter.ReplicaStatus{NodeID: "node-a"}, nil
			}
			req := &types.CreateCubeSandboxReq{RuntimeVolumeRestoreMounts: "stale",
				Annotations: map[string]string{cubebox.AnnotationRuntimeVolumeRestoreMounts: "caller-forged"}}
			err := dealCubeboxCreateReqWithTemplateCenter(t.Context(), "snap-data", req)
			if tc.invalid {
				require.ErrorIs(t, err, templatecenter.ErrTemplateAttemptInProgress)
				require.Empty(t, req.RuntimeVolumeRestoreMounts)
				return
			}
			require.NoError(t, err)
			require.NotContains(t, req.Annotations, cubebox.AnnotationRuntimeVolumeRestoreMounts)
			require.NotContains(t, req.Annotations, constants.CubeAnnotationSnapshotRuntimeVolumeMounts)
			if tc.mode.HasMemory() {
				var mounts []cubebox.RuntimeVolumeRestoreMount
				require.NoError(t, json.Unmarshal([]byte(req.RuntimeVolumeRestoreMounts), &mounts))
				require.Equal(t, []cubebox.RuntimeVolumeRestoreMount{{VolumeID: "data", VolumeRecordID: 7, ContainerPath: "/data", Readonly: true}}, mounts)
			} else {
				require.Empty(t, req.RuntimeVolumeRestoreMounts)
				require.Empty(t, req.Volumes)
			}
		})
	}
}
