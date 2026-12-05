// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"strings"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/volume"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	volumeplugin "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/volumeplugin/v1"
	"google.golang.org/protobuf/proto"
)

const runtimeVolumeReceiptsAnnotation = "cubelet.runtime-volume-receipts"

const runtimeVolumeLifecycleUnsupported = "lifecycle operations require confirmed runtime volume requests"

type runtimeVolumeMount struct {
	containerPath string
	readOnly      bool
	binding       cubebox.RuntimeVolumeAttachBinding
}

type runtimeVolumeReceipt struct {
	Binding cubebox.RuntimeVolumeAttachBinding `json:"binding"`
	Outcome string                             `json:"outcome"`
	ExtInfo map[string][]byte                  `json:"ext_info,omitempty"`
}

// The resolver verifies the requested binding against the current execution
// and supplies the volume and mount parameters. Update holds the lifecycle lock
// through resolution, storage preparation and the call to the publisher.
type runtimeVolumeAttachResolver func(context.Context, *cubebox.UpdateCubeSandboxRequest, *cubeboxstore.CubeBox) (volume.AttachRequest, runtimeVolumeMount, error)

func resolveRuntimeVolumeAttach(_ context.Context, req *cubebox.UpdateCubeSandboxRequest, sb *cubeboxstore.CubeBox) (volume.AttachRequest, runtimeVolumeMount, error) {
	var input cubebox.RuntimeVolumeAttachRequest
	if err := json.Unmarshal([]byte(req.GetAnnotations()[cubebox.AnnotationRuntimeVolumeAttach]), &input); err != nil {
		return volume.AttachRequest{}, runtimeVolumeMount{}, errors.New("invalid runtime volume request")
	}
	b := input.Binding
	current := sb.GetStatus().Get()
	if b.SandboxID != sb.ID || b.SandboxID != req.GetSandboxID() || b.RequestID == "" || b.RequestID != req.GetRequestID() ||
		b.ExecutionID != fmt.Sprintf("%d:%d", current.StartedAt, current.Pid) || b.VolumeID == "" || b.VolumeRecordID == 0 || input.Driver == "" ||
		!validRuntimeVolumePath(b.ContainerPath) {
		return volume.AttachRequest{}, runtimeVolumeMount{}, errors.New("runtime volume binding does not match the current execution")
	}
	return volume.AttachRequest{VolumeID: b.VolumeID, Driver: input.Driver, PrivateData: input.PrivateData},
		runtimeVolumeMount{containerPath: b.ContainerPath, readOnly: b.Readonly, binding: b}, nil
}

func validRuntimeVolumePath(p string) bool {
	return path.IsAbs(p) && p != "/" && path.Clean(p) == p && !strings.ContainsRune(p, 0)
}

func runtimeVolumeReceipts(sb *cubeboxstore.CubeBox) (map[string]runtimeVolumeReceipt, error) {
	sb.MetaLock.Lock()
	raw := sb.Annotations[runtimeVolumeReceiptsAnnotation]
	sb.MetaLock.Unlock()
	return decodeRuntimeVolumeReceipts(raw)
}

func decodeRuntimeVolumeReceipts(raw string) (map[string]runtimeVolumeReceipt, error) {
	receipts := map[string]runtimeVolumeReceipt{}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &receipts); err != nil || receipts == nil {
			return nil, errors.New("runtime volume receipts are unavailable")
		}
	}
	return receipts, nil
}

func runtimeVolumeCreateAnnotations(annotations map[string]string) map[string]string {
	cloned := maps.Clone(annotations)
	delete(cloned, runtimeVolumeReceiptsAnnotation)
	delete(cloned, "cubelet.runtime-volume-device-tags")
	delete(cloned, cubebox.AnnotationRuntimeVolumeRestoreMounts)
	return cloned
}

// Master checks inherited volumes; Cubelet only guards this execution.
func runtimeVolumeHasState(sb *cubeboxstore.CubeBox) bool {
	if sb == nil {
		return false
	}
	receipts, err := runtimeVolumeReceipts(sb)
	return err != nil || len(receipts) != 0
}

func runtimeVolumeLifecycleBlocked(sb *cubeboxstore.CubeBox) bool {
	if sb == nil {
		return false
	}
	receipts, err := runtimeVolumeReceipts(sb)
	if err != nil {
		return true
	}
	for _, receipt := range receipts {
		if receipt.Outcome != "published" {
			return true
		}
	}
	return false
}

