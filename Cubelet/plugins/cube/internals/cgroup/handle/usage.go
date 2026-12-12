package handle

import (
	"math"
	"os"
)

func IsCgroupV1UnlimitedMemoryLimit(limit uint64) bool {
	pageMask := uint64(os.Getpagesize() - 1)
	return limit == uint64(math.MaxInt64)&^pageMask
}

type ResourceLimit struct {
	Value     uint64
	Unlimited bool
}

type CPULimit struct {
	QuotaUS   uint64
	PeriodUS  uint64
	Unlimited bool
}

type UsageSnapshot struct {
	CPUUsageTotalNS          uint64
	CPUUserTotalNS           uint64
	CPUSystemTotalNS         uint64
	CPUThrottledTotalNS      uint64
	CPUPeriodsTotal          uint64
	CPUThrottledPeriodsTotal uint64
	CPULimit                 CPULimit

	MemoryCurrentBytes uint64
	// MemoryAnonBytes is anonymous memory (guest RAM, heap, stack, private
	// mappings). Without swap the host cannot reclaim it, so it is the value to
	// compare against a memory quota. On cgroup v1 it maps to total_rss.
	MemoryAnonBytes uint64
	// MemoryFileBytes is file-backed page cache, including shmem/tmpfs. The host
	// can reclaim it, though dirty pages need writeback first. It is not RSS, and
	// it is not the difference between current and anon, which also includes
	// kernel memory. On cgroup v1 it maps to total_cache.
	MemoryFileBytes     uint64
	MemoryLimit         ResourceLimit
	MemoryFailuresTotal uint64
}
