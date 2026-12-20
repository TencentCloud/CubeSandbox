// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubeboxcbri

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"

	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/oci"
	jsoniter "github.com/json-iterator/go"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/virtiofs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/kernelcmdline"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// virtiofsSpecOpts writes cube.virtiofs.volumes: one device per volume.
// Current shims open_tree these mounts. Older shims ignore this key and use
// the legacy cube.virtiofs channels plus the propagation annotations, which
// legacySandboxVirtiofsOpts and legacyContainerVirtiofsOpts still emit.
//
// Hostdir and plugin volumes both arrive as HostDirBackendInfos. When guest
// memory already has the mounts, remap_filter reconnects the host path and
// the shim does not mount again.
func virtiofsSpecOpts(ctx context.Context, flowOpts *workflow.CreateContext, containerReq *cubebox.ContainerConfig) ([]oci.SpecOpts, error) {
	return virtiofsSpecOptsWithConfig(ctx, flowOpts, containerReq, storage.VirtiofsConfig())
}

func virtiofsSpecOptsWithConfig(ctx context.Context, flowOpts *workflow.CreateContext, containerReq *cubebox.ContainerConfig, vfs storage.VirtiofsOptions) ([]oci.SpecOpts, error) {
	if flowOpts == nil || flowOpts.StorageInfo == nil || containerReq == nil {
		return nil, nil
	}
	storageInfo, ok := flowOpts.StorageInfo.(*storage.StorageInfo)
	if !ok || storageInfo == nil || len(storageInfo.HostDirBackendInfos) == 0 {
		return nil, nil
	}
	plan, err := storageInfo.PlanHostDirMounts(ctx, containerReq.GetVolumeMounts())
	if err != nil {
		return nil, err
	}
	if len(plan) == 0 {
		return nil, nil
	}

	byName := make(map[string]*storage.HostDirBackendInfo, len(storageInfo.HostDirBackendInfos))
	for _, info := range storageInfo.HostDirBackendInfos {
		if info == nil || info.VolumeName == "" {
			continue
		}
		byName[info.VolumeName] = info
	}
	limit, err := flowOpts.GetQos(constants.MasterAnnotationsFSQos)
	if err != nil {
		return nil, err
	}

	guestRestore := flowOpts.IsGuestMountRestore()
	devices := make([]*virtiofs.VirtiofsConfig, 0, len(plan))
	for _, mount := range plan {
		info := byName[mount.VolumeName]
		if info == nil {
			return nil, fmt.Errorf("host-dir backend %q has no volume record", mount.VolumeName)
		}
		tag, err := virtiofsDeviceTag(mount.VolumeName)
		if err != nil {
			return nil, err
		}
		xattr := vfs.Xattr
		noReaddirplus := vfs.NoReaddirplus
		cfg := &virtiofs.VirtiofsConfig{
			ID: tag,
			VirtioBackendFsConfig: virtiofs.VirtioBackendFsConfig{
				SharedDir:      info.BindPath,
				ReadOnly:       info.ReadOnly,
				Cache:          vfs.Cache,
				RemapFilter:    guestRestore,
				Xattr:          &xattr,
				KillprivV2:     &xattr,
				Writeback:      vfs.Writeback && !info.ReadOnly,
				NoReaddirplus:  &noReaddirplus,
				ThreadPoolSize: vfs.ThreadPoolSize,
			},
			Mounts: []virtiofs.VirtioFsMount{{
				ContainerPath: mount.ContainerPath,
				ReadOnly:      mount.ReadOnly,
			}},
		}
		if limit != nil {
			cfg.RateLimiter = limit
		}
		devices = append(devices, cfg)
		log.G(ctx).Infof("[hostdir] virtiofs %s -> %s ro=%v remap=%v",
			cfg.ID, mount.ContainerPath, mount.ReadOnly, guestRestore)
	}

	raw, err := jsoniter.Marshal(devices)
	if err != nil {
		return nil, fmt.Errorf("marshal virtiofs devices: %w", err)
	}
	log.G(ctx).Infof("[hostdir] %s annotation set: %s", constants.AnnotationVirtiofsVolumes, string(raw))
	return []oci.SpecOpts{oci.WithAnnotations(map[string]string{
		constants.AnnotationVirtiofsVolumes: string(raw),
	})}, nil
}

