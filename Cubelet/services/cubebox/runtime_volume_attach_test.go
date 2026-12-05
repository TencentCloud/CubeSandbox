// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func runtimeVolumeFixture(t *testing.T) (*service, *fakeCubeboxAPI, *cubebox.UpdateCubeSandboxRequest, volume.AttachRequest, runtimeVolumeMount) {
	t.Helper()
	sb := newCubeboxWithStatusForTest("running-attach", cubeboxstore.Status{StartedAt: 100, Pid: 42})
	sb.SandboxID, sb.Namespace = sb.ID, "default"
	sb.FirstContainer().Config = &cubebox.ContainerConfig{VolumeMounts: []*cubebox.VolumeMounts{{Name: "rootfs", ContainerPath: "/"}}}
	manager := &fakeCubeboxAPI{cb: sb}
	s := &service{engine: &workflow.Engine{}, cubeboxMgr: &local{cubeboxManger: manager},
		sandboxLifecycleLocks: utils.NewResourceLocks(), resolveRuntimeVolumeAttach: resolveRuntimeVolumeAttach}
	input := cubebox.RuntimeVolumeAttachRequest{
		Binding: cubebox.RuntimeVolumeAttachBinding{SandboxID: sb.ID, RequestID: "attach-request", ExecutionID: "100:42",
			VolumeID: "dataset", VolumeRecordID: 7, ContainerPath: "/data", Readonly: true},
		Driver: "test-driver", PrivateData: "secret-not-in-receipt",
	}
	data, err := json.Marshal(input)
	require.NoError(t, err)
	req := &cubebox.UpdateCubeSandboxRequest{RequestID: input.Binding.RequestID, SandboxID: sb.ID,
		Annotations: map[string]string{constants.MasterAnnotationsUpdateAction: cubebox.RuntimeVolumeAttachAction, cubebox.AnnotationRuntimeVolumeAttach: string(data)}}
	source, mount, err := resolveRuntimeVolumeAttach(t.Context(), req, sb)
	require.NoError(t, err)
	source.SandboxID, source.Namespace = sb.ID, sb.Namespace
	return s, manager, req, source, mount
}

func requireRuntimeVolumeResult(t *testing.T, rsp *cubebox.UpdateCubeSandboxResponse, binding cubebox.RuntimeVolumeAttachBinding, outcome string) {
	t.Helper()
	var result cubebox.RuntimeVolumeAttachResult
	require.NoError(t, json.Unmarshal(rsp.ExtInfo[cubebox.ExtRuntimeVolumeAttachResult], &result))
	require.Equal(t, cubebox.RuntimeVolumeAttachResult{Binding: binding, Outcome: outcome}, result)
}

func confirmRuntimeVolumeForTest(t *testing.T, s *service, sb *cubeboxstore.CubeBox, source volume.AttachRequest, mount runtimeVolumeMount) map[string]runtimeVolumeReceipt {
	t.Helper()
	receipts, err := runtimeVolumeReceipts(sb)
	require.NoError(t, err)
	receipts[mount.binding.RequestID] = runtimeVolumeReceipt{Binding: mount.binding, Outcome: "pending"}
	require.NoError(t, s.saveRuntimeVolumeReceipts(t.Context(), sb, receipts))
	rsp := s.finishRuntimeVolumeAttach(t.Context(), sb, source, mount, receipts,
		&cubebox.UpdateCubeSandboxResponse{Ret: &errorcode.Ret{}},
		func(string, string, []string) ([]string, error) { return nil, nil })
	require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode())
	return receipts
}

