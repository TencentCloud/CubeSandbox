// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package task

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/recov"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapconcurrent"
)

// fakeAcquireHandler lets Acquire fail deterministically and records whether
// Release or HandleTask is ever reached.
type fakeAcquireHandler struct {
	wrapconcurrent.ConcurrentHandle
	acquireErr error
	releases   int32
	handled    int32
}

func (f *fakeAcquireHandler) Acquire(context.Context) error { return f.acquireErr }

func (f *fakeAcquireHandler) Release() { atomic.AddInt32(&f.releases, 1) }

func (f *fakeAcquireHandler) HandleTask(context.Context, *Task) error {
	atomic.AddInt32(&f.handled, 1)
	return nil
}

// TestWorkHandlerAcquireFailureSkipsExecutionAndRelease guards the fix for the
// double-execution / semaphore-corruption bug: when Acquire fails the task must
// be re-queued exactly once, must NOT be executed, and must NOT Release a slot
// it never acquired.
func TestWorkHandlerAcquireFailureSkipsExecutionAndRelease(t *testing.T) {
	h := &fakeAcquireHandler{acquireErr: context.DeadlineExceeded}

	old := l
	l = &localTask{
		handles:      map[OpType]taskHandler{DestroySandbox: h},
		initialDelay: 0, // keep backoffRetryDelay from sleeping
	}
	defer func() { l = old }()

	var queued int32
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(AddAsyncTask, func(*Task) error {
		atomic.AddInt32(&queued, 1)
		return nil
	})

	err := l.workHandler(&Task{TaskType: DestroySandbox, Ctx: context.Background()})

	require.Error(t, err, "acquire failure must surface to the queue worker")
	require.Equal(t, int32(0), atomic.LoadInt32(&h.handled), "task must not run when Acquire failed")
	require.Equal(t, int32(0), atomic.LoadInt32(&h.releases), "Release must not run without a matching Acquire")
	require.Equal(t, int32(1), atomic.LoadInt32(&queued), "task must be re-queued exactly once")
}

// realSemaphoreHandler uses the embedded ConcurrentHandle's real Acquire /
// Release instead of stubs, so the weighted-semaphore bookkeeping itself is
// under test.
type realSemaphoreHandler struct {
	wrapconcurrent.ConcurrentHandle
	handled int32
}

func (f *realSemaphoreHandler) HandleTask(context.Context, *Task) error {
	atomic.AddInt32(&f.handled, 1)
	return nil
}

// TestWorkHandlerWithRealSemaphore is an integration test over the real
// weighted semaphore: while the only slot is held, a task must be re-queued
// without executing and WITHOUT a phantom Release (which used to drive the
// semaphore count negative, panic, and permanently widen the limiter); once
// the slot is freed the same task must execute exactly once and the limiter
// must end up balanced.
func TestWorkHandlerWithRealSemaphore(t *testing.T) {
	h := &realSemaphoreHandler{}
	h.SetLimiter(1)

	old := l
	l = &localTask{
		handles:      map[OpType]taskHandler{DestroySandbox: h},
		initialDelay: 0,
	}
	defer func() { l = old }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(reportMetric, func(*Task, error) {})
	patches.ApplyFunc(recov.GoWithRecover, func(h func(), _ ...func(interface{})) { h() })
	var queued int32
	patches.ApplyFunc(AddAsyncTask, func(*Task) error {
		atomic.AddInt32(&queued, 1)
		return nil
	})

	// Occupy the only slot so the task's Acquire must time out.
	require.NoError(t, h.ConcurrentHandle.Acquire(context.Background()))

	job := &Task{TaskType: DestroySandbox, Ctx: context.Background()}
	err := l.workHandler(job)
	require.Error(t, err, "slot held ? acquire must fail")
	require.Equal(t, int32(0), atomic.LoadInt32(&h.handled), "slot held ? task must not run")
	require.Equal(t, int32(1), atomic.LoadInt32(&queued), "slot held ? task re-queued once")

	// No phantom Release: a spurious Release would have widened the limiter
	// and let this second Acquire succeed immediately.
	acqCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.Error(t, h.ConcurrentHandle.Acquire(acqCtx), "the held slot must still be occupied")

	// Free the slot: the task now executes exactly once and Release balances,
	// leaving the limiter with the single execution slot already returned.
	h.ConcurrentHandle.Release()
	require.NoError(t, l.workHandler(job), "slot free ? task must run")
	require.Equal(t, int32(1), atomic.LoadInt32(&h.handled))
	require.Equal(t, int32(1), atomic.LoadInt32(&queued), "no extra re-queue on success")
	require.NoError(t, h.ConcurrentHandle.Acquire(context.Background()),
		"the execute/Release pair must balance the limiter")
}

// TestWorkHandlerAcquireFailureQueueFull covers the double failure: acquire
// times out AND the re-queue Push returns ErrFull. The task is dropped for
// real (the caller already got a 2xx), so the error must surface composed
// instead of being swallowed, and the task must not execute.
func TestWorkHandlerAcquireFailureQueueFull(t *testing.T) {
	h := &fakeAcquireHandler{acquireErr: context.DeadlineExceeded}

	old := l
	l = &localTask{
		handles:      map[OpType]taskHandler{DestroySandbox: h},
		initialDelay: 0,
	}
	defer func() { l = old }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(recov.GoWithRecover, func(h func(), _ ...func(interface{})) { h() })
	errQueueFull := errors.New("queue is full")
	var requeues int32
	patches.ApplyFunc(AddAsyncTask, func(*Task) error {
		atomic.AddInt32(&requeues, 1)
		return errQueueFull
	})

	err := l.workHandler(&Task{TaskType: DestroySandbox, Ctx: context.Background()})

	require.Error(t, err, "acquire + re-queue double failure must surface")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Contains(t, err.Error(), "queue is full")
	require.Equal(t, int32(0), atomic.LoadInt32(&h.handled), "dropped task must not run")
	require.Equal(t, int32(0), atomic.LoadInt32(&h.releases), "dropped task must not Release")
	require.Equal(t, int32(1), atomic.LoadInt32(&requeues), "re-queue attempted exactly once")
}
