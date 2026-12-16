// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/containerd/ttrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/tencentcloud/CubeSandbox/Cubelet/api/shimext/v1"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/capability"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

const annotationPluginVolumeMounts = "plugin-volume-mounts"

type hotplugVolumePayload struct {
	VolumeID      string `json:"volumeID"`
	ContainerPath string `json:"containerPath"`
	ReadOnly      bool   `json:"readOnly"`
	Driver        string `json:"driver"`
	PrivateData   string `json:"privateData"`
}

type pluginSourceRecord struct {
	Name        string `json:"name"`
	Driver      string `json:"driver"`
	PrivateData string `json:"private_data,omitempty"`
}

type pluginMountRecord struct {
	Name          string `json:"name"`
	ContainerPath string `json:"container_path"`
	Readonly      bool   `json:"readonly,omitempty"`
}

var (
	callHotplugVirtioFS         = dialHotplugVirtioFS
	prepareHotplugPluginVolume  = storage.PrepareHotplugPluginVolume
	releaseHotplugPluginVolume  = storage.ReleaseHotplugPluginVolume
	hotplugPluginVolumeAttached = storage.HotplugPluginVolumeAttached
)

func (s *service) attachVolume(ctx context.Context, req *cubebox.UpdateCubeSandboxRequest, sb *cubeboxstore.CubeBox, rsp *cubebox.UpdateCubeSandboxResponse) (*cubebox.UpdateCubeSandboxResponse, error) {
	fail := func(code errorcode.ErrorCode, msg string) (*cubebox.UpdateCubeSandboxResponse, error) {
		rsp.Ret.RetCode = code
		rsp.Ret.RetMsg = msg
		return rsp, nil
	}
	notStarted := func(code errorcode.ErrorCode, msg string) (*cubebox.UpdateCubeSandboxResponse, error) {
		markHotplugAdmission(rsp, storage.HotplugPrepare{NotStarted: true})
		return fail(code, msg)
	}
	if sb == nil || sb.DeletedTime != nil {
		return notStarted(errorcode.ErrorCode_PreConditionFailed, "sandbox is not running")
	}
	if sb.IsPaused() {
		return notStarted(errorcode.ErrorCode_PreConditionFailed, "sandbox is paused")
	}
	payload, err := parseHotplugVolumePayload(req.GetAnnotations())
	if err != nil {
		return notStarted(errorcode.ErrorCode_InvalidParamFormat, err.Error())
	}
	ctr, err := singleHotplugContainer(sb)
	if err != nil {
		return notStarted(errorcode.ErrorCode_InvalidParamFormat, err.Error())
	}
	resolved := s.resolveSandboxShimCapabilities(ctx, sb)
	if !resolved.Capabilities.Has(capability.CapExtHotplugVirtioFS, capability.LevelInitial) {
		return notStarted(errorcode.ErrorCode_PreConditionFailed, "shim does not support hotplug volume")
	}
	if err := hotplugBindingConflict(sb, payload); err != nil {
		return notStarted(errorcode.ErrorCode_Conflict, err.Error())
	}

	prepared, err := prepareHotplugPluginVolume(ctx, req.GetSandboxID(), sb.Namespace, payload.VolumeID, payload.Driver, payload.PrivateData, payload.ContainerPath, payload.ReadOnly)
	if err != nil {
		markHotplugAdmission(rsp, prepared)
		return fail(errorcode.ErrorCode_CreateStorageFailed, err.Error())
	}
	// The guest agent names its container differently from the CubeBox row.
	// An empty id selects the sandbox's only container.
	log.G(ctx).Infof("hotplug volume %s sandboxContainer=%s", payload.VolumeID, ctr.ID)
	shimNotStarted, hotplugErr := callHotplugVirtioFS(ctx, req.GetSandboxID(), &shimextv1.HotplugVirtioFsRequest{
		Tag:         payload.VolumeID,
		SharedDir:   prepared.BindPath,
		ContainerId: "",
		MountPath:   payload.ContainerPath,
		ReadOnly:    payload.ReadOnly,
	})
	if hotplugErr != nil {
		// A lost reply or failed device removal does not confirm guest rollback.
		if shimNotStarted && prepared.Added {
			events, rerr := releaseHotplugPluginVolume(ctx, req.GetSandboxID(), payload.VolumeID)
			if rerr != nil {
				log.G(ctx).Errorf("hotplug rollback %s: %v", payload.VolumeID, rerr)
			} else {
				markHotplugAdmission(rsp, storage.HotplugPrepare{RolledBack: true, Events: events})
			}
		} else if shimNotStarted {
			markHotplugAdmission(rsp, storage.HotplugPrepare{NotStarted: true})
		}
		code, msg := shimHotplugFailure(hotplugErr)
		return fail(code, msg)
	}

	if _, err := mergeHotplugBinding(sb, payload); err != nil {
		return fail(errorcode.ErrorCode_UpdateLocalMetaDataFailed, err.Error())
	}
	// Save even when this call changed nothing. A previous attempt can have
	// updated the in-memory spec and then failed to write it; skipping the
	// write would leave that copy only in memory.
	if err := s.cubeboxMgr.cubeboxManger.Save(ctx, sb); err != nil {
		return fail(errorcode.ErrorCode_UpdateLocalMetaDataFailed, fmt.Sprintf("volume is mounted; saving the sandbox spec failed: %v", err))
	}
	if s.restarts != nil {
		if updated, err := sb.CopyOriginalRequest(); err == nil {
			s.restarts.noteHotplug(req.GetSandboxID(), updated)
		}
	}
	if err := setHotplugVolumeRefEvents(rsp, sb.Namespace, req.GetSandboxID(), req.GetRequestID(), payload.VolumeID); err != nil {
		return fail(errorcode.ErrorCode_UpdateLocalMetaDataFailed, err.Error())
	}
	return rsp, nil
}