func TestResolveRuntimeVolumeAttach(t *testing.T) {
	s, manager, req, source, mount := runtimeVolumeFixture(t)
	require.Equal(t, "secret-not-in-receipt", source.PrivateData)
	require.NoError(t, validateRuntimeVolumeTarget(manager.cb, mount.binding), "a root filesystem mount does not conflict with /data")
	for _, change := range []func(*cubebox.RuntimeVolumeAttachRequest){
		func(r *cubebox.RuntimeVolumeAttachRequest) { r.Binding.SandboxID = "other" },
		func(r *cubebox.RuntimeVolumeAttachRequest) { r.Binding.RequestID = "other" },
		func(r *cubebox.RuntimeVolumeAttachRequest) { r.Binding.ExecutionID = "100:43" },
		func(r *cubebox.RuntimeVolumeAttachRequest) { r.Binding.VolumeRecordID = 0 },
		func(r *cubebox.RuntimeVolumeAttachRequest) { r.Binding.ContainerPath = "/" },
		func(r *cubebox.RuntimeVolumeAttachRequest) { r.Binding.ContainerPath = "/data/../other" },
		func(r *cubebox.RuntimeVolumeAttachRequest) { r.Driver = "" },
	} {
		var input cubebox.RuntimeVolumeAttachRequest
		require.NoError(t, json.Unmarshal([]byte(req.Annotations[cubebox.AnnotationRuntimeVolumeAttach]), &input))
		change(&input)
		data, err := json.Marshal(input)
		require.NoError(t, err)
		bad := &cubebox.UpdateCubeSandboxRequest{RequestID: req.RequestID, SandboxID: req.SandboxID,
			Annotations: map[string]string{cubebox.AnnotationRuntimeVolumeAttach: string(data)}}
		_, _, err = s.resolveRuntimeVolumeAttach(t.Context(), bad, manager.cb)
		require.Error(t, err)
	}
	for _, existing := range []*cubebox.VolumeMounts{
		{Name: "other", ContainerPath: "/data"}, {Name: "other", ContainerPath: "/data/child"},
		{Name: "other", ContainerPath: "/parent"}, {Name: "dataset", ContainerPath: "/elsewhere"},
	} {
		binding := mount.binding
		if existing.ContainerPath == "/parent" {
			binding.ContainerPath = "/parent/data"
		}
		manager.cb.FirstContainer().Config.VolumeMounts = []*cubebox.VolumeMounts{existing}
		require.Error(t, validateRuntimeVolumeTarget(manager.cb, binding))
	}
}

func TestRuntimeVolumeAttachReceipt(t *testing.T) {
	for _, failure := range []string{"", "report", "save"} {
		t.Run(failure, func(t *testing.T) {
			s, manager, req, source, mount := runtimeVolumeFixture(t)
			receipts := map[string]runtimeVolumeReceipt{req.RequestID: {Binding: mount.binding, Outcome: "pending"}}
			require.NoError(t, s.saveRuntimeVolumeReceipts(t.Context(), manager.cb, receipts))
			if failure == "save" {
				manager.saveErr = errors.New("receipt write failed")
			}
			rsp := &cubebox.UpdateCubeSandboxResponse{RequestID: req.RequestID, Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Unknown}}
			reports := 0
			rsp = s.finishRuntimeVolumeAttach(t.Context(), manager.cb, source, mount, receipts, rsp,
				func(ns, sb string, ids []string) ([]string, error) {
					reports++
					require.Equal(t, source.Namespace, ns)
					require.Equal(t, req.SandboxID, sb)
					require.Equal(t, []string{source.VolumeID}, ids)
					if failure == "report" {
						return nil, errors.New("report failed")
					}
					return ids, nil
				})
			require.Equal(t, 1, reports)
			stored, err := runtimeVolumeReceipts(manager.cb)
			require.NoError(t, err)
			for name, data := range rsp.ExtInfo {
				require.NotContains(t, string(data), source.PrivateData, "private source in %s", name)
			}
			require.NotContains(t, manager.cb.Annotations[runtimeVolumeReceiptsAnnotation], source.PrivateData)
			if failure == "" {
				require.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode)
				require.Equal(t, "published", stored[req.RequestID].Outcome)
				require.Equal(t, source.VolumeID, manager.cb.Volumes[0].Name)
				require.Equal(t, "/data", manager.cb.FirstContainer().Config.VolumeMounts[1].ContainerPath)
				require.True(t, manager.cb.FirstContainer().Config.VolumeMounts[1].Readonly)
				sources, err := runtimeVolumePluginSources(manager.cb.Annotations[cubebox.AnnotationPluginVolumeSources])
				require.NoError(t, err)
				require.Equal(t, []runtimeVolumePluginSource{{Name: source.VolumeID, Driver: source.Driver, PrivateData: source.PrivateData}}, sources)
				requireRuntimeVolumeResult(t, rsp, mount.binding, "published")
				require.JSONEq(t, `[{"volume_id":"dataset","referenced":1}]`, string(rsp.ExtInfo[constants.CubeExtVolumeRefEvents]))
			} else {
				require.Equal(t, errorcode.ErrorCode_Unknown, rsp.Ret.RetCode)
				require.Equal(t, "pending", stored[req.RequestID].Outcome)
				require.Empty(t, manager.cb.Volumes)
				require.Len(t, manager.cb.FirstContainer().Config.VolumeMounts, 1)
				require.Empty(t, rsp.ExtInfo)
			}
			// The retry is routed through the actual Update handler. It must
			// replay durable success or remain pending without another report claim.
			replayed, err := s.Update(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, rsp.Ret.RetCode, replayed.Ret.RetCode)
			require.Equal(t, rsp.ExtInfo, replayed.ExtInfo)
			require.Equal(t, 1, reports)
		})
	}
}

