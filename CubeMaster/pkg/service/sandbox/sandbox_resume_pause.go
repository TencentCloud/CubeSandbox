// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/retry"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/remotestatus"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/restoreplace"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	volrefcount "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	// pauseCubeletRPCTimeout is the unified Pause budget (CubeAPI / SDK / Master
	//↔Cubelet). Cubelet finishes PauseToSnapshot + keep_tombstone Destroy in
	// one Update RPC and returns ext_info. On RPC timeout, transport error, nil
	// response, or Complete DB write failure, Master keeps CREATING so the next
	// Pause/Resume reconciles against Cubelet (legacy timeout-marked FAILED rows
	// remain reconcilable). Explicit Cubelet failure cannot Resume (delete only).
	pauseCubeletRPCTimeout     = 120 * time.Second
	maxResumePlacementAttempts = 3
)

func resumeRollbackPending(rsp *cubebox.RunCubeSandboxResponse) bool {
	return rsp.GetRet().GetRetCode() == cubeleterrorcode.ErrorCode_ResumeRollbackPending ||
		string(rsp.GetExtInfo()[cubebox.ExtResumeRollbackPending]) == "true"
}

func resumeCapacityRejected(rsp *cubebox.RunCubeSandboxResponse) bool {
	return string(rsp.GetExtInfo()[cubebox.ExtResumeCapacityRejected]) == "true" && !resumeRollbackPending(rsp)
}

func resumeCreateRequest(req *types.UpdateRequest, rec *pausesnap.Record, instanceType, snapID string) *cubebox.RunCubeSandboxRequest {
	// The dispatch reservation and receipt use an internal ID, never a caller-provided value.
	cubeletReq := &cubebox.RunCubeSandboxRequest{
		RequestID:    uuid.NewString(),
		InstanceType: instanceType,
		Annotations: map[string]string{
			constants.CubeAnnotationDesiredSandboxID:          req.SandboxID,
			constants.CubeAnnotationRuntimeSnapshotID:         snapID,
			constants.CubeAnnotationRuntimeSnapshotAttachedAt: time.Now().UTC().Format(time.RFC3339Nano),
			constants.CubeAnnotationPauseSnapshotID:           snapID,
		},
	}
	if rec == nil {
		return cubeletReq
	}
	if b := strings.TrimSpace(rec.Backend); b != "" {
		cubeletReq.Backend = b
		cubeletReq.Annotations[constants.CubeAnnotationStorageBackend] = b
	}
	return cubeletReq
}

var decidePauseResumePlacementFn = restoreplace.Decide

// pauseSandbox:
//  1. reconcile any existing binding (stale READY, or pending CREATING / legacy
//     timed-out FAILED) before allocating a new snapshot ID
//  2. allocate snap-* and record CREATING binding
//  3. Cubelet Update(pause): PauseToSnapshot + in-process keep_tombstone Destroy
//  4. on success: ApplyFromExtInfo + mark pause binding READY (with short retry)
//
// Called under sandboxlock. On persistent DB failure after Cubelet paused
// cleanly, keeps CREATING and returns ErrorCode_DBError so a later Pause/Resume
// reconciles it against Cubelet. Never CleanupTemplate / delete the sandbox record.
func pauseSandbox(ctx context.Context, req *types.UpdateRequest, hostID, hostIP string) *types.Res {
	rsp := &types.Res{
		Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_Success),
			RetMsg:  errorcode.ErrorCode_Success.String(),
		},
	}
	nodeID := strings.TrimSpace(hostID)
	if nodeID == "" {
		if n, ok := localcache.GetNodesByIp(hostIP); ok {
			nodeID = n.ID()
		}
	}

	// Reconcile any existing pause binding (stale READY on RUNNING, or an
	// indeterminate CREATING / timed-out FAILED from a prior attempt) before
	// allocating a new snapshot ID.
	if doneRsp, done := reconcileExistingPauseBindingBeforePause(ctx, req, hostIP); done {
		return doneRsp
	}

	// Client-supplied backend is ignored. Pause follows the sandbox spec
	// Master persisted at create (itself inherited from the template).
	req.Backend = ""
	var template string
	var fields webhook.LifecycleFields
	if spec, specErr := sandboxspec.Get(ctx, req.SandboxID); specErr == nil && spec != nil {
		req.Backend = spec.Backend
		if lifecyclePublisher.EnabledFor(webhook.TypePaused) {
			template, fields = webhook.PrepareLifecycle(spec)
		}
	}
	snapID, err := pausesnap.Begin(ctx, req.SandboxID, nodeID, hostIP, req.InstanceType, req.Backend)
	if err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = fmt.Sprintf("begin pause snapshot: %v", err)
		return rsp
	}

	calleeEndpoint := cubelet.GetCubeletAddr(hostIP)
	cubeletReq := &cubebox.UpdateCubeSandboxRequest{
		RequestID: req.RequestID,
		SandboxID: req.SandboxID,
		Annotations: map[string]string{
			constants.CubeAnnotationsUpdateAction:     "pause",
			constants.CubeAnnotationsInsType:          req.InstanceType,
			constants.CubeAnnotationPauseSnapshotID:   snapID,
			constants.CubeAnnotationRuntimeSnapshotID: snapID,
		},
	}
	if candidate, ok := ctx.Value(idleActionKey{}).(IdleCandidate); ok {
		cubeletReq.Annotations[constants.CubeAnnotationsUpdateAction] = cubebox.UpdateActionIdlePause
		cubeletReq.Annotations[idleAnnoPolicyID] = candidate.PolicyID
		cubeletReq.Annotations[idleAnnoNodeID] = candidate.NodeID
	}
	if b := strings.TrimSpace(req.Backend); b != "" {
		cubeletReq.Annotations[constants.CubeAnnotationStorageBackend] = b
	}
	log.G(ctx).Infof("pause: sandbox=%s snap=%s host=%s", req.SandboxID, snapID, hostIP)
	ctx = enterPauseRuntimeStage(ctx, req.SandboxID, snapID, nodeID, hostIP, req.Backend)
	cubeRsp, err := cubelet.UpdateWithTimeout(ctx, calleeEndpoint, cubeletReq, pauseCubeletRPCTimeout)
	if err != nil || cubeRsp == nil || cubeRsp.GetRet() == nil {
		msg := "cubelet pause response is nil"
		if isPauseRPCTimeout(err) {
			msg = "pause RPC deadline exceeded"
			log.G(ctx).Warnf("pause rpc timed out sandbox=%s snap=%s (kept CREATING)", req.SandboxID, snapID)
		} else if err != nil {
			msg = err.Error()
			log.G(ctx).Warnf("pause rpc outcome unknown sandbox=%s snap=%s (kept CREATING): %v", req.SandboxID, snapID, err)
		} else {
			log.G(ctx).Warnf("pause rpc returned nil response sandbox=%s snap=%s (kept CREATING)", req.SandboxID, snapID)
		}
		// Timeout, transport error, or nil response means Cubelet may have
		// paused the sandbox. Keep CREATING so a later Pause/Resume reconciles
		// against Cubelet; only explicit Cubelet failures mark FAILED.
		rsp.Ret.RetCode = int(errorcode.ErrorCode_ReqCubeAPIFailed)
		rsp.Ret.RetMsg = msg
		return rsp
	}
	rsp.Ret.RetCode = int(cubeRsp.GetRet().GetRetCode())
	rsp.Ret.RetMsg = cubeRsp.GetRet().GetRetMsg()
	if _, guarded := ctx.Value(idleActionKey{}).(IdleCandidate); guarded && rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
		// Only an explicit pre-action rejection (or old-node unknown action) proves
		// that the CREATING reservation can be discarded. Ambiguous failures retain it.
		notStarted := string(cubeRsp.GetExtInfo()[cubebox.ExtIdleActionNotStarted]) == "1"
		unsupported := cubeRsp.GetRet().GetRetCode() == cubeleterrorcode.ErrorCode_InvalidParamFormat && rsp.Ret.RetMsg == "invalid update action"
		if notStarted || unsupported {
			pausesnap.Abort(ctx, req.SandboxID, snapID)
			return rsp
		}
	}
	// Apply volume ref deltas whenever Cubelet returned a response with
	// ext_info — including explicit Pause failure after a successful Detach
	// (node 1→0). Timeout / nil-response paths have no ext_info (do not adjust).
	volrefcount.ApplyFromExtInfo(ctx, cubeRsp.GetExtInfo())
	if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
		released := volrefcount.ReleasedVolumeIDs(cubeRsp.GetExtInfo())
		finalizePauseCubeletFailure(ctx, req.SandboxID, snapID, rsp.Ret.RetMsg, isPauseRolledBack(cubeRsp.GetExtInfo()), released)
		return rsp
	}

	var volumeIDs []string
	if raw := cubeRsp.GetExtInfo()[cubebox.ExtPausePluginVolumeIDs]; len(raw) == 0 || json.Unmarshal(raw, &volumeIDs) != nil {
		volumeIDs = volrefcount.ReleasedVolumeIDs(cubeRsp.GetExtInfo())
	}
	// Cubelet has released the host ports and sandbox IP, so stop routing to
	// them now. Waiting for Complete would keep the route alive when the
	// metadata write fails.
	releasePausedSandboxRoute(ctx, req.SandboxID, nodeID, hostIP)
	ctx = enterPauseFinalizeStage(ctx, req.SandboxID, snapID, nodeID, hostIP, req.Backend)
	if err := completePauseBindingWithRetry(ctx, req.SandboxID, snapID, nodeID, hostIP, req.InstanceType, volumeIDs); err != nil {
		// Cubelet already paused the sandbox cleanly. Never overwrite the row
		// with terminal FAILED; keep CREATING so the next Pause/Resume
		// reconciles it against Cubelet once the DB recovers.
		log.G(ctx).Warnf("pause: cubelet paused sandbox=%s snap=%s but master meta failed (kept CREATING): %v",
			req.SandboxID, snapID, err)
		rsp.Ret.RetCode = int(errorcode.ErrorCode_DBError)
		rsp.Ret.RetMsg = fmt.Sprintf("pause ok on cubelet but master meta failed: %v", err)
		return rsp
	}
	if pauseNeedsRemoteStatusWatch(req.Backend) {
		remotestatus.WatchPause(ctx, snapID, nodeID, hostIP, req.Backend)
	}
	if lifecyclePublisher.EnabledFor(webhook.TypePaused) {
		fields.PauseMode = "full"
		lifecyclePublisher.Publish(webhook.TypePaused, req.SandboxID, template, fields)
	}
	return rsp
}

