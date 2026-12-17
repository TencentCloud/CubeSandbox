// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/telemetry"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
)

const (
	shimUpdateActionAnnotation          = "cube.shimapi.update.action"
	shimUpdateRollbackRestoreAnnotation = "cube.shimapi.update.rollback.restore_config"
	shimUpdateRollbackAction            = "RollbackSnapshot"
	shimUpdatePauseSnapshotAnnotation   = "cube.shimapi.update.pause.snapshot_config"
	shimUpdatePauseToSnapshotAction     = "PauseToSnapshot"
	// shimUpdateCheckPauseAllowedAction is a cheap Pause preflight: the shim
	// only runs pause_vm_forbidding (open exec check) and returns the same
	// busy wording as PauseToSnapshot, without freezing the VM or writing a
	// snapshot. Cubelet calls this before cloning the memory volume.
	shimUpdateCheckPauseAllowedAction = "CheckPauseAllowed"
)

// Indirection so tests can observe which package objects rollback detaches.
var deactivateRollbackObject = storage.DeactivateObjectFor

// endRollbackTrace must be deferred directly so recover() observes the in-flight panic.
func endRollbackTrace(stage *trace.Span, root trace.Span, rsp *cubebox.RollbackSandboxResponse) {
	code := int(rsp.GetRet().GetRetCode())
	if r := recover(); r != nil {
		panicked := errors.New("rollback panicked")
		telemetry.End(*stage, panicked)
		telemetry.End(root, panicked)
		panic(r)
	}
	telemetry.EndWithCode(*stage, code)
	telemetry.EndWithCode(root, code)
}

type rollbackRestoreConfig struct {
	SourceURL    string               `json:"source_url"`
	MemoryVolURL string               `json:"memory_vol_url,omitempty"`
	Disks        []rollbackDiskConfig `json:"disks,omitempty"`
	Pmem         []rollbackPmemConfig `json:"pmem,omitempty"`
}

type rollbackDiskConfig struct {
	Path              string          `json:"path,omitempty"`
	ID                string          `json:"id,omitempty"`
	RateLimiterConfig json.RawMessage `json:"rate_limiter_config,omitempty"`
}

type rollbackPmemConfig struct {
	File          string `json:"file"`
	Size          uint64 `json:"size,omitempty"`
	DiscardWrites bool   `json:"discard_writes,omitempty"`
	ID            string `json:"id,omitempty"`
}

type snapshotDiskSpec struct {
	Path              string          `json:"path"`
	RateLimiterConfig json.RawMessage `json:"rate_limiter_config,omitempty"`
	VolumeSourceName  string          `json:"volume_source,omitempty"`
}