type volumeBindingMatch int

const (
	volumeBindingAbsent volumeBindingMatch = iota
	volumeBindingMatched
	volumeBindingConflict
	volumeBindingIncomplete
)

// attachVolumeStatus reports whether the target volume binding is attached and
// persisted on the sandbox, including any pending node-level refcount report.
func (s *service) attachVolumeStatus(ctx context.Context, req *cubebox.UpdateCubeSandboxRequest, sb *cubeboxstore.CubeBox, rsp *cubebox.UpdateCubeSandboxResponse) (*cubebox.UpdateCubeSandboxResponse, error) {
	payload, err := parseHotplugVolumePayload(req.GetAnnotations())
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	storageAttached, err := hotplugPluginVolumeAttached(ctx, req.GetSandboxID(), payload.VolumeID)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_UpdateLocalMetaDataFailed
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	setStatus := func(status string) (*cubebox.UpdateCubeSandboxResponse, error) {
		if rsp.ExtInfo == nil {
			rsp.ExtInfo = map[string][]byte{}
		}
		rsp.ExtInfo[cubebox.ExtVolumeAttachStatus] = []byte(status)
		return rsp, nil
	}
	switch inspectVolumeBinding(sb, payload) {
	case volumeBindingMatched:
		if !storageAttached {
			rsp.Ret.RetCode = errorcode.ErrorCode_UpdateLocalMetaDataFailed
			rsp.Ret.RetMsg = fmt.Sprintf("volume %s is recorded on sandbox without storage info", payload.VolumeID)
			return rsp, nil
		}
		if err := s.cubeboxMgr.cubeboxManger.Save(ctx, sb, cubes.WithNoEvent); err != nil {
			rsp.Ret.RetCode = errorcode.ErrorCode_UpdateLocalMetaDataFailed
			rsp.Ret.RetMsg = fmt.Sprintf("volume is mounted; saving the sandbox spec failed: %v", err)
			return rsp, nil
		}
		if s.restarts != nil {
			if updated, err := sb.CopyOriginalRequest(); err == nil {
				s.restarts.noteHotplug(req.GetSandboxID(), updated)
			}
		}
		if err := setHotplugVolumeRefEvents(rsp, sb.Namespace, req.GetSandboxID(), req.GetRequestID(), payload.VolumeID); err != nil {
			rsp.Ret.RetCode = errorcode.ErrorCode_UpdateLocalMetaDataFailed
			rsp.Ret.RetMsg = err.Error()
			return rsp, nil
		}
		return setStatus(cubebox.VolumeAttachStatusAttached)
	case volumeBindingConflict:
		return setStatus(cubebox.VolumeAttachStatusAbsent)
	case volumeBindingAbsent:
		if storageAttached {
			rsp.Ret.RetCode = errorcode.ErrorCode_UpdateLocalMetaDataFailed
			rsp.Ret.RetMsg = fmt.Sprintf("volume %s has storage info without sandbox binding", payload.VolumeID)
			return rsp, nil
		}
		return setStatus(cubebox.VolumeAttachStatusAbsent)
	default:
		rsp.Ret.RetCode = errorcode.ErrorCode_UpdateLocalMetaDataFailed
		rsp.Ret.RetMsg = fmt.Sprintf("volume %s binding is incomplete on sandbox", payload.VolumeID)
		return rsp, nil
	}
}

