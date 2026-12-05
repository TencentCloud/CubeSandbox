// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"google.golang.org/protobuf/proto"
)

func TestRuntimeVolumeStartupPersistence(t *testing.T) {
	for _, failure := range []string{"", "save", "report", "bad_source", "conflicting_source", "bad_original", "no_original"} {
		t.Run(failure, func(t *testing.T) {
			s, manager, req, source, mount := runtimeVolumeFixture(t)
			sb := manager.cb
			oldSources := `[{"name":"existing","driver":"existing-driver","private_data":"existing-secret"}]`
			if failure == "bad_source" {
				oldSources = `{broken`
			} else if failure == "conflicting_source" {
				oldSources = `[{"name":"dataset","driver":"other-driver","private_data":"old-secret"}]`
			}
			sb.AddAnnotations(map[string]string{cubebox.AnnotationPluginVolumeSources: oldSources, "preserved": "value"})
			original := &cubebox.RunCubeSandboxRequest{
				RequestID: "original-create", RestartPolicy: "always",
				Containers:  []*cubebox.ContainerConfig{{VolumeMounts: sb.FirstContainer().Config.VolumeMounts}},
				Annotations: map[string]string{"preserved": "original", constants.MasterAnnotationsImagetoken: "image-secret", "cube.image.token": "other-image-secret"},
			}
			if failure != "no_original" {
				// Exercise the secret-stripping path again when Attach updates an older row.
				encoded, err := proto.Marshal(original)
				require.NoError(t, err)
				sb.OriginalRequest = encoded
			}
			if failure == "bad_original" {
				sb.OriginalRequest = []byte{0xff}
			}
			oldOriginal := append([]byte(nil), sb.OriginalRequest...)
			receipts := map[string]runtimeVolumeReceipt{req.RequestID: {Binding: mount.binding, Outcome: "pending"}}
			require.NoError(t, s.saveRuntimeVolumeReceipts(t.Context(), sb, receipts))
			if failure == "save" {
				manager.saveErr = errors.New("save failed")
			}
			saveCalls := manager.saveCalls
			reports := 0
			rsp := s.finishRuntimeVolumeAttach(t.Context(), sb, source, mount, receipts,
				&cubebox.UpdateCubeSandboxResponse{RequestID: req.RequestID, Ret: &errorcode.Ret{}},
				func(string, string, []string) ([]string, error) {
					require.Equal(t, saveCalls, manager.saveCalls, "reference reports are claimed before saving startup inputs and the receipt")
					reports++
					if failure == "report" {
						return nil, errors.New("report failed")
					}
					return []string{source.VolumeID}, nil
				})
			stored, err := runtimeVolumeReceipts(sb)
			require.NoError(t, err)
			require.Equal(t, "value", sb.Annotations["preserved"])
			require.NotContains(t, sb.Annotations[runtimeVolumeReceiptsAnnotation], source.PrivateData)
			if failure != "" && failure != "no_original" {
				require.Equal(t, errorcode.ErrorCode_Unknown, rsp.Ret.RetCode)
				require.Equal(t, "pending", stored[req.RequestID].Outcome)
				require.Equal(t, oldSources, sb.Annotations[cubebox.AnnotationPluginVolumeSources])
				require.Equal(t, oldOriginal, sb.OriginalRequest)
				require.Empty(t, sb.Volumes)
				require.Len(t, sb.FirstContainer().Config.VolumeMounts, 1)
				require.Empty(t, rsp.ExtInfo)
				if failure == "bad_source" || failure == "conflicting_source" || failure == "bad_original" {
					require.Zero(t, reports, "invalid startup inputs must not claim reference reports")
					require.Equal(t, saveCalls, manager.saveCalls)
				} else if failure == "save" {
					require.Equal(t, saveCalls+1, manager.saveCalls)
				}
				return
			}
			require.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode)
			require.Equal(t, "published", stored[req.RequestID].Outcome)
			require.Equal(t, saveCalls+1, manager.saveCalls, "startup inputs and receipt share one save")
			sources, err := runtimeVolumePluginSources(sb.Annotations[cubebox.AnnotationPluginVolumeSources])
			require.NoError(t, err)
			require.Equal(t, []runtimeVolumePluginSource{
				{Name: "existing", Driver: "existing-driver", PrivateData: "existing-secret"},
				{Name: source.VolumeID, Driver: source.Driver, PrivateData: source.PrivateData},
			}, sources)
			if failure == "no_original" {
				require.Empty(t, sb.OriginalRequest)
				return
			}
			updated, err := sb.CopyOriginalRequest()
			require.NoError(t, err)
			require.Equal(t, original.RequestID, updated.RequestID)
			require.Equal(t, original.RestartPolicy, updated.RestartPolicy)
			require.Equal(t, "original", updated.Annotations["preserved"])
			require.NotContains(t, updated.Annotations, constants.MasterAnnotationsImagetoken)
			require.NotContains(t, updated.Annotations, "cube.image.token")
			require.Equal(t, sb.Annotations[cubebox.AnnotationPluginVolumeSources], updated.Annotations[cubebox.AnnotationPluginVolumeSources])
			require.True(t, proto.Equal(sb.Volumes[0], updated.Volumes[0]))
			require.True(t, proto.Equal(sb.FirstContainer().Config.VolumeMounts[1], updated.Containers[0].VolumeMounts[1]))
			require.NotContains(t, updated.Annotations, runtimeVolumeReceiptsAnnotation)
		})
	}
}