// pauseNeedsRemoteStatusWatch is independent of remote_uuids: JFS publishes
// through its shared namespace and therefore has no UUIDs, but still needs its
// JuiceFS writeback readiness tracked.
func pauseNeedsRemoteStatusWatch(backend string) bool {
	return constants.IsRemoteTrackedBackend(backend)
}

// isPauseBusyReject reports a pre-freeze rejection where the VM was untouched.
func isPauseBusyReject(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "pause forbidding") ||
		strings.Contains(lower, "terminate exec tasks first") ||
		strings.Contains(lower, "is not running")
}

func isPauseRolledBack(extInfo map[string][]byte) bool {
	if len(extInfo) == 0 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(string(extInfo[cubebox.ExtPauseRolledBack])), "true")
}

// finalizePauseCubeletFailure records a definitive Cubelet Pause failure.
// Busy rejects and clean keep_vm rollbacks are retryable (VM still running):
// drop the CREATING binding so another pause can try again. Any other failure
// stays terminal FAILED.
func finalizePauseCubeletFailure(ctx context.Context, sandboxID, snapID, msg string, rolledBack bool, released ...[]string) {
	if isPauseBusyReject(msg) || rolledBack {
		log.G(ctx).Infof("pause retryable failure (rolled_back=%v); aborting binding sandbox=%s snap=%s: %s",
			rolledBack, sandboxID, snapID, strings.TrimSpace(msg))
		pausesnap.Abort(ctx, sandboxID, snapID)
		return
	}
	// Definitive Cubelet failure: cannot Resume (delete only). Record volumes
	// whose 1→0 was already applied.
	var volumeIDs []string
	if len(released) > 0 {
		volumeIDs = released[0]
	}
	if len(volumeIDs) > 0 {
		pausesnap.MarkFailedWithVolumes(ctx, sandboxID, snapID, msg, volumeIDs)
		return
	}
	pausesnap.MarkFailed(ctx, sandboxID, snapID, msg)
}

func probeCubeletRunning(ctx context.Context, hostIP, sandboxID string) (bool, error) {
	if strings.TrimSpace(hostIP) == "" {
		return false, nil
	}
	container, err := probeCubeletSandbox(ctx, hostIP, sandboxID)
	if err != nil {
		return false, err
	}
	return container != nil && container.GetState() == cubebox.ContainerState_CONTAINER_RUNNING, nil
}

func cubeletReportsRunning(ctx context.Context, hostIP, sandboxID string) bool {
	running, _ := probeCubeletRunning(ctx, hostIP, sandboxID)
	return running
}

func nodeInViewHealthy(hostID, hostIP string) bool {
	n, ok := localcache.LookupNode(hostID, hostIP)
	return ok && n != nil && n.Healthy && !n.IsMarkedDown()
}

func probeCubeletSandbox(ctx context.Context, hostIP, sandboxID string) (*cubebox.Container, error) {
	_, container, err := probeCubeletSandboxItem(ctx, hostIP, sandboxID)
	return container, err
}

func probeCubeletSandboxItem(ctx context.Context, hostIP, sandboxID string) (*cubebox.CubeSandbox, *cubebox.Container, error) {
	listRsp, err := cubelet.List(ctx, cubelet.GetCubeletAddr(hostIP), &cubebox.ListCubeSandboxRequest{
		Id: &sandboxID,
	})
	if err != nil {
		return nil, nil, unwrapCubeletListError(err)
	}
	if listRsp == nil {
		return nil, nil, errors.New("empty Cubelet response")
	}
	if len(listRsp.GetItems()) == 0 {
		return nil, nil, nil
	}
	for _, item := range listRsp.GetItems() {
		if item.GetId() != sandboxID {
			continue
		}
		for _, container := range item.GetContainers() {
			if container.GetId() == sandboxID {
				return item, container, nil
			}
		}
	}
	return nil, nil, errors.New("Cubelet response has no matching sandbox container")
}

var (
	errPauseSnapshotFailed  = errors.New("pause snapshot status=FAILED")
	errPauseResumeNoHost    = errors.New("pause state is indeterminate (no host to probe)")
	errPauseResumeGone      = errors.New("sandbox has exited or is missing on source node")
	errPauseMetaWrite       = errors.New("pause metadata write failed")
	errPauseCompleteWrite   = errors.New("pause metadata complete failed")
	errResumeAlreadyRunning = errors.New("sandbox is already running")
	errPauseInProgress      = errors.New("sandbox pause is still in progress on node; retry later")
)

const (
	resumeUnrecoverable      = "resume_unrecoverable"
	cubeletPauseFailedReason = "PauseFailed"
)

// rewriteSandboxProxyMapFn rewrites a resumed route and invalidates peers.
var rewriteSandboxProxyMapFn = func(ctx context.Context, proxy *proxytypes.SandboxProxyMap) error {
	err := publishSandboxProxyMap(ctx, proxy)
	// A failed write may still have applied.
	localcache.PublishSandboxRouteInvalidate(ctx, proxy.SandboxID)
	return err
}

func completePauseBindingWithRetry(ctx context.Context, sandboxID, snapID, nodeID, hostIP, instanceType string, volumeIDs []string) error {
	bf := &wait.Backoff{Steps: 3, Duration: 100 * time.Millisecond, Factor: 2, Jitter: 0.3}
	return retry.DoWithBackoff(func() error {
		return pausesnap.Complete(ctx, sandboxID, snapID, nodeID, hostIP, instanceType, volumeIDs)
	}, bf)
}

func isPendingPauseStatus(rec *pausesnap.Record) bool {
	if rec == nil {
		return false
	}
	status := strings.ToUpper(strings.TrimSpace(rec.Status))
	return status == pausesnap.StatusCreating || (status == pausesnap.StatusFailed && isPauseTimeoutFailure(rec))
}

