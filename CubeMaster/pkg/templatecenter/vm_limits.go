// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"fmt"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

const (
	// MaxVMVCPUs matches Cloud Hypervisor's u8 max_vcpus ceiling.
	MaxVMVCPUs = 255
	// ACPIMemoryHotplugAlignMiB is the 128 MiB DIMM alignment required by Cloud Hypervisor ACPI hotplug.
	ACPIMemoryHotplugAlignMiB = 128
	bytesPerMiB               = 1024 * 1024
)

// ParseWholeVCPU parses a Kubernetes CPU quantity that must represent a positive
// whole vCPU count (e.g. "2", "4000m").
func ParseWholeVCPU(raw string) (int, error) {
	q, err := resource.ParseQuantity(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("invalid cpu quantity %q: %w", raw, err)
	}
	milli := q.MilliValue()
	if milli <= 0 || milli%1000 != 0 {
		return 0, fmt.Errorf("cpu %q must be a positive whole number of vCPUs", raw)
	}
	vcpus := int(milli / 1000)
	if vcpus > MaxVMVCPUs {
		return 0, fmt.Errorf("cpu %q exceeds max supported vCPUs (%d)", raw, MaxVMVCPUs)
	}
	return vcpus, nil
}

// ParseBootCPUMilli parses a template's boot CPU quantity, returning both the
// VM vCPU count (rounding fractional millicores up the same way Cubelet maps
// CPU quantities to VM vCPUs) and the exact millicore value.
func ParseBootCPUMilli(raw string) (bootVCPU int, milli int64, err error) {
	q, err := resource.ParseQuantity(strings.TrimSpace(raw))
	if err != nil {
		return 0, 0, fmt.Errorf("invalid cpu quantity %q: %w", raw, err)
	}
	milli = q.MilliValue()
	if milli <= 0 {
		return 0, 0, fmt.Errorf("cpu %q must be positive", raw)
	}
	return int((milli + 999) / 1000), milli, nil
}

// ParseMemoryMiB parses a Kubernetes memory quantity into a positive whole MiB count.
func ParseMemoryMiB(raw string) (int, error) {
	q, err := resource.ParseQuantity(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("invalid memory quantity %q: %w", raw, err)
	}
	bytes := q.Value()
	if bytes <= 0 || bytes%bytesPerMiB != 0 {
		return 0, fmt.Errorf("memory %q must be a positive multiple of 1Mi", raw)
	}
	return int(bytes / bytesPerMiB), nil
}

// ValidateMaxCPU checks that maxCPU is within [bootCPU, MaxVMVCPUs].
func ValidateMaxCPU(bootCPU, maxCPU int) error {
	if maxCPU < bootCPU {
		return fmt.Errorf("max_cpu (%d) must be >= template cpu (%d)", maxCPU, bootCPU)
	}
	if maxCPU > MaxVMVCPUs {
		return fmt.Errorf("max_cpu (%d) exceeds limit (%d)", maxCPU, MaxVMVCPUs)
	}
	return nil
}

// ValidateMemoryDelta checks that targetMemMiB is >= bootMemMiB and aligned to
// 128 MiB above bootMemMiB for ACPI memory hotplug.
func ValidateMemoryDelta(field string, bootMemMiB, targetMemMiB int) error {
	if targetMemMiB < bootMemMiB {
		return fmt.Errorf("%s (%dMi) must be >= template memory (%dMi)", field, targetMemMiB, bootMemMiB)
	}
	if (targetMemMiB-bootMemMiB)%ACPIMemoryHotplugAlignMiB != 0 {
		return fmt.Errorf("%s (%dMi) minus template memory (%dMi) must be a multiple of %dMi",
			field, targetMemMiB, bootMemMiB, ACPIMemoryHotplugAlignMiB)
	}
	return nil
}

func resolveTemplateMaxResources(req *types.CreateTemplateFromImageReq) (maxCPU, maxMemMiB int, err error) {
	rawMaxCPU := strings.TrimSpace(req.MaxCPU)
	rawMaxMem := strings.TrimSpace(req.MaxMemory)
	if rawMaxCPU == "" && rawMaxMem == "" {
		return 0, 0, nil
	}

	res := templateResources(req)
	if rawMaxCPU != "" {
		bootCPU, bootCPUMilli, err := ParseBootCPUMilli(res.CPU)
		if err != nil {
			return 0, 0, err
		}
		parsed, err := ParseWholeVCPU(rawMaxCPU)
		if err != nil {
			return 0, 0, fmt.Errorf("max_cpu: %w", err)
		}
		if err := ValidateMaxCPU(bootCPU, parsed); err != nil {
			return 0, 0, err
		}
		if int64(parsed)*1000 > bootCPUMilli {
			maxCPU = parsed
		}
	}

	if rawMaxMem != "" {
		bootMem, err := ParseMemoryMiB(res.Memory)
		if err != nil {
			return 0, 0, err
		}
		parsed, err := ParseMemoryMiB(rawMaxMem)
		if err != nil {
			return 0, 0, fmt.Errorf("max_memory: %w", err)
		}
		if err := ValidateMemoryDelta("max_memory", bootMem, parsed); err != nil {
			return 0, 0, err
		}
		if parsed > bootMem {
			maxMemMiB = parsed
		}
	}

	return maxCPU, maxMemMiB, nil
}

func validateTemplateMaxResources(req *types.CreateTemplateFromImageReq) error {
	_, _, err := resolveTemplateMaxResources(req)
	return err
}

func applyTemplateMaxResourceAnnotations(req *types.CreateTemplateFromImageReq, annotations map[string]string) error {
	maxCPU, maxMemMiB, err := resolveTemplateMaxResources(req)
	if err != nil {
		return err
	}
	if maxCPU > 0 {
		annotations[constants.CubeAnnotationVMMaxCPU] = strconv.Itoa(maxCPU)
	}
	if maxMemMiB > 0 {
		annotations[constants.CubeAnnotationVMMaxMemoryMB] = strconv.Itoa(maxMemMiB)
	}
	return nil
}
