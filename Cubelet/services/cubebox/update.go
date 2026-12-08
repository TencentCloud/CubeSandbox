// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/ttrpc"
	"google.golang.org/protobuf/proto"

	"github.com/tencentcloud/CubeSandbox/Cubelet/network"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/recov"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/telemetry"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func (s *service) Update(ctx context.Context, req *cubebox.UpdateCubeSandboxRequest) (*cubebox.UpdateCubeSandboxResponse, error) {
	// Destroy owns its lifecycle lock and deadline; never nest that lock inside Update.
	if req.GetAnnotations()[constants.MasterAnnotationsUpdateAction] == cubebox.UpdateActionIdleDestroy {
		res, err := s.destroy(ctx, &cubebox.DestroyCubeSandboxRequest{RequestID: req.RequestID, SandboxID: req.SandboxID, Annotations: req.Annotations}, true)
		if res == nil {
			return nil, err
		}
		return &cubebox.UpdateCubeSandboxResponse{RequestID: res.RequestID, Ret: res.Ret, ExtInfo: res.ExtInfo}, err
	}
	rsp := &cubebox.UpdateCubeSandboxResponse{
		RequestID: req.RequestID,
		Ret:       &errorcode.Ret{RetCode: errorcode.ErrorCode_Success},
	}
	ctx = telemetry.ExtractGRPC(ctx)
	action := req.GetAnnotations()[constants.MasterAnnotationsUpdateAction]
	var pauseRoot trace.Span
	if action == constants.UpdateActionPause || action == cubebox.UpdateActionIdlePause {
		ctx, pauseRoot = telemetry.Start(ctx, telemetry.SpanPause,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(
				attribute.String(telemetry.AttrRequestID, req.GetRequestID()),
				attribute.String(telemetry.AttrSandboxID, req.GetSandboxID()),
				attribute.String(telemetry.AttrAction, action),
			))
		// Registered before the logging defer so it ends last, once rsp is final.
		defer func() { telemetry.EndWithCode(pauseRoot, int(rsp.GetRet().GetRetCode())) }()
	}
	rt := &CubeLog.RequestTrace{
		Action:       "Update",
		RequestID:    req.RequestID,
		Caller:       constants.CubeboxServiceID.ID(),
		Callee:       s.engine.ID(),
		CalleeAction: "Update",
		InstanceID:   req.SandboxID,
	}
	ctx = CubeLog.WithRequestTrace(ctx, rt)
	log.G(ctx).Infof("Update:%s", redactUpdateRequest(req))
	start := time.Now()
	defer func() {
		if !ret.IsSuccessCode(rsp.Ret.RetCode) {
			log.G(ctx).WithFields(map[string]interface{}{
				"RetCode": int64(rsp.Ret.RetCode),
			}).Errorf("Update fail:%+v", rsp)
		}
		rt.Cost = time.Since(start)
		rt.RetCode = int64(rsp.Ret.RetCode)
		CubeLog.Trace(rt)
	}()

	if req.SandboxID == "" {
		rsp.Ret.RetMsg = "must provide container name"
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		return rsp, nil
	}

	if req.Annotations == nil {
		rsp.Ret.RetMsg = "must provide Annotations"
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		return rsp, nil
	}

	if action == "" {
		rsp.Ret.RetMsg = "must provide update action"
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		return rsp, nil
	}
	rt.CalleeAction = action

	var pauseLockSpan trace.Span
	if pauseRoot != nil {
		_, pauseLockSpan = telemetry.StartIfTraced(ctx, telemetry.SpanPauseLock,
			trace.WithAttributes(attribute.String(telemetry.AttrSandboxID, req.SandboxID)))
	}
	var unlock func()
	if action == cubebox.UpdateActionIdlePause {
		var err error
		unlock, err = s.sandboxLifecycleLocks.LockContext(ctx, req.SandboxID)
		if err != nil {
			if pauseLockSpan != nil {
				pauseLockSpan.End()
			}
			rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
			rsp.Ret.RetMsg = err.Error()
			rsp.ExtInfo = map[string][]byte{cubebox.ExtIdleActionNotStarted: []byte("1")}
			return rsp, nil
		}
	} else {
		unlock = s.sandboxLifecycleLocks.Lock(req.SandboxID)
	}
	if pauseLockSpan != nil {
		pauseLockSpan.End()
	}
	defer unlock()
	defer recov.HandleCrash(func(panicError interface{}) {
		log.G(ctx).Fatalf("Update panic info:%s, stack:%s", panicError, string(debug.Stack()))
		rsp.Ret.RetMsg = fmt.Sprintf("Update panic info:%s", panicError)
		rsp.Ret.RetCode = errorcode.ErrorCode_Unknown
	})

	sb, err := s.cubeboxMgr.cubeboxManger.Get(ctx, req.SandboxID)
	if err != nil {
		if action == constants.UpdateActionResume {
			rsp.Ret.RetMsg = "pause resume is owned by CubeMaster Create; Update(resume) is not supported"
			rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
			return rsp, nil
		}
		if errors.Is(err, utils.ErrorKeyNotFound) || errors.Is(err, utils.ErrorBucketNotFound) {
			switch action {
			case constants.UpdateActionAttachVolumeStatus:
				return s.attachVolumeStatus(ctx, req, nil, rsp)
			case constants.UpdateActionAttachVolume:
				markHotplugAdmission(rsp, storage.HotplugPrepare{NotStarted: true})
			}
		}
		rsp.Ret.RetMsg = err.Error()
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		return rsp, nil
	}
	rt.CalleeAction = action
	switch action {
	case "idle_sync":
		if s.idle == nil || req.Annotations[idleNodeKey] != s.idle.node {
			reason := "idle_control_disabled"
			if s.idle != nil {
				reason = "node_mismatch"
			}
			log.G(ctx).Infof("idle_sync rejected sandbox=%s: %s", req.SandboxID, reason)
			rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
			rsp.Ret.RetMsg = reason
			return rsp, nil
		}
		secs, parseErr := strconv.ParseInt(req.Annotations[idleTimeoutSecondsKey], 10, 64)
		if parseErr != nil {
			rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
			rsp.Ret.RetMsg = "invalid timeout_seconds"
			return rsp, nil
		}
		if err := s.idle.ArmFromSync(sb, req.Annotations[idlePolicyKey], secs); err != nil {
			log.G(ctx).Infof("idle_sync rejected sandbox=%s: %v", req.SandboxID, err)
			rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
			rsp.Ret.RetMsg = err.Error()
		}
		return rsp, nil
	case constants.UpdateActionAddDevice, constants.UpdateActionRemoveDevice:
		rsp.Ret.RetMsg = "cloud disk hotplug is not supported in the open source build"
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		return rsp, nil
	case constants.UpdateActionPause, cubebox.UpdateActionIdlePause:
		if action == cubebox.UpdateActionIdlePause {
			if err := s.idle.checkIdleAction(sb, req.Annotations, false); err != nil {
				rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
				rsp.Ret.RetMsg = err.Error()
				rsp.ExtInfo = map[string][]byte{cubebox.ExtIdleActionNotStarted: []byte("1")}
				return rsp, nil
			}
		}
		// Pause is CubeCow-only: Master-allocated snap-* + PauseToSnapshot + shim exit.
		if !storage.IsCowBackend() {
			rsp.Ret.RetMsg = "pause requires cubecow storage backend; legacy pausevm is removed"
			rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
			return rsp, nil
		}
		// Rebind rsp so the deferred root span and logging see the real code.
		res, err := s.updateWithPauseCow(ctx, req, sb)
		rsp = res
		return res, err
	case constants.UpdateActionNetwork:
		return s.updateNetworkPolicy(ctx, req, sb, rsp)
	case constants.UpdateActionAttachVolume:
		return s.attachVolume(ctx, req, sb, rsp)
	case constants.UpdateActionAttachVolumeStatus:
		return s.attachVolumeStatus(ctx, req, sb, rsp)
	case constants.UpdateActionResume:
		// Resume is Master Create(same sandboxID from pause snap), not Update(resume).
		rsp.Ret.RetMsg = "pause resume is owned by CubeMaster Create; Update(resume) is not supported"
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		return rsp, nil
	default:
		rsp.Ret.RetMsg = "invalid update action"
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		return rsp, nil
	}
}

