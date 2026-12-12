// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/store"
)

// Fixed overcommit ceilings: mcpu_limit may not exceed cpuTotal*1000*20,
// mem_limit not memTotal*3. Mirrors the ops-agent node-side guard.
const (
	maxCPUOvercommit = 20.0
	maxMemOvercommit = 3.0

	// quotaPushConcurrency bounds the fan-out pushes after a cluster
	// default change.
	quotaPushConcurrency = 10
)

// Mirrors Cubelet/pkg/cubelet/node_status.go's resolveHostQuotaCPUMilli /
// resolveHostQuotaMemMB / resolveHostMaxMvmNum fallback formulas, so an unset
// spec field can be compared against the value cubelet actually falls back to.
const (
	defaultHostQuotaCPUOvercommitFactor = 2
	defaultHostQuotaMemNumerator        = 5
	defaultHostQuotaMemDenominator      = 4
	defaultHostMemPerMVMMB              = 512
)

var ErrQuotaRevisionConflict = errors.New("quota revision conflict")

// ErrQuotaValidation marks operator-input rejections (guard bounds, malformed
// quantities) so the HTTP layer can answer 400 instead of 500.
var ErrQuotaValidation = errors.New("quota validation failed")

// formatRatioPtr renders a *float64 for logs; nil → "nil".
func formatRatioPtr(r *float64) string {
	if r == nil {
		return "nil"
	}
	return fmt.Sprintf("%v", *r)
}

// resolvePausedRatio applies the inheritance chain: explicit node value >
// cluster default > 0.
func resolvePausedRatio(nodeRatio, clusterDefault *float64) (effective float64, inherited bool) {
	if nodeRatio != nil {
		return *nodeRatio, false
	}
	if clusterDefault != nil {
		return *clusterDefault, true
	}
	return 0, true
}

