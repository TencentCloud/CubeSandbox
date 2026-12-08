// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
)

func nonEmptyTrimmedResource(r *types.Resource) *types.Resource {
	if r == nil {
		return nil
	}
	cpu := strings.TrimSpace(r.Cpu)
	mem := strings.TrimSpace(r.Mem)
	if cpu == "" && mem == "" {
		return nil
	}
	return &types.Resource{Cpu: cpu, Mem: mem}
}

func requestedSandboxResources(req *types.CreateCubeSandboxReq) *types.Resource {
	if req == nil {
		return nil
	}
	// Only honour explicit top-level Resources overrides so direct CubeMaster
	// callers passing legacy boilerplate Containers[0].Resources keep the
	// historical overwrite-from-template behaviour.
	return nonEmptyTrimmedResource(req.Resources)
}

func parsePositiveAnnotationInt(annotations map[string]string, key string, fallback int) int {
	v, err := strconv.Atoi(strings.TrimSpace(annotations[key]))
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

func resolveDesiredCPU(raw string, bootCPU int, bootCPUMilli int64, maxCPU int) (int, bool, error) {
	if raw == "" {
		return bootCPU, false, nil
	}
	// Echoing the template's exact boot CPU (including fractional values like
	// "500m") is a no-op and must not be rejected by whole-vCPU resize checks.
	if _, reqMilli, err := templatecenter.ParseBootCPUMilli(raw); err == nil && reqMilli == bootCPUMilli {
		return bootCPU, false, nil
	}
	desired, err := templatecenter.ParseWholeVCPU(raw)
	if err != nil {
		return 0, false, err
	}
	if desired < bootCPU {
		return 0, false, fmt.Errorf("requested cpu (%d) must be >= template cpu (%d)", desired, bootCPU)
	}
	if desired > maxCPU {
		return 0, false, fmt.Errorf("requested cpu (%d) exceeds template max_cpu (%d)", desired, maxCPU)
	}
	return desired, int64(desired)*1000 != bootCPUMilli, nil
}

func resolveDesiredMemoryMiB(raw string, bootMem, maxMem int) (int, error) {
	if raw == "" {
		return bootMem, nil
	}
	desired, err := templatecenter.ParseMemoryMiB(raw)
	if err != nil {
		return 0, err
	}
	if err := templatecenter.ValidateMemoryDelta("requested memory", bootMem, desired); err != nil {
		return 0, err
	}
	if desired > maxMem {
		return 0, fmt.Errorf("requested memory (%dMi) exceeds template max_memory (%dMi)", desired, maxMem)
	}
	return desired, nil
}

func applySandboxResourceOverride(templateReq, reqInOut *types.CreateCubeSandboxReq, requested *types.Resource) error {
	requested = nonEmptyTrimmedResource(requested)
	if requested == nil {
		reqInOut.Resources = nil
		return nil
	}
	if len(templateReq.Containers) == 0 || templateReq.Containers[0] == nil || templateReq.Containers[0].Resources == nil {
		return fmt.Errorf("template has no container resources to override")
	}
	if len(reqInOut.Containers) == 0 || reqInOut.Containers[0] == nil {
		return fmt.Errorf("merged sandbox request has no container")
	}

	tplRes := templateReq.Containers[0].Resources
	bootCPU, bootCPUMilli, err := templatecenter.ParseBootCPUMilli(tplRes.Cpu)
	if err != nil {
		return fmt.Errorf("parse template cpu: %w", err)
	}
	bootMem, err := templatecenter.ParseMemoryMiB(tplRes.Mem)
	if err != nil {
		return fmt.Errorf("parse template memory: %w", err)
	}

	rawMaxCPU := parsePositiveAnnotationInt(templateReq.Annotations, constants.CubeAnnotationVMMaxCPU, 0)
	hasMaxCPU := rawMaxCPU > 0
	maxCPU := bootCPU
	if hasMaxCPU {
		maxCPU = rawMaxCPU
	}
	maxMem := parsePositiveAnnotationInt(templateReq.Annotations, constants.CubeAnnotationVMMaxMemoryMB, bootMem)

	desiredCPU, cpuChanged, err := resolveDesiredCPU(requested.Cpu, bootCPU, bootCPUMilli, maxCPU)
	if err != nil {
		return err
	}
	if !hasMaxCPU && cpuChanged {
		return fmt.Errorf("requested cpu (%dm) exceeds template cpu (%dm)", desiredCPU*1000, bootCPUMilli)
	}
	desiredMem, err := resolveDesiredMemoryMiB(requested.Mem, bootMem, maxMem)
	if err != nil {
		return err
	}
	memChanged := desiredMem != bootMem
	if !cpuChanged && !memChanged {
		reqInOut.Resources = nil
		return nil
	}

	// Note: Cloud Hypervisor exposes 8 ACPI memory hotplug slots (HOTPLUG_COUNT = 8
	// in hypervisor/vmm/src/memory_manager.rs) that persist across VM snapshots.
	// Exceeding 8 chained memory resizes on the same VM-snapshot lineage fails
	// explicitly during post-restore resize in CubeShim (NoSlotAvailable).

	// Clone slice, container, resources, and annotations so cached templateReq is never mutated.
	ctrCopy := *reqInOut.Containers[0]
	resCopy := types.Resource{}
	if ctrCopy.Resources != nil {
		resCopy = *ctrCopy.Resources
		if ctrCopy.Resources.Limit != nil {
			limitCopy := *ctrCopy.Resources.Limit
			resCopy.Limit = &limitCopy
		}
	}
	if cpuChanged {
		cpuStr := fmt.Sprintf("%dm", desiredCPU*1000)
		resCopy.Cpu = cpuStr
		if resCopy.Limit != nil {
			resCopy.Limit.Cpu = cpuStr
		}
	}
	if memChanged {
		memStr := fmt.Sprintf("%dMi", desiredMem)
		resCopy.Mem = memStr
		if resCopy.Limit != nil {
			resCopy.Limit.Mem = memStr
		}
	}
	ctrCopy.Resources = &resCopy
	containers := make([]*types.Container, len(reqInOut.Containers))
	copy(containers, reqInOut.Containers)
	containers[0] = &ctrCopy
	reqInOut.Containers = containers
	reqInOut.Resources = nil

	annotations := make(map[string]string, len(reqInOut.Annotations)+2)
	for k, v := range reqInOut.Annotations {
		annotations[k] = v
	}
	annotations[constants.CubeAnnotationVMSnapshotCPU] = strconv.Itoa(bootCPU)
	annotations[constants.CubeAnnotationVMSnapshotMemoryMB] = strconv.Itoa(bootMem)
	reqInOut.Annotations = annotations
	return nil
}

// effectiveRequestForSnapshotPlacement builds a shallow preview of reqInOut
// with template container resources and annotations merged plus any top-level
// resource and rootfs overrides applied, so cross-node snapshot placement sees
// the final CPU/memory/disk request rather than pre-merge empty fields.
func effectiveRequestForSnapshotPlacement(templateReq, reqInOut *types.CreateCubeSandboxReq, resizePlan sandbox.RootfsResizePlan) (*types.CreateCubeSandboxReq, error) {
	if templateReq == nil {
		return reqInOut, nil
	}
	preview := *reqInOut
	preview.Containers = templateReq.Containers
	preview.Volumes = templateReq.Volumes
	if len(templateReq.Annotations) > 0 || len(reqInOut.Annotations) > 0 {
		preview.Annotations = make(map[string]string, len(templateReq.Annotations)+len(reqInOut.Annotations))
		maps.Copy(preview.Annotations, templateReq.Annotations)
		maps.Copy(preview.Annotations, reqInOut.Annotations)
	}
	if err := applySandboxResourceOverride(templateReq, &preview, requestedSandboxResources(reqInOut)); err != nil {
		return nil, err
	}
	resizePlan.ApplyTo(&preview)
	return &preview, nil
}

// effectiveCreateStorageBackend returns the authoritative backend persisted on
// templateReq, ignoring any client-supplied backend (which
// InheritCreateBackendFromTemplate discards later in the create flow).
func effectiveCreateStorageBackend(templateReq *types.CreateCubeSandboxReq) string {
	if templateReq == nil {
		return ""
	}
	if b := strings.TrimSpace(templateReq.Backend); b != "" {
		return b
	}
	if templateReq.Annotations != nil {
		if b := strings.TrimSpace(templateReq.Annotations[constants.CubeAnnotationStorageBackend]); b != "" {
			return b
		}
	}
	return ""
}