func (s *service) RollbackSandbox(ctx context.Context, req *cubebox.RollbackSandboxRequest) (*cubebox.RollbackSandboxResponse, error) {
	rsp := &cubebox.RollbackSandboxResponse{
		RequestID:  req.GetRequestID(),
		SandboxID:  req.GetSandboxID(),
		SnapshotID: req.GetSnapshotID(),
		NewGen:     req.GetNewGen(),
		Ret:        &errorcode.Ret{RetCode: errorcode.ErrorCode_Success},
	}

	ctx = telemetry.ExtractGRPC(ctx)
	ctx, span := telemetry.Start(ctx, telemetry.SpanRollback,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.String(telemetry.AttrRequestID, req.GetRequestID()),
			attribute.String(telemetry.AttrSandboxID, req.GetSandboxID()),
			attribute.String(telemetry.AttrSnapshotID, req.GetSnapshotID()),
		))

	var stageSpan trace.Span
	endStage := func() {
		if stageSpan == nil {
			return
		}
		telemetry.EndWithCode(stageSpan, int(rsp.GetRet().GetRetCode()))
		stageSpan = nil
	}
	startStage := func(name string, attrs ...attribute.KeyValue) context.Context {
		endStage()
		stageCtx, active := telemetry.StartIfTraced(ctx, name, trace.WithAttributes(attrs...))
		stageSpan = active
		return stageCtx
	}
	// Registered first so it runs last: closes the active stage and the root,
	// marking both failed on a panic and re-raising the original value.
	defer endRollbackTrace(&stageSpan, span, rsp)

	if err := validateRollbackSandboxRequest(req); err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	if !storage.IsCowBackend() {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = "RollbackSandbox requires storage_backend=cubecow"
		return rsp, nil
	}

	startStage(telemetry.SpanRollbackLock, attribute.String(telemetry.AttrSandboxID, req.GetSandboxID()))
	unlock := s.sandboxLifecycleLocks.Lock(req.GetSandboxID())
	defer unlock()
	releaseProbes := sync.OnceFunc(s.holdProbes(req.GetSandboxID()))
	defer releaseProbes()
	prepareCtx := startStage(telemetry.SpanRollbackPrepare,
		attribute.String(telemetry.AttrSandboxID, req.GetSandboxID()),
		attribute.String(telemetry.AttrSnapshotID, req.GetSnapshotID()),
	)

	stepLog := log.G(ctx).WithFields(CubeLog.Fields{
		"step":       "rollbackSandbox",
		"sandboxID":  req.GetSandboxID(),
		"snapshotID": req.GetSnapshotID(),
		"newGen":     req.GetNewGen(),
	})

	cb, err := s.cubeboxMgr.cubeboxManger.Get(prepareCtx, req.GetSandboxID())
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = fmt.Sprintf("sandbox is not found: %v", err)
		return rsp, nil
	}
	if err := validateRollbackSandboxState(cb); err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_TaskStateInvalid
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	prevRestoreBaseID := cb.RestoreBaseID()

	rootVolumeName, err := validateCommitSandboxTarget(cb)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}

	backend, err := resolveRequestStorageBackend(req.GetBackend())
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	stepLog = stepLog.WithFields(CubeLog.Fields{"backend": backend})
	if stageSpan != nil {
		stageSpan.SetAttributes(attribute.String(telemetry.AttrBackend, backend))
	}

	rootfsVol, memoryVol, memoryKind, metaDir, err := resolveRollbackTargets(prepareCtx, backend, req)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}

	currentRootfs, err := storage.GetSandboxRootfsFor(prepareCtx, backend, req.GetSandboxID(), rootVolumeName)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = fmt.Sprintf("failed to resolve current rootfs: %v", err)
		return rsp, nil
	}
	if req.GetNewGen() <= currentRootfs.Gen {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = fmt.Sprintf("new_gen %d must be greater than current gen %d", req.GetNewGen(), currentRootfs.Gen)
		return rsp, nil
	}
	rsp.OldRootfsVol = currentRootfs.Name

	refs, err := storage.ResolveRollbackRefsForSandbox(prepareCtx, backend, req.GetSandboxID(), req.GetSnapshotID(), rootfsVol, memoryVol, memoryKind)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = fmt.Sprintf("failed to resolve snapshot objects: %v", err)
		return rsp, nil
	}
	var dispatched, restored bool
	defer func() {
		refs.FinishMemory(dispatched, restored)
		deactivateRollbackPackageObjects(ctx, backend, refs, restored)
	}()

	if err := validateRollbackRootfsSize(req.GetDesiredSize(), currentRootfs, refs.Rootfs); err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}

	// Rollback restores the snapshot's committed filesystem without online ext4
	// resize, so always derive the new generation at the snapshot's native size.
	newRootfs, err := storage.DeriveRollbackRootfsFor(prepareCtx, backend, req.GetSandboxID(), refs.Rootfs.Name, req.GetNewGen(), 0)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to derive rollback rootfs: %v", err)
		return rsp, nil
	}
	cleanupNewRootfs := true
	defer func() {
		if cleanupNewRootfs {
			if cleanupErr := storage.DeleteObjectFor(ctx, backend, newRootfs.Name, newRootfs.Kind); cleanupErr != nil {
				stepLog.Warnf("failed to cleanup derived rollback rootfs %s: %v", newRootfs.Name, cleanupErr)
			}
		}
	}()

	restoreConfig, err := s.buildRollbackRestoreConfig(prepareCtx, req.GetSandboxID(), metaDir, currentRootfs, newRootfs, refs.Memory)
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("failed to build restore config: %v", err)
		return rsp, nil
	}

	restoreCtx := startStage(telemetry.SpanRollbackRestore,
		attribute.String(telemetry.AttrSandboxID, req.GetSandboxID()),
		attribute.String(telemetry.AttrSnapshotID, req.GetSnapshotID()),
		attribute.String(telemetry.AttrBackend, backend),
	)

	rollbackTime := time.Now().UTC()
	var rollbackTask containerd.Task
	var rollbackTaskContext context.Context
	var terminated bool
	var exitCode int32
	var exitReason restartpolicy.Reason
	if err := runRollbackWithPreparedGuestMetrics(
		cb,
		func() error {
			rollbackTaskContext, rollbackTask, err = s.taskForRollback(restoreCtx, cb)
			return err
		},
		func() error {
			return prepareAndPersistRollbackGuestMetricsEpoch(
				restoreCtx,
				s.cubeboxMgr.cubeboxManger,
				cb,
				rollbackTime,
				req.GetSnapshotID(),
			)
		},
		func() error {
			dispatched = true
			err := updateTaskForRollback(rollbackTaskContext, rollbackTask, restoreConfig)
			if err != nil {
				epoch := cb.GuestMetricsEpochCopy()
				generation := uint64(0)
				if epoch != nil {
					generation = epoch.Generation
				}
				stepLog.Errorf("rollback runtime restore failed after task update dispatch; guest workload metrics remain unavailable until a later rollback succeeds or the sandbox is deleted and recreated: epochGeneration=%d: %v", generation, err)
			}
			return err
		},
		func() {
			terminated, exitCode, exitReason = s.refreshSandboxStatusAfterRollbackFailure(ctx, cb, stepLog)
		},
	); err != nil {
		if terminated {
			s.notifyRollbackFailureExit(cb, releaseProbes, exitCode, exitReason)
		}
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = err.Error()
		return rsp, nil
	}
	cleanupNewRootfs = false
	restored = true

	finalizeCtx := startStage(telemetry.SpanRollbackFinalize,
		attribute.String(telemetry.AttrSandboxID, req.GetSandboxID()),
		attribute.String(telemetry.AttrSnapshotID, req.GetSnapshotID()),
	)

	// Scrub any "terminated" markers a concurrent path may have stamped
	// onto the in-memory Status while shim's delete_vm + resume_vm_with_config
	// was running. We do NOT consult containerd here: the shim has already
	// confirmed rollback success, and containerd's task tracking lags
	// (delete_vm reports the OLD task as stopped before resume_vm_with_config
	// re-binds a new running task). The DeadGC heartbeat will refresh
	// Pid/StartedAt against the live shim once RollingBack clears.
	resetSandboxStatusAfterRollback(cb)

	// The rollback restored and resumed the guest. Bump its network generation
	// so the dataplane resets now-stale TCP sessions instead of letting them
	// hang. Warn-only: the guest is already running, so failing the RPC over a
	// dataplane bump would diverge master/cubelet state for a non-fatal issue.
	if err := bumpRollbackNetworkGeneration(cb.IP); err != nil {
		stepLog.Warnf("rollback succeeded but failed to bump network generation for sandbox %s: %v", req.GetSandboxID(), err)
	}

	newRootfs.MountName = currentRootfs.MountName
	if err := storage.PersistSandboxRootfs(finalizeCtx, req.GetSandboxID(), newRootfs); err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
		rsp.Ret.RetMsg = fmt.Sprintf("rollback restored VM but failed to persist storage info: %v", err)
		return rsp, nil
	}

	rsp.RootfsVol = newRootfs.Name
	rsp.RootfsKind = newRootfs.Kind
	rsp.RootfsDev = newRootfs.DevPath
	rsp.NewGen = newRootfs.Gen
	rsp.MemoryVol = refs.Memory.Name
	if err := activateAndPersistRollbackGuestMetricsEpoch(
		finalizeCtx,
		s.cubeboxMgr.cubeboxManger,
		cb,
		req.GetSnapshotID(),
		rsp.NewGen,
	); err != nil {
		stepLog.Warnf("rollback succeeded but guest metrics epoch remains pending or prepared: %v", err)
	}
	if err := storage.ReleaseRollbackReplacedVolumes(finalizeCtx, backend, req.GetSandboxID(), currentRootfs); err != nil {
		rsp.OldRootfsDeleted = false
		rsp.Ret.RetMsg = fmt.Sprintf("rollback succeeded; old volume cleanup deferred: %v", err)
		stepLog.Warnf("rollback succeeded but failed to delete replaced sandbox volumes: %v", err)
	} else {
		rsp.OldRootfsDeleted = true
	}
	if prevRestoreBaseID != "" && prevRestoreBaseID != req.GetSnapshotID() {
		s.bestEffortDetachSnapshotMemory(finalizeCtx, backend, prevRestoreBaseID, req.GetSandboxID())
	}

	stepLog.Infof("RollbackSandbox completed successfully: newRootfs=%s oldRootfs=%s oldDeleted=%t", rsp.RootfsVol, rsp.OldRootfsVol, rsp.OldRootfsDeleted)
	return rsp, nil
}

