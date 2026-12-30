// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet/grpcconn"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/admission"
	"github.com/tencentcloud/CubeSandbox/pkgs/cubedb/dao"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"gorm.io/gorm"
)

const (
	updateActionAttachVolume       = "attach-volume"
	updateActionAttachVolumeStatus = "attach-volume-status"

	// attachVolumeRPCTimeout allows slow node storage attach and hotplug to complete.
	attachVolumeRPCTimeout = 120 * time.Second
	// attachProbeRPCTimeout bounds the status probe after an unknown attach outcome.
	attachProbeRPCTimeout = 30 * time.Second
)

type masterHotplugPayload struct {
	VolumeID      string `json:"volumeID"`
	ContainerPath string `json:"containerPath"`
	ReadOnly      bool   `json:"readOnly"`
	Driver        string `json:"driver"`
	PrivateData   string `json:"privateData,omitempty"`
}

// AttachVolume mounts one existing plugin volume into a running sandbox.
// The same lifecycle lock as pause and delete is held. After the node accepts
// the mount, the volume is merged into the sandbox's cold-start spec. Resume
// and snapshot then start it with the sandbox instead of hotplugging again.
func AttachVolume(ctx context.Context, req *types.AttachVolumeRequest) (rsp *types.AttachVolumeRes) {
	rsp = &types.AttachVolumeRes{
		RequestID: req.RequestID,
		SandboxID: req.SandboxID,
		Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_Success),
			RetMsg:  errorcode.ErrorCode_Success.String(),
		},
	}
	if strings.TrimSpace(req.SandboxID) == "" {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = "should provide SandboxID"
		return
	}
	req.VolumeID = strings.TrimSpace(req.VolumeID)
	req.ContainerPath = filepath.Clean(strings.TrimSpace(req.ContainerPath))
	if err := validateMasterHotplug(req.VolumeID, req.ContainerPath); err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = err.Error()
		return
	}
	if r := normalizeSandboxIDInReq(ctx, &req.SandboxID); r != nil {
		rsp.Ret = r
		rsp.SandboxID = req.SandboxID
		return
	}
	rsp.SandboxID = req.SandboxID

	lockErr := sandboxlock.WithLock(ctx, req.SandboxID, sandboxlock.Options{
		Value:    updateActionAttachVolume,
		TTL:      sandboxlock.AttachTTL,
		FailFast: true,
	}, func(ctx context.Context) error {
		ctx = context.WithoutCancel(ctx)
		if ret := rejectAttachWhileBusy(ctx, req.SandboxID); ret != nil {
			rsp.Ret = ret
			return nil
		}
		// Read the shared route so a stale local cache after resume is not used.
		hostID, hostIP, source := resolveSandboxHostAuthoritative(ctx, req.SandboxID)
		if source == hostSourceNone {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_NotFound)
			rsp.Ret.RetMsg = "sandbox not found"
			return nil
		}
		*rsp.Ret = *attachVolumeOnNode(ctx, req, hostID, hostIP)
		return nil
	})
	if lockErr != nil {
		applyLifecycleLockError(&types.Res{Ret: rsp.Ret}, lockErr)
	}
	return rsp
}

// rejectAttachWhileBusy refuses hotplug while this sandbox is paused or
// another request is still changing it. The Redis lock covers pause, resume,
// and delete. Jobs cover snapshot, rollback, and commit, which keep running
// after they drop that lock.
func rejectAttachWhileBusy(ctx context.Context, sandboxID string) *types.Ret {
	rec, err := pausesnap.GetBySandbox(ctx, sandboxID)
	if err != nil && !errors.Is(err, pausesnap.ErrNotFound) {
		return &types.Ret{RetCode: int(errorcode.ErrorCode_DBError), RetMsg: err.Error()}
	}
	if rec != nil {
		msg := "sandbox is paused"
		if strings.EqualFold(rec.Status, pausesnap.StatusCreating) {
			msg = "sandbox is pausing"
		}
		return &types.Ret{RetCode: int(errorcode.ErrorCode_Conflict), RetMsg: msg}
	}
	if sandboxOpInProgress == nil {
		return nil
	}
	busy, err := sandboxOpInProgress(ctx, sandboxID)
	if err != nil {
		return &types.Ret{RetCode: int(errorcode.ErrorCode_DBError), RetMsg: err.Error()}
	}
	if busy {
		return &types.Ret{RetCode: int(errorcode.ErrorCode_Conflict), RetMsg: "sandbox has an active operation"}
	}
	return nil
}