func validRuntimeVolumeID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, c := range id {
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func validateRuntimeVolumeTarget(sb *cubeboxstore.CubeBox, binding cubebox.RuntimeVolumeAttachBinding) error {
	for _, v := range sb.Volumes {
		if v.GetName() == binding.VolumeID {
			return errors.New("volume is already declared on this sandbox")
		}
	}
	for _, ctr := range sb.AllContainers() {
		if ctr == nil || ctr.Config == nil {
			return errors.New("runtime volume attach requires saved container configuration")
		}
		for _, m := range ctr.Config.GetVolumeMounts() {
			target := path.Clean(m.GetContainerPath())
			if m.GetName() == binding.VolumeID || (target != "/" && (target == binding.ContainerPath ||
				strings.HasPrefix(target, binding.ContainerPath+"/") || strings.HasPrefix(binding.ContainerPath, target+"/"))) {
				return errors.New("runtime volume conflicts with an existing volume mount")
			}
		}
	}
	return nil
}

func (s *service) attachRuntimeVolumeLocked(ctx context.Context, req *cubebox.UpdateCubeSandboxRequest, rsp *cubebox.UpdateCubeSandboxResponse) *cubebox.UpdateCubeSandboxResponse {
	rsp.Ret.RetCode = errorcode.ErrorCode_Conflict
	if s.resolveRuntimeVolumeAttach == nil {
		rsp.Ret.RetMsg = "runtime volume publication is unavailable"
		return rsp
	}
	if err := ctx.Err(); err != nil {
		rsp.Ret.RetMsg = err.Error()
		return rsp
	}
	if req.GetRequestID() == "" {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = "runtime volume attach requires a request ID"
		return rsp
	}
	sb, err := s.cubeboxMgr.cubeboxManger.Get(ctx, req.GetSandboxID())
	if err != nil || sb == nil {
		rsp.Ret.RetMsg = "runtime volume attach requires an existing sandbox"
		return rsp
	}
	source, mount, err := s.resolveRuntimeVolumeAttach(ctx, req, sb)
	if err != nil || !validRuntimeVolumePath(mount.containerPath) {
		rsp.Ret.RetMsg = "runtime volume attach binding or publication is unavailable"
		return rsp
	}
	receipts, err := runtimeVolumeReceipts(sb)
	if err != nil {
		rsp.Ret.RetMsg = err.Error()
		return rsp
	}
	if receipt, found := receipts[req.GetRequestID()]; found {
		if receipt.Binding != mount.binding {
			rsp.Ret.RetMsg = "runtime volume request ID is already bound to different parameters"
			return rsp
		}
		if receipt.Outcome == "published" {
			rsp.Ret.RetCode = errorcode.ErrorCode_Success
			rsp.Ret.RetMsg = ""
			rsp.ExtInfo = receipt.ExtInfo
		} else {
			rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
			rsp.Ret.RetMsg = "runtime volume publication remains unconfirmed"
		}
		return rsp
	}
	for _, receipt := range receipts {
		if receipt.Outcome != "published" {
			rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
			rsp.Ret.RetMsg = "an earlier runtime volume publication remains unconfirmed"
			return rsp
		}
	}
	// Replay an existing request before applying admission checks to a new
	// request: a later state or configuration change does not undo its receipt.
	current := sb.GetStatus().Get()
	if current.State() != cubebox.ContainerState_CONTAINER_RUNNING || current.Removing || current.RollingBack || sb.UserMarkDeletedTime != nil ||
		sb.Annotations[constants.MasterAnnotationsAppSnapshotCreate] == "true" {
		rsp.Ret.RetMsg = "runtime volume attach requires a running sandbox outside a lifecycle transition"
		return runtimeVolumeAttachNotStarted(rsp, mount.binding)
	}
	if len(sb.AllContainers()) != 1 {
		rsp.Ret.RetMsg = "runtime volume attach requires a single-container sandbox"
		return runtimeVolumeAttachNotStarted(rsp, mount.binding)
	}
	if !validRuntimeVolumeID(source.VolumeID) {
		rsp.Ret.RetMsg = "runtime volume ID must contain 1–128 ASCII letters, digits, underscores or hyphens"
		return runtimeVolumeAttachNotStarted(rsp, mount.binding)
	}
	if err := validateRuntimeVolumeTarget(sb, mount.binding); err != nil {
		rsp.Ret.RetMsg = err.Error()
		return runtimeVolumeAttachNotStarted(rsp, mount.binding)
	}
	namespace := sb.Namespace
	if namespace == "" {
		namespace = namespaces.Default
	}
	ctr := sb.FirstContainer()
	if ctr == nil {
		rsp.Ret.RetMsg = "runtime volume attach requires an active main container"
		return runtimeVolumeAttachNotStarted(rsp, mount.binding)
	}
	shim, err := dialRuntimeVolumeShim(ctx, ctr.ID)
	if err != nil {
		rsp.Ret.RetMsg = "runtime volume attach could not connect to the shim extension socket"
		return runtimeVolumeAttachNotStarted(rsp, mount.binding)
	}
	defer shim.Close()
	receipts[req.GetRequestID()] = runtimeVolumeReceipt{Binding: mount.binding, Outcome: "pending"}
	if err := s.saveRuntimeVolumeReceipts(ctx, sb, receipts); err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = "runtime volume intent could not be persisted"
		return rsp
	}

	source.SandboxID = sb.ID
	source.Namespace = namespace
	backend, err := storage.PrepareRuntimeVolumeBackend(ctx, source, mount.readOnly, ctr.Config.GetVolumeMounts())
	if err != nil {
		return s.runtimeVolumePreparationFailed(ctx, sb, mount.binding, receipts, rsp, err)
	}

	// Keep the prepared backend on cancellation or an uncertain publication
	// outcome. Only a verified publication can support a successful reply.
	rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
	rsp.Ret.RetMsg = "runtime volume publication remains unconfirmed"
	if err := ctx.Err(); err != nil {
		return rsp
	}
	if err := publishRuntimeVolume(ctx, shim, backend, mount); err != nil {
		rsp.Ret.RetMsg = "runtime volume publication ended without confirmation"
		return rsp
	}
	return s.finishRuntimeVolumeAttach(ctx, sb, source, mount, receipts, rsp, volume.Global().TakeCreateReports)
}