// virtiofsTagMaxLen is the virtio-fs config tag field, in bytes.
const virtiofsTagMaxLen = 36

// virtiofsDeviceTag is the tag written into cube.virtiofs.volumes.
// A name that already fits is kept. A longer volume id becomes "v" plus the
// first 32 hex characters of its SHA-256. The shim and the agent use the
// same rule.
func virtiofsDeviceTag(id string) (string, error) {
	if len(id) <= virtiofsTagMaxLen {
		if !validVirtiofsTag(id) {
			return "", fmt.Errorf("invalid virtiofs tag %q", id)
		}
		return id, nil
	}
	sum := sha256.Sum256([]byte(id))
	return "v" + hex.EncodeToString(sum[:])[:32], nil
}

func validVirtiofsTag(tag string) bool {
	if tag == "" || tag == "." || tag == ".." || strings.ContainsRune(tag, 0) || strings.Contains(tag, "/") {
		return false
	}
	for _, r := range tag {
		if unicode.IsSpace(r) {
			return false
		}
	}
	return len(tag) <= virtiofsTagMaxLen
}

// legacySandboxVirtiofsOpts is the virtio_ro/virtio_rw device list and the
// propagation mount annotations an older shim requires. mountIntoSharedDir
// is set on memory restore, where the guest already bind-mounts through the
// shared channel.
func legacySandboxVirtiofsOpts(ctx context.Context, flowOpts *workflow.CreateContext, mountIntoSharedDir bool) ([]oci.SpecOpts, error) {
	if flowOpts == nil || flowOpts.StorageInfo == nil {
		return nil, nil
	}
	storageInfo, ok := flowOpts.StorageInfo.(*storage.StorageInfo)
	if !ok || storageInfo == nil || len(storageInfo.HostDirBackendInfos) == 0 {
		return nil, nil
	}

	type channelKey struct {
		shareDir string
		readOnly bool
	}
	channels := make(map[channelKey][]string)
	for key, info := range storageInfo.HostDirBackendInfos {
		if info == nil {
			return nil, fmt.Errorf("host-dir backend %q has no volume record", key)
		}
		k := channelKey{shareDir: info.ShareDir, readOnly: info.ReadOnly}
		channels[k] = append(channels[k], info.BindPath)
	}

	limit, err := flowOpts.GetQos(constants.MasterAnnotationsFSQos)
	if err != nil {
		return nil, err
	}
	vfs := storage.VirtiofsConfig()
	devices := make([]*virtiofs.VirtiofsConfig, 0, len(channels))
	for k, bindPaths := range channels {
		xattr := vfs.Xattr
		noReaddirplus := vfs.NoReaddirplus
		cfg := &virtiofs.VirtiofsConfig{
			ID: virtiofs.Channel(k.readOnly),
			VirtioBackendFsConfig: virtiofs.VirtioBackendFsConfig{
				SharedDir:      k.shareDir,
				AllowedDirs:    bindPaths,
				ReadOnly:       k.readOnly,
				Cache:          vfs.Cache,
				RemapFilter:    flowOpts.IsGuestMountRestore(),
				Xattr:          &xattr,
				KillprivV2:     &xattr,
				Writeback:      vfs.Writeback && !k.readOnly,
				NoReaddirplus:  &noReaddirplus,
				ThreadPoolSize: vfs.ThreadPoolSize,
			},
		}
		if mountIntoSharedDir {
			cfg.PropagationMountName = cfg.ID
		}
		if limit != nil {
			cfg.RateLimiter = limit
		}
		devices = append(devices, cfg)
		log.G(ctx).Infof("[hostdir] legacy virtiofs id=%s shareDir=%s allowed=%v shared=%v",
			cfg.ID, k.shareDir, bindPaths, mountIntoSharedDir)
	}
	raw, err := jsoniter.Marshal(devices)
	if err != nil {
		return nil, fmt.Errorf("marshal legacy virtiofs devices: %w", err)
	}
	return []oci.SpecOpts{oci.WithAnnotations(map[string]string{
		constants.AnnotationVirtiofs: string(raw),
	})}, nil
}

