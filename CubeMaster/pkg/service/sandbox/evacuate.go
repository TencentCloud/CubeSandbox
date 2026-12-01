// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodedisposition"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxstatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/snapshotsource"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

// DispositionLabel and the disposition value are re-exported for callers in
// this package; nodedisposition is the single implementation.
const DispositionLabel = nodedisposition.Label

const (
	DispositionDown = nodedisposition.Down
)

// NodeLost reports whether a node's disposition means its sandboxes must be
// treated as unreachable. An absent label is a healthy node.
func NodeLost(n *node.Node) bool { return nodedisposition.IsLost(n) }

// EvacuateOptions selects what one evacuation run does.
type EvacuateOptions struct {
	// SourceNodeID is the node whose sandboxes are being rebuilt elsewhere.
	SourceNodeID string
	// SandboxIDs limits the run; empty means every eligible sandbox.
	SandboxIDs []string
	// TargetNodeIDs limits candidate targets, in preference order. Empty means
	// every healthy node except the source.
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
	// SnapshotSkips explains why snapshots of this sandbox were not used, so a
	// dry run answers "why the template" without a second query.
	SnapshotSkips []SnapshotSkip `json:"snapshot_skips,omitempty"`
	// Warnings are post-commit bookkeeping gaps. The sandbox is running on the
	// target; the caller/reconciler must finish the writes.
	Warnings []string `json:"warnings,omitempty"`
}