// clusterQuotaDefault reads the cluster default from the sentinel spec row.
// nil means unset.
func (svc *NodeService) clusterQuotaDefault(ctx context.Context) (*float64, error) {
	sentinel, err := svc.store.GetQuotaSpec(ctx, store.ClusterQuotaSentinelID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return sentinel.PausedReleaseRatio, nil
}

// BootstrapClusterPausedRatio seeds the cluster default sentinel row ("*") once
// on a fresh cluster when ratio is set and > 0. Existing clusters (sentinel
// already present, or nodes already registered without a sentinel) are left
// untouched so upgrades never silently change an existing cluster's policy.
func (svc *NodeService) BootstrapClusterPausedRatio(ctx context.Context, ratio *float64) error {
	if ratio == nil {
		return nil
	}
	r := *ratio
	if math.IsNaN(r) || math.IsInf(r, 0) || r < 0 || r > 1 {
		return fmt.Errorf("%w: paused_release_ratio must be in [0,1], got %v", ErrQuotaValidation, r)
	}
	if r == 0 {
		return nil
	}

	if _, err := svc.store.GetQuotaSpec(ctx, store.ClusterQuotaSentinelID); err == nil {
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}

	regs, err := svc.store.ListRegistrations(ctx)
	if err != nil {
		return err
	}
	if len(regs) > 0 {
		// Existing cluster upgraded from a release that had no default ratio:
		// stamp a NULL sentinel so future restarts never re-bootstrap even if
		// all current nodes are later replaced.
		preserve := &store.NodeQuotaSpec{
			NodeID:    store.ClusterQuotaSentinelID,
			Revision:  1,
			UpdatedBy: "upgrade-preserve",
		}
		if err := svc.store.CreateQuotaSpecIfAbsent(ctx, preserve); err != nil {
			if errors.Is(err, store.ErrQuotaSpecExists) {
				return nil // another replica initialized the sentinel first
			}
			return err
		}
		svc.recordClusterQuotaAudit(ctx, "upgrade-preserve", nil, nil, &model.QuotaPropagation{})
		logging.G(ctx).Infof("nodemgmt: skipping default paused_release_ratio bootstrap on existing cluster (registered_nodes=%d); preserving unset default (0)", len(regs))
		return nil
	}

	val := r
	sentinel := &store.NodeQuotaSpec{
		NodeID:             store.ClusterQuotaSentinelID,
		PausedReleaseRatio: &val,
		Revision:           1,
		UpdatedBy:          "bootstrap",
	}
	if err := svc.store.CreateQuotaSpecIfAbsent(ctx, sentinel); err != nil {
		if errors.Is(err, store.ErrQuotaSpecExists) {
			return nil // another replica bootstrapped first
		}
		return err
	}
	svc.recordClusterQuotaAudit(ctx, "bootstrap", nil, &val, &model.QuotaPropagation{})
	logging.G(ctx).Infof("nodemgmt: bootstrapped cluster default paused_release_ratio=%g", val)
	return nil
}

// ensureClusterRow registers a cluster-managed spec row for a node when a
// cluster default exists and the node has no row yet; pull reconcile then
// covers the node's ratio. Called on registration and cluster default writes.
// Returns the node's inheriting spec row and cluster default when the node
// follows the cluster default (newly created or pre-existing with NULL ratio).
func (svc *NodeService) ensureClusterRow(ctx context.Context, nodeID string) (*store.NodeQuotaSpec, *float64) {
	defaultRatio, err := svc.clusterQuotaDefault(ctx)
	if err != nil || defaultRatio == nil {
		return nil, nil
	}
	row := &store.NodeQuotaSpec{NodeID: nodeID, Revision: 1, UpdatedBy: "cluster"}
	if err := svc.store.CreateQuotaSpecIfAbsent(ctx, row); err != nil {
		if errors.Is(err, store.ErrQuotaSpecExists) {
			existing, getErr := svc.store.GetQuotaSpec(ctx, nodeID)
			if getErr != nil || existing == nil || existing.PausedReleaseRatio != nil {
				return nil, nil
			}
			return existing, defaultRatio
		}
		logging.G(ctx).Warnf("nodemgmt: ensure cluster row failed: node=%s: %v", nodeID, err)
		return nil, nil
	}
	return row, defaultRatio
}

// GetClusterQuotaDefaults returns the cluster-wide paused-release-ratio
// default; nil when unset.
func (svc *NodeService) GetClusterQuotaDefaults(ctx context.Context) (*model.ClusterQuotaDefaults, error) {
	ratio, err := svc.clusterQuotaDefault(ctx)
	if err != nil {
		return nil, err
	}
	return &model.ClusterQuotaDefaults{PausedReleaseRatio: ratio}, nil
}

// SetClusterQuotaDefaults stores the cluster default and fans it out to followers.
func (svc *NodeService) SetClusterQuotaDefaults(ctx context.Context, ratio *float64, operator string) (*model.ClusterQuotaDefaults, *model.QuotaPropagation, error) {
	if ratio != nil && (*ratio < 0 || *ratio > 1) {
		return nil, nil, fmt.Errorf("%w: paused_release_ratio must be in [0,1], got %v", ErrQuotaValidation, *ratio)
	}

	// Sentinel row: the cluster default plus a monotonic write counter.
	old, err := svc.store.GetQuotaSpec(ctx, store.ClusterQuotaSentinelID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err
	}
	sentinel := &store.NodeQuotaSpec{
		NodeID:             store.ClusterQuotaSentinelID,
		PausedReleaseRatio: ratio,
		Revision:           1,
		UpdatedBy:          operator,
	}
	if err := svc.store.UpsertQuotaSpec(ctx, sentinel); err != nil {
		return nil, nil, err
	}
	logging.G(ctx).Infof("nodemgmt: cluster quota default saved: ratio=%s operator=%s", formatRatioPtr(ratio), operator)

	// Cover registered nodes without a spec row so every follower converges.
	regs, err := svc.store.ListRegistrations(ctx)
	if err != nil {
		return nil, nil, err
	}
	rows, err := svc.store.ListQuotaSpecs(ctx)
	if err != nil {
		return nil, nil, err
	}
	existing := make(map[string]struct{}, len(rows))
	for i := range rows {
		existing[rows[i].NodeID] = struct{}{}
	}
	for i := range regs {
		if _, ok := existing[regs[i].NodeID]; !ok {
			svc.ensureClusterRow(ctx, regs[i].NodeID)
		}
	}

	// Signal + fan out. Followers: cluster-managed rows plus node-managed
	// rows whose ratio is NULL. Explicit ratios are left untouched.
	bumped, err := svc.store.BumpClusterQuotaFollowers(ctx)
	if err != nil {
		return nil, nil, err
	}
	prop := &model.QuotaPropagation{Bumped: bumped}
	if bumped == 0 {
		svc.recordClusterQuotaAudit(ctx, operator, old, ratio, prop)
		return &model.ClusterQuotaDefaults{PausedReleaseRatio: ratio}, prop, nil
	}

	followers, err := svc.store.ListClusterQuotaFollowers(ctx)
	if err != nil {
		return nil, nil, err
	}

	// Bound the fan-out to 30s — under cubeopscli's default 35s --timeout so
	// the client gets a partial result; timed-out followers converge via pull.
	pushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()

	sem := make(chan struct{}, quotaPushConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i := range followers {
		row := followers[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			// The DB read and the HTTP push run outside the lock: mu only
			// guards the prop counters below, so quotaPushConcurrency
			// goroutines actually fan out in parallel instead of serialising
			// on a lock held across the network call.
			failed := false
			if reg, err := svc.store.GetRegistration(pushCtx, row.NodeID); err != nil {
				failed = true
			} else if reason := svc.pushQuotaRow(pushCtx, reg, &row, ratio); reason != "" {
				failed = true
				logging.G(pushCtx).Warnf("nodemgmt: cluster default push failed: node=%s: %s", row.NodeID, reason)
			}

			mu.Lock()
			defer mu.Unlock()
			if failed {
				prop.Failed++
				return
			}
			prop.Pushed++
		}()
	}
	wg.Wait()
	// Audit on a fresh, short-lived context so a slow fan-out (which can
	// exhaust the 60s push budget) cannot also lose the history entry.
	auditCtx, auditCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer auditCancel()
	svc.recordClusterQuotaAudit(auditCtx, operator, old, ratio, prop)
	return &model.ClusterQuotaDefaults{PausedReleaseRatio: ratio}, prop, nil
}

// recordClusterQuotaAudit persists the cluster default change with its
// propagation outcome onto the sentinel row, retrievable through the shared
// history endpoint (node quota history <sentinel-id>).
func (svc *NodeService) recordClusterQuotaAudit(ctx context.Context, operator string, old *store.NodeQuotaSpec, ratio *float64, prop *model.QuotaPropagation) {
	var oldRatio *float64
	if old != nil {
		oldRatio = old.PausedReleaseRatio
	}
	detail := struct {
		Old        *float64 `json:"old"`
		New        *float64 `json:"new"`
		Bumped     int64    `json:"bumped"`
		Pushed     int      `json:"pushed"`
		PushFailed int      `json:"push_failed"`
	}{Old: oldRatio, New: ratio, Bumped: prop.Bumped, Pushed: prop.Pushed, PushFailed: prop.Failed}
	if err := svc.recordOperation(ctx, store.ClusterQuotaSentinelID, model.OpSetClusterQuota, operator, model.MustJSON(&detail)); err != nil {
		logging.G(ctx).Warnf("nodemgmt: record set-cluster-quota operation failed: %v", err)
	}
}

// OpsAgentPusher forwards a quota spec to the node-local ops-agent. Nil pusher
// means ops-agent integration is disabled; a quota write then still persists
// the spec and reports the push as skipped.
type OpsAgentPusher interface {
	// PushQuota posts the spec to the agent on hostIP and returns the
	// agent-applied flag or an error (unreachable / rejected).
	PushQuota(ctx context.Context, hostIP string, req model.OpsAgentPushRequest) (bool, error)
	// PushGlobalEgress posts the cluster global egress policy spec to the agent on hostIP.
	PushGlobalEgress(ctx context.Context, hostIP string, req model.OpsAgentGlobalEgressPushRequest) (bool, error)
}

// SetOpsAgentPusher wires the ops-agent push client (server assembly step).
func (svc *NodeService) SetOpsAgentPusher(p OpsAgentPusher) {
	svc.opsAgentPusher = p
}

// GetNodeQuotaView returns the desired spec, the heartbeat-reported actual,
// and the drift between them.
func (svc *NodeService) GetNodeQuotaView(ctx context.Context, nodeID string) (*model.QuotaView, error) {
	snap, err := svc.getNodeFromRedisOrDB(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	view := &model.QuotaView{
		NodeID: nodeID,
		Actual: model.QuotaActual{
			MilliCPU:            snap.QuotaCPU,
			MemMB:               snap.QuotaMemMB,
			MaxMvmNum:           snap.MaxMvmNum,
			CreateConcurrentNum: snap.CreateConcurrentNum,
			PausedReleaseRatio:  snap.PausedReleaseRatio,
		},
		Drift: model.DriftNoSpec,
	}
	spec, err := svc.store.GetQuotaSpec(ctx, nodeID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			view.Message = "no quota spec; node runs on cubelet defaults"
			return view, nil
		}
		return nil, err
	}
	clusterDefault, err := svc.clusterQuotaDefault(ctx)
	if err != nil {
		return nil, err
	}
	view.Spec = specModelToAPI(spec)
	view.NodeManaged = spec.NodeManaged
	view.EffectivePausedRatio, view.PausedRatioInherited = resolvePausedRatio(spec.PausedReleaseRatio, clusterDefault)
	if !spec.NodeManaged {
		// Only the ratio is managed; overcommit fields are node-local values.
		view.Drift = model.DriftRatioOnly
		view.Message = "ratio only; overcommit fields are node-local"
	} else {
		var physical model.PhysicalTotals
		if snap.HostFacts != nil {
			physical = model.PhysicalTotals{
				CpuTotal:            snap.HostFacts.CPUCount,
				MemMBTotal:          snap.HostFacts.MemTotalMB,
				CpuOvercommitFactor: snap.HostFacts.CpuOvercommitFactor,
				MemOvercommitFactor: snap.HostFacts.MemOvercommitFactor,
			}
		}
		view.Drift, view.Message = quotaDrift(view.Spec, view.Actual, physical)
	}
	if a := view.Actual.PausedReleaseRatio; a != nil && *a != view.EffectivePausedRatio {
		view.Drift = model.DriftDetected
		if view.Message != "" {
			view.Message += "; "
		}
		view.Message += fmt.Sprintf("pausedRatio: spec=%v actual=%v", view.EffectivePausedRatio, *a)
	}
	return view, nil
}

// setNodeQuota validates/persists a desired spec, records audit, then pushes to
// ops-agent. nodeManaged=true writes overcommit fields; false keeps a cluster-managed
// row ratio-only to avoid clobbering hand-maintained values. Push failures are retried by pull reconcile.
func (svc *NodeService) setNodeQuota(ctx context.Context, nodeID string, spec *model.QuotaSpec, nodeManaged bool, operator string) (*model.QuotaView, *model.PushResult, error) {
	if spec == nil {
		return nil, nil, fmt.Errorf("spec is required")
	}
	reg, err := svc.store.GetRegistration(ctx, nodeID)
	if err != nil {
		return nil, nil, err
	}
	physical, err := physicalFromRegistration(reg)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrQuotaValidation, err)
	}

	old, err := svc.store.GetQuotaSpec(ctx, nodeID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err
	}

	if err := validateQuotaSpec(spec, physical); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrQuotaValidation, err)
	}

	row := specAPIToModel(nodeID, spec, old, operator, nodeManaged)
	if old != nil {
		expected := old.Revision
		if spec.ExpectedRevision != nil {
			if *spec.ExpectedRevision == 0 {
				return nil, nil, fmt.Errorf("%w: expected none, stored a row", ErrQuotaRevisionConflict)
			}
			expected = *spec.ExpectedRevision
		}
		applied, err := svc.store.UpdateQuotaSpecIfRevision(ctx, row, expected)
		if err != nil {
			return nil, nil, err
		}
		if !applied {
			return nil, nil, fmt.Errorf("%w: expected %d, stored %d", ErrQuotaRevisionConflict, expected, old.Revision)
		}
	} else {
		if spec.ExpectedRevision != nil && *spec.ExpectedRevision != 0 {
			return nil, nil, fmt.Errorf("%w: expected %d, stored none", ErrQuotaRevisionConflict, *spec.ExpectedRevision)
		}
		if err := svc.store.CreateQuotaSpecIfAbsent(ctx, row); err != nil {
			// A concurrent writer created the row first: surface the same
			// conflict the CAS update path reports, rather than overwriting.
			if errors.Is(err, store.ErrQuotaSpecExists) {
				return nil, nil, fmt.Errorf("%w: expected none, stored a row", ErrQuotaRevisionConflict)
			}
			return nil, nil, err
		}
	}

	if err := svc.recordOperation(ctx, nodeID, model.OpSetQuota, operator, quotaAuditDetail(old, row)); err != nil {
		logging.G(ctx).Warnf("nodemgmt: record set-quota operation failed: node=%s: %v", nodeID, err)
	}
	logging.G(ctx).Infof("nodemgmt: quota spec saved: node=%s revision=%d operator=%s", nodeID, row.Revision, operator)

	push := &model.PushResult{}
	clusterDefault, err := svc.clusterQuotaDefault(ctx)
	if err != nil {
		return nil, nil, err
	}
	if reason := svc.pushQuotaRow(ctx, reg, row, clusterDefault); reason != "" {
		push.SkipReason = reason
	} else {
		push.Applied = true
	}

	view, err := svc.GetNodeQuotaView(ctx, nodeID)
	if err != nil {
		return nil, push, err
	}
	return view, push, nil
}

