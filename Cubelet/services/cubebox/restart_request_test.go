// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/semaphore"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	volumeplugin "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/volumeplugin/v1"
	"google.golang.org/protobuf/proto"
)

func restartRequestService(t *testing.T, sb *cubeboxstore.CubeBox, flow *fakeCreateFlow) (*service, *fakeCubeboxAPI) {
	t.Helper()
	_, err := config.Init("", true)
	require.NoError(t, err)
	s := createServiceForTest(sb, flow, time.Minute)
	s.engine.AddFlow("destroy", &workflow.Workflow{
		Name: "destroy", Limiter: semaphore.NewLimiter(1),
		Steps: []*workflow.Step{{Name: flow.ID(), Actions: []workflow.Flow{flow}}},
	})
	return s, s.cubeboxMgr.cubeboxManger.(*fakeCubeboxAPI)
}

func requireRestartForTest(t *testing.T, s *service, req *cubebox.RunCubeSandboxRequest, wantClass restartClass, wantCode errorcode.ErrorCode) *cubebox.RunCubeSandboxResponse {
	t.Helper()
	rsp, class, err := s.restartClassified(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, wantClass, class)
	require.Equal(t, wantCode, rsp.GetRet().GetRetCode())
	return rsp
}

func TestRestartUsesSavedVolumeInputsOnEveryAttempt(t *testing.T) {
	for _, tc := range []struct {
		name      string
		readOnly  bool
		failFirst bool
	}{
		{name: "RO consecutive restarts", readOnly: true},
		{name: "RW consecutive restarts"},
		{name: "RO create writes row then fails", readOnly: true, failFirst: true},
		{name: "RW create writes row then fails", failFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cached := resumeReplaceRequest("sb-request")
			cached.RestartPolicy = "always"
			cached.Containers[0].Args = []string{"before-attach"}
			cachedBefore := proto.Clone(cached)
			saved := proto.Clone(cached).(*cubebox.RunCubeSandboxRequest)
			saved.RequestID = "original-create"
			saved.Containers[0].Args = []string{"saved-command"}
			saved.Volumes = []*cubebox.Volume{{Name: "dataset", VolumeSource: &cubebox.VolumeSource{
				PluginVolume: &volumeplugin.PluginVolumeSource{Driver: "test-driver"},
			}}}
			saved.Containers[0].VolumeMounts = []*cubebox.VolumeMounts{{Name: "dataset", ContainerPath: "/data", Readonly: tc.readOnly}}
			saved.Annotations[cubebox.AnnotationPluginVolumeSources] = `[{"name":"dataset","driver":"test-driver","private_data":"saved-source"}]`

			// This is the retained/rebuilt row: old receipts and containers are
			// absent. The test exercises request continuity, not a live VM.
			sb := &cubeboxstore.CubeBox{
				Metadata:      cubeboxstore.Metadata{ID: "sb-request", SandboxID: "sb-request"},
				ContainersMap: &cubeboxstore.ContainersMap{},
			}
			require.NoError(t, sb.SetOriginalRequest(saved))
			originalBytes := append([]byte(nil), sb.OriginalRequest...)
			want := proto.Clone(saved).(*cubebox.RunCubeSandboxRequest)
			want.RequestID = cached.RequestID
			flow := &fakeCreateFlow{}
			s, store := restartRequestService(t, sb, flow)
			flow.onCreate = func(opts *workflow.CreateContext) error {
				require.True(t, opts.IsRestart)
				require.True(t, proto.Equal(want, opts.ReqInfo), "attempt %d lost saved startup inputs", flow.createCalls)
				next := &cubeboxstore.CubeBox{
					Metadata:      cubeboxstore.Metadata{ID: opts.SandboxID, SandboxID: opts.SandboxID},
					ContainersMap: &cubeboxstore.ContainersMap{},
				}
				applyRestartBookkeeping(next, opts.RestartPrior, true)
				require.NoError(t, store.Save(t.Context(), next))
				if tc.failFirst && flow.createCalls == 1 {
					return ret.Err(errorcode.ErrorCode_CreateContainerFailed, "guest did not become ready")
				}
				return nil
			}
			for attempt := 0; attempt < 2; attempt++ {
				wantClass, wantCode := restartOK, errorcode.ErrorCode_Success
				if tc.failFirst && attempt == 0 {
					wantClass, wantCode = restartCreateFailed, errorcode.ErrorCode_CreateContainerFailed
				}
				rsp := requireRestartForTest(t, s, cached, wantClass, wantCode)
				require.Equal(t, cached.RequestID, rsp.RequestID)
				require.Equal(t, originalBytes, store.cb.OriginalRequest, "attempt request ID must not replace the saved create request")
				require.True(t, proto.Equal(cachedBefore, cached), "restart must not update its caller's cached request")
			}
			require.Equal(t, 2, flow.createCalls)
			require.Equal(t, 2, flow.destroyCalls)
		})
	}
}