// Master records this terminal rejection and never redispatches it. Callers
// must establish that no backend or Shim action remains for this request.
func runtimeVolumeAttachNotStarted(rsp *cubebox.UpdateCubeSandboxResponse, binding cubebox.RuntimeVolumeAttachBinding) *cubebox.UpdateCubeSandboxResponse {
	result, err := json.Marshal(cubebox.RuntimeVolumeAttachResult{Binding: binding, Outcome: "not_started"})
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		return rsp
	}
	rsp.Ret.RetCode = errorcode.ErrorCode_Conflict
	rsp.ExtInfo = map[string][]byte{cubebox.ExtRuntimeVolumeAttachResult: result}
	return rsp
}

func (s *service) runtimeVolumePreparationFailed(ctx context.Context, sb *cubeboxstore.CubeBox, binding cubebox.RuntimeVolumeAttachBinding,
	receipts map[string]runtimeVolumeReceipt, rsp *cubebox.UpdateCubeSandboxResponse, preparationErr error,
) *cubebox.UpdateCubeSandboxResponse {
	rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
	rsp.Ret.RetMsg = "runtime volume backend preparation failed"
	var notStarted *volume.AttachNotStartedError
	if !errors.As(preparationErr, &notStarted) {
		return rsp
	}
	receipt, found := receipts[binding.RequestID]
	if !found || receipt.Binding != binding || receipt.Outcome != "pending" {
		return rsp
	}
	remaining := maps.Clone(receipts)
	delete(remaining, binding.RequestID)
	// Clear only this request's intent durably before allowing Master to
	// release its reservation. Failed persistence leaves the request uncertain.
	if err := s.saveRuntimeVolumeReceipts(ctx, sb, remaining); err != nil {
		rsp.Ret.RetMsg = "runtime volume unstarted intent could not be cleared"
		return rsp
	}
	return runtimeVolumeAttachNotStarted(rsp, binding)
}

func (s *service) saveRuntimeVolumeReceipts(ctx context.Context, sb *cubeboxstore.CubeBox, receipts map[string]runtimeVolumeReceipt) error {
	data, err := json.Marshal(receipts)
	if err != nil {
		return err
	}
	sb.MetaLock.Lock()
	annotations := maps.Clone(sb.Annotations)
	if annotations == nil {
		annotations = map[string]string{}
	}
	previous, existed := annotations[runtimeVolumeReceiptsAnnotation]
	annotations[runtimeVolumeReceiptsAnnotation] = string(data)
	sb.Annotations = annotations
	sb.MetaLock.Unlock()
	if err := s.cubeboxMgr.cubeboxManger.Save(ctx, sb, cubes.WithNoEvent); err != nil {
		sb.MetaLock.Lock()
		annotations := maps.Clone(sb.Annotations)
		if existed {
			annotations[runtimeVolumeReceiptsAnnotation] = previous
		} else {
			delete(annotations, runtimeVolumeReceiptsAnnotation)
		}
		sb.Annotations = annotations
		sb.MetaLock.Unlock()
		return err
	}
	return nil
}