func TestRuntimeVolumeAttachShimDialNotStarted(t *testing.T) {
	s, manager, req, source, mount := runtimeVolumeFixture(t)
	manager.cb.FirstContainer().ID = fmt.Sprintf("missing-shim-%d", time.Now().UnixNano())
	address, err := runtimeVolumeShimSocket(manager.cb.FirstContainer().ID)
	require.NoError(t, err)
	_, err = os.Stat(address)
	require.True(t, errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission),
		"the shim socket must be unavailable: %v", err)
	manager.saveErr = errors.New("an unstarted request must not save an intent")

	rsp, err := s.Update(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Conflict, rsp.GetRet().GetRetCode())
	require.Equal(t, "runtime volume attach could not connect to the shim extension socket", rsp.GetRet().GetRetMsg())
	require.Len(t, rsp.GetExtInfo(), 1)
	requireRuntimeVolumeResult(t, rsp, mount.binding, "not_started")
	require.NotContains(t, rsp.ExtInfo, constants.CubeExtVolumeRefEvents)
	require.NotContains(t, string(rsp.ExtInfo[cubebox.ExtRuntimeVolumeAttachResult]), source.PrivateData)
	// Intent persistence precedes PrepareRuntimeVolumeBackend and publication.
	require.Zero(t, manager.saveCalls)
	require.NotContains(t, manager.cb.Annotations, runtimeVolumeReceiptsAnnotation)
	require.Empty(t, manager.cb.Volumes)
	require.Len(t, manager.cb.FirstContainer().Config.VolumeMounts, 1)
}

