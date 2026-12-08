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
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// EvacuateOptions selects what one evacuation run does.
type EvacuateOptions struct {
	// SourceNodeID is the node whose sandboxes are being rebuilt elsewhere.
	SourceNodeID string
	// SandboxIDs limits the run; empty means every eligible sandbox.
	SandboxIDs []string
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
	Reason        string `json:"reason,omitempty"`
	TargetNodeID  string `json:"target_node_id,omitempty"`
	TargetNodeIP  string `json:"target_node_ip,omitempty"`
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
	Planned      int            `json:"planned,omitempty"`
	Succeeded    int            `json:"succeeded"`
	Failed       int            `json:"failed"`
	Skipped      int            `json:"skipped"`
}

const evacuateConcurrency = 4

var evacuateCreateFn = CreateSandbox

// verifyEvacuationTargetRoute must run under the sandbox lock before adopting
// a previous create. Cubelet List does not supply the sandbox IP needed to
// reconstruct a route whose publication failed.
func verifyEvacuationTargetRoute(ctx context.Context, sandboxID, nodeID, nodeIP string) error {
	route, state := readEvacuationProxyRouteFn(ctx, sandboxID)
	if state == localcache.RouteReadFound && localcache.RouteTargetsNode(route, nodeID, nodeIP) {
		return nil
	}
	return fmt.Errorf("sandbox %s route reconciliation required: no verified dial route to target %s (%s)", sandboxID, nodeID, nodeIP)
}

