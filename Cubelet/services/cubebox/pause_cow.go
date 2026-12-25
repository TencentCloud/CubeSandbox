// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/containerd/containerd/api/services/tasks/v1"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/capability"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

type pauseSnapshotConfig struct {
	DestinationURL string  `json:"destination_url"`
	MemoryVolURL   *string `json:"memory_vol_url,omitempty"`
	// SnapshotType is the same wire value CommitSandbox passes to
	// cube-runtime (--snapshot-type): soft-dirty, incremental, sparse-full, or full.
	SnapshotType string `json:"snapshot_type,omitempty"`
}

type pauseStageTimings struct {
	SnapshotID          string  `json:"snapshot_id"`
	SandboxID           string  `json:"sandbox_id"`
	Backend             string  `json:"backend"`
	SetupMS             float64 `json:"setup_ms"`
	MemoryCloneMS       float64 `json:"memory_clone_ms"`
	LayoutPrepareMS     float64 `json:"layout_prepare_ms"`
	PrepareWallMS       float64 `json:"prepare_wall_ms"`
	PreStopTaskMS       float64 `json:"pre_stop_task_ms"`
	VMMPauseWriteSyncMS float64 `json:"vmm_pause_write_sync_ms"`
	RootfsCloneMS       float64 `json:"rootfs_clone_ms"`
	SpecWriteMS         float64 `json:"spec_write_ms"`
	RootfsSpecWallMS    float64 `json:"rootfs_spec_wall_ms"`
	MemoryFreezeMS      float64 `json:"memory_freeze_ms"`
	PackageFinalizeMS   float64 `json:"package_finalize_ms"`
	DestroyLiveMS       float64 `json:"destroy_live_ms"`
	CubeletTotalMS      float64 `json:"cubelet_total_ms"`
	RecordedAt          string  `json:"recorded_at"`
}

func durationMS(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000
}