func inspectVolumeBinding(sb *cubeboxstore.CubeBox, payload hotplugVolumePayload) volumeBindingMatch {
	if sb == nil {
		return volumeBindingAbsent
	}
	declared := 0
	for _, v := range sb.Volumes {
		if v != nil && v.GetName() == payload.VolumeID {
			declared++
		}
	}
	ctr, err := singleHotplugContainer(sb)
	if err != nil || ctr.Config == nil {
		if declared == 0 {
			return volumeBindingAbsent
		}
		return volumeBindingIncomplete
	}
	var mount *cubebox.VolumeMounts
	mountCount := 0
	for _, m := range ctr.Config.GetVolumeMounts() {
		if m != nil && m.GetName() == payload.VolumeID {
			mountCount++
			mount = m
		}
	}
	if declared == 0 && mountCount == 0 {
		return volumeBindingAbsent
	}
	if declared != 1 || mountCount != 1 {
		return volumeBindingIncomplete
	}
	if filepath.Clean(mount.GetContainerPath()) != payload.ContainerPath || mount.GetReadonly() != payload.ReadOnly {
		return volumeBindingConflict
	}
	return volumeBindingMatched
}

func parseHotplugVolumePayload(annotations map[string]string) (hotplugVolumePayload, error) {
	var payload hotplugVolumePayload
	raw := ""
	if annotations != nil {
		raw = annotations[cubebox.AnnotationRuntimeVolumeHotplug]
	}
	if strings.TrimSpace(raw) == "" {
		return payload, fmt.Errorf("missing hotplug volume")
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return payload, fmt.Errorf("invalid hotplug volume: %w", err)
	}
	payload.VolumeID = strings.TrimSpace(payload.VolumeID)
	payload.ContainerPath = filepath.Clean(strings.TrimSpace(payload.ContainerPath))
	payload.Driver = strings.TrimSpace(payload.Driver)
	if err := validateHotplugVolumeID(payload.VolumeID); err != nil {
		return payload, err
	}
	if err := validateHotplugContainerPath(payload.ContainerPath); err != nil {
		return payload, err
	}
	if payload.Driver == "" {
		return payload, fmt.Errorf("volume driver is empty")
	}
	return payload, nil
}

func validateHotplugVolumeID(id string) error {
	if id == "" || id == "." || id == ".." || strings.Contains(id, "/") || strings.ContainsRune(id, 0) || len(id) > 128 {
		return fmt.Errorf("invalid volume id")
	}
	for _, r := range id {
		if unicode.IsSpace(r) {
			return fmt.Errorf("invalid volume id")
		}
	}
	return nil
}

func validateHotplugContainerPath(path string) error {
	if !filepath.IsAbs(path) || path == "/" || strings.ContainsRune(path, 0) {
		return fmt.Errorf("container path must be an absolute path below /")
	}
	return nil
}

