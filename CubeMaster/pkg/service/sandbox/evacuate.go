// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/snapshotsource"
)

// DispositionLabel and the disposition value are re-exported for callers in
// this package.
const DispositionLabel = constants.NodeDispositionLabel

const (
	DispositionDown = constants.NodeDispositionDown
)

// NodeLost reports whether a node's disposition means its sandboxes must be
// treated as unreachable. An absent label is a healthy node.
func NodeLost(n *node.Node) bool { return n.IsMarkedDown() }

// EvacuateOptions selects what one evacuation run does.
type EvacuateOptions struct {
	// SourceNodeID is the node whose sandboxes are being rebuilt elsewhere.
	SourceNodeID string
	// SandboxIDs limits the run; empty means every eligible sandbox.
	SandboxIDs []string
	// TargetNodeIDs pins each sandbox to one of these nodes (round-robin).
	// Empty means CubeMaster's scheduler chooses a healthy node other than the
	// source.
	TargetNodeIDs []string
	// DryRun builds the plan and returns it without creating anything.
	DryRun bool
}

// Evacuation item states.
const (
	EvacuateSucceeded = "succeeded"
	EvacuateSkipped   = "skipped"
	EvacuateFailed    = "failed"
	// EvacuatePlanned is a dry-run classification; nothing was created.
	EvacuatePlanned = "planned"
)

// EvacuateItem is the per-sandbox outcome.
type EvacuateItem struct {
	SandboxID     string `json:"sandbox_id"`
	State         string `json:"state"`
	Group         string `json:"group,omitempty"`
	Reason        string `json:"reason,omitempty"`
	TargetNodeID  string `json:"target_node_id,omitempty"`
	TargetNodeIP  string `json:"target_node_ip,omitempty"`
	OwnerEpoch    int64  `json:"owner_epoch,omitempty"`
	RestoreSource string `json:"restore_source,omitempty"`
	// SnapshotID is the snapshot the sandbox was restored from. Empty when it
	// came from the template.
	SnapshotID string `json:"snapshot_id,omitempty"`
}

// EvacuateResult is one run's outcome.
type EvacuateResult struct {
	SourceNodeID string         `json:"source_node_id"`
	DryRun       bool           `json:"dry_run"`
	Items        []EvacuateItem `json:"items"`
	Succeeded    int            `json:"succeeded"`
	Failed       int            `json:"failed"`
	Skipped      int            `json:"skipped"`
}

const evacuateConcurrency = 4

var evacuateCreateFn = CreateSandbox