func TestRuntimeVolumeLegacyStartupRequestProjectsCurrentInputs(t *testing.T) {
	s, manager, _, source, mount := runtimeVolumeFixture(t)
	require.Empty(t, manager.cb.OriginalRequest)
	confirmRuntimeVolumeForTest(t, s, manager.cb, source, mount)
	cached := &cubebox.RunCubeSandboxRequest{RequestID: "restart-attempt", RestartPolicy: "always",
		Containers:  []*cubebox.ContainerConfig{{Args: []string{"preserved"}}},
		Annotations: map[string]string{"preserved": "cached", runtimeVolumeReceiptsAnnotation: "stale"}}
	projected, err := runtimeVolumeStartupRequest(manager.cb, cached)
	require.NoError(t, err)
	require.Equal(t, cached.RequestID, projected.RequestID)
	require.Equal(t, cached.RestartPolicy, projected.RestartPolicy)
	require.Equal(t, cached.Containers[0].Args, projected.Containers[0].Args)
	require.Equal(t, "cached", projected.Annotations["preserved"])
	require.NotContains(t, projected.Annotations, runtimeVolumeReceiptsAnnotation)
	require.Equal(t, "stale", cached.Annotations[runtimeVolumeReceiptsAnnotation])
	require.Empty(t, cached.Volumes)
	require.Len(t, projected.Volumes, 1)
	require.Len(t, projected.Containers[0].VolumeMounts, 2)
	projected.Volumes[0].Name = "changed"
	projected.Containers[0].VolumeMounts[1].ContainerPath = "/changed"
	require.Equal(t, source.VolumeID, manager.cb.Volumes[0].Name)
	require.Equal(t, mount.containerPath, manager.cb.FirstContainer().Config.VolumeMounts[1].ContainerPath)
	for _, annotation := range []string{"broken", `{"request":{"outcome":"pending"}}`} {
		manager.cb.AddAnnotations(map[string]string{runtimeVolumeReceiptsAnnotation: annotation})
		projected, err := runtimeVolumeStartupRequest(manager.cb, cached)
		require.Error(t, err)
		require.Nil(t, projected)
	}
}

func TestRuntimeVolumeStartupRequestWithoutReceipts(t *testing.T) {
	_, manager, _, _, _ := runtimeVolumeFixture(t)
	req := &cubebox.RunCubeSandboxRequest{RequestID: "ordinary", Annotations: map[string]string{"preserved": "value"}}
	got, err := runtimeVolumeStartupRequest(manager.cb, req)
	require.NoError(t, err)
	require.Same(t, req, got)
}

