// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	minRootfsBackendAllocBytes uint64 = 1 << 30   // 1 GiB, matches Cubelet unifiedStorageSize
	rootfsResizeStepBytes      uint64 = 512 << 20 // 512 MiB step (aligns ext4 block groups, 4KiB blocks, and MiB API reporting)
	maxRootfsSizeBytes         uint64 = 1 << 50   // 1 PiB upper bound (prevents int64 MilliValue overflow and unreasonable allocations)
	bytesPerMiB                uint64 = 1 << 20
	bytesPerGiB                uint64 = 1 << 30
	rootfsWritableVolumeName   string = "cube_rootfs_rw"
)

var maxRootfsSizeQuantity = *resource.NewQuantity(int64(maxRootfsSizeBytes), resource.BinarySI)

// ParseRootfsSize parses and validates a user-supplied writable rootfs size in
// Kubernetes quantity syntax (matching writableLayerSize). It rejects empty,
// non-positive, oversized (> 1Pi), or fractional-byte quantities.
func ParseRootfsSize(raw string) (resource.Quantity, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return resource.Quantity{}, fmt.Errorf("rootfs_size must not be empty")
	}
	q, err := resource.ParseQuantity(trimmed)
	if err != nil {
		return resource.Quantity{}, fmt.Errorf("invalid rootfs_size %q: %w", raw, err)
	}
	if q.Sign() <= 0 {
		return resource.Quantity{}, fmt.Errorf("rootfs_size %q must be greater than 0", raw)
	}
	if q.Cmp(maxRootfsSizeQuantity) > 0 {
		return resource.Quantity{}, fmt.Errorf("rootfs_size %q exceeds maximum supported size (1Pi)", raw)
	}
	if q.Value() <= 0 {
		return resource.Quantity{}, fmt.Errorf("rootfs_size %q must be greater than 0", raw)
	}
	if q.MilliValue()%1000 != 0 {
		return resource.Quantity{}, fmt.Errorf("rootfs_size %q must be a whole number of bytes", raw)
	}
	return q, nil
}

// EffectiveBackendAllocBytes returns the backing block volume size Cubelet
// allocates for a requested writable rootfs quantity (minimum 1 GiB).
func EffectiveBackendAllocBytes(q resource.Quantity) uint64 {
	v := q.Value()
	if v <= 0 {
		return minRootfsBackendAllocBytes
	}
	if uint64(v) < minRootfsBackendAllocBytes {
		return minRootfsBackendAllocBytes
	}
	return uint64(v)
}

// SystemDiskSizeGiB returns the integer GiB system disk reservation for
// scheduler capacity checks and annotations (ceil GiB, minimum 1).
func SystemDiskSizeGiB(q resource.Quantity) int64 {
	alloc := EffectiveBackendAllocBytes(q)
	gib := (alloc + bytesPerGiB - 1) / bytesPerGiB
	if gib < 1 {
		gib = 1
	}
	return int64(gib)
}

func pluginVolumeNameSet(annotations map[string]string) map[string]struct{} {
	raw := strings.TrimSpace(annotations[AnnotationPluginVolumeSources])
	if raw == "" {
		return nil
	}
	var entries []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(raw), &entries); err != nil || len(entries) == 0 {
		return nil
	}
	names := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if name := strings.TrimSpace(e.Name); name != "" {
			names[name] = struct{}{}
		}
	}
	return names
}

// rootfsEmptyDirIndex locates the writable rootfs default-medium EmptyDir
// volume, preferring the canonical "cube_rootfs_rw" volume and skipping plugin
// volume placeholders. Returns -1 when no candidate exists.
func rootfsEmptyDirIndex(req *types.CreateCubeSandboxReq) int {
	if req == nil || len(req.Volumes) == 0 {
		return -1
	}
	pluginNames := pluginVolumeNameSet(req.Annotations)
	fallback := -1
	fallbackWithLimit := -1
	for i, v := range req.Volumes {
		if v == nil || v.VolumeSource == nil || v.VolumeSource.EmptyDir == nil {
			continue
		}
		if v.VolumeSource.EmptyDir.Medium != 0 {
			continue
		}
		name := strings.TrimSpace(v.Name)
		if _, isPlugin := pluginNames[name]; isPlugin {
			continue
		}
		if name == rootfsWritableVolumeName {
			return i
		}
		if fallback < 0 {
			fallback = i
		}
		if fallbackWithLimit < 0 && strings.TrimSpace(v.VolumeSource.EmptyDir.SizeLimit) != "" {
			fallbackWithLimit = i
		}
	}
	if fallbackWithLimit >= 0 {
		return fallbackWithLimit
	}
	return fallback
}