// EvacuateNode rebuilds restartPolicy sandboxes from one node on healthy
// peers. It is synchronous and idempotent: a sandbox already recorded on a
// different node is skipped, and a re-run after a crash simply continues.
// With no explicit targets the scheduler places each rebuild; explicit targets
// are pinned round-robin so a large run does not pile onto one node.
func EvacuateNode(ctx context.Context, opts EvacuateOptions) (*EvacuateResult, error) {
	sourceID := strings.TrimSpace(opts.SourceNodeID)
	if sourceID == "" {
		return nil, fmt.Errorf("evacuate: source node id is required")
	}
	specs, err := sandboxspec.ListByHost(ctx, sourceID)
	if err != nil {
		return nil, fmt.Errorf("evacuate: list sandboxes on %s: %w", sourceID, err)
	}
	wanted := map[string]struct{}{}
	for _, id := range opts.SandboxIDs {
		if id = strings.TrimSpace(id); id != "" {
			wanted[id] = struct{}{}
		}
	}

	targets, err := evacuationTargets(sourceID, opts.TargetNodeIDs)
	if err != nil {
		return nil, err
	}
	// Automatic placement goes through the scheduler; it may only choose a
	// different node while the source stays cordoned. Refusing a schedulable
	// source keeps a stray uncordon from recreating sandboxes on it.
	if !opts.DryRun {
		if src, ok := localcache.GetNode(sourceID); ok && src != nil && src.SchedulingAllowed() {
			return nil, fmt.Errorf("evacuate: source node %s is still schedulable; mark it down before evacuating", sourceID)
		}
	}
	pinTargets := len(opts.TargetNodeIDs) > 0

	result := &EvacuateResult{SourceNodeID: sourceID, DryRun: opts.DryRun}
	toProcess := make([]sandboxspec.SpecRow, 0, len(specs))
	for _, spec := range specs {
		if len(wanted) > 0 {
			if _, ok := wanted[spec.SandboxID]; !ok {
				continue
			}
			delete(wanted, spec.SandboxID)
		}
		toProcess = append(toProcess, spec)
	}

	prefetched := prefetchDispositionData(ctx, toProcess)
	items := make([]EvacuateItem, len(toProcess))
	if opts.DryRun || len(toProcess) <= 1 {
		for i, spec := range toProcess {
			items[i] = evacuateOne(ctx, spec, sourceID, targets, pinTargets, i, opts.DryRun, prefetched)
		}
	} else {
		concurrency := evacuateConcurrency
		if concurrency > len(toProcess) {
			concurrency = len(toProcess)
		}
		sem := make(chan struct{}, concurrency)
		var wg sync.WaitGroup
		for i, spec := range toProcess {
			wg.Add(1)
			sem <- struct{}{}
			go func(idx int, row sandboxspec.SpecRow) {
				defer wg.Done()
				defer func() { <-sem }()
				items[idx] = evacuateOne(ctx, row, sourceID, targets, pinTargets, idx, false, prefetched)
			}(i, spec)
		}
		wg.Wait()
	}

	for _, item := range items {
		switch item.State {
		case EvacuateSucceeded:
			result.Succeeded++
		case EvacuateFailed:
			result.Failed++
		default:
			result.Skipped++
		}
		result.Items = append(result.Items, item)
	}
	// Explicitly requested ids that are not on the node are reported rather
	// than silently dropped.
	missing := make([]string, 0, len(wanted))
	for id := range wanted {
		missing = append(missing, id)
	}
	sort.Strings(missing)
	for _, id := range missing {
		result.Skipped++
		result.Items = append(result.Items, EvacuateItem{
			SandboxID: id, State: EvacuateSkipped, Reason: "not_on_node",
		})
	}
	return result, nil
}

// healthyNodeList is a seam for tests; production asks the local cache for
// nodes that may receive new sandboxes (cordon filtering included).
var healthyNodeList = func() node.NodeList {
	return localcache.GetSchedulableNodesByInstanceType(-1, "")
}

// evacuationTargets returns the candidate nodes in preference order.
func evacuationTargets(sourceID string, pinned []string) ([]*node.Node, error) {
	if len(pinned) > 0 {
		out := make([]*node.Node, 0, len(pinned))
		for _, id := range pinned {
			id = strings.TrimSpace(id)
			if id == "" || id == sourceID {
				continue
			}
			n, ok := localcache.GetNode(id)
			if !ok || n == nil {
				return nil, fmt.Errorf("evacuate: target node %s is not registered", id)
			}
			if NodeLost(n) || !n.SchedulingAllowed() {
				return nil, fmt.Errorf("evacuate: target node %s is not schedulable", id)
			}
			out = append(out, n)
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("evacuate: no usable target node")
		}
		return out, nil
	}
	// -1 means "no limit": 0 would mean "at most zero nodes" and always
	// return an empty list, silently disabling automatic target selection.
	nodes := healthyNodeList()
	out := make([]*node.Node, 0, len(nodes))
	for _, n := range nodes {
		if n == nil || n.ID() == sourceID || NodeLost(n) || !n.SchedulingAllowed() {
			continue
		}
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("evacuate: no schedulable target node outside %s", sourceID)
	}
	return out, nil
}

// DispositionClassification is the single source of truth for how one sandbox
// is grouped across node-sandbox inventory, down alerts, batch destroy,
// recovery cleanup, and evacuation planning/execution.
type DispositionClassification struct {
	Group                string
	Evacuable            bool
	SkipReason           string
	RestartPolicy        string
	RestartState         string
	Backend              string
	OwnerEpoch           int64
	RestoreSource        string
	SnapshotID           string
	Snapshots            []snapshotsource.Snapshot
	LaunchedFromSnapshot bool
}