// ApplyQuotaPatch applies a partial node-quota update: nil fields leave the
// spec untouched, non-nil overwrite (0/"" resets to defaults), ClearPausedRatio drops the ratio override; then persists.
func (svc *NodeService) ApplyQuotaPatch(ctx context.Context, nodeID string, patch *model.QuotaSpecPatch, operator string) (*model.QuotaView, *model.PushResult, error) {
	if patch == nil {
		return nil, nil, fmt.Errorf("patch is required")
	}
	if patch.ClearPausedRatio && patch.PausedReleaseRatio != nil {
		return nil, nil, fmt.Errorf("%w: clear_paused_ratio and paused_resource_release_ratio are mutually exclusive", ErrQuotaValidation)
	}

	old, err := svc.store.GetQuotaSpec(ctx, nodeID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err
	}

	spec := &model.QuotaSpec{ExpectedRevision: patch.ExpectedRevision}
	if old != nil {
		api := specModelToAPI(old)
		spec.MCpuLimit, spec.MemLimit = api.MCpuLimit, api.MemLimit
		spec.MvmLimit, spec.CreationConcurrentNum = api.MvmLimit, api.CreationConcurrentNum
		spec.PausedReleaseRatio = api.PausedReleaseRatio
	}
	if patch.MCpuLimit != nil {
		spec.MCpuLimit = *patch.MCpuLimit
	}
	if patch.MemLimit != nil {
		spec.MemLimit = *patch.MemLimit
	}
	if patch.MvmLimit != nil {
		spec.MvmLimit = *patch.MvmLimit
	}
	if patch.CreationConcurrentNum != nil {
		spec.CreationConcurrentNum = *patch.CreationConcurrentNum
	}
	if patch.ClearPausedRatio {
		spec.PausedReleaseRatio = nil
	} else if patch.PausedReleaseRatio != nil {
		spec.PausedReleaseRatio = patch.PausedReleaseRatio
	}

	// The node is fully managed only when an overcommit field is written; a
	// ratio-only patch keeps it ratio-only to avoid clobbering hand-maintained dynamicconf values.
	nodeManaged := patch.MCpuLimit != nil || patch.MemLimit != nil ||
		patch.MvmLimit != nil || patch.CreationConcurrentNum != nil ||
		(old != nil && old.NodeManaged)

	// Adopting an unmanaged node requires setting all four overcommit fields;
	// a partial write would push the omitted fields as zeros to the node.
	if (old == nil || !old.NodeManaged) && nodeManaged &&
		(patch.MCpuLimit == nil || patch.MemLimit == nil ||
			patch.MvmLimit == nil || patch.CreationConcurrentNum == nil) {
		return nil, nil, fmt.Errorf("%w: adopting a node requires explicitly setting all four overcommit fields (0 resets to default)", ErrQuotaValidation)
	}

	return svc.setNodeQuota(ctx, nodeID, spec, nodeManaged, operator)
}