// persistPauseStageTimings writes experiment diagnostics only when explicitly
// enabled. Keep it off the snapshot package: timing collection must neither
// add JuiceFS writes nor affect remote-ready accounting.
func persistPauseStageTimings(timingDir string, timings *pauseStageTimings) error {
	timingDir = strings.TrimSpace(timingDir)
	if timingDir == "" || timings == nil {
		return nil
	}
	if err := os.MkdirAll(timingDir, 0o755); err != nil {
		return err
	}
	body, err := json.MarshalIndent(timings, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(timingDir, timings.SnapshotID+".json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func newPauseSnapshotConfig(dest, memURL, snapshotType string) pauseSnapshotConfig {
	cfg := pauseSnapshotConfig{
		DestinationURL: dest,
		SnapshotType:   normalizeSnapshotType(snapshotType),
	}
	if memURL != "" {
		cfg.MemoryVolURL = &memURL
	}
	return cfg
}

// resolvePauseSnapshotID requires Master-allocated snap-* id (same format as
// normal Commit snapshots). Distinction is catalog Kind + Master DB type.
func resolvePauseSnapshotID(req *cubebox.UpdateCubeSandboxRequest) (string, error) {
	if req == nil {
		return "", errors.New("nil pause request")
	}
	ann := req.GetAnnotations()
	snapID := strings.TrimSpace(ann[constants.MasterAnnotationPauseSnapshotID])
	if snapID == "" {
		snapID = strings.TrimSpace(ann[constants.MasterAnnotationRuntimeSnapshotID])
	}
	if snapID == "" {
		return "", errors.New("pause requires Master-allocated snapshot id (cube.master.pause.snapshot.id)")
	}
	if err := pathutil.ValidateSafeID(snapID); err != nil {
		return "", fmt.Errorf("invalid pause snapshot id: %w", err)
	}
	if !strings.HasPrefix(snapID, "snap-") {
		return "", fmt.Errorf("pause snapshot id %q must use snap- prefix", snapID)
	}
	return snapID, nil
}

// stampPauseSnapshotID records the in-progress pause snap on the CubeBox so
// Destroy of an unknown / failed-pause sandbox can GC half-finished CoW
// objects even when catalog.json was never written.
func stampPauseSnapshotID(sb *cubeboxstore.CubeBox, snapID string) {
	snapID = strings.TrimSpace(snapID)
	if sb == nil || snapID == "" {
		return
	}
	sb.AddLabels(map[string]string{constants.MasterAnnotationPauseSnapshotID: snapID})
	sb.AddAnnotations(map[string]string{constants.MasterAnnotationPauseSnapshotID: snapID})
}

func stampedPauseSnapshotID(sb *cubeboxstore.CubeBox) string {
	if sb == nil {
		return ""
	}
	sb.MetaLock.Lock()
	defer sb.MetaLock.Unlock()
	if id := strings.TrimSpace(sb.Labels[constants.MasterAnnotationPauseSnapshotID]); id != "" {
		return id
	}
	return strings.TrimSpace(sb.Annotations[constants.MasterAnnotationPauseSnapshotID])
}

// restorePauseSnapshotStamp rolls the pause.snapshot.id stamp back after a
// pre-freeze busy reject so the CubeBox still names the live restore base
// (prevLiveSnap). An empty prevLiveSnap clears the stamp entirely.
func restorePauseSnapshotStamp(sb *cubeboxstore.CubeBox, prevLiveSnap string) {
	if sb == nil {
		return
	}
	prevLiveSnap = strings.TrimSpace(prevLiveSnap)
	if prevLiveSnap != "" {
		stampPauseSnapshotID(sb, prevLiveSnap)
		return
	}
	clearPauseSnapshotStamp(sb)
}

func clearPauseSnapshotStamp(sb *cubeboxstore.CubeBox) {
	clearCubeBoxMetaKey(sb, constants.MasterAnnotationPauseSnapshotID)
}

// stampAbortedPauseSnapshotID records a busy-reject pause attempt whose CoW
// cleanup failed, so Destroy can still GC tpl-<snapID>-memory after the live
// pause.snapshot.id stamp is rolled back to the restore base.
func stampAbortedPauseSnapshotID(sb *cubeboxstore.CubeBox, snapID string) {
	snapID = strings.TrimSpace(snapID)
	if sb == nil || snapID == "" {
		return
	}
	sb.AddLabels(map[string]string{constants.MasterAnnotationPauseAbortedSnapshotID: snapID})
	sb.AddAnnotations(map[string]string{constants.MasterAnnotationPauseAbortedSnapshotID: snapID})
}

func clearAbortedPauseSnapshotStamp(sb *cubeboxstore.CubeBox) {
	clearCubeBoxMetaKey(sb, constants.MasterAnnotationPauseAbortedSnapshotID)
}

func abortedPauseSnapshotID(sb *cubeboxstore.CubeBox) string {
	if sb == nil {
		return ""
	}
	if id := strings.TrimSpace(sb.Labels[constants.MasterAnnotationPauseAbortedSnapshotID]); id != "" {
		return id
	}
	return strings.TrimSpace(sb.Annotations[constants.MasterAnnotationPauseAbortedSnapshotID])
}

func clearCubeBoxMetaKey(sb *cubeboxstore.CubeBox, key string) {
	if sb == nil || key == "" {
		return
	}
	sb.MetaLock.Lock()
	defer sb.MetaLock.Unlock()
	if sb.Labels != nil {
		next := make(map[string]string, len(sb.Labels))
		for k, v := range sb.Labels {
			if k == key {
				continue
			}
			next[k] = v
		}
		sb.Labels = next
	}
	if sb.Annotations != nil {
		next := make(map[string]string, len(sb.Annotations))
		for k, v := range sb.Annotations {
			if k == key {
				continue
			}
			next[k] = v
		}
		sb.Annotations = next
	}
}

func (s *service) listCubeboxes() []*cubeboxstore.CubeBox {
	if listCubeboxesForTest != nil {
		return listCubeboxesForTest()
	}
	if s == nil || s.cubeboxMgr == nil || s.cubeboxMgr.cubeboxManger == nil {
		return nil
	}
	return s.cubeboxMgr.cubeboxManger.List()
}

// listCubeboxesForTest, when set, replaces the live CubeBox list so
// cleanupTemplate keep/GC tests can run without a cubebox manager.
var listCubeboxesForTest func() []*cubeboxstore.CubeBox

// rejectUserCubeMasterLabel drops Create Labels that only Cubelet may
// stamp after Resume / Pause. Master strips the same keys; this is the
// Cubelet-side guard for cubecli-direct Create.
func rejectUserCubeMasterLabel(key string) bool {
	switch strings.TrimSpace(key) {
	case constants.MasterAnnotationPauseSnapshotID,
		constants.MasterAnnotationPauseAbortedSnapshotID,
		constants.MasterAnnotationLaunchMemorySnapshotID,
		constants.MasterAnnotationRuntimeRestoreSnapshotID,
		constants.MasterAnnotationRuntimeRestoreSnapshotGen,
		constants.MasterAnnotationRuntimeRestoreSnapshotAttachedAt:
		return true
	default:
		return false
	}
}

func stripUserCubeMasterLabels(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		if rejectUserCubeMasterLabel(k) {
			continue
		}
		out[k] = v
	}
	return out
}

// keepLivePausePackage is true when Master's Resume-time CleanupTemplate
// must leave this pause catalog on disk: Resume mmaps the package file.
// PAUSED / EXITED / UNKNOWN do not hold a live restore, so DelPaused
// and leftover GC still delete.
//
// Only Cubelet-stamped Labels count (not user Create annotations or
// Labels). Pin by restore-base, not pause id: Pause overwrites the pause
// id before the overlay finishes, while restore-base still names the
// previous package. A forged pause-id Label therefore cannot pin another
// tenant's catalog. cleanupTemplate also requires catalog
// Kind=pause_snapshot so a forged label cannot pin a template or
// customer snap.
func keepLivePausePackage(boxes []*cubeboxstore.CubeBox, snapID string) bool {
	snapID = strings.TrimSpace(snapID)
	if snapID == "" {
		return false
	}
	for _, sb := range boxes {
		if sandboxHoldsLivePausePackage(sb, snapID) {
			return true
		}
	}
	return false
}

func sandboxHoldsLivePausePackage(sb *cubeboxstore.CubeBox, snapID string) bool {
	if sb == nil || !sandboxLiveForPauseKeep(sb) {
		return false
	}
	return sb.RestoreBaseID() == snapID
}

func sandboxLiveForPauseKeep(sb *cubeboxstore.CubeBox) bool {
	st := sb.GetStatus()
	if st == nil {
		return false
	}
	switch st.Get().State() {
	case cubebox.ContainerState_CONTAINER_CREATED,
		cubebox.ContainerState_CONTAINER_RUNNING,
		cubebox.ContainerState_CONTAINER_PAUSING:
		return true
	default:
		return false
	}
}

func cubeBoxLabel(sb *cubeboxstore.CubeBox, key string) string {
	if sb == nil || key == "" {
		return ""
	}
	sb.MetaLock.Lock()
	defer sb.MetaLock.Unlock()
	if sb.Labels == nil {
		return ""
	}
	return strings.TrimSpace(sb.Labels[key])
}

func isPauseSnapshotCatalogKind(kind string) bool {
	return strings.EqualFold(strings.TrimSpace(kind), storage.CatalogKindPauseSnapshot)
}

// shouldKeepLivePausePackage is the CleanupTemplate keep gate: Master's
// Resume-time RPC (honorLive=true) no-ops while a live sandbox still
// restores from this pause catalog. Cubelet's next-Pause / Destroy GC
// passes honorLive=false and still deletes.
func shouldKeepLivePausePackage(honorLive bool, boxes []*cubeboxstore.CubeBox, snapID, catalogKind string) bool {
	return honorLive && keepLivePausePackage(boxes, snapID) && isPauseSnapshotCatalogKind(catalogKind)
}

func catalogKindForKeep(entry *storage.SnapshotCatalogEntry) string {
	if entry == nil {
		return ""
	}
	return entry.Kind
}

// replacedLivePauseSnapshotID is the pause snap Resume left as live. After a
// new Pause succeeds, Cubelet CleanupTemplate's it (keep_tombstone already
// tore down the running overlay). Empty on the first Pause from a template.
// Resume keeps that package on disk so this Pause can incremental-
// overlay onto it; this GC is what finally removes it.
func replacedLivePauseSnapshotID(prev, newID string) string {
	prev = strings.TrimSpace(prev)
	newID = strings.TrimSpace(newID)
	if prev == "" || prev == newID {
		return ""
	}
	return prev
}

// Runtime and storage boundaries for pause failure-path regression tests.
var (
	pauseSnapshotSpec      = (*service).getCubeboxSnapshotSpec
	pauseSnapshotLayout    = prepareSnapshotWorkLayout
	pauseSnapshotRootfs    = storage.GetSandboxRootfsFor
	pauseSnapshotMemory    = preparePauseMemoryArtifact
	pausePrepareMetadata   = snapshotWorkLayout.prepareWork
	pauseCleanupObjects    = cleanupCowSnapshotObjectsOn
	pauseCommitRootfs      = storage.CommitPauseRootfsFor
	pauseDeactivateObjects = deactivateCowSnapshotObjectsOn
	pauseDestroyLive       = (*service).destroyLiveAfterPause
	pauseReapShim          = (*service).reapShimAfterPauseFailure
)

// updateWithPauseCow pauses a running sandbox into a CubeCow-backed catalog
// snapshot (same layout as CommitSandbox), packs sandbox_spec.json beside the
// snapshot files, asks the shim to exit, then fully destroys the live sandbox.
// Master only keeps sandboxID↔snapshotID; recreate meta travels with the snap.
func (s *service) updateWithPauseCow(
	ctx context.Context,
	req *cubebox.UpdateCubeSandboxRequest,
	sb *cubeboxstore.CubeBox,
) (*cubebox.UpdateCubeSandboxResponse, error) {
	pauseStarted := time.Now()
	rsp := &cubebox.UpdateCubeSandboxResponse{
		RequestID: req.RequestID,
		Ret:       &errorcode.Ret{RetCode: errorcode.ErrorCode_Success},
	}
	stepLog := log.G(ctx).WithFields(CubeLog.Fields{
		"step":      "pauseCow",
		"sandboxID": req.SandboxID,
	})

	pt := newPauseTrace(ctx, req.SandboxID, rsp)
	defer pt.finish()

	ctx = pt.enterPrepare()

	snapID, err := resolvePauseSnapshotID(req)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	backend, err := storageBackendFromAnnotations(req.GetAnnotations())
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	stepLog = stepLog.WithFields(CubeLog.Fields{"backend": backend})
	stageTimings := &pauseStageTimings{
		SnapshotID: snapID,
		SandboxID:  req.SandboxID,
		Backend:    backend,
	}
	prevLiveSnap := stampedPauseSnapshotID(sb)
	stampLaunchMemoryAncestorOnce(sb, resolveLaunchAncestorSnapshotID(sb))
	stampPauseSnapshotID(sb, snapID)
	_ = s.cubeboxMgr.cubeboxManger.SyncByID(ctx, sb.ID)

	// Pause allows host-mount / host_dir / plugin_volume (same host path is
	// re-bound on Resume). User snapshot CommitSandbox still rejects those
	// via validateCommitSandboxTarget.
	rootVolumeName, err := validatePauseSandboxTarget(sb)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	// Probes would see a frozen guest as dead and restart it mid-pause.
	// A failed pause resumes them; a successful pause leaves them stopped
	// until Resume creates the sandbox again.
	suspended := false
	if s.restarts != nil {
		suspended = s.restarts.Suspend(req.SandboxID)
	}
	defer func() {
		if suspended && !ret.IsSuccessCode(rsp.Ret.RetCode) {
			s.restarts.Resume(req.SandboxID)
		}
	}()

	// Cheap exec preflight before layout / memory clone / preStop. Open exec
	// sessions make PauseToSnapshot fail with the same busy wording. Avoid
	// redoing JuiceFS clone work on each retry while a session is still open.
	// Skip the preflight when the shim declares it does not route the action.
	shimCaps := s.shimCapabilitiesForPause(ctx, sb)
	if shimSupportsCheckPauseAllowed(shimCaps) {
		if busyErr := s.preflightPauseNotBusy(ctx, sb); busyErr != nil {
			if isPauseBusyReject(busyErr.Error()) {
				restorePauseSnapshotStamp(sb, prevLiveSnap)
				_ = s.cubeboxMgr.cubeboxManger.SyncByID(ctx, sb.ID)
				rsp.Ret.RetCode = errorcode.ErrorCode_TaskPauseFailed
				rsp.Ret.RetMsg = busyErr.Error()
				return rsp, nil
			}
			stepLog.Warnf("CheckPauseAllowed preflight unavailable; continuing to PauseToSnapshot: %v", busyErr)
		}
	}

	spec, err := pauseSnapshotSpec(s, ctx, req.SandboxID)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to get cubebox spec: %v", err)
		return rsp, nil
	}
	var resourceSpec ResourceSpec
	if err := json.Unmarshal(spec.Resource, &resourceSpec); err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to parse resource spec: %v", err)
		return rsp, nil
	}
	if resourceSpec.CPU <= 0 || resourceSpec.Memory <= 0 {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = fmt.Sprintf("invalid resource spec: cpu=%d, memory=%d", resourceSpec.CPU, resourceSpec.Memory)
		return rsp, nil
	}

	specDir := fmt.Sprintf("%dC%dM", resourceSpec.CPU, resourceSpec.Memory)
	layout, err := pauseSnapshotLayout(backend, storage.SnapshotKindPause, snapID, "", specDir)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = fmt.Sprintf("invalid pause snapshot path: %v", err)
		return rsp, nil
	}
	snapshotPath := layout.Home

	memorySizeBytes := snapshotMemorySizeBytes(resourceSpec.Memory)
	// Resolve live rootfs now; CommitRootfs runs *after* PauseToSnapshot so the
	// disk snapshot matches the frozen memory (guest cannot write after pause).
	sourceRootfs, err := pauseSnapshotRootfs(ctx, backend, req.SandboxID, rootVolumeName)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = fmt.Sprintf("failed to resolve sandbox rootfs: %v", err)
		return rsp, nil
	}

	// Metadata layout creation and the memory base clone touch independent
	// objects. Run them together so JuiceFS metadata latency is paid once on
	// the pause critical path.
	cleanupPreparedLayout := func(cleanupCtx context.Context) {
		layout.discardTmpDir()
	}
	stageTimings.SetupMS = durationMS(time.Since(pauseStarted))
	prepareStarted := time.Now()
	layout.discardTmpDir()
	type layoutPrepareResult struct {
		err      error
		duration time.Duration
	}
	layoutReady := make(chan layoutPrepareResult, 1)
	go func() {
		start := time.Now()
		layoutReady <- layoutPrepareResult{err: pausePrepareMetadata(layout, ctx), duration: time.Since(start)}
	}()

	// Own volume if this sandbox has one; otherwise the start template/snapshot.
	memoryCloneStarted := time.Now()
	memoryObject, snapshotType, err := pauseSnapshotMemory(ctx, stepLog, sb, snapID, prevLiveSnap, memorySizeBytes, backend)
	stageTimings.MemoryCloneMS = durationMS(time.Since(memoryCloneStarted))
	layoutResult := <-layoutReady
	layoutErr := layoutResult.err
	stageTimings.LayoutPrepareMS = durationMS(layoutResult.duration)
	stageTimings.PrepareWallMS = durationMS(time.Since(prepareStarted))
	if err != nil {
		cleanupPreparedLayout(ctx)
		if errors.Is(err, storage.ErrCowObjectAlreadyExists) {
			rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
			rsp.Ret.RetMsg = fmt.Sprintf("pause memory object already exists: %v", err)
			return rsp, nil
		}
		// cubecow may have left a partial tpl-<snapID>-memory after ENOSPC.
		s.bestEffortCleanupPauseSnapshot(ctx, req.RequestID, snapID, backend)
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to prepare pause memory artifact: %v", err)
		return rsp, nil
	}
	if err := validateSnapshotMemoryObject(memoryObject, memorySizeBytes); err != nil {
		cleanupPreparedLayout(ctx)
		pauseCleanupObjects(ctx, stepLog, backend, memoryObject, nil)
		s.bestEffortCleanupPauseSnapshot(ctx, req.RequestID, snapID, backend)
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}

	var rootfsObject *storage.CowSnapshotObject
	cleanupArtifacts := func(base context.Context) bool {
		c := pt.detach(base)
		cleanupPreparedLayout(c)
		objectsOK := pauseCleanupObjects(c, stepLog, backend, memoryObject, rootfsObject)
		catalogOK := s.bestEffortCleanupPauseSnapshot(c, req.RequestID, snapID, backend)
		return objectsOK && catalogOK
	}

	if layoutErr != nil {
		cleanupArtifacts(ctx)
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to create pause snapshot dir: %v", layoutErr)
		return rsp, nil
	}

	// Capture recreate payload before PauseToSnapshot. Shim recreate_dir wipes
	// the destination, so sandbox_spec.json is written after the shim returns.
	pauseSpec := buildPauseSandboxSpec(sb, req.RequestID)

	ns := sb.Namespace
	if ns == "" {
		ns = namespaces.Default
	}
	ctx = namespaces.WithNamespace(ctx, ns)
	ctx = constants.WithPreStopType(ctx, constants.PreStopTypePause)
	ctx = addPauseResumeMetaData(ctx, req)
	preStopTaskStarted := time.Now()

	// Detach from the Master RPC deadline: if the client times out, Cubelet must
	// still finish PauseToSnapshot + keep_tombstone Destroy. Budget covers both
	// under Master pauseCubeletRPCTimeout (120s); Destroy itself is still capped
	// by destroy_dead_line (60s).
	const pauseCowWorkTimeout = 120 * time.Second
	workCtx, workCancel := context.WithTimeout(context.WithoutCancel(ctx), pauseCowWorkTimeout)
	defer workCancel()

	failPause := func(code errorcode.ErrorCode, msg string) (*cubebox.UpdateCubeSandboxResponse, error) {
		cleanupArtifacts(ctx)
		markLocalPauseFailed(sb, errors.New(msg))
		_ = s.cubeboxMgr.cubeboxManger.SyncByID(workCtx, sb.ID)
		rsp.Ret.RetCode = code
		rsp.Ret.RetMsg = msg
		return rsp, nil
	}

	for _, c := range sb.AllContainers() {
		if c.Status != nil {
			c.Status.Update(func(status cubeboxstore.Status) (cubeboxstore.Status, error) {
				status.PausingAt = time.Now().UnixNano()
				// Entering pause lifecycle: never advertise EXITED from a prior
				// FinishedAt while PausingAt is set (State prefers PausingAt).
				status.FinishedAt = 0
				status.Unknown = false
				status.ExitUnobserved = false
				status.Reason = ""
				status.Message = ""
				return status, nil
			})
		}
	}
	for _, c := range sb.All() {
		doPreStop(workCtx, c)
	}
	doPreStop(workCtx, sb.FirstContainer())

	task, err := sb.FirstContainer().Container.Task(workCtx, nil)
	if err != nil {
		return failPause(errorcode.ErrorCode_TaskPauseFailed, err.Error())
	}
	stageTimings.PreStopTaskMS = durationMS(time.Since(preStopTaskStarted))

	// memoryObject is already a clone of the restore base for incremental
	// snapshots. Write the dirty memory ranges directly into that complete
	// destination on JuiceFS. The VMM coalesces FUSE writes into aligned
	// windows, and the file sync drains them to JuiceFS staging before Update
	// returns. Object-store upload remains asynchronous.
	memURL := snapshotMemoryVolURL(memoryObject.DevPath)
	pauseCfg := newPauseSnapshotConfig(
		layout.MetaWork,
		memURL,
		snapshotType,
	)
	cfgJSON, err := json.Marshal(pauseCfg)
	if err != nil {
		return failPause(errorcode.ErrorCode_Unknown, fmt.Sprintf("marshal pause snapshot config: %v", err))
	}

	stepLog.Infof("Pause capture destination=%s memory_vol=%s snapID=%s snapshot_type=%s two_phase_supported=%v",
		layout.MetaWork, memURL, snapID, pauseCfg.SnapshotType, shimSupportsPauseTwoPhase(shimCaps))
	captureCtx := pt.enterCapture(workCtx)
	vmmPauseStarted := time.Now()
	twoPhase := false
	if shimSupportsPauseTwoPhase(shimCaps) {
		captureCfgJSON, marshalErr := json.Marshal(frozenSnapshotConfig{
			SnapshotID:     snapID,
			DestinationURL: layout.MetaWork,
			MemoryVolURL:   memURL,
			SnapshotType:   pauseCfg.SnapshotType,
		})
		if marshalErr != nil {
			return failPause(errorcode.ErrorCode_Unknown, fmt.Sprintf("marshal pause capture config: %v", marshalErr))
		}
		err = task.Update(captureCtx, containerd.WithAnnotations(map[string]string{
			shimUpdateActionAnnotation: shimUpdatePauseCaptureAction,
			shimSnapshotCaptureConfig:  string(captureCfgJSON),
		}))
		switch {
		case err == nil:
			twoPhase = true
		case isPauseUnknownActionError(err, shimUpdatePauseCaptureAction):
			stepLog.Infof("shim does not support %s; falling back to %s: %v",
				shimUpdatePauseCaptureAction, shimUpdatePauseToSnapshotAction, err)
		default:
			cleanupOK := cleanupArtifacts(ctx)
			// In two-phase PauseCapture, pre-freeze rejections (busy, already frozen,
			// invalid dir) and capture errors where the shim resumed the VM leave the
			// live guest RUNNING. Verify via SnapshotResume (which is a no-op when
			// Idle and resumes if capture timed out mid-freeze) before marking failed.
			rolledBack := isPauseBusyReject(err.Error())
			if !rolledBack && !isUnrecoverablePauseCaptureError(err) {
				if resumeErr := s.resumeSnapshotWithShim(workCtx, sb, snapID); resumeErr == nil {
					rolledBack = true
				}
			}
			if rolledBack {
				applyPauseBusyRejectLocalState(sb, prevLiveSnap, snapID, cleanupOK)
				if !isPauseBusyReject(err.Error()) {
					if rsp.ExtInfo == nil {
						rsp.ExtInfo = map[string][]byte{}
					}
					rsp.ExtInfo[cubebox.ExtPauseRolledBack] = []byte("true")
				}
			} else {
				pauseReapShim(s, workCtx, sb)
				markLocalPauseFailed(sb, err)
			}
			_ = s.cubeboxMgr.cubeboxManger.SyncByID(workCtx, sb.ID)
			rsp.Ret.RetCode = errorcode.ErrorCode_TaskPauseFailed
			rsp.Ret.RetMsg = err.Error()
			return rsp, nil
		}
	}
	if !twoPhase {
		// Legacy shim path: PauseToSnapshot tears down the MicroVM before returning.
		// Shim returns Update OK and stays alive (Paused). Any error is Pause
		// failure — do not treat ttrpc closed as success (shim no longer self-exits
		// on PauseToSnapshot). Cubelet reaps the shim via keep_tombstone Delete below.
		if err := task.Update(captureCtx, containerd.WithAnnotations(map[string]string{
			shimUpdateActionAnnotation:        shimUpdatePauseToSnapshotAction,
			shimUpdatePauseSnapshotAnnotation: string(cfgJSON),
		})); err != nil {
			cleanupOK := cleanupArtifacts(ctx)
			// Shim rejects Pause while exec sessions are open *before* freezing
			// the VM. That is retryable: clear the in-flight PausingAt markers,
			// restore the previous pause.snapshot.id stamp (so lineage/GC still
			// name the live restore base), and leave the sandbox RUNNING.
			if isPauseBusyReject(err.Error()) {
				applyPauseBusyRejectLocalState(sb, prevLiveSnap, snapID, cleanupOK)
			} else {
				markLocalPauseFailed(sb, err)
			}
			_ = s.cubeboxMgr.cubeboxManger.SyncByID(workCtx, sb.ID)
			rsp.Ret.RetCode = errorcode.ErrorCode_TaskPauseFailed
			rsp.Ret.RetMsg = err.Error()
			return rsp, nil
		}
	}
	stageTimings.VMMPauseWriteSyncMS = durationMS(time.Since(vmmPauseStarted))

	// Post-freeze failure handler:
	// - In two-phase mode, the live VM is still paused and resumable: clean up
	//   partial snapshot artifacts, resume the VM via SnapshotResume, and return
	//   ExtPauseRolledBack="true" so the sandbox continues RUNNING with zero data loss.
	// - In legacy PauseToSnapshot mode (or if SnapshotResume fails), the VM is
	//   unrecoverable: mark PauseFailed and reap the shim so it is not leaked.
	commitCtx, commitCancel := context.WithCancel(workCtx)
	defer commitCancel()
	var lease *snapshotFreezeLease
	if twoPhase {
		lease = s.startSnapshotLeaseRenewal(workCtx, sb, snapID, commitCancel)
		defer func() {
			_ = lease.Stop()
		}()
	}
	failPostFreeze := func(code errorcode.ErrorCode, msg string, removePublished bool) (*cubebox.UpdateCubeSandboxResponse, error) {
		if lease != nil {
			_ = lease.Stop()
		}
		if removePublished {
			_ = os.RemoveAll(snapshotPath) // NOCC:Path Traversal()
		}
		cleanupOK := cleanupArtifacts(ctx)
		if twoPhase {
			if resumeErr := s.resumeSnapshotWithShim(workCtx, sb, snapID); resumeErr == nil {
				stepLog.Warnf("post-freeze pause failure (%s); resumed live VM cleanly for sandbox %s", msg, sb.ID)
				applyPauseBusyRejectLocalState(sb, prevLiveSnap, snapID, cleanupOK)
				_ = s.cubeboxMgr.cubeboxManger.SyncByID(workCtx, sb.ID)
				if rsp.ExtInfo == nil {
					rsp.ExtInfo = map[string][]byte{}
				}
				rsp.ExtInfo[cubebox.ExtPauseRolledBack] = []byte("true")
				rsp.Ret.RetCode = code
				rsp.Ret.RetMsg = msg
				return rsp, nil
			} else {
				stepLog.Errorf("post-freeze pause rollback resume failed for sandbox %s: %v (original error: %s)", sb.ID, resumeErr, msg)
				msg = fmt.Sprintf("%s (rollback resume failed: %v)", msg, resumeErr)
			}
		}
		// Reap while PausingAt is still set so any synchronous TaskExit is ignored.
		pauseReapShim(s, workCtx, sb)
		markLocalPauseFailed(sb, errors.New(msg))
		_ = s.cubeboxMgr.cubeboxManger.SyncByID(workCtx, sb.ID)
		rsp.Ret.RetCode = code
		rsp.Ret.RetMsg = msg
		return rsp, nil
	}

	// Disk after memory freeze: live rootfs volume is still present until
	// keep_tombstone Destroy.
	workCtx = pt.enterPublish(workCtx)
	commitCtx = pt.detach(commitCtx)
	type rootfsCommitResult struct {
		object   *storage.CowSnapshotObject
		err      error
		duration time.Duration
	}
	rootfsSpecStarted := time.Now()
	rootfsReady := make(chan rootfsCommitResult, 1)
	go func() {
		start := time.Now()
		object, commitErr := pauseCommitRootfs(commitCtx, backend, sourceRootfs, snapID)
		rootfsReady <- rootfsCommitResult{object: object, err: commitErr, duration: time.Since(start)}
	}()
	specWriteStarted := time.Now()
	specErr := writePauseSandboxSpec(layout.MetaWork, pauseSpec)
	if specErr == nil {
		specErr = recordWritableLayer(layout.MetaWork, effectiveSandboxWritableLayer(sb))
	}
	stageTimings.SpecWriteMS = durationMS(time.Since(specWriteStarted))
	// Match CommitSandbox: after the guest is frozen, rootfs cloning and
	// flushing the independent cubestor memory device cache can run together.
	// Hybrid keeps the memory device attached (with its page-cache pin) so a
	// same-node Resume hits a warm page cache; cross-node Resume detaches the
	// origin device asynchronously during tombstone cleanup.
	// Always join rootfs before handling errors so cleanup cannot race it.
	memoryFreezeStarted := time.Now()
	var (
		memoryDeactivateStarted bool
		memoryDeactivateErr     error
	)
	if storage.IsCubestorBackend(backend) {
		memoryDeactivateStarted = true
		memoryDeactivateErr = storage.FlushObjectCacheFor(
			commitCtx, backend, memoryObject.Name, memoryObject.Kind,
		)
	}
	stageTimings.MemoryFreezeMS = durationMS(time.Since(memoryFreezeStarted))
	rootfsResult := <-rootfsReady
	stageTimings.RootfsCloneMS = durationMS(rootfsResult.duration)
	stageTimings.RootfsSpecWallMS = durationMS(time.Since(rootfsSpecStarted))
	rootfsObject, err = rootfsResult.object, rootfsResult.err
	if err != nil {
		if errors.Is(err, storage.ErrCowObjectAlreadyExists) {
			return failPostFreeze(errorcode.ErrorCode_PreConditionFailed,
				fmt.Sprintf("pause rootfs already exists: %v", err), false)
		}
		return failPostFreeze(errorcode.ErrorCode_Unknown,
			fmt.Sprintf("failed to create pause rootfs snapshot: %v", err), false)
	}

	if memoryDeactivateErr != nil {
		return failPostFreeze(errorcode.ErrorCode_Unknown, fmt.Sprintf("failed to freeze pause memory: %v", memoryDeactivateErr), false)
	}
	if specErr != nil {
		return failPostFreeze(errorcode.ErrorCode_Unknown, fmt.Sprintf("failed to write pause sandbox_spec: %v", specErr), false)
	}
	packageFinalizeStarted := time.Now()
	// Do not write memory.dev — restore uses catalog vol name + ResolveDevPath.
	memoryToDeactivate := memoryObject
	if memoryDeactivateStarted {
		memoryToDeactivate = nil // already drained; unsupported backends use the fallback
	}
	if err := pauseDeactivateObjects(commitCtx, stepLog, backend, memoryToDeactivate, rootfsObject); err != nil {
		return failPostFreeze(errorcode.ErrorCode_Unknown, fmt.Sprintf("failed to deactivate pause snapshot objects: %v", err), false)
	}
	if err := layout.publish(); err != nil {
		return failPostFreeze(errorcode.ErrorCode_Unknown, fmt.Sprintf("failed to move pause snapshot: %v", err), false)
	}
	if err := storage.EnsureShimSpecDirLink(layout.Home, specDir); err != nil {
		return failPostFreeze(errorcode.ErrorCode_Unknown, fmt.Sprintf("failed to expose shim spec dir: %v", err), true)
	}

	if err := storage.WriteSnapshotCatalogFor(backend, buildPauseSnapshotCatalogEntry(
		sb, backend, snapID, specDir, layout, rootfsObject, memoryObject,
	)); err != nil {
		// catalog.json is required for Resume / List / cross-node; do not mark
		// PAUSED without it (sandbox_spec already fails hard above).
		return failPostFreeze(errorcode.ErrorCode_Unknown,
			fmt.Sprintf("failed to persist pause snapshot catalog for %s: %v", snapID, err), true)
	}

	if twoPhase {
		if leaseErr := lease.Stop(); leaseErr != nil {
			return failPostFreeze(errorcode.ErrorCode_Unknown,
				fmt.Sprintf("pause freeze lease lost before commit: %v", leaseErr), true)
		}
		if commitErr := task.Update(workCtx, containerd.WithAnnotations(map[string]string{
			shimUpdateActionAnnotation: shimUpdatePauseCommitAction,
			shimSnapshotIDAnnotation:   snapID,
		})); commitErr != nil {
			// If the freeze lease expired before commit touched the VM, the shim
			// already resumed the guest: discard the inconsistent snapshot and
			// report rolled-back RUNNING state.
			if isPauseCommitLeaseExpired(commitErr) {
				_ = os.RemoveAll(snapshotPath) // NOCC:Path Traversal()
				cleanupOK := cleanupArtifacts(ctx)
				applyPauseBusyRejectLocalState(sb, prevLiveSnap, snapID, cleanupOK)
				_ = s.cubeboxMgr.cubeboxManger.SyncByID(workCtx, sb.ID)
				if rsp.ExtInfo == nil {
					rsp.ExtInfo = map[string][]byte{}
				}
				rsp.ExtInfo[cubebox.ExtPauseRolledBack] = []byte("true")
				rsp.Ret.RetCode = errorcode.ErrorCode_TaskPauseFailed
				rsp.Ret.RetMsg = fmt.Sprintf("commit pause snapshot: %v", commitErr)
				return rsp, nil
			}
			// Snapshot is already published and cataloged on disk; do not wipe it.
			pauseReapShim(s, workCtx, sb)
			markLocalPauseFailed(sb, commitErr)
			_ = s.cubeboxMgr.cubeboxManger.SyncByID(workCtx, sb.ID)
			rsp.Ret.RetCode = errorcode.ErrorCode_TaskPauseFailed
			rsp.Ret.RetMsg = fmt.Sprintf("commit pause snapshot: %v", commitErr)
			return rsp, nil
		}
	}
	if s.idle != nil {
		s.idle.Disarm(sb)
	}
	// Mark PAUSED before keep_tombstone Destroy so the destroy path takes the
	// IsPaused branch (task Delete reaps the still-living shim). Pause catalog
	// CoW objects (tpl-<snapID>-*) survive for Resume.
	for _, c := range sb.AllContainers() {
		if c.Status != nil {
			c.Status.Update(func(status cubeboxstore.Status) (cubeboxstore.Status, error) {
				status.PausedAt = time.Now().UnixNano()
				status.PausingAt = 0
				status.FinishedAt = 0
				status.Unknown = false
				status.ExitUnobserved = false
				return status, nil
			})
		}
	}
	// The internal keep-tombstone Destroy needs the temporary delete marker
	// for storage hooks. Persist it together with PAUSED instead of issuing a
	// second store sync immediately inside destroyLiveAfterPause.
	markPauseDestroyPending(sb, req.RequestID)
	pauseStateSyncErr := s.cubeboxMgr.cubeboxManger.SyncByID(workCtx, sb.ID)
	if pauseStateSyncErr != nil {
		stepLog.Warnf("persist combined PAUSED and destroy marker failed; retrying before Destroy: %v", pauseStateSyncErr)
	}

	remoteUUIDsJSON := uploadRemoteUUIDs(workCtx, backend, snapID)
	stageTimings.PackageFinalizeMS = durationMS(time.Since(packageFinalizeStarted))

	stepLog.Infof("PauseToSnapshot completed: snapID=%s path=%s; running in-process keep_tombstone Destroy", snapID, snapshotPath)
	workCtx = pt.enterTeardown(workCtx)
	destroyStarted := time.Now()
	extInfo, err := pauseDestroyLive(s, workCtx, req, sb, pauseStateSyncErr != nil)
	stageTimings.DestroyLiveMS = durationMS(time.Since(destroyStarted))
	// Always attach whatever volume ref events were observed — Detach may have
	// succeeded (node 1→0) even when later cleanup fails. Master still needs
	// to apply those deltas on an explicit Pause failure.
	if remoteUUIDsJSON != "" {
		if extInfo == nil {
			extInfo = map[string][]byte{}
		}
		extInfo[storage.ExtInfoRemoteUUIDs] = []byte(remoteUUIDsJSON)
	}
	rsp.ExtInfo = extInfo
	rsp.RemoteUuids = remoteUUIDsJSON
	if err != nil {
		// Snapshot is on disk; do not wipe it. Master records FAILED (no Resume).
		markLocalPauseFailed(sb, err)
		_ = s.cubeboxMgr.cubeboxManger.SyncByID(workCtx, sb.ID)
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	if volumes, err := pausePackagePluginVolumes(pauseSpec); err != nil {
		stepLog.Warnf("read plugin volumes from pause spec: %v", err)
	} else if len(volumes) != 0 {
		if rsp.ExtInfo == nil {
			rsp.ExtInfo = make(map[string][]byte)
		}
		rsp.ExtInfo[cubebox.ExtPausePluginVolumeIDs], _ = json.Marshal(slices.Sorted(maps.Keys(volumes)))
	}
	stageTimings.CubeletTotalMS = durationMS(time.Since(pauseStarted))
	stageTimings.RecordedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if timingErr := persistPauseStageTimings(os.Getenv("CUBE_PAUSE_TIMING_DIR"), stageTimings); timingErr != nil {
		stepLog.Warnf("write pause stage timings: %v", timingErr)
	}
	if prev := replacedLivePauseSnapshotID(prevLiveSnap, snapID); prev != "" {
		stepLog.Infof("pause replaced live snap %s with %s; CleanupTemplate previous in background", prev, snapID)
		// Nothing of the new package refers to the previous one: its memory
		// and rootfs are clones, so Pause need not wait for the unlink.
		gcCtx, gcCancel := context.WithTimeout(context.WithoutCancel(workCtx), pauseCowWorkTimeout)
		prevBackend := cleanupBackendForPauseSnap(backend, prev)
		go func() {
			defer gcCancel()
			start := time.Now()
			s.bestEffortCleanupPauseSnapshot(gcCtx, req.RequestID, prev, prevBackend)
			stepLog.Infof("CleanupTemplate previous pause snap %s done in %s", prev, time.Since(start))
		}()
	}
	return rsp, nil
}