// ClassifyForDisposition classifies one sandbox from its pre-fetched records.
// Keeping this pure guarantees that inventory, alerts, batch destroy, recovery
// cleanup, and evacuation planning never disagree on which group a sandbox
// belongs to.
func ClassifyForDisposition(
	spec sandboxspec.SpecRow,
	req *types.CreateCubeSandboxReq,
	status *models.SandboxStatus,
	paused bool,
	snaps []snapshotsource.Snapshot,
	originSnap *snapshotsource.Snapshot,
) DispositionClassification {
	out := DispositionClassification{
		Backend: strings.TrimSpace(spec.Backend),
	}
	if status != nil {
		out.RestartPolicy = strings.TrimSpace(status.RestartPolicy)
		out.RestartState = status.RestartState
		out.OwnerEpoch = status.OwnerEpoch
	}
	if out.RestartPolicy == "" && req != nil {
		out.RestartPolicy = strings.TrimSpace(req.RestartPolicy)
	}
	if out.Backend == "" && req != nil {
		out.Backend = strings.TrimSpace(req.Backend)
	}
	if out.Backend == "" && req != nil && req.Annotations != nil {
		out.Backend = strings.TrimSpace(req.Annotations[constants.CubeAnnotationStorageBackend])
	}

	switch {
	case !restartPolicyKeeps(out.RestartPolicy):
		out.Group, out.SkipReason = "no_restart", "restart_policy_never"
		return out
	case status != nil && isTerminalRestartState(status.RestartState):
		out.Group, out.SkipReason = "gave_up", "restart_state_"+strings.ToLower(status.RestartState)
		return out
	case (status != nil && isPausedState(status.Phase)) || paused:
		out.Group, out.SkipReason = "paused", "paused"
		return out
	case !crossNodeBackend(out.Backend):
		out.Group, out.SkipReason = "local_only", "backend_not_shared"
		return out
	case hasHostDirMount(req):
		out.Group, out.SkipReason = "local_only", "host_mount"
		return out
	}

	out.Evacuable = true
	allSnaps := appendOriginSnapshot(snaps, originSnap)
	out.LaunchedFromSnapshot = originSnap != nil
	out.Snapshots = filterSnapshotCandidates(allSnaps, out.Backend)
	if len(out.Snapshots) > 0 {
		out.Group = "evacuable_snapshot"
		out.RestoreSource = restoreSourceSnapshot
		out.SnapshotID = out.Snapshots[0].SnapshotID
	} else {
		out.Group = "evacuable_template"
		out.RestoreSource = restoreSourceTemplate
	}
	return out
}

func appendOriginSnapshot(snaps []snapshotsource.Snapshot, origin *snapshotsource.Snapshot) []snapshotsource.Snapshot {
	if origin == nil || strings.TrimSpace(origin.SnapshotID) == "" {
		return snaps
	}
	for i := range snaps {
		if snaps[i].SnapshotID == origin.SnapshotID {
			return snaps
		}
	}
	out := make([]snapshotsource.Snapshot, 0, len(snaps)+1)
	out = append(out, snaps...)
	out = append(out, *origin)
	return out
}

// dispositionPrefetch holds batch-loaded records for a set of sandboxes so
// inventory, batch destroy, and evacuation avoid N+1 queries.
type dispositionPrefetch struct {
	reqs        map[string]*types.CreateCubeSandboxReq
	statuses    map[string]*models.SandboxStatus
	pauses      map[string]*pausesnap.Record
	snaps       map[string][]snapshotsource.Snapshot
	originSnaps map[string]*snapshotsource.Snapshot
}

func isPausedRecord(rec *pausesnap.Record) bool {
	if rec == nil {
		return false
	}
	return rec.Status == pausesnap.StatusReady || rec.Status == pausesnap.StatusCreating
}

