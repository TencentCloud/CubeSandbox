// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"google.golang.org/protobuf/proto"
)

func confirmedRuntimeVolumeSandbox(t *testing.T) (*cubeboxstore.CubeBox, *cubebox.RunCubeSandboxRequest) {
	t.Helper()
	s, manager, _, source, mount := runtimeVolumeFixture(t)
	sb := manager.cb
	sb.Volumes = []*cubebox.Volume{{Name: "rootfs", VolumeSource: &cubebox.VolumeSource{EmptyDir: &cubebox.EmptyDirVolumeSource{}}}}
	saved := resumeReplaceRequest(sb.ID)
	saved.RestartPolicy = "always"
	saved.Volumes = sb.Volumes
	saved.Containers[0].VolumeMounts = sb.FirstContainer().Config.VolumeMounts
	require.NoError(t, sb.SetOriginalRequest(saved))
	confirmRuntimeVolumeForTest(t, s, sb, source, mount)
	return sb, saved
}

func requireRuntimeVolumeStartupInputs(t *testing.T, req *cubebox.RunCubeSandboxRequest) {
	t.Helper()
	require.Equal(t, "dataset", req.Volumes[1].GetName())
	require.Equal(t, "test-driver", req.Volumes[1].GetVolumeSource().GetPluginVolume().GetDriver())
	require.Contains(t, req.GetAnnotations()[cubebox.AnnotationPluginVolumeSources], "secret-not-in-receipt")
	require.Equal(t, "/data", req.Containers[0].VolumeMounts[1].GetContainerPath())
	require.True(t, req.Containers[0].VolumeMounts[1].GetReadonly())
}

func TestRestartCarriesConfirmedRuntimeVolumeInputs(t *testing.T) {
	for _, savedState := range []string{"published receipt", "native inputs after recreation", "native inputs after destroy"} {
		t.Run(savedState, func(t *testing.T) {
			sb, stale := confirmedRuntimeVolumeSandbox(t)
			switch savedState {
			case "native inputs after recreation", "native inputs after destroy":
				delete(sb.Annotations, runtimeVolumeReceiptsAnnotation)
				if savedState == "native inputs after destroy" {
					sb.DeleteContainer(sb.FirstContainer().ID)
				}
			}
			flow := &fakeCreateFlow{onCreate: func(opts *workflow.CreateContext) error {
				require.True(t, opts.IsRestart)
				require.Len(t, opts.ReqInfo.GetVolumes(), 2)
				requireRuntimeVolumeStartupInputs(t, opts.ReqInfo)
				return nil
			}}
			s, _ := restartRequestService(t, sb, flow)
			requireRestartForTest(t, s, stale, restartOK, errorcode.ErrorCode_Success)
			require.Equal(t, 1, flow.destroyCalls)
			require.Equal(t, 1, flow.createCalls)
		})
	}
}

func TestConsecutiveRestartsIncludeANewRuntimeVolume(t *testing.T) {
	sb, cached := confirmedRuntimeVolumeSandbox(t)
	flow := &fakeCreateFlow{}
	s, store := restartRequestService(t, sb, flow)
	flow.onCreate = func(opts *workflow.CreateContext) error {
		req := proto.Clone(opts.ReqInfo).(*cubebox.RunCubeSandboxRequest)
		require.Len(t, req.Volumes, flow.createCalls+1)
		require.Len(t, req.Containers[0].VolumeMounts, flow.createCalls+1)
		requireRuntimeVolumeStartupInputs(t, req)
		if flow.createCalls == 2 {
			require.Equal(t, "results", req.Volumes[2].Name)
			require.Equal(t, "test-driver", req.Volumes[2].GetVolumeSource().GetPluginVolume().GetDriver())
			require.Equal(t, "/results", req.Containers[0].VolumeMounts[2].ContainerPath)
			require.False(t, req.Containers[0].VolumeMounts[2].Readonly)
			require.Contains(t, req.Annotations[cubebox.AnnotationPluginVolumeSources], "second-source")
		}
		require.NotContains(t, req.Annotations, runtimeVolumeReceiptsAnnotation)
		next := newCubeboxWithStatusForTest(sb.ID, cubeboxstore.Status{StartedAt: 100 + int64(flow.createCalls), Pid: 42 + uint32(flow.createCalls)})
		next.Namespace, next.Volumes, next.Annotations = "default", req.Volumes, req.Annotations
		next.FirstContainer().Config = req.Containers[0]
		applyRestartBookkeeping(next, opts.RestartPrior, true)
		return store.Save(t.Context(), next)
	}
	for attempt := 0; attempt < 2; attempt++ {
		requireRestartForTest(t, s, cached, restartOK, errorcode.ErrorCode_Success)
		if attempt == 0 {
			source := volume.AttachRequest{SandboxID: sb.ID, Namespace: "default", VolumeID: "results", Driver: "test-driver", PrivateData: "second-source"}
			binding := cubebox.RuntimeVolumeAttachBinding{SandboxID: sb.ID, RequestID: "attach-second", ExecutionID: "101:43", VolumeID: source.VolumeID, VolumeRecordID: 8, ContainerPath: "/results"}
			mount := runtimeVolumeMount{containerPath: binding.ContainerPath, binding: binding}
			confirmRuntimeVolumeForTest(t, s, store.cb, source, mount)
		}
	}
	require.Equal(t, 2, flow.createCalls)
	require.Equal(t, 2, flow.destroyCalls)
	require.Len(t, cached.GetVolumes(), 1, "the manager's original cached request must stay stale")
}