// reconcilePendingPause resolves an indeterminate pause binding (CREATING, or
// legacy FAILED+timeout) under sandboxlock by probing Cubelet's live state.
func reconcilePendingPause(ctx context.Context, req *types.UpdateRequest, rec *pausesnap.Record, hostIP string) (*pausesnap.Record, error) {
	if !isPendingPauseStatus(rec) {
		if e := strings.TrimSpace(rec.LastError); e != "" {
			return nil, fmt.Errorf("%w (%s)", errPauseSnapshotFailed, e)
		}
		return nil, errPauseSnapshotFailed
	}
	nodeID := strings.TrimSpace(rec.NodeID)
	probeIP := strings.TrimSpace(hostIP)
	if ip := strings.TrimSpace(rec.NodeIP); ip != "" {
		probeIP = ip
	}
	currentHost := false
	if nodeID != "" {
		if node, ok := localcache.GetNode(nodeID); ok && node.HostIP() != "" {
			probeIP, currentHost = node.HostIP(), node.Healthy
		}
	}
	if probeIP == "" {
		if nodeID != "" {
			return nil, errors.New("pause source node has no registered address yet")
		}
		return nil, errPauseResumeNoHost
	}
	item, container, err := probeCubeletSandboxItem(ctx, probeIP, req.SandboxID)
	if err != nil {
		return nil, fmt.Errorf("probe pending pause on node: %w", err)
	}
	if container == nil {
		if currentHost {
			pausesnap.MarkFailed(ctx, req.SandboxID, rec.SnapshotID, "sandbox missing on source node during pause reconciliation")
			return nil, errPauseResumeGone
		}
		return nil, errors.New("sandbox not found at the last known pause address")
	}
	switch container.GetState() {
	case cubebox.ContainerState_CONTAINER_RUNNING:
		if err := pausesnap.Delete(ctx, rec.SnapshotID); err != nil {
			return nil, fmt.Errorf("%w: clear stale pause binding: %w", errPauseMetaWrite, err)
		}
		return nil, errResumeAlreadyRunning
	case cubebox.ContainerState_CONTAINER_PAUSING:
		return nil, errPauseInProgress
	case cubebox.ContainerState_CONTAINER_PAUSED:
		cubeSnapID := strings.TrimSpace(item.GetLabels()[constants.CubeAnnotationPauseSnapshotID])
		if cubeSnapID != "" && cubeSnapID != strings.TrimSpace(rec.SnapshotID) {
			msg := fmt.Sprintf("cubelet paused snapshot %s does not match binding %s", cubeSnapID, rec.SnapshotID)
			pausesnap.MarkFailed(ctx, req.SandboxID, rec.SnapshotID, msg)
			return nil, fmt.Errorf("%w (%s)", errPauseSnapshotFailed, msg)
		}
	case cubebox.ContainerState_CONTAINER_UNKNOWN:
		if strings.EqualFold(strings.TrimSpace(item.GetErrorReason()), cubeletPauseFailedReason) {
			msg := "cubelet reported PauseFailed"
			pausesnap.MarkFailed(ctx, req.SandboxID, rec.SnapshotID, msg)
			return nil, fmt.Errorf("%w (%s)", errPauseSnapshotFailed, msg)
		}
		return nil, fmt.Errorf("pending pause and cubelet reports %s", container.GetState())
	case cubebox.ContainerState_CONTAINER_EXITED:
		switch container.GetRestartStats().GetRestartState() {
		case "", "Succeeded", "Failed", "GaveUp":
			if currentHost {
				pausesnap.MarkFailed(ctx, req.SandboxID, rec.SnapshotID, "sandbox exited during pause reconciliation")
				return nil, errPauseResumeGone
			}
		}
		fallthrough
	default:
		return nil, fmt.Errorf("pending pause and cubelet reports %s", container.GetState())
	}
	if nodeID == "" {
		if n, ok := localcache.GetNodesByIp(probeIP); ok {
			nodeID = n.ID()
		}
	}
	instanceType := strings.TrimSpace(req.InstanceType)
	if instanceType == "" {
		instanceType = strings.TrimSpace(rec.InstanceType)
	}
	spec := loadResumeSandboxSpec(ctx, req.SandboxID)
	volumeIDs, volErr := resumePluginVolumeIDs(rec.PluginVolumeIDs, spec)
	if volErr != nil {
		log.G(ctx).Warnf("reconcile: parse plugin volume mounts for sandbox=%s snap=%s failed, keeping saved volume IDs: %v",
			req.SandboxID, rec.SnapshotID, volErr)
	}

	// Ensure pre-pause data-plane route is released on the binding's node (idempotent).
	releasePausedSandboxRoute(ctx, req.SandboxID, nodeID, probeIP)
	log.G(ctx).Warnf("reconcile: completing pending pause binding sandbox=%s snap=%s prev_status=%s host=%s",
		req.SandboxID, rec.SnapshotID, rec.Status, probeIP)
	if err := completePauseBindingWithRetry(ctx, req.SandboxID, rec.SnapshotID, nodeID, probeIP, instanceType, volumeIDs); err != nil {
		return nil, fmt.Errorf("%w: complete pending pause binding failed: %w", errPauseCompleteWrite, err)
	}
	if pauseNeedsRemoteStatusWatch(rec.Backend) {
		remotestatus.WatchPause(ctx, rec.SnapshotID, nodeID, probeIP, rec.Backend)
	}
	// pausesnap.Complete returned nil, so the row is committed as READY.
	// Build the updated record locally to avoid a redundant DB read whose
	// failure would return DBError and skip publishing TypePaused.
	healed := *rec
	healed.Status = pausesnap.StatusReady
	healed.LastError = ""
	healed.NodeID = nodeID
	healed.NodeIP = probeIP
	healed.InstanceType = instanceType
	if len(volumeIDs) > 0 {
		healed.PluginVolumeIDs = volumeIDs
	}
	if pauseNeedsRemoteStatusWatch(healed.Backend) {
		healed.RemoteStatus = constants.RemoteStatusInProgress
	}
	return &healed, nil
}

func isPauseRPCTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if st, ok := status.FromError(err); ok && st.Code() == codes.DeadlineExceeded {
		return true
	}
	return isPauseTimeoutMessage(err.Error())
}

func isPauseTimeoutFailure(rec *pausesnap.Record) bool {
	if rec == nil {
		return false
	}
	return isPauseTimeoutMessage(rec.LastError)
}

func isPauseTimeoutMessage(msg string) bool {
	e := strings.ToLower(strings.TrimSpace(msg))
	if e == "" {
		return false
	}
	return strings.Contains(e, "deadline exceeded") ||
		strings.Contains(e, "context deadline") ||
		strings.Contains(e, "client.timeout") ||
		(strings.Contains(e, "timeout") && strings.Contains(e, "rpc"))
}

// reconcileExistingPauseBindingBeforePause handles any existing pause binding
// with a single GetBySandbox before allocating a new snapshot ID:
//   - stale READY on a RUNNING sandbox -> drop it so Pause can proceed;
//   - pending CREATING (or legacy FAILED+timeout) -> probe Cubelet:
//   - PAUSED  -> complete binding and return 200 idempotently;
//   - RUNNING -> drop stale binding and continue with this Pause;
//   - PAUSING -> return Conflict so the caller retries later;
//   - other   -> surface the reconciliation error.
func reconcileExistingPauseBindingBeforePause(ctx context.Context, req *types.UpdateRequest, hostIP string) (*types.Res, bool) {
	expectedSnap := strings.TrimSpace(req.ExpectedPauseSnapshotID)
	conflictRsp := func(msg string) *types.Res {
		return &types.Res{
			Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_Conflict),
				RetMsg:  msg,
			},
		}
	}
	rec, err := pausesnap.GetBySandbox(ctx, req.SandboxID)
	if err != nil && !errors.Is(err, pausesnap.ErrNotFound) {
		return &types.Res{
			Ret: &types.Ret{
				RetCode: int(errorcode.ErrorCode_DBError),
				RetMsg:  fmt.Sprintf("read pause snapshot: %v", err),
			},
		}, true
	}
	if rec == nil || strings.TrimSpace(rec.SnapshotID) == "" {
		if expectedSnap != "" {
			return conflictRsp("pause snapshot binding no longer exists; skip reconcile pause"), true
		}
		return nil, false
	}
	if expectedSnap != "" {
		if strings.TrimSpace(rec.SnapshotID) != expectedSnap {
			return conflictRsp("pause snapshot binding changed; skip reconcile pause"), true
		}
		if rec.Status == pausesnap.StatusReady {
			return &types.Res{
				Ret: &types.Ret{
					RetCode: int(errorcode.ErrorCode_Success),
					RetMsg:  errorcode.ErrorCode_Success.String(),
				},
			}, true
		}
		if !isPendingPauseStatus(rec) {
			return conflictRsp(fmt.Sprintf("pause snapshot status=%s is not pending; skip reconcile pause", rec.Status)), true
		}
	} else {
		if rec.Status == pausesnap.StatusReady {
			clearStaleReadyPauseBindingIfRunning(ctx, rec, hostIP)
			return nil, false
		}
		if !isPendingPauseStatus(rec) {
			return nil, false
		}
	}
	rsp := &types.Res{
		Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_Success),
			RetMsg:  errorcode.ErrorCode_Success.String(),
		},
	}
	healed, healErr := reconcilePendingPause(ctx, req, rec, hostIP)
	if healErr == nil && healed != nil {
		if lifecyclePublisher.EnabledFor(webhook.TypePaused) {
			var template string
			var fields webhook.LifecycleFields
			if spec, specErr := sandboxspec.Get(ctx, req.SandboxID); specErr == nil && spec != nil {
				template, fields = webhook.PrepareLifecycle(spec)
			}
			fields.PauseMode = "full"
			lifecyclePublisher.Publish(webhook.TypePaused, req.SandboxID, template, fields)
		}
		return rsp, true
	}
	if errors.Is(healErr, errResumeAlreadyRunning) {
		if expectedSnap != "" {
			return conflictRsp("sandbox is already running; skip reconcile pause"), true
		}
		return nil, false
	}
	if errors.Is(healErr, errPauseInProgress) {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_Conflict)
		rsp.Ret.RetMsg = healErr.Error()
		return rsp, true
	}
	switch {
	case errors.Is(healErr, errPauseMetaWrite), errors.Is(healErr, errPauseCompleteWrite):
		rsp.Ret.RetCode = int(errorcode.ErrorCode_DBError)
	case errors.Is(healErr, errPauseSnapshotFailed), errors.Is(healErr, errPauseResumeNoHost), errors.Is(healErr, errPauseResumeGone):
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
	default:
		rsp.Ret.RetCode = int(errorcode.ErrorCode_ReqCubeAPIFailed)
	}
	rsp.Ret.RetMsg = fmt.Sprintf("cannot pause: %s", healErr.Error())
	return rsp, true
}