// EvacuateNode rebuilds restartPolicy sandboxes from one node on healthy
// peers. It is synchronous and idempotent: a sandbox already recorded on a
// different node is skipped, and a re-run after a crash simply continues.
// Placement is left to the scheduler; the source must already be cordoned.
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

	if !opts.DryRun {
		src, ok := localcache.GetNode(sourceID)
		if !ok || src == nil {
			return nil, fmt.Errorf("evacuate: source node %s is not registered", sourceID)
		}
		if src.SchedulingAllowed() {
			return nil, fmt.Errorf("evacuate: source node %s is still schedulable; mark it down before evacuating", sourceID)
		}
		if !hasSchedulablePeer(sourceID) {
			return nil, fmt.Errorf("evacuate: no schedulable target node outside %s", sourceID)
		}
	}

	result := &EvacuateResult{SourceNodeID: sourceID, DryRun: opts.DryRun}
	toProcess := make([]sandboxspec.SpecRow, 0, len(specs))
	filtering := len(wanted) > 0
	for _, spec := range specs {
		if filtering {
			if _, ok := wanted[spec.SandboxID]; !ok {
				continue
			}
			delete(wanted, spec.SandboxID)
		}
		toProcess = append(toProcess, spec)
	}

	prefetched, err := prefetchDispositionData(ctx, toProcess)
	if err != nil {
		return nil, err
	}
	sourceIDs := make([]string, 0, len(specs))
	for _, spec := range specs {
		sourceIDs = append(sourceIDs, spec.SandboxID)
	}
	sourcePauses, pauseErr := pausesnap.ListBySandboxes(ctx, sourceIDs)
	if pauseErr != nil {
		if !errors.Is(pauseErr, pausesnap.ErrNotReady) {
			log.G(ctx).Warnf("evacuate %s: load source pause bindings: %v", sourceID, pauseErr)
		}
		prefetched.skipVolumeRelease = true
	} else {
		prefetched.ignoredSandboxIDs, prefetched.ignoredVolumes = pausesnap.VolumeReleaseIgnores(sourcePauses)
	}
	if !opts.DryRun && len(toProcess) > 0 {
		wanted := make(map[string]struct{}, len(toProcess))
		for _, spec := range toProcess {
			wanted[spec.SandboxID] = struct{}{}
		}
		prefetched.existingHosts = existingSandboxHosts(ctx, sourceID, wanted)
	}
	items := make([]EvacuateItem, len(toProcess))
	if opts.DryRun || len(toProcess) <= 1 {
		for i, spec := range toProcess {
			items[i] = evacuateOne(ctx, spec, sourceID, opts.DryRun, prefetched)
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
				items[idx] = evacuateOne(ctx, row, sourceID, false, prefetched)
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
		case EvacuatePlanned:
			result.Planned++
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

// hasSchedulablePeer reports whether a rebuild target exists besides the source.
func hasSchedulablePeer(sourceID string) bool {
	for _, n := range healthyNodeList() {
		if n == nil || n.ID() == sourceID || n.IsMarkedDown() || !n.SchedulingAllowed() {
			continue
		}
		return true
	}
	return false
}

// dispositionPrefetch holds batch-loaded records so the run avoids N+1 queries.
type dispositionPrefetch struct {
	reqs        map[string]*types.CreateCubeSandboxReq
	statuses    map[string]*models.SandboxStatus
	pauses      map[string]*pausesnap.Record
	snaps       map[string][]snapshotsource.Snapshot
	originSnaps map[string]*snapshotsource.Snapshot

	// Source pause state for volume release.
	ignoredSandboxIDs []string
	ignoredVolumes    map[string]map[string]struct{}
	skipVolumeRelease bool

	// Peers that already run one of this run's sandboxes (earlier attempts).
	existingHosts map[string][]peerSandboxHost
}

func isPausedRecord(rec *pausesnap.Record) bool {
	if rec == nil {
		return false
	}
	return rec.Status == pausesnap.StatusReady || rec.Status == pausesnap.StatusCreating
}

// Batch seams: production reads the snapshot table; tests inject values.
var listEvacuationSnapshotsFn = snapshotsource.ListByOrigins
var getEvacuationSnapshotsFn = snapshotsource.BatchGetByIDs

func prefetchDispositionData(ctx context.Context, specs []sandboxspec.SpecRow) (*dispositionPrefetch, error) {
	p := &dispositionPrefetch{
		reqs:        make(map[string]*types.CreateCubeSandboxReq, len(specs)),
		statuses:    make(map[string]*models.SandboxStatus, len(specs)),
		pauses:      make(map[string]*pausesnap.Record, len(specs)),
		snaps:       make(map[string][]snapshotsource.Snapshot, len(specs)),
		originSnaps: make(map[string]*snapshotsource.Snapshot),
	}
	if len(specs) == 0 {
		return p, nil
	}
	ids := make([]string, 0, len(specs))
	for _, s := range specs {
		ids = append(ids, s.SandboxID)
	}
	reqs, err := sandboxspec.GetMany(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("evacuate: load sandbox specs: %w", err)
	}
	p.reqs = reqs
	statuses, err := sandboxstatus.BatchGet(ctx, ids)
	if err != nil && !errors.Is(err, sandboxstatus.ErrNotReady) {
		return nil, fmt.Errorf("evacuate: load sandbox statuses: %w", err)
	}
	if statuses != nil {
		p.statuses = statuses
	}
	pauses, err := pausesnap.ListBySandboxes(ctx, ids)
	if err != nil && !errors.Is(err, pausesnap.ErrNotReady) {
		return nil, fmt.Errorf("evacuate: load pause bindings: %w", err)
	}
	if pauses != nil {
		p.pauses = pauses
	}
	snapsByOrigin, err := listEvacuationSnapshotsFn(ctx, ids)
	if err != nil && !errors.Is(err, snapshotsource.ErrStoreNotReady) {
		return nil, fmt.Errorf("evacuate: load snapshots: %w", err)
	}
	if snapsByOrigin != nil {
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
			return nil, fmt.Errorf("evacuate: load origin snapshots: %w", err)
		}
		for id, srcID := range originOf {
			if snap := originSnaps[srcID]; snap != nil {
				p.originSnaps[id] = snap
			}
		}
	}
	return p, nil
}

func evacuateOne(
	ctx context.Context,
	spec sandboxspec.SpecRow,
	sourceID string,
	dryRun bool,
	prefetched *dispositionPrefetch,
) EvacuateItem {
	item := EvacuateItem{SandboxID: spec.SandboxID}
	req := prefetched.reqs[spec.SandboxID]
	status := prefetched.statuses[spec.SandboxID]
	if req == nil {
		item.State, item.Reason = EvacuateSkipped, "spec_unreadable"
		return item
	}

	policy := ""
	if status != nil {
		policy = strings.TrimSpace(status.RestartPolicy)
	}
	if policy == "" {
		policy = strings.TrimSpace(req.RestartPolicy)
	}
	backend := strings.TrimSpace(spec.Backend)
	if backend == "" {
		backend = strings.TrimSpace(req.Backend)
	}
	if backend == "" {
		backend = strings.TrimSpace(req.Annotations[constants.CubeAnnotationStorageBackend])
	}
	switch {
	case !restartPolicyKeeps(policy):
		item.State, item.Reason = EvacuateSkipped, "restart_policy_never"
		return item
	case status != nil && isTerminalRestartState(status.RestartState):
		item.State, item.Reason = EvacuateSkipped, "restart_state_"+strings.ToLower(status.RestartState)
		return item
	case (status != nil && isPausedState(status.Phase)) || isPausedRecord(prefetched.pauses[spec.SandboxID]):
		item.State, item.Reason = EvacuateSkipped, "paused"
		return item
	case !crossNodeBackend(backend):
		item.State, item.Reason = EvacuateSkipped, "backend_not_shared"
		return item
	case createRequestHasHostMount(req):
		item.State, item.Reason = EvacuateSkipped, "host_mount"
		return item
	}

	originSnap := prefetched.originSnaps[spec.SandboxID]
	launchSource := strings.TrimSpace(req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
	candidates := filterSnapshotCandidates(
		appendOriginSnapshot(prefetched.snaps[spec.SandboxID], originSnap), backend)
	existingHosts := prefetched.existingHosts[spec.SandboxID]
	refuseCreateReason := ""
	var snap *snapshotsource.Snapshot
	if len(candidates) > 0 {
		snap = &candidates[0]
		item.RestoreSource = restoreSourceSnapshot
		item.SnapshotID = snap.SnapshotID
	} else if originSnap != nil || hasSnapshotIDPrefix(launchSource) {
		// A sandbox launched from a snapshot has no template to fall back to.
		// Rebuilding it as a template would silently replace its disk state.
		if originSnap == nil {
			refuseCreateReason = "origin_snapshot_unavailable"
		} else {
			refuseCreateReason = "origin_snapshot_" + snapshotUnusableReason(*originSnap, backend)
		}
		// A peer may already run the instance even though the restore plan is
		// unusable; adopt it, but never create without a plan.
		if dryRun || len(existingHosts) == 0 {
			item.State, item.Reason = EvacuateSkipped, refuseCreateReason
			return item
		}
	} else {
		item.RestoreSource = restoreSourceTemplate
	}
	if dryRun {
		item.State = EvacuatePlanned
		return item
	}

	out, err := evacuateToTarget(ctx, sourceID, spec, item.RestoreSource, snap,
		!prefetched.skipVolumeRelease, prefetched.ignoredSandboxIDs, prefetched.ignoredVolumes,
		existingHosts, refuseCreateReason)
	if err != nil {
		item.State, item.Reason = EvacuateFailed, err.Error()
		return item
	}
	item.State = out.State
	item.Reason = out.Reason
	item.TargetNodeID = out.TargetNodeID
	item.TargetNodeIP = out.TargetNodeIP
	item.RestoreSource = out.RestoreSource
	item.SnapshotID = out.SnapshotID
	return item
}

func restartPolicyKeeps(policy string) bool {
	switch strings.ToLower(strings.TrimSpace(policy)) {
	case "", "never":
		return false
	default:
		return true
	}
}

// hasSnapshotIDPrefix reports whether the launch source is a snapshot rather
// than a template. Snapshot IDs are generated with the snap- prefix.
func hasSnapshotIDPrefix(id string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(id)), "snap-")
}

