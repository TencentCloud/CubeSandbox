// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func TestQueuedRestartPreservesCurrentNetworkPolicy(t *testing.T) {
	restoreNumaQueries(t, 0, 1)
	oldPolicy := &cubebox.CubeNetworkConfig{AllowInternetAccess: proto.Bool(true), AllowOut: []string{"0.0.0.0/0"}}
	currentPolicy := &cubebox.CubeNetworkConfig{
		AllowInternetAccess: proto.Bool(false),
		AllowOut:            []string{"10.0.0.0/8"},
		DenyOut:             []string{"192.0.2.0/24"},
		Rules:               []*cubebox.EgressRule{{Name: "current-rule"}},
	}
	for _, tc := range []struct {
		name       string
		live, want *cubebox.CubeNetworkConfig
	}{
		{name: "updated_policy", live: currentPolicy, want: currentPolicy},
		{name: "empty_policy_overrides_original", live: &cubebox.CubeNetworkConfig{}, want: &cubebox.CubeNetworkConfig{}},
		{name: "legacy_missing_live_policy", want: oldPolicy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := newCubeboxWithStatusForTest("sb-restart-network", cubeboxstore.Status{StartedAt: 1})
			req := resumeReplaceRequest(sb.ID)
			req.CubeNetworkConfig = oldPolicy
			setupQueuedRestart(t, sb, req)
			sb.CubeNetworkConfig = cloneCubeNetworkConfig(tc.live)
			raw := append([]byte(nil), sb.OriginalRequest...)
			flow := &restartRecordingFlow{}
			s := queuedRestartServiceForTest(sb, flow)
			rsp, class, err := s.restartClassified(t.Context(), sb.ID)
			require.NoError(t, err)
			require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
			require.Equal(t, restartOK, class)
			require.Equal(t, 1, flow.createCalls)
			got := flow.startup.ReqInfo.GetCubeNetworkConfig()
			require.True(t, proto.Equal(tc.want, got), "rebuild policy: got %v, want %v", got, tc.want)
			if len(got.GetRules()) != 0 {
				*got.AllowInternetAccess = true
				got.AllowOut[0] = "changed"
				got.Rules[0].Name = "changed"
			}
			require.True(t, proto.Equal(tc.live, sb.CubeNetworkConfig), "workflow input must not alias live metadata")
			require.Equal(t, raw, sb.OriginalRequest)
		})
	}
}

func TestQueuedRestartPreservesNetworkPolicyAfterResume(t *testing.T) {
	restoreNumaQueries(t, 0, 1)
	sb := resumableForCreateTest("sb-restart-resumed-network", "1000m", "2Gi")
	initial := resumeReplaceRequest(sb.ID)
	initial.CubeNetworkConfig = &cubebox.CubeNetworkConfig{AllowInternetAccess: proto.Bool(true)}
	setupQueuedRestart(t, sb, initial)
	payload := hotplugVolumePayload{VolumeID: "data", ContainerPath: "/data", Driver: "cos", PrivateData: "config", ReadOnly: true}
	_, err := mergeHotplugBinding(sb, payload)
	require.NoError(t, err)
	// Update(network) changes the live field, leaving the original request intact.
	paused := &cubebox.CubeNetworkConfig{AllowInternetAccess: proto.Bool(false), DenyOut: []string{"0.0.0.0/0"}}
	sb.CubeNetworkConfig = cloneCubeNetworkConfig(paused)
	raw := append([]byte(nil), sb.OriginalRequest...)
	entry := &storage.SnapshotCatalogEntry{SnapshotID: "snap-restart-resumed-network", SnapshotPath: t.TempDir(), Kind: storage.CatalogKindPauseSnapshot}
	require.NoError(t, storage.WriteSnapshotCatalogFor(cow.BackendXFS, entry))
	t.Cleanup(func() { storage.DeleteSnapshotCatalogFor(cow.BackendXFS, entry.SnapshotID) })
	require.NoError(t, writePauseSandboxSpec(entry.MetaDir, buildPauseSandboxSpec(sb, "pause-network")))
	resume := resumeCreateRequest(sb.ID)
	resume.Annotations[constants.MasterAnnotationPauseSnapshotID] = entry.SnapshotID
	resume.Annotations[constants.MasterAnnotationStorageBackend] = cow.BackendXFS
	resume.Annotations[cubebox.AnnotationPluginVolumeSources] = sb.Annotations[cubebox.AnnotationPluginVolumeSources]
	flow := &restartRecordingFlow{}
	s, _ := resumeCreateService(t, sb, []*cubeboxstore.CubeBox{sb}, flow, 1, 16000, "8Gi")
	s.expandPauseSnapshotPackageFn = nil // Expand the actual packed spec.
	addRestartDestroyFlow(s, flow)
	rsp, err := s.Create(t.Context(), resume)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
	require.Equal(t, 1, flow.createCalls)
	require.True(t, proto.Equal(paused, flow.startup.ReqInfo.GetCubeNetworkConfig()))

	// The fake flow did not create a new row. Mark it running and change the
	// policy again so neither the expanded resume request nor the original can pass.
	require.NoError(t, sb.GetStatus().Update(func(st cubeboxstore.Status) (cubeboxstore.Status, error) {
		st.PausedAt = 0
		st.StartedAt = time.Now().UnixNano()
		return st, nil
	}))
	updated := &cubebox.CubeNetworkConfig{AllowInternetAccess: proto.Bool(false), AllowOut: []string{"10.0.0.0/8"}}
	sb.CubeNetworkConfig = cloneCubeNetworkConfig(updated)
	rsp, class, err := s.restartClassified(t.Context(), sb.ID)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
	require.Equal(t, restartOK, class)
	require.Equal(t, 1, flow.destroyCalls)
	require.Equal(t, 2, flow.createCalls)
	startup := flow.startup.ReqInfo
	require.True(t, proto.Equal(updated, startup.GetCubeNetworkConfig()), "restart must pick up the policy applied after resume")
	requireRestartBinding(t, startup, payload)
	require.Equal(t, raw, sb.OriginalRequest)
}