func singleHotplugContainer(sb *cubeboxstore.CubeBox) (*cubeboxstore.Container, error) {
	if sb == nil {
		return nil, fmt.Errorf("sandbox is not running")
	}
	// All() skips the sandbox container, which is stored with IsPod set.
	// A normal sandbox has that one container and no extra workload container.
	workloads := sb.All()
	if len(workloads) > 1 {
		return nil, fmt.Errorf("hotplug volume requires exactly one container")
	}
	var ctr *cubeboxstore.Container
	if len(workloads) == 1 {
		for _, item := range workloads {
			ctr = item
		}
	} else {
		ctr = sb.FirstContainer()
	}
	if ctr == nil || ctr.Config == nil {
		return nil, fmt.Errorf("sandbox container has no config")
	}
	return ctr, nil
}

func hotplugBindingConflict(sb *cubeboxstore.CubeBox, payload hotplugVolumePayload) error {
	ctr, err := singleHotplugContainer(sb)
	if err != nil {
		return err
	}
	annotations := pluginAnnotationSubset(sb)
	sb.RLock()
	_, err = describeVolumeBinding(sb.Volumes, ctr.Config.GetVolumeMounts(), annotations, payload)
	sb.RUnlock()
	if err != nil {
		return err
	}
	orig, err := sb.CopyOriginalRequest()
	if err != nil {
		return err
	}
	if orig == nil {
		return nil
	}
	if len(orig.GetContainers()) != 1 {
		return fmt.Errorf("hotplug volume requires exactly one container")
	}
	_, err = describeVolumeBinding(orig.GetVolumes(), requestMounts(orig), orig.GetAnnotations(), payload)
	return err
}

func mergeHotplugBinding(sb *cubeboxstore.CubeBox, payload hotplugVolumePayload) (bool, error) {
	ctr, err := singleHotplugContainer(sb)
	if err != nil {
		return false, err
	}
	annotations := pluginAnnotationSubset(sb)
	sb.RLock()
	volumes := append([]*cubebox.Volume{}, sb.Volumes...)
	mounts := append([]*cubebox.VolumeMounts{}, ctr.Config.GetVolumeMounts()...)
	sb.RUnlock()
	changed, err := applyVolumeBinding(&volumes, &mounts, &annotations, payload)
	if err != nil {
		return false, err
	}

	orig, err := sb.CopyOriginalRequest()
	if err != nil {
		return false, err
	}
	origChanged := false
	if orig != nil {
		if len(orig.GetContainers()) != 1 || orig.Containers[0] == nil {
			return false, fmt.Errorf("hotplug volume requires exactly one container")
		}
		origMounts := requestMounts(orig)
		origChanged, err = applyVolumeBinding(&orig.Volumes, &origMounts, &orig.Annotations, payload)
		if err != nil {
			return false, err
		}
		orig.Containers[0].VolumeMounts = origMounts
	}

	// Update's lifecycle lock serializes hotplug; this lock also protects readers.
	sb.Lock()
	defer sb.Unlock()
	sb.LockHotplug()
	defer sb.UnlockHotplug()
	if origChanged {
		if err := sb.SetOriginalRequest(orig); err != nil {
			return false, err
		}
		changed = true
	}
	sb.Volumes = volumes
	ctr.Config.VolumeMounts = mounts
	if len(annotations) > 0 {
		sb.AddAnnotations(annotations)
	}
	return changed, nil
}

func pluginAnnotationSubset(sb *cubeboxstore.CubeBox) map[string]string {
	sb.MetaLock.Lock()
	defer sb.MetaLock.Unlock()
	annotations := sb.Annotations
	out := map[string]string{}
	if annotations == nil {
		return out
	}
	for _, key := range []string{cubebox.AnnotationPluginVolumeSources, annotationPluginVolumeMounts} {
		if annotations[key] != "" {
			out[key] = annotations[key]
		}
	}
	return out
}

func requestMounts(req *cubebox.RunCubeSandboxRequest) []*cubebox.VolumeMounts {
	if req == nil || len(req.Containers) != 1 || req.Containers[0] == nil {
		return nil
	}
	return req.Containers[0].GetVolumeMounts()
}