// destroyLiveAfterPause runs engine.Destroy(keep_tombstone) in-process while
// Update already holds sandboxLifecycleLocks (do not call service.Destroy).
// The paused Destroy path uses localTask.Delete ("binary delete") to reap the
// shim that PauseToSnapshot left alive after Update OK.
func (s *service) destroyLiveAfterPause(
	ctx context.Context,
	req *cubebox.UpdateCubeSandboxRequest,
	sb *cubeboxstore.CubeBox,
	retryStateSync bool,
) (map[string][]byte, error) {
	if req == nil || sb == nil {
		return nil, errors.New("nil pause destroy request")
	}
	if markPauseDestroyPending(sb, req.RequestID) || retryStateSync {
		_ = s.cubeboxMgr.cubeboxManger.SyncByID(ctx, sb.ID)
	}

	destroyReq := &cubebox.DestroyCubeSandboxRequest{
		RequestID: req.RequestID,
		SandboxID: req.SandboxID,
		Annotations: map[string]string{
			constants.AnnotationPauseKeepTombstone: "true",
		},
	}
	if ann := req.GetAnnotations(); ann != nil {
		if v := strings.TrimSpace(ann[constants.MasterAnnotationInstanceType]); v != "" {
			destroyReq.Annotations[constants.MasterAnnotationInstanceType] = v
		}
	}
	destroyInfo := &workflow.DestroyContext{
		DestroyInfo: destroyReq,
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{
			SandboxID: req.SandboxID,
		},
	}
	ctx = context.WithValue(ctx, workflow.KDestroyContext, destroyInfo)

	// Standalone Destroy RPC still uses destroy_dead_line (60s). Pause already
	// holds a longer WithoutCancel workCtx (snap + cleanup); do not re-cap here
	// so concurrent keep_tombstone cleanup can finish under the Pause budget.
	ferr, _ := ret.FromError(s.engine.Destroy(ctx, destroyInfo))
	ext := map[string][]byte{}
	if data := marshalVolumeRefEvents(destroyInfo.VolumeRefEvents); data != nil {
		ext[constants.CubeExtVolumeRefEvents] = data
	}
	if !ret.IsSuccessCode(ferr.Code()) {
		// Return partial ext_info so Master can still decrement volume refs for
		// Detaches that already completed before the destroy error.
		return ext, fmt.Errorf("pause keep_tombstone destroy ret=%v msg=%s", ferr.Code(), ferr.Message())
	}

	if sb2, err := s.cubeboxMgr.cubeboxManger.Get(ctx, req.SandboxID); err == nil && sb2 != nil {
		sb2.Lock()
		sb2.UserMarkDeletedTime = nil
		sb2.DeleteRequestID = ""
		sb2.Unlock()
		_ = s.cubeboxMgr.cubeboxManger.SyncByID(ctx, req.SandboxID)
	}
	return ext, nil
}

