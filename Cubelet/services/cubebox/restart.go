// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	stderrors "errors"
	"sort"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"google.golang.org/protobuf/proto"
)

// maxRetainedDestroyAttempts bounds host-side cleanup retries after a
// restart destroy fails. Uncorrected ext4 errors (exit bit 4) and disks
// still dirty after three fsck passes stop immediately. Operational
// e2fsck failures, including exit 8 and a per-pass timeout, use this
// counter.
const maxRetainedDestroyAttempts int32 = 3

type restartClass int

const (
	restartOK restartClass = iota
	restartStop
	restartLockBusy
	restartDestroyRetryable
	restartDestroyUnrecoverable
	restartCreateFailed
)

// Restart rebuilds a sandbox in place: destroy keeps disk, network, volume
// metadata and the cubebox row; create reuses the sandbox ID and cold-boots.
// Callers must have already decided that the policy allows a restart.
func (s *service) Restart(ctx context.Context, req *cubebox.RunCubeSandboxRequest) (*cubebox.RunCubeSandboxResponse, error) {
	rsp, _, err := s.restartClassified(ctx, req)
	return rsp, err
}

func (s *service) restartClassified(ctx context.Context, req *cubebox.RunCubeSandboxRequest) (*cubebox.RunCubeSandboxResponse, restartClass, error) {
	rsp := &cubebox.RunCubeSandboxResponse{
		RequestID: req.GetRequestID(),
		Ret:       &errorcode.Ret{RetCode: errorcode.ErrorCode_Success},
	}
	if req == nil || req.GetAnnotations() == nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = "restart requires the original create request"
		return rsp, restartStop, nil
	}
	sandboxID := req.GetAnnotations()[constants.MasterAnnotationDesiredSandboxID]
	if sandboxID == "" {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = "restart requires cube.master.desired.sandbox.id"
		return rsp, restartStop, nil
	}
	rsp.SandboxID = sandboxID

	unlock, lockErr := s.sandboxLifecycleLocks.LockContext(ctx, sandboxID)
	if lockErr != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_TaskStateInvalid
		rsp.Ret.RetMsg = "sandbox lifecycle operation is in progress"
		return rsp, restartLockBusy, nil
	}
	defer unlock()

	old, err := s.cubeboxMgr.cubeboxManger.Get(ctx, sandboxID)
	if err != nil || old == nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = "sandbox is not found"
		return rsp, restartStop, nil
	}
	if old.IsPaused() {
		rsp.Ret.RetCode = errorcode.ErrorCode_TaskStateInvalid
		rsp.Ret.RetMsg = "sandbox is paused"
		return rsp, restartStop, nil
	}
	if old.UserMarkDeletedTime != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_TaskStateInvalid
		rsp.Ret.RetMsg = "sandbox is being deleted"
		return rsp, restartStop, nil
	}
	if runtimeVolumeLifecycleBlocked(old) {
		rsp.Ret.RetCode = errorcode.ErrorCode_Conflict
		rsp.Ret.RetMsg = runtimeVolumeLifecycleUnsupported
		return rsp, restartStop, nil
	}
	// The manager's cached request may predate an attach, even on later retries.
	savedRequest, err := old.CopyOriginalRequest()
	if err != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
		rsp.Ret.RetMsg = "restart saved request is unavailable"
		return rsp, restartStop, nil
	}
	if savedRequest != nil {
		if savedID := savedRequest.GetAnnotations()[constants.MasterAnnotationDesiredSandboxID]; savedID != "" && savedID != sandboxID {
			rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
			rsp.Ret.RetMsg = "restart saved request does not match the sandbox"
			return rsp, restartStop, nil
		}
		savedRequest.RequestID = req.GetRequestID()
		if savedRequest.Annotations == nil {
			savedRequest.Annotations = make(map[string]string)
		}
		savedRequest.Annotations[constants.MasterAnnotationDesiredSandboxID] = sandboxID
		req = savedRequest
	} else {
		req, err = runtimeVolumeStartupRequest(old, req)
		if err != nil {
			rsp.Ret.RetCode = errorcode.ErrorCode_PreConditionFailed
			rsp.Ret.RetMsg = "restart volume inputs are unavailable"
			return rsp, restartStop, nil
		}
	}
	if err := checkParam(ctx, req); err != nil {
		rerr, _ := ret.FromError(err)
		rsp.Ret.RetMsg = rerr.Message()
		rsp.Ret.RetCode = rerr.Code()
		s.noteRestartFailure(sandboxID, old.RestartCount)
		return rsp, restartCreateFailed, nil
	}

	ids := savedContainerIDs(old)
	prior := restartPriorFrom(old)
	template := old.LocalRunTemplate
	oldCount := old.RestartCount

	ns := req.GetNamespace()
	if ns == "" {
		ns = old.Namespace
	}
	if ns == "" {
		ns = namespaces.Default
	}
	// Create decides the cube vs OCI path from this flag. Service.Create sets
	// it before engine.Create; Restart calls the engine directly and must too.
	// Without it, cold start takes the OCI snapshot path and panics on a nil image.
	runtime, rtErr := s.cubeboxMgr.getSandboxRuntime(req)
	if rtErr != nil {
		rsp.Ret.RetCode = errorcode.ErrorCode_InvalidParamFormat
		rsp.Ret.RetMsg = rtErr.Error()
		s.noteRestartFailure(sandboxID, oldCount)
		return rsp, restartCreateFailed, nil
	}
	base := constants.WithRuntimeType(namespaces.WithNamespace(ctx, ns), runtime.Type)
	// Same bound as user delete, applied separately to Destroy and Create.
	// Destroy can spend the whole window in shim Wait; Create still needs its
	// own window to cold-start. The restart loop calls in with a bare context.
	deadline := defaultDestroyDeadline
	if s.config != nil && s.config.destroyDeadline > 0 {
		deadline = s.config.destroyDeadline
	}
	destroyCtx, destroyCancel := context.WithTimeout(base, deadline)
	defer destroyCancel()
	// Destroy and Create both run parallel steps that require a trace.
	rt := restartRequestTrace(req, sandboxID, s.engine.ID(), "Destroy")
	destroyCtx = CubeLog.WithRequestTrace(destroyCtx, rt)

	destroyInfo := &workflow.DestroyContext{
		IsRestartDestroy: true,
		DestroyInfo: &cubebox.DestroyCubeSandboxRequest{
			RequestID: req.GetRequestID(),
			SandboxID: sandboxID,
		},
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: sandboxID},
	}
	destroyCtx = context.WithValue(destroyCtx, workflow.KDestroyContext, destroyInfo)
	destroyPID := uint32(0)
	if st := old.MainStatus(); st != nil {
		destroyPID = st.Get().Pid
	}
	if s.restarts != nil {
		s.restarts.noteDestroyPID(sandboxID, destroyPID)
	}
	if err := s.engine.Destroy(destroyCtx, destroyInfo); err != nil {
		// Destroy did not finish. Cold start on a half-released sandbox leaves
		// the guest health port closed, and that failure must not consume
		// maxRestarts. noteRestartFailure stays on parameter errors above and
		// on Create failures after a finished destroy.
		rerr, _ := ret.FromError(err)
		rsp.Ret.RetMsg = rerr.Message()
		rsp.Ret.RetCode = rerr.Code()
		log.G(base).Warnf("restart destroy %s failed: %v", sandboxID, err)
		class := restartDestroyRetryable
		if stderrors.Is(err, storage.ErrExt4RepairUnrecoverable) {
			class = restartDestroyUnrecoverable
		}
		if isConcurrencyRejection(rerr.Code()) {
			// Concurrency limit rejection must not spend the destroy retry budget.
			class = restartLockBusy
		}
		return rsp, class, nil
	}

	// Failover stays off. A failed cold start must not start engine.failover:
	// that Destroy runs beside the restart loop, and the loop is the only
	// owner of the next destroy and create. Normal Create still sets Failover.
	restartReq := proto.Clone(req).(*cubebox.RunCubeSandboxRequest)
	restartReq.Annotations = runtimeVolumeCreateAnnotations(restartReq.GetAnnotations())
	stripRestartVMSnapshotAnnotations(restartReq)
	createInfo := &workflow.CreateContext{
		ReqInfo:               restartReq,
		Failover:              false,
		IsRestart:             true,
		SavedContainerIDs:     ids,
		RestartPrior:          prior,
		LocalRunTemplate:      template,
		SnapshotWritableLayer: effectiveSandboxWritableLayer(old),
		BaseWorkflowInfo:      workflow.BaseWorkflowInfo{SandboxID: sandboxID},
	}
	createCtx, createCancel := context.WithTimeout(base, deadline)
	defer createCancel()
	createCtx = workflow.WithCreateContext(createCtx, createInfo)
	createCtx = context.WithValue(createCtx, workflow.KCreateContext, createInfo)
	// Destroy's parallel steps already DeepCopy'd the trace.
	rt.CalleeAction = "Create"
	createCtx = CubeLog.WithRequestTrace(createCtx, rt)
	// Same rules as Create: the numa annotation pins the node, and a request
	// without it round-robins. Create does not check this error.
	s.setRequestResource(createInfo, req)
	if err := s.engine.Create(createCtx, createInfo); err != nil {
		rerr, _ := ret.FromError(err)
		rsp.Ret.RetMsg = rerr.Message()
		rsp.Ret.RetCode = rerr.Code()
		if isConcurrencyRejection(rerr.Code()) {
			// Concurrency limit rejection must not spend maxRestarts.
			log.G(base).Warnf("restart create %s deferred by the node create limit: %s", sandboxID, rerr.Message())
			return rsp, restartLockBusy, nil
		}
		// Destroy already finished. A guest that did not become ready used
		// this restart attempt.
		s.noteRestartFailure(sandboxID, oldCount)
		return rsp, restartCreateFailed, nil
	}
	s.noteRestartSuccess(sandboxID)
	log.G(ctx).Infof("restarted sandbox %s", sandboxID)
	return rsp, restartOK, nil
}