func (s *service) finishRuntimeVolumeAttach(ctx context.Context, sb *cubeboxstore.CubeBox, source volume.AttachRequest, mount runtimeVolumeMount,
	receipts map[string]runtimeVolumeReceipt, rsp *cubebox.UpdateCubeSandboxResponse, takeReports func(string, string, []string) ([]string, error),
) *cubebox.UpdateCubeSandboxResponse {
	rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
	ctr := sb.FirstContainer()
	if ctr == nil || ctr.Config == nil || len(sb.AllContainers()) != 1 {
		rsp.Ret.RetMsg = "runtime volume startup configuration is unavailable"
		return rsp
	}
	sb.MetaLock.Lock()
	oldSource, hadSource := sb.Annotations[cubebox.AnnotationPluginVolumeSources]
	sb.MetaLock.Unlock()
	sources, err := mergeRuntimeVolumePluginSource(oldSource, source)
	if err != nil {
		rsp.Ret.RetMsg = "runtime volume startup sources are unavailable"
		return rsp
	}
	sb.RLock()
	oldVolumes, oldMounts := sb.Volumes, ctr.Config.VolumeMounts
	oldOriginal := sb.OriginalRequest
	original, err := sb.ParseOriginalRequest()
	sb.RUnlock()
	if err != nil {
		rsp.Ret.RetMsg = "runtime volume original request is unavailable"
		return rsp
	}
	volumes := append(append([]*cubebox.Volume(nil), oldVolumes...), &cubebox.Volume{
		Name: source.VolumeID, VolumeSource: &cubebox.VolumeSource{PluginVolume: &volumeplugin.PluginVolumeSource{Driver: source.Driver}},
	})
	mounts := append(append([]*cubebox.VolumeMounts(nil), oldMounts...), &cubebox.VolumeMounts{
		Name: source.VolumeID, ContainerPath: mount.containerPath, Readonly: mount.readOnly,
	})
	updatedOriginal := oldOriginal
	if original != nil {
		updated, err := projectRuntimeVolumeStartupRequest(original, volumes, mounts, sources)
		if err != nil {
			rsp.Ret.RetMsg = "runtime volume original request is unavailable"
			return rsp
		}
		metadata := &cubeboxstore.Metadata{}
		if err := metadata.SetOriginalRequest(updated); err != nil {
			rsp.Ret.RetMsg = "runtime volume original request could not be encoded"
			return rsp
		}
		updatedOriginal = metadata.OriginalRequest
	}
	ids, err := takeReports(source.Namespace, sb.ID, []string{source.VolumeID})
	if err != nil {
		rsp.Ret.RetMsg = "runtime volume reference report remains unconfirmed"
		return rsp
	}
	events := make([]workflow.VolumeRefEvent, 0, len(ids))
	for _, id := range ids {
		events = append(events, workflow.VolumeRefEvent{VolumeID: id, Referenced: 1})
	}
	result, err := json.Marshal(cubebox.RuntimeVolumeAttachResult{Binding: mount.binding, Outcome: "published"})
	if err != nil {
		return rsp
	}
	ext := map[string][]byte{cubebox.ExtRuntimeVolumeAttachResult: result}
	if data := marshalVolumeRefEvents(events); data != nil {
		ext[constants.CubeExtVolumeRefEvents] = data
	}
	sb.Lock()
	sb.Volumes, ctr.Config.VolumeMounts, sb.OriginalRequest = volumes, mounts, updatedOriginal
	sb.Unlock()
	sb.AddAnnotations(map[string]string{cubebox.AnnotationPluginVolumeSources: sources})
	receipt := receipts[mount.binding.RequestID]
	receipt.Outcome, receipt.ExtInfo = "published", ext
	receipts[mount.binding.RequestID] = receipt
	if err := s.saveRuntimeVolumeReceipts(ctx, sb, receipts); err != nil {
		sb.Lock()
		sb.Volumes, ctr.Config.VolumeMounts, sb.OriginalRequest = oldVolumes, oldMounts, oldOriginal
		sb.Unlock()
		sb.MetaLock.Lock()
		annotations := maps.Clone(sb.Annotations)
		if hadSource {
			annotations[cubebox.AnnotationPluginVolumeSources] = oldSource
		} else {
			delete(annotations, cubebox.AnnotationPluginVolumeSources)
		}
		sb.Annotations = annotations
		sb.MetaLock.Unlock()
		// The report was claimed; keep the persisted intent unresolved rather
		// than retrying with a missing reference event and reporting success.
		rsp.Ret.RetMsg = "runtime volume publication receipt could not be persisted"
		return rsp
	}
	rsp.ExtInfo = ext
	rsp.Ret.RetCode, rsp.Ret.RetMsg = errorcode.ErrorCode_Success, ""
	return rsp
}