func runRollbackWithPreparedGuestMetrics(
	cb *cubeboxstore.CubeBox,
	preflight func() error,
	prepare func() error,
	restore func() error,
	onFailure ...func(),
) error {
	setSandboxRollingBack(cb, true)
	defer setSandboxRollingBack(cb, false)
	fail := func(err error) error {
		for _, fn := range onFailure {
			fn()
		}
		return err
	}
	if err := preflight(); err != nil {
		return fail(fmt.Errorf("preflight sandbox runtime rollback: %w", err))
	}
	if err := prepare(); err != nil {
		return fail(fmt.Errorf("prepare guest metrics epoch for rollback: %w", err))
	}
	if err := restore(); err != nil {
		return fail(fmt.Errorf("restore sandbox runtime: %w", err))
	}
	return nil
}

func validateRollbackSandboxState(cb *cubeboxstore.CubeBox) error {
	if cb == nil || cb.GetStatus() == nil || cb.GetStatus().Get().State() != cubebox.ContainerState_CONTAINER_RUNNING {
		return fmt.Errorf("sandbox is not running")
	}
	return nil
}

// refreshSandboxStatusAfterRollbackFailure pulls the task status through the
// same recovery path as DeadGC. A terminal result is reported after the
// rolling-back marker and the probe hold are released.
func (s *service) refreshSandboxStatusAfterRollbackFailure(ctx context.Context, cb *cubeboxstore.CubeBox, stepLog *log.CubeWrapperLogEntry) (bool, int32, restartpolicy.Reason) {
	if cb == nil || cb.FirstContainer() == nil || s.cubeboxMgr == nil || s.cubeboxMgr.client == nil {
		return false, 0, ""
	}
	ns := cb.Namespace
	if ns == "" {
		ns = namespaces.Default
	}
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	nsCtx := namespaces.WithNamespace(refreshCtx, ns)

	cb.Lock()
	ctr, err := cubes.RecoverContainer(nsCtx, s.cubeboxMgr.client, cb, cb.FirstContainer())
	if err != nil {
		cb.Unlock()
		stepLog.Warnf("rollback failure status refresh: %v", err)
		return false, 0, ""
	}
	if ctr == nil || ctr.Status == nil || !ctr.Status.IsTerminated() {
		cb.Unlock()
		return false, 0, ""
	}
	st := ctr.Status.Get()
	syncErr := s.cubeboxMgr.cubeboxManger.SyncByID(nsCtx, cb.ID)
	cb.Unlock()
	if syncErr != nil {
		stepLog.Warnf("rollback failure status persist: %v", syncErr)
	}
	reason := restartpolicy.Reason(st.Reason)
	if reason == "" {
		reason = restartpolicy.ReasonForExit(st.ExitCode)
		if st.ExitCode == 0 {
			reason = restartpolicy.ReasonSandboxCrashed
		}
	}
	return true, st.ExitCode, reason
}