func prefetchDispositionData(ctx context.Context, specs []sandboxspec.SpecRow) *dispositionPrefetch {
	p := &dispositionPrefetch{
		reqs:        make(map[string]*types.CreateCubeSandboxReq, len(specs)),
		statuses:    make(map[string]*models.SandboxStatus, len(specs)),
		pauses:      make(map[string]*pausesnap.Record, len(specs)),
		snaps:       make(map[string][]snapshotsource.Snapshot, len(specs)),
		originSnaps: make(map[string]*snapshotsource.Snapshot),
	}
	if len(specs) == 0 {
		return p
	}
	ids := make([]string, 0, len(specs))
	for _, s := range specs {
		ids = append(ids, s.SandboxID)
	}
	if reqs, err := sandboxspec.BatchGet(ctx, ids); err == nil {
		p.reqs = reqs
	}
	if statuses, err := sandboxstatus.BatchGet(ctx, ids); err == nil {
		p.statuses = statuses
	}
	if pauses, err := pausesnap.ListBySandboxes(ctx, ids); err == nil {
		p.pauses = pauses
	}
	if snapsByOrigin, err := listEvacuationSnapshotsFn(ctx, ids); err != nil {
		if !errors.Is(err, snapshotsource.ErrStoreNotReady) {
			log.G(ctx).Warnf("prefetch snapshots: %v", err)
		}
	} else {
		p.snaps = snapsByOrigin
	}
	// Resolve distinct original launch sources in one query so sandboxes
	// created from a historical full or fs-only snapshot also cold-boot
	// rootfs-only.
	originOf := make(map[string]string, len(ids))
	originSet := map[string]struct{}{}
	for _, id := range ids {
		req := p.reqs[id]
		if req == nil || req.Annotations == nil {
			continue
		}
		srcID := strings.TrimSpace(req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
		if srcID == "" {
			continue
		}
		originOf[id] = srcID
		originSet[srcID] = struct{}{}
	}
	if len(originSet) > 0 {
		originIDs := make([]string, 0, len(originSet))
		for srcID := range originSet {
			originIDs = append(originIDs, srcID)
		}
		originSnaps, err := getEvacuationSnapshotsFn(ctx, originIDs)
		if err != nil && !errors.Is(err, snapshotsource.ErrStoreNotReady) {
			log.G(ctx).Warnf("prefetch origin snapshots: %v", err)
		}
		for id, srcID := range originOf {
			if snap := originSnaps[srcID]; snap != nil {
				p.originSnaps[id] = snap
			}
		}
	}
	return p
}

// ClassifyNodeSandboxes batch-fetches records for specs and returns their
// DispositionClassification in matching order.
func ClassifyNodeSandboxes(ctx context.Context, specs []sandboxspec.SpecRow) []DispositionClassification {
	out := make([]DispositionClassification, len(specs))
	if len(specs) == 0 {
		return out
	}
	prefetched := prefetchDispositionData(ctx, specs)
	for i, spec := range specs {
		out[i] = ClassifyForDisposition(
			spec,
			prefetched.reqs[spec.SandboxID],
			prefetched.statuses[spec.SandboxID],
			isPausedRecord(prefetched.pauses[spec.SandboxID]),
			prefetched.snaps[spec.SandboxID],
			prefetched.originSnaps[spec.SandboxID],
		)
	}
	return out
}

func evacuateOne(
	ctx context.Context,
	spec sandboxspec.SpecRow,
	sourceID string,
	targets []*node.Node,
	pinTargets bool,
	idx int,
	dryRun bool,
	prefetched *dispositionPrefetch,
) EvacuateItem {
	item := EvacuateItem{SandboxID: spec.SandboxID}
	req := prefetched.reqs[spec.SandboxID]
	status := prefetched.statuses[spec.SandboxID]
	paused := isPausedRecord(prefetched.pauses[spec.SandboxID])
	snaps := prefetched.snaps[spec.SandboxID]
	originSnap := prefetched.originSnaps[spec.SandboxID]
	if req == nil {
		item.State, item.Reason = EvacuateSkipped, "spec_unreadable"
		return item
	}

	cls := ClassifyForDisposition(spec, req, status, paused, snaps, originSnap)
	item.Group = cls.Group
	if !cls.Evacuable {
		item.State, item.Reason = EvacuateSkipped, cls.SkipReason
		return item
	}
	oldEpoch := cls.OwnerEpoch
	item.RestoreSource = cls.RestoreSource
	item.SnapshotID = cls.SnapshotID
	item.OwnerEpoch = oldEpoch + 1

	var advisory, pinned *node.Node
	if len(targets) > 0 {
		advisory = targets[idx%len(targets)]
		if pinTargets {
			pinned = advisory
		}
	}
	if dryRun {
		item.State = EvacuatePlanned
		if advisory != nil {
			// An automatic run lets the scheduler pick the real node; the
			// plan only names the first candidate.
			item.TargetNodeID = advisory.ID()
			item.TargetNodeIP = advisory.HostIP()
		} else {
			item.State, item.Reason = EvacuateSkipped, "no_compatible_target"
		}
		return item
	}
	if advisory == nil {
		item.State, item.Reason = EvacuateFailed, "no_compatible_target"
		return item
	}

	var snap *snapshotsource.Snapshot
	if len(cls.Snapshots) > 0 {
		snap = &cls.Snapshots[0]
	}
	out, err := evacuateToTarget(ctx, sourceID, spec, pinned, oldEpoch, cls.RestoreSource, snap)
	if err == nil {
		applyOutcome(&item, out)
		return item
	}
	if snap != nil && !cls.LaunchedFromSnapshot {
		// One template fallback when the best snapshot is unusable and the
		// sandbox was not originally launched from a snapshot.
		out, terr := evacuateToTarget(ctx, sourceID, spec, pinned, oldEpoch, restoreSourceTemplate, nil)
		if terr == nil {
			applyOutcome(&item, out)
			return item
		}
		err = terr
	}
	item.State, item.Reason = EvacuateFailed, err.Error()
	return item
}

// applyOutcome copies the target's decision onto the run item, including
// skipped outcomes such as already_moved.
func applyOutcome(item, out *EvacuateItem) {
	if out == nil {
		return
	}
	item.State = out.State
	item.Reason = out.Reason
	item.TargetNodeID = out.TargetNodeID
	item.TargetNodeIP = out.TargetNodeIP
	item.OwnerEpoch = out.OwnerEpoch
	item.RestoreSource = out.RestoreSource
	item.SnapshotID = out.SnapshotID
}

func restartPolicyKeeps(policy string) bool {
	switch strings.ToLower(strings.TrimSpace(policy)) {
	case "", "never":
		return false
	default:
		return true
	}
}

func crossNodeBackend(backend string) bool {
	return constants.IsJFSBackend(backend) || constants.IsS3Backend(backend)
}

func isPausedState(phase string) bool {
	switch strings.ToLower(strings.TrimSpace(phase)) {
	case "paused", "pausing":
		return true
	default:
		return false
	}
}

func isTerminalRestartState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "gaveup", "succeeded", "failed":
		return true
	default:
		return false
	}
}

