// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/stretchr/testify/require"
	sandboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/store/sandbox"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"golang.org/x/sys/unix"
)

type pauseCaptureTestTask struct {
	containerd.Task
	pid       uint32
	updateErr error
}

func (task *pauseCaptureTestTask) Pid() uint32 { return task.pid }

func (task *pauseCaptureTestTask) Update(context.Context, ...containerd.UpdateTaskOpts) error {
	return task.updateErr
}

func TestPinPauseCaptureRuntimeWaitsForProcessExit(t *testing.T) {
	live := startSleeper(t)
	task := &pauseCaptureTestTask{pid: uint32(live.Pid)}
	sb := newCubeboxWithStatusForTest("sb-capture-pidfd", cubeboxstore.Status{StartedAt: 1})
	sb.Endpoint = sandboxstore.Endpoint{Pid: task.pid, PidStartTime: live.StartTime + 1}
	_, _, err := (&local{}).pinPauseCaptureRuntime(context.Background(), sb, task)
	require.ErrorContains(t, err, "recorded shim identity")
	require.Equal(t, utils.LivenessAlive, live.Status())

	sb.Endpoint.PidStartTime = live.StartTime
	stop, release, err := (&local{}).pinPauseCaptureRuntime(context.Background(), sb, task)
	if errors.Is(err, unix.ENOSYS) {
		t.Skip("kernel does not support pidfd_open")
	}
	require.NoError(t, err)
	defer release()
	stop(context.Background())
	require.Equal(t, utils.LivenessGone, live.Status())
}

func TestCapturePauseSnapshotTransportErrorWaitsForProcessExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transportErr := errors.New("shim connection closed")
		task := &pauseCaptureTestTask{updateErr: transportErr}
		stopStarted := make(chan struct{})
		writerExited := make(chan struct{})
		type captureResult struct {
			vmRunning bool
			err       error
		}
		result := make(chan captureResult, 1)
		go func() {
			vmRunning, err := capturePauseSnapshot(context.Background(), task, "{}", time.Minute, func(context.Context) {
				close(stopStarted)
				<-writerExited
			})
			result <- captureResult{vmRunning: vmRunning, err: err}
		}()

		synctest.Wait()
		select {
		case <-stopStarted:
		default:
			t.Fatal("transport failure did not start process teardown")
		}
		select {
		case outcome := <-result:
			t.Fatalf("capture returned before process exit: %v", outcome.err)
		default:
		}
		close(writerExited)
		outcome := <-result
		require.False(t, outcome.vmRunning)
		require.ErrorIs(t, outcome.err, transportErr)
	})
}
