// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/semaphore"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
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
		missingRaw bool
	}{
		{name: "updated_policy", live: currentPolicy, want: currentPolicy},
		{name: "empty_policy_overrides_original", live: &cubebox.CubeNetworkConfig{}, want: &cubebox.CubeNetworkConfig{}},
		{name: "legacy_missing_live_policy", want: oldPolicy},
		{name: "missing_original_request", live: currentPolicy, want: currentPolicy, missingRaw: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := newCubeboxWithStatusForTest("sb-restart-network", cubeboxstore.Status{StartedAt: 1})
			req := resumeReplaceRequest(sb.ID)
			req.CubeNetworkConfig = cloneCubeNetworkConfig(oldPolicy)
			sb.FirstContainer().Config = proto.Clone(req.Containers[0]).(*cubebox.ContainerConfig)
			require.NoError(t, sb.SetOriginalRequest(req))
			payload := hotplugVolumePayload{VolumeID: "data", ContainerPath: "/data", Driver: "cos", PrivateData: "config", ReadOnly: true}
			_, err := mergeHotplugBinding(sb, payload)
			require.NoError(t, err)
			if tc.missingRaw {
				req, err = sb.CopyOriginalRequest()
				require.NoError(t, err)
				sb.OriginalRequest = nil
			}
			sb.CubeNetworkConfig = cloneCubeNetworkConfig(tc.live)
			raw := append([]byte(nil), sb.OriginalRequest...)
			caller := proto.Clone(req)
			var startup *cubebox.RunCubeSandboxRequest
			flow := &fakeCreateFlow{onCreate: func(opts *workflow.CreateContext) error {
				startup = opts.ReqInfo
				return nil
			}}
			s := queuedRestartServiceForTest(sb, flow)
			rsp, class, effective, err := s.restartClassified(context.Background(), req)
			require.NoError(t, err)
			require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
			require.Equal(t, restartOK, class)
			require.True(t, proto.Equal(tc.want, startup.GetCubeNetworkConfig()), "rebuild must preserve the live policy, including an explicit empty policy")
			complete, err := describeVolumeBinding(startup.GetVolumes(), requestMounts(startup), startup.GetAnnotations(), payload)
			require.NoError(t, err)
			require.True(t, complete, "current policy and confirmed hotplug must survive together")
			require.Equal(t, raw, sb.OriginalRequest)
			require.True(t, proto.Equal(caller, req), "fallback must not change its caller")
			require.True(t, proto.Equal(tc.want, effective.GetCubeNetworkConfig()))
			if tc.live != nil && len(tc.live.Rules) != 0 {
				*effective.CubeNetworkConfig.AllowInternetAccess = true
				effective.CubeNetworkConfig.AllowOut[0] = "changed"
				effective.CubeNetworkConfig.Rules[0].Name = "changed"
				require.True(t, proto.Equal(tc.live, sb.CubeNetworkConfig), "the effective request must not alias live metadata")
				require.True(t, proto.Equal(tc.want, startup.GetCubeNetworkConfig()), "workflow input must be an independent clone")
				require.True(t, proto.Equal(caller, req))
			}
		})
	}
}

func TestQueuedRestartPreservesNetworkPolicyAfterResume(t *testing.T) {
	restoreNumaQueries(t, 0, 1)
	sb := resumableForCreateTest("sb-restart-resumed-network", "1000m", "2Gi")
	initial := resumeReplaceRequest(sb.ID)
	initial.RestartPolicy = restartpolicy.OnFailure
	initial.CubeNetworkConfig = &cubebox.CubeNetworkConfig{AllowInternetAccess: proto.Bool(true)}
	sb.FirstContainer().Config = proto.Clone(initial.Containers[0]).(*cubebox.ContainerConfig)
	require.NoError(t, sb.SetOriginalRequest(initial))
	payload := hotplugVolumePayload{VolumeID: "data", ContainerPath: "/data", Driver: "cos", PrivateData: "config", ReadOnly: true}
	_, err := mergeHotplugBinding(sb, payload)
	require.NoError(t, err)
	// Start at the persisted state produced by Update(network): the live field
	// changed, while OriginalRequest still contains the creation-time policy.
	current := &cubebox.CubeNetworkConfig{AllowInternetAccess: proto.Bool(false), DenyOut: []string{"0.0.0.0/0"}}
	sb.CubeNetworkConfig = cloneCubeNetworkConfig(current)
	raw := append([]byte(nil), sb.OriginalRequest...)
	entry := &storage.SnapshotCatalogEntry{SnapshotID: "snap-restart-resumed-network", SnapshotPath: t.TempDir(), Kind: storage.CatalogKindPauseSnapshot}
	require.NoError(t, storage.WriteSnapshotCatalogFor(cow.BackendXFS, entry))
	t.Cleanup(func() { storage.DeleteSnapshotCatalogFor(cow.BackendXFS, entry.SnapshotID) })
	require.NoError(t, writePauseSandboxSpec(entry.MetaDir, buildPauseSandboxSpec(sb, "pause-network")))
	resume := resumeCreateRequest(sb.ID)
	resume.Annotations[constants.MasterAnnotationPauseSnapshotID] = entry.SnapshotID
	resume.Annotations[constants.MasterAnnotationStorageBackend] = cow.BackendXFS
	resume.Annotations[cubebox.AnnotationPluginVolumeSources] = sb.Annotations[cubebox.AnnotationPluginVolumeSources]
	var startup *cubebox.RunCubeSandboxRequest
	flow := &fakeCreateFlow{onCreate: func(opts *workflow.CreateContext) error {
		startup = opts.ReqInfo
		return nil
	}}
	s, _ := resumeCreateService(t, sb, []*cubeboxstore.CubeBox{sb}, flow, 1, 16000, "8Gi")
	s.expandPauseSnapshotPackageFn = nil // Read and expand the actual packed spec.
	s.engine.AddFlow("destroy", &workflow.Workflow{Name: "destroy", Limiter: semaphore.NewLimiter(1), Steps: []*workflow.Step{{Name: flow.ID(), Actions: []workflow.Flow{flow}}}})
	rsp, err := s.Create(context.Background(), resume)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
	require.True(t, proto.Equal(current, startup.GetCubeNetworkConfig()), "resume must use the updated policy from the pause package")
	// The workflow is a VM double; mark it Running without modelling row creation.
	// Assertions below cover the real service's rebuild input, not a guest NIC.
	require.NoError(t, sb.GetStatus().Update(func(st cubeboxstore.Status) (cubeboxstore.Status, error) {
		st.PausedAt = 0
		st.StartedAt = time.Now().UnixNano()
		return st, nil
	}))
	rsp, err = s.Restart(context.Background(), resume)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
	require.True(t, proto.Equal(current, startup.GetCubeNetworkConfig()), "restart after resume must retain the updated policy")
	complete, err := describeVolumeBinding(startup.GetVolumes(), requestMounts(startup), startup.GetAnnotations(), payload)
	require.NoError(t, err)
	require.True(t, complete)
	require.Equal(t, raw, sb.OriginalRequest, "resume/restart must not rewrite the old request bytes")
	require.Equal(t, 2, flow.createCalls)
}