func attachVolumeOnNode(ctx context.Context, req *types.AttachVolumeRequest, hostID, hostIP string) *types.Ret {
	spec, err := sandboxspec.Get(ctx, req.SandboxID)
	if err != nil || spec == nil {
		return &types.Ret{RetCode: int(errorcode.ErrorCode_NotFound), RetMsg: "sandbox spec not found"}
	}
	// Reserve the row before the node call, the same way create does. Delete
	// waits for in_flight_creates to drain, so it cannot destroy the volume
	// while this attach is still undecided. An unknown RPC result leaves the
	// reservation in place.
	guard, rows, err := admission.BeginCreate(ctx, dao.Default(), []string{req.VolumeID})
	switch {
	case errors.Is(err, admission.ErrBusy):
		return &types.Ret{RetCode: int(errorcode.ErrorCode_Conflict), RetMsg: err.Error()}
	case errors.Is(err, gorm.ErrRecordNotFound):
		return &types.Ret{RetCode: int(errorcode.ErrorCode_NotFound), RetMsg: "plugin volume not found"}
	case err != nil:
		return &types.Ret{RetCode: int(errorcode.ErrorCode_DBError), RetMsg: "could not reserve plugin volume"}
	}
	record := rows[0]
	release := func(events map[string][]byte, rolledBack bool) *types.Ret {
		settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if ferr := guard.Finish(settleCtx, events, rolledBack); ferr != nil {
			log.G(ctx).Errorf("attach volume: settle reservation failed: sandbox=%s volume=%s err=%v", req.SandboxID, req.VolumeID, ferr)
			return &types.Ret{RetCode: int(errorcode.ErrorCode_DBError), RetMsg: "could not settle plugin volume reservation"}
		}
		return nil
	}
	if strings.TrimSpace(record.Driver) == "" {
		if ret := release(nil, false); ret != nil {
			return ret
		}
		return &types.Ret{RetCode: int(errorcode.ErrorCode_MasterParamsError), RetMsg: "volume driver is empty"}
	}
	complete, err := hotplugSpecComplete(spec, req.VolumeID, req.ContainerPath, record.Driver, record.PrivateData, req.ReadOnly)
	if err != nil {
		if ret := release(nil, false); ret != nil {
			return ret
		}
		return &types.Ret{RetCode: int(errorcode.ErrorCode_Conflict), RetMsg: err.Error()}
	}
	if complete {
		if ret := release(nil, false); ret != nil {
			return ret
		}
		return &types.Ret{RetCode: int(errorcode.ErrorCode_Success), RetMsg: errorcode.ErrorCode_Success.String()}
	}

	payload, err := json.Marshal(masterHotplugPayload{
		VolumeID:      req.VolumeID,
		ContainerPath: req.ContainerPath,
		ReadOnly:      req.ReadOnly,
		Driver:        record.Driver,
		PrivateData:   record.PrivateData,
	})
	if err != nil {
		if ret := release(nil, false); ret != nil {
			return ret
		}
		return &types.Ret{RetCode: int(errorcode.ErrorCode_MasterInternalError), RetMsg: err.Error()}
	}
	requestID := strings.TrimSpace(req.RequestID)
	if requestID == "" {
		requestID = uuid.NewString()
	}
	cubeRsp, err := cubelet.UpdateWithTimeout(ctx, cubelet.GetCubeletAddr(hostIP), &cubeboxv1.UpdateCubeSandboxRequest{
		RequestID: requestID,
		SandboxID: req.SandboxID,
		Annotations: map[string]string{
			constants.CubeAnnotationsUpdateAction:    updateActionAttachVolume,
			cubeboxv1.AnnotationRuntimeVolumeHotplug: string(payload),
		},
	}, attachVolumeRPCTimeout)
	if err != nil {
		// A rejected status probe cannot establish whether the original Update ran.
		localStatus, isLocal := ret.FromError(err)
		if (isLocal && localStatus.Code() == errorcode.ErrorCode_ConnHostFailed) || grpcconn.RejectedBeforeHandler(err) {
			if settleErr := release(nil, false); settleErr != nil {
				return settleErr
			}
			return &types.Ret{RetCode: int(errorcode.ErrorCode_ReqCubeAPIFailed), RetMsg: localStatus.Message()}
		}
	}
	var (
		ext        map[string][]byte
		success    bool
		rolledBack bool
		notStarted bool
	)
	if err == nil && cubeRsp.GetRet() != nil {
		ext = cubeRsp.GetExtInfo()
		success = int(cubeRsp.GetRet().GetRetCode()) == int(errorcode.ErrorCode_Success)
		rolledBack = !success && string(ext[cubeboxv1.ExtVolumeCreateRolledBack]) == "true"
		notStarted = !success && string(ext[cubeboxv1.ExtVolumeAttachNotStarted]) == "true"
	}
	if !success && !rolledBack && !notStarted {
		// Probe the node's final state so an unknown attach outcome does not leak the reservation.
		attached, known, probeExt := probeAttachStatus(ctx, requestID, req, hostIP, record.Driver)
		if known {
			var events map[string][]byte
			if attached {
				events = probeExt
			}
			if ret := release(events, false); ret != nil {
				return ret
			}
			if attached {
				return persistHotplugVolume(ctx, spec, req, record.Driver, record.PrivateData, hostID, hostIP)
			}
			if err == nil && cubeRsp.GetRet() != nil {
				return &types.Ret{RetCode: int(cubeRsp.GetRet().GetRetCode()), RetMsg: cubeRsp.GetRet().GetRetMsg()}
			}
			return &types.Ret{RetCode: int(errorcode.ErrorCode_ReqCubeAPIFailed), RetMsg: "node did not attach the volume"}
		}
		log.G(ctx).Errorf("attach volume: outcome unknown and status probe failed; reservation left in place: sandbox=%s volume=%s err=%v",
			req.SandboxID, req.VolumeID, err)
		if err == nil && cubeRsp.GetRet() != nil {
			return &types.Ret{RetCode: int(cubeRsp.GetRet().GetRetCode()), RetMsg: cubeRsp.GetRet().GetRetMsg()}
		}
		msg := "cubelet attach volume response is nil"
		if err != nil {
			msg = err.Error()
		}
		return &types.Ret{RetCode: int(errorcode.ErrorCode_ReqCubeAPIFailed), RetMsg: msg}
	}
	var events map[string][]byte
	if success || rolledBack {
		events = ext
	}
	if ret := release(events, rolledBack); ret != nil {
		return ret
	}
	if !success {
		return &types.Ret{RetCode: int(cubeRsp.GetRet().GetRetCode()), RetMsg: cubeRsp.GetRet().GetRetMsg()}
	}
	return persistHotplugVolume(ctx, spec, req, record.Driver, record.PrivateData, hostID, hostIP)
}