// pushQuotaRow forwards a row to the node-local agent: node-managed rows
// carry the full spec, cluster-managed rows the ratio only. Returns "" on
// success, else a skip reason.
func (svc *NodeService) pushQuotaRow(ctx context.Context, reg *store.NodeRegistration, row *store.NodeQuotaSpec, clusterDefault *float64) string {
	if svc.opsAgentPusher == nil {
		return "ops-agent integration disabled"
	}
	if err := validatePushHostIP(reg.HostIP); err != nil {
		return err.Error()
	}
	effectiveRatio, _ := resolvePausedRatio(row.PausedReleaseRatio, clusterDefault)
	spec := specModelToAPI(row)
	spec.PausedReleaseRatio = &effectiveRatio
	// Physical stays zero: the agent measures its own host capacity.
	req := model.OpsAgentPushRequest{
		RequestID: fmt.Sprintf("quota-%s-%d", row.NodeID, row.Revision),
		Revision:  row.Revision,
		Spec:      spec,
	}
	// OnlyPausedRatio is the sole "ratio-only" signal; the agent keys off it
	// alone, so the resource fields can keep their real values.
	if !row.NodeManaged {
		req.OnlyPausedRatio = true
	}
	applied, err := svc.opsAgentPusher.PushQuota(ctx, reg.HostIP, req)
	switch {
	case err != nil:
		return fmt.Sprintf("push failed: %v", err)
	case !applied:
		// Defensive: the current client reports rejection as an error; keep for
		// implementations that may signal a non-applied result without one.
		return "agent rejected the spec (validation)"
	}
	return ""
}