func TestRestartSavedRequestCompatibility(t *testing.T) {
	for _, mode := range []string{"no original request", "ordinary multiple containers", "saved request without desired ID"} {
		t.Run(mode, func(t *testing.T) {
			cached := resumeReplaceRequest("sb-request")
			cached.RestartPolicy = "always"
			want := proto.Clone(cached).(*cubebox.RunCubeSandboxRequest)
			sb := &cubeboxstore.CubeBox{
				Metadata:      cubeboxstore.Metadata{ID: "sb-request", SandboxID: "sb-request"},
				ContainersMap: &cubeboxstore.ContainersMap{},
			}
			if mode != "no original request" {
				saved := proto.Clone(cached).(*cubebox.RunCubeSandboxRequest)
				saved.RequestID = "original-create"
				if mode == "ordinary multiple containers" {
					worker := proto.Clone(saved.Containers[0]).(*cubebox.ContainerConfig)
					worker.Name = "worker"
					saved.Containers = append(saved.Containers, worker)
				} else {
					delete(saved.Annotations, constants.MasterAnnotationDesiredSandboxID)
				}
				require.NoError(t, sb.SetOriginalRequest(saved))
				want = proto.Clone(saved).(*cubebox.RunCubeSandboxRequest)
				want.RequestID = cached.RequestID
				if want.Annotations == nil {
					want.Annotations = make(map[string]string)
				}
				want.Annotations[constants.MasterAnnotationDesiredSandboxID] = sb.ID
			}
			flow := &fakeCreateFlow{onCreate: func(opts *workflow.CreateContext) error {
				require.True(t, proto.Equal(want, opts.ReqInfo))
				return nil
			}}
			s, _ := restartRequestService(t, sb, flow)
			requireRestartForTest(t, s, cached, restartOK, errorcode.ErrorCode_Success)
			require.Equal(t, 1, flow.createCalls)
			require.Equal(t, 1, flow.destroyCalls)
		})
	}
}

func TestRestartRejectsUnusableSavedRequestBeforeDestroy(t *testing.T) {
	for _, mode := range []string{"invalid protobuf", "another sandbox"} {
		t.Run(mode, func(t *testing.T) {
			cached := resumeReplaceRequest("sb-request")
			sb := &cubeboxstore.CubeBox{
				Metadata:      cubeboxstore.Metadata{ID: "sb-request", SandboxID: "sb-request", OriginalRequest: []byte{0xff}},
				ContainersMap: &cubeboxstore.ContainersMap{},
			}
			if mode == "another sandbox" {
				require.NoError(t, sb.SetOriginalRequest(resumeReplaceRequest("sb-other")))
			}
			flow := &fakeCreateFlow{}
			s, store := restartRequestService(t, sb, flow)
			requireRestartForTest(t, s, cached, restartStop, errorcode.ErrorCode_PreConditionFailed)
			require.Zero(t, flow.createCalls)
			require.Zero(t, flow.destroyCalls)
			require.Zero(t, store.saveCalls, "invalid saved input must not start a rebuild")
		})
	}
}
