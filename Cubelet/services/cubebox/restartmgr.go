// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/statusclient"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/telnet"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"google.golang.org/protobuf/proto"
)

// restartMgr owns liveness probes and the backoff loop for every sandbox on
// this node. Exit events and probe failures both enter through OnExit; the
// decision lives in restartpolicy, not here.
type restartMgr struct {
	store     cubes.CubeboxAPI
	restarter interface {
		restartClassified(ctx context.Context, req *cubebox.RunCubeSandboxRequest) (*cubebox.RunCubeSandboxResponse, restartClass, *cubebox.RunCubeSandboxRequest, error)
	}

	mu        sync.Mutex
	runs      map[string]*restartRun
	abandoned map[string]struct{}
	httpC     *http.Client
	reporter  *statusReporter
	// ownership confirms with CubeMaster that this node still owns the
	// sandboxes it found on disk. Nil means the gate is disabled.
	ownership *ownershipGate
	// slots limits concurrent restart rebuilds; nil means unbounded.
	slots chan struct{}
}

// defaultRestartConcurrency caps concurrent restart rebuilds well below workflow limits.
const defaultRestartConcurrency = 16

type queuedExit struct {
	code   int32
	reason restartpolicy.Reason
}

type restartRun struct {
	cancel     context.CancelFunc
	req        *cubebox.RunCubeSandboxRequest
	backoff    restartpolicy.Backoff
	restarting bool
	suspended  bool
	pending    bool
	queued     *queuedExit
	// suppressArmed ignores TaskExits produced by this restart's own destroy.
	// It stays set until the cold start is accepted and probes start.
	suppressArmed bool
	// suppressPID is the main-container pid snapshotted before destroy.
	// Zero means the shim was already gone.
	suppressPID uint32
}

func newRestartMgr(store cubes.CubeboxAPI) *restartMgr {
	return &restartMgr{
		store:     store,
		runs:      map[string]*restartRun{},
		abandoned: map[string]struct{}{},
		httpC:     newEnvdHTTPClient(),
		slots:     make(chan struct{}, defaultRestartConcurrency),
	}
}

