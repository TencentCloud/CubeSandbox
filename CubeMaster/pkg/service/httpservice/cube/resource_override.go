// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
)

func requestedSandboxResources(req *types.CreateCubeSandboxReq) *types.Resource {
	if req == nil {
		return nil
	}
	if req.Resources != nil && (strings.TrimSpace(req.Resources.Cpu) != "" || strings.TrimSpace(req.Resources.Mem) != "") {
		return &types.Resource{
			Cpu: strings.TrimSpace(req.Resources.Cpu),
			Mem: strings.TrimSpace(req.Resources.Mem),
		}
	}
	if len(req.Containers) == 0 || req.Containers[0] == nil || req.Containers[0].Resources == nil {
		return nil
	}
	r := req.Containers[0].Resources
	if strings.TrimSpace(r.Cpu) == "" && strings.TrimSpace(r.Mem) == "" {
		return nil
	}
	return &types.Resource{
		Cpu: strings.TrimSpace(r.Cpu),
		Mem: strings.TrimSpace(r.Mem),
	}
}

func parsePositiveAnnotationInt(annotations map[string]string, key string, fallback int) int {
	v, err := strconv.Atoi(strings.TrimSpace(annotations[key]))
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

func resolveDesiredCPU(raw string, bootCPU, maxCPU int) (int, error) {
	if raw == "" {
		return bootCPU, nil
	}
	desired, err := templatecenter.ParseWholeVCPU(raw)
	if err != nil {
		return 0, err
	}
	if desired < bootCPU {
		return 0, fmt.Errorf("requested cpu (%d) must be >= template cpu (%d)", desired, bootCPU)
	}
	if desired > maxCPU {
		return 0, fmt.Errorf("requested cpu (%d) exceeds template max_cpu (%d)", desired, maxCPU)
	}
	return desired, nil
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
	if requested == nil || (requested.Cpu == "" && requested.Mem == "") {
		return nil
	}
	if len(templateReq.Containers) == 0 || templateReq.Containers[0] == nil || templateReq.Containers[0].Resources == nil {
		return fmt.Errorf("template has no container resources to override")
	}
	if len(reqInOut.Containers) == 0 || reqInOut.Containers[0] == nil {
		return fmt.Errorf("merged sandbox request has no container")
	}

	tplRes := templateReq.Containers[0].Resources
	bootCPU, err := templatecenter.ParseBootVCPU(tplRes.Cpu)
	if err != nil {
		return fmt.Errorf("parse template cpu: %w", err)
	}
	bootMem, err := templatecenter.ParseMemoryMiB(tplRes.Mem)
	if err != nil {
		return fmt.Errorf("parse template memory: %w", err)
	}

	maxCPU := parsePositiveAnnotationInt(templateReq.Annotations, constants.CubeAnnotationVMMaxCPU, bootCPU)
	maxMem := parsePositiveAnnotationInt(templateReq.Annotations, constants.CubeAnnotationVMMaxMemoryMB, bootMem)

	desiredCPU, err := resolveDesiredCPU(requested.Cpu, bootCPU, maxCPU)
	if err != nil {
		return err
	}
	desiredMem, err := resolveDesiredMemoryMiB(requested.Mem, bootMem, maxMem)
	if err != nil {
		return err
	}
	if desiredCPU == bootCPU && desiredMem == bootMem {
		return nil
	}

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
	if desiredCPU != bootCPU {
		cpuStr := fmt.Sprintf("%dm", desiredCPU*1000)
		resCopy.Cpu = cpuStr
		if resCopy.Limit != nil {
			resCopy.Limit.Cpu = cpuStr
		}
	}
	if desiredMem != bootMem {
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

	annotations := make(map[string]string, len(reqInOut.Annotations)+2)
	for k, v := range reqInOut.Annotations {
		annotations[k] = v
	}
	annotations[constants.CubeAnnotationVMSnapshotCPU] = strconv.Itoa(bootCPU)
	annotations[constants.CubeAnnotationVMSnapshotMemoryMB] = strconv.Itoa(bootMem)
	reqInOut.Annotations = annotations
	return nil
}
