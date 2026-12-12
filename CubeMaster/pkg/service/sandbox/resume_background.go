// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
)

// A resume keeps running after its caller gives up: Update runs the resume on
// a detached context under a lock it keeps renewing, and resumeDispatchBudget
// bounds it instead of the caller. A later resume call waits for that lock.

const (
	// defaultResumeDispatchBudget applies when create_timeout_insec is unset.
	defaultResumeDispatchBudget = 600 * time.Second
	// resumeCallbackSlack is the margin the resume callback gets beyond the
	// dispatch budget for the phases around the Create dispatch: placement,
	// the detached RESUMING reverts, the policy rebase, the route refresh and
	// FinishResume.
	resumeCallbackSlack = time.Minute
	// resumeRevertTimeout bounds one RESUMING -> READY rollback.
	resumeRevertTimeout = 2 * time.Second
)

// resumeDispatchBudget bounds how long one resume may keep placing and
// creating the sandbox. It reuses the create budget, so a resume that must
// first fetch the rootfs on a new node gets as long as an ordinary create.
func resumeDispatchBudget() time.Duration {
	if cfg := config.GetConfig(); cfg != nil && cfg.CubeletConf != nil && cfg.CubeletConf.CreateTimeoutInsec > 0 {
		return time.Duration(cfg.CubeletConf.CreateTimeoutInsec) * time.Second
	}
	return defaultResumeDispatchBudget
}

// resumeCallbackBudget bounds the whole resume callback, not just its Create
// dispatch: WithLock renews the sandbox lock while the callback runs, so a
// resume phase that blocks past every budget must not renew the lock forever.
// revertResume detaches from the caller's context with its own timeout, so the
// reverts still complete after this budget expires.
func resumeCallbackBudget() time.Duration {
	return resumeDispatchBudget() + resumeCallbackSlack
}

// dispatchContext bounds one placement attempt by the resume budget and ends
// it, with the cause sandboxlock.ErrLockLost, as soon as this process loses
// the resume lock: another operation may own the sandbox by then. When the
// lock is already lost the returned context is already canceled, so nothing
// is sent.
func dispatchContext(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	held := sandboxlock.HeldContext(ctx)
	if held == nil {
		return context.WithDeadline(ctx, deadline)
	}
	lockCtx, cancelLock := context.WithCancelCause(ctx)
	dctx, cancelDeadline := context.WithDeadline(lockCtx, deadline)
	stop := func() bool { return false }
	if held.Err() != nil {
		log.G(ctx).Warnf("resume: %v; not dispatching", context.Cause(held))
		cancelLock(context.Cause(held))
	} else {
		stop = context.AfterFunc(held, func() {
			log.G(ctx).Warnf("resume: %v; ending the dispatch in flight", context.Cause(held))
			cancelLock(context.Cause(held))
		})
	}
	return dctx, func() {
		stop()
		cancelDeadline()
		cancelLock(context.Canceled)
	}
}

// withDispatchCause adds why ctx ended to err when it ended for a named
// reason, such as sandboxlock.ErrLockLost, so logs and the resume answer say
// so instead of a bare "context canceled". Coded errors stay as they are.
func withDispatchCause(ctx context.Context, err error) error {
	if err == nil || ctx.Err() == nil {
		return err
	}
	cause := context.Cause(ctx)
	if cause == nil || errors.Is(cause, ctx.Err()) {
		return err
	}
	if _, coded := ret.FromError(err); coded {
		return err
	}
	return fmt.Errorf("%w (%v)", err, cause)
}

// resumeLockLost reports that this resume no longer holds its lock, so it
// must not start another placement attempt.
func resumeLockLost(ctx context.Context) bool {
	held := sandboxlock.HeldContext(ctx)
	return held != nil && held.Err() != nil
}

// revertResume puts RESUMING back to READY on a context that outlives the
// caller, so neither a caller that gave up nor a spent budget can leave the
// record stuck in RESUMING.
func revertResume(ctx context.Context, sandboxID, snapID, marker string) error {
	revCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resumeRevertTimeout)
	defer cancel()
	return pausesnap.RevertResume(revCtx, sandboxID, snapID, marker)
}