// GetOpsAgentSpec serves the pull reconcile endpoint: the desired spec plus
// the node's physical totals for agent-side re-validation. Managed=false
// means no spec row exists and the agent must leave the file untouched.
func (svc *NodeService) GetOpsAgentSpec(ctx context.Context, nodeID string) (*model.OpsAgentSpecResponse, error) {
	if _, err := svc.store.GetRegistration(ctx, nodeID); err != nil {
		return nil, err
	}
	// Physical stays zero: the agent measures its own host capacity.
	resp := &model.OpsAgentSpecResponse{
		NodeID: nodeID,
	}
	spec, err := svc.store.GetQuotaSpec(ctx, nodeID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return resp, nil
		}
		return nil, err
	}
	clusterDefault, err := svc.clusterQuotaDefault(ctx)
	if err != nil {
		return nil, err
	}
	resp.Managed = true
	resp.Revision = spec.Revision
	resp.Spec = specModelToAPI(spec)
	effectiveRatio, _ := resolvePausedRatio(spec.PausedReleaseRatio, clusterDefault)
	resp.Spec.PausedReleaseRatio = &effectiveRatio
	// OnlyPausedRatio is the sole "ratio-only" signal; the agent keys off it
	// alone, so the resource fields keep their real values.
	if !spec.NodeManaged {
		resp.OnlyPausedRatio = true
	}
	return resp, nil
}