// notifyRollbackFailureExit releases the probe hold before reporting the exit;
// OnExit drops exits while probes are suspended.
func (s *service) notifyRollbackFailureExit(cb *cubeboxstore.CubeBox, releaseProbes func(), exitCode int32, reason restartpolicy.Reason) {
	releaseProbes()
	if s.restarts != nil {
		s.restarts.OnExit(cb.ID, exitCode, reason)
	}
}

func validateRollbackSandboxRequest(req *cubebox.RollbackSandboxRequest) error {
	if req.GetSandboxID() == "" {
		return fmt.Errorf("sandboxID is required")
	}
	if err := pathutil.ValidateSafeID(req.GetSandboxID()); err != nil {
		return fmt.Errorf("invalid sandboxID: %v", err)
	}
	if req.GetSnapshotID() == "" {
		return fmt.Errorf("snapshotID is required")
	}
	if err := pathutil.ValidateSafeID(req.GetSnapshotID()); err != nil {
		return fmt.Errorf("invalid snapshotID: %v", err)
	}
	if v := strings.TrimSpace(req.GetRootfsVol()); v != "" {
		if err := pathutil.ValidateSafeID(v); err != nil {
			return fmt.Errorf("invalid rootfs_vol: %v", err)
		}
	}
	if v := strings.TrimSpace(req.GetMemoryVol()); v != "" {
		if err := pathutil.ValidateSafeID(v); err != nil {
			return fmt.Errorf("invalid memory_vol: %v", err)
		}
	}
	if req.GetNewGen() == 0 {
		return fmt.Errorf("new_gen is required")
	}
	return nil
}

