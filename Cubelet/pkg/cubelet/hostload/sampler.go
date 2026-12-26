// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package hostload

import (
	"bufio"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/masterclient"
)

// Test seams: the proc paths are variables so the sampler tests can feed
// canned kernel output instead of the real host files.
var (
	procStatPath    = "/proc/stat"
	procMemInfoPath = "/proc/meminfo"
)

// hostLoadSampler converts raw /proc counters into the load metrics the
// scheduler's physical-resource guards expect (memFilter / cpuFilter):
//
//   - CpuUtilPercent: busy fraction of the CPU across the delta between two
//     consecutive samples, in 0~100. The delta spans the window since the
//     previous heartbeat, so the value is an average over that window rather
//     than an instantaneous tick.
//   - MemUsageMB: MemTotal - MemAvailable, so reclaimable page cache does not
//     read as load. This matches what memFilter compares against
//     (MemMBTotal - MemUsage must leave room for the request + reserved).
//
// The first Collect call only records the baseline (no delta yet) and reports
// not-ok; the scheduler treats that window as "no load metrics" instead of
// silently admitting on a zero value (issue #1939).
type Sampler struct {
	mu     sync.Mutex
	prev   procStatSample
	prevOK bool
	prevAt time.Time
}

type procStatSample struct {
	total uint64
	idle  uint64
}

// Collect samples the host once per heartbeat through the shared sampler;
// ok=false means "no fresh load reading" (first sample or read failure),
// never "zero load".
func Collect() (*masterclient.LoadMetrics, time.Time, bool) {
	return shared.collect()
}

var shared Sampler

func (s *Sampler) collect() (*masterclient.LoadMetrics, time.Time, bool) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	cur, err := readProcStatSample(procStatPath)
	if err != nil {
		return nil, time.Time{}, false
	}
	mem, err := readMemUsageMB(procMemInfoPath)
	if err != nil {
		return nil, time.Time{}, false
	}

	var cpuUtil float64
	ok := false
	if s.prevOK {
		dTotal := cur.total - s.prev.total
		dIdle := cur.idle - s.prev.idle
		// Guard against counter resets (VM resume, container restart) and
		// zero-width windows: both must fall back to "no reading".
		if s.prevAt.Before(now) && dTotal > 0 && dIdle <= dTotal {
			idleFrac := float64(dIdle) / float64(dTotal)
			cpuUtil = math.Max(0, math.Min(100, (1-idleFrac)*100))
			ok = true
		}
	}
	s.prev = cur
	s.prevOK = true
	s.prevAt = now

	if !ok {
		return nil, time.Time{}, false
	}
	return &masterclient.LoadMetrics{
		CpuUtilPercent: cpuUtil,
		MemTotalMB:     mem.totalMB,
		MemAvailableMB: mem.availableMB,
		MemUsageMB:     mem.usageMB,
	}, now, true
}

type memUsage struct {
	totalMB     int64
	availableMB int64
	usageMB     int64
}

// readProcStatSample parses the aggregate "cpu " line of /proc/stat.
// total sums every counter column except guest/guest_nice: the kernel
// already accounts guest time inside user/nice, so summing the guest
// columns again would inflate total without inflating idle and
// overestimate utilization on hosts running microVMs. idle is idle +
// iowait, matching how the kernel and node exporters attribute unbusy
// time.
func readProcStatSample(path string) (procStatSample, error) {
	f, err := os.Open(path)
	if err != nil {
		return procStatSample{}, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)[1:]
		if len(fields) < 4 {
			return procStatSample{}, strconv.ErrSyntax
		}
		var total, idle uint64
		for i, field := range fields {
			v, err := strconv.ParseUint(field, 10, 64)
			if err != nil {
				return procStatSample{}, err
			}
			if i == 8 || i == 9 { // guest, guest_nice: already in user/nice
				continue
			}
			total += v
			if i == 3 || i == 4 { // idle, iowait
				idle += v
			}
		}
		return procStatSample{total: total, idle: idle}, nil
	}
	if err := scanner.Err(); err != nil {
		return procStatSample{}, err
	}
	return procStatSample{}, os.ErrNotExist
}

// readMemUsageMB reads MemTotal and MemAvailable from /proc/meminfo (kB) and
// derives the unreclaimable usage. MemAvailable appeared in kernel 3.14; on
// older kernels fall back to MemFree + Buffers + Cached.
func readMemUsageMB(path string) (memUsage, error) {
	f, err := os.Open(path)
	if err != nil {
		return memUsage{}, err
	}
	defer f.Close()

	var totalKB, memFreeKB, buffersKB, cachedKB, availableKB int64
	haveTotal, haveAvailable := false, false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		v, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			totalKB, haveTotal = v, true
		case "MemAvailable:":
			availableKB, haveAvailable = v, true
		case "MemFree:":
			memFreeKB = v
		case "Buffers:":
			buffersKB = v
		case "Cached:":
			cachedKB = v
		}
	}
	if err := scanner.Err(); err != nil {
		return memUsage{}, err
	}
	if !haveTotal {
		return memUsage{}, os.ErrNotExist
	}
	if !haveAvailable {
		availableKB = memFreeKB + buffersKB + cachedKB
	}
	kbToMB := func(kb int64) int64 { return (kb + 512) / 1024 }
	total := kbToMB(totalKB)
	available := kbToMB(availableKB)
	usage := total - available
	if usage < 0 {
		usage = 0
	}
	return memUsage{totalMB: total, availableMB: available, usageMB: usage}, nil
}
