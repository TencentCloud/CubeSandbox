// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubelet

import "github.com/prometheus/procfs"

// hostCPUSampler is owned by the serialized node status loop. Use the
// aggregate host counters, independent of sandbox quotas and overcommit.
type hostCPUSampler struct {
	previous *procfs.CPUStat
}

func (s *hostCPUSampler) sample() (*float64, *int64) {
	fs, err := procfs.NewDefaultFS()
	if err != nil {
		return nil, nil
	}
	var cpu *float64
	if stat, err := fs.Stat(); err == nil {
		cpu = s.update(stat.CPUTotal)
	}
	mem, err := fs.Meminfo()
	if err != nil {
		return cpu, nil
	}
	return cpu, hostMemoryUsage(mem)
}

func (s *hostCPUSampler) update(cur procfs.CPUStat) *float64 {
	prev := s.previous
	s.previous = &cur
	if prev == nil {
		return nil
	}
	// User and nice already include guest time. I/O wait is not CPU work.
	busy := func(c procfs.CPUStat) float64 { return c.User + c.Nice + c.System + c.IRQ + c.SoftIRQ + c.Steal }
	work := busy(cur) - busy(*prev)
	idle := (cur.Idle - prev.Idle) + (cur.Iowait - prev.Iowait)
	if work < 0 || idle < 0 || work+idle <= 0 {
		return nil
	}
	pct := 100 * (work / (work + idle))
	return &pct
}

// Registration rounds MemTotal up. Round available memory down so the
// scheduler never counts a partial MiB as usable.
func hostMemoryUsage(mem procfs.Meminfo) *int64 {
	total, available := mem.MemTotalBytes, mem.MemAvailableBytes
	if total == nil || available == nil || *total == 0 || *available > *total {
		return nil
	}
	totalMB := 1 + (*total-1)>>20
	used := int64(totalMB) - int64(*available>>20)
	return &used
}
