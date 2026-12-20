// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/rollback"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	cubeboxpb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const resumeRollbackPendingMessage = "cleanup_pending: previous resume rollback is in progress; retry after 2 seconds"

var rollbackPendingGauge = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "cubelet_resume_rollback_pending", Help: "Same-ID resume tasks whose cleanup is still unfinished.",
})

var rollbackQuarantinedGauge = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "cubelet_resume_rollback_quarantined", Help: "Invalid resume intents requiring operator recovery and a Cubelet restart.",
})

type resumeRollbackStoreProvider interface {
	RollbackStore() rollback.Store
}

func newResumeRollbackCoordinator(ctx context.Context, s *service) (*rollback.Coordinator, error) {
	provider, ok := s.cubeboxMgr.cubeboxManger.(resumeRollbackStoreProvider)
	if !ok {
		return nil, fmt.Errorf("cubebox manager does not provide a resume rollback store")
	}
	c, err := rollback.New(provider.RollbackStore(), rollback.Options{
		Context: ctx, Timeout: s.config.destroyDeadline, Execute: s.executeResumeRollback,
		OnPending: func(count int) { rollbackPendingGauge.Set(float64(count)) },
		OnFailure: func(r rollback.Record, err error) {
			if !r.NextRetry.IsZero() {
				log.G(ctx).Errorf("resume rollback for %s failed %d times; operator investigation required; background retry at %s; DELETE can join or retry cleanup immediately: %v", r.ID, r.Failures, r.NextRetry, err)
			} else {
				log.G(ctx).Warnf("resume rollback for %s will retry after cleanup failure %d: %v", r.ID, r.Failures, err)
			}
		},
	})
	if err != nil {
		return nil, err
	}
	rollbackQuarantinedGauge.Set(float64(c.QuarantinedCount()))
	return c, nil
}

func (s *service) resumeRollbackPending(id string) bool {
	return s.rollbacks != nil && s.rollbacks.Pending(id)
}

func (s *service) resumeCleanupPending(id string) bool {
	return s.rollbacks != nil && s.rollbacks.Cleaning(id)
}

// List has no Ret envelope. Carry the business code in standard gRPC details
// so a reconciliation probe cannot mistake hidden cleanup state for absence.
func (s *service) resumeCleanupListError(id string) error {
	if !s.resumeCleanupPending(id) {
		return nil
	}
	// Keep this probe independent of task locks and stalled store writes.
	r := &errorcode.Ret{}
	s.setResumeRollbackPending(r, id)
	st := status.New(codes.Unavailable, r.RetMsg)
	withDetails, err := st.WithDetails(r)
	if err != nil {
		return st.Err()
	}
	return withDetails.Err()
}

func (s *service) rejectIfResumeRollbackPending(r *errorcode.Ret, id string) bool {
	if !s.resumeRollbackPending(id) {
		return false
	}
	s.setResumeRollbackPending(r, id)
	return true
}

func (s *service) setResumeRollbackPending(ret *errorcode.Ret, id string) {
	ret.RetCode = errorcode.ErrorCode_ResumeRollbackPending
	ret.RetMsg = resumeRollbackPendingMessage
	if s.rollbacks == nil {
		return
	}
	if s.rollbacks.Quarantined(id) {
		ret.RetMsg = "quarantine: invalid resume intent; operator recovery required; restart Cubelet after repair"
		return
	}
	if task := s.rollbacks.Task(id); task != nil {
		preparing, failures, next := task.RetryStatus()
		switch {
		case preparing:
			ret.RetMsg = "resume_in_progress: a resume is in progress; retry after 2 seconds"
		case failures > 0:
			ret.RetMsg = fmt.Sprintf("cleanup_failed: previous resume cleanup failed %d times; retry after 2 seconds", failures)
			if !next.IsZero() {
				ret.RetMsg += fmt.Sprintf("; operator investigation required; next background retry at %s; DELETE retries immediately", next.UTC().Format(time.RFC3339))
			}
		}
	}
}