// emptyLegacyVirtiofsAnnotations is what a template build records so an older
// shim can later attach virtio_ro and virtio_rw.
func emptyLegacyVirtiofsAnnotations(ctx context.Context) (map[string]string, error) {
	ro, err := virtiofs.GenEmptyVirtiofsConfig(true, constants.VirtiofsCacheNone)
	if err != nil {
		return nil, err
	}
	rw, err := virtiofs.GenEmptyVirtiofsConfig(false, constants.VirtiofsCacheNone)
	if err != nil {
		return nil, err
	}
	raw, err := jsoniter.Marshal([]*virtiofs.VirtiofsConfig{ro, rw})
	if err != nil {
		return nil, err
	}
	log.G(ctx).Debugf("%s: %s", constants.AnnotationVirtiofs, string(raw))
	return map[string]string{
		constants.AnnotationPropagationMounts:          virtiofs.GenPropagationVirtioDirs(),
		constants.AnnotationPropagationContainerMounts: virtiofs.GenPropagationContainerDirs(),
		constants.AnnotationVirtiofs:                   string(raw),
	}, nil
}

// legacyContainerVirtiofsOpts is the exec-mount list an older shim applies
// inside the container. Pause/resume and FromSnap already have those binds.
func legacyContainerVirtiofsOpts(ctx context.Context, flowOpts *workflow.CreateContext, containerReq *cubebox.ContainerConfig) ([]oci.SpecOpts, error) {
	if flowOpts != nil && flowOpts.IsGuestMountRestore() {
		log.G(ctx).Infof("[hostdir] memory restore: skip propagation exec.mount annotations")
		return nil, nil
	}
	if flowOpts == nil || flowOpts.StorageInfo == nil || containerReq == nil {
		return nil, nil
	}
	storageInfo, ok := flowOpts.StorageInfo.(*storage.StorageInfo)
	if !ok || storageInfo == nil {
		return nil, nil
	}
	plan, err := storageInfo.PlanHostDirMounts(ctx, containerReq.GetVolumeMounts())
	if err != nil {
		return nil, err
	}
	if len(plan) == 0 {
		return nil, nil
	}
	mounts := make([]virtiofs.VirtioMounts, 0, len(plan))
	for _, mount := range plan {
		containerDir := constants.PropagationContainerDirRw
		if mount.ReadOnly {
			containerDir = constants.PropagationContainerDirRo
		}
		mounts = append(mounts, virtiofs.VirtioMounts{
			VirtiofsSource: containerDir + "/" + mount.SourceSubdir,
			Destination:    mount.ContainerPath,
		})
	}
	raw, err := jsoniter.Marshal(mounts)
	if err != nil {
		return nil, fmt.Errorf("marshal legacy virtiofs mounts: %w", err)
	}
	log.G(ctx).Infof("[hostdir] %s annotation set: %s", constants.AnnotationPropagationExecMounts, string(raw))
	return []oci.SpecOpts{oci.WithAnnotations(map[string]string{
		constants.AnnotationPropagationExecMounts:       string(raw),
		constants.AnnotationPropagationContainerUmounts: virtiofs.GenPropagationContainerUmounts(),
	})}, nil
}

