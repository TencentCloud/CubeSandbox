// Copyright (c) 2027 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"errors"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// A Pause that a Cubelet restart cuts off leaves its PauseAttempt in the
// store. The code below ends such a pause the way the pause itself ends at
// that point:
//
//   - committed: the sandbox is already marked PAUSED, so the live VM is
//     removed, which is the last step of a Pause;
//   - not committed, VM alive: the pause is undone like a failure after the
//     freeze: the guest resumes, the attempt's files go, the sandbox runs on;
//   - not committed, VM gone: the pause has failed for good, as it does when
//     the guest cannot be resumed. A package that was already published is
//     left for Destroy, as it is when the VM removal fails.

// pauseSettleLockWait is how long the background pass waits for the sandbox
// lifecycle lock. The lock being held means the Pause is still running.
const pauseSettleLockWait = 50 * time.Millisecond

type pauseVM int

const (
	pauseVMUnknown pauseVM = iota // cannot tell yet
	pauseVMAlive
	pauseVMGone
)

// settleInterruptedPauses runs once at start-up, before Cubelet serves calls.
func (s *service) settleInterruptedPauses(ctx context.Context) {
	rt := &CubeLog.RequestTrace{
		Action: "SettlePause",
		Caller: constants.CubeboxServiceID.ID(),
		Callee: s.engine.ID(),
	}
	ctx = CubeLog.WithRequestTrace(ctx, rt)
	ctx = log.WithLogger(ctx, log.NewWrapperLogEntry(log.AuditLogger.WithContext(ctx)))
	for _, sb := range s.cubeboxMgr.cubeboxManger.List() {
		s.settleInterruptedPause(ctx, sb)
	}
}

// settleInterruptedPause settles sb if a restart cut its Pause off. It reports
// whether an attempt is still open afterwards.
func (s *service) settleInterruptedPause(ctx context.Context, sb *cubeboxstore.CubeBox) bool {
	if sb.PauseAttemptCopy() == nil {
		return false
	}
	lockCtx, cancel := context.WithTimeout(ctx, pauseSettleLockWait)
	unlock, err := s.sandboxLifecycleLocks.LockContext(lockCtx, sb.ID)
	cancel()
	if err != nil {
		return true
	}
	defer unlock()
	return !s.settlePauseAttempt(ctx, sb)
}

// settlePauseAttempt ends the Pause recorded in sb's PauseAttempt. The caller
// holds the sandbox lifecycle lock, so no Pause is running. It reports whether
// the attempt is settled; false means it has to be tried again.
func (s *service) settlePauseAttempt(ctx context.Context, sb *cubeboxstore.CubeBox) bool {
	attempt := sb.PauseAttemptCopy()
	if attempt == nil {
		return true
	}
	ns := sb.Namespace
	if ns == "" {
		ns = namespaces.Default
	}
	ctx = namespaces.WithNamespace(ctx, ns)
	stepLog := log.G(ctx).WithFields(CubeLog.Fields{
		"step":      "settlePause",
		"sandboxID": sb.ID,
		"snapID":    attempt.SnapshotID,
	})

	if attempt.Committed {
		sb.Lock()
		requestID := sb.DeleteRequestID
		sb.Unlock()
		req := &cubebox.UpdateCubeSandboxRequest{
			RequestID:   requestID,
			SandboxID:   sb.ID,
			Annotations: map[string]string{constants.MasterAnnotationInstanceType: sb.InstanceType},
		}
		destroyCtx, cancel := context.WithTimeout(ctx, s.config.destroyDeadline)
		defer cancel()
		if _, err := pauseDestroyLive(s, destroyCtx, req, sb, true); err != nil {
			stepLog.Errorf("finish interrupted pause: %v", err)
			markLocalPauseFailed(sb, err)
			_ = s.cubeboxMgr.cubeboxManger.SyncByID(ctx, sb.ID)
			return true
		}
		stepLog.Warnf("interrupted pause was committed; removed the live VM")
		return true
	}

	switch s.pauseAttemptVM(ctx, sb) {
	case pauseVMAlive:
		// Clean up before the stamp goes back: CleanupTemplate drops the
		// attempt's package only while the sandbox still names it.
		cleanupOK := s.cleanupPauseAttempt(ctx, attempt)
		applyPauseBusyRejectLocalState(sb, attempt.PrevSnapshotID, attempt.SnapshotID, cleanupOK)
		// After a restart the status was read while the guest was frozen, and
		// a sandbox that was not running then got no probes.
		if err := pauseRefreshStatus(s, ctx, sb); err != nil {
			stepLog.Warnf("refresh status after undoing the pause: %v", err)
		}
		if req, err := sb.CopyOriginalRequest(); err == nil && req != nil && !config.RecoverLivenessProbesDisabled() {
			s.restarts.Start(sb.ID, req)
		}
		stepLog.Warnf("interrupted pause undone; the sandbox keeps running")
	case pauseVMGone:
		if entry, _ := lookupPauseCatalog(attempt.SnapshotID, attempt.Backend); entry == nil {
			s.cleanupPauseAttempt(ctx, attempt)
		}
		markLocalPauseFailed(sb, errors.New("pause was interrupted by a Cubelet restart and the VM is gone"))
		stepLog.Errorf("interrupted pause failed; the VM is gone")
	default:
		return false
	}
	_ = s.cubeboxMgr.cubeboxManger.SyncByID(ctx, sb.ID)
	return true
}