// persistHotplugVolume writes the attached mount to the cold-start spec without private_data.
func persistHotplugVolume(ctx context.Context, spec *types.CreateCubeSandboxReq, req *types.AttachVolumeRequest, driver, privateData, hostID, hostIP string) *types.Ret {
	if err := mergeHotplugVolume(spec, req.VolumeID, req.ContainerPath, driver, privateData, req.ReadOnly); err != nil {
		return &types.Ret{RetCode: int(errorcode.ErrorCode_MasterInternalError), RetMsg: err.Error()}
	}
	if err := sandboxspec.Put(ctx, req.SandboxID, spec, sandboxspec.PutOptions{HostID: hostID, HostIP: hostIP}); err != nil {
		log.G(ctx).Errorf("attach volume: persist sandbox spec failed: sandbox=%s err=%v", req.SandboxID, err)
		return &types.Ret{
			RetCode: int(errorcode.ErrorCode_MasterInternalError),
			RetMsg:  "volume is mounted; saving the sandbox spec failed, retry the request",
		}
	}
	return &types.Ret{RetCode: int(errorcode.ErrorCode_Success), RetMsg: errorcode.ErrorCode_Success.String()}
}

// probeAttachStatus queries whether the node attached the volume (known=false on probe failure).
func probeAttachStatus(ctx context.Context, requestID string, req *types.AttachVolumeRequest, hostIP, driver string) (attached, known bool, ext map[string][]byte) {
	payload, err := json.Marshal(masterHotplugPayload{
		VolumeID:      req.VolumeID,
		ContainerPath: req.ContainerPath,
		ReadOnly:      req.ReadOnly,
		Driver:        driver,
	})
	if err != nil {
		return false, false, nil
	}
	rsp, err := cubelet.UpdateWithTimeout(ctx, cubelet.GetCubeletAddr(hostIP), &cubeboxv1.UpdateCubeSandboxRequest{
		RequestID: requestID,
		SandboxID: req.SandboxID,
		Annotations: map[string]string{
			constants.CubeAnnotationsUpdateAction:    updateActionAttachVolumeStatus,
			cubeboxv1.AnnotationRuntimeVolumeHotplug: string(payload),
		},
	}, attachProbeRPCTimeout)
	if err != nil || rsp.GetRet() == nil || int(rsp.GetRet().GetRetCode()) != int(errorcode.ErrorCode_Success) {
		return false, false, nil
	}
	switch string(rsp.GetExtInfo()[cubeboxv1.ExtVolumeAttachStatus]) {
	case cubeboxv1.VolumeAttachStatusAttached:
		return true, true, rsp.GetExtInfo()
	case cubeboxv1.VolumeAttachStatusAbsent:
		return false, true, nil
	default:
		return false, false, nil
	}
}

