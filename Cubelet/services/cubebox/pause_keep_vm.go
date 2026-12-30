// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"fmt"
	"strings"

	"github.com/containerd/containerd/api/services/tasks/v1"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	shimextv1 "github.com/tencentcloud/CubeSandbox/Cubelet/api/shimext/v1"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/capability"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
)

// shimSupportsPauseKeepVM reports whether the shim declares PauseToSnapshot
// keep_vm support: the paused VM stays alive until Cubelet destroys it
// (success) or resumes it through PauseSnapshotResume (failure rollback).
func shimSupportsPauseKeepVM(resolved capability.Resolved) bool {
	return resolved.Capabilities.Has(capability.CapUpdatePauseToSnapshotKeepVM, capability.LevelInitial)
}

func isPauseRolledBackError(err error) bool {
	return err != nil && strings.Contains(err.Error(), capability.ErrCodePauseRolledBack)
}

// classifyPauseUpdateFailure classifies a failed PauseToSnapshot Task.Update.
// A transport error is ambiguous: the shim may have paused the guest and kept
// it alive (keep_vm) while the reply was lost. The resume RPC is idempotent,
// so it releases the hold before the pause is judged failed: resumed=true is
// a rollback, resumed=false means the shim failed before freezing the guest
// (notFrozen). Either way the sandbox is RUNNING and the pause is retryable.
func classifyPauseUpdateFailure(
	err error,
	keepVM bool,
	resume func() (bool, error),
) (busyReject, rolledBack, notFrozen bool) {
	rolledBack = isPauseRolledBackError(err)
	busyReject = isPauseBusyReject(err.Error())
	if keepVM && !busyReject && !rolledBack {
		if resumed, resumeErr := resume(); resumeErr == nil {
			rolledBack = resumed
			notFrozen = !resumed
		}
	}
	return busyReject, rolledBack, notFrozen
}

// resumePauseSnapshotWithShim asks the shim to resume the VM kept paused by
// PauseToSnapshot(keep_vm=true). It reports whether a paused VM was actually
// resumed: false means the sandbox was already running (nothing was frozen),
// so callers must not report a pause rollback. The call is idempotent.
func (s *service) resumePauseSnapshotWithShim(ctx context.Context, sandboxID string) (bool, error) {
	client, closeFn, err := dialShimExtService(ctx, sandboxID)
	if err != nil {
		return false, err
	}
	defer closeFn()
	// Rollback must still run if the pause work context is near/at deadline.
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), snapshotResumeTimeout)
	defer cancel()
	rsp, err := client.PauseSnapshotResume(callCtx, &shimextv1.PauseSnapshotResumeRequest{})
	if err != nil {
		return false, fmt.Errorf("pause snapshot resume: %w", err)
	}
	return rsp.GetResumed(), nil
}

// reapPauseShimAfterRollbackFailure best-effort destroys the paused VM and
// reaps the shim process when resuming it during pause rollback failed.
func (s *service) reapPauseShimAfterRollbackFailure(ctx context.Context, sb *cubeboxstore.CubeBox) {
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
			log.G(ctx).Warnf("reap shim after pause rollback failure %s: %v", sb.ID, err)
		}
	}
	if s.cubeboxMgr.client != nil {
		for _, id := range pausedTombstoneContainerIDs(sb) {
			if err := s.cubeboxMgr.client.ContainerService().Delete(ctx, id); err != nil && !errdefs.IsNotFound(err) {
				log.G(ctx).Warnf("delete containerd metadata after pause rollback failure %s: %v", id, err)
			}
		}
	}
}