func hasHostDirMount(req *types.CreateCubeSandboxReq) bool {
	if req == nil || req.Annotations == nil {
		return false
	}
	return strings.TrimSpace(req.Annotations[AnnotationHostDirMount]) != ""
}

// evacuateToTarget rebuilds one sandbox on one node. It runs under the
// sandbox lock, re-checks that the sandbox still belongs to the source, and
// makes a single create attempt; a failure is reported and the operator can
// re-run the idempotent evacuation. pinned is nil for an automatic run, in
// which case CubeMaster's scheduler chooses the node.
func evacuateToTarget(ctx context.Context, sourceNodeID string, spec sandboxspec.SpecRow, pinned *node.Node, oldEpoch int64, restoreSource string, snap *snapshotsource.Snapshot) (*EvacuateItem, error) {
	sandboxID := spec.SandboxID
	var out *EvacuateItem
	err := sandboxlock.WithLock(ctx, sandboxID, sandboxlock.Options{
		Value: "evacuate",
		TTL:   sandboxlock.LifecycleTTL,
	}, func(ctx context.Context) error {
		current, err := sandboxspec.Get(ctx, sandboxID)
		if err != nil {
			return fmt.Errorf("reload spec: %w", err)
		}
		placement, perr := sandboxspec.GetPlacement(ctx, sandboxID)
		if perr != nil {
			return fmt.Errorf("reload placement: %w", perr)
		}
		st, serr := sandboxstatus.Get(ctx, sandboxID)
		if serr != nil && !errors.Is(serr, sandboxstatus.ErrNotFound) {
			return fmt.Errorf("reload status: %w", serr)
		}
		if placement.Found {
			host := strings.TrimSpace(placement.HostID)
			if host == "" {
				host = strings.TrimSpace(placement.HostIP)
			}
			if host != "" && host != sourceNodeID {
				out = &EvacuateItem{SandboxID: sandboxID, State: EvacuateSkipped, Reason: "already_moved"}
				return nil
			}
		}
		if st != nil && (st.OwnerEpoch > oldEpoch ||
			(st.OwnerEpoch > 0 && strings.TrimSpace(st.HostID) != "" && strings.TrimSpace(st.HostID) != sourceNodeID)) {
			out = &EvacuateItem{SandboxID: sandboxID, State: EvacuateSkipped, Reason: "already_moved"}
			return nil
		}
		if pinned != nil && (NodeLost(pinned) || !pinned.SchedulingAllowed()) {
			return fmt.Errorf("pinned target node is not schedulable")
		}
		newEpoch := oldEpoch
		if st != nil && st.OwnerEpoch > newEpoch {
			newEpoch = st.OwnerEpoch
		}
		newEpoch++
		if newEpoch < 1 {
			newEpoch = 1
		}
		req, err := buildEvacuationRequest(current, sandboxID, newEpoch, snap)
		if err != nil {
			return err
		}
		if pinned != nil {
			req.PinnedHostID = pinned.ID()
		}
		rsp := evacuateCreateFn(ctx, req)
		if rsp == nil || rsp.Ret == nil {
			return fmt.Errorf("create returned no result")
		}
		if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
			return fmt.Errorf("create rejected: code=%d msg=%s", rsp.Ret.RetCode, rsp.Ret.RetMsg)
		}
		targetID := strings.TrimSpace(rsp.HostID)
		targetIP := strings.TrimSpace(rsp.HostIP)
		if pinned != nil {
			if targetID == "" {
				targetID = pinned.ID()
			}
			if targetIP == "" {
				targetIP = pinned.HostIP()
			}
		}
		if targetID == "" || targetIP == "" {
			return fmt.Errorf("create returned no placement")
		}
		if targetID == sourceNodeID {
			return fmt.Errorf("create landed on the source node; refusing to record the move")
		}
		if err := sandboxstatus.SetPlacement(ctx, sandboxID, targetID, newEpoch, restoreSource, sourceNodeID, current.RestartPolicy); err != nil {
			return fmt.Errorf("set status placement: %w", err)
		}
		if err := sandboxspec.UpdatePlacement(ctx, sandboxID, targetID, targetIP); err != nil {
			return fmt.Errorf("update spec placement: %w", err)
		}
		localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
			SandboxID: sandboxID,
			HostID:    targetID,
			HostIP:    targetIP,
		})
		if err := cubeproxy.InvalidateBackendCache(ctx, sandboxID, targetIP); err != nil {
			// The move is already committed. A stale proxy route must not turn
			// a successful rebuild into a failure (or a second create attempt).
			log.G(ctx).Warnf("evacuate %s: invalidate proxy cache: %v", sandboxID, err)
		}
		out = &EvacuateItem{
			SandboxID:     sandboxID,
			State:         EvacuateSucceeded,
			TargetNodeID:  targetID,
			TargetNodeIP:  targetIP,
			OwnerEpoch:    newEpoch,
			RestoreSource: restoreSource,
		}
		if snap != nil {
			out.SnapshotID = snap.SnapshotID
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, sandboxlock.ErrLockNotAcquired) {
			return nil, fmt.Errorf("sandbox %s is busy: %w", sandboxID, err)
		}
		return nil, err
	}
	if out == nil {
		return nil, fmt.Errorf("evacuate %s: no result", sandboxID)
	}
	return out, nil
}