// defaultMCpuLimit mirrors cubelet's hostCPUCount*1000*overcommitFactor
// fallback. ok=false means physical cpu count is not known yet.
// Prefer the Cubelet-reported factor from HostFacts when present so a
// non-default cpu_overcommit_factor does not look like permanent drift.
func defaultMCpuLimit(physical model.PhysicalTotals) (mcpu int64, ok bool) {
	if physical.CpuTotal <= 0 {
		return 0, false
	}
	factor := float64(defaultHostQuotaCPUOvercommitFactor)
	if physical.CpuOvercommitFactor > 0 {
		factor = physical.CpuOvercommitFactor
	}
	return int64(math.Round(float64(physical.CpuTotal) * 1000 * factor)), true
}

// defaultMemLimitMB mirrors cubelet's ceil(memTotalMB*factor) fallback. ok=false
// means physical memory total is not known yet.
// Prefer the Cubelet-reported factor from HostFacts when present so a
// non-default mem_overcommit_factor does not look like permanent drift.
func defaultMemLimitMB(physical model.PhysicalTotals) (memMB int64, ok bool) {
	if physical.MemMBTotal <= 0 {
		return 0, false
	}
	factor := float64(defaultHostQuotaMemNumerator) / float64(defaultHostQuotaMemDenominator)
	if physical.MemOvercommitFactor > 0 {
		factor = physical.MemOvercommitFactor
	}
	// Match Cubelet scaleCeilMB: subtract a tiny eps so float overshoot
	// (e.g. 102400*1.1) does not bump ceil by an extra MiB.
	const eps = 1e-9
	return int64(math.Ceil(float64(physical.MemMBTotal)*factor - eps)), true
}

// defaultMvmLimit mirrors cubelet's resolveHostMaxMvmNum: floor(effectiveMemMB/512),
// bumped up to 1. effectiveMemMB is the explicit mem_limit if set, else its default.
func defaultMvmLimit(effectiveMemMB int64) (mvm int64, ok bool) {
	if effectiveMemMB <= 0 {
		return 0, false
	}
	if n := effectiveMemMB / defaultHostMemPerMVMMB; n > 0 {
		return n, true
	}
	return 1, true
}

// quotaDrift compares the desired spec against the heartbeat actual; a zero/empty spec field means "cubelet default" (checked against physical, not skipped), and unknown physical is reported unverified, never "none".
// The paused ratio is checked by the caller.
func quotaDrift(spec *model.QuotaSpec, actual model.QuotaActual, physical model.PhysicalTotals) (model.DriftState, string) {
	var diffs []string

	wantCPU, cpuKnown := spec.MCpuLimit, true
	if spec.MCpuLimit <= 0 {
		wantCPU, cpuKnown = defaultMCpuLimit(physical)
	}
	switch {
	case !cpuKnown:
		diffs = append(diffs, "mcpu: unverified (physical cpu count unknown)")
	case actual.MilliCPU != wantCPU:
		diffs = append(diffs, fmt.Sprintf("mcpu: want=%d actual=%d", wantCPU, actual.MilliCPU))
	}

	wantMemMB, memKnown := int64(0), true
	if spec.MemLimit != "" {
		var err error
		if wantMemMB, err = parseMemLimitMBFloor(spec.MemLimit); err != nil {
			memKnown = false
		}
	} else {
		wantMemMB, memKnown = defaultMemLimitMB(physical)
	}
	switch {
	case !memKnown:
		diffs = append(diffs, "mem: unverified (invalid spec or physical mem unknown)")
	case actual.MemMB != wantMemMB:
		diffs = append(diffs, fmt.Sprintf("mem: want=%dMi actual=%dMi", wantMemMB, actual.MemMB))
	}

	wantMvm, mvmKnown := spec.MvmLimit, true
	if spec.MvmLimit <= 0 {
		if memKnown {
			wantMvm, mvmKnown = defaultMvmLimit(wantMemMB)
		} else {
			mvmKnown = false
		}
	}
	switch {
	case !mvmKnown:
		diffs = append(diffs, "mvm: unverified (effective mem unknown)")
	case actual.MaxMvmNum != wantMvm:
		diffs = append(diffs, fmt.Sprintf("mvm: want=%d actual=%d", wantMvm, actual.MaxMvmNum))
	}

	// CreationConcurrentNum's cubelet default is always 0 (no physical
	// dependency), so the spec value is directly comparable.
	if actual.CreateConcurrentNum != spec.CreationConcurrentNum {
		diffs = append(diffs, fmt.Sprintf("createConcurrent: spec=%d actual=%d", spec.CreationConcurrentNum, actual.CreateConcurrentNum))
	}

	if len(diffs) == 0 {
		return model.DriftNone, ""
	}
	return model.DriftDetected, strings.Join(diffs, "; ")
}