// clearStaleReadyPauseBindingIfRunning drops a leftover READY pause binding when
// the sandbox is already RUNNING (typical: Resume succeeded but pausesnap.Delete
// failed). Does not touch a real Paused sandbox's binding.
func clearStaleReadyPauseBindingIfRunning(ctx context.Context, rec *pausesnap.Record, hostIP string) {
	probeIP := hostIP
	if ip := strings.TrimSpace(rec.NodeIP); ip != "" {
		probeIP = ip
	}
	if probeIP == "" {
		return
	}
	sandboxID := rec.SandboxID
	listRsp, err := cubelet.List(ctx, cubelet.GetCubeletAddr(probeIP), &cubebox.ListCubeSandboxRequest{
		Id: &sandboxID,
	})
	if err != nil || listRsp == nil {
		log.G(ctx).Warnf("pause: probe sandbox %s for stale binding: %v", sandboxID, err)
		return
	}
	running := false
	for _, item := range listRsp.GetItems() {
		if item.GetId() != sandboxID {
			continue
		}
		for _, c := range item.GetContainers() {
			if c.GetId() == sandboxID && c.GetState() == cubebox.ContainerState_CONTAINER_RUNNING {
				running = true
				break
			}
		}
	}
	if !running {
		return
	}
	log.G(ctx).Warnf("pause: clearing stale pause binding sandbox=%s snap=%s (sandbox is RUNNING)",
		sandboxID, rec.SnapshotID)
	if delErr := pausesnap.DeleteObservedBinding(ctx, rec); delErr != nil {
		log.G(ctx).Warnf("pause: delete stale binding %s: %v", rec.SnapshotID, delErr)
	}
}

// runningHostForLostResume returns the node on which a sandbox whose pause
// binding is gone is RUNNING, or "" if none of the candidates report it.
//
// hostIP comes from this replica's process-local cache first, which on a
// multi-replica CubeMaster can still name the pre-pause node after another
// replica resumed the sandbox on a different node. The winning resume always
// rewrites the shared Redis proxy map, so that host is probed as well. When
// the sandbox is found elsewhere, the local cache is corrected so the next
// lifecycle call on this replica goes to the right node.
func runningHostForLostResume(ctx context.Context, sandboxID, hostIP string) string {
	hostIP = strings.TrimSpace(hostIP)
	candidates := []string{hostIP}
	proxyHost, pmHostID := "", ""
	if pm, ok := getSandboxProxyMapFn(ctx, sandboxID); ok && pm != nil {
		proxyHost = strings.TrimSpace(pm.HostIP)
		if proxyHost != "" && proxyHost != hostIP {
			candidates = append(candidates, proxyHost)
			pmHostID = pm.HostID
		}
	}
	for _, ip := range candidates {
		if !cubeletReportsRunning(ctx, ip, sandboxID) {
			continue
		}
		if ip != hostIP {
			log.G(ctx).Infof("resume: sandbox=%s already running on %s (local cache had %q)",
				sandboxID, ip, hostIP)
			localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
				SandboxID: sandboxID,
				HostID:    pmHostID,
				HostIP:    ip,
			})
		}
		return ip
	}
	return ""
}

// existingCrossNodeResumeTarget returns the peer a previous resume created the
// sandbox on. The shared proxy map is authoritative; the request host is a
// second candidate.
func existingCrossNodeResumeTarget(
	ctx context.Context,
	rec *pausesnap.Record,
	createReq *types.CreateCubeSandboxReq,
	hostIP string,
) (nodeID, nodeIP string, ok bool, err error) {
	if rec == nil || createRequestHasHostMount(createReq) ||
		!restoreplace.CanCrossNode(rec.Backend, rec.RemoteStatus) {
		return "", "", false, nil
	}
	originID := strings.TrimSpace(rec.NodeID)
	originIP := strings.TrimSpace(rec.NodeIP)
	type resumeCandidate struct{ hostID, hostIP string }
	var candidates []resumeCandidate
	addCandidate := func(hostID, candidateIP string) {
		hostID = strings.TrimSpace(hostID)
		candidateIP = strings.TrimSpace(candidateIP)
		isOrigin := false
		switch {
		case hostID != "" && originID != "":
			// A known stable ID wins over a reused IP.
			isOrigin = hostID == originID
		case candidateIP != "":
			isOrigin = candidateIP == originIP
		}
		if candidateIP == "" || isOrigin {
			return
		}
		for _, existing := range candidates {
			if existing.hostIP == candidateIP {
				return
			}
		}
		candidates = append(candidates, resumeCandidate{hostID: hostID, hostIP: candidateIP})
	}

	auth := sandboxRouteAuthoritative(ctx, rec.SandboxID)
	// A degraded route must earn adoption through a live probe, never a guess.
	routeInconclusive := auth.Source == routeSourceStaleFallback ||
		(auth.Source == routeSourceNone && !localcache.RouteReadHealthy())
	if routeInconclusive {
		log.G(ctx).Warnf("resume: sandbox=%s route read is not authoritative; requiring a live probe before scheduling",
			rec.SandboxID)
	}
	addCandidate(auth.Host.ID, auth.Host.IP)
	addCandidate("", hostIP)

	for _, candidate := range candidates {
		running, probeErr := probeCubeletRunning(ctx, candidate.hostIP, rec.SandboxID)
		if probeErr != nil {
			if rollbackPendingStatus(probeErr) != nil {
				return "", "", false, probeErr
			}
			if nodeInViewHealthy(candidate.hostID, candidate.hostIP) {
				return "", "", false, fmt.Errorf(
					"resume: sandbox %s may run on %s but liveness is unknown: %w",
					rec.SandboxID, candidate.hostIP, probeErr)
			}
			log.G(ctx).Warnf("resume: sandbox=%s liveness probe on %s failed and the node is not healthy: %v; not adopting",
				rec.SandboxID, candidate.hostIP, probeErr)
			continue
		}
		if !running {
			continue
		}
		nodeID = candidate.hostID
		if nodeID == "" {
			if n, found := localcache.GetNodesByIp(candidate.hostIP); found && n != nil {
				nodeID = n.ID()
			}
		}
		if nodeID == "" {
			return "", "", false, fmt.Errorf("resume: sandbox %s already runs on %s but its node id is unknown",
				rec.SandboxID, candidate.hostIP)
		}
		return nodeID, candidate.hostIP, true, nil
	}
	if routeInconclusive {
		return "", "", false, fmt.Errorf(
			"resume: sandbox %s route is not authoritative and no live instance was found; retry later",
			rec.SandboxID)
	}
	return "", "", false, nil
}