func addSandboxTaskMetaData(ctx context.Context, sandboxID string) context.Context {
	md, ok := ttrpc.GetMetadata(ctx)
	if !ok {
		md = ttrpc.MD{}
	}
	md.Append("pod_scope", sandboxID)
	ctx = ttrpc.WithMetadata(ctx, md)
	tmpmd, _ := ttrpc.GetMetadata(ctx)
	log.G(ctx).Debugf("metadata:%+v", tmpmd)
	return ctx
}

func addPauseResumeMetaData(ctx context.Context, req *cubebox.UpdateCubeSandboxRequest) context.Context {
	return addSandboxTaskMetaData(ctx, req.SandboxID)
}

// resumeTask is the narrow part of containerd.Task needed by the resume
// transition. Keeping the core on this interface makes its timeout and
// reconciliation rules deterministic to test without a live containerd task.
type resumeTask interface {
	Resume(context.Context) error
	Status(context.Context) (containerd.Status, error)
}

type resumeOptions struct {
	taskDeadline      time.Time
	reconcileDeadline time.Time
}

type resumeResult struct {
	ret               *errorcode.Ret
	running           bool
	reconciledRunning bool
}

// resumeTaskLocked is the VM wake-up + reconcile core shared by the event and
// reconcile paths. It stays a package-level helper so those paths (and their
// tests) do not need a live containerd task.
func resumeTaskLocked(ctx context.Context, sb *cubeboxstore.CubeBox, task resumeTask, opts resumeOptions) resumeResult {
	resumeCtx, resumeCancel := context.WithDeadline(ctx, opts.taskDeadline)
	defer resumeCancel()
	if err := task.Resume(resumeCtx); err != nil {
		// A ttrpc error can race a completed resume. Reconcile against the shim
		// within the caller-supplied budget before deciding that deletion must
		// stop. Explicit Resume still returns this original RPC error.
		reconciledRunning := reconcileStatusAfterResumeError(ctx, sb, task, err, opts.reconcileDeadline)
		return resumeResult{
			ret: &errorcode.Ret{
				RetCode: errorcode.ErrorCode_TaskResumeFailed,
				RetMsg:  err.Error(),
			},
			running:           reconciledRunning,
			reconciledRunning: reconciledRunning,
		}
	}
	convergeResumeStateAfterOpaqueRestore(sb, time.Now().UTC())
	return resumeResult{
		ret:     &errorcode.Ret{RetCode: errorcode.ErrorCode_Success},
		running: true,
	}
}

