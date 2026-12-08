// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	codes "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func TestMergeHotplugVolumeIntoColdStartSpec(t *testing.T) {
	req := &types.CreateCubeSandboxReq{
		Containers: []*types.Container{{Name: "sandbox"}},
	}
	require.NoError(t, mergeHotplugVolume(req, "data", "/data/vol", "cos", "secret", false))

	complete, err := hotplugSpecComplete(req, "data", "/data/vol", "cos", "secret", false)
	require.NoError(t, err)
	require.True(t, complete)
	require.Len(t, req.Volumes, 1)
	require.Equal(t, "data", req.Volumes[0].Name)
	require.Empty(t, req.Volumes[0].VolumeSource.PluginVolume)
	require.Len(t, req.Containers[0].VolumeMounts, 1)
	require.Equal(t, "/data/vol", req.Containers[0].VolumeMounts[0].GetContainerPath())
	require.False(t, req.Containers[0].VolumeMounts[0].GetReadonly())
	// Persisted specs omit plugin private state.
	require.NotContains(t, req.Annotations, AnnotationPluginVolumeSources)
	require.Contains(t, req.Annotations[AnnotationPluginVolumeMounts], `"container_path":"/data/vol"`)
	require.NotContains(t, req.Annotations, "cube.virtiofs")
	require.NotContains(t, req.Annotations, "cube.propagation.exec.mounts")

	require.NoError(t, mergeHotplugVolume(req, "data", "/data/vol", "cos", "secret", false))
	require.Len(t, req.Volumes, 1)
	require.Len(t, req.Containers[0].VolumeMounts, 1)

	err = mergeHotplugVolume(req, "data", "/elsewhere", "cos", "secret", false)
	require.Error(t, err)
	err = mergeHotplugVolume(req, "data", "/data/vol", "cos", "secret", true)
	require.Error(t, err)
}

func TestHotplugSpecCompleteAcceptsMountWithoutSources(t *testing.T) {
	req := &types.CreateCubeSandboxReq{
		Volumes: []*types.Volume{{Name: "data", VolumeSource: &types.VolumeSource{}}},
		Containers: []*types.Container{{
			Name:         "sandbox",
			VolumeMounts: []*cubeboxv1.VolumeMounts{{Name: "data", ContainerPath: "/data/vol"}},
		}},
		Annotations: map[string]string{
			AnnotationPluginVolumeMounts: `[{"name":"data","container_path":"/data/vol"}]`,
		},
	}
	// Create-time mounts omit plugin-volume-sources and still count as complete.
	complete, err := hotplugSpecComplete(req, "data", "/data/vol", "cos", "secret", false)
	require.NoError(t, err)
	require.True(t, complete)

	complete, err = hotplugSpecComplete(req, "data", "/other", "cos", "secret", false)
	require.Error(t, err)
	require.False(t, complete)

	req.Annotations[AnnotationPluginVolumeSources] = `[{"name":"data","driver":"s3"}]`
	_, err = hotplugSpecComplete(req, "data", "/data/vol", "cos", "secret", false)
	require.Error(t, err, "a stored source with a different driver must conflict")
}

func TestVolumeRefEventIsReferencedOne(t *testing.T) {
	events, err := volumeRefEvent("data")
	require.NoError(t, err)
	require.JSONEq(t, `[{"volume_id":"data","referenced":1}]`, string(events[refcount.ExtInfoKey]))
}