// resumeFromPauseSnapshot asks Cubelet to Create with only sandboxID + snapID;
// Cubelet expands sandbox_spec.json (incl. volume mounts) and Attaches volumes.
func resumeFromPauseSnapshot(ctx context.Context, req *types.UpdateRequest, hostIP string) *types.Res {
	rsp := &types.Res{
		Ret: &types.Ret{
			RetCode: int(errorcode.ErrorCode_Success),
			RetMsg:  errorcode.ErrorCode_Success.String(),
		},
	}
	rec, err := pausesnap.GetBySandbox(ctx, req.SandboxID)
	if err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		if errors.Is(err, pausesnap.ErrNotFound) {
			// A resume that lost the race to another resume (such as a proxy
			// wake) reaches here after the winner already
			// dropped the binding. Report "already running" so callers can
			// treat it as a no-op instead of a hard failure.
			if runningHostForLostResume(ctx, req.SandboxID, hostIP) != "" {
				rsp.Ret.RetCode = int(errorcode.MasterCode(cubeleterrorcode.ErrorCode_TaskStateInvalid))
				rsp.Ret.RetMsg = fmt.Sprintf("sandbox %s is already running", req.SandboxID)
				return rsp
			}
			rsp.Ret.RetMsg = fmt.Sprintf("no pause snapshot for sandbox %s", req.SandboxID)
			rsp.Ret.RetReason = resumeUnrecoverable
		} else {
			rsp.Ret.RetMsg = fmt.Sprintf("load pause snapshot: %v", err)
		}
		return rsp
	}
	if rec.Status == pausesnap.StatusResuming {
		doneRsp, ok := reconcileResuming(ctx, rsp, req, rec)
		if doneRsp != nil {
			return doneRsp
		}
		if !ok {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterUnavailable)
			rsp.Ret.RetMsg = "resume dispatch pending reconciliation"
			return rsp
		}
	}
	if !strings.EqualFold(strings.TrimSpace(rec.Status), pausesnap.StatusReady) {
		if isPendingPauseStatus(rec) || strings.EqualFold(strings.TrimSpace(rec.Status), pausesnap.StatusFailed) {
			healed, healErr := reconcilePendingPause(ctx, req, rec, hostIP)
			if healErr != nil {
				rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
				rsp.Ret.RetMsg = fmt.Sprintf("cannot resume: %s", healErr.Error())
				switch {
				case errors.Is(healErr, errResumeAlreadyRunning):
					rsp.Ret.RetCode = int(errorcode.MasterCode(cubeleterrorcode.ErrorCode_TaskStateInvalid))
					rsp.Ret.RetMsg = fmt.Sprintf("sandbox %s is already running", req.SandboxID)
				case errors.Is(healErr, errPauseCompleteWrite):
					rsp.Ret.RetCode = int(errorcode.ErrorCode_DBError)
				case errors.Is(healErr, errPauseResumeGone):
					rsp.Ret.RetMsg = "cannot resume: pause state is indeterminate and sandbox has exited or is missing"
					rsp.Ret.RetReason = resumeUnrecoverable
				case errors.Is(healErr, errPauseSnapshotFailed), errors.Is(healErr, errPauseResumeNoHost):
					rsp.Ret.RetReason = resumeUnrecoverable
				}
				return rsp
			}
			rec = healed
		} else {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
			msg := fmt.Sprintf("cannot resume: pause snapshot status=%s", rec.Status)
			if e := strings.TrimSpace(rec.LastError); e != "" {
				msg = fmt.Sprintf("%s (%s)", msg, e)
			}
			rsp.Ret.RetMsg = msg
			return rsp
		}
	}
	snapID := rec.SnapshotID

	createReq := loadResumeSandboxSpec(ctx, req.SandboxID)
	// An older Master could publish the peer route before recording the move.
	// Adopt only that published, running peer; never replay a reserved Create.
	if nodeID, nodeIP, ok, perr := existingCrossNodeResumeTarget(ctx, rec, createReq, hostIP); perr != nil {
		if setRollbackPending(rsp.Ret, perr) {
			return rsp
		}
		rsp.Ret.RetCode = int(errorcode.ErrorCode_SelectNodesFailed)
		rsp.Ret.RetMsg = perr.Error()
		return rsp
	} else if ok {
		route, routeErr := localcache.ReadPublishedRoute(req.SandboxID)
		if routeErr != nil || route["HostID"] != nodeID || !hasDialFields(route) {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_Conflict)
			rsp.Ret.RetMsg = "running peer route is not confirmed"
			return rsp
		}
		marker, err := pausesnap.BeginResume(ctx, req.SandboxID, snapID, nodeID, nodeIP, uuid.NewString())
		if err == nil && req.Timeout != nil && *req.Timeout != 0 {
			err = rebaseResumePolicyWithRetry(ctx, req)
		}
		if err == nil {
			err = commitResumeMove(ctx, req.SandboxID, nodeID, nodeIP, createReq)
		}
		if err != nil {
			// No new VM was created by this adoption attempt, so rolling back
			// RESUMING lets a retry adopt the running peer cleanly.
			if marker != "" {
				if revErr := pausesnap.RevertResume(ctx, req.SandboxID, snapID, marker); revErr != nil {
					log.G(ctx).Warnf("resume %s: revert RESUMING after peer adoption failure failed: %v", req.SandboxID, revErr)
				}
			}
			rsp.Ret.RetCode = int(errorcode.ErrorCode_DBError)
			rsp.Ret.RetMsg = "durable placement update for the running peer failed"
			log.G(ctx).Errorf("resume %s: %v", req.SandboxID, err)
			return rsp
		}
		// Republish so every replica follows the adopted host.
		publishSandboxRouteInvalidateFn(ctx, req.SandboxID)
		localcache.SetSandboxCache(req.SandboxID, &localcache.SandboxCache{
			SandboxID: req.SandboxID,
			HostID:    nodeID,
			HostIP:    nodeIP,
		})
		if req.Timeout != nil && *req.Timeout != 0 {
			syncNodeIdleTimerFromStore(ctx, req.SandboxID, nodeID, nodeIP, rec.InstanceType)
		}
		return finishResume(ctx, rsp, req, rec, createReq, marker, nodeID, nodeIP)
	}
	volumeIDs, err := resumePluginVolumeIDs(rec.PluginVolumeIDs, createReq)
	if err != nil {
		rsp.Ret.RetReason = resumeUnrecoverable
	} else {
		err = validatePauseResumeVolumes(volumeIDs)
		if errors.Is(err, errVolumeNotFound) {
			rsp.Ret.RetReason = resumeUnrecoverable
		}
	}
	if err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterParamsError)
		rsp.Ret.RetMsg = err.Error()
		return rsp
	}

	instanceType := strings.TrimSpace(req.InstanceType)
	if instanceType == "" {
		instanceType = rec.InstanceType
	}
	if instanceType == "" {
		instanceType = cubebox.InstanceType_cubebox.String()
	}

	placeIn := pauseResumePlacementInput(rec, instanceType, createReq, req.DistributionScope)
	canMove := !placeIn.PinToOrigin && restoreplace.CanCrossNode(placeIn.Backend, placeIn.RemoteStatus)
	var (
		placement      *restoreplace.Placement
		targetIP       string
		targetNodeID   string
		crossNode      bool
		cubeletReq     *cubebox.RunCubeSandboxRequest
		calleeEndpoint string
		marker         string
		resumePolicyID string
		result         volumeCreateResult
		excluded       []string
	)
	resumeTimeout, hasResumeTimeout := 0, false
	if secs, tErr := resolveResumeTimeoutSeconds(ctx, req); tErr == nil {
		resumeTimeout = secs
		hasResumeTimeout = true
		resumePolicyID = uuid.NewString()
	}
	for attempt := 0; attempt < maxResumePlacementAttempts; attempt++ {
		var perr error
		if attempt == 0 {
			placement, perr = resumePlacement(ctx, placeIn)
			if perr != nil {
				if errors.Is(perr, restoreplace.ErrScopeUnsatisfiable) {
					rsp.Ret.RetCode = int(errorcode.ErrorCode_Conflict)
				} else {
					rsp.Ret.RetCode = int(errorcode.ErrorCode_SelectNodesFailed)
				}
				rsp.Ret.RetMsg = perr.Error()
				return rsp
			}
		} else {
			placeIn.ExcludeNodes = append([]string(nil), excluded...)
			placement, perr = decidePauseResumePlacementFn(ctx, placeIn)
			if perr != nil {
				log.G(ctx).Infof("resume-from-pause: no further node for sandbox=%s: %v", req.SandboxID, perr)
				break
			}
		}
		targetIP = strings.TrimSpace(hostIP)
		targetNodeID = strings.TrimSpace(rec.NodeID)
		if rec.NodeIP != "" {
			targetIP = rec.NodeIP
		}
		if placement != nil {
			if id := strings.TrimSpace(placement.NodeID); id != "" {
				targetNodeID = id
			}
			if ip := strings.TrimSpace(placement.NodeIP); ip != "" {
				targetIP = ip
			}
		}
		targetIP = localcache.ResolveNodeIP(targetNodeID, targetIP)
		if targetIP == "" {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_SelectNodesFailed)
			rsp.Ret.RetMsg = "resume placement returned no host IP"
			return rsp
		}
		crossNode = placement != nil && placement.CrossNode
		cubeletReq = resumeCreateRequest(req, rec, instanceType, snapID)
		if hasResumeTimeout {
			cubeletReq.Annotations[idleAnnoPolicyID] = resumePolicyID
			cubeletReq.Annotations[idleAnnoTimeoutSeconds] = strconv.Itoa(resumeTimeout)
		}
		fillResumeRecreateFields(ctx, req.SandboxID, cubeletReq, createReq)
		calleeEndpoint = cubelet.GetCubeletAddr(targetIP)
		if crossNode {
			log.G(ctx).Infof("resume-from-pause: cross-node sandbox=%s snap=%s origin=%s target=%s",
				req.SandboxID, snapID, rec.NodeIP, targetIP)
		} else {
			log.G(ctx).Infof("resume-from-pause: sandbox=%s snap=%s host=%s", req.SandboxID, snapID, targetIP)
		}
		if attempt == 0 {
			ctx = enterResumeRuntimeStage(ctx, req.SandboxID, snapID, targetIP, rec.Backend, crossNode)
		}
		// Reserve before dispatch so a lost response cannot cause another restore.
		marker = ""
		result, err = createWithDispatchGuard(ctx, calleeEndpoint, cubeletReq, volumeIDs, func() error {
			var markErr error
			marker, markErr = pausesnap.BeginResume(ctx, req.SandboxID, snapID, targetNodeID, targetIP, cubeletReq.RequestID)
			return markErr
		})
		if err != nil || result.rsp.GetRet() == nil || result.createdSandboxID != "" || !resumeCapacityRejected(result.rsp) || !canMove || attempt+1 == maxResumePlacementAttempts {
			break
		}
		if marker != "" {
			if revErr := pausesnap.RevertResume(ctx, req.SandboxID, snapID, marker); revErr != nil {
				log.G(ctx).Warnf("resume %s: revert RESUMING before capacity retry failed: %v", req.SandboxID, revErr)
				break
			}
			marker = ""
		}
		log.G(ctx).Infof("resume-from-pause: sandbox=%s node=%s/%s rejected for capacity; trying another node",
			req.SandboxID, targetNodeID, targetIP)
		excluded = append(excluded, targetNodeID, targetIP)
	}
	cubeRsp, guarded := result.rsp, result.guarded
	cleanedUp := false
	if guarded && result.createdSandboxID != "" && (err != nil || volumeCreateReportFailed(cubeRsp)) {
		if cleanupFailedPauseResume(ctx, calleeEndpoint, cubeletReq, result.createdSandboxID) {
			cleanedUp = true
			if same, originIP := samePauseHost(rec.NodeID, rec.NodeIP, targetNodeID, targetIP); !same && originIP != "" {
				// Only the origin needs a tombstone for the retained pause binding.
				if cleanupErr := pausesnap.DropPausedTombstone(ctx, req.RequestID, result.createdSandboxID, targetIP); cleanupErr != nil {
					log.G(ctx).Warnf("pause resume failover: drop target tombstone sandbox=%s target=%s: %v", result.createdSandboxID, targetIP, cleanupErr)
				}
			}
		}
	}
	if err != nil || cubeRsp == nil {
		if marker != "" && (cleanedUp || result.releasedBeforeDispatch) {
			revertCtx := ctx
			if result.releasedBeforeDispatch {
				var cancel context.CancelFunc
				revertCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
				defer cancel()
			}
			if revErr := pausesnap.RevertResume(revertCtx, req.SandboxID, snapID, marker); revErr != nil {
				log.G(ctx).Warnf("resume %s: failed to revert RESUMING to READY: %v", req.SandboxID, revErr)
			}
		}
		rsp.Ret.RetCode = int(errorcode.ErrorCode_ReqCubeAPIFailed)
		if err != nil {
			rsp.Ret.RetMsg = err.Error()
			if status, ok := ret.FromError(err); guarded && ok {
				rsp.Ret.RetCode = int(status.Code())
			}
		} else {
			rsp.Ret.RetMsg = "cubelet create response is nil"
		}
		return rsp
	}
	if cubeRsp.GetRet() == nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_Unknown)
		rsp.Ret.RetMsg = "cubelet create response ret is nil"
		return rsp
	}
	rsp.Ret.RetCode = int(cubeRsp.GetRet().GetRetCode())
	rsp.Ret.RetMsg = cubeRsp.GetRet().GetRetMsg()
	if rsp.Ret.RetCode != int(errorcode.ErrorCode_Success) {
		// Even a failed Create without a sandbox ID can still own resources.
		// Keep its target until reconciliation confirms cleanup has finished.
		if resumeRollbackPending(cubeRsp) {
			return rsp
		}
		// Roll RESUMING back to READY only when Create did not leave an
		// uncleaned instance behind (no createdSandboxID or cleanup confirmed).
		if marker != "" && (!guarded || result.createdSandboxID == "" || cleanedUp) {
			if revErr := pausesnap.RevertResume(ctx, req.SandboxID, snapID, marker); revErr != nil {
				log.G(ctx).Warnf("resume %s: revert RESUMING after Cubelet rejection failed: %v", req.SandboxID, revErr)
			}
		}
		return rsp
	}
	if marker == "" || cubeRsp.GetRequestID() != cubeletReq.RequestID || cubeRsp.GetSandboxID() != req.SandboxID {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_Unknown)
		rsp.Ret.RetMsg = "resume Create receipt does not identify the reserved attempt"
		return rsp
	}
	ctx = enterResumeFinalizeStage(ctx, req.SandboxID, snapID, targetIP, rec.Backend, crossNode)
	if !guarded {
		volrefcount.ApplyFromExtInfo(ctx, cubeRsp.GetExtInfo())
	}

	if err := rebaseResumePolicyWithRetry(withPresetPolicyID(ctx, resumePolicyID), req); err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_DBError)
		rsp.Ret.RetMsg = fmt.Sprintf("sandbox resumed but idle policy update failed: %v", err)
		return rsp
	}
	if err := refreshProxyMapAfterResume(ctx, req.SandboxID, targetNodeID, targetIP, cubeRsp); err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_DBError)
		rsp.Ret.RetMsg = fmt.Sprintf("refreshSandboxProxyMap after resume fail:%s", err.Error())
		return rsp
	}
	if crossNode {
		if err := commitResumeMove(ctx, req.SandboxID, targetNodeID, targetIP, createReq); err != nil {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_DBError)
			rsp.Ret.RetMsg = "sandbox resumed but durable placement update failed"
			log.G(ctx).Errorf("resume %s: %v", req.SandboxID, err)
			return rsp
		}
	}
	if !hasResumeTimeout {
		syncNodeIdleTimerFromStore(ctx, req.SandboxID, targetNodeID, targetIP, instanceType)
	}
	return finishResume(ctx, rsp, req, rec, createReq, marker, targetNodeID, targetIP)
}