func markPauseDestroyPending(sb *cubeboxstore.CubeBox, requestID string) bool {
	if sb == nil {
		return false
	}
	sb.Lock()
	defer sb.Unlock()
	if sb.UserMarkDeletedTime != nil {
		return false
	}
	now := time.Now()
	sb.UserMarkDeletedTime = &now
	sb.DeleteRequestID = requestID
	return true
}

func isPauseUnknownActionError(err error, action string) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, capability.ErrCodeUnknownAction) ||
		strings.Contains(msg, capability.LegacyUnknownActionFragment+action)
}

func isPauseCommitLeaseExpired(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "freeze lease expired") ||
		strings.Contains(lower, "not currently frozen")
}

func isUnrecoverablePauseCaptureError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "sandbox not running") ||
		strings.Contains(lower, "resume failed:") ||
		strings.Contains(lower, "shim_error_freeze_failed")
}

// reapShimAfterPauseFailure best-effort reaps the shim process and containerd
// metadata when a non-recoverable pause failure occurs after the shim has
// already torn down or frozen the VM (avoiding an unreaped shim process).
func (s *service) reapShimAfterPauseFailure(ctx context.Context, sb *cubeboxstore.CubeBox) {
	if s == nil || s.cubeboxMgr == nil || sb == nil {
		return
	}
	ns := sb.Namespace
	if ns == "" {
		ns = namespaces.Default
	}
	ctx = namespaces.WithNamespace(ctx, ns)
	ctx = constants.WithSkipRuntimeAPI(ctx)
	if s.cubeboxMgr.localTask != nil {
		if _, err := s.cubeboxMgr.localTask.Delete(ctx, &tasks.DeleteTaskRequest{
			ContainerID: sb.ID,
		}); err != nil && !pauseDestroyDeleteIgnorable(err) {
			log.G(ctx).Warnf("reap shim after pause failure %s: %v", sb.ID, err)
		}
	}
	if s.cubeboxMgr.client != nil {
		for _, id := range pausedTombstoneContainerIDs(sb) {
			if err := s.cubeboxMgr.client.ContainerService().Delete(ctx, id); err != nil && !errdefs.IsNotFound(err) {
				log.G(ctx).Warnf("delete containerd metadata after pause failure %s: %v", id, err)
			}
		}
	}
}