type runtimeVolumePluginSource struct {
	Name        string `json:"name"`
	Driver      string `json:"driver"`
	PrivateData string `json:"private_data"`
}

func runtimeVolumePluginSources(raw string) ([]runtimeVolumePluginSource, error) {
	var sources []runtimeVolumePluginSource
	if strings.TrimSpace(raw) == "" {
		return sources, nil
	}
	if err := json.Unmarshal([]byte(raw), &sources); err != nil {
		return nil, errors.New("invalid runtime volume startup sources")
	}
	seen := make(map[string]struct{}, len(sources))
	for _, entry := range sources {
		if entry.Name == "" || entry.Driver == "" {
			return nil, errors.New("incomplete runtime volume startup source")
		}
		if _, exists := seen[entry.Name]; exists {
			return nil, errors.New("duplicate runtime volume startup sources")
		}
		seen[entry.Name] = struct{}{}
	}
	return sources, nil
}

func mergeRuntimeVolumePluginSource(raw string, source volume.AttachRequest) (string, error) {
	sources, err := runtimeVolumePluginSources(raw)
	if err != nil || source.VolumeID == "" || source.Driver == "" {
		return "", errors.New("runtime volume startup source is unavailable")
	}
	entry := runtimeVolumePluginSource{Name: source.VolumeID, Driver: source.Driver, PrivateData: source.PrivateData}
	for _, previous := range sources {
		if previous.Name != entry.Name {
			continue
		}
		if previous != entry {
			return "", errors.New("runtime volume startup source conflicts with the existing source")
		}
		return raw, nil
	}
	sources = append(sources, entry)
	encoded, err := json.Marshal(sources)
	return string(encoded), err
}

// Used only for older sandboxes without a persisted original request.
func runtimeVolumeStartupRequest(sb *cubeboxstore.CubeBox, req *cubebox.RunCubeSandboxRequest) (*cubebox.RunCubeSandboxRequest, error) {
	if sb == nil || req == nil {
		return nil, errors.New("runtime volume startup request is unavailable")
	}
	receipts, err := runtimeVolumeReceipts(sb)
	if err != nil {
		return nil, err
	}
	for _, receipt := range receipts {
		if receipt.Outcome != "published" {
			return nil, errors.New("runtime volume startup remains unconfirmed")
		}
	}
	if len(receipts) == 0 {
		return req, nil
	}
	sb.MetaLock.Lock()
	sources := sb.Annotations[cubebox.AnnotationPluginVolumeSources]
	sb.MetaLock.Unlock()
	sb.RLock()
	defer sb.RUnlock()
	ctr := sb.FirstContainer()
	if ctr == nil || ctr.Config == nil || len(sb.AllContainers()) != 1 {
		return nil, errors.New("runtime volume startup requires one saved container")
	}
	return projectRuntimeVolumeStartupRequest(req, sb.Volumes, ctr.Config.GetVolumeMounts(), sources)
}

func projectRuntimeVolumeStartupRequest(req *cubebox.RunCubeSandboxRequest, volumes []*cubebox.Volume, mounts []*cubebox.VolumeMounts, sources string) (*cubebox.RunCubeSandboxRequest, error) {
	if len(req.GetContainers()) != 1 || req.GetContainers()[0] == nil {
		return nil, errors.New("runtime volume startup requires one request container")
	}
	cloned := proto.Clone(req).(*cubebox.RunCubeSandboxRequest)
	cloned.Volumes = make([]*cubebox.Volume, len(volumes))
	for i, v := range volumes {
		if v != nil {
			cloned.Volumes[i] = proto.Clone(v).(*cubebox.Volume)
		}
	}
	cloned.Containers[0].VolumeMounts = make([]*cubebox.VolumeMounts, len(mounts))
	for i, mount := range mounts {
		if mount != nil {
			cloned.Containers[0].VolumeMounts[i] = proto.Clone(mount).(*cubebox.VolumeMounts)
		}
	}
	cloned.Annotations = runtimeVolumeCreateAnnotations(cloned.Annotations)
	if cloned.Annotations == nil {
		cloned.Annotations = make(map[string]string)
	}
	cloned.Annotations[cubebox.AnnotationPluginVolumeSources] = sources
	return cloned, nil
}
