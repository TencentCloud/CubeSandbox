// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

type resourceDemand struct {
	memBytes, cpuMilli int64
}

type resourceReservation struct {
	resourceDemand
	resume bool
}

type admissionQuota struct {
	config.HostConfigQuota
	memMB, cpuMilli int64
}

// Resolve host defaults outside the ledger lock, once per quota configuration.
func (l *local) admissionLimits() *admissionQuota {
	q := config.GetHostConf().Quota
	if cached := l.admissionQuota.Load(); cached != nil && cached.HostConfigQuota == q {
		return cached
	}
	resolved := &admissionQuota{q, config.ResolvedHostQuotaMemMB(q), config.ResolvedHostQuotaCPUMilli(q)}
	// Retry failed host detection on the next request instead of caching an
	// accidentally unbounded quota for the lifetime of the configuration.
	if resolved.memMB > 0 && resolved.cpuMilli > 0 {
		l.admissionQuota.Store(resolved)
	}
	return resolved
}

// admitAndReserve is shared by ordinary creates and Create-from-pause. The
// caller keeps the lease until the workflow succeeds or finishes rollback.
// Only bookkeeping holds admissionMu; storage, runtime and cleanup I/O do not.
func (l *local) admitAndReserve(ctx context.Context, opts *workflow.CreateContext) (func(), *errorcode.Ret) {
	noop := func() {}
	demand, err := requestDemand(opts.ReqInfo)
	if err != nil {
		return noop, &errorcode.Ret{RetCode: errorcode.ErrorCode_InvalidParamFormat, RetMsg: err.Error()}
	}
	id := opts.SandboxID
	quota := l.admissionLimits()
	l.admissionMu.Lock()
	defer l.admissionMu.Unlock()
	if l.reserved[id] != nil {
		return noop, &errorcode.Ret{RetCode: errorcode.ErrorCode_TaskStateInvalid, RetMsg: "sandbox creation is already in progress"}
	}
	sb, err := l.cubeboxManger.Get(ctx, id)
	if err != nil && !errors.Is(err, utils.ErrorKeyNotFound) && !errors.Is(err, utils.ErrorBucketNotFound) {
		return noop, admissionMetadataError(ctx, id, err.Error())
	}
	if sb != nil && (sb.SandboxID == id || sb.ID == id) {
		st := sb.GetStatus()
		if st == nil || st.Get().State() != cubebox.ContainerState_CONTAINER_PAUSED || opts.IsCreateSnapshot() {
			return noop, &errorcode.Ret{RetCode: errorcode.ErrorCode_PreConditionFailed, RetMsg: "sandbox already exists"}
		}
		// Until the exact cgroup shape is available, retain at least the old
		// host demand. This covers overhead missing from a restored request.
		if !validHostResources(sb.ResourceWithOverHead) {
			return noop, admissionMetadataError(ctx, id, "missing resource metadata")
		}
		demand.memBytes = max(demand.memBytes, sb.ResourceWithOverHead.HostMemQ.Value())
		demand.cpuMilli = max(demand.cpuMilli, sb.ResourceWithOverHead.HostCpuQ.MilliValue())
	}
	lease := &resourceReservation{resourceDemand: demand, resume: opts.IsPauseResume()}
	if rejected := l.checkAdmissionLocked(ctx, id, lease, quota); rejected != nil {
		noteResumeCapacityRejection(opts, lease, rejected)
		return noop, rejected
	}
	if l.reserved == nil {
		l.reserved = make(map[string]*resourceReservation)
	}
	l.reserved[id] = lease
	opts.ReserveResources = func(r *cubeboxstore.ResourceWithOverHead) error {
		quota := l.admissionLimits()
		l.admissionMu.Lock()
		defer l.admissionMu.Unlock()
		if l.reserved[id] != lease {
			return ret.Err(errorcode.ErrorCode_TaskStateInvalid, "resource reservation is no longer owned by this create")
		}
		if !validHostResources(r) {
			return ret.Err(errorcode.ErrorCode_UpdateLocalMetaDataFailed, "invalid resolved host resource demand")
		}
		next := &resourceReservation{
			resourceDemand: resourceDemand{memBytes: r.HostMemQ.Value(), cpuMilli: r.HostCpuQ.MilliValue()},
			resume:         lease.resume,
		}
		if rejected := l.checkAdmissionLocked(ctx, id, next, quota); rejected != nil {
			noteResumeCapacityRejection(opts, next, rejected)
			return ret.Err(rejected.RetCode, rejected.RetMsg)
		}
		lease.resourceDemand = next.resourceDemand
		return nil
	}
	return func() {
		l.admissionMu.Lock()
		defer l.admissionMu.Unlock()
		// An old, repeated release must never remove a retry's reservation.
		if l.reserved[id] == lease {
			delete(l.reserved, id)
		}
	}, nil
}