// Upper bound for the Pause/Resume ttrpc calls. 30s is used because cubeshim
// pausing a VM involves vCPU stop + device quiesce + memory eventual
// consistency, which is normally < 5s; 30s is a safety net to prevent the
// call from being stuck indefinitely when the upstream ctx is missing or
// blocked. Used together with the reconcile* error convergence.
const (
	taskPauseTimeout = 30 * time.Second

	// Dedicated status-query timeout opened during reconcile. It MUST use a
	// fresh ctx and never reuse the already-expired ctx.
	reconcileStatusTimeout = 5 * time.Second

	// pausingStuckThreshold bounds how long a sandbox may legitimately remain
	// in the PAUSING transient. A real pause completes well within
	// taskPauseTimeout; once PausingAt is older than this -- e.g. the cubelet
	// restarted mid-pause and missed both the RPC-level reconcile and the
	// /tasks/paused event window -- the pause is no longer in flight and DeadGC
	// may safely query the shim to converge. It MUST stay comfortably larger
	// than taskPauseTimeout so an in-flight pause (during which the shim holds
	// its sandbox mutex and a ttrpc state() query would time out) is never
	// reconciled prematurely.
	pausingStuckThreshold = 2 * taskPauseTimeout
)

// reconcileStatusAfterPauseError, after task.Pause reports an error, actively
// queries cubeshim once for the real task status and straightens the cubelet
// in-memory view to the truth, so PausingAt never lingers forever. Note: all
// status writes here must stay consistent with the UpdateWithPause success
// path.
func reconcileStatusAfterPauseError(
	parentCtx context.Context,
	sb *cubeboxstore.CubeBox,
	task containerd.Task,
	pauseErr error,
) {
	// Deliberately start a fresh ctx from Background: parentCtx is very likely
	// already Done.
	queryCtx, cancel := context.WithTimeout(context.Background(), reconcileStatusTimeout)
	defer cancel()
	// Carry over the original ns to avoid namespaces.NamespaceRequired failing.
	if ns, ok := namespaces.Namespace(parentCtx); ok && ns != "" {
		queryCtx = namespaces.WithNamespace(queryCtx, ns)
	}

	st, qerr := task.Status(queryCtx)
	if qerr != nil {
		// Cannot determine the real status, so do not write blindly. Keep
		// PausingAt visible to operators and wait for the event-driven
		// reconcile (/tasks/paused subscription) to back it up.
		log.G(parentCtx).Errorf(
			"reconcileStatusAfterPauseError: task.Status failed sandbox=%s pauseErr=%v statusErr=%v",
			sb.ID, pauseErr, qerr)
		return
	}

	// Delegate to the shared converger so the PAUSE-direction rules cannot
	// drift between this RPC-level path and the DeadGC stuck-PAUSING fallback.
	// TaskPauseFailed is still returned to the upstream so it can alert; the
	// in-memory view here is merely straightened to match the real VM.
	convergePauseStateFromShim(parentCtx, sb, st.Status, fmt.Sprintf("pause RPC error: %v", pauseErr))
}