func TestRuntimeVolumeAttachDoesNotMisreportNotStarted(t *testing.T) {
	for _, tc := range []struct {
		name      string
		outcome   string
		requestID string
		collision bool
		stale     bool
		corrupt   bool
		exited    bool
		conflict  bool
		multiple  bool
		wantCode  errorcode.ErrorCode
	}{
		{name: "pending", outcome: "pending", wantCode: errorcode.ErrorCode_Unknown},
		{name: "pending then exited", outcome: "pending", exited: true, wantCode: errorcode.ErrorCode_Unknown},
		{name: "pending then target conflict", outcome: "pending", conflict: true, wantCode: errorcode.ErrorCode_Unknown},
		{name: "pending then multiple containers", outcome: "pending", multiple: true, wantCode: errorcode.ErrorCode_Unknown},
		{name: "published", outcome: "published", wantCode: errorcode.ErrorCode_Success},
		{name: "published then exited", outcome: "published", exited: true, wantCode: errorcode.ErrorCode_Success},
		{name: "published then target conflict", outcome: "published", conflict: true, wantCode: errorcode.ErrorCode_Success},
		{name: "published then multiple containers", outcome: "published", multiple: true, wantCode: errorcode.ErrorCode_Success},
		{name: "binding collision", outcome: "pending", collision: true, wantCode: errorcode.ErrorCode_Conflict},
		{name: "stale execution", stale: true, wantCode: errorcode.ErrorCode_Conflict},
		{name: "corrupt ledger", corrupt: true, wantCode: errorcode.ErrorCode_Conflict},
		{name: "earlier pending", outcome: "pending", requestID: "earlier-request", wantCode: errorcode.ErrorCode_Unknown},
		{name: "earlier pending then exited", outcome: "pending", requestID: "earlier-request", exited: true, wantCode: errorcode.ErrorCode_Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, manager, req, _, mount := runtimeVolumeFixture(t)
			manager.cb.Annotations = map[string]string{}
			manager.cb.FirstContainer().ID = fmt.Sprintf("missing-shim-%d", time.Now().UnixNano())
			var wantExt map[string][]byte
			if tc.outcome != "" {
				binding := mount.binding
				if tc.collision {
					binding.ContainerPath = "/different"
				}
				if tc.requestID != "" {
					binding.RequestID = tc.requestID
				}
				if tc.outcome == "published" {
					result, err := json.Marshal(cubebox.RuntimeVolumeAttachResult{Binding: binding, Outcome: "published"})
					require.NoError(t, err)
					wantExt = map[string][]byte{cubebox.ExtRuntimeVolumeAttachResult: result,
						constants.CubeExtVolumeRefEvents: []byte(`[{"volume_id":"dataset","referenced":1}]`)}
				}
				encoded, err := json.Marshal(map[string]runtimeVolumeReceipt{binding.RequestID: {
					Binding: binding, Outcome: tc.outcome, ExtInfo: wantExt,
				}})
				require.NoError(t, err)
				manager.cb.Annotations[runtimeVolumeReceiptsAnnotation] = string(encoded)
			}
			if tc.stale {
				var input cubebox.RuntimeVolumeAttachRequest
				require.NoError(t, json.Unmarshal([]byte(req.Annotations[cubebox.AnnotationRuntimeVolumeAttach]), &input))
				input.Binding.ExecutionID = "100:43"
				encoded, err := json.Marshal(input)
				require.NoError(t, err)
				req.Annotations[cubebox.AnnotationRuntimeVolumeAttach] = string(encoded)
			}
			if tc.corrupt {
				manager.cb.Annotations[runtimeVolumeReceiptsAnnotation] = "broken-json"
			}
			if tc.exited {
				err := manager.cb.GetStatus().Update(func(status cubeboxstore.Status) (cubeboxstore.Status, error) {
					status.FinishedAt = 200
					return status, nil
				})
				require.NoError(t, err)
			}
			if tc.conflict {
				manager.cb.FirstContainer().Config.VolumeMounts = append(manager.cb.FirstContainer().Config.VolumeMounts,
					&cubebox.VolumeMounts{Name: "other", ContainerPath: mount.containerPath})
			}
			if tc.multiple {
				manager.cb.AddContainer(&cubeboxstore.Container{Metadata: cubeboxstore.Metadata{ID: "second", Config: &cubebox.ContainerConfig{}}})
			}
			before := manager.cb.Annotations[runtimeVolumeReceiptsAnnotation]

			rsp, err := s.Update(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, tc.wantCode, rsp.GetRet().GetRetCode())
			if tc.wantCode == errorcode.ErrorCode_Success {
				require.Equal(t, wantExt, rsp.GetExtInfo())
			} else {
				require.NotContains(t, rsp.GetExtInfo(), cubebox.ExtRuntimeVolumeAttachResult)
				require.NotContains(t, rsp.GetExtInfo(), constants.CubeExtVolumeRefEvents)
			}
			require.Zero(t, manager.saveCalls)
			require.Equal(t, before, manager.cb.Annotations[runtimeVolumeReceiptsAnnotation])
		})
	}
}