// pauseAttemptVM reports what is left of the VM of a sandbox whose Pause was
// cut off. A keep_vm shim holds the guest paused until told otherwise, so it
// is told to resume; that call is idempotent. A shim without keep_vm deletes
// the guest inside PauseToSnapshot and answers no status query until that
// call has returned, so PAUSED from it means the guest is gone. A query sent
// while the call still runs times out, and the attempt is tried again.
func (s *service) pauseAttemptVM(ctx context.Context, sb *cubeboxstore.CubeBox) pauseVM {
	queryCtx, cancel := context.WithTimeout(ctx, reconcileStatusTimeout)
	defer cancel()
	status, found, err := pauseTaskStatus(s, queryCtx, sb)
	if err != nil {
		log.G(ctx).Warnf("settle pause %s: task status: %v", sb.ID, err)
		return pauseVMUnknown
	}
	if !found || status == containerd.Stopped {
		return pauseVMGone
	}
	if status != containerd.Running && status != containerd.Paused {
		return pauseVMUnknown
	}
	if !shimSupportsPauseKeepVM(s.shimCapabilitiesForPause(ctx, sb)) {
		if status == containerd.Paused {
			return pauseVMGone
		}
		return pauseVMAlive
	}
	if _, err := s.resumePauseSnapshotWithShim(ctx, sb.ID); err != nil {
		log.G(ctx).Warnf("settle pause %s: resume: %v", sb.ID, err)
		return pauseVMUnknown
	}
	return pauseVMAlive
}

// Runtime boundaries for tests.
var (
	pauseTaskStatus    = (*service).shimTaskStatus
	pauseRefreshStatus = func(s *service, ctx context.Context, sb *cubeboxstore.CubeBox) error {
		return cubes.RecoverPod(ctx, s.cubeboxMgr.client, sb)
	}
)

// shimTaskStatus asks the shim for the status of the sandbox task. found is
// false when the task is gone.
func (s *service) shimTaskStatus(ctx context.Context, sb *cubeboxstore.CubeBox) (containerd.ProcessStatus, bool, error) {
	fc := sb.FirstContainer()
	if fc == nil {
		return "", false, nil
	}
	cntr := fc.Container
	if cntr == nil {
		if s.cubeboxMgr == nil || s.cubeboxMgr.client == nil {
			return "", false, errors.New("containerd client is not ready")
		}
		loaded, err := s.cubeboxMgr.client.LoadContainer(ctx, fc.ID)
		if cubes.IsNotFoundContainerError(err) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		cntr = loaded
	}
	task, err := cntr.Task(ctx, nil)
	if cubes.IsNotFoundContainerError(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	st, err := task.Status(ctx)
	if cubes.IsNotFoundContainerError(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return st.Status, true, nil
}

// cleanupPauseAttempt removes what the attempt wrote: its work dir, and its
// objects and package through CleanupTemplate.
func (s *service) cleanupPauseAttempt(ctx context.Context, attempt *cubeboxstore.PauseAttempt) bool {
	discardPauseWorkDir(attempt.Backend, attempt.SnapshotID)
	return s.bestEffortCleanupPauseSnapshot(ctx, "settle-pause", attempt.SnapshotID, attempt.Backend)
}

// discardPauseWorkDir removes <home>.tmp of a pause snapshot, which is what a
// Pause that never published leaves behind.
func discardPauseWorkDir(backend, snapID string) {
	layout, err := pauseSnapshotLayout(backend, storage.SnapshotKindPause, snapID, "", "")
	if err != nil {
		return
	}
	layout.discardTmpDir()
}