// pauseBusyRejectMessage is the pre-capability pause-busy wording.
// Coded messages emit it behind shim_error_pause_busy.
const pauseBusyRejectMessage = "sandbox pause forbidding, terminate exec tasks first"

// pauseFailedReason is stamped by markLocalPauseFailed and cleared by
// clearLocalPauseAttempt on a retryable busy reject.
const pauseFailedReason = "PauseFailed"

// preflightPauseNotBusy asks the shim whether open exec sessions would block
// Pause, before Cubelet clones the memory volume or runs preStop.
func (s *service) preflightPauseNotBusy(ctx context.Context, sb *cubeboxstore.CubeBox) error {
	if preflightPauseNotBusyForTest != nil {
		return preflightPauseNotBusyForTest(ctx, sb)
	}
	if sb == nil {
		return nil
	}
	first := sb.FirstContainer()
	if first == nil || first.Container == nil {
		return nil
	}
	ns := sb.Namespace
	if ns == "" {
		ns = namespaces.Default
	}
	ctx = namespaces.WithNamespace(ctx, ns)
	task, err := first.Container.Task(ctx, nil)
	if err != nil {
		// Let the later Pause path surface the missing-task error.
		return nil
	}
	return task.Update(ctx, containerd.WithAnnotations(map[string]string{
		shimUpdateActionAnnotation: shimUpdateCheckPauseAllowedAction,
	}))
}

