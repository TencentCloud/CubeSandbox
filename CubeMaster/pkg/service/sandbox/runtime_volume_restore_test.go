// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	codes "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

const runtimeRestoreTestMounts = `[{"volume_id":"shared","volume_record_id":7,"container_path":"/data","readonly":false}]`

func TestEvacuationRejectsPendingAttachBeforeRebuild(t *testing.T) {
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(sandboxlock.WithLock, func(ctx context.Context, _ string, _ sandboxlock.Options, run func(context.Context) error) error {
		return run(ctx)
	})
	patches.ApplyFunc(sandboxspec.EnsureNoPendingRuntimeAttach, func(context.Context, string) error {
		return sandboxspec.ErrRuntimeAttachPending
	})
	oldCreate := evacuateCreateFn
	t.Cleanup(func() { evacuateCreateFn = oldCreate })
	evacuateCreateFn = func(context.Context, *types.CreateCubeSandboxReq) *types.CreateCubeSandboxRes {
		t.Fatal("pending attach must stop before evacuation Create")
		return nil
	}
	item, err := evacuateToTarget(t.Context(), "source-node", sandboxspec.SpecRow{SandboxID: "pending-attach"},
		restoreSourceTemplate, nil, false, nil, nil, nil, "")
	require.ErrorIs(t, err, sandboxspec.ErrRuntimeAttachPending)
	require.Nil(t, item)
}

func TestRuntimeVolumeRestoreMountsRequireCompleteIdentity(t *testing.T) {
	mounts, err := ParseRuntimeVolumeRestoreMounts(runtimeRestoreTestMounts)
	require.NoError(t, err)
	require.Equal(t, []cubebox.RuntimeVolumeRestoreMount{{VolumeID: "shared", VolumeRecordID: 7, ContainerPath: "/data"}}, mounts)
	for _, raw := range []string{
		`null`, `{}`, `[{"volume_id":"shared","volume_record_id":7,"container_path":"/data"}]`,
		`[{"volume_id":"shared","volume_record_id":0,"container_path":"/data","readonly":false}]`,
		`[{"volume_id":"shared","volume_record_id":7,"container_path":"/","readonly":false}]`,
		`[{"volume_id":"shared","volume_record_id":7,"container_path":"/a/../data","readonly":false}]`,
		`[{"volume_id":"shared","volume_record_id":7,"container_path":"/data","readonly":false},{"volume_id":"shared","volume_record_id":7,"container_path":"/other","readonly":false}]`,
		`[{"volume_id":"shared","volume_record_id":7,"container_path":"/data","readonly":false},{"volume_id":"other","volume_record_id":8,"container_path":"/data/child","readonly":true}]`,
	} {
		t.Run(raw, func(t *testing.T) {
			_, err := ParseRuntimeVolumeRestoreMounts(raw)
			require.Error(t, err)
		})
	}
	rows := map[string]uint{"ordinary": 8}
	merged, err := runtimeVolumeRestoreRows(mounts, rows)
	require.NoError(t, err)
	require.Equal(t, map[string]uint{"ordinary": 8, "shared": 7}, merged)
	require.Equal(t, map[string]uint{"ordinary": 8}, rows, "do not mutate Pause's supplied reservation identities")
	_, err = runtimeVolumeRestoreRows(mounts, map[string]uint{"shared": 99})
	require.Error(t, err)
}