func crossNodeBackend(backend string) bool {
	return constants.IsSharedRemoteBackend(backend) || constants.IsS3Backend(backend)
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

// adoptRunningPeer records the move when a peer already runs the sandbox.
// Returns ok=false when no candidate is running, letting the caller fall back
// to a normal create.
func adoptRunningPeer(
	ctx context.Context,
	sandboxID, sourceNodeID string,
	current *types.CreateCubeSandboxReq,
	existingHosts []peerSandboxHost,
	releaseSourceVolumes bool,
	ignoredSandboxIDs []string,
	ignoredVolumes map[string]map[string]struct{},
	restoreSource string,
	plannedSnap *snapshotsource.Snapshot,
) (*EvacuateItem, bool, error) {
	if len(existingHosts) == 0 {
		return nil, false, nil
	}
	var host peerSandboxHost
	found := false
	for _, candidate := range existingHosts {
		if candidate.NodeID == "" || candidate.NodeID == sourceNodeID {
			continue
		}
		if !cubeletReportsRunning(ctx, candidate.NodeIP, sandboxID) {
			log.G(ctx).Warnf("evacuate %s: peer %s lists the sandbox but it is not running", sandboxID, candidate.NodeID)
			continue
		}
		host, found = candidate, true
		break
	}
	if !found {
		return nil, false, nil
	}
	if err := verifyEvacuationTargetRoute(ctx, sandboxID, host.NodeID, host.NodeIP); err != nil {
		return nil, false, err
	}
	if len(existingHosts) > 1 {
		log.G(ctx).Errorf("evacuate %s: sandbox runs on multiple peers %v; adopting %s",
			sandboxID, existingHosts, host.NodeID)
	}
	var sourceVolumes []string
	if releaseSourceVolumes {
		sourceVolumes = sandboxspec.VolumeIDs(current)
	}
	if err := commitSandboxMove(ctx, sandboxID, host.NodeID, host.NodeIP, current.RestartPolicy,
		sourceNodeID, sourceVolumes, ignoredSandboxIDs, ignoredVolumes); err != nil {
		return nil, false, fmt.Errorf("commit existing move: %w", err)
	}
	promoted := ""
	if evacuationSnapshotHooks != nil {
		id, err := evacuationSnapshotHooks.PromotePending(ctx, sandboxID, host.NodeID, host.NodeIP)
		if err != nil {
			log.G(ctx).Warnf("evacuate %s: promote snapshot reservation: %v", sandboxID, err)
		}
		promoted = id
	}
	// Broadcast the move before restoring the local cache entry.
	publishSandboxRouteInvalidateFn(ctx, sandboxID)
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID,
		HostID:    host.NodeID,
		HostIP:    host.NodeIP,
	})
	if err := cubeproxy.InvalidateBackendCache(ctx, sandboxID, host.NodeIP); err != nil {
		log.G(ctx).Warnf("evacuate %s: invalidate proxy cache: %v", sandboxID, err)
	}
	log.G(ctx).Infof("evacuate %s: adopting the running instance on %s", sandboxID, host.NodeID)
	item := &EvacuateItem{
		SandboxID:     sandboxID,
		State:         EvacuateSucceeded,
		TargetNodeID:  host.NodeID,
		TargetNodeIP:  host.NodeIP,
		RestoreSource: restoreSource,
	}
	if promoted != "" {
		item.RestoreSource = restoreSourceSnapshot
		item.SnapshotID = promoted
	} else if plannedSnap != nil {
		item.SnapshotID = plannedSnap.SnapshotID
	}
	return item, true, nil
}