// reconcileResuming resolves an interrupted RESUMING reservation while the
// caller holds sandboxlock:
//   - If the recorded target confirms the VM never started (absent on cross-node
//     target, or still PAUSED on origin), revert RESUMING -> READY so the caller
//     can proceed cleanly.
//   - If the recorded target reports the exact reserved attempt is already
//     RUNNING (matched resume request_id, or already published dialable route),
//     complete the remaining policy, route, placement, and FinishResume steps
//     without dispatching a second Create.
//   - On probe timeout, missing route/IP, or unconfirmed state, keep RESUMING.
func reconcileResuming(ctx context.Context, rsp *types.Res, req *types.UpdateRequest, rec *pausesnap.Record) (*types.Res, bool) {
	dispatch, ok := pausesnap.ParseResumeMarker(rec.LastError)
	if !ok || dispatch.NodeIP == "" {
		return nil, false
	}
	probeIP := localcache.ResolveNodeIP(dispatch.NodeID, dispatch.NodeIP)
	item, container, probeErr := probeCubeletSandboxItem(ctx, probeIP, req.SandboxID)
	if probeErr != nil {
		if setRollbackPending(rsp.Ret, probeErr) {
			return rsp, false
		}
		return nil, false
	}
	sameHost, _ := samePauseHost(rec.NodeID, rec.NodeIP, dispatch.NodeID, probeIP)
	if container == nil || (sameHost && container.GetState() == cubebox.ContainerState_CONTAINER_PAUSED) {
		if revErr := pausesnap.RevertResume(ctx, req.SandboxID, rec.SnapshotID, rec.LastError); revErr != nil {
			return nil, false
		}
		log.G(ctx).Warnf("resume: reverted interrupted RESUMING binding sandbox=%s snap=%s target=%s back to READY",
			req.SandboxID, rec.SnapshotID, probeIP)
		rec.Status = pausesnap.StatusReady
		rec.LastError = ""
		return nil, true
	}
	if container.GetState() != cubebox.ContainerState_CONTAINER_RUNNING {
		return nil, false
	}

	labels := item.GetLabels()
	matchedReq := labels[resumeRequestIDLabel] != "" && labels[resumeRequestIDLabel] == dispatch.RequestID
	route, routeErr := localcache.ReadPublishedRoute(req.SandboxID)
	routeReady := routeErr == nil && route["HostID"] == dispatch.NodeID && hasDialFields(route)
	if !matchedReq && !routeReady {
		return nil, false
	}

	if err := rebaseResumePolicyWithRetry(ctx, req); err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_DBError)
		rsp.Ret.RetMsg = fmt.Sprintf("sandbox resumed but idle policy update failed: %v", err)
		return rsp, false
	}
	if !routeReady {
		sandboxIP := strings.TrimSpace(labels[cubeletSandboxIPLabel])
		if sandboxIP == "" {
			return nil, false
		}
		synth := &cubebox.RunCubeSandboxResponse{
			SandboxIP:    sandboxIP,
			PortMappings: item.GetPortMappings(),
		}
		if err := refreshProxyMapAfterResume(ctx, req.SandboxID, dispatch.NodeID, probeIP, synth); err != nil {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_DBError)
			rsp.Ret.RetMsg = fmt.Sprintf("refreshSandboxProxyMap after resume fail:%s", err.Error())
			return rsp, false
		}
	}
	createReq := loadResumeSandboxSpec(ctx, req.SandboxID)
	if !sameHost {
		if err := commitResumeMove(ctx, req.SandboxID, dispatch.NodeID, probeIP, createReq); err != nil {
			rsp.Ret.RetCode = int(errorcode.ErrorCode_DBError)
			rsp.Ret.RetMsg = "sandbox resumed but durable placement update failed"
			log.G(ctx).Errorf("resume %s: %v", req.SandboxID, err)
			return rsp, false
		}
	}
	syncNodeIdleTimerFromStore(ctx, req.SandboxID, dispatch.NodeID, probeIP, rec.InstanceType)
	localcache.SetSandboxCache(req.SandboxID, &localcache.SandboxCache{
		SandboxID: req.SandboxID,
		HostID:    dispatch.NodeID,
		HostIP:    probeIP,
	})
	log.G(ctx).Infof("resume: reconciled interrupted RESUMING sandbox=%s snap=%s target=%s",
		req.SandboxID, rec.SnapshotID, probeIP)
	return finishResume(ctx, rsp, req, rec, createReq, rec.LastError, dispatch.NodeID, probeIP), true
}