// buildEvacuationRequest replays the stored create request with a fresh
// generation, stripping per-invocation bindings and configuring the chosen
// restore source for rootfs-only cold boot.
func buildEvacuationRequest(
	original *types.CreateCubeSandboxReq, sandboxID string, newEpoch int64,
	snap *snapshotsource.Snapshot,
) (*types.CreateCubeSandboxReq, error) {
	if original == nil {
		return nil, fmt.Errorf("sandbox %s has no stored create request", sandboxID)
	}
	// Deep copy through JSON so the stored spec cannot be mutated through a
	// shared pointer by CreateSandbox's merge steps.
	payload, err := json.Marshal(original)
	if err != nil {
		return nil, err
	}
	req := &types.CreateCubeSandboxReq{}
	if err := json.Unmarshal(payload, req); err != nil {
		return nil, err
	}
	requestID := uuid.NewString()
	req.Request = &types.Request{RequestID: requestID}
	if req.Annotations == nil {
		req.Annotations = map[string]string{}
	}
	if req.Labels == nil {
		req.Labels = map[string]string{}
	}
	// Per-invocation bindings that must never be replayed.
	for _, key := range []string{
		constants.CubeAnnotationRuntimeSnapshotID,
		constants.CubeAnnotationRuntimeSnapshotAttachedAt,
		constants.CubeAnnotationSnapshotRemoteUUIDs,
		constants.CubeAnnotationSnapshotCrossNode,
		constants.CubeAnnotationSnapshotAllowNonLocal,
		constants.CubeAnnotationPauseSnapshotID,
		constants.CubeAnnotationPauseAbortedSnapshotID,
		constants.CubeAnnotationDesiredSandboxID,
		constants.CubeAnnotationOwnerEpoch,
		constants.CubeAnnotationRestoreRootfsOnly,
		constants.CubeAnnotationJFSTemplateVariantID,
	} {
		delete(req.Annotations, key)
	}
	req.SnapshotDir = ""
	req.SnapshotMode = ""
	req.InsId = ""
	req.InsIp = ""
	// The original request may have been scoped to the source node. Replaying
	// that scope would make the scheduler choose the down source again (or no
	// node at all), so the evacuation re-places from scratch.
	req.DistributionScope = nil

	if snap != nil {
		applyEvacuationSnapshot(req, *snap)
	} else if strings.TrimSpace(req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID]) != "" {
		// Template fallback: cold-boot from the template's rootfs alone so any
		// healthy peer (including heterogeneous hosts) can rebuild the sandbox
		// without matching CPU/kernel memory snapshots.
		req.Annotations[constants.CubeAnnotationRestoreRootfsOnly] = "true"
		req.Annotations[constants.CubeAnnotationSnapshotAllowNonLocal] = "true"
	}

	if newEpoch <= 0 {
		newEpoch = 1
	}
	req.Annotations[constants.CubeAnnotationDesiredSandboxID] = sandboxID
	req.Annotations[constants.CubeAnnotationOwnerEpoch] = strconv.FormatInt(newEpoch, 10)
	return req, nil
}

