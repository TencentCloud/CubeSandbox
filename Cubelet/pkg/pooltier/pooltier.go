// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package pooltier selects cgroup and TAP pool sizes from host CPU and memory.
package pooltier

import (
	"fmt"
	goruntime "runtime"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
)

// Tier is one machine class plus the pool sizes it defaults to.
type Tier struct {
	// Name is the stable identifier used in startup logs.
	Name           string
	MinCPUs        int
	MinMemMB       int64
	CgroupPoolSize int
	TapInitNum     int
}

// tiers is ordered largest-first; Select returns the first tier whose CPU and
// memory bounds are both met.
var tiers = []Tier{
	{Name: "xlarge", MinCPUs: 128, MinMemMB: 690 * 1024, CgroupPoolSize: 5000, TapInitNum: 1000},
	{Name: "large", MinCPUs: 96, MinMemMB: 345 * 1024, CgroupPoolSize: 3000, TapInitNum: 500},
	{Name: "medium", MinCPUs: 32, MinMemMB: 115 * 1024, CgroupPoolSize: 1800, TapInitNum: 400},
	{Name: "small", MinCPUs: 16, MinMemMB: 28 * 1024, CgroupPoolSize: 1000, TapInitNum: 300},
	// minimal is the fallback tier. TapInitNum must stay nonzero.
	{Name: "minimal", CgroupPoolSize: 500, TapInitNum: 200},
}

// HostSpec is the measured capacity of the machine the pools are sized for.
type HostSpec struct {
	CPUs       int
	MemTotalMB int64
}

// Select returns the tier matching the given host capacity.
func Select(cpus int, memTotalMB int64) Tier {
	for _, t := range tiers {
		if cpus >= t.MinCPUs && memTotalMB >= t.MinMemMB {
			return t
		}
	}
	return tiers[len(tiers)-1]
}

// SelectForHost measures the host and returns the selected tier with its
// capacity. On failure it returns the floor tier and the error.
func SelectForHost() (Tier, HostSpec, error) {
	spec := HostSpec{CPUs: hostCPUCount()}
	memMB, err := readMemTotalMB()
	if err != nil {
		return Select(spec.CPUs, 0), spec, fmt.Errorf("detect host memory: %w", err)
	}
	spec.MemTotalMB = memMB
	return Select(spec.CPUs, memMB), spec, nil
}

// hostCPUCount and readMemTotalMB are test seams. MemTotal detection lives in
// pkg/config so pool sizing and node capacity reporting read the host once.
var (
	hostCPUCount = func() int {
		return goruntime.NumCPU()
	}
	readMemTotalMB = config.DetectHostMemoryTotalMB
)