// preflightPauseNotBusyForTest, when set, replaces the shim Update preflight
// so busy-path unit tests do not need a live containerd task.
var preflightPauseNotBusyForTest func(ctx context.Context, sb *cubeboxstore.CubeBox) error

// applyPauseBusyRejectLocalState rolls local pause bookkeeping back after a
// pre-freeze busy reject. cleanupOK false means CoW/catalog delete failed, so
// the aborted snap id is retained for Destroy GC while the live stamp returns
// to prevLiveSnap for lineage.
func applyPauseBusyRejectLocalState(sb *cubeboxstore.CubeBox, prevLiveSnap, snapID string, cleanupOK bool) {
	clearLocalPauseAttempt(sb)
	restorePauseSnapshotStamp(sb, prevLiveSnap)
	if !cleanupOK {
		stampAbortedPauseSnapshotID(sb, snapID)
		return
	}
	clearAbortedPauseSnapshotStamp(sb)
}

// clearLocalPauseAttempt rolls back in-flight pause bookkeeping when Pause
// never left the sandbox running (busy reject). Unlike markLocalPauseFailed,
// this does not stamp Unknown / PauseFailed.
func clearLocalPauseAttempt(sb *cubeboxstore.CubeBox) {
	if sb == nil {
		return
	}
	for _, c := range sb.AllContainers() {
		if c == nil || c.Status == nil {
			continue
		}
		_ = c.Status.Update(func(status cubeboxstore.Status) (cubeboxstore.Status, error) {
			status.PausingAt = 0
			status.PausedAt = 0
			status.Unknown = false
			status.ExitUnobserved = false
			if status.Reason == pauseFailedReason {
				status.Reason = ""
				status.Message = ""
			}
			return status, nil
		})
	}
}