// Restore sources recorded on the status row and in the plan.
const (
	restoreSourceSnapshot = "snapshot"
	restoreSourceTemplate = "template"
)

// listEvacuationSnapshotsFn and getEvacuationSnapshotsFn are batch seams:
// production reads the snapshot table, tests hand over fixed values.
var listEvacuationSnapshotsFn = snapshotsource.ListByOrigins
var getEvacuationSnapshotsFn = snapshotsource.BatchGetByIDs

// applyEvacuationSnapshot points the replayed request at one published
// snapshot. The target still pins the host; these annotations only say which
// artifact to restore and where its bytes live.
func applyEvacuationSnapshot(req *types.CreateCubeSandboxReq, snap snapshotsource.Snapshot) {
	backend := strings.TrimSpace(snap.Backend)
	if backend != "" {
		req.Backend = backend
		req.Annotations[constants.CubeAnnotationStorageBackend] = backend
	}
	req.SnapshotMode = snap.Mode.String()
	req.Annotations[constants.CubeAnnotationRuntimeSnapshotID] = snap.SnapshotID
	// The restored artifact is the snapshot, not the template: a stale template
	// id would make Cubelet read the template's package instead.
	req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] = snap.SnapshotID
	// A snapshot is one artifact for every node; template variant markers would
	// make the target demand a variant replica that cannot exist.
	delete(req.Annotations, constants.CubeAnnotationJFSTemplateVariantPolicy)
	delete(req.Annotations, constants.CubeAnnotationJFSTemplateVariantID)
	req.Annotations[constants.CubeAnnotationSnapshotAllowNonLocal] = "true"
	if !snap.Mode.IsFsOnly() {
		// A full snapshot is used for its rootfs alone: guest memory belongs
		// to a VM that no longer exists, and restoring it would resurrect the
		// dead sandbox's processes.
		req.Annotations[constants.CubeAnnotationRestoreRootfsOnly] = "true"
	}
	if constants.IsS3Backend(backend) {
		// JFS artifacts are already visible on every node through the shared
		// namespace; only S3 has to import them, and only that import needs
		// the export uuids and Master's cross-node verdict.
		req.Annotations[constants.CubeAnnotationSnapshotCrossNode] = "true"
		if snap.ExportUUIDs != "" {
			req.Annotations[constants.CubeAnnotationSnapshotRemoteUUIDs] = snap.ExportUUIDs
		}
	}
}