func TestRuntimeVolumeAttachAdmissionNotStarted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *cubeboxstore.CubeBox)
	}{
		{name: "exited", change: func(t *testing.T, sb *cubeboxstore.CubeBox) {
			require.NoError(t, sb.GetStatus().Update(func(status cubeboxstore.Status) (cubeboxstore.Status, error) {
				status.FinishedAt = 200
				return status, nil
			}))
		}},
		{name: "removing", change: func(t *testing.T, sb *cubeboxstore.CubeBox) {
			require.NoError(t, sb.GetStatus().Update(func(status cubeboxstore.Status) (cubeboxstore.Status, error) {
				status.Removing = true
				return status, nil
			}))
		}},
		{name: "rolling back", change: func(t *testing.T, sb *cubeboxstore.CubeBox) {
			require.NoError(t, sb.GetStatus().Update(func(status cubeboxstore.Status) (cubeboxstore.Status, error) {
				status.RollingBack = true
				return status, nil
			}))
		}},
		{name: "deleted", change: func(_ *testing.T, sb *cubeboxstore.CubeBox) {
			now := time.Now()
			sb.UserMarkDeletedTime = &now
		}},
		{name: "template build", change: func(_ *testing.T, sb *cubeboxstore.CubeBox) {
			sb.AddAnnotations(map[string]string{constants.MasterAnnotationsAppSnapshotCreate: "true"})
		}},
		{name: "multiple containers", change: func(_ *testing.T, sb *cubeboxstore.CubeBox) {
			sb.AddContainer(&cubeboxstore.Container{Metadata: cubeboxstore.Metadata{ID: "second", Config: &cubebox.ContainerConfig{}}})
		}},
		{name: "target conflict", change: func(_ *testing.T, sb *cubeboxstore.CubeBox) {
			sb.FirstContainer().Config.VolumeMounts = append(sb.FirstContainer().Config.VolumeMounts,
				&cubebox.VolumeMounts{Name: "other", ContainerPath: "/data/child"})
		}},
		{name: "declared volume", change: func(_ *testing.T, sb *cubeboxstore.CubeBox) {
			sb.Volumes = []*cubebox.Volume{{Name: "dataset"}}
		}},
		{name: "missing container config", change: func(_ *testing.T, sb *cubeboxstore.CubeBox) {
			sb.FirstContainer().Config = nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, manager, req, source, mount := runtimeVolumeFixture(t)
			tc.change(t, manager.cb)
			manager.saveErr = errors.New("an unstarted request must not save an intent")

			rsp, err := s.Update(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, errorcode.ErrorCode_Conflict, rsp.GetRet().GetRetCode())
			require.Len(t, rsp.GetExtInfo(), 1)
			requireRuntimeVolumeResult(t, rsp, mount.binding, "not_started")
			require.NotContains(t, string(rsp.ExtInfo[cubebox.ExtRuntimeVolumeAttachResult]), source.PrivateData)
			require.NotContains(t, rsp.ExtInfo, constants.CubeExtVolumeRefEvents)
			require.Zero(t, manager.saveCalls)
			require.NotContains(t, manager.cb.Annotations, runtimeVolumeReceiptsAnnotation)
		})
	}
}