func (e *cubeboxInstancePlugin) genVideoAnnotationOpt(ctx context.Context, opts *workflow.CreateContext) ([]oci.SpecOpts, error) {
	var tmpSpecs []oci.SpecOpts
	realReq := opts.ReqInfo
	if realReq.GetAnnotations() == nil {
		return tmpSpecs, nil
	}

	enableStr, ok := realReq.GetAnnotations()[constants.AnnotationVideoEnable]
	if !ok || enableStr != "true" {
		return tmpSpecs, nil
	}

	resolution, ok := realReq.GetAnnotations()[constants.AnnotationVideoResolution]
	if !ok || resolution == "" {
		return tmpSpecs, fmt.Errorf("%s is required when %s is true", constants.AnnotationVideoResolution, constants.AnnotationVideoEnable)
	}

	resolutionParts := strings.Split(resolution, "x")
	if len(resolutionParts) != 2 {
		return tmpSpecs, fmt.Errorf("invalid %s format: %s, expected format: widthxheight (e.g., 720x1280)", constants.AnnotationVideoResolution, resolution)
	}

	width, err := strconv.Atoi(resolutionParts[0])
	if err != nil || width <= 0 {
		return tmpSpecs, fmt.Errorf("invalid %s width: %s", constants.AnnotationVideoResolution, resolutionParts[0])
	}

	height, err := strconv.Atoi(resolutionParts[1])
	if err != nil || height <= 0 {
		return tmpSpecs, fmt.Errorf("invalid %s height: %s", constants.AnnotationVideoResolution, resolutionParts[1])
	}

	maxResolution := resolution
	userProvidedMaxResolution := false
	if maxResStr, ok := realReq.GetAnnotations()[constants.AnnotationVideoMaxResolution]; ok && maxResStr != "" {
		maxResolution = maxResStr
		userProvidedMaxResolution = true
	}

	maxResolutionParts := strings.Split(maxResolution, "x")
	if len(maxResolutionParts) != 2 {
		return tmpSpecs, fmt.Errorf("invalid %s format: %s, expected format: widthxheight (e.g., 720x1280)", constants.AnnotationVideoMaxResolution, maxResolution)
	}

	maxWidth, err := strconv.Atoi(maxResolutionParts[0])
	if err != nil || maxWidth <= 0 {
		return tmpSpecs, fmt.Errorf("invalid %s width: %s", constants.AnnotationVideoMaxResolution, maxResolutionParts[0])
	}

	maxHeight, err := strconv.Atoi(maxResolutionParts[1])
	if err != nil || maxHeight <= 0 {
		return tmpSpecs, fmt.Errorf("invalid %s height: %s", constants.AnnotationVideoMaxResolution, maxResolutionParts[1])
	}

	if userProvidedMaxResolution {
		maxArea := maxWidth * maxHeight
		area := width * height
		if maxArea < area {
			return tmpSpecs, fmt.Errorf("max-resolution area (%dx%d=%d) must be greater than or equal to resolution area (%dx%d=%d)",
				maxWidth, maxHeight, maxArea, width, height, area)
		}
	}

	fps := 60
	if fpsStr, ok := realReq.GetAnnotations()[constants.AnnotationVideoFPS]; ok && fpsStr != "" {
		fps, err = strconv.Atoi(fpsStr)
		if err != nil || fps <= 0 {
			return tmpSpecs, fmt.Errorf("invalid %s: %s", constants.AnnotationVideoFPS, fpsStr)
		}
	}

	videoMemorySize := int64(math.Ceil(float64(maxWidth) * float64(maxHeight) * 4 * 1.2))

	videoParam := fmt.Sprintf("video=vfb:enable,%dx%dM-32@%d", width, height, fps)
	videomemoryParam := fmt.Sprintf("vfb.videomemorysize=%d", videoMemorySize)

	cmdlineAppend := []string{videoParam, videomemoryParam}
	cmdlineAppendJSON, err := jsoniter.Marshal(cmdlineAppend)
	if err != nil {
		return tmpSpecs, fmt.Errorf("failed to marshal cmdline append: %v", err)
	}

	log.G(ctx).Debugf("%v genVideoAnnotationOpt: resolution=%s, max-resolution=%s, fps=%d, videomemorysize=%d, cmdline=%s",
		opts.SandboxID, resolution, maxResolution, fps, videoMemorySize, string(cmdlineAppendJSON))

	// Union instead of overwrite so template and video params both survive,
	// regardless of the order the spec opts are applied in.
	tmpSpecs = append(tmpSpecs, func(_ context.Context, _ oci.Client, _ *containers.Container, s *oci.Spec) error {
		if s.Annotations == nil {
			s.Annotations = make(map[string]string)
		}
		if err := kernelcmdline.MergeAnnotation(s.Annotations, constants.AnnotationVMKernelCmdlineAppend, string(cmdlineAppendJSON)); err != nil {
			return err
		}
		return nil
	})

	return tmpSpecs, nil
}