func TestConstructCubeletReqOnlyForwardsTrustedRuntimeRestoreInputs(t *testing.T) {
	ensureSandboxTestConfig(t)
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(resolveVolumeRecord, func(id string) (*models.VolumeRecord, error) {
		return &models.VolumeRecord{ID: 7, VolumeID: id, Driver: "s3"}, nil
	})
	for _, tc := range []struct {
		name       string
		trusted    bool
		rootfsOnly bool
		fsOnly     bool
		evacuation bool
		invalid    bool
	}{
		{name: "caller annotation ignored"},
		{name: "trusted memory restore", trusted: true},
		{name: "internal full rootfs-only replay", trusted: true, rootfsOnly: true, evacuation: true},
		{name: "internal filesystem-only replay", trusted: true, fsOnly: true, evacuation: true},
		{name: "rootfs-only inputs need internal replay", trusted: true, rootfsOnly: true, invalid: true},
		{name: "filesystem-only inputs need internal replay", trusted: true, fsOnly: true, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &types.CreateCubeSandboxReq{
				Request: &types.Request{RequestID: "runtime-restore"}, InstanceType: "cubebox", SnapshotMode: snapshotmode.Full.String(),
				Volumes: []*types.Volume{{Name: "shared"}},
				Containers: []*types.Container{{Name: "main", Resources: &types.Resource{Cpu: "1", Mem: "1Gi"},
					Image: &types.ImageSpec{Image: "busybox:latest"}}},
				Annotations: map[string]string{constants.CubeAnnotationAppSnapshotTemplateID: "snap-data",
					AnnotationPluginVolumeMounts:                 `[{"name":"shared","container_path":"/data","readonly":false}]`,
					cubebox.AnnotationRuntimeVolumeRestoreMounts: "forged"},
				Labels: map[string]string{cubebox.AnnotationRuntimeVolumeRestoreMounts: "forged"},
			}
			if tc.trusted {
				req.RuntimeVolumeRestoreMounts = runtimeRestoreTestMounts
			}
			if tc.rootfsOnly {
				req.Annotations[constants.CubeAnnotationRestoreRootfsOnly] = "true"
			}
			if tc.fsOnly {
				req.SnapshotMode = snapshotmode.FsOnly.String()
			}
			ctx := t.Context()
			if tc.evacuation {
				ctx = withEvacuationReplay(ctx)
			}
			out, err := ConstructCubeletReq(ctx, req)
			if tc.invalid {
				require.Error(t, err)
				require.Nil(t, out)
				return
			}
			require.NoError(t, err)
			require.NotContains(t, out.Labels, cubebox.AnnotationRuntimeVolumeRestoreMounts)
			if tc.trusted {
				require.Equal(t, runtimeRestoreTestMounts, out.Annotations[cubebox.AnnotationRuntimeVolumeRestoreMounts])
			} else {
				require.NotContains(t, out.Annotations, cubebox.AnnotationRuntimeVolumeRestoreMounts)
			}
			require.Nil(t, out.Volumes[0].GetVolumeSource().GetPluginVolume(), "native source is filled from admission's locked row")
		})
	}
	var fromJSON types.CreateCubeSandboxReq
	require.NoError(t, json.Unmarshal([]byte(`{"RuntimeVolumeRestoreMounts":"forged","runtime_volume_restore_mounts":"forged"}`), &fromJSON))
	require.Empty(t, fromJSON.RuntimeVolumeRestoreMounts)
}