func TestRuntimeVolumePreparationFailed(t *testing.T) {
	for _, tc := range []struct {
		name           string
		preparationErr error
		missing        bool
		mismatch       bool
		published      bool
		saveFailure    bool
		wantCleared    bool
		wantSaveCalls  int
	}{
		{name: "not started", wantCleared: true, wantSaveCalls: 1},
		{name: "ordinary failure", preparationErr: errors.New("attach outcome unknown")},
		{name: "rolled back", preparationErr: &volume.AttachRolledBackError{Cause: errors.New("attach rolled back")}},
		{name: "receipt save failed", saveFailure: true, wantSaveCalls: 1},
		{name: "missing receipt", missing: true},
		{name: "binding mismatch", mismatch: true},
		{name: "already published", published: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, manager, req, _, mount := runtimeVolumeFixture(t)
			otherBinding := mount.binding
			otherBinding.RequestID, otherBinding.VolumeID, otherBinding.VolumeRecordID = "earlier-request", "other-volume", 8
			receipts := map[string]runtimeVolumeReceipt{
				otherBinding.RequestID: {Binding: otherBinding, Outcome: "published"},
			}
			if !tc.missing {
				binding := mount.binding
				if tc.mismatch {
					binding.ContainerPath = "/different"
				}
				outcome := "pending"
				if tc.published {
					outcome = "published"
				}
				receipts[req.RequestID] = runtimeVolumeReceipt{Binding: binding, Outcome: outcome}
			}
			require.NoError(t, s.saveRuntimeVolumeReceipts(t.Context(), manager.cb, receipts))
			before, err := runtimeVolumeReceipts(manager.cb)
			require.NoError(t, err)
			manager.saveCalls = 0
			if tc.saveFailure {
				manager.saveErr = errors.New("receipt clear failed")
			}
			preparationErr := tc.preparationErr
			if preparationErr == nil {
				preparationErr = fmt.Errorf("prepare backend: %w", &volume.AttachNotStartedError{Cause: errors.New("attach never started")})
			}
			rsp := &cubebox.UpdateCubeSandboxResponse{RequestID: req.RequestID, Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Unknown}}

			rsp = s.runtimeVolumePreparationFailed(t.Context(), manager.cb, mount.binding, receipts, rsp, preparationErr)

			require.Equal(t, req.RequestID, rsp.GetRequestID())
			require.Equal(t, tc.wantSaveCalls, manager.saveCalls)
			require.Equal(t, before, receipts, "the caller's receipt map must remain unchanged")
			stored, err := runtimeVolumeReceipts(manager.cb)
			require.NoError(t, err)
			if tc.wantCleared {
				require.Equal(t, errorcode.ErrorCode_Conflict, rsp.GetRet().GetRetCode())
				require.Len(t, rsp.GetExtInfo(), 1)
				requireRuntimeVolumeResult(t, rsp, mount.binding, "not_started")
				require.NotContains(t, stored, req.RequestID)
				require.Len(t, stored, 1)
				require.Equal(t, before[otherBinding.RequestID], stored[otherBinding.RequestID])
			} else {
				require.Equal(t, errorcode.ErrorCode_Unknown, rsp.GetRet().GetRetCode())
				require.Empty(t, rsp.GetExtInfo())
				require.Equal(t, before, stored)
			}
		})
	}
}

func TestRuntimeVolumePendingSaveFailure(t *testing.T) {
	s, manager, req, _, mount := runtimeVolumeFixture(t)
	manager.saveErr = errors.New("intent write failed")
	err := s.saveRuntimeVolumeReceipts(t.Context(), manager.cb, map[string]runtimeVolumeReceipt{req.RequestID: {Binding: mount.binding, Outcome: "pending"}})
	require.Error(t, err)
	require.False(t, runtimeVolumeLifecycleBlocked(manager.cb), "no side effect was attempted")
}