// convergePauseStateFromShim straightens PausingAt/PausedAt across every
// container of the sandbox so the in-memory view matches the shim's real task
// status. It is the single source of truth for the PAUSE-direction
// convergence rules, shared by reconcileStatusAfterPauseError (RPC path) and
// reconcileStuckPausingSandbox (DeadGC fallback) so the two can never drift.
// It never writes Unknown=true, so background scanners can use it without
// risking a spurious Terminated/Destroy cascade. reason only adds logging
// context.
func convergePauseStateFromShim(
	ctx context.Context,
	sb *cubeboxstore.CubeBox,
	shimStatus containerd.ProcessStatus,
	reason string,
) {
	switch shimStatus {
	case containerd.Paused:
		// cubeshim actually reached PAUSED -> write PausedAt exactly as the
		// UpdateWithPause success path does, so the next IsPaused() check sees
		// already-paused instead of staying stuck at PAUSING forever.
		log.G(ctx).Warnf(
			"convergePauseStateFromShim: shim reports PAUSED, converging to PAUSED sandbox=%s reason=%s",
			sb.ID, reason)
		for _, c := range sb.AllContainers() {
			if c.Status == nil {
				continue
			}
			c.Status.Update(func(status cubeboxstore.Status) (cubeboxstore.Status, error) {
				status.PausedAt = time.Now().UnixNano()
				status.PausingAt = 0
				return status, nil
			})
		}
	case containerd.Running, containerd.Created:
		// Really not paused -> clear PausingAt so it cannot linger forever.
		log.G(ctx).Warnf(
			"convergePauseStateFromShim: shim reports %s, clearing PausingAt sandbox=%s reason=%s",
			shimStatus, sb.ID, reason)
		for _, c := range sb.AllContainers() {
			if c.Status == nil {
				continue
			}
			c.Status.Update(func(status cubeboxstore.Status) (cubeboxstore.Status, error) {
				status.PausingAt = 0
				return status, nil
			})
		}
	default:
		// Intermediate states such as Stopped/Unknown/Pausing: leave the status
		// untouched and let TaskExit / the event subscription handle them.
		log.G(ctx).Warnf(
			"convergePauseStateFromShim: shim reports %s, leaving status untouched sandbox=%s reason=%s",
			shimStatus, sb.ID, reason)
	}
}