// BaselineRootfsSize extracts the trusted writable rootfs baseline size from a
// template or sandbox create request. Returns ok=false when no baseline metadata
// is present (never defaults to 0).
func BaselineRootfsSize(req *types.CreateCubeSandboxReq) (resource.Quantity, bool, error) {
	if req == nil {
		return resource.Quantity{}, false, nil
	}
	if idx := rootfsEmptyDirIndex(req); idx >= 0 {
		if raw := strings.TrimSpace(req.Volumes[idx].VolumeSource.EmptyDir.SizeLimit); raw != "" {
			q, err := ParseRootfsSize(raw)
			if err != nil {
				return resource.Quantity{}, false, fmt.Errorf("parse baseline volume size_limit: %w", err)
			}
			return q, true, nil
		}
	}
	return BaselineRootfsSizeFromAnnotations(req.Annotations)
}

// BaselineRootfsSizeFromAnnotations extracts the trusted writable rootfs
// baseline size from sandbox/template annotations.
func BaselineRootfsSizeFromAnnotations(annotations map[string]string) (resource.Quantity, bool, error) {
	if len(annotations) == 0 {
		return resource.Quantity{}, false, nil
	}
	if raw := strings.TrimSpace(annotations[constants.CubeAnnotationWritableLayerSize]); raw != "" {
		q, err := ParseRootfsSize(raw)
		if err != nil {
			return resource.Quantity{}, false, fmt.Errorf("parse baseline %s: %w", constants.CubeAnnotationWritableLayerSize, err)
		}
		return q, true, nil
	}
	if raw := strings.TrimSpace(annotations[constants.CubeAnnotationsSystemDiskSize]); raw != "" {
		gib, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || gib <= 0 || uint64(gib) > maxRootfsSizeBytes/bytesPerGiB {
			return resource.Quantity{}, false, fmt.Errorf("parse baseline %s=%q", constants.CubeAnnotationsSystemDiskSize, raw)
		}
		return *resource.NewQuantity(gib*int64(bytesPerGiB), resource.BinarySI), true, nil
	}
	return resource.Quantity{}, false, nil
}

// RootfsDiskSizeMB computes the effective writable rootfs size in MiB for
// SandboxData / SandboxBriefData responses. Returns 0 when unknown.
func RootfsDiskSizeMB(req *types.CreateCubeSandboxReq) int32 {
	if q, ok, err := BaselineRootfsSize(req); err == nil && ok {
		return quantityBytesToMiB(uint64(q.Value()))
	}
	return 0
}

// RootfsDiskSizeMBFromAnnotations computes the writable rootfs size in MiB from
// sandbox annotations when no full CreateCubeSandboxReq is available.
func RootfsDiskSizeMBFromAnnotations(annotations map[string]string) int32 {
	if q, ok, err := BaselineRootfsSizeFromAnnotations(annotations); err == nil && ok {
		return quantityBytesToMiB(uint64(q.Value()))
	}
	return 0
}

func quantityBytesToMiB(bytes uint64) int32 {
	if bytes == 0 {
		return 0
	}
	mib := (bytes + bytesPerMiB - 1) / bytesPerMiB
	if mib > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(mib)
}

// RootfsResizePlan captures the validated create-time rootfs resize decision so
// callers can validate once early (before locality/replica binding or placement)
// and apply the result to placement previews and the final request without
// repeating parsing or validation.
type RootfsResizePlan struct {
	resize  bool
	targetQ resource.Quantity
}

// NeedsResize reports whether the plan expands the rootfs beyond its baseline.
func (p RootfsResizePlan) NeedsResize() bool {
	return p.resize
}