// validateRollbackRootfsSize rejects any rollback that would change rootfs size
// relative to the snapshot's committed filesystem, because rollback restores VM
// state directly without running guest ext4 resize (and ext4 cannot shrink).
func validateRollbackRootfsSize(desiredSize uint64, currentRootfs, snapshotRootfs *storage.CowSnapshotObject) error {
	var snapshotSize uint64
	if snapshotRootfs != nil {
		snapshotSize = snapshotRootfs.SizeBytes
	}
	if desiredSize > 0 {
		if snapshotSize == 0 {
			return fmt.Errorf("rollback does not support resizing rootfs (desired_size=%d): snapshot rootfs size is unknown", desiredSize)
		}
		if desiredSize != snapshotSize {
			return fmt.Errorf("rollback does not support resizing rootfs (desired_size=%d, snapshot_size=%d)", desiredSize, snapshotSize)
		}
	}
	if currentRootfs != nil && currentRootfs.SizeBytes > 0 && snapshotSize > 0 && currentRootfs.SizeBytes != snapshotSize {
		return fmt.Errorf("rollback does not support changing rootfs size (current_size=%d, snapshot_size=%d)", currentRootfs.SizeBytes, snapshotSize)
	}
	return nil
}

// resolveRollbackTargets returns the rootfs/memory volume names and meta_dir
// that should be used for this rollback. When master supplies them on the
// request they win (backward compatible); when they are empty cubelet looks
// up its local snapshot catalog keyed by snapshot_id. Mixed input is rejected
// because the partial state is almost always a master-side bug.
func resolveRollbackTargets(ctx context.Context, backend string, req *cubebox.RollbackSandboxRequest) (string, string, string, string, error) {
	rootfsVol := strings.TrimSpace(req.GetRootfsVol())
	memoryVol := strings.TrimSpace(req.GetMemoryVol())
	metaDir := strings.TrimSpace(req.GetMetaDir())
	if rootfsVol != "" && memoryVol != "" && metaDir != "" {
		// memoryKind is intentionally left empty here. The legacy contract
		// did not propagate it via the request, so we let
		// ResolveSnapshotForRollback fall back to its historical default
		// (kind=volume), keeping master-driven rollbacks bit-for-bit
		// compatible with their pre-incremental behavior.
		return rootfsVol, memoryVol, "", metaDir, nil
	}
	if rootfsVol != "" || memoryVol != "" || metaDir != "" {
		return "", "", "", "", fmt.Errorf("rollback: rootfs_vol/memory_vol/meta_dir must be all-set or all-empty; got rootfs_vol=%q memory_vol=%q meta_dir=%q", rootfsVol, memoryVol, metaDir)
	}
	entry, err := storage.GetLocalSnapshotFor(ctx, backend, req.GetSnapshotID())
	if err != nil {
		return "", "", "", "", fmt.Errorf("rollback: local snapshot catalog lookup for %s failed: %w", req.GetSnapshotID(), err)
	}
	return entry.RootfsVol, entry.MemoryVol, entry.MemoryKind, entry.MetaDir, nil
}