// convergeResumeStateAfterOpaqueRestore is the single source of truth for the
// RESUME-direction convergence rules. CubeShim resumes paused VMs from an
// internal full snapshot under /data/cubelet/root/pausevm/<sandbox> and does
// not expose that memory file as a cubecow catalog entry, so every successful
// resume convergence MUST both clear the paused markers and invalidate the
// runtime/restore-base bindings. Shared by the normal UpdateWithResume success
// path, the resume-RPC error reconcile path, and the /tasks/resumed event path
// so these flows cannot drift again.
func convergeResumeStateAfterOpaqueRestore(sb *cubeboxstore.CubeBox, attachedAt time.Time) {
	if sb == nil {
		return
	}
	invalidateRuntimeSnapshotBindingsAfterOpaqueRestore(sb)
	for _, c := range sb.AllContainers() {
		if c.Status == nil {
			continue
		}
		c.Status.Update(func(status cubeboxstore.Status) (cubeboxstore.Status, error) {
			status.PausedAt = 0
			status.PausingAt = 0
			status.ExitUnobserved = false
			// A paused task restored after Cubelet restart may have only
			// PausedAt persisted. Once the shim proves it resumed, restore the
			// running marker so normal destroy does not treat it as terminated.
			if status.StartedAt == 0 {
				status.StartedAt = attachedAt.UnixNano()
			}
			return status, nil
		})
	}
}

// reconcileStatusAfterResumeError is the dual of the pause case. It returns
// true only when the shim proves the VM is RUNNING and local state has been
// converged accordingly. The fresh query context is bounded by deadline so a
// caller with a short operation budget cannot spend extra time reconciling.
func reconcileStatusAfterResumeError(
	parentCtx context.Context,
	sb *cubeboxstore.CubeBox,
	task resumeTask,
	resumeErr error,
	deadline time.Time,
) bool {
	queryTimeout, ok := boundedReconcileTimeout(deadline)
	if !ok {
		log.G(parentCtx).Errorf(
			"reconcileStatusAfterResumeError: deadline exhausted sandbox=%s resumeErr=%v",
			sb.ID, resumeErr)
		return false
	}
	queryCtx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()
	if ns, ok := namespaces.Namespace(parentCtx); ok && ns != "" {
		queryCtx = namespaces.WithNamespace(queryCtx, ns)
	}

	st, qerr := task.Status(queryCtx)
	if qerr != nil {
		log.G(parentCtx).Errorf(
			"reconcileStatusAfterResumeError: task.Status failed sandbox=%s resumeErr=%v statusErr=%v",
			sb.ID, resumeErr, qerr)
		return false
	}

	switch st.Status {
	case containerd.Running:
		// The shim has actually resumed successfully; likewise invalidate the
		// runtime snapshot bindings to stay consistent with the
		// UpdateWithResume success path.
		log.G(parentCtx).Warnf(
			"reconcileStatusAfterResumeError: shim reports RUNNING despite resumeErr=%v, converging sandbox=%s",
			resumeErr, sb.ID)
		convergeResumeStateAfterOpaqueRestore(sb, time.Now().UTC())
		return true
	case containerd.Paused:
		// Really not resumed, the state stays PAUSED and needs no rewrite (the
		// success path has not run yet).
		log.G(parentCtx).Warnf(
			"reconcileStatusAfterResumeError: shim still PAUSED resumeErr=%v sandbox=%s",
			resumeErr, sb.ID)
	default:
		log.G(parentCtx).Warnf(
			"reconcileStatusAfterResumeError: shim reports %s, leaving status untouched sandbox=%s",
			st.Status, sb.ID)
	}
	return false
}

func boundedReconcileTimeout(deadline time.Time) (time.Duration, bool) {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return 0, false
	}
	if remaining < reconcileStatusTimeout {
		return remaining, true
	}
	return reconcileStatusTimeout, true
}