func (s *service) joinResumeRollback(ctx context.Context, id string) error {
	if deadline, ok := ctx.Deadline(); ok {
		deadline = deadline.Add(-deleteLifecycleResponseReserve)
		if !deadline.After(time.Now()) {
			return context.DeadlineExceeded
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	return s.rollbacks.Join(ctx, id)
}

// Store.Get also resolves unique prefixes. An intent owns only its exact row.
func matchesRollbackID(sb *cubeboxstore.CubeBox, id string) bool {
	return sb.ID == id && sandboxIdentity(sb) == id
}

func (s *service) prepareResumeRollback(ctx context.Context, id, requestID string, snapshot *cubeboxstore.CubeBox) (*rollback.Task, error) {
	if s.rollbacks == nil {
		return nil, fmt.Errorf("resume rollback coordinator is unavailable")
	}
	// Do not claim cleanup ownership of an existing running sandbox. snapshot
	// is the local PAUSED row sampled under the lifecycle lock, or nil to read it here.
	if snapshot == nil {
		sb, err := s.cubeboxMgr.cubeboxManger.Get(ctx, id)
		if err != nil && !errors.Is(err, utils.ErrorKeyNotFound) && !errors.Is(err, utils.ErrorBucketNotFound) {
			return nil, err
		}
		snapshot = sb
	}
	if snapshot != nil {
		if !matchesRollbackID(snapshot, id) {
			return nil, ret.Errorf(errorcode.ErrorCode_PreConditionFailed, "sandbox id %s must be an exact match", id)
		}
		status := snapshot.GetStatus()
		if status == nil || status.Get().State() != cubeboxpb.ContainerState_CONTAINER_PAUSED {
			return nil, ret.Errorf(errorcode.ErrorCode_PreConditionFailed, "sandbox %s already exists and is not paused", id)
		}
	}
	ns, _ := namespaces.Namespace(ctx)
	if ns == "" {
		ns = namespaces.Default
	}
	if snapshot == nil {
		return s.rollbacks.Prepare(id, ns, requestID, nil)
	}
	recovery, err := json.Marshal(cleanPausedTombstone(snapshot))
	if err != nil {
		return nil, fmt.Errorf("encode paused rollback metadata: %w", err)
	}
	return s.rollbacks.Prepare(id, ns, requestID, recovery)
}

// finishResumeCreate is the single commit point for resume intents. Known
// non-destructive outcomes retire the intent; unfinished cleanup is activated
// by the caller's defer while it still owns the sandbox lifecycle lock.
func (s *service) finishResumeCreate(ctx context.Context, create *workflow.CreateContext, createErr error) error {
	task := create.RollbackTask
	if task == nil {
		return createErr
	}
	// A precondition (or any other) error after allocation has started still owns
	// resources. Only an untouched intent, a successful create, or a finished
	// synchronous rollback may retire the task.
	if createErr != nil && !create.RollbackCompleted && task.AllocationStarted() {
		return createErr
	}
	var persistenceFailure *rollback.PersistError
	persistFailed := errors.As(createErr, &persistenceFailure)
	commitFailure := func(err error) error {
		log.G(ctx).Errorf("finalize resume %s failed: %v; original create error: %v", task.ID(), err, createErr)
		// ret.FromError only reads the outer error's status. Keep the exact
		// original error so a secondary failure cannot replace its code.
		if createErr != nil && !persistFailed {
			return createErr
		}
		return ret.Errorf(errorcode.ErrorCode_CreateStorageFailed, "failed to commit resume completion")
	}
	if createErr != nil && task.AllocationStarted() && create.PausedTombstone != nil {
		if err := s.cubeboxMgr.restorePausedTombstone(ctx, create.PausedTombstone, create.PausedTombstoneGuard); err != nil {
			return commitFailure(err)
		}
	}
	if createErr != nil && create.RollbackCompleted {
		if err := s.rollbacks.CompleteCleanup(task); err != nil {
			return commitFailure(err)
		}
	} else if err := s.rollbacks.Complete(task); err != nil {
		return commitFailure(err)
	}
	if persistFailed {
		return ret.Err(errorcode.ErrorCode_CreateStorageFailed, persistenceFailure.Error())
	}
	return createErr
}

func (s *service) activateUnfinishedResume(ctx context.Context, task *rollback.Task) {
	if !s.rollbacks.Current(task) || !task.Preparing() {
		return
	}
	if err := s.rollbacks.Activate(task.ID()); err != nil {
		log.G(ctx).Errorf("activate unfinished resume cleanup for %s: %v", task.ID(), err)
	}
}

func (s *service) executeResumeRollback(ctx context.Context, task *rollback.Task) error {
	lockCtx, cancelLock := context.WithTimeout(ctx, deleteLifecycleLockMaxWait)
	unlock, err := s.sandboxLifecycleLocks.LockContext(lockCtx, task.ID())
	cancelLock()
	if err != nil {
		return rollback.Defer(err)
	}
	defer unlock()
	if !s.rollbacks.Current(task) {
		return nil
	}
	r := task.Snapshot()
	if s.restarts != nil {
		s.restarts.Stop(r.ID)
	}
	ctx = namespaces.WithNamespace(ctx, r.Namespace)
	ctx = constants.WithRuntimeType(ctx, "io.containerd.cube")
	ctx = constants.WithFailoverOperation(ctx)
	ctx = CubeLog.WithRequestTrace(ctx, &CubeLog.RequestTrace{
		Action: "Destroy", CalleeAction: "ResumeRollback", RequestID: r.RequestID,
		InstanceID: r.ID, Caller: constants.CubeboxServiceID.ID(), Callee: s.engine.ID(),
	})
	opts := &workflow.DestroyContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: r.ID, IsRollBack: true},
		DestroyInfo:      &cubeboxpb.DestroyCubeSandboxRequest{SandboxID: r.ID, RequestID: r.RequestID},
		Rollback:         task,
	}
	ctx = context.WithValue(ctx, workflow.KDestroyContext, opts)
	if err := s.prepareRollbackDestroy(ctx, &r, opts); err != nil {
		return err
	}
	// Avoid service.Destroy: Master still owns the original pause package.
	err = s.engine.Destroy(ctx, opts)
	if err == nil && opts.RestorePausedTombstone != nil {
		// local.Destroy's best-effort defer is not a persisted completion proof.
		err = s.cubeboxMgr.restorePausedTombstone(ctx, opts.RestorePausedTombstone, opts.PausedTombstoneGuard)
	}
	if ret.IsErrorCode(err, errorcode.ErrorCode_ConcurrentFailed) {
		return rollback.Defer(err)
	}
	return err
}