// stripRestartVMSnapshotAnnotations clears template snapshot boot-spec overrides
// before a cold-boot Restart so the restarted VM is treated as booted directly
// at its current CPU/memory spec.
func stripRestartVMSnapshotAnnotations(req *cubebox.RunCubeSandboxRequest) {
	if req == nil || len(req.Annotations) == 0 {
		return
	}
	delete(req.Annotations, constants.MasterAnnotationVMSnapshotCPU)
	delete(req.Annotations, constants.MasterAnnotationVMSnapshotMemoryMB)
}

// isConcurrencyRejection reports whether the workflow engine rejected the call due to concurrency limits.
func isConcurrencyRejection(code errorcode.ErrorCode) bool {
	return code == errorcode.ErrorCode_ConcurrentFailed
}

func restartRequestTrace(req *cubebox.RunCubeSandboxRequest, sandboxID, callee, action string) *CubeLog.RequestTrace {
	requestID := ""
	if req != nil {
		requestID = req.GetRequestID()
	}
	return &CubeLog.RequestTrace{
		Action:       "Restart",
		RequestID:    requestID,
		Caller:       constants.CubeboxServiceID.ID(),
		Callee:       callee,
		CalleeAction: action,
		InstanceID:   sandboxID,
	}
}

func applyRestartBookkeeping(box *cubeboxstore.CubeBox, p *workflow.RestartPrior, increment bool) {
	if box == nil || p == nil {
		return
	}
	box.StatusSeq = p.StatusSeq
	box.LastExitCode = p.LastExitCode
	box.LastExitReason = p.LastExitReason
	box.LastSuccessfulRestartAt = p.LastSuccessfulRestartAt
	box.LastFailedRestartAt = p.LastFailedRestartAt
	if len(p.OriginalRequest) > 0 {
		box.OriginalRequest = append([]byte(nil), p.OriginalRequest...)
	}
	if increment {
		box.RestartCount = p.RestartCount + 1
		box.LastRestartAt = time.Now().UnixNano()
		box.RestartState = restartpolicy.StateRestarting
		return
	}
	box.RestartCount = p.RestartCount
	box.LastRestartAt = p.LastRestartAt
	box.RestartState = restartpolicy.StateRunning
}