func noteResumeCapacityRejection(opts *workflow.CreateContext, lease *resourceReservation, rejected *errorcode.Ret) {
	if opts != nil && lease != nil && lease.resume && rejected != nil && rejected.RetCode == errorcode.ErrorCode_Conflict {
		opts.ResumeCapacityRejected = true
	}
}

func isMicroVMRow(sb *cubeboxstore.CubeBox) bool {
	if sb == nil || sb.OciRuntime == nil {
		return sb != nil
	}
	return constants.IsCubeRuntimeType(sb.OciRuntime.Type)
}

func admissionMetadataError(ctx context.Context, id, detail string) *errorcode.Ret {
	log.G(ctx).Warnf("resource admission unavailable sandbox=%s: %s", id, detail)
	return &errorcode.Ret{RetCode: errorcode.ErrorCode_UpdateLocalMetaDataFailed,
		RetMsg: "resource admission unavailable: sandbox metadata could not be read or validated"}
}

// checkAdmissionLocked takes exactly one store snapshot for both committed
// resources and reservation top-ups. Publication through saveCreateRow can
// happen outside this mutex: the lease covers the row's missing fraction.
func (l *local) checkAdmissionLocked(ctx context.Context, id string, next *resourceReservation, q *admissionQuota) *errorcode.Ret {
	ratio := clampRatio(q.PausedResourceReleaseRatio)
	sbs := l.cubeboxManger.List()
	byID := make(map[string]resourceDemand, len(sbs))
	var usedMem, usedCPU int64
	count := int64(len(sbs))
	for _, sb := range sbs {
		if sb == nil {
			continue
		}
		// OCI rows share this store but do not carry microVM host resources.
		// Keep their slot in the existing sandbox-count quota, but do not
		// validate or charge them against microVM CPU/memory admission.
		if !isMicroVMRow(sb) {
			byID[sb.ID] = resourceDemand{}
			if sb.SandboxID != "" {
				byID[sb.SandboxID] = resourceDemand{}
			}
			continue
		}
		state := sb.CurrentState()
		if isContainerInGoodState(state) && !validHostResources(sb.ResourceWithOverHead) {
			return admissionMetadataError(ctx, sb.ID, "missing or invalid resource metadata")
		}
		// Capture each row's status once. List returns live objects: reading
		// PAUSED for the aggregate and CREATED for its top-up would undercount.
		mem, cpu := accountedSandboxResources(sb.ResourceWithOverHead, state, ratio)
		usedMem = saturatedAdd(usedMem, mem)
		usedCPU = saturatedAdd(usedCPU, cpu)
		counted := resourceDemand{memBytes: mem, cpuMilli: cpu}
		byID[sb.ID] = counted
		if sb.SandboxID != "" {
			byID[sb.SandboxID] = counted
		}
	}
	for otherID, r := range l.reserved {
		if otherID == id {
			continue
		}
		counted, exists := byID[otherID]
		usedMem = saturatedAdd(usedMem, max(r.memBytes-counted.memBytes, 0))
		usedCPU = saturatedAdd(usedCPU, max(r.cpuMilli-counted.cpuMilli, 0))
		if !exists {
			count++
		}
	}
	counted, exists := byID[id]
	needMem, needCPU := max(next.memBytes-counted.memBytes, 0), max(next.cpuMilli-counted.cpuMilli, 0)
	newSlot := !exists
	// Carry fractional bytes into the requested MiB only after summing them.
	usedMB := bytesToMB(usedMem)
	reason := resumeQuotaRejection(resumeQuotaCheck{
		usedMemMB: usedMB, needMemMB: roundedMB(saturatedAdd(usedMem, needMem)) - usedMB,
		memQuotaMB: q.memMB, usedCPUMilli: usedCPU, needCPUMilli: needCPU, cpuQuotaMilli: q.cpuMilli,
	})
	if reason != "" {
		code, prefix := errorcode.ErrorCode_HostResourcesNotEnough, "node capacity exhausted: "
		if next.resume {
			// Keep the WebUI's existing 409 and reason format for resume.
			code, prefix = errorcode.ErrorCode_Conflict, "resume rejected by paused_resource_release_ratio policy: "
		}
		return &errorcode.Ret{RetCode: code, RetMsg: prefix + reason}
	}
	if newSlot && q.MvmLimit > 0 && count >= int64(q.MvmLimit) {
		msg := fmt.Sprintf("sandbox count %d >= quota %d", count, q.MvmLimit)
		if next.resume {
			return &errorcode.Ret{RetCode: errorcode.ErrorCode_Conflict, RetMsg: "resume rejected by sandbox count: " + msg}
		}
		return &errorcode.Ret{RetCode: errorcode.ErrorCode_HostResourcesNotEnough, RetMsg: "node capacity exhausted: " + msg}
	}
	return nil
}