// Rebuild the PAUSED row guard under the lifecycle lock. Pointer identities
// cannot survive a restart.
func (s *service) prepareRollbackDestroy(ctx context.Context, r *rollback.Record, opts *workflow.DestroyContext) error {
	if len(r.Recovery) == 0 {
		return nil
	}
	snapshot := &cubeboxstore.CubeBox{}
	if err := json.Unmarshal(r.Recovery, snapshot); err != nil {
		return fmt.Errorf("decode paused rollback metadata: %w", err)
	}
	snapshot.Transmition()
	if !matchesRollbackID(snapshot, r.ID) || snapshot.GetStatus().Get().State() != cubeboxpb.ContainerState_CONTAINER_PAUSED {
		return fmt.Errorf("invalid paused rollback metadata for %s", r.ID)
	}
	current, getErr := s.cubeboxMgr.cubeboxManger.Get(ctx, r.ID)
	if getErr != nil && !errors.Is(getErr, utils.ErrorKeyNotFound) && !errors.Is(getErr, utils.ErrorBucketNotFound) {
		return getErr
	}
	if current != nil && !matchesRollbackID(current, r.ID) {
		return fmt.Errorf("refuse rollback for %s: store returned a different sandbox", r.ID)
	}
	// Keep evidence before restoring the original row can hide a partial
	// create's PID sources. A clean PAUSED row has no runtime to destroy,
	// but saved evidence must still prove storage can be released safely.
	ev, err := s.cubeboxMgr.collectRollbackEvidence(ctx, current, opts.Rollback)
	if err != nil {
		return err
	}
	guard := &workflow.PausedTombstoneGuard{}
	s.cubeboxMgr.pausedTombstoneMu.Lock()
	guard.Epoch = s.cubeboxMgr.pausedTombstoneEpoch[r.ID]
	s.cubeboxMgr.pausedTombstoneMu.Unlock()
	if current == nil || current.GetStatus().IsPaused() {
		guard.OrigRow = current
		if err := waitRollbackRuntimeGone(ctx, r.ID, ev); err != nil {
			return err
		}
	} else {
		guard.CreatedRow = current
	}
	opts.RestorePausedTombstone = snapshot
	opts.PausedTombstoneGuard = guard
	return nil
}