func TestRuntimeVolumeStartupSaveFailurePreservesConfirmedVolume(t *testing.T) {
	s, manager, req, source, mount := runtimeVolumeFixture(t)
	sb := manager.cb
	require.NoError(t, sb.SetOriginalRequest(&cubebox.RunCubeSandboxRequest{
		Containers: []*cubebox.ContainerConfig{proto.Clone(sb.FirstContainer().Config).(*cubebox.ContainerConfig)},
	}))
	receipts := confirmRuntimeVolumeForTest(t, s, sb, source, mount)
	takeReports := func(string, string, []string) ([]string, error) { return nil, nil }
	oldOriginal := append([]byte(nil), sb.OriginalRequest...)
	oldSources := sb.Annotations[cubebox.AnnotationPluginVolumeSources]
	firstVolume := proto.Clone(sb.Volumes[0]).(*cubebox.Volume)
	firstMount := proto.Clone(sb.FirstContainer().Config.VolumeMounts[1]).(*cubebox.VolumeMounts)

	source.VolumeID = "second-volume"
	mount.binding.VolumeID, mount.binding.VolumeRecordID, mount.binding.RequestID = source.VolumeID, 8, "second-request"
	mount.containerPath, mount.binding.ContainerPath = "/second", "/second"
	receipts[mount.binding.RequestID] = runtimeVolumeReceipt{Binding: mount.binding, Outcome: "pending"}
	require.NoError(t, s.saveRuntimeVolumeReceipts(t.Context(), sb, receipts))
	manager.saveErr = errors.New("publication receipt failed")
	rsp := s.finishRuntimeVolumeAttach(t.Context(), sb, source, mount, receipts,
		&cubebox.UpdateCubeSandboxResponse{Ret: &errorcode.Ret{}}, takeReports)
	require.Equal(t, errorcode.ErrorCode_Unknown, rsp.GetRet().GetRetCode())
	require.Equal(t, oldOriginal, sb.OriginalRequest)
	require.Equal(t, oldSources, sb.Annotations[cubebox.AnnotationPluginVolumeSources])
	require.Len(t, sb.Volumes, 1)
	require.True(t, proto.Equal(firstVolume, sb.Volumes[0]))
	require.Len(t, sb.FirstContainer().Config.VolumeMounts, 2)
	require.True(t, proto.Equal(firstMount, sb.FirstContainer().Config.VolumeMounts[1]))
	stored, err := runtimeVolumeReceipts(sb)
	require.NoError(t, err)
	require.Equal(t, "published", stored[req.RequestID].Outcome)
	require.Equal(t, "pending", stored[mount.binding.RequestID].Outcome)

	manager.saveErr = nil
	rsp = s.finishRuntimeVolumeAttach(t.Context(), sb, source, mount, stored,
		&cubebox.UpdateCubeSandboxResponse{Ret: &errorcode.Ret{}}, takeReports)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode())
	updated, err := sb.CopyOriginalRequest()
	require.NoError(t, err)
	require.Len(t, updated.Volumes, 2)
	require.True(t, proto.Equal(firstVolume, updated.Volumes[0]))
	require.Equal(t, source.VolumeID, updated.Volumes[1].Name)
	require.Len(t, updated.Containers[0].VolumeMounts, 3)
	require.True(t, proto.Equal(firstMount, updated.Containers[0].VolumeMounts[1]))
	require.Equal(t, "/second", updated.Containers[0].VolumeMounts[2].ContainerPath)
}

func TestMergeRuntimeVolumePluginSource(t *testing.T) {
	_, _, _, source, _ := runtimeVolumeFixture(t)
	raw, err := json.Marshal([]runtimeVolumePluginSource{{Name: source.VolumeID, Driver: source.Driver, PrivateData: source.PrivateData}})
	require.NoError(t, err)
	merged, err := mergeRuntimeVolumePluginSource(string(raw), source)
	require.NoError(t, err)
	require.Equal(t, string(raw), merged, "matching sources must not be appended again")
	merged, err = mergeRuntimeVolumePluginSource("null", source)
	require.NoError(t, err, "legacy null source metadata represents an empty list")
	require.JSONEq(t, string(raw), merged)
	for _, raw := range []string{`{}`, `[{"name":"missing-driver"}]`, `[{"name":"same","driver":"a"},{"name":"same","driver":"b"}]`, `[{"name":"same","driver":"a"},{"name":"same","driver":"a"}]`} {
		_, err := mergeRuntimeVolumePluginSource(raw, source)
		require.Error(t, err)
	}
}