// markLocalPauseFailed records a terminal Pause failure without EXITED.
// Master keeps the sandbox proxy + FAILED pausesnap for user visibility.
func markLocalPauseFailed(sb *cubeboxstore.CubeBox, cause error) {
	if sb == nil {
		return
	}
	msg := "pause failed"
	if cause != nil && strings.TrimSpace(cause.Error()) != "" {
		msg = cause.Error()
	}
	for _, c := range sb.AllContainers() {
		if c == nil || c.Status == nil {
			continue
		}
		_ = c.Status.Update(func(status cubeboxstore.Status) (cubeboxstore.Status, error) {
			status.PausingAt = 0
			status.PausedAt = 0
			status.FinishedAt = 0
			status.Unknown = true
			status.Reason = pauseFailedReason
			status.Message = msg
			return status, nil
		})
	}
}

// pauseSnapshotIDForGC returns a leftover pause-snapshot id for Destroy-time
// GC. Catalog Kind=pause is authoritative. A catalog miss on the stamped
// pause.snapshot.id is still returned: half-finished Pause never wrote
// catalog.json but tpl-<snapID>-memory may still occupy disk.
func pauseSnapshotIDForGC(sb *cubeboxstore.CubeBox) string {
	if sb == nil {
		return ""
	}
	backend := pauseCatalogBackend(sb)
	pauseIDs := []string{
		strings.TrimSpace(sb.Labels[constants.MasterAnnotationPauseSnapshotID]),
		strings.TrimSpace(sb.Annotations[constants.MasterAnnotationPauseSnapshotID]),
	}
	if id := firstPauseSnapshotID(pauseIDs, true, backend); id != "" {
		return id
	}
	runtimeIDs := []string{
		strings.TrimSpace(sb.RuntimeBaseID()),
		strings.TrimSpace(sb.Labels[constants.MasterAnnotationRuntimeSnapshotID]),
		strings.TrimSpace(sb.Annotations[constants.MasterAnnotationRuntimeSnapshotID]),
	}
	return firstPauseSnapshotID(runtimeIDs, false, backend)
}

func pauseCatalogBackend(sb *cubeboxstore.CubeBox) string {
	if sb == nil {
		return ""
	}
	if backend, err := storageBackendFromAnnotations(sb.Annotations); err == nil && strings.TrimSpace(sb.Annotations[constants.MasterAnnotationStorageBackend]) != "" {
		return backend
	}
	if backend, err := storageBackendFromAnnotations(sb.Labels); err == nil && strings.TrimSpace(sb.Labels[constants.MasterAnnotationStorageBackend]) != "" {
		return backend
	}
	return ""
}

func firstPauseSnapshotID(candidates []string, allowCatalogMiss bool, backend string) string {
	for _, id := range candidates {
		if id == "" {
			continue
		}
		if entry, _ := lookupPauseCatalog(id, backend); entry != nil {
			if strings.EqualFold(strings.TrimSpace(entry.Kind), storage.CatalogKindPauseSnapshot) {
				return id
			}
			continue
		}
		if allowCatalogMiss && strings.HasPrefix(id, "snap-") {
			return id
		}
	}
	return ""
}

func lookupPauseCatalog(id, preferred string) (*storage.SnapshotCatalogEntry, string) {
	seen := map[string]struct{}{}
	for _, backend := range []string{preferred, cow.BackendXFS, cow.BackendJFS, cow.BackendCubestor} {
		backend = strings.TrimSpace(backend)
		if backend == "" {
			continue
		}
		if _, ok := seen[backend]; ok {
			continue
		}
		seen[backend] = struct{}{}
		entry, err := storage.GetLocalSnapshotFor(context.Background(), backend, id)
		if err == nil && entry != nil {
			return entry, backend
		}
	}
	return nil, preferred
}

func cleanupBackendForPauseSnap(preferred, snapID string) string {
	if _, used := lookupPauseCatalog(snapID, preferred); strings.TrimSpace(used) != "" {
		return used
	}
	if strings.TrimSpace(preferred) != "" {
		return preferred
	}
	return cow.BackendXFS
}