// describeVolumeBinding reports whether this volume is already recorded with
// the same path and readonly. A different path or readonly is an error.
func describeVolumeBinding(volumes []*cubebox.Volume, mounts []*cubebox.VolumeMounts, annotations map[string]string, payload hotplugVolumePayload) (bool, error) {
	declared := 0
	for _, vol := range volumes {
		if vol != nil && vol.GetName() == payload.VolumeID {
			declared++
		}
	}
	if declared > 1 {
		return false, fmt.Errorf("volume %s is declared more than once", payload.VolumeID)
	}
	var mount *cubebox.VolumeMounts
	for _, item := range mounts {
		if item == nil {
			continue
		}
		if filepath.Clean(item.GetContainerPath()) == payload.ContainerPath && item.GetName() != payload.VolumeID {
			return false, fmt.Errorf("container path %s is already used by volume %s", payload.ContainerPath, item.GetName())
		}
		if item.GetName() != payload.VolumeID {
			continue
		}
		if mount != nil {
			return false, fmt.Errorf("volume %s is mounted more than once", payload.VolumeID)
		}
		mount = item
	}
	if declared == 0 && mount == nil {
		return false, nil
	}
	if declared == 0 || mount == nil {
		return false, fmt.Errorf("volume %s is only partly recorded on the sandbox", payload.VolumeID)
	}
	if filepath.Clean(mount.GetContainerPath()) != payload.ContainerPath || mount.GetReadonly() != payload.ReadOnly {
		return false, fmt.Errorf("volume %s is already mounted at %s readonly=%v", payload.VolumeID, mount.GetContainerPath(), mount.GetReadonly())
	}
	if err := pluginAnnotationConflict(annotations, payload); err != nil {
		return false, err
	}
	return pluginAnnotationsComplete(annotations, payload), nil
}

func applyVolumeBinding(volumes *[]*cubebox.Volume, mounts *[]*cubebox.VolumeMounts, annotations *map[string]string, payload hotplugVolumePayload) (bool, error) {
	complete, err := describeVolumeBinding(*volumes, *mounts, *annotations, payload)
	if err != nil {
		return false, err
	}
	changed := false
	if !volumeDeclared(*volumes, payload.VolumeID) {
		*volumes = append(*volumes, &cubebox.Volume{Name: payload.VolumeID, VolumeSource: &cubebox.VolumeSource{}})
		changed = true
	}
	if !mountDeclared(*mounts, payload) {
		*mounts = append(*mounts, &cubebox.VolumeMounts{
			Name:          payload.VolumeID,
			ContainerPath: payload.ContainerPath,
			Readonly:      payload.ReadOnly,
		})
		changed = true
	}
	annChanged, err := upsertPluginAnnotations(annotations, payload)
	if err != nil {
		return false, err
	}
	return changed || annChanged || !complete, nil
}

func volumeDeclared(volumes []*cubebox.Volume, volumeID string) bool {
	for _, vol := range volumes {
		if vol != nil && vol.GetName() == volumeID {
			return true
		}
	}
	return false
}

func mountDeclared(mounts []*cubebox.VolumeMounts, payload hotplugVolumePayload) bool {
	for _, item := range mounts {
		if item != nil && item.GetName() == payload.VolumeID {
			return true
		}
	}
	return false
}

func pluginAnnotationConflict(annotations map[string]string, payload hotplugVolumePayload) error {
	sources, err := decodePluginSources(annotations)
	if err != nil {
		return err
	}
	for _, source := range sources {
		if source.Name != payload.VolumeID {
			continue
		}
		if source.Driver != payload.Driver || source.PrivateData != payload.PrivateData {
			return fmt.Errorf("volume %s is already attached with a different plugin source", payload.VolumeID)
		}
	}
	mounts, err := decodePluginMounts(annotations)
	if err != nil {
		return err
	}
	for _, mount := range mounts {
		if mount.Name != payload.VolumeID {
			continue
		}
		if filepath.Clean(mount.ContainerPath) != payload.ContainerPath || mount.Readonly != payload.ReadOnly {
			return fmt.Errorf("volume %s is already mounted at %s readonly=%v", payload.VolumeID, mount.ContainerPath, mount.Readonly)
		}
	}
	return nil
}