// acquireRestartSlot blocks until a rebuild slot is available or ctx is canceled.
func (m *restartMgr) acquireRestartSlot(ctx context.Context) bool {
	if m == nil || m.slots == nil {
		return true
	}
	select {
	case m.slots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (m *restartMgr) releaseRestartSlot() {
	if m == nil || m.slots == nil {
		return
	}
	select {
	case <-m.slots:
	default:
	}
}

func (m *restartMgr) bind(s *service) {
	if m == nil {
		return
	}
	m.restarter = s
	host, _ := utils.GetInstanceID()
	m.ownership = &ownershipGate{
		client:  statusclient.NewFromConfig(),
		hostID:  host,
		restart: m.restartRecovered,
		reclaim: s.reclaimOwnedByAnother,
	}
}

// restartRecovered puts a sandbox found dead at startup back into the backoff
// loop, after CubeMaster confirms ownership when the gate is active.
func (m *restartMgr) restartRecovered(c ownershipCandidate) {
	if m == nil || c.req == nil {
		return
	}
	m.Start(c.sandboxID, c.req)
	m.OnExit(c.sandboxID, c.exitCode, c.exitReason)
}

func restartDisabled() bool {
	if config.GetConfig() == nil || config.GetCommon() == nil {
		return false
	}
	return config.GetCommon().DisableRestartPolicy
}

// noteHotplug refreshes the cached request for future restart scheduling.
// restartClassified reloads the stored request under the lifecycle lock so
// already queued restarts also include subsequently hotplugged volumes.
func (m *restartMgr) noteHotplug(sandboxID string, req *cubebox.RunCubeSandboxRequest) {
	if m == nil || sandboxID == "" || req == nil || !restartpolicy.KeepsRequest(req.GetRestartPolicy()) {
		return
	}
	stored := proto.Clone(req).(*cubebox.RunCubeSandboxRequest)
	if stored.Annotations == nil {
		stored.Annotations = map[string]string{}
	}
	stored.Annotations[constants.MasterAnnotationDesiredSandboxID] = sandboxID
	m.mu.Lock()
	defer m.mu.Unlock()
	run := m.runs[sandboxID]
	if run == nil {
		return
	}
	run.req = stored
}

// Start begins probes for a sandbox whose policy keeps a request.
func (m *restartMgr) Start(sandboxID string, req *cubebox.RunCubeSandboxRequest) {
	if m == nil || restartDisabled() || sandboxID == "" || req == nil {
		return
	}
	if !restartpolicy.KeepsRequest(req.GetRestartPolicy()) {
		return
	}
	stored := proto.Clone(req).(*cubebox.RunCubeSandboxRequest)
	if stored.Annotations == nil {
		stored.Annotations = map[string]string{}
	}
	stored.Annotations[constants.MasterAnnotationDesiredSandboxID] = sandboxID
	m.mu.Lock()
	m.startLocked(sandboxID, stored)
	m.mu.Unlock()
	m.observe(sandboxID)
}

// armCreate registers a run before engine.Create so an exit in that window
// is queued. It does not start probes.
func (m *restartMgr) armCreate(sandboxID string, req *cubebox.RunCubeSandboxRequest) {
	if m == nil || restartDisabled() || sandboxID == "" || req == nil {
		return
	}
	if !restartpolicy.KeepsRequest(req.GetRestartPolicy()) {
		return
	}
	stored := proto.Clone(req).(*cubebox.RunCubeSandboxRequest)
	if stored.Annotations == nil {
		stored.Annotations = map[string]string{}
	}
	stored.Annotations[constants.MasterAnnotationDesiredSandboxID] = sandboxID
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.abandoned, sandboxID)
	if prev := m.runs[sandboxID]; prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	_, cancel := context.WithCancel(context.Background())
	m.runs[sandboxID] = &restartRun{
		cancel:  cancel,
		req:     stored,
		backoff: restartpolicy.FromProto(stored.GetRestartBackoff()),
		pending: true,
	}
}

// abandonCreate drops a create that failed and remembers the id so a late
// TaskExit is not recorded as a terminal restart state.
func (m *restartMgr) abandonCreate(sandboxID string) {
	if m == nil || sandboxID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if run := m.runs[sandboxID]; run != nil && run.cancel != nil {
		run.cancel()
	}
	delete(m.runs, sandboxID)
	if m.abandoned == nil {
		m.abandoned = map[string]struct{}{}
	}
	m.abandoned[sandboxID] = struct{}{}
}

// finishCreate starts probes, or the restart loop when an exit was queued
// during create. A failed create is abandoned.
func (m *restartMgr) finishCreate(sandboxID string, ok bool) {
	if m == nil || sandboxID == "" {
		return
	}
	if !ok {
		m.abandonCreate(sandboxID)
		return
	}
	m.mu.Lock()
	run := m.runs[sandboxID]
	delete(m.abandoned, sandboxID)
	if run == nil || run.req == nil {
		m.mu.Unlock()
		return
	}
	queued := run.queued
	run.queued = nil
	policy := run.req.GetRestartPolicy()
	if queued != nil && !restartpolicy.ShouldRestart(policy, queued.reason) {
		m.mu.Unlock()
		m.noteTerminal(sandboxID, queued.code, queued.reason)
		m.Stop(sandboxID)
		return
	}
	if queued != nil {
		if run.cancel != nil {
			run.cancel()
		}
		ctx, cancel := context.WithCancel(context.Background())
		run.cancel = cancel
		run.pending = false
		run.restarting = true
		req := run.req
		backoff := run.backoff
		m.mu.Unlock()
		go m.restartLoop(ctx, sandboxID, req, backoff, queued.code, queued.reason)
		return
	}
	req := run.req
	m.mu.Unlock()
	m.Start(sandboxID, req)
}

func (m *restartMgr) startLocked(sandboxID string, req *cubebox.RunCubeSandboxRequest) {
	delete(m.abandoned, sandboxID)
	if prev := m.runs[sandboxID]; prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	run := &restartRun{
		cancel:  cancel,
		req:     req,
		backoff: restartpolicy.FromProto(req.GetRestartBackoff()),
	}
	m.runs[sandboxID] = run
	specs := probeSpecs(req)
	if len(specs) == 0 {
		return
	}
	agg := newProbeAgg(len(specs))
	for i, spec := range specs {
		spec := spec
		go m.probeLoop(ctx, sandboxID, i, spec, agg)
	}
}

// Stop forgets the sandbox. Destroy and a user delete call it.
func (m *restartMgr) Stop(sandboxID string) {
	if m == nil || sandboxID == "" {
		return
	}
	m.mu.Lock()
	run := m.runs[sandboxID]
	delete(m.runs, sandboxID)
	m.mu.Unlock()
	if run != nil && run.cancel != nil {
		run.cancel()
	}
}

// Suspend pauses probes but remembers the request, so a failed pause can resume them.
// It returns false when there is nothing to pause, including a restart already
// in progress: that loop must not be cancelled by commit, rollback or pause.
func (m *restartMgr) Suspend(sandboxID string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	run := m.runs[sandboxID]
	if run == nil || run.restarting {
		return false
	}
	run.suspended = true
	if run.cancel != nil {
		run.cancel()
	}
	return true
}

// Resume restarts probes from the remembered request.
func (m *restartMgr) Resume(sandboxID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	run := m.runs[sandboxID]
	if run == nil || run.req == nil {
		return
	}
	run.suspended = false
	m.startLocked(sandboxID, run.req)
}

// noteDestroyPID marks exits from this restart's own destroy so they are not
// treated as a new guest failure. pid is the main container pid before
// destroy; zero means the shim was already gone. The queue is cleared
// because the loop already holds the exit that started this attempt.
func (m *restartMgr) noteDestroyPID(sandboxID string, pid uint32) {
	if m == nil || sandboxID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	run := m.runs[sandboxID]
	if run == nil {
		return
	}
	run.suppressArmed = true
	run.suppressPID = pid
	run.queued = nil
}

// clearDestroySuppress stops ignoring destroy exits. Call it only after the
// cold start is the one the loop will keep.
func (m *restartMgr) clearDestroySuppress(sandboxID string) {
	if m == nil || sandboxID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	run := m.runs[sandboxID]
	if run == nil {
		return
	}
	run.suppressArmed = false
	run.suppressPID = 0
}

// swallowRestartDestroyExit reports that this TaskExit was produced by the
// in-flight restart destroy. eventPID is the containerd pid. currentPID is
// the main container pid the caller already read under the CubeBox lock.
// pid 0 stays suppressed until clearDestroySuppress: Destroy holds that lock,
// so the event is handled only after Destroy returns.
func (m *restartMgr) swallowRestartDestroyExit(sandboxID string, eventPID, currentPID uint32) bool {
	if m == nil || sandboxID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	run := m.runs[sandboxID]
	if run == nil || !run.suppressArmed {
		return false
	}
	if eventPID == 0 {
		return true
	}
	if run.suppressPID != 0 && eventPID == run.suppressPID {
		return true
	}
	// The snapshot was taken after the shim was already gone. Any exit
	// observed while the stored pid is still 0 belongs to that teardown.
	// Once Create publishes a new pid, only pid 0 remains suppressed.
	if run.suppressPID == 0 && currentPID == 0 {
		return true
	}
	return false
}

// OnExit is the only entry for "the sandbox is unhealthy".
func (m *restartMgr) OnExit(sandboxID string, exitCode int32, reason restartpolicy.Reason) {
	if m == nil || restartDisabled() || sandboxID == "" {
		return
	}
	m.mu.Lock()
	_, abandoned := m.abandoned[sandboxID]
	run := m.runs[sandboxID]
	if run != nil && (run.pending || run.restarting) && !run.suspended {
		run.queued = &queuedExit{code: exitCode, reason: reason}
		m.mu.Unlock()
		return
	}
	if abandoned && run == nil {
		m.mu.Unlock()
		return
	}
	if run == nil || run.restarting || run.suspended {
		m.mu.Unlock()
		// No run means this sandbox is not inside a restart. Record the exit
		// so a Never sandbox (and any other sandbox without a loop) becomes
		// Succeeded or Failed instead of looking like it is still Running.
		// A loop that is already restarting or suspended owns the sandbox.
		// An abandoned create keeps the late exit from becoming that record.
		if run == nil && !abandoned {
			m.noteTerminal(sandboxID, exitCode, reason)
		}
		return
	}
	policy := ""
	if run.req != nil {
		policy = run.req.GetRestartPolicy()
	}
	if !restartpolicy.ShouldRestart(policy, reason) {
		delete(m.runs, sandboxID)
		cancel := run.cancel
		m.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		m.noteTerminal(sandboxID, exitCode, reason)
		return
	}
	run.restarting = true
	if run.cancel != nil {
		run.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	run.cancel = cancel
	req := run.req
	backoff := run.backoff
	m.mu.Unlock()

	go m.restartLoop(ctx, sandboxID, req, backoff, exitCode, reason)
}

// Recover reattaches probes after this process restarts. Sandboxes already
// terminated go back into the backoff loop when the policy says so.
func (m *restartMgr) Recover() {
	if m == nil || m.store == nil {
		return
	}
	restartsAllowed := !restartDisabled()
	// Rows not owned by durable rollback are reclaim candidates, including
	// Never and paused sandboxes: they also own disks and network names.
	// Only restartable, non-paused sandboxes can additionally be restarted.
	cands := make([]ownershipCandidate, 0, len(m.store.List()))
	for _, cb := range m.store.List() {
		if cb == nil {
			continue
		}
		// Durable rollback owns cleanup of this row. Neither restart nor
		// ownership reclamation may race its runtime-evidence checks.
		if s, ok := m.restarter.(*service); ok && s.resumeRollbackPending(cb.ID) {
			continue
		}
		cand := ownershipCandidate{sandboxID: cb.ID}
		// A row marked deleted by a user (or by a half-finished reclaim) is a
		// reclaim-only candidate: it still owns disks, but nothing may
		// restart it. Including it makes a failed reclaim retry on the next
		// boot instead of leaking the instance forever.
		req, err := cb.CopyOriginalRequest()
		restartable := restartsAllowed && cb.UserMarkDeletedTime == nil && err == nil && req != nil &&
			!cb.IsPaused() && restartpolicy.KeepsRequest(req.GetRestartPolicy())
		switch cb.RestartState {
		case restartpolicy.StateGaveUp, restartpolicy.StateSucceeded, restartpolicy.StateFailed:
			restartable = false
		}
		if restartable {
			cand.req = req
			// A crash between restart-destroy and create leaves the cubebox
			// row with no containers. Treat that the same as an exited one.
			cand.dead = (cb.MainStatus() != nil && cb.MainStatus().IsTerminated()) ||
				(len(cb.AllContainers()) == 0 && cb.LastExitReason != "")
		}
		if cand.dead {
			cand.exitCode, cand.exitReason = recoveredExit(cb)
			cands = append(cands, cand)
			continue
		}
		if restartable {
			// Only backfill the stability anchor for live sandboxes (avoid
			// persisting invented FinishedAt before exit handling).
			m.backfillStableAnchor(cb)
			// A live sandbox keeps its probe; a revoked verdict reclaims it.
			if !config.RecoverLivenessProbesDisabled() {
				m.Start(cb.ID, req)
			}
		}
		cands = append(cands, cand)
	}
	m.reconcileOwnership(cands)
}

// recoveredExit resolves the exit code and reason for a sandbox found stopped at recovery:
// BackOff/Restarting keeps LastExit*; otherwise uses current MainStatus
// (Unknown/ExitUnobserved maps to SandboxCrashed).
func recoveredExit(cb *cubeboxstore.CubeBox) (int32, restartpolicy.Reason) {
	if cb == nil {
		return 0, restartpolicy.ReasonSandboxCrashed
	}
	switch cb.RestartState {
	case restartpolicy.StateBackOff, restartpolicy.StateRestarting:
		if r := restartpolicy.Reason(cb.LastExitReason); r != "" {
			return cb.LastExitCode, r
		}
	}
	if len(cb.AllContainers()) > 0 {
		if st := cb.MainStatus(); st != nil {
			s := st.Get()
			if s.Unknown || s.ExitUnobserved {
				return 0, restartpolicy.ReasonSandboxCrashed
			}
			if r := restartpolicy.Reason(s.Reason); restartpolicy.IsExitReason(r) {
				return s.ExitCode, r
			}
			return s.ExitCode, restartpolicy.ReasonForExit(s.ExitCode)
		}
	}
	if r := restartpolicy.Reason(cb.LastExitReason); r != "" {
		return cb.LastExitCode, r
	}
	return 0, restartpolicy.ReasonSandboxCrashed
}

func (m *restartMgr) restartLoop(ctx context.Context, sandboxID string, req *cubebox.RunCubeSandboxRequest, backoff restartpolicy.Backoff, exitCode int32, reason restartpolicy.Reason) {
	defer func() {
		m.mu.Lock()
		if run := m.runs[sandboxID]; run != nil {
			run.restarting = false
		}
		m.mu.Unlock()
	}()

	m.noteExit(sandboxID, exitCode, reason)
	for {
		if ctx.Err() != nil {
			return
		}
		cb, err := m.store.Get(ctx, sandboxID)
		if err != nil || cb == nil {
			log.G(ctx).Errorf("restart: sandbox %s gone: %v", sandboxID, err)
			return
		}
		if cb.IsPaused() {
			return
		}
		delay, count, allowed, err := m.setBackoff(sandboxID, backoff, time.Now())
		if err != nil {
			log.G(ctx).Errorf("restart: set backoff for sandbox %s: %v", sandboxID, err)
			m.Stop(sandboxID)
			return
		}
		if !allowed {
			log.G(ctx).Warnf("restart: sandbox %s gave up after %d restarts", sandboxID, count)
			m.Stop(sandboxID)
			return
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}
		if cb2, err := m.store.Get(ctx, sandboxID); err == nil && cb2 != nil && cb2.IsPaused() {
			return
		}
		// Acquire a rebuild slot before transitioning to Restarting.
		if !m.acquireRestartSlot(ctx) {
			return
		}
		result := m.runOneRestart(ctx, sandboxID, req)
		m.releaseRestartSlot()
		if result == restartLoopDone {
			return
		}
	}
}

// restartLoopStep tells restartLoop whether it still owns the sandbox.
type restartLoopStep int

const (
	restartLoopAgain restartLoopStep = iota
	restartLoopDone
)

// runOneRestart runs a single rebuild attempt. Caller must hold a restart slot.
func (m *restartMgr) runOneRestart(ctx context.Context, sandboxID string, req *cubebox.RunCubeSandboxRequest) restartLoopStep {
	// Re-check pause/delete state after waiting for a slot.
	if cb, err := m.store.Get(ctx, sandboxID); err == nil && cb != nil {
		if cb.IsPaused() || cb.UserMarkDeletedTime != nil {
			return restartLoopDone
		}
	}
	m.setState(sandboxID, restartpolicy.StateRestarting, 0)
	if m.restarter == nil {
		log.G(ctx).Errorf("restart: sandbox %s has no restarter", sandboxID)
		return restartLoopDone
	}
	rsp, class, effective, err := m.restarter.restartClassified(ctx, req)
	if err != nil {
		m.dropQueued(sandboxID)
		log.G(ctx).Errorf("restart: sandbox %s failed: %v", sandboxID, err)
		return restartLoopAgain
	}
	switch class {
	case restartStop:
		return restartLoopDone
	case restartLockBusy:
		// Busy or concurrency-limited; retry without spending retry budgets.
		m.dropQueued(sandboxID)
		return restartLoopAgain
	case restartDestroyUnrecoverable, restartRequestInvalid:
		m.dropQueued(sandboxID)
		log.G(ctx).Errorf("restart: sandbox %s cannot restart: %s", sandboxID, rsp.GetRet().GetRetMsg())
		m.setState(sandboxID, restartpolicy.StateGaveUp, 0)
		m.Stop(sandboxID)
		return restartLoopDone
	case restartDestroyRetryable:
		m.dropQueued(sandboxID)
		if m.addDestroyFail(sandboxID) >= maxRetainedDestroyAttempts {
			m.setState(sandboxID, restartpolicy.StateGaveUp, 0)
			m.Stop(sandboxID)
			return restartLoopDone
		}
		msg := ""
		if rsp != nil && rsp.GetRet() != nil {
			msg = rsp.GetRet().GetRetMsg()
		}
		log.G(ctx).Errorf("restart: sandbox %s destroy failed: %s", sandboxID, msg)
		return restartLoopAgain
	case restartOK:
		if effective != nil {
			req = effective
		}
		if q := m.takeQueued(sandboxID); q != nil {
			if !restartpolicy.ShouldRestart(req.GetRestartPolicy(), q.reason) {
				m.clearDestroySuppress(sandboxID)
				m.writeTerminal(sandboxID, q.code, q.reason, true)
				m.Stop(sandboxID)
				return restartLoopDone
			}
			// Keep destroy suppression armed until the next attempt finishes.
			m.noteExit(sandboxID, q.code, q.reason)
			return restartLoopAgain
		}
		m.clearDestroySuppress(sandboxID)
		m.setState(sandboxID, restartpolicy.StateRunning, 0)
		m.Start(sandboxID, req)
		return restartLoopDone
	default:
		m.dropQueued(sandboxID)
		msg := ""
		if rsp != nil && rsp.GetRet() != nil {
			msg = rsp.GetRet().GetRetMsg()
		}
		log.G(ctx).Errorf("restart: sandbox %s failed: %s", sandboxID, msg)
		return restartLoopAgain
	}
}

func (m *restartMgr) addDestroyFail(sandboxID string) int32 {
	if m == nil || m.store == nil {
		return maxRetainedDestroyAttempts
	}
	cb, err := m.store.Get(context.Background(), sandboxID)
	if err != nil || cb == nil {
		return maxRetainedDestroyAttempts
	}
	cb.Lock()
	cb.DestroyFailCount++
	n := cb.DestroyFailCount
	err = m.store.Save(context.Background(), cb)
	cb.Unlock()
	if err != nil {
		log.G(context.Background()).Warnf("restart: save destroy failures for %s: %v", sandboxID, err)
	}
	return n
}

func (m *restartMgr) takeQueued(sandboxID string) *queuedExit {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	run := m.runs[sandboxID]
	if run == nil || run.queued == nil {
		return nil
	}
	q := run.queued
	run.queued = nil
	return q
}

func (m *restartMgr) dropQueued(sandboxID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if run := m.runs[sandboxID]; run != nil {
		run.queued = nil
	}
}

func (m *restartMgr) noteTerminal(sandboxID string, exitCode int32, reason restartpolicy.Reason) {
	m.writeTerminal(sandboxID, exitCode, reason, false)
}

func (m *restartMgr) writeTerminal(sandboxID string, exitCode int32, reason restartpolicy.Reason, force bool) {
	if m == nil || m.store == nil || sandboxID == "" {
		return
	}
	cb, err := m.store.Get(context.Background(), sandboxID)
	if err != nil || cb == nil || cb.IsPaused() || cb.UserMarkDeletedTime != nil {
		return
	}
	if !force {
		switch cb.RestartState {
		case restartpolicy.StateRestarting, restartpolicy.StateBackOff, restartpolicy.StateGaveUp:
			return
		}
	}
	state := restartpolicy.StateFailed
	if reason == restartpolicy.ReasonCompleted {
		state = restartpolicy.StateSucceeded
	}
	cb.Lock()
	applyRestartTransition(cb, restartTransition{
		setExit:   true,
		exitCode:  exitCode,
		setReason: true,
		reason:    string(reason),
		setState:  true,
		state:     state,
		bumpSeq:   true,
	})
	if err := m.store.Save(context.Background(), cb); err != nil {
		log.G(context.Background()).Warnf("restart: save terminal %s for %s: %v", state, sandboxID, err)
	}
	cb.Unlock()
	m.observe(sandboxID)
}

func (m *restartMgr) noteExit(sandboxID string, exitCode int32, reason restartpolicy.Reason) {
	cb, err := m.store.Get(context.Background(), sandboxID)
	if err != nil || cb == nil {
		return
	}
	cb.Lock()
	defer cb.Unlock()
	applyRestartTransition(cb, restartTransition{
		setExit:   true,
		exitCode:  exitCode,
		setReason: true,
		reason:    string(reason),
		setState:  true,
		state:     restartpolicy.StateBackOff,
	})
	if err := m.store.Save(context.Background(), cb); err != nil {
		log.G(context.Background()).Warnf("restart: save exit for %s: %v", sandboxID, err)
	}
}

// setBackoff decides whether another restart is allowed and records the wait.
//
// Clearing the streak is *not* done here. That used to be the only place the
// stability window was evaluated, which meant a healthy sandbox kept a stale
// restartCount until it happened to exit again. stabilizeOne owns that
// decision now, so this function does exactly one thing: judge the budget and
// write the BackOff/GaveUp state.
func (m *restartMgr) setBackoff(sandboxID string, backoff restartpolicy.Backoff, now time.Time) (time.Duration, int32, bool, error) {
	cb, err := m.store.Get(context.Background(), sandboxID)
	if err != nil {
		return 0, 0, false, err
	}
	if cb == nil {
		return 0, 0, false, fmt.Errorf("sandbox not found")
	}
	cb.Lock()
	count := cb.RestartCount
	if !backoff.Allow(count) {
		applyRestartTransition(cb, restartTransition{
			setState: true,
			state:    restartpolicy.StateGaveUp,
			setNext:  true,
			bumpSeq:  true,
		})
		if err := m.store.Save(context.Background(), cb); err != nil {
			log.G(context.Background()).Warnf("restart: save state %s for %s: %v", restartpolicy.StateGaveUp, sandboxID, err)
		}
		cb.Unlock()
		m.observe(sandboxID)
		return 0, count, false, nil
	}
	delay := backoff.Delay(count)
	applyRestartTransition(cb, restartTransition{
		setState:      true,
		state:         restartpolicy.StateBackOff,
		setNext:       true,
		nextRestartAt: now.Add(delay).UnixNano(),
		bumpSeq:       true,
	})
	if err := m.store.Save(context.Background(), cb); err != nil {
		log.G(context.Background()).Warnf("restart: save state %s for %s: %v", restartpolicy.StateBackOff, sandboxID, err)
	}
	cb.Unlock()
	m.observe(sandboxID)
	return delay, count, true, nil
}

func (m *restartMgr) setState(sandboxID, state string, next int64) {
	cb, err := m.store.Get(context.Background(), sandboxID)
	if err != nil || cb == nil {
		return
	}
	cb.Lock()
	applyRestartTransition(cb, restartTransition{
		setState:      true,
		state:         state,
		setNext:       true,
		nextRestartAt: next,
		bumpSeq:       true,
	})
	if err := m.store.Save(context.Background(), cb); err != nil {
		log.G(context.Background()).Warnf("restart: save state %s for %s: %v", state, sandboxID, err)
	}
	cb.Unlock()
	m.observe(sandboxID)
}

const envdProbePort int64 = 49983

func probeSpecs(req *cubebox.RunCubeSandboxRequest) []*cubebox.LivenessProbe {
	var specs []*cubebox.LivenessProbe
	if req == nil {
		return specs
	}
	for _, c := range req.GetContainers() {
		if c.GetLivenessProbe() != nil && c.GetLivenessProbe().GetProbeHandler() != nil {
			specs = append(specs, c.GetLivenessProbe())
		}
	}
	if len(specs) > 0 || !config.DefaultLivenessProbeEnabled() || !requestHasEnvd(req) {
		return specs
	}
	path := "/health"
	specs = append(specs, &cubebox.LivenessProbe{
		InitialDelaySecond: 30,
		PeriodSecond:       10,
		ProbeTimeoutSecond: 1,
		FailureThreshold:   3,
		ProbeHandler: &cubebox.ProbeHandler{
			HttpGet: &cubebox.HTTPGetAction{Port: int32(envdProbePort), Path: &path},
		},
	})
	return specs
}

func requestHasEnvd(req *cubebox.RunCubeSandboxRequest) bool {
	if strings.TrimSpace(req.GetAnnotations()[constants.MasterAnnotationComponentEnvdVersion]) != "" {
		return true
	}
	for _, port := range req.GetExposedPorts() {
		if port == envdProbePort {
			return true
		}
	}
	return false
}

type probeAgg struct {
	mu       sync.Mutex
	failures []int32
	fired    bool
}

func newProbeAgg(n int) *probeAgg {
	return &probeAgg{failures: make([]int32, n)}
}

func (a *probeAgg) hit(i int, alive bool, threshold int32) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fired {
		return false
	}
	if threshold <= 0 {
		threshold = 3
	}
	if alive {
		a.failures[i] = 0
		return false
	}
	a.failures[i]++
	if a.failures[i] >= threshold {
		a.fired = true
		return true
	}
	return false
}

func (m *restartMgr) probeLoop(ctx context.Context, sandboxID string, index int, p *cubebox.LivenessProbe, agg *probeAgg) {
	delay := time.Duration(p.GetInitialDelaySecond()) * time.Second
	if delay <= 0 {
		delay = 30 * time.Second
	}
	period := time.Duration(p.GetPeriodSecond()) * time.Second
	if period <= 0 {
		period = 10 * time.Second
	}
	timeout := time.Duration(p.GetProbeTimeoutSecond()) * time.Second
	if timeout <= 0 {
		timeout = time.Second
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(delay):
	}
	if m.probeTick(ctx, sandboxID, index, p, timeout, agg) {
		return
	}
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if m.probeTick(ctx, sandboxID, index, p, timeout, agg) {
				return
			}
		}
	}
}