// SnapshotSkip is one rejected snapshot candidate and the reason.
type SnapshotSkip struct {
	SnapshotID string `json:"snapshot_id"`
	Reason     string `json:"reason"`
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

var evacuateCreateFn = CreateSandbox

// EvacuateNode rebuilds restartPolicy sandboxes from one node on healthy
// peers. It is synchronous and idempotent: a sandbox already recorded on a
// different node is skipped, and a re-run after a crash simply continues.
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
			items[i] = evacuateOne(ctx, spec, sourceID, targets, opts.DryRun, prefetched, nil)
		}
	} else {
		cfg := config.GetEvacuation()
		concurrency := cfg.Concurrency
		if concurrency <= 0 {
			concurrency = 4
		}
		if concurrency > len(toProcess) {
			concurrency = len(toProcess)
		}
		limiter := newNodeConcurrencyLimiter(targets, cfg.PerNode)
		sem := make(chan struct{}, concurrency)
		var wg sync.WaitGroup
		for i, spec := range toProcess {
			wg.Add(1)
			sem <- struct{}{}
			go func(idx int, row sandboxspec.SpecRow) {
				defer wg.Done()
				defer func() { <-sem }()
				items[idx] = evacuateOne(ctx, row, sourceID, targets, false, prefetched, limiter)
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
	SnapshotSkips        []SnapshotSkip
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
	candidates, skips := filterSnapshotCandidates(allSnaps, out.Backend)
	out.Snapshots = candidates
	out.SnapshotSkips = skips
	if len(candidates) > 0 {
		out.Group = "evacuable_snapshot"
		out.RestoreSource = restoreSourceSnapshot
		out.SnapshotID = candidates[0].SnapshotID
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
	if reflect.ValueOf(listEvacuationSnapshotsFn).Pointer() == reflect.ValueOf(snapshotsource.ListByOrigin).Pointer() {
		snaps, err := snapshotsource.ListByOrigins(ctx, ids)
		if err == nil {
			p.snaps = snaps
		} else if !errors.Is(err, snapshotsource.ErrStoreNotReady) {
			log.G(ctx).Warnf("prefetch snapshots for %d sandboxes: %v", len(ids), err)
		}
	} else {
		for _, id := range ids {
			snaps, err := listEvacuationSnapshotsFn(ctx, id)
			if err != nil {
				if !errors.Is(err, snapshotsource.ErrStoreNotReady) {
					log.G(ctx).Warnf("classify %s: list snapshots: %v", id, err)
				}
				continue
			}
			p.snaps[id] = snaps
		}
	}
	// Resolve distinct original launch sources once so sandboxes created from
	// a historical full or fs-only snapshot also cold-boot rootfs-only.
	srcIDs := make([]string, 0)
	seenSrc := map[string]bool{}
	for _, id := range ids {
		req := p.reqs[id]
		if req == nil || req.Annotations == nil {
			continue
		}
		srcID := strings.TrimSpace(req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
		if srcID != "" && !seenSrc[srcID] {
			seenSrc[srcID] = true
			srcIDs = append(srcIDs, srcID)
		}
	}
	resolvedOrigin := make(map[string]*snapshotsource.Snapshot, len(srcIDs))
	if reflect.ValueOf(getEvacuationSnapshotFn).Pointer() == reflect.ValueOf(snapshotsource.GetByID).Pointer() {
		if batch, err := snapshotsource.BatchGetByIDs(ctx, srcIDs); err == nil {
			resolvedOrigin = batch
		} else if !errors.Is(err, snapshotsource.ErrStoreNotReady) {
			log.G(ctx).Warnf("prefetch origin snapshots: %v", err)
		}
	} else {
		for _, srcID := range srcIDs {
			snap, err := getEvacuationSnapshotFn(ctx, srcID)
			if err != nil && !errors.Is(err, snapshotsource.ErrStoreNotReady) {
				log.G(ctx).Warnf("prefetch origin snapshot %s: %v", srcID, err)
			}
			resolvedOrigin[srcID] = snap
		}
	}
	for _, id := range ids {
		req := p.reqs[id]
		if req == nil || req.Annotations == nil {
			continue
		}
		if snap := resolvedOrigin[strings.TrimSpace(req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])]; snap != nil {
			p.originSnaps[id] = snap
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

// ClassifyNodeSandbox fetches the records for one sandbox and applies
// ClassifyForDisposition. Batch callers should use ClassifyNodeSandboxes.
func ClassifyNodeSandbox(ctx context.Context, spec sandboxspec.SpecRow) DispositionClassification {
	req, _ := sandboxspec.Get(ctx, spec.SandboxID)
	status, _ := sandboxstatus.Get(ctx, spec.SandboxID)
	paused := IsPausedForEvacuation(ctx, spec.SandboxID)
	snaps, err := listEvacuationSnapshotsFn(ctx, spec.SandboxID)
	if err != nil && !errors.Is(err, snapshotsource.ErrStoreNotReady) {
		log.G(ctx).Warnf("classify %s: list snapshots: %v", spec.SandboxID, err)
	}
	originSnap := lookupOriginSnapshot(ctx, req)
	return ClassifyForDisposition(spec, req, status, paused, snaps, originSnap)
}

func lookupOriginSnapshot(ctx context.Context, req *types.CreateCubeSandboxReq) *snapshotsource.Snapshot {
	if req == nil || req.Annotations == nil {
		return nil
	}
	srcID := strings.TrimSpace(req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	if srcID == "" {
		return nil
	}
	snap, err := getEvacuationSnapshotFn(ctx, srcID)
	if err != nil && !errors.Is(err, snapshotsource.ErrStoreNotReady) {
		log.G(ctx).Warnf("lookup origin snapshot %s: %v", srcID, err)
	}
	return snap
}

// nodeConcurrencyLimiter bounds concurrent evacuations targeting the same
// destination node so one node is not overwhelmed during a large node drain.
type nodeConcurrencyLimiter struct {
	sems map[string]chan struct{}
}

func newNodeConcurrencyLimiter(targets []*node.Node, perNode int) *nodeConcurrencyLimiter {
	if perNode <= 0 {
		return nil
	}
	sems := make(map[string]chan struct{}, len(targets))
	for _, t := range targets {
		if t == nil {
			continue
		}
		if _, ok := sems[t.ID()]; !ok {
			sems[t.ID()] = make(chan struct{}, perNode)
		}
	}
	return &nodeConcurrencyLimiter{sems: sems}
}

func (l *nodeConcurrencyLimiter) acquire(ctx context.Context, nodeID string) (func(), error) {
	if l == nil {
		return func() {}, nil
	}
	sem, ok := l.sems[nodeID]
	if !ok {
		return func() {}, nil
	}
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func evacuateOne(
	ctx context.Context,
	spec sandboxspec.SpecRow,
	sourceID string,
	targets []*node.Node,
	dryRun bool,
	prefetched *dispositionPrefetch,
	limiter *nodeConcurrencyLimiter,
) EvacuateItem {
	item := EvacuateItem{SandboxID: spec.SandboxID}
	var (
		req        *types.CreateCubeSandboxReq
		status     *models.SandboxStatus
		paused     bool
		snaps      []snapshotsource.Snapshot
		originSnap *snapshotsource.Snapshot
	)
	if prefetched != nil {
		req = prefetched.reqs[spec.SandboxID]
		status = prefetched.statuses[spec.SandboxID]
		paused = isPausedRecord(prefetched.pauses[spec.SandboxID])
		snaps = prefetched.snaps[spec.SandboxID]
		originSnap = prefetched.originSnaps[spec.SandboxID]
	} else {
		req, _ = sandboxspec.Get(ctx, spec.SandboxID)
		status, _ = sandboxstatus.Get(ctx, spec.SandboxID)
		paused = IsPausedForEvacuation(ctx, spec.SandboxID)
		var snapErr error
		snaps, snapErr = listEvacuationSnapshotsFn(ctx, spec.SandboxID)
		if snapErr != nil && !errors.Is(snapErr, snapshotsource.ErrStoreNotReady) {
			log.G(ctx).Warnf("evacuate %s: list snapshots: %v", spec.SandboxID, snapErr)
		}
		originSnap = lookupOriginSnapshot(ctx, req)
	}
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
	snapshots := cls.Snapshots
	item.SnapshotSkips = cls.SnapshotSkips
	item.RestoreSource = cls.RestoreSource
	item.SnapshotID = cls.SnapshotID
	item.OwnerEpoch = oldEpoch + 1
	if dryRun {
		item.State = EvacuatePlanned
		if len(targets) > 0 {
			item.TargetNodeID = targets[0].ID()
			item.TargetNodeIP = targets[0].HostIP()
		} else {
			item.State = EvacuateSkipped
			item.Reason = "no_compatible_target"
		}
		return item
	}

	maxTargets := config.GetEvacuation().Retry
	if maxTargets <= 0 {
		maxTargets = maxEvacuationTargets
	}
	// trySource walks the candidate targets for one restore source. A failure
	// that is a property of the snapshot itself stops the walk immediately:
	// the other targets would read the same bytes and fail the same way.
	trySource := func(restoreSource string, snap *snapshotsource.Snapshot) (*EvacuateItem, error) {
		var lastErr error
		for attempt, target := range targets {
			if attempt >= maxTargets {
				break
			}
			release, err := limiter.acquire(ctx, target.ID())
			if err != nil {
				return nil, err
			}
			out, err := evacuateToTarget(ctx, sourceID, spec, target, oldEpoch, restoreSource, snap)
			release()
			if err == nil {
				return out, nil
			}
			lastErr = err
			label := restoreSource
			if snap != nil {
				label = restoreSource + "/" + snap.SnapshotID
			}
			log.G(ctx).Warnf("evacuate %s -> %s (%s): %v", spec.SandboxID, target.ID(), label, err)
			if errors.Is(err, errEvacuationStop) {
				return nil, err
			}
			if snap != nil && snapshotDefect(err) {
				return nil, err
			}
		}
		return nil, lastErr
	}

	var lastErr error
	for i := range snapshots {
		out, err := trySource(restoreSourceSnapshot, &snapshots[i])
		if err == nil {
			if out != nil && out.State == EvacuateSkipped {
				return *out
			}
			item.State = EvacuateSucceeded
			item.TargetNodeID = out.TargetNodeID
			item.TargetNodeIP = out.TargetNodeIP
			item.OwnerEpoch = out.OwnerEpoch
			item.RestoreSource = restoreSourceSnapshot
			item.SnapshotID = out.SnapshotID
			item.Warnings = out.Warnings
			return item
		}
		if errors.Is(err, errEvacuationStop) {
			return stopEvacuationItem(item, err)
		}
		lastErr = err
	}
	if cls.LaunchedFromSnapshot {
		// Original launch source was a snapshot rather than a template; if all
		// snapshot candidates were unusable or failed, there is no template to
		// fall back to.
		item.State = EvacuateFailed
		if lastErr != nil {
			item.Reason = fmt.Sprintf("no_usable_snapshot: %v", lastErr)
		} else {
			item.Reason = "no_usable_snapshot"
		}
		return item
	}
	if len(snapshots) > 0 {
		log.G(ctx).Warnf("evacuate %s: no usable snapshot, falling back to template", spec.SandboxID)
	}
	out, err := trySource(restoreSourceTemplate, nil)
	if err == nil {
		if out != nil && out.State == EvacuateSkipped {
			return *out
		}
		item.State = EvacuateSucceeded
		item.TargetNodeID = out.TargetNodeID
		item.TargetNodeIP = out.TargetNodeIP
		item.OwnerEpoch = out.OwnerEpoch
		item.RestoreSource = restoreSourceTemplate
		item.SnapshotID = ""
		item.Warnings = out.Warnings
		return item
	}
	if errors.Is(err, errEvacuationStop) {
		return stopEvacuationItem(item, err)
	}
	if err != nil {
		lastErr = err
	}
	item.State = EvacuateFailed
	if lastErr != nil {
		item.Reason = fmt.Sprintf("no_compatible_target: %v", lastErr)
	} else {
		item.Reason = "no_compatible_target"
	}
	return item
}

const maxEvacuationTargets = 3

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

// IsPausedForEvacuation reports whether the sandbox currently exists only as a
// pause binding. A paused sandbox's shim is gone, so its status row keeps the
// pre-pause restart state; the binding is the only reliable signal. CREATING
// counts as paused: a pause in flight must not race a cross-node create.
func IsPausedForEvacuation(ctx context.Context, sandboxID string) bool {
	rec, err := pausesnap.GetBySandbox(ctx, sandboxID)
	if err != nil || rec == nil {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(rec.Status)) {
	case pausesnap.StatusReady, pausesnap.StatusDeleteFailed, pausesnap.StatusCreating:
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

// evacuateToTarget rebuilds one sandbox on one node. A failure before the
// create is dispatched may be retried on another target; a dispatched create
// is a commit and only its bookkeeping may be retried, on the same target.
func evacuateToTarget(ctx context.Context, sourceNodeID string, spec sandboxspec.SpecRow, target *node.Node, oldEpoch int64, restoreSource string, snap *snapshotsource.Snapshot) (*EvacuateItem, error) {
	sandboxID := spec.SandboxID
	var out *EvacuateItem
	err := sandboxlock.WithLock(ctx, sandboxID, sandboxlock.Options{
		Value: "evacuate",
		TTL:   sandboxlock.LifecycleTTL,
	}, func(ctx context.Context) error {
		// Re-read inside the lock: the sandbox may have moved or been deleted
		// since the plan was built.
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
				out = skippedEvacuationItem(sandboxID, "already_moved")
				return nil
			}
		}
		if st != nil && (st.OwnerEpoch > oldEpoch ||
			(st.OwnerEpoch > 0 && strings.TrimSpace(st.HostID) != "" && strings.TrimSpace(st.HostID) != sourceNodeID)) {
			out = skippedEvacuationItem(sandboxID, "already_moved")
			return nil
		}
		if target == nil || NodeLost(target) || !target.SchedulingAllowed() {
			return fmt.Errorf("target %s is not schedulable", targetID(target))
		}

		newEpoch, sourceEpoch, err := PlanOwnerEpoch(ctx, sandboxID, oldEpoch, false)
		if err != nil {
			return err
		}
		rootfsGen := newRootfsGeneration()
		req, err := buildEvacuationRequest(current, sandboxID, newEpoch, rootfsGen, snap)
		if err != nil {
			return err
		}
		req.PinnedHostID = target.ID()

		rsp := evacuateCreateFn(withMoveCreate(ctx), req)
		committed := rsp != nil && (rsp.CreateCommitted ||
			(rsp.Ret != nil && rsp.Ret.RetCode == int(errorcode.ErrorCode_Success)))
		if !committed {
			if rsp != nil && rsp.CreateNotStarted {
				return fmt.Errorf("create not started: %s", retMessage(rsp))
			}
			// The RPC may have reached the node. Never try another target: the
			// target's status report (with the new epoch) will self-heal.
			return stopEvacuation("outcome_unknown", nil)
		}

		targetID := strings.TrimSpace(rsp.HostID)
		if targetID == "" {
			targetID = target.ID()
		}
		targetIP := strings.TrimSpace(rsp.HostIP)
		if targetIP == "" {
			targetIP = target.HostIP()
		}
		mv := OwnershipMove{
			SandboxID:     sandboxID,
			SourceNodeID:  sourceNodeID,
			TargetNodeID:  targetID,
			TargetHostIP:  targetIP,
			OldEpoch:      oldEpoch,
			RestoreSource: restoreSource,
			RestartPolicy: current.RestartPolicy,
			Backend:       spec.Backend,
		}
		warnings, cerr := commitOwnershipMoveWithRetry(ctx, mv, newEpoch, sourceEpoch)
		if rsp.Ret == nil || rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
			warnings = append(warnings, "create_report: "+retMessage(rsp))
		}
		if cerr != nil {
			reason := "already_moved"
			if errors.Is(cerr, sandboxstatus.ErrTombstone) {
				reason = "deleted_during_move"
			} else if !errors.Is(cerr, sandboxstatus.ErrStaleMove) {
				// The sandbox is running; the ownership write is the only gap.
				warnings = append(warnings, "bookkeeping_pending: "+cerr.Error())
				cerr = nil
			}
			if cerr != nil {
				destroyCommittedMoveTarget(ctx, target, sandboxID, req)
				return stopEvacuation(reason, cerr)
			}
		}
		out = &EvacuateItem{
			SandboxID:     sandboxID,
			State:         EvacuateSucceeded,
			TargetNodeID:  targetID,
			TargetNodeIP:  targetIP,
			OwnerEpoch:    newEpoch,
			RestoreSource: restoreSource,
			Warnings:      warnings,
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

func targetID(n *node.Node) string {
	if n == nil {
		return ""
	}
	return n.ID()
}

func retMessage(rsp *types.CreateCubeSandboxRes) string {
	if rsp == nil || rsp.Ret == nil {
		return "no result"
	}
	return fmt.Sprintf("code=%d msg=%s", rsp.Ret.RetCode, rsp.Ret.RetMsg)
}

func skippedEvacuationItem(sandboxID, reason string) *EvacuateItem {
	return &EvacuateItem{SandboxID: sandboxID, State: EvacuateSkipped, Reason: reason}
}

func stopEvacuationItem(item EvacuateItem, err error) EvacuateItem {
	reason := evacuationStopReason(err)
	if reason == "already_moved" {
		item.State = EvacuateSkipped
	} else {
		item.State = EvacuateFailed
	}
	item.Reason = reason
	return item
}

func newRootfsGeneration() uint32 {
	for {
		if v := rand.Uint32(); v != 0 {
			return v
		}
	}
}

var (
	errEvacuationStop = errors.New("evacuation must stop")
	commitBackoff     = []time.Duration{100 * time.Millisecond, 500 * time.Millisecond, 2 * time.Second}
)

type evacuationStopError struct {
	reason string
	cause  error
}

func (e *evacuationStopError) Error() string {
	if e.cause == nil {
		return e.reason
	}
	return e.reason + ": " + e.cause.Error()
}

func (e *evacuationStopError) Unwrap() error { return e.cause }

func (e *evacuationStopError) Is(target error) bool { return target == errEvacuationStop }

func stopEvacuation(reason string, cause error) error {
	return &evacuationStopError{reason: reason, cause: cause}
}

func evacuationStopReason(err error) string {
	var e *evacuationStopError
	if errors.As(err, &e) {
		return e.reason
	}
	return "evacuation_failed"
}

func commitOwnershipMoveWithRetry(ctx context.Context, mv OwnershipMove, newEpoch, sourceEpoch int64) ([]string, error) {
	var warnings []string
	var err error
	for attempt := 0; attempt <= len(commitBackoff); attempt++ {
		var w []string
		w, err = CommitOwnershipMove(ctx, mv, newEpoch, sourceEpoch)
		warnings = append(warnings, w...)
		if err == nil {
			return warnings, nil
		}
		if errors.Is(err, sandboxstatus.ErrTombstone) || errors.Is(err, sandboxstatus.ErrStaleMove) ||
			errors.Is(err, sandboxstatus.ErrNotReady) {
			return warnings, err
		}
		if attempt == len(commitBackoff) {
			break
		}
		select {
		case <-ctx.Done():
			return warnings, err
		case <-time.After(commitBackoff[attempt]):
		}
	}
	return warnings, err
}

func destroyCommittedMoveTarget(ctx context.Context, target *node.Node, sandboxID string, req *types.CreateCubeSandboxReq) {
	if target == nil || sandboxID == "" {
		return
	}
	instanceType := ""
	requestID := ""
	if req != nil {
		instanceType = req.InstanceType
		requestID = req.RequestID
	}
	rsp, err := cubelet.Destroy(context.WithoutCancel(ctx), cubelet.GetCubeletAddr(target.HostIP()), &cubebox.DestroyCubeSandboxRequest{
		RequestID: requestID,
		SandboxID: sandboxID,
		Filter:    &cubebox.CubeSandboxFilter{InstanceType: instanceType},
	})
	if err != nil || rsp == nil || rsp.GetRet() == nil {
		log.G(ctx).Errorf("evacuate: cleanup committed target %s/%s outcome unknown: %v", target.ID(), sandboxID, err)
	}
}

// buildEvacuationRequest replays the stored create request with a fresh
// generation, stripping per-invocation bindings and configuring the chosen
// restore source for rootfs-only cold boot.
func buildEvacuationRequest(
	original *types.CreateCubeSandboxReq, sandboxID string, newEpoch int64,
	rootfsGen uint32, snap *snapshotsource.Snapshot,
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
	if rootfsGen > 0 {
		req.Annotations[constants.CubeAnnotationRootfsGeneration] = strconv.FormatUint(uint64(rootfsGen), 10)
	}
	return req, nil
}

// Restore sources recorded on the status row and in the plan.
const (
	restoreSourceSnapshot = "snapshot"
	restoreSourceTemplate = "template"
)

// maxSnapshotSkips bounds how many rejected candidates a plan explains. The
// list exists to answer "why the template", not to dump the snapshot history.
const maxSnapshotSkips = 5

// listEvacuationSnapshotsFn and getEvacuationSnapshotFn are seams: production
// reads the snapshot table, tests hand over fixed values.
var listEvacuationSnapshotsFn = snapshotsource.ListByOrigin
var getEvacuationSnapshotFn = snapshotsource.GetByID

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

// evacuationSnapshotCandidates filters a sandbox's snapshots down to the ones
// that can be cold booted on another node (newest first), and reports why the
// rest were rejected.
func evacuationSnapshotCandidates(ctx context.Context, sandboxID, sandboxBackend string) ([]snapshotsource.Snapshot, []SnapshotSkip) {
	snaps, err := listEvacuationSnapshotsFn(ctx, sandboxID)
	if err != nil {
		if !errors.Is(err, snapshotsource.ErrStoreNotReady) {
			log.G(ctx).Warnf("evacuate %s: list snapshots: %v", sandboxID, err)
		}
		return nil, nil
	}
	return filterSnapshotCandidates(snaps, sandboxBackend)
}

func filterSnapshotCandidates(snaps []snapshotsource.Snapshot, sandboxBackend string) ([]snapshotsource.Snapshot, []SnapshotSkip) {
	candidates := make([]snapshotsource.Snapshot, 0, len(snaps))
	skips := make([]SnapshotSkip, 0, len(snaps))
	for _, snap := range snaps {
		if reason := snapshotUnusableReason(snap, sandboxBackend); reason != "" {
			if len(skips) < maxSnapshotSkips {
				skips = append(skips, SnapshotSkip{SnapshotID: snap.SnapshotID, Reason: reason})
			}
			continue
		}
		candidates = append(candidates, snap)
	}
	return candidates, skips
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

// snapshotDefect reports a failure caused by the snapshot data itself. Trying
// another target would read the same bytes and fail the same way, so the plan
// moves on to the next candidate instead.
func snapshotDefect(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, id := range []string{
		snapshotmode.ErrSnapshotRootfsCaptureUnsafe,
		snapshotmode.ErrSnapshotRootfsUnusable,
		snapshotmode.ErrSnapshotMemoryMissing,
		snapshotmode.ErrFilesystemOnlyCatalog,
		snapshotmode.ErrFilesystemOnlyGuestRuntime,
		snapshotmode.ErrFilesystemOnlyRestoreFailed,
	} {
		if strings.Contains(msg, id) {
			return true
		}
	}
	return false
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