// ResolveRootfsResizePlan validates rawTarget against baseReq (and optional
// snapshotRootfsBytes) without mutating any request.
func ResolveRootfsResizePlan(
	baseReq *types.CreateCubeSandboxReq,
	rawTarget string,
	snapshotRootfsBytes uint64,
	backend string,
) (RootfsResizePlan, error) {
	trimmed := strings.TrimSpace(rawTarget)
	if trimmed == "" {
		return RootfsResizePlan{}, nil
	}
	targetQ, err := ParseRootfsSize(trimmed)
	if err != nil {
		return RootfsResizePlan{}, err
	}
	baseQ, hasBase, err := BaselineRootfsSize(baseReq)
	if err != nil {
		return RootfsResizePlan{}, err
	}
	if !hasBase && snapshotRootfsBytes == 0 {
		return RootfsResizePlan{}, fmt.Errorf("cannot resize rootfs: baseline rootfs size metadata is missing")
	}
	targetBytes := uint64(targetQ.Value())
	targetAlloc := EffectiveBackendAllocBytes(targetQ)
	if hasBase {
		if targetQ.Cmp(baseQ) < 0 {
			return RootfsResizePlan{}, fmt.Errorf("requested rootfs_size (%s) must be >= baseline rootfs size (%s)", targetQ.String(), baseQ.String())
		}
		// Normalize legacy GiB-rounded snapshot records: before create-time
		// rootfs resize, snapshot rows stored `system_disk_size << 30` (ceil GiB
		// of baseQ, e.g. 2560Mi -> 3Gi) rather than the actual backing volume
		// size. When snapshotRootfsBytes matches that legacy GiB-rounded value
		// for baseQ, normalize it to baseAlloc so equal-baseline no-ops (e.g.
		// 2560Mi) are not falsely rejected as shrinks.
		baseAlloc := EffectiveBackendAllocBytes(baseQ)
		effectiveSnapBytes := snapshotRootfsBytes
		if effectiveSnapBytes > baseAlloc {
			legacyRounded := uint64(SystemDiskSizeGiB(baseQ)) * bytesPerGiB
			if effectiveSnapBytes == legacyRounded {
				effectiveSnapBytes = baseAlloc
			}
		}
		if effectiveSnapBytes > 0 && targetAlloc < effectiveSnapBytes {
			return RootfsResizePlan{}, fmt.Errorf("requested rootfs_size (%s, %d bytes) must be >= snapshot rootfs size (%d bytes)", targetQ.String(), targetAlloc, effectiveSnapBytes)
		}
		// Idempotent no-op when equal to baseline and already covers snapshot size.
		if targetQ.Cmp(baseQ) == 0 && (effectiveSnapBytes == 0 || targetAlloc >= effectiveSnapBytes) {
			return RootfsResizePlan{}, nil
		}
	} else if snapshotRootfsBytes > 0 {
		// Without baseline metadata, compare the requested size directly so values
		// below the 1 GiB backend minimum cannot be clamped into a false no-op.
		if targetBytes < snapshotRootfsBytes {
			return RootfsResizePlan{}, fmt.Errorf("requested rootfs_size (%s, %d bytes) must be >= snapshot rootfs size (%d bytes)", targetQ.String(), targetBytes, snapshotRootfsBytes)
		}
		if targetBytes == snapshotRootfsBytes {
			return RootfsResizePlan{}, nil
		}
	}

	if uint64(targetQ.Value())%rootfsResizeStepBytes != 0 {
		return RootfsResizePlan{}, fmt.Errorf("requested rootfs_size (%s) must be a multiple of 512Mi", targetQ.String())
	}

	if constants.IsS3Backend(backend) {
		return RootfsResizePlan{}, fmt.Errorf("rootfs resize is not supported on s3 backend")
	}

	return RootfsResizePlan{
		resize:  true,
		targetQ: targetQ,
	}, nil
}

// ApplyTo applies a previously resolved resize plan onto reqInOut without
// mutating any shared template slice or map in place.
func (p RootfsResizePlan) ApplyTo(reqInOut *types.CreateCubeSandboxReq) {
	if reqInOut == nil {
		return
	}
	if !p.resize {
		reqInOut.RootfsSize = ""
		return
	}

	// Clone the slice and only the target rootfs EmptyDir volume so cached
	// template specs and non-rootfs EmptyDir volumes are never mutated in place.
	if idx := rootfsEmptyDirIndex(reqInOut); idx >= 0 {
		clonedVols := append([]*types.Volume(nil), reqInOut.Volumes...)
		vCopy := *clonedVols[idx]
		vsCopy := *vCopy.VolumeSource
		edCopy := *vsCopy.EmptyDir
		edCopy.SizeLimit = p.targetQ.String()
		vsCopy.EmptyDir = &edCopy
		vCopy.VolumeSource = &vsCopy
		clonedVols[idx] = &vCopy
		reqInOut.Volumes = clonedVols
	}

	annotations := make(map[string]string, len(reqInOut.Annotations)+2)
	for k, v := range reqInOut.Annotations {
		annotations[k] = v
	}
	annotations[constants.CubeAnnotationWritableLayerSize] = p.targetQ.String()
	annotations[constants.CubeAnnotationsSystemDiskSize] = strconv.FormatInt(SystemDiskSizeGiB(p.targetQ), 10)
	reqInOut.Annotations = annotations
	reqInOut.RootfsSize = ""
}

// ApplyRootfsResize validates rawTarget against baseReq (and optional
// snapshotRootfsBytes) and, when growth is required, updates reqInOut's default
// EmptyDir volume and rootfs annotations without mutating baseReq.
func ApplyRootfsResize(
	baseReq, reqInOut *types.CreateCubeSandboxReq,
	rawTarget string,
	snapshotRootfsBytes uint64,
	backend string,
) error {
	plan, err := ResolveRootfsResizePlan(baseReq, rawTarget, snapshotRootfsBytes, backend)
	if err != nil {
		return err
	}
	plan.ApplyTo(reqInOut)
	return nil
}