func TestAttachVolumeReconcilesLostReply(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     string
		wantRef    int64
		wantCode   int
		wantStored bool
	}{
		{"node attached", cubeboxv1.VolumeAttachStatusAttached, 1, int(errorcode.ErrorCode_Success), true},
		{"node did not attach", cubeboxv1.VolumeAttachStatusAbsent, 0, int(errorcode.ErrorCode_ReqCubeAPIFailed), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()

			db, err := gorm.Open(sqlite.Open(":memory:"))
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { _ = sqlDB.Close() })
			require.NoError(t, db.AutoMigrate(&models.VolumeRecord{}))
			require.NoError(t, db.Create(&models.VolumeRecord{
				VolumeID: "data", Name: "data", Driver: "s3", PrivateData: "secret",
			}).Error)
			patches.ApplyFunc(dao.Default, func() *gorm.DB { return db })

			spec := &types.CreateCubeSandboxReq{Containers: []*types.Container{{Name: "sandbox"}}}
			patches.ApplyFunc(sandboxspec.Get, func(context.Context, string) (*types.CreateCubeSandboxReq, error) {
				return spec, nil
			})
			var stored *types.CreateCubeSandboxReq
			patches.ApplyFunc(sandboxspec.Put, func(_ context.Context, _ string, req *types.CreateCubeSandboxReq, _ sandboxspec.PutOptions) error {
				stored = req
				return nil
			})

			probes := 0
			patches.ApplyFunc(cubelet.UpdateWithTimeout, func(_ context.Context, _ string, req *cubeboxv1.UpdateCubeSandboxRequest, _ time.Duration) (*cubeboxv1.UpdateCubeSandboxResponse, error) {
				switch req.GetAnnotations()[constants.CubeAnnotationsUpdateAction] {
				case updateActionAttachVolume:
					return nil, errors.New("deadline exceeded")
				case updateActionAttachVolumeStatus:
					probes++
					return &cubeboxv1.UpdateCubeSandboxResponse{
						Ret:     &codes.Ret{RetCode: codes.ErrorCode_Success},
						ExtInfo: map[string][]byte{cubeboxv1.ExtVolumeAttachStatus: []byte(tc.status)},
					}, nil
				default:
					t.Fatalf("unexpected action %q", req.GetAnnotations()[constants.CubeAnnotationsUpdateAction])
					return nil, nil
				}
			})

			ret := attachVolumeOnNode(context.Background(), &types.AttachVolumeRequest{
				RequestID: "req-1", SandboxID: "sb-1", VolumeID: "data", ContainerPath: "/data",
			}, "host-1", "127.0.0.1")

			require.Equal(t, tc.wantCode, ret.RetCode, ret.RetMsg)
			require.Equal(t, 1, probes)
			var row models.VolumeRecord
			require.NoError(t, db.Where("volume_id = ?", "data").First(&row).Error)
			require.EqualValues(t, tc.wantRef, row.RefCount)
			require.Zero(t, row.InFlightCreates)
			if tc.wantStored {
				require.Same(t, spec, stored)
				require.NotContains(t, stored.Annotations, AnnotationPluginVolumeSources)
				require.Contains(t, stored.Annotations[AnnotationPluginVolumeMounts], `"container_path":"/data"`)
			} else {
				require.Nil(t, stored)
			}
		})
	}
}

func TestHotplugVolumeRejectsASecondContainer(t *testing.T) {
	req := &types.CreateCubeSandboxReq{
		Containers: []*types.Container{{Name: "a"}, {Name: "b"}},
	}
	err := mergeHotplugVolume(req, "data", "/data/vol", "cos", "", false)
	require.Error(t, err)
	require.Empty(t, req.Volumes)
}

func TestCopyResumePluginAnnotations(t *testing.T) {
	out := &cubeboxv1.RunCubeSandboxRequest{}
	createReq := &types.CreateCubeSandboxReq{
		Annotations: map[string]string{
			AnnotationPluginVolumeSources: `[{"name":"data","driver":"cos","private_data":"secret"}]`,
			AnnotationPluginVolumeMounts:  `[{"name":"data","container_path":"/data/vol"}]`,
		},
	}
	copyResumePluginAnnotations(out, createReq)
	require.Equal(t, createReq.Annotations[AnnotationPluginVolumeSources], out.Annotations[AnnotationPluginVolumeSources])
	require.Equal(t, createReq.Annotations[AnnotationPluginVolumeMounts], out.Annotations[AnnotationPluginVolumeMounts])

	out.Annotations[AnnotationPluginVolumeSources] = `[{"name":"kept","driver":"cos"}]`
	copyResumePluginAnnotations(out, createReq)
	require.Equal(t, `[{"name":"kept","driver":"cos"}]`, out.Annotations[AnnotationPluginVolumeSources])
}

func TestValidateMasterHotplugAllowsALongVolumeID(t *testing.T) {
	id := "volume-name-that-is-longer-than-thirty-six-bytes"
	require.Greater(t, len(id), 36)
	require.NoError(t, validateMasterHotplug(id, "/data/vol"))
	require.Error(t, validateMasterHotplug("a/b", "/data/vol"))
	require.Error(t, validateMasterHotplug("data", "relative"))
	require.Error(t, validateMasterHotplug("data", "/"))
}