// filterSnapshotCandidates keeps the snapshots that can be cold booted on
// another node, in store order.
func filterSnapshotCandidates(snaps []snapshotsource.Snapshot, sandboxBackend string) []snapshotsource.Snapshot {
	candidates := make([]snapshotsource.Snapshot, 0, len(snaps))
	for _, snap := range snaps {
		if snapshotUnusableReason(snap, sandboxBackend) != "" {
			continue
		}
		candidates = append(candidates, snap)
	}
	return candidates
}

// snapshotUnusableReason reports why a snapshot cannot be a cross-node source,
// or "" when it can. The rules are the data's own: a package records a single
// writable layer, and a rootfs copied while the guest was writing may be torn
// on a backend that copies live files.
func snapshotUnusableReason(snap snapshotsource.Snapshot, sandboxBackend string) string {
	if !strings.EqualFold(strings.TrimSpace(snap.RemoteStatus), constants.RemoteStatusReady) {
		status := strings.ToLower(strings.TrimSpace(snap.RemoteStatus))
		if status == "" {
			status = "unknown"
		}
		return "remote_status_" + status
	}
	if snap.ContainerCount != 1 {
		// Zero means the stored request is unreadable, which is not a sandbox
		// this code is willing to rebuild from a package.
		return fmt.Sprintf("container_count_%d", snap.ContainerCount)
	}
	backend := strings.TrimSpace(snap.Backend)
	if backend == "" {
		backend = strings.TrimSpace(sandboxBackend)
	}
	if !crossNodeBackend(backend) {
		return "backend_not_shared"
	}
	// S3 always imports on the target, including an fs-only rootfs; without
	// the remote uuids the create would fail after the plan advertised it.
	if constants.IsS3Backend(backend) && snap.ExportUUIDs == "" {
		return "export_uuids_missing"
	}
	if snap.Mode.IsFsOnly() {
		return ""
	}
	if !snap.RootfsCapture.ColdBootSafeOn(backend) {
		if !snap.RootfsCapture.Known() {
			return "rootfs_capture_unknown"
		}
		return "rootfs_capture_" + snap.RootfsCapture.String()
	}
	return ""
}

// relocateSandboxPlacement moves an existing sandbox onto another node for
// every flow that relocates it, keeping spec placement, the local cache, and
// proxy backend invalidation consistent.
func relocateSandboxPlacement(ctx context.Context, sandboxID, targetNodeID, targetHostIP, caller string) error {
	targetNodeID = strings.TrimSpace(targetNodeID)
	targetHostIP = strings.TrimSpace(targetHostIP)
	if targetHostIP == "" && targetNodeID != "" {
		if n, ok := localcache.GetNode(targetNodeID); ok && n != nil {
			targetHostIP = n.HostIP()
		}
	}
	if targetNodeID == "" && targetHostIP != "" {
		if n, ok := localcache.GetNodesByIp(targetHostIP); ok && n != nil {
			targetNodeID = n.ID()
		}
	}
	if targetNodeID != "" {
		if err := sandboxspec.UpdatePlacement(ctx, sandboxID, targetNodeID, targetHostIP); err != nil {
			log.G(ctx).Warnf("%s: update spec placement sandbox=%s node=%s: %v", caller, sandboxID, targetNodeID, err)
		}
	}
	if targetHostIP != "" || targetNodeID != "" {
		localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
			SandboxID: sandboxID,
			HostID:    targetNodeID,
			HostIP:    targetHostIP,
		})
	}
	return cubeproxy.InvalidateBackendCache(ctx, sandboxID, targetHostIP)
}