func pluginAnnotationsComplete(annotations map[string]string, payload hotplugVolumePayload) bool {
	sources, err := decodePluginSources(annotations)
	if err != nil {
		return false
	}
	mounts, err := decodePluginMounts(annotations)
	if err != nil {
		return false
	}
	sourceOK := false
	for _, source := range sources {
		if source.Name == payload.VolumeID && source.Driver == payload.Driver && source.PrivateData == payload.PrivateData {
			sourceOK = true
		}
	}
	mountOK := false
	for _, mount := range mounts {
		if mount.Name == payload.VolumeID && filepath.Clean(mount.ContainerPath) == payload.ContainerPath && mount.Readonly == payload.ReadOnly {
			mountOK = true
		}
	}
	return sourceOK && mountOK
}

func upsertPluginAnnotations(annotations *map[string]string, payload hotplugVolumePayload) (bool, error) {
	if *annotations == nil {
		*annotations = map[string]string{}
	}
	before := (*annotations)[cubebox.AnnotationPluginVolumeSources] + "\n" + (*annotations)[annotationPluginVolumeMounts]
	sources, err := decodePluginSources(*annotations)
	if err != nil {
		return false, err
	}
	sources = upsertSource(sources, pluginSourceRecord{Name: payload.VolumeID, Driver: payload.Driver, PrivateData: payload.PrivateData})
	mounts, err := decodePluginMounts(*annotations)
	if err != nil {
		return false, err
	}
	mounts = upsertMount(mounts, pluginMountRecord{Name: payload.VolumeID, ContainerPath: payload.ContainerPath, Readonly: payload.ReadOnly})
	sourceRaw, err := json.Marshal(sources)
	if err != nil {
		return false, err
	}
	mountRaw, err := json.Marshal(mounts)
	if err != nil {
		return false, err
	}
	(*annotations)[cubebox.AnnotationPluginVolumeSources] = string(sourceRaw)
	(*annotations)[annotationPluginVolumeMounts] = string(mountRaw)
	after := (*annotations)[cubebox.AnnotationPluginVolumeSources] + "\n" + (*annotations)[annotationPluginVolumeMounts]
	return before != after, nil
}

func decodePluginSources(annotations map[string]string) ([]pluginSourceRecord, error) {
	raw := ""
	if annotations != nil {
		raw = strings.TrimSpace(annotations[cubebox.AnnotationPluginVolumeSources])
	}
	if raw == "" {
		return nil, nil
	}
	var sources []pluginSourceRecord
	if err := json.Unmarshal([]byte(raw), &sources); err != nil {
		return nil, fmt.Errorf("plugin-volume-sources: %w", err)
	}
	return sources, nil
}

func decodePluginMounts(annotations map[string]string) ([]pluginMountRecord, error) {
	raw := ""
	if annotations != nil {
		raw = strings.TrimSpace(annotations[annotationPluginVolumeMounts])
	}
	if raw == "" {
		return nil, nil
	}
	var mounts []pluginMountRecord
	if err := json.Unmarshal([]byte(raw), &mounts); err != nil {
		return nil, fmt.Errorf("plugin-volume-mounts: %w", err)
	}
	return mounts, nil
}

func upsertSource(sources []pluginSourceRecord, next pluginSourceRecord) []pluginSourceRecord {
	for i, source := range sources {
		if source.Name == next.Name {
			sources[i] = next
			return sources
		}
	}
	return append(sources, next)
}

func upsertMount(mounts []pluginMountRecord, next pluginMountRecord) []pluginMountRecord {
	for i, mount := range mounts {
		if mount.Name == next.Name {
			mounts[i] = next
			return mounts
		}
	}
	return append(mounts, next)
}