func TestRuntimeVolumeReceiptAnnotationsArePrivate(t *testing.T) {
	s, manager, req, _, mount := runtimeVolumeFixture(t)
	input := map[string]string{runtimeVolumeReceiptsAnnotation: `{"fake":{"outcome":"published"}}`, "preserved": "value"}
	manager.cb.Annotations = runtimeVolumeCreateAnnotations(input)
	require.NotContains(t, manager.cb.Annotations, runtimeVolumeReceiptsAnnotation)
	require.Contains(t, input, runtimeVolumeReceiptsAnnotation, "Create must not mutate its caller's map")
	oldAnnotations := manager.cb.Annotations
	require.NoError(t, s.saveRuntimeVolumeReceipts(t.Context(), manager.cb, map[string]runtimeVolumeReceipt{req.RequestID: {Binding: mount.binding, Outcome: "pending"}}))
	require.Equal(t, map[string]string{"preserved": "value"}, oldAnnotations, "receipt persistence must not write into an observed map")
	pendingAnnotations := manager.cb.Annotations
	manager.saveErr = errors.New("receipt write failed")
	err := s.saveRuntimeVolumeReceipts(t.Context(), manager.cb, map[string]runtimeVolumeReceipt{req.RequestID: {Binding: mount.binding, Outcome: "published"}})
	require.Error(t, err)
	require.Contains(t, pendingAnnotations[runtimeVolumeReceiptsAnnotation], "pending", "rollback must not mutate the previous map")
	receipts, err := runtimeVolumeReceipts(manager.cb)
	require.NoError(t, err)
	require.Equal(t, "pending", receipts[req.RequestID].Outcome)
}

func TestRuntimeVolumeLifecycleGuards(t *testing.T) {
	for _, outcome := range []string{"pending", "unknown"} {
		t.Run(outcome, func(t *testing.T) {
			s, manager, req, _, mount := runtimeVolumeFixture(t)
			require.NoError(t, s.saveRuntimeVolumeReceipts(t.Context(), manager.cb, map[string]runtimeVolumeReceipt{req.RequestID: {Binding: mount.binding, Outcome: outcome}}))
			for _, action := range []string{constants.UpdateActionPause, constants.UpdateActionResume} {
				rsp, err := s.Update(t.Context(), &cubebox.UpdateCubeSandboxRequest{RequestID: "lifecycle", SandboxID: req.SandboxID,
					Annotations: map[string]string{constants.MasterAnnotationsUpdateAction: action}})
				require.NoError(t, err)
				require.Equal(t, errorcode.ErrorCode_Conflict, rsp.Ret.RetCode)
				require.Equal(t, runtimeVolumeLifecycleUnsupported, rsp.Ret.RetMsg)
			}
			_, err := validateCommitSandboxTarget(manager.cb)
			require.ErrorContains(t, err, runtimeVolumeLifecycleUnsupported)
			_, err = validatePauseSandboxTarget(manager.cb)
			require.ErrorContains(t, err, runtimeVolumeLifecycleUnsupported)
			create := &cubebox.RunCubeSandboxRequest{Annotations: map[string]string{constants.MasterAnnotationDesiredSandboxID: req.SandboxID}}
			require.ErrorContains(t, s.gatePausedReplace(t.Context(), create), runtimeVolumeLifecycleUnsupported)
			requireRestartForTest(t, s, create, restartStop, errorcode.ErrorCode_Conflict)
		})
	}
	_, manager, _, _, _ := runtimeVolumeFixture(t)
	manager.cb.Annotations = map[string]string{runtimeVolumeReceiptsAnnotation: "broken-json"}
	require.True(t, runtimeVolumeLifecycleBlocked(manager.cb))
}