func TestRuntimeVolumeSnapshotAdmissionUsesFrozenRowAndLockedDriver(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       snapshotmode.Mode
		rootfsOnly bool
	}{
		{name: "memory restore", mode: snapshotmode.Full},
		{name: "rootfs-only replay", mode: snapshotmode.Full, rootfsOnly: true},
		{name: "filesystem-only replay", mode: snapshotmode.FsOnly},
	} {
		for _, replaced := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/replaced=%t", tc.name, replaced), func(t *testing.T) {
				patches := gomonkey.NewPatches()
				t.Cleanup(patches.Reset)
				db, rowID, c := newGuardedCreateFixture(t, patches)
				require.NoError(t, db.Model(&models.VolumeRecord{}).Where("id = ?", rowID).UpdateColumn("driver", "locked-driver").Error)
				ordinary := models.VolumeRecord{VolumeID: "regular", Name: "regular", Driver: "s3"}
				require.NoError(t, db.Create(&ordinary).Error)
				c.cubeletReq.Annotations[AnnotationPluginVolumeSources] = `[{"name":"shared","driver":"stale-driver"},{"name":"regular","driver":"s3"}]`
				frozenRowID := rowID
				if replaced {
					frozenRowID++
				}
				c.cubeletReq.SnapshotMode = tc.mode.String()
				c.cubeletReq.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] = "snap-data"
				ctx := t.Context()
				if tc.rootfsOnly || tc.mode.IsFsOnly() {
					ctx = withEvacuationReplay(ctx)
				}
				if tc.rootfsOnly {
					c.cubeletReq.Annotations[constants.CubeAnnotationRestoreRootfsOnly] = "true"
				}
				c.cubeletReq.Annotations[cubebox.AnnotationRuntimeVolumeRestoreMounts] = fmt.Sprintf(`[{"volume_id":"shared","volume_record_id":%d,"container_path":"/data","readonly":false}]`, frozenRowID)
				frozen := c.cubeletReq.Annotations[cubebox.AnnotationRuntimeVolumeRestoreMounts]
				c.cubeletReq.Volumes = []*cubebox.Volume{pluginVolumeWireVolume("shared"), pluginVolumeWireVolume("regular")}
				rpcExecuted := false
				patches.ApplyFunc(cubelet.CreatePrepared, func(_ context.Context, _ string, req *cubebox.RunCubeSandboxRequest, admit func() error) (*cubebox.RunCubeSandboxResponse, error) {
					require.NotSame(t, c.cubeletReq, req)
					require.NotContains(t, req.Annotations, cubebox.AnnotationRuntimeVolumeRestoreMounts)
					if err := admit(); err != nil {
						return nil, err
					}
					rpcExecuted = true
					require.Equal(t, "locked-driver", req.GetVolumes()[0].GetVolumeSource().GetPluginVolume().GetDriver())
					require.Nil(t, req.GetVolumes()[1].GetVolumeSource().GetPluginVolume(), "ordinary plugin placeholders keep their existing path")
					var sources []volumeSource
					require.NoError(t, json.Unmarshal([]byte(req.Annotations[AnnotationPluginVolumeSources]), &sources))
					require.ElementsMatch(t, []volumeSource{{Name: "shared", Driver: "locked-driver"}, {Name: "regular", Driver: "s3"}}, sources)
					return &cubebox.RunCubeSandboxResponse{RequestID: req.GetRequestID(),
						Ret:     &codes.Ret{RetCode: codes.ErrorCode_ConcurrentFailed},
						ExtInfo: map[string][]byte{cubebox.ExtVolumeAttachNotStarted: []byte("true")}}, nil
				})
				result, err := createWithVolumeAdmission(ctx, "node", c.cubeletReq, nil, nil)
				require.Equal(t, frozen, c.cubeletReq.Annotations[cubebox.AnnotationRuntimeVolumeRestoreMounts], "the original request keeps frozen identity for retries")
				require.Nil(t, c.cubeletReq.GetVolumes()[0].GetVolumeSource().GetPluginVolume(), "resolved wire sources do not mutate the retry request")
				if replaced {
					require.Error(t, err)
					require.False(t, rpcExecuted)
					require.Nil(t, c.cubeletReq.GetVolumes()[0].GetVolumeSource().GetPluginVolume())
				} else {
					require.NoError(t, err)
					require.True(t, rpcExecuted)
					require.True(t, result.failureSettled)
					rpcExecuted = false
					_, err = createWithVolumeAdmission(ctx, "node", c.cubeletReq, nil, map[string]uint{"shared": rowID + 1})
					require.ErrorContains(t, err, "runtime volume restore identity conflicts with reserved volumes")
					require.False(t, rpcExecuted, "retry must recheck the original frozen identity")
				}
				var row models.VolumeRecord
				require.NoError(t, db.First(&row, rowID).Error)
				require.Zero(t, row.InFlightCreates)
				require.NoError(t, db.First(&ordinary, ordinary.ID).Error)
				require.Zero(t, ordinary.InFlightCreates)
			})
		}
	}
}