// reconcileStuckPausingSandbox is the startup/background fallback -- the third
// line of defense for the PAUSING state behind reconcileStatusAfterPauseError
// (RPC path) and the /tasks/paused event subscription (events.go). If the
// cubelet crashes or restarts while a pause is in flight, neither of those
// fires again (events are not replayed, the RPC caller is gone), so without
// this a sandbox could stay stuck at PAUSING forever: DeadGC otherwise skips
// paused/pausing sandboxes outright.
//
// The caller (DeadGC) MUST only invoke this once PausingAt has lingered past
// pausingStuckThreshold, i.e. long after any genuine in-flight pause would
// have released the shim's sandbox mutex, so the ttrpc status query below
// cannot race it. Unlike cubes.RecoverContainer it never stamps Unknown=true,
// so it cannot trigger a spurious Terminated/Destroy cascade.
func reconcileStuckPausingSandbox(ctx context.Context, client *containerd.Client, cb *cubeboxstore.CubeBox) {
	fc := cb.FirstContainer()
	if fc == nil {
		return
	}
	ns := cb.Namespace
	if ns == "" {
		ns = namespaces.Default
	}
	queryCtx, cancel := context.WithTimeout(context.Background(), reconcileStatusTimeout)
	defer cancel()
	queryCtx = namespaces.WithNamespace(queryCtx, ns)

	cntr := fc.Container
	if cntr == nil {
		loaded, err := client.LoadContainer(queryCtx, fc.ID)
		if err != nil {
			log.G(ctx).Errorf(
				"reconcileStuckPausingSandbox: load container %s failed sandbox=%s err=%v",
				fc.ID, cb.ID, err)
			return
		}
		cntr = loaded
	}
	task, err := cntr.Task(queryCtx, nil)
	if err != nil {
		log.G(ctx).Errorf(
			"reconcileStuckPausingSandbox: load task failed sandbox=%s err=%v", cb.ID, err)
		return
	}
	st, err := task.Status(queryCtx)
	if err != nil {
		log.G(ctx).Errorf(
			"reconcileStuckPausingSandbox: task.Status failed sandbox=%s err=%v", cb.ID, err)
		return
	}

	stuckFor := time.Duration(0)
	if pausingAt := cb.GetStatus().Get().PausingAt; pausingAt != 0 {
		stuckFor = time.Since(time.Unix(0, pausingAt))
	}
	convergePauseStateFromShim(ctx, cb, st.Status,
		fmt.Sprintf("DeadGC stuck PAUSING for %s", stuckFor))
}

// updateNetworkPolicy applies a new egress policy to a running sandbox. The
// caller owns the sandbox lifecycle lock.
//
// The datapath is converged first and the store second. Persisting first would
// risk claiming a policy that never reached the node; this way a failure leaves
// both the store and the node on the previous policy.
func (s *service) updateNetworkPolicy(
	ctx context.Context,
	req *cubebox.UpdateCubeSandboxRequest,
	sb *cubeboxstore.CubeBox,
	rsp *cubebox.UpdateCubeSandboxResponse,
) (*cubebox.UpdateCubeSandboxResponse, error) {
	cfg := req.GetCubeNetworkConfig()
	if cfg == nil {
		rsp.Ret.RetMsg = "must provide cube_network_config for network update"
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		return rsp, nil
	}
	if sb.GetStatus().IsPaused() {
		rsp.Ret.RetMsg = "cannot update network policy of a paused sandbox"
		rsp.Ret.RetCode = errorcode.ErrorCode_Conflict
		return rsp, nil
	}

	if err := network.UpdateSandboxNetworkPolicy(ctx, req.SandboxID, cfg); err != nil {
		log.G(ctx).Errorf("update network policy failed sandbox=%s err=%v", req.SandboxID, err)
		rsp.Ret.RetMsg = err.Error()
		if network.IsSandboxNetworkNotActive(err) {
			rsp.Ret.RetCode = errorcode.ErrorCode_Conflict
		} else {
			rsp.Ret.RetCode = errorcode.ErrorCode_UpdateNetworkFailed
		}
		return rsp, nil
	}

	// Mirror the new policy into the sandbox object: it is what pause packages,
	// so without this a pause/resume cycle would silently restore the policy the
	// sandbox was created with.
	sb.CubeNetworkConfig = proto.Clone(cfg).(*cubebox.CubeNetworkConfig)
	if err := s.cubeboxMgr.cubeboxManger.SyncByID(ctx, sb.ID); err != nil {
		// The datapath already carries the new policy, so this is not a failed
		// update — only a durability gap that a later sync or resume may expose.
		log.G(ctx).Errorf("persist updated network policy failed sandbox=%s err=%v", sb.ID, err)
	}
	return rsp, nil
}