// markResumedAfterPause applies the pause/resume rule: pause is not a restart,
// so the restart count and the exit diagnostics survive, while the replaced
// VM's destroy-failure streak is dropped. StatusSeq is bumped so this report
// supersedes the paused one.
func markResumedAfterPause(box *cubeboxstore.CubeBox) {
	if box == nil {
		return
	}
	box.DestroyFailCount = 0
	box.RestartState = restartpolicy.StateRunning
	// A resume starts a fresh run, so the stability window restarts with it.
	// pause() is not a restart, but the time before the pause must not count:
	// the guest was frozen, so it was not demonstrably stable.
	box.StableSince = time.Now().UnixNano()
	box.StatusSeq++
}

// restartTransition is one write of the restart fields on a CubeBox.
// Callers lock and save; this function only assigns fields.
type restartTransition struct {
	state             string
	setState          bool
	nextRestartAt     int64
	setNext           bool
	exitCode          int32
	setExit           bool
	reason            string
	setReason         bool
	incrementFrom     int32
	increment         bool
	markFailed        bool
	markSuccess       bool
	bumpSeq           bool
	resetCount        bool
	clearDestroyFails bool
	// stableSince anchors the current run. Callers set it when a run starts
	// being up (create, successful restart, resume), never on a failed attempt.
	stableSince    int64
	setStableSince bool
	now            int64
}