func validateMasterHotplug(volumeID, containerPath string) error {
	if volumeID == "" || volumeID == "." || volumeID == ".." || strings.Contains(volumeID, "/") || strings.ContainsRune(volumeID, 0) || len(volumeID) > 128 {
		return fmt.Errorf("invalid volume id")
	}
	for _, r := range volumeID {
		if unicode.IsSpace(r) {
			return fmt.Errorf("invalid volume id")
		}
	}
	if !filepath.IsAbs(containerPath) || containerPath == "/" || strings.ContainsRune(containerPath, 0) {
		return fmt.Errorf("container path must be an absolute path below /")
	}
	return nil
}

func hotplugSpecComplete(req *types.CreateCubeSandboxReq, volumeID, containerPath, driver, privateData string, readOnly bool) (bool, error) {
	if req == nil {
		return false, fmt.Errorf("sandbox spec is empty")
	}
	containers := 0
	for _, ctr := range req.Containers {
		if ctr != nil {
			containers++
		}
	}
	if containers != 1 {
		return false, fmt.Errorf("hotplug volume requires exactly one container")
	}
	declared := 0
	for _, vol := range req.Volumes {
		if vol != nil && strings.TrimSpace(vol.Name) == volumeID {
			declared++
		}
	}
	if declared > 1 {
		return false, fmt.Errorf("volume %s is declared more than once", volumeID)
	}
	var mount *cubeboxv1.VolumeMounts
	for _, ctr := range req.Containers {
		if ctr == nil {
			continue
		}
		for _, item := range ctr.VolumeMounts {
			if item == nil {
				continue
			}
			if filepath.Clean(item.GetContainerPath()) == containerPath && item.GetName() != volumeID {
				return false, fmt.Errorf("container path %s is already used by volume %s", containerPath, item.GetName())
			}
			if item.GetName() != volumeID {
				continue
			}
			if mount != nil {
				return false, fmt.Errorf("volume %s is mounted more than once", volumeID)
			}
			mount = item
		}
	}
	if declared == 0 && mount == nil {
		return false, nil
	}
	if declared == 0 || mount == nil {
		return false, fmt.Errorf("volume %s is only partly recorded on the sandbox", volumeID)
	}
	if filepath.Clean(mount.GetContainerPath()) != containerPath || mount.GetReadonly() != readOnly {
		return false, fmt.Errorf("volume %s is already mounted at %s readonly=%v", volumeID, mount.GetContainerPath(), mount.GetReadonly())
	}
	if err := masterPluginAnnotationConflict(req, volumeID, containerPath, driver, privateData, readOnly); err != nil {
		return false, err
	}
	// plugin-volume-sources is not persisted, so Volume + VolumeMount is complete.
	return true, nil
}