func TestRuntimeVolumeIDAdmission(t *testing.T) {
	for _, id := range []string{"a", strings.Repeat("a", 36), strings.Repeat("a", 37), strings.Repeat("a", 128)} {
		require.True(t, validRuntimeVolumeID(id))
	}
	for _, id := range []string{"", strings.Repeat("a", 129), "bad id", strings.Repeat("a", 37) + " ", "数据", "bad\x00id"} {
		require.False(t, validRuntimeVolumeID(id))
	}
	for _, outcome := range []string{"", "pending", "published"} {
		t.Run("invalid ID with "+outcome, func(t *testing.T) {
			s, manager, req, _, _ := runtimeVolumeFixture(t)
			var input cubebox.RuntimeVolumeAttachRequest
			require.NoError(t, json.Unmarshal([]byte(req.Annotations[cubebox.AnnotationRuntimeVolumeAttach]), &input))
			input.Binding.VolumeID = "bad id"
			data, err := json.Marshal(input)
			require.NoError(t, err)
			req.Annotations[cubebox.AnnotationRuntimeVolumeAttach] = string(data)
			if outcome != "" {
				require.NoError(t, s.saveRuntimeVolumeReceipts(t.Context(), manager.cb, map[string]runtimeVolumeReceipt{
					req.RequestID: {Binding: input.Binding, Outcome: outcome},
				}))
				manager.saveCalls = 0
			}
			rsp, err := s.Update(t.Context(), req)
			require.NoError(t, err)
			require.Zero(t, manager.saveCalls, "new invalid IDs must be rejected before intent persistence or backend preparation")
			switch outcome {
			case "":
				require.Equal(t, errorcode.ErrorCode_Conflict, rsp.Ret.RetCode)
				require.Contains(t, rsp.Ret.RetMsg, "ASCII")
				requireRuntimeVolumeResult(t, rsp, input.Binding, "not_started")
			case "pending":
				require.Equal(t, errorcode.ErrorCode_Unknown, rsp.Ret.RetCode)
			case "published":
				require.Equal(t, errorcode.ErrorCode_Success, rsp.Ret.RetCode)
				require.False(t, runtimeVolumeLifecycleBlocked(manager.cb))
			}
		})
	}
}

func TestRuntimeVolumeAttachUpdate(t *testing.T) {
	ctx := t.Context()
	sb := newCubeboxWithStatusForTest("running-attach", cubeboxstore.Status{StartedAt: 1})
	manager := &fakeCubeboxAPI{cb: sb}
	s := &service{
		engine:                &workflow.Engine{},
		cubeboxMgr:            &local{cubeboxManger: manager},
		sandboxLifecycleLocks: utils.NewResourceLocks(),
	}
	req := &cubebox.UpdateCubeSandboxRequest{
		RequestID: "attach-request",
		SandboxID: sb.ID,
		Annotations: map[string]string{
			constants.MasterAnnotationsUpdateAction: constants.UpdateActionAttachRuntimeVolume,
		},
	}

	rsp, err := s.Update(ctx, req)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Conflict, rsp.GetRet().GetRetCode())
	require.Equal(t, "runtime volume publication is unavailable", rsp.GetRet().GetRetMsg())
	require.Zero(t, manager.getCalls)

	resolved := 0
	s.resolveRuntimeVolumeAttach = func(ctx context.Context, gotReq *cubebox.UpdateCubeSandboxRequest, gotSandbox *cubeboxstore.CubeBox) (volume.AttachRequest, runtimeVolumeMount, error) {
		resolved++
		require.Same(t, req, gotReq)
		require.Same(t, sb, gotSandbox)
		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
		defer cancel()
		unlock, err := s.sandboxLifecycleLocks.LockContext(waitCtx, sb.ID)
		if unlock != nil {
			unlock()
		}
		require.ErrorIs(t, err, context.DeadlineExceeded)
		return volume.AttachRequest{}, runtimeVolumeMount{}, nil
	}
	rsp, err = s.Update(ctx, req)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Conflict, rsp.GetRet().GetRetCode())
	require.Equal(t, "runtime volume attach binding or publication is unavailable", rsp.GetRet().GetRetMsg())
	require.Empty(t, rsp.GetExtInfo())
	require.Equal(t, 1, resolved)
	require.Zero(t, s.sandboxLifecycleLocks.Len())

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	rsp, err = s.Update(canceled, req)
	require.NoError(t, err)
	require.Equal(t, canceled.Err().Error(), rsp.GetRet().GetRetMsg())
	require.Equal(t, 1, resolved)

	s, manager, req, _, mount := runtimeVolumeFixture(t)
	now := time.Now()
	manager.cb.UserMarkDeletedTime = &now
	rsp, err = s.Update(ctx, req)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Conflict, rsp.GetRet().GetRetCode())
	require.Equal(t, "runtime volume attach requires a running sandbox outside a lifecycle transition", rsp.GetRet().GetRetMsg())
	requireRuntimeVolumeResult(t, rsp, mount.binding, "not_started")
	require.Zero(t, manager.saveCalls)
}