func TestRestartRejectsUnconfirmedOrUnavailableRuntimeInputsBeforeDestroy(t *testing.T) {
	for _, failure := range []string{"pending", "invalid receipts", "missing saved request", "invalid saved request"} {
		t.Run(failure, func(t *testing.T) {
			sb, stale := confirmedRuntimeVolumeSandbox(t)
			wantCode := errorcode.ErrorCode_Conflict
			switch failure {
			case "pending":
				receipts, err := runtimeVolumeReceipts(sb)
				require.NoError(t, err)
				for requestID, receipt := range receipts {
					receipt.Outcome = "pending"
					receipts[requestID] = receipt
				}
				encoded, err := json.Marshal(receipts)
				require.NoError(t, err)
				sb.Annotations[runtimeVolumeReceiptsAnnotation] = string(encoded)
			case "invalid receipts":
				sb.Annotations[runtimeVolumeReceiptsAnnotation] = "broken-json"
			case "missing saved request", "invalid saved request":
				wantCode = errorcode.ErrorCode_PreConditionFailed
				sb.DeleteContainer(sb.FirstContainer().ID)
				sb.OriginalRequest = nil
				if failure == "invalid saved request" {
					sb.OriginalRequest = []byte{0xff}
				}
			}
			flow := &fakeCreateFlow{}
			s, _ := restartRequestService(t, sb, flow)
			requireRestartForTest(t, s, stale, restartStop, wantCode)
			require.Zero(t, flow.destroyCalls)
			require.Zero(t, flow.createCalls)
		})
	}
}

func TestConfirmedRuntimeVolumesReachNormalPauseAndResumeAdmission(t *testing.T) {
	sb, _ := confirmedRuntimeVolumeSandbox(t)
	s := createServiceForTest(sb, &fakeCreateFlow{}, time.Minute)
	for _, action := range []string{constants.UpdateActionPause, constants.UpdateActionResume} {
		rsp, err := s.Update(t.Context(), &cubebox.UpdateCubeSandboxRequest{
			RequestID: "normal-lifecycle-admission", SandboxID: sb.ID,
			Annotations: map[string]string{constants.MasterAnnotationsUpdateAction: action},
		})
		require.NoError(t, err)
		require.Equal(t, errorcode.ErrorCode_InvalidParamFormat, rsp.GetRet().GetRetCode())
		require.NotEqual(t, runtimeVolumeLifecycleUnsupported, rsp.GetRet().GetRetMsg(),
			"Pause reaches its backend/snapshot-ID checks; Resume remains owned by Create")
	}
	root, err := validatePauseSandboxTarget(sb)
	require.NoError(t, err)
	require.Equal(t, "rootfs", root)
}

func TestCreateRestoresConfirmedRuntimeVolumesFromPausePackage(t *testing.T) {
	_, err := config.Init("", true)
	require.NoError(t, err)
	for _, savedState := range []string{"published receipt", "native inputs after recreation"} {
		t.Run(savedState, func(t *testing.T) {
			sb, _ := confirmedRuntimeVolumeSandbox(t)
			if savedState == "native inputs after recreation" {
				delete(sb.Annotations, runtimeVolumeReceiptsAnnotation)
			}
			packed := buildPauseSandboxSpec(sb, "pause")
			packed.Containers[0].Name = "main"
			packed.Containers[0].Resources = &cubebox.Resource{Cpu: "1", Mem: "512Mi"}
			entry := &storage.SnapshotCatalogEntry{SnapshotID: "snap-runtime-lifecycle", Kind: storage.CatalogKindPauseSnapshot}
			seedCatalogForTest(t, entry)
			require.NoError(t, writePauseSandboxSpec(entry.MetaDir, packed))
			require.NoError(t, sb.GetStatus().Update(func(status cubeboxstore.Status) (cubeboxstore.Status, error) {
				status.PausedAt = time.Now().UnixNano()
				status.Pid = 0
				return status, nil
			}))
			flow := &fakeCreateFlow{onCreate: func(opts *workflow.CreateContext) error {
				require.Len(t, opts.ReqInfo.GetVolumes(), 2)
				requireRuntimeVolumeStartupInputs(t, opts.ReqInfo)
				require.NotContains(t, opts.ReqInfo.GetAnnotations(), runtimeVolumeReceiptsAnnotation)
				require.NotContains(t, opts.ReqInfo.GetAnnotations(), "cubelet.runtime-volume-device-tags")
				return nil
			}}
			s := createServiceForTest(sb, flow, time.Minute)
			req := resumeReplaceRequest(sb.ID)
			req.Annotations[constants.MasterAnnotationPauseSnapshotID] = entry.SnapshotID
			req.Annotations[cubebox.AnnotationPluginVolumeSources] = sb.Annotations[cubebox.AnnotationPluginVolumeSources]
			req.Annotations["cubelet.runtime-volume-device-tags"] = "caller-controlled-invalid-json"
			req.Annotations[runtimeVolumeReceiptsAnnotation] = "caller-controlled-invalid-json"
			rsp, err := s.Create(t.Context(), proto.Clone(req).(*cubebox.RunCubeSandboxRequest))
			require.NoError(t, err)
			require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode())
			require.Equal(t, 1, flow.createCalls)
		})
	}
}