func mergeHotplugVolume(req *types.CreateCubeSandboxReq, volumeID, containerPath, driver, privateData string, readOnly bool) error {
	if _, err := hotplugSpecComplete(req, volumeID, containerPath, driver, privateData, readOnly); err != nil {
		return err
	}
	if !masterVolumeDeclared(req, volumeID) {
		req.Volumes = append(req.Volumes, &types.Volume{Name: volumeID, VolumeSource: &types.VolumeSource{}})
	}
	entry := pluginVolumeMountEntry{Name: volumeID, ContainerPath: containerPath, Readonly: readOnly}
	if err := appendPluginVolumeMountAnnotation(req, entry); err != nil {
		return err
	}
	for _, ctr := range req.Containers {
		if ctr == nil {
			continue
		}
		if err := ensurePluginVolumeMount(ctr, entry); err != nil {
			return err
		}
	}
	return nil
}

func masterVolumeDeclared(req *types.CreateCubeSandboxReq, volumeID string) bool {
	for _, vol := range req.Volumes {
		if vol != nil && strings.TrimSpace(vol.Name) == volumeID {
			return true
		}
	}
	return false
}

func masterPluginAnnotationConflict(req *types.CreateCubeSandboxReq, volumeID, containerPath, driver, privateData string, readOnly bool) error {
	sources, err := decodeMasterSources(req)
	if err != nil {
		return err
	}
	for _, source := range sources {
		if source.Name != volumeID {
			continue
		}
		if source.Driver != driver || source.PrivateData != privateData {
			return fmt.Errorf("volume %s is already attached with a different plugin source", volumeID)
		}
	}
	mounts, err := decodeMasterMounts(req)
	if err != nil {
		return err
	}
	for _, mount := range mounts {
		if mount.Name != volumeID {
			continue
		}
		if filepath.Clean(mount.ContainerPath) != containerPath || mount.Readonly != readOnly {
			return fmt.Errorf("volume %s is already mounted at %s readonly=%v", volumeID, mount.ContainerPath, mount.Readonly)
		}
	}
	return nil
}

type masterPluginSource struct {
	Name        string `json:"name"`
	Driver      string `json:"driver"`
	PrivateData string `json:"private_data"`
}

func decodeMasterSources(req *types.CreateCubeSandboxReq) ([]masterPluginSource, error) {
	if req == nil || req.Annotations == nil {
		return nil, nil
	}
	raw := strings.TrimSpace(req.Annotations[AnnotationPluginVolumeSources])
	if raw == "" {
		return nil, nil
	}
	var entries []masterPluginSource
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("plugin-volume-sources: %w", err)
	}
	return entries, nil
}

func decodeMasterMounts(req *types.CreateCubeSandboxReq) ([]pluginVolumeMountEntry, error) {
	if req == nil || req.Annotations == nil {
		return nil, nil
	}
	raw := strings.TrimSpace(req.Annotations[AnnotationPluginVolumeMounts])
	if raw == "" {
		return nil, nil
	}
	var entries []pluginVolumeMountEntry
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("plugin-volume-mounts: %w", err)
	}
	return entries, nil
}

func appendPluginVolumeMountAnnotation(req *types.CreateCubeSandboxReq, entry pluginVolumeMountEntry) error {
	if req.Annotations == nil {
		req.Annotations = map[string]string{}
	}
	entries, err := decodeMasterMounts(req)
	if err != nil {
		return err
	}
	replaced := false
	for i, existing := range entries {
		if existing.Name != entry.Name {
			continue
		}
		entries[i] = entry
		replaced = true
	}
	if !replaced {
		entries = append(entries, entry)
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	req.Annotations[AnnotationPluginVolumeMounts] = string(raw)
	return nil
}