func (m *restartMgr) probeTick(ctx context.Context, sandboxID string, index int, p *cubebox.LivenessProbe, timeout time.Duration, agg *probeAgg) bool {
	if cb, err := m.store.Get(ctx, sandboxID); err == nil && cb != nil && cb.IsPaused() {
		return false
	}
	alive, counted := m.probeOnce(ctx, m.sandboxIP(ctx, sandboxID), p, timeout)
	if !counted {
		return false
	}
	if !agg.hit(index, alive, p.GetFailureThreshold()) {
		return false
	}
	m.OnExit(sandboxID, 0, restartpolicy.ReasonLivenessFailed)
	return true
}

func (m *restartMgr) sandboxIP(ctx context.Context, sandboxID string) string {
	cb, err := m.store.Get(ctx, sandboxID)
	if err != nil || cb == nil {
		return ""
	}
	return cb.IP
}

func (m *restartMgr) probeOnce(ctx context.Context, ip string, p *cubebox.LivenessProbe, timeout time.Duration) (alive bool, counted bool) {
	if ip == "" || net.ParseIP(ip) == nil || p.GetProbeHandler() == nil {
		return false, false
	}
	h := p.GetProbeHandler()
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	switch {
	case h.GetTcpSocket() != nil:
		return telnet.DoTCPDetect(net.JoinHostPort(ip, fmt.Sprint(h.GetTcpSocket().GetPort())), timeout) == nil, true
	case h.GetPing() != nil:
		return telnet.DoPing(pctx, ip, timeout, h.GetPing().GetUdp()) == nil, true
	case h.GetHttpGet() != nil:
		httpGet := h.GetHttpGet()
		path := httpGet.GetPath()
		if path == "" {
			path = "/"
		}
		if !strings.HasPrefix(path, "/") || strings.Contains(path, "@") || strings.Contains(path, "://") {
			return false, true
		}
		u := formatURL("http", ip, int(httpGet.GetPort()), path)
		u.User = nil
		req, err := http.NewRequestWithContext(pctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return false, true
		}
		res, err := m.httpC.Do(req)
		if err != nil {
			log.G(ctx).Warnf("liveness http %s: %v", u.String(), err)
			return false, true
		}
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, res.Body)
		if res.StatusCode < 200 || res.StatusCode >= 400 {
			log.G(ctx).Warnf("liveness http %s: status %d", u.String(), res.StatusCode)
			return false, true
		}
		return true, true
	default:
		return false, false
	}
}