func requestDemand(req *cubebox.RunCubeSandboxRequest) (resourceDemand, error) {
	var d resourceDemand
	if len(req.GetContainers()) == 0 {
		return d, fmt.Errorf("admission requires container resources")
	}
	for _, c := range req.GetContainers() {
		cpu, mem, err := parseResourceDemand(c)
		if err != nil {
			return d, err
		}
		if cpu.MilliValue() > math.MaxInt64-d.cpuMilli || mem.Value() > math.MaxInt64-d.memBytes {
			return d, fmt.Errorf("container resource total exceeds supported range")
		}
		d.cpuMilli += cpu.MilliValue()
		d.memBytes += mem.Value()
	}
	return d, nil
}

func saturatedAdd(a, b int64) int64 {
	if b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}

func roundedMB(bytes int64) int64 {
	return bytes/(1<<20) + min(bytes%(1<<20), 1)
}

// accountedSandboxResources is also used by heartbeat aggregation. Callers
// capture state once so the total and reservation top-up describe the same row.
func accountedSandboxResources(r *cubeboxstore.ResourceWithOverHead, state cubebox.ContainerState, releaseRatio float64) (memBytes, cpuMilli int64) {
	if r == nil || !isContainerInGoodState(state) {
		return 0, 0
	}
	if clampRatio(releaseRatio) > 0 && (state == cubebox.ContainerState_CONTAINER_PAUSED || state == cubebox.ContainerState_CONTAINER_PAUSING) {
		factor := 1 - clampRatio(releaseRatio)
		return scaleInt64(r.HostMemQ.Value(), factor), scaleInt64(r.HostCpuQ.MilliValue(), factor)
	}
	return r.HostMemQ.Value(), r.HostCpuQ.MilliValue()
}

// resumeQuotaCheck bundles the post-resume quota inputs so call sites name each
// value explicitly (six positional int64s are easy to transpose) and future
// dimensions (e.g. disk) can be added without reshuffling arguments.
type resumeQuotaCheck struct {
	usedMemMB, needMemMB, memQuotaMB          int64
	usedCPUMilli, needCPUMilli, cpuQuotaMilli int64
}

// resumeQuotaRejection is the pure decision behind admitAndReserve: it returns a
// non-empty human-readable reason when bringing a paused sandbox back would
// push the node past its CPU or memory quota, or "" when the resume fits. A
// non-positive quota means "unbounded" for that dimension and is skipped, which
// matches how the rest of the cubelet treats an unset host quota.
func resumeQuotaRejection(c resumeQuotaCheck) string {
	// NOTE: these two reason formats are an explicit cross-language contract:
	// the WebUI parses them by regex in web/src/lib/sandboxActionError.ts
	// (formatSandboxActionError) to render the localized capacity banner. Keep
	// the exact wording ("need %dMB + used %dMB > mem quota %dMB" and the "%dm"
	// CPU variant) in sync with that regex, or the frontend silently falls back
	// to a generic message. TestResumeQuotaRejectionMessageFormat locks the
	// format on this side.
	if c.needMemMB > 0 && c.memQuotaMB > 0 && saturatedAdd(c.usedMemMB, c.needMemMB) > c.memQuotaMB {
		return fmt.Sprintf("need %dMB + used %dMB > mem quota %dMB",
			c.needMemMB, c.usedMemMB, c.memQuotaMB)
	}
	if c.needCPUMilli > 0 && c.cpuQuotaMilli > 0 && saturatedAdd(c.usedCPUMilli, c.needCPUMilli) > c.cpuQuotaMilli {
		return fmt.Sprintf("need %dm + used %dm > cpu quota %dm",
			c.needCPUMilli, c.usedCPUMilli, c.cpuQuotaMilli)
	}
	return ""
}

func validHostResources(r *cubeboxstore.ResourceWithOverHead) bool {
	return r != nil && r.HostCpuQ.Sign() >= 0 && r.HostMemQ.Sign() >= 0 &&
		r.HostCpuQ.Cmp(maxCPUQuantity) <= 0 && r.HostMemQ.Cmp(maxMemQuantity) <= 0
}