func applyRestartTransition(box *cubeboxstore.CubeBox, t restartTransition) {
	if box == nil {
		return
	}
	if t.resetCount {
		box.RestartCount = 0
	}
	if t.clearDestroyFails {
		box.DestroyFailCount = 0
	}
	if t.increment && box.RestartCount <= t.incrementFrom {
		box.RestartCount = t.incrementFrom + 1
		box.LastRestartAt = t.now
	}
	if t.setExit {
		box.LastExitCode = t.exitCode
	}
	if t.setReason {
		box.LastExitReason = t.reason
	}
	if t.markFailed {
		box.LastFailedRestartAt = t.now
	}
	if t.markSuccess {
		box.LastSuccessfulRestartAt = t.now
	}
	if t.setState {
		box.RestartState = t.state
	}
	if t.setNext {
		box.NextRestartAt = t.nextRestartAt
	}
	if t.setStableSince {
		box.StableSince = t.stableSince
	}
	if t.bumpSeq {
		box.StatusSeq++
	}
}

func restartPriorFrom(old *cubeboxstore.CubeBox) *workflow.RestartPrior {
	if old == nil {
		return nil
	}
	return &workflow.RestartPrior{
		RestartCount:            old.RestartCount,
		LastRestartAt:           old.LastRestartAt,
		LastSuccessfulRestartAt: old.LastSuccessfulRestartAt,
		LastFailedRestartAt:     old.LastFailedRestartAt,
		LastExitCode:            old.LastExitCode,
		LastExitReason:          old.LastExitReason,
		StatusSeq:               old.StatusSeq,
		OriginalRequest:         append([]byte(nil), old.OriginalRequest...),
	}
}

func (s *service) noteRestartFailure(sandboxID string, oldCount int32) {
	cb, err := s.cubeboxMgr.cubeboxManger.Get(context.Background(), sandboxID)
	if err != nil || cb == nil {
		return
	}
	cb.Lock()
	defer cb.Unlock()
	now := time.Now().UnixNano()
	applyRestartTransition(cb, restartTransition{
		increment:     true,
		incrementFrom: oldCount,
		now:           now,
		markFailed:    true,
		setState:      true,
		state:         restartpolicy.StateBackOff,
	})
	if err := s.cubeboxMgr.cubeboxManger.Save(context.Background(), cb); err != nil {
		log.G(context.Background()).Warnf("restart: save failure for %s: %v", sandboxID, err)
	}
}

func (s *service) noteRestartSuccess(sandboxID string) {
	cb, err := s.cubeboxMgr.cubeboxManger.Get(context.Background(), sandboxID)
	if err != nil || cb == nil {
		return
	}
	cb.Lock()
	defer cb.Unlock()
	now := time.Now().UnixNano()
	applyRestartTransition(cb, restartTransition{
		markSuccess:       true,
		now:               now,
		setState:          true,
		state:             restartpolicy.StateRunning,
		setNext:           true,
		nextRestartAt:     0,
		clearDestroyFails: true,
		// The rebuilt sandbox becomes a brand-new CubeBox that inherits only
		// workflow.RestartPrior, which has no StableSince. Writing it here is
		// what gives a restarted sandbox a usable stability anchor; without it
		// StableSince would stay 0 and the streak could never clear.
		setStableSince: true,
		stableSince:    now,
	})
	if err := s.cubeboxMgr.cubeboxManger.Save(context.Background(), cb); err != nil {
		log.G(context.Background()).Warnf("restart: save success for %s: %v", sandboxID, err)
	}
}

// holdProbes stops probes for the duration of an operation that freezes the
// guest (commit, rollback) and starts them again when it returns.
// A restart already in progress is left alone: cancelling it would drop the sandbox.
func (s *service) holdProbes(id string) func() {
	if s == nil || s.restarts == nil || id == "" || !s.restarts.Suspend(id) {
		return func() {}
	}
	return func() { s.restarts.Resume(id) }
}

func savedContainerIDs(cb *cubeboxstore.CubeBox) map[int]string {
	out := map[int]string{}
	if cb == nil {
		return out
	}
	out[0] = cb.ID
	var legacy []*cubeboxstore.Container
	for _, c := range cb.AllContainers() {
		if c == nil || c.IsPod || c.ID == cb.ID {
			continue
		}
		if c.RequestIndexSet && c.RequestIndex > 0 {
			if _, taken := out[c.RequestIndex]; !taken {
				out[c.RequestIndex] = c.ID
				continue
			}
		}
		legacy = append(legacy, c)
	}
	// Old rows have no request index. CreatedAt can tie, so the order is
	// creation time and then container ID.
	sort.SliceStable(legacy, func(i, j int) bool {
		if legacy[i].CreatedAt != legacy[j].CreatedAt {
			return legacy[i].CreatedAt < legacy[j].CreatedAt
		}
		return legacy[i].ID < legacy[j].ID
	})
	slot := 1
	for _, c := range legacy {
		for {
			if _, taken := out[slot]; !taken {
				break
			}
			slot++
		}
		out[slot] = c.ID
		slot++
	}
	return out
}