// physicalFromRegistration returns the overcommit-guard machine totals, failing
// closed if either total is missing rather than deriving from quota capacity.
func physicalFromRegistration(reg *store.NodeRegistration) (model.PhysicalTotals, error) {
	if reg.CPUCount > 0 && reg.MemTotalMB > 0 {
		physical := model.PhysicalTotals{CpuTotal: reg.CPUCount, MemMBTotal: reg.MemTotalMB}
		if f := unmarshalHostFacts(reg.HostFactsJSON); f != nil {
			physical.CpuOvercommitFactor = f.CpuOvercommitFactor
			physical.MemOvercommitFactor = f.MemOvercommitFactor
		}
		return physical, nil
	}
	return model.PhysicalTotals{}, fmt.Errorf("physical capacity not fully reported by cubelet (upgrade cubelet to enable quota)")
}

// validatePushHostIP guards the push target against SSRF: it must be an IPv4
// unicast literal (loopback, unspecified, link-local and multicast rejected).
func validatePushHostIP(host string) error {
	ip := net.ParseIP(host)
	if ip == nil || ip.To4() == nil {
		return fmt.Errorf("invalid push host %q: not an IPv4 literal", host)
	}
	if ip.IsUnspecified() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() {
		return fmt.Errorf("disallowed push host %q", host)
	}
	return nil
}

func validateQuotaSpec(spec *model.QuotaSpec, physical model.PhysicalTotals) error {
	if spec.MCpuLimit < 0 || spec.MvmLimit < 0 || spec.CreationConcurrentNum < 0 {
		return fmt.Errorf("negative quota values are not allowed")
	}
	if r := spec.PausedReleaseRatio; r != nil && (*r < 0 || *r > 1) {
		return fmt.Errorf("paused_resource_release_ratio must be in [0,1], got %v", *r)
	}
	var memMB int64
	if spec.MemLimit != "" {
		var err error
		if memMB, err = parseMemLimitMB(spec.MemLimit); err != nil {
			return err
		}
	}
	if physical.CpuTotal > 0 && spec.MCpuLimit > 0 {
		if limit := int64(float64(physical.CpuTotal) * 1000 * maxCPUOvercommit); spec.MCpuLimit > limit {
			return fmt.Errorf("mcpu_limit %d exceeds guard %d (cpu=%d x %v)", spec.MCpuLimit, limit, physical.CpuTotal, maxCPUOvercommit)
		}
	}
	if physical.MemMBTotal > 0 && memMB > 0 {
		if limit := int64(float64(physical.MemMBTotal) * maxMemOvercommit); memMB > limit {
			return fmt.Errorf("mem_limit %dMB exceeds guard %dMB (mem=%dMB x %v)", memMB, limit, physical.MemMBTotal, maxMemOvercommit)
		}
	}
	return nil
}

// memLimitRe accepts only binary suffixes (Ki/Mi/Gi/Ti); anything else
// silently parses as bytes in cubelet and desyncs spec from actual.
var memLimitRe = regexp.MustCompile(`^([0-9]+(\.[0-9]+)?)(Ti|Gi|Mi|Ki)$`)