func rebaseResumePolicyWithRetry(ctx context.Context, req *types.UpdateRequest) error {
	bf := &wait.Backoff{Steps: 3, Duration: 100 * time.Millisecond, Factor: 2, Jitter: 0.3}
	return retry.DoWithBackoff(func() error { return rebaseResumePolicy(ctx, req) }, bf)
}

func commitResumeMove(ctx context.Context, sandboxID, targetNodeID, targetIP string, createReq *types.CreateCubeSandboxReq) error {
	restartPolicy := ""
	if createReq != nil {
		restartPolicy = createReq.RestartPolicy
	}
	return commitSandboxMove(ctx, sandboxID, targetNodeID, targetIP, restartPolicy, "", nil, nil, nil)
}

func finishResume(ctx context.Context, rsp *types.Res, req *types.UpdateRequest, rec *pausesnap.Record,
	createReq *types.CreateCubeSandboxReq, marker, targetNodeID, targetIP string) *types.Res {
	proxyErr := cubeproxy.InvalidateBackendCache(ctx, req.SandboxID, targetIP)

	// After Create the sandbox has a private rootfs, while reflink memory
	// restore may still use the pause package. The origin's PAUSED tombstone
	// goes synchronously: a quick Pause and Resume back onto origin would
	// otherwise meet it. Package cleanup runs in the background; Cubelet
	// no-ops while a live sandbox still restores from that catalog and GCs it
	// on the next Pause or Destroy.
	origin, packageNode := pausePackageNodes(rec.NodeID, rec.NodeIP, targetNodeID, targetIP, rec.Backend)
	if origin != "" {
		if err := pausesnap.DropPausedTombstone(ctx, req.RequestID, req.SandboxID, origin); err != nil {
			log.G(ctx).Errorf("resume: sandbox %s runs on %s but origin %s still holds its PAUSED tombstone: %v",
				req.SandboxID, targetIP, origin, err)
		}
	}
	cleanupPausePackageAfterResume(ctx, req.RequestID, req.SandboxID, packageNode, rec.SnapshotID, rec.Backend)

	// Binding must go so the next Pause can allocate a new id.
	if err := pausesnap.FinishResume(ctx, req.SandboxID, rec.SnapshotID, marker); err != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_DBError)
		rsp.Ret.RetMsg = "sandbox resumed but binding finalization is unconfirmed"
		return rsp
	}

	if proxyErr != nil {
		rsp.Ret.RetCode = int(errorcode.ErrorCode_MasterInternalError)
		rsp.Ret.RetMsg = fmt.Sprintf(
			"sandbox %s resumed on %s but CubeProxy kept its pre-pause route and will not reach it: %v",
			req.SandboxID, targetIP, proxyErr)
		log.G(ctx).Errorf("resume: %s", rsp.Ret.RetMsg)
	} else if lifecyclePublisher.EnabledFor(webhook.TypeResumed) {
		template, fields := webhook.PrepareLifecycle(createReq)
		fields.ResumeMode = "restore"
		lifecyclePublisher.Publish(webhook.TypeResumed, req.SandboxID, template, fields)
	}
	return rsp
}

func cleanupFailedPauseResume(ctx context.Context, endpoint string, create *cubebox.RunCubeSandboxRequest, sandboxID string) bool {
	// Keep the snapshot and binding so the user can still Resume. Run on the
	// original target before releasing the Resume lock, not via the async
	// user-Delete worker, which can delete the snapshot on the origin.
	rsp, err := cubelet.Destroy(context.WithoutCancel(ctx), endpoint, &cubebox.DestroyCubeSandboxRequest{
		RequestID:   create.GetRequestID(),
		SandboxID:   sandboxID,
		Filter:      &cubebox.CubeSandboxFilter{InstanceType: create.GetInstanceType()},
		Annotations: map[string]string{constants.CubeAnnotationPauseKeepTombstone: "true"},
	})
	if err != nil || rsp.GetRet() == nil {
		log.G(ctx).Errorf("pause resume failover destroy outcome unknown sandbox=%s endpoint=%s: %v", sandboxID, endpoint, err)
		return false
	} else if code := rsp.GetRet().GetRetCode(); code != cubeleterrorcode.ErrorCode_Success && code != cubeleterrorcode.ErrorCode_OK {
		log.G(ctx).Errorf("pause resume failover destroy failed sandbox=%s endpoint=%s code=%v", sandboxID, endpoint, code)
		return false
	}
	// Create's +1 may not have been applied. Do not apply Destroy's deltas
	// separately or release the outstanding reservation from this reply.
	return true
}

// samePauseHost reports whether target refers to the pause origin node.
// Prefer stable NodeIDs when both are known; otherwise resolve the origin IP
// via localcache so node re-registration does not look like a different host.
func samePauseHost(originNodeID, originNodeIP, targetNodeID, targetIP string) (same bool, originIP string) {
	originIP = strings.TrimSpace(localcache.ResolveNodeIP(originNodeID, originNodeIP))
	targetIP = strings.TrimSpace(targetIP)
	originID := strings.TrimSpace(originNodeID)
	targetID := strings.TrimSpace(targetNodeID)
	if originID != "" && targetID != "" {
		return originID == targetID, originIP
	}
	return originIP != "" && originIP == targetIP, originIP
}

// pausePackageNodes returns the origin to drop a PAUSED tombstone on (empty
// for same-node) and the node that should evaluate pause-package cleanup.
// Cross-node shared-remote cleanup (JFS, cubestor) goes to the target so its
// live-sandbox keep gate retains the shared package until the next Pause or
// Destroy instead of deleting remote images out from under the resumed VM.
func pausePackageNodes(originNodeID, originNodeIP, targetNodeID, targetIP, backend string) (origin, packageNode string) {
	same, originIP := samePauseHost(originNodeID, originNodeIP, targetNodeID, targetIP)
	if same || originIP == "" {
		return "", targetIP
	}
	if constants.IsSharedRemoteBackend(backend) {
		return originIP, targetIP
	}
	return originIP, originIP
}

const resumePackageCleanupTimeout = 2 * time.Minute

// cleanupPausePackageAfterResume drops the pause package without holding up
// the Resume response. A failed or interrupted cleanup leaves the package to
// Cubelet's next-Pause / Destroy GC, as a failed synchronous one did.
var cleanupPausePackageAfterResume = func(ctx context.Context, requestID, sandboxID, nodeIP, snapshotID, backend string) {
	ctx = context.WithoutCancel(ctx)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, resumePackageCleanupTimeout)
		defer cancel()
		if err := pausesnap.CleanupPauseSnapshot(ctx, requestID, nodeIP, snapshotID, backend); err != nil {
			log.G(ctx).Errorf("resume: sandbox %s is running but pause package %s on %s was not deleted: %v",
				sandboxID, snapshotID, nodeIP, err)
		}
	}()
}

// loadResumeSandboxSpec is the single sandboxspec.Get on the Resume path.
// Placement (host-mount pin) and thin-Create network fallback share the result.
func loadResumeSandboxSpec(ctx context.Context, sandboxID string) *types.CreateCubeSandboxReq {
	createReq, err := sandboxspec.Get(ctx, sandboxID)
	if err != nil {
		if !errors.Is(err, sandboxspec.ErrSandboxSpecNotFound) && !errors.Is(err, sandboxspec.ErrSandboxSpecStoreNotReady) {
			log.G(ctx).Warnf("resume: load sandboxspec for %s: %v", sandboxID, err)
		}
		return nil
	}
	return createReq
}

func fillResumeRecreateFields(ctx context.Context, sandboxID string, out *cubebox.RunCubeSandboxRequest, createReq *types.CreateCubeSandboxReq) {
	if out == nil || createReq == nil {
		return
	}
	out.CubeNetworkConfig = mapCubeNetworkConfig(createReq.CubeNetworkConfig)
	if nt := strings.TrimSpace(createReq.NetworkType); nt != "" {
		out.NetworkType = nt
	}
	if rh := strings.TrimSpace(createReq.RuntimeHandler); rh != "" {
		out.RuntimeHandler = rh
	}
	if err := getExposedPorts(createReq, out); err != nil {
		// Non-fatal: Cubelet may still recover ports from packed annotations.
		log.G(ctx).Warnf("resume: restore exposed_ports from sandboxspec for %s: %v", sandboxID, err)
	}
	if err := applyRestartPolicy(createReq, out); err != nil {
		log.G(ctx).Warnf("resume: restore restart policy for %s: %v", sandboxID, err)
	}
	copyResumePluginAnnotations(out, createReq)
}

// copyResumePluginAnnotations puts the cold-start plugin volume records onto
// the thin Resume request. The pause package already contains those volumes;
// Resume rejects the package when the request does not list the same sources.
func copyResumePluginAnnotations(out *cubebox.RunCubeSandboxRequest, createReq *types.CreateCubeSandboxReq) {
	if out == nil || createReq == nil || len(createReq.Annotations) == 0 {
		return
	}
	if out.Annotations == nil {
		out.Annotations = map[string]string{}
	}
	for _, key := range []string{AnnotationPluginVolumeSources, AnnotationPluginVolumeMounts} {
		if strings.TrimSpace(out.Annotations[key]) != "" {
			continue
		}
		if strings.TrimSpace(createReq.Annotations[key]) == "" {
			continue
		}
		out.Annotations[key] = createReq.Annotations[key]
	}
}