// bumpRollbackNetworkGeneration bumps the sandbox's network generation so the
// dataplane resets now-stale TCP sessions after a rollback. Best effort; the
// caller logs a warning on failure. It resolves the TAP ifindex from the
// sandbox IP in O(1) via the mvmip_to_ifindex map rather than scanning every
// TAP device.
func bumpRollbackNetworkGeneration(sandboxIP string) error {
	ip := net.ParseIP(sandboxIP).To4()
	if ip == nil {
		return fmt.Errorf("invalid sandbox IP %q", sandboxIP)
	}
	ifindex, err := cubevs.LookupIfindexByIP(ip)
	if err != nil {
		return err
	}
	return cubevs.BumpMvmVersion(ifindex)
}

func (s *service) buildRollbackRestoreConfig(ctx context.Context, sandboxID, metaDir string, currentRootfs, newRootfs, memory *storage.CowSnapshotObject) (string, error) {
	if currentRootfs == nil || currentRootfs.DevPath == "" {
		return "", fmt.Errorf("current rootfs dev path is required")
	}
	if newRootfs == nil || newRootfs.DevPath == "" {
		return "", fmt.Errorf("new rootfs dev path is required")
	}
	if memory == nil || memory.DevPath == "" {
		return "", fmt.Errorf("snapshot memory dev path is required")
	}

	spec, err := s.getCubeboxSnapshotSpec(ctx, sandboxID)
	if err != nil {
		return "", err
	}
	disks, err := rollbackDisksFromSnapshotSpec(spec, currentRootfs.MountName, currentRootfs.DevPath, newRootfs.DevPath)
	if err != nil {
		return "", err
	}
	pmems, err := rollbackPmemsFromSnapshotSpec(spec)
	if err != nil {
		return "", err
	}
	cfg := rollbackRestoreConfig{
		SourceURL:    fileURL(snapshotStateDir(metaDir)),
		MemoryVolURL: memory.DevPath,
		Disks:        disks,
		Pmem:         pmems,
	}
	body, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

func rollbackPmemsFromSnapshotSpec(spec *CubeboxSnapshotSpec) ([]rollbackPmemConfig, error) {
	if spec == nil || len(spec.Pmem) == 0 {
		return nil, nil
	}
	var src []rollbackPmemConfig
	if err := json.Unmarshal(spec.Pmem, &src); err != nil {
		return nil, fmt.Errorf("unmarshal snapshot pmem spec: %w", err)
	}
	if len(src) == 0 {
		return nil, nil
	}
	return src, nil
}

func rollbackDisksFromSnapshotSpec(spec *CubeboxSnapshotSpec, rootfsMountName, oldRootfsDev, newRootfsDev string) ([]rollbackDiskConfig, error) {
	if spec == nil || len(spec.Disk) == 0 {
		return nil, fmt.Errorf("snapshot disk spec is empty")
	}
	var src []snapshotDiskSpec
	if err := json.Unmarshal(spec.Disk, &src); err != nil {
		return nil, fmt.Errorf("unmarshal snapshot disk spec: %w", err)
	}
	disks := make([]rollbackDiskConfig, 0, len(src))
	replaced := false
	for idx, disk := range src {
		path := disk.Path
		if path == oldRootfsDev || (rootfsMountName != "" && disk.VolumeSourceName == rootfsMountName) {
			path = newRootfsDev
			replaced = true
		}
		disks = append(disks, rollbackDiskConfig{
			Path:              path,
			ID:                fmt.Sprintf("disk-%d", idx),
			RateLimiterConfig: disk.RateLimiterConfig,
		})
	}
	if !replaced {
		return nil, fmt.Errorf("current rootfs dev %s not found in snapshot disk spec", oldRootfsDev)
	}
	return disks, nil
}

func fileURL(path string) string {
	if strings.Contains(path, "://") {
		return path
	}
	return "file://" + filepath.Clean(path)
}

func snapshotStateDir(metaDir string) string {
	if strings.Contains(metaDir, "://") {
		return metaDir
	}
	clean := filepath.Clean(metaDir)
	if filepath.Base(clean) == "snapshot" {
		return clean
	}
	return filepath.Join(clean, "snapshot")
}

// deactivateRollbackPackageObjects drops host activation of the package
// rootfs/memory snaps rollback opened for restore. Both are read-only
// snapshots owned by the package, so nothing here deletes them.
//
// On Hybrid a successful restore must leave the memory snap attached: the VM
// reads its pages from that block device for the rest of its life, and
// detaching it makes the guest fail I/O and die within a second. The rootfs
// snap is only needed while deriving the new generation from it, so it is
// released either way.
func deactivateRollbackPackageObjects(ctx context.Context, backend string, refs *storage.CowRollbackSnapshotRefs, restored bool) {
	if refs == nil {
		return
	}
	keepMemoryAttached := restored && storage.IsCubestorBackend(backend)
	if !keepMemoryAttached && refs.Memory != nil && refs.Memory.Name != "" {
		_ = deactivateRollbackObject(ctx, backend, refs.Memory.Name, refs.Memory.Kind)
	}
	if refs.Rootfs != nil && refs.Rootfs.Name != "" {
		_ = deactivateRollbackObject(ctx, backend, refs.Rootfs.Name, refs.Rootfs.Kind)
	}
}

// resetSandboxStatusAfterRollback wipes any "terminated" markers that a
// concurrent code path (DeadGC heartbeat, TaskExit event handler) may
// have stamped onto the in-memory Status while the shim was tearing
// down the old VM and resuming the new one. The shim has already
// confirmed rollback success by the time this is called, so the
// cubebox is logically Running again.
//
// Deliberately does NOT query containerd: with the shim's
// delete_vm + resume_vm_with_config sequence, the underlying
// containerd task transitions from running → stopped → running and is
// frequently reported as "stopped" or yields a transient NotFound
// while resume_vm_with_config re-binds. Using containerd as the
// source of truth here is racy and was the original failure mode.
// Pid/StartedAt are intentionally left to the next DeadGC heartbeat
// to refresh against the live shim once RollingBack clears.
func resetSandboxStatusAfterRollback(cb *cubeboxstore.CubeBox) {
	if cb == nil {
		return
	}
	now := time.Now().UnixNano()
	for _, c := range cb.AllContainers() {
		if c == nil || c.Status == nil {
			continue
		}
		_ = c.Status.Update(func(s cubeboxstore.Status) (cubeboxstore.Status, error) {
			s.FinishedAt = 0
			s.ExitCode = 0
			s.Reason = ""
			s.Message = ""
			s.Unknown = false
			s.ExitUnobserved = false
			s.PausedAt = 0
			s.PausingAt = 0
			if s.StartedAt == 0 {
				s.StartedAt = now
			}
			return s, nil
		})
	}
}

// setSandboxRollingBack toggles the in-memory RollingBack flag on every
// container of the cubebox. Used as a paired set/clear around the
// shim rollback call so background scanners (DeadGC) skip the cubebox
// while its task state is intentionally in flight.
func setSandboxRollingBack(cb *cubeboxstore.CubeBox, rollingBack bool) {
	if cb == nil {
		return
	}
	for _, c := range cb.AllContainers() {
		if c == nil || c.Status == nil {
			continue
		}
		_ = c.Status.Update(func(st cubeboxstore.Status) (cubeboxstore.Status, error) {
			st.RollingBack = rollingBack
			return st, nil
		})
	}
}

func (s *service) taskForRollback(ctx context.Context, cb *cubeboxstore.CubeBox) (context.Context, containerd.Task, error) {
	ns := cb.Namespace
	if ns == "" {
		ns = namespaces.Default
	}
	ctx = namespaces.WithNamespace(ctx, ns)
	firstContainer := cb.FirstContainer()
	if firstContainer == nil || firstContainer.Container == nil {
		return nil, nil, fmt.Errorf("sandbox %s has no first container task", cb.ID)
	}
	task, err := firstContainer.Container.Task(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	return ctx, task, nil
}

func updateTaskForRollback(ctx context.Context, task containerd.Task, restoreConfig string) error {
	if task == nil {
		return fmt.Errorf("rollback task is required")
	}
	return task.Update(ctx, containerd.WithAnnotations(map[string]string{
		shimUpdateActionAnnotation:          shimUpdateRollbackAction,
		shimUpdateRollbackRestoreAnnotation: restoreConfig,
	}))
}
