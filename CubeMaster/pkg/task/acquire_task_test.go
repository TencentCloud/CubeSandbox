// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package task

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/queueworker"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/wrapconcurrent"
)

type stubTaskHandler struct {
	wrapconcurrent.ConcurrentHandle
	executed atomic.Int32
	done     chan struct{}
}

func (s *stubTaskHandler) HandleTask(context.Context, *Task) error {
	s.executed.Add(1)
	if s.done != nil {
		close(s.done)
	}
	return nil
}

type stubQueueWorker struct {
	queueworker.QueueWorker
	pushed []*Task
}

func (q *stubQueueWorker) Push(e interface{}) error {
	q.pushed = append(q.pushed, e.(*Task))
	return nil
}

func TestWorkHandlerSkipsExecutionAndReleaseOnAcquireFailure(t *testing.T) {
	q := &stubQueueWorker{}
	h := &stubTaskHandler{done: make(chan struct{})}
	h.SetLimiter(1)

	prev := l
	l = &localTask{
		handles:   map[OpType]taskHandler{DestroySandbox: h},
		asyncTask: q,
		ctx:       context.Background(),
	}
	t.Cleanup(func() { l = prev })

	// Occupy the single permit so the next Acquire must wait and fail on cancellation.
	require.NoError(t, h.Acquire(context.Background()))

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	queuedTask := &Task{Ctx: canceledCtx, TaskType: DestroySandbox}
	err := l.workHandler(queuedTask)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []*Task{queuedTask}, q.pushed)
	require.Zero(t, h.executed.Load())

	// Releasing the legitimate permit must not panic with "semaphore: bad release".
	require.NotPanics(t, h.Release)

	// Once the permit is free, a normal task acquires, executes, and releases cleanly.
	err = l.workHandler(&Task{Ctx: context.Background(), TaskType: DestroySandbox})
	require.NoError(t, err)
	select {
	case <-h.done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for task execution")
	}
	require.Equal(t, int32(1), h.executed.Load())

	// Re-acquiring proves the worker released the permit before cleanup restores l.
	require.NoError(t, h.Acquire(context.Background()))
	h.Release()
}