// refreshProxyMapAfterResume rewrites sandbox→backend routing, keeping policy
// fields from the pre-pause entry and leaving the old route on write failure.
func refreshProxyMapAfterResume(ctx context.Context, sandboxID, hostID, hostIP string, cubeRsp *cubebox.RunCubeSandboxResponse) error {
	sandboxID = strings.TrimSpace(sandboxID)
	hostID = strings.TrimSpace(hostID)
	hostIP = strings.TrimSpace(hostIP)
	if sandboxID == "" || hostIP == "" || cubeRsp == nil {
		return fmt.Errorf("missing sandboxID/hostIP/create response")
	}

	if hostID == "" {
		if n, ok := localcache.GetNodesByIp(hostIP); ok && n != nil {
			hostID = n.ID()
		}
	}

	proxy := &proxytypes.SandboxProxyMap{
		HostID:             hostID,
		HostIP:             hostIP,
		SandboxID:          sandboxID,
		SandboxIP:          strings.TrimSpace(cubeRsp.GetSandboxIP()),
		SandboxPort:        "8080",
		CreatedAt:          strconv.FormatInt(time.Now().UnixNano(), 10),
		AllowPublicTraffic: true,
	}
	if access, wake := ctx.Value(wakeAccessKey{}).(map[string]string); wake {
		proxy.AllowPublicTraffic = access["AllowPublicTraffic"] != "false"
		proxy.TrafficAccessToken = access["TrafficAccessToken"]
		proxy.MaskRequestHost = access["MaskRequestHost"]
		if access["CreatedAt"] != "" {
			proxy.CreatedAt = access["CreatedAt"]
		}
		if access["SandboxPort"] != "" {
			proxy.SandboxPort = access["SandboxPort"]
		}
	} else if prev, ok := getSandboxProxyMapFn(ctx, sandboxID); ok && prev != nil {
		proxy.AllowPublicTraffic = prev.AllowPublicTraffic
		proxy.TrafficAccessToken = prev.TrafficAccessToken
		proxy.MaskRequestHost = prev.MaskRequestHost
		if strings.TrimSpace(prev.CreatedAt) != "" {
			proxy.CreatedAt = prev.CreatedAt
		}
		if strings.TrimSpace(prev.SandboxPort) != "" {
			proxy.SandboxPort = prev.SandboxPort
		}
	} else {
		// Pause keeps AllowPublicTraffic and TrafficAccessToken on the route.
		// A missing or unreadable previous route cannot prove the sandbox was
		// public, so refuse to rewrite it with the public default.
		return fmt.Errorf("cannot resume: proxy route unavailable for sandbox %s", sandboxID)
	}
	if proxy.SandboxIP == "" {
		return fmt.Errorf("cubelet create response missing SandboxIP")
	}

	if cfg := config.GetConfig(); cfg != nil && cfg.CubeletConf != nil && cfg.CubeletConf.EnableExposedPort {
		ports := make(map[string]string, len(cubeRsp.GetPortMappings()))
		for _, m := range cubeRsp.GetPortMappings() {
			if m == nil {
				continue
			}
			ports[strconv.FormatInt(int64(m.GetContainerPort()), 10)] = strconv.FormatInt(int64(m.GetHostPort()), 10)
		}
		proxy.ContainerToHostPorts = ports
		if len(ports) == 0 {
			log.G(ctx).Warnf("resume: no port mapping in create response sandbox=%s", sandboxID)
		}
	}

	// Retry to ride out Cluster transport errors and short Redis failovers.
	bf := &wait.Backoff{Steps: 3, Duration: 100 * time.Millisecond, Factor: 2, Jitter: 0.3}
	if err := retry.DoWithBackoff(func() error { return rewriteSandboxProxyMapFn(ctx, proxy) }, bf); err != nil {
		return err
	}
	// Write back the new host; the publish echo only expired the entry.
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID, HostID: proxy.HostID, HostIP: proxy.HostIP,
	})
	log.G(ctx).Infof("resume: refreshed proxy map sandbox=%s host=%s sandboxIP=%s ports=%v",
		sandboxID, hostIP, proxy.SandboxIP, proxy.ContainerToHostPorts)
	return nil
}

// validatePauseResumeVolumes ensures plugin volumes released at Pause still
// exist before Resume Create/Attach.
// Older and timed-out Pause bindings can be missing shared volumes.
func resumePluginVolumeIDs(savedIDs []string, spec *types.CreateCubeSandboxReq) ([]string, error) {
	if spec == nil {
		return savedIDs, nil
	}
	var mounts []pluginVolumeMountEntry
	if raw := spec.Annotations[AnnotationPluginVolumeMounts]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &mounts); err != nil {
			return nil, fmt.Errorf("cannot resume: invalid stored plugin volume mounts: %w", err)
		}
	}
	ids := append([]string(nil), savedIDs...)
	for _, mount := range mounts {
		ids = append(ids, strings.TrimSpace(mount.Name))
	}
	for _, v := range spec.Volumes {
		if v != nil && (v.VolumeSource == nil || v.VolumeSource.PluginVolume != nil) {
			ids = append(ids, v.Name)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

func validatePauseResumeVolumes(volumeIDs []string) error {
	for _, vid := range volumeIDs {
		vid = strings.TrimSpace(vid)
		if vid == "" {
			continue
		}
		if _, err := resolveVolumeRecord(vid); err != nil {
			return fmt.Errorf("cannot resume: volume %s is unavailable (%w)", vid, err)
		}
	}
	return nil
}

// pauseBindingHost returns the node a pause binding points at.
func pauseBindingHost(ctx context.Context, sandboxID string) (string, string, bool) {
	if rec, err := pausesnap.GetBySandbox(ctx, sandboxID); err == nil && rec != nil && rec.NodeIP != "" {
		return rec.NodeID, rec.NodeIP, true
	}
	return "", "", false
}

// validateDistributionScope rejects blank entries so callers get an explicit
// parameter error rather than silently failing open to unrestricted placement.
func validateDistributionScope(scope []string) error {
	for _, item := range scope {
		if strings.TrimSpace(item) == "" {
			return errors.New("distribution_scope entries must not be empty")
		}
	}
	return nil
}

// resumePlacement returns where Resume should Create. Same-node cases
// (XFS, remote backend not remote-ready, host-mount) use the pause row's node
// and never require the in-memory heartbeat cache to be populated, unless
// in.RequestedScope explicitly excludes the origin node. Only remote-ready
// shared backends may leave the origin via restoreplace.Decide.
func resumePlacement(ctx context.Context, in restoreplace.Input) (*restoreplace.Placement, error) {
	if reason := restoreplace.CrossNodeBlockedReason(in); reason != "" {
		if len(in.RequestedScope) > 0 && !restoreplace.OriginMatchesScope(in.OriginNodeID, in.OriginNodeIP, in.RequestedScope) {
			originDesc := strings.TrimSpace(in.OriginNodeID)
			if originDesc == "" {
				originDesc = strings.TrimSpace(in.OriginNodeIP)
			}
			if originDesc == "" {
				originDesc = "unknown"
			}
			return nil, fmt.Errorf("%w: sandbox is pinned to origin node %s (%s) and cannot resume in requested distribution_scope %v",
				restoreplace.ErrScopeUnsatisfiable, originDesc, reason, in.RequestedScope)
		}
		return &restoreplace.Placement{
			NodeID:    strings.TrimSpace(in.OriginNodeID),
			NodeIP:    strings.TrimSpace(in.OriginNodeIP),
			CrossNode: false,
		}, nil
	}
	return decidePauseResumePlacementFn(ctx, in)
}

func pauseResumePlacementInput(rec *pausesnap.Record, instanceType string, createReq *types.CreateCubeSandboxReq, requestedScope []string) restoreplace.Input {
	in := restoreplace.Input{
		InstanceType: instanceType,
		PinToOrigin:  createRequestHasHostMount(createReq),
	}
	if len(requestedScope) > 0 {
		in.RequestedScope = append([]string(nil), requestedScope...)
	}
	if rec != nil {
		in.SnapshotID = rec.SnapshotID
		in.Backend = rec.Backend
		in.RemoteStatus = rec.RemoteStatus
		in.OriginNodeID = rec.NodeID
		in.OriginNodeIP = rec.NodeIP
		in.OriginHostFactsJSON = rec.OriginHostFactsJSON
		in.SourceMachineType = nodemeta.ResolveSourceMachineType(rec.NodeID, rec.NodeIP, rec.OriginMachineType)
	}
	if createReq != nil && config.GetConfig() != nil {
		if reqRes, rerr := checkAndGetReqResource(createReq); rerr == nil {
			in.ReqRes = reqRes
		}
	}
	return in
}