func redactUpdateRequest(req *cubebox.UpdateCubeSandboxRequest) string {
	if req == nil {
		return ""
	}
	cloned, _ := proto.Clone(req).(*cubebox.UpdateCubeSandboxRequest)
	if cloned == nil {
		return ""
	}
	cubebox.RedactPluginVolumeAnnotations(cloned.Annotations)
	return utils.InterfaceToString(cloned)
}

func markHotplugAdmission(rsp *cubebox.UpdateCubeSandboxResponse, prepared storage.HotplugPrepare) {
	if rsp.ExtInfo == nil {
		rsp.ExtInfo = map[string][]byte{}
	}
	if prepared.NotStarted {
		rsp.ExtInfo[cubebox.ExtVolumeAttachNotStarted] = []byte("true")
		return
	}
	if prepared.RolledBack {
		rsp.ExtInfo[cubebox.ExtVolumeCreateRolledBack] = []byte("true")
		if data := marshalVolumeRefEvents(prepared.Events); data != nil {
			rsp.ExtInfo[constants.CubeExtVolumeRefEvents] = data
		}
	}
}

func setHotplugVolumeRefEvents(rsp *cubebox.UpdateCubeSandboxResponse, namespace, sandboxID, requestID, volumeID string) error {
	ids, err := volume.Global().TakeCreateReportsForRequest(namespace, sandboxID, requestID, []string{volumeID})
	if err != nil {
		return err
	}
	events := make([]workflow.VolumeRefEvent, 0, len(ids))
	for _, id := range ids {
		events = append(events, workflow.VolumeRefEvent{VolumeID: id, Referenced: 1})
	}
	if data := marshalVolumeRefEvents(events); data != nil {
		if rsp.ExtInfo == nil {
			rsp.ExtInfo = map[string][]byte{}
		}
		rsp.ExtInfo[constants.CubeExtVolumeRefEvents] = data
	}
	return nil
}

func shimHotplugFailure(err error) (errorcode.ErrorCode, string) {
	msg := err.Error()
	switch {
	case strings.Contains(msg, capability.ErrCodeHotplugInvalidArgument):
		return errorcode.ErrorCode_InvalidParamFormat, msg
	case strings.Contains(msg, capability.ErrCodeHotplugNotRunning),
		strings.Contains(msg, capability.ErrCodeHotplugFrozen),
		strings.Contains(msg, capability.ErrCodeHotplugUnavailable):
		return errorcode.ErrorCode_PreConditionFailed, msg
	case strings.Contains(msg, capability.ErrCodeHotplugConflict):
		return errorcode.ErrorCode_Conflict, msg
	default:
		return errorcode.ErrorCode_GrpcError, msg
	}
}

func shimHotplugNotStarted(err error) bool {
	s, ok := status.FromError(err)
	if !ok || s.Code() != codes.Unknown {
		return false
	}
	// Rust ttrpc wraps the coded error once as Others("code: detail").
	message, ok := strings.CutPrefix(s.Message(), `Others("`)
	if !ok || !strings.HasSuffix(message, `")`) {
		return false
	}
	switch capability.CodedErrorCode(strings.TrimSuffix(message, `")`)) {
	case capability.ErrCodeHotplugInvalidArgument, capability.ErrCodeHotplugNotRunning,
		capability.ErrCodeHotplugFrozen, capability.ErrCodeHotplugConflict,
		capability.ErrCodeHotplugUnavailable:
		return true
	default:
		return false
	}
}

// The boolean reports whether this call is known not to have touched the VM.
func dialHotplugVirtioFS(ctx context.Context, sandboxID string, req *shimextv1.HotplugVirtioFsRequest) (bool, error) {
	sock := filepath.Join("/run/vc/vm", sandboxID, "shim-ext.sock")
	conn, err := net.DialTimeout("unix", sock, 5*time.Second)
	if err != nil {
		return true, fmt.Errorf("shim hotplug socket: %w", err)
	}
	client := ttrpc.NewClient(conn)
	defer client.Close()
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if _, err := shimextv1.NewShimExtServiceClient(client).HotplugVirtioFs(callCtx, req); err != nil {
		return shimHotplugNotStarted(err), fmt.Errorf("hotplug virtiofs: %w", err)
	}
	return false, nil
}