// Missing/PAUSED rows cannot reach stopTask. Share its bounded wait budget
// before reaping verified incarnations; a one-second grace is too short for
// shims that are still completing graceful teardown.
func waitRollbackRuntimeGone(ctx context.Context, id string, ev sandboxRuntimeEvidence) error {
	graceCtx, cancel := shimWaitContext(ctx)
	err := waitSandboxRuntimeGone(graceCtx, id, ev)
	cancel()
	if err == nil || ctx.Err() != nil || len(ev.reapable) == 0 {
		return err
	}
	for _, identity := range ev.reapable {
		if err := reapProcessIdentity(ctx, identity); err != nil {
			return err
		}
		log.G(ctx).Warnf("resume rollback reaped verified runtime for %s: pid=%d start_time=%d", id, identity.Pid, identity.StartTime)
	}
	return waitSandboxRuntimeGone(ctx, id, ev)
}

// collectRollbackEvidence revalidates saved candidates, then durably saves all
// evidence before teardown can delete its original source. It also works when
// a prior partial cleanup has already removed the CubeBox row.
func (l *local) collectRollbackEvidence(ctx context.Context, sb *cubeboxstore.CubeBox, task *rollback.Task) (sandboxRuntimeEvidence, error) {
	r := task.Snapshot()
	if sb == nil {
		// PID collection and shim lookup call FirstContainer/GetStatus, which
		// require an initialized map even when the persisted row is gone.
		sb = &cubeboxstore.CubeBox{
			Metadata:      cubeboxstore.Metadata{ID: r.ID, SandboxID: r.ID},
			ContainersMap: &cubeboxstore.ContainersMap{},
		}
	}
	var candidates []runtimePIDCandidate
	// Pin previously verified incarnations before consulting bare PID sources.
	// Otherwise a stale bundle/status PID can adopt an unrelated process that
	// reused the number after the original holder exited.
	for _, p := range r.Evidence.Identities {
		id := utils.ProcessIdentity{Pid: p.PID, StartTime: p.StartTime}
		candidates = append(candidates, runtimePIDCandidate{
			pid: p.PID, source: "saved rollback evidence", trusted: true, identity: &id, reapable: p.Reapable,
		})
	}
	for _, p := range r.Evidence.Unresolved {
		c := runtimePIDCandidate{pid: p.PID, source: p.Source, trusted: p.Trusted, reapable: p.Reapable}
		if p.Identity != nil {
			id := utils.ProcessIdentity{Pid: p.Identity.PID, StartTime: p.Identity.StartTime}
			c.identity = &id
		}
		candidates = append(candidates, c)
	}
	ev := l.collectSandboxRuntimeEvidence(ctx, sb, candidates...)
	if r.Evidence.SpawnIntent != nil && sb.Endpoint.Pid <= 1 {
		// Startup may backfill an intent timestamp in the CubeBox row. The
		// saved intent's original age (including unknown/zero) remains authoritative.
		ev.unresolved = slices.DeleteFunc(ev.unresolved, func(u unresolvedEvidence) bool { return u.spawnIntent })
		ev.markStaleIntent(*r.Evidence.SpawnIntent, "a shim was spawned but no pid was recorded")
		ev.intentTTL = l.ShimIntentTTL()
		ev.resolveStaleIntents(ctx, r.ID, ev.intentTTL)
	}
	e := rollback.Evidence{SpawnIntent: ev.spawnIntent}
	reapable := map[utils.ProcessIdentity]struct{}{}
	for _, id := range ev.reapable {
		reapable[id] = struct{}{}
	}
	for _, id := range ev.identities {
		_, ok := reapable[id]
		e.Identities = append(e.Identities, rollback.Identity{PID: id.Pid, StartTime: id.StartTime, Reapable: ok})
	}
	for _, c := range ev.unresolvedPIDs {
		p := rollback.Candidate{PID: c.pid, Source: c.source, Trusted: c.trusted, Reapable: c.reapable}
		if c.identity != nil {
			p.Identity = &rollback.Identity{PID: c.identity.Pid, StartTime: c.identity.StartTime}
		}
		e.Unresolved = append(e.Unresolved, p)
	}
	merged, err := task.Remember(e)
	if err != nil {
		return ev, fmt.Errorf("persist rollback runtime evidence: %w", err)
	}
	ev.identities = nil
	ev.reapable = nil
	for _, id := range merged.Identities {
		pi := utils.ProcessIdentity{Pid: id.PID, StartTime: id.StartTime}
		ev.identities = append(ev.identities, pi)
		if id.Reapable {
			ev.reapable = append(ev.reapable, pi)
		}
	}
	return ev, nil
}