// memLimitBytes converts a binary-suffix quantity to bytes.
func memLimitBytes(v string) (float64, error) {
	m := memLimitRe.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return 0, fmt.Errorf("invalid mem_limit %q: want a binary-suffix quantity, e.g. 256Gi / 262144Mi", v)
	}
	num, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, fmt.Errorf("invalid mem_limit %q: %w", v, err)
	}
	switch m[3] {
	case "Ki":
		num *= 1024
	case "Mi":
		num *= 1024 * 1024
	case "Gi":
		num *= 1024 * 1024 * 1024
	case "Ti":
		num *= 1024 * 1024 * 1024 * 1024
	}
	return num, nil
}

// parseMemLimitMB rounds up to whole MiB so the guard never under-counts.
func parseMemLimitMB(v string) (int64, error) {
	num, err := memLimitBytes(v)
	if err != nil {
		return 0, err
	}
	return int64(num/(1024*1024) + 0.9999), nil
}

// parseMemLimitMBFloor truncates to whole MiB, mirroring cubelet's heartbeat
// reporting (bytes / 1MiB); the drift check must compare against this value.
func parseMemLimitMBFloor(v string) (int64, error) {
	num, err := memLimitBytes(v)
	if err != nil {
		return 0, err
	}
	return int64(num / (1024 * 1024)), nil
}

func specModelToAPI(row *store.NodeQuotaSpec) *model.QuotaSpec {
	return &model.QuotaSpec{
		MCpuLimit:             row.MCpuLimit,
		MemLimit:              row.MemLimit,
		MvmLimit:              row.MvmLimit,
		CreationConcurrentNum: row.CreationConcurrentNum,
		PausedReleaseRatio:    row.PausedReleaseRatio,
		NodeManaged:           row.NodeManaged,
		Revision:              row.Revision,
		UpdatedBy:             row.UpdatedBy,
		UpdatedAt:             row.UpdatedAt,
	}
}

func specAPIToModel(nodeID string, spec *model.QuotaSpec, old *store.NodeQuotaSpec, operator string, nodeManaged bool) *store.NodeQuotaSpec {
	row := &store.NodeQuotaSpec{
		NodeID:                nodeID,
		MCpuLimit:             spec.MCpuLimit,
		MemLimit:              spec.MemLimit,
		MvmLimit:              spec.MvmLimit,
		CreationConcurrentNum: spec.CreationConcurrentNum,
		PausedReleaseRatio:    spec.PausedReleaseRatio,
		Revision:              1,
		UpdatedBy:             operator,
		// NodeManaged is caller-decided: full writes manage all fields; ratio-only writes stay cluster-managed.
		NodeManaged: nodeManaged,
	}
	// The audit detail records this; the store sets its own time.Now()
	// when persisting, so stamp the in-memory row here.
	row.UpdatedAt = time.Now()
	if old != nil {
		row.Revision = old.Revision + 1
	}
	return row
}

func quotaAuditDetail(old *store.NodeQuotaSpec, new *store.NodeQuotaSpec) string {
	type snap struct {
		MCpuLimit             int64    `json:"mcpu_limit"`
		MemLimit              string   `json:"mem_limit"`
		MvmLimit              int64    `json:"mvm_limit"`
		CreationConcurrentNum int64    `json:"creation_concurrent_num"`
		PausedReleaseRatio    *float64 `json:"paused_release_ratio"`
		NodeManaged           bool     `json:"node_managed"`
		Revision              int64    `json:"revision"`
		UpdatedBy             string   `json:"updated_by"`
		UpdatedAt             string   `json:"updated_at,omitempty"`
	}
	detail := struct {
		Old *snap `json:"old,omitempty"`
		New snap  `json:"new"`
	}{New: snap{
		MCpuLimit: new.MCpuLimit, MemLimit: new.MemLimit, MvmLimit: new.MvmLimit,
		CreationConcurrentNum: new.CreationConcurrentNum, PausedReleaseRatio: new.PausedReleaseRatio,
		NodeManaged: new.NodeManaged, Revision: new.Revision, UpdatedBy: new.UpdatedBy,
		UpdatedAt: new.UpdatedAt.Format(time.RFC3339),
	}}
	if old != nil {
		detail.Old = &snap{
			MCpuLimit: old.MCpuLimit, MemLimit: old.MemLimit, MvmLimit: old.MvmLimit,
			CreationConcurrentNum: old.CreationConcurrentNum, PausedReleaseRatio: old.PausedReleaseRatio,
			NodeManaged: old.NodeManaged, Revision: old.Revision, UpdatedBy: old.UpdatedBy,
			UpdatedAt: old.UpdatedAt.Format(time.RFC3339),
		}
	}
	return model.MustJSON(&detail)
}