// evacuateToTarget rebuilds one sandbox under its lock with one create
// attempt. The scheduler chooses the target; an already-moved sandbox is
// skipped so a re-run is idempotent.
func evacuateToTarget(
	ctx context.Context,
	sourceNodeID string,
	spec sandboxspec.SpecRow,
	restoreSource string,
	snap *snapshotsource.Snapshot,
	releaseSourceVolumes bool,
	ignoredSandboxIDs []string,
	ignoredVolumes map[string]map[string]struct{},
	existingHosts []peerSandboxHost,
	refuseCreateReason string,
) (*EvacuateItem, error) {
	sandboxID := spec.SandboxID
	var out *EvacuateItem
	err := sandboxlock.WithLock(ctx, sandboxID, sandboxlock.Options{
		Value: "evacuate",
		TTL:   sandboxlock.LifecycleTTL,
	}, func(ctx context.Context) error {
		binding, err := pausesnap.GetBySandbox(ctx, sandboxID)
		if err != nil && !errors.Is(err, pausesnap.ErrNotFound) {
			return fmt.Errorf("reload pause binding: %w", err)
		}
		if isPausedRecord(binding) || (binding != nil && binding.Status == pausesnap.StatusResuming) {
			out = &EvacuateItem{SandboxID: sandboxID, State: EvacuateSkipped, Reason: "pause_binding_active"}
			return nil
		}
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
				// Repair a status row left behind by a failed status update.
				if st != nil && strings.TrimSpace(st.HostID) != host {
					if err := sandboxstatus.UpdateHost(ctx, sandboxID, host, current.RestartPolicy); err != nil {
						return fmt.Errorf("repair status host: %w", err)
					}
				}
				out = &EvacuateItem{SandboxID: sandboxID, State: EvacuateSkipped, Reason: "already_moved"}
				return nil
			}
		} else if st != nil {
			// Status-only placement is trusted only with a dialable route.
			if host := strings.TrimSpace(st.HostID); host != "" && host != sourceNodeID {
				nodeIP := ""
				if n, ok := localcache.GetNode(host); ok && n != nil {
					nodeIP = n.IP
				}
				if err := verifyEvacuationTargetRoute(ctx, sandboxID, host, nodeIP); err != nil {
					return err
				}
				out = &EvacuateItem{SandboxID: sandboxID, State: EvacuateSkipped, Reason: "already_moved"}
				return nil
			}
		}

		// A previous attempt may have created the sandbox on a peer but failed
		// to record the move. Adopt that instance instead of creating another.
		if adopted, ok, aerr := adoptRunningPeer(ctx, sandboxID, sourceNodeID, current, existingHosts,
			releaseSourceVolumes, ignoredSandboxIDs, ignoredVolumes, restoreSource, snap); aerr != nil {
			return aerr
		} else if ok {
			out = adopted
			return nil
		}
		if refuseCreateReason != "" {
			out = &EvacuateItem{SandboxID: sandboxID, State: EvacuateSkipped, Reason: refuseCreateReason}
			return nil
		}

		// Read the route before Create so a failed read leaves no instance.
		prev, state := readEvacuationProxyRouteFn(ctx, sandboxID)
		if state != localcache.RouteReadFound && state != localcache.RouteReadGone {
			return fmt.Errorf("read prior proxy route for sandbox %s: inconclusive", sandboxID)
		}

		// A non-zero generation keeps the rebuilt rootfs name distinct from the source.
		gen := uuid.New().ID()
		if gen == 0 {
			gen = 1
		}
		req, err := buildEvacuationRequest(current, sandboxID, gen, snap)
		if err != nil {
			return err
		}
		if snap != nil && strings.TrimSpace(snap.SnapshotID) != "" {
			nodeID, nodeIP := sourceNodeID, strings.TrimSpace(spec.HostIP)
			if nodeID == "" {
				nodeID, nodeIP = nodeIP, ""
			}
			if evacuationSnapshotHooks == nil {
				return fmt.Errorf("reserve snapshot: snapshot hooks are not configured")
			}
			if err := evacuationSnapshotHooks.Reserve(ctx, snap.SnapshotID, sandboxID, nodeID, nodeIP); err != nil {
				return fmt.Errorf("reserve snapshot: %w", err)
			}
		}
		rsp := evacuateCreateFn(withEvacuationPriorRoute(withEvacuationReplay(ctx), sourceNodeID, prev, state), req)
		if rsp == nil || rsp.Ret == nil {
			return fmt.Errorf("create returned no result")
		}
		targetID := strings.TrimSpace(rsp.HostID)
		targetIP := strings.TrimSpace(rsp.HostIP)
		replay := false
		if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
			// A retry whose earlier attempt created the sandbox but failed to
			// commit must not create again; it only records the move.
			replay = rsp.Ret.RetCode == int(cubeleterrorcode.ErrorCode_PreConditionFailed) &&
				targetID != "" && targetIP != "" && targetID != sourceNodeID &&
				sandboxOnTarget(ctx, targetIP, sandboxID)
			if !replay {
				if rsp.CreateNotStarted && snap != nil && evacuationSnapshotHooks != nil {
					if derr := evacuationSnapshotHooks.ReleaseReservation(ctx, sandboxID,
						"evacuation create not started"); derr != nil {
						log.G(ctx).Warnf("evacuate %s: release snapshot reservation: %v", sandboxID, derr)
					}
				}
				return fmt.Errorf("create rejected: code=%d msg=%s", rsp.Ret.RetCode, rsp.Ret.RetMsg)
			}
		}
		if targetID == "" || targetIP == "" {
			return fmt.Errorf("create returned no placement")
		}
		if targetID == sourceNodeID {
			return fmt.Errorf("create landed on the source node; refusing to record the move")
		}
		if replay {
			if err := verifyEvacuationTargetRoute(ctx, sandboxID, targetID, targetIP); err != nil {
				return err
			}
			log.G(ctx).Infof("evacuate %s: create already exists on %s; committing the recorded move", sandboxID, targetID)
		}
		var sourceVolumes []string
		if releaseSourceVolumes {
			sourceVolumes = sandboxspec.VolumeIDs(current)
		}
		if err := commitSandboxMove(ctx, sandboxID, targetID, targetIP, current.RestartPolicy,
			sourceNodeID, sourceVolumes, ignoredSandboxIDs, ignoredVolumes); err != nil {
			return fmt.Errorf("commit move: %w", err)
		}
		if snap != nil && strings.TrimSpace(snap.SnapshotID) != "" && evacuationSnapshotHooks != nil {
			// Registers the runtime ref and drops the create pin.
			if err := evacuationSnapshotHooks.Register(ctx, snap.SnapshotID, sandboxID, targetID, targetIP); err != nil {
				log.G(ctx).Warnf("evacuate %s: register snapshot runtime ref: %v", sandboxID, err)
			}
		}
		// A successful create already published; the replay path did not, so publish.
		if replay {
			publishSandboxRouteInvalidateFn(ctx, sandboxID)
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

// buildEvacuationRequest replays the stored create request with a fresh rootfs
// generation.
func buildEvacuationRequest(
	original *types.CreateCubeSandboxReq, sandboxID string, gen uint32,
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
	// Strip per-invocation bindings and placement.
	for _, key := range []string{
		constants.CubeAnnotationRuntimeSnapshotID,
		constants.CubeAnnotationRuntimeSnapshotAttachedAt,
		constants.CubeAnnotationSnapshotRemoteUUIDs,
		constants.CubeAnnotationSnapshotCrossNode,
		constants.CubeAnnotationSnapshotAllowNonLocal,
		constants.CubeAnnotationPauseSnapshotID,
		constants.CubeAnnotationPauseAbortedSnapshotID,
		constants.CubeAnnotationDesiredSandboxID,
		constants.CubeAnnotationRootfsGeneration,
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
		// Template fallback cold-boots rootfs only; S3 templates keep locality.
		req.Annotations[constants.CubeAnnotationRestoreRootfsOnly] = "true"
		backend := strings.TrimSpace(req.Backend)
		if backend == "" {
			backend = strings.TrimSpace(req.Annotations[constants.CubeAnnotationStorageBackend])
		}
		if !constants.IsS3Backend(backend) {
			req.Annotations[constants.CubeAnnotationSnapshotAllowNonLocal] = "true"
		}
	}

	if gen == 0 {
		gen = 1
	}
	req.Annotations[constants.CubeAnnotationDesiredSandboxID] = sandboxID
	req.Annotations[constants.CubeAnnotationRootfsGeneration] = strconv.FormatUint(uint64(gen), 10)
	return req, nil
}

// Restore sources recorded on the plan.
const (
	restoreSourceSnapshot = "snapshot"
	restoreSourceTemplate = "template"
)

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

// applyEvacuationSnapshot points the replayed create at one snapshot.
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