// pauseSnapIDToGCOnDestroy is the Destroy-time pause-snap GC decision.
// keep_tombstone / delete_tombstone still own the new pause snap. Cubelet
// CleanupTemplate's the previous live pause snap after Pause succeeds.
// PAUSED without those flags is not expected on the user Destroy path; skip
// GC so we cannot drop a live pause snap if someone cubecli-destroys a
// tombstone. UNKNOWN / FAILED / RUNNING / PAUSING may hold half-finished
// or leftover snaps. After Resume Master's CleanupTemplate no-ops
// while this RUNNING sandbox still holds the pause id; a user Destroy
// GCs it here (honorLivePauseKeep=false).
func pauseSnapIDToGCOnDestroy(req *cubebox.DestroyCubeSandboxRequest, sb *cubeboxstore.CubeBox) string {
	if sb == nil || isPauseKeepTombstone(req) || isPauseDeleteTombstone(req) {
		return ""
	}
	if st := sb.GetStatus(); st != nil && st.Get().State() == cubebox.ContainerState_CONTAINER_PAUSED {
		return ""
	}
	return pauseSnapshotIDForGC(sb)
}

// bestEffortCleanupPauseSnapshot removes a pause catalog. After Pause
// succeeds Cubelet GCs the previous live pause snap here; Destroy is the
// leftover / failed-pause fallback. Master is not in this path.
// Returns false when cleanup was attempted and failed.
func (s *service) bestEffortCleanupPauseSnapshot(ctx context.Context, requestID, snapID, backend string) bool {
	snapID = strings.TrimSpace(snapID)
	if snapID == "" {
		return true
	}
	cleanupRsp, err := s.cleanupTemplate(ctx, &cubebox.CleanupTemplateRequest{
		RequestID:  requestID,
		TemplateID: snapID,
		Backend:    backend,
	}, false)
	if err != nil {
		log.G(ctx).Warnf("pause-snap GC after destroy failed snap=%s: %v", snapID, err)
		return false
	}
	if cleanupRsp != nil && cleanupRsp.GetRet() != nil &&
		cleanupRsp.GetRet().GetRetCode() != errorcode.ErrorCode_Success {
		log.G(ctx).Warnf("pause-snap GC after destroy snap=%s ret=%v msg=%s",
			snapID, cleanupRsp.GetRet().GetRetCode(), cleanupRsp.GetRet().GetRetMsg())
		return false
	}
	return true
}

func buildPauseSnapshotCatalogEntry(
	sb *cubeboxstore.CubeBox,
	backend, snapID, specDir string,
	layout snapshotWorkLayout,
	rootfsObject, memoryObject *storage.CowSnapshotObject,
) *storage.SnapshotCatalogEntry {
	// Preserve component versions captured when the sandbox was created so
	// cross-node or post-restart resume can re-resolve pinned local paths
	// without falling back to snapshot/config.json.
	CaptureForCubeBox(sb)
	var frozenVersions map[string]string
	if sb != nil {
		frozenVersions = cloneStringMap(sb.ComponentVersions)
	}
	return &storage.SnapshotCatalogEntry{
		SnapshotID:        snapID,
		InstanceType:      "cubebox",
		SpecDir:           specDir,
		SnapshotPath:      layout.Home,
		MetaDir:           layout.MetaDir,
		RootfsVol:         rootfsObject.Name,
		RootfsKind:        rootfsObject.Kind,
		MemoryVol:         memoryObject.Name,
		MemoryKind:        memoryObject.Kind,
		RootfsSizeBytes:   rootfsObject.SizeBytes,
		ComponentVersions: frozenVersions,
		Kind:              storage.CatalogKindPauseSnapshot,
		Backend:           backend,
	}
}

var (
	deactivateSnapshotMemoryForFn      = storage.DeactivateObjectFor
	removeCubestorLocalPauseMetadataFn = storage.RemoveCubestorLocalPauseMetadata
)

const asyncDetachSnapshotMemoryTimeout = 30 * time.Second

// detachPausedTombstoneMemoryAsync cleans up origin-only cubestor pause state
// in the background after a cross-node Resume drops the PAUSED tombstone:
// detaches the pause snapshot memory block device and removes the origin's
// local metadata package copy (leaving the shared package intact for the
// target node), keeping the Resume RPC off this critical path.
func (s *service) detachPausedTombstoneMemoryAsync(ctx context.Context, backend, snapID, excludeSandboxID string) {
	if strings.TrimSpace(snapID) == "" {
		return
	}
	baseCtx := context.WithoutCancel(ctx)
	go func() {
		detachCtx, cancel := context.WithTimeout(baseCtx, asyncDetachSnapshotMemoryTimeout)
		defer cancel()
		s.bestEffortDetachSnapshotMemory(detachCtx, backend, snapID, excludeSandboxID)
		s.bestEffortRemoveCubestorLocalPauseMetadata(detachCtx, backend, snapID, excludeSandboxID)
	}()
}

func (s *service) hasLiveSandboxForPauseSnap(snapID, excludeSandboxID string) bool {
	for _, other := range s.listCubeboxes() {
		if other == nil || other.ID == excludeSandboxID {
			continue
		}
		if !sandboxLiveForPauseKeep(other) {
			continue
		}
		if other.RestoreBaseID() == snapID || stampedPauseSnapshotID(other) == snapID {
			return true
		}
	}
	return false
}

// bestEffortRemoveCubestorLocalPauseMetadata removes the origin node's local
// cubestor pause metadata package once no remaining live sandbox on this node
// references snapID, without touching the shared copy on remote storage.
func (s *service) bestEffortRemoveCubestorLocalPauseMetadata(ctx context.Context, backend, snapID, excludeSandboxID string) {
	snapID = strings.TrimSpace(snapID)
	if snapID == "" {
		return
	}
	if !storage.IsCubestorBackend(backend) {
		if _, used := lookupPauseCatalog(snapID, backend); !storage.IsCubestorBackend(used) {
			return
		}
	}
	if s.hasLiveSandboxForPauseSnap(snapID, excludeSandboxID) {
		return
	}
	if err := removeCubestorLocalPauseMetadataFn(ctx, snapID); err != nil {
		log.G(ctx).Warnf("remove local cubestor pause metadata (snap=%s) failed: %v", snapID, err)
	}
}

// bestEffortDetachSnapshotMemory detaches a cubestor snapshot's memory block
// device on this node once no remaining live sandbox references snapID.
// Base templates stay attached for warm reuse; runtime and pause snapshots are
// detached without deleting their local/shared image files so NBD/NVMe slots
// and cubestord FDs are released cleanly on Destroy, Rollback, and cross-node
// Resume tombstone cleanup.
func (s *service) bestEffortDetachSnapshotMemory(ctx context.Context, backend, snapID, excludeSandboxID string) {
	snapID = strings.TrimSpace(snapID)
	if snapID == "" {
		return
	}
	if !storage.IsCubestorBackend(backend) {
		if _, used := lookupPauseCatalog(snapID, backend); !storage.IsCubestorBackend(used) {
			return
		}
		backend = cow.BackendCubestor
	}
	if s.hasLiveSandboxForPauseSnap(snapID, excludeSandboxID) {
		return
	}
	var memVol, memKind string
	if entry, err := getLocalSnapshotForFn(ctx, backend, snapID); err == nil && entry != nil {
		if strings.EqualFold(strings.TrimSpace(entry.Kind), storage.CatalogKindTemplate) {
			return
		}
		memVol = strings.TrimSpace(entry.MemoryVol)
		memKind = strings.TrimSpace(entry.MemoryKind)
	} else if strings.HasPrefix(snapID, "snap-") {
		memVol = fmt.Sprintf("tpl-%s-memory", snapID)
		memKind = storage.CowKindSnapshot
	} else {
		return
	}
	if memVol == "" {
		return
	}
	if memKind == "" {
		memKind = storage.CowKindSnapshot
	}
	if err := deactivateSnapshotMemoryForFn(ctx, backend, memVol, memKind); err != nil {
		log.G(ctx).Warnf("detach cubestor snapshot memory %s (snap=%s) failed: %v", memVol, snapID, err)
	}
}
