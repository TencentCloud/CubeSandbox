// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/semaphore"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func TestQueuedRestartUsesLatestHotplugRequest(t *testing.T) {
	restoreNumaQueries(t, 0, 1)
	for _, captureBefore := range []bool{true, false} {
		name := "captured_after_hotplug"
		if captureBefore {
			name = "captured_before_hotplug"
		}
		t.Run(name, func(t *testing.T) {
			sb := newCubeboxWithStatusForTest("sb-hotplug-queued-restart", cubeboxstore.Status{StartedAt: 1})
			initial := resumeReplaceRequest(sb.ID)
			initial.RestartPolicy = restartpolicy.OnFailure
			sb.FirstContainer().Config = proto.Clone(initial.Containers[0]).(*cubebox.ContainerConfig)
			require.NoError(t, sb.SetOriginalRequest(initial))
			mgr := newRestartMgr(&memBoxes{cb: sb})
			mgr.armCreate(sb.ID, initial)
			t.Cleanup(func() { mgr.Stop(sb.ID) })
			// Model the request captured before the restart loop waits, without
			// relying on wall-clock backoff or actually scheduling an exit.
			captured := proto.Clone(mgr.runs[sb.ID].req).(*cubebox.RunCubeSandboxRequest)
			var startup *workflow.CreateContext
			flow := &fakeCreateFlow{onCreate: func(opts *workflow.CreateContext) error {
				startup = opts
				return nil
			}}
			s := queuedRestartServiceForTest(sb, flow)
			payloads := []hotplugVolumePayload{
				{VolumeID: "data", ContainerPath: "/data", Driver: "cos", PrivateData: "config", ReadOnly: true},
				{VolumeID: "logs", ContainerPath: "/logs", Driver: "s3", PrivateData: "logs-config"},
			}
			for attempt, payload := range payloads {
				changed, err := mergeHotplugBinding(sb, payload)
				require.NoError(t, err)
				require.True(t, changed)
				latest, err := sb.CopyOriginalRequest()
				require.NoError(t, err)
				mgr.noteHotplug(sb.ID, latest)
				for _, req := range []*cubebox.RunCubeSandboxRequest{latest, mgr.runs[sb.ID].req} {
					complete, err := describeVolumeBinding(req.GetVolumes(), requestMounts(req), req.GetAnnotations(), payload)
					require.NoError(t, err)
					require.True(t, complete, "stored request and manager cache must contain the hotplug")
				}
				if attempt == 0 && !captureBefore {
					captured = proto.Clone(mgr.runs[sb.ID].req).(*cubebox.RunCubeSandboxRequest)
				}
				if captureBefore {
					require.Empty(t, captured.GetVolumes(), "the queued loop retains its earlier request")
					captured.RequestID = "queued-restart-request"
				} else {
					captured.RequestID = ""
				}
				if attempt > 0 {
					// A successful runOneRestart can put its old request back in the cache.
					mgr.Start(sb.ID, captured)
					require.True(t, proto.Equal(captured, mgr.runs[sb.ID].req))
					require.Less(t, len(mgr.runs[sb.ID].req.GetVolumes()), attempt+1, "Start overwrote the cache with an older request")
				}
				raw := append([]byte(nil), sb.OriginalRequest...)
				caller := proto.Clone(captured)
				rsp, class, _, err := s.restartClassified(context.Background(), captured)
				require.NoError(t, err)
				require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
				require.Equal(t, restartOK, class)
				require.Equal(t, attempt+1, flow.destroyCalls)
				require.Equal(t, attempt+1, flow.createCalls)
				require.NotNil(t, startup)
				require.Equal(t, captured.GetRequestID(), startup.ReqInfo.GetRequestID())
				require.Equal(t, captured.GetRequestID(), rsp.GetRequestID())
				require.Equal(t, sb.ID, startup.ReqInfo.GetAnnotations()[constants.MasterAnnotationDesiredSandboxID])
				require.Equal(t, sb.ID, startup.SandboxID, "the workflow must keep the ID from the restart entry request")
				require.Equal(t, sb.ID, rsp.GetSandboxID())
				require.Equal(t, raw, sb.OriginalRequest, "per-attempt RequestID must not change stored bytes")
				require.True(t, proto.Equal(caller, captured), "restart must not modify its caller's request")
				for _, confirmed := range payloads[:attempt+1] {
					complete, err := describeVolumeBinding(startup.ReqInfo.GetVolumes(), requestMounts(startup.ReqInfo), startup.ReqInfo.GetAnnotations(), confirmed)
					require.NoError(t, err)
					require.True(t, complete, "Create must preserve every confirmed hotplug")
				}
			}
		})
	}
}

func TestQueuedRestartOriginalRequestMissingOrCorrupt(t *testing.T) {
	restoreNumaQueries(t, 0, 1)
	for _, corrupt := range []bool{false, true} {
		name := "missing_falls_back_to_entry_request"
		if corrupt {
			name = "corrupt_stops_before_destroy"
		}
		t.Run(name, func(t *testing.T) {
			sb := newCubeboxWithStatusForTest("sb-hotplug-queued-original", cubeboxstore.Status{StartedAt: 1})
			sb.RestartCount = 3
			if corrupt {
				sb.OriginalRequest = []byte{0xff}
			}
			req := resumeReplaceRequest(sb.ID)
			var startup *cubebox.RunCubeSandboxRequest
			flow := &fakeCreateFlow{onCreate: func(opts *workflow.CreateContext) error {
				startup = opts.ReqInfo
				return nil
			}}
			s := queuedRestartServiceForTest(sb, flow)
			rsp, class, _, err := s.restartClassified(context.Background(), req)
			require.NoError(t, err)
			if corrupt {
				require.Equal(t, errorcode.ErrorCode_PreConditionFailed, rsp.GetRet().GetRetCode())
				require.Equal(t, restartRequestInvalid, class)
				require.Zero(t, flow.destroyCalls)
				require.Zero(t, flow.createCalls)
				require.EqualValues(t, 3, sb.RestartCount)
				require.Equal(t, []byte{0xff}, sb.OriginalRequest)
				return
			}
			require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
			require.Equal(t, restartOK, class)
			require.Equal(t, 1, flow.destroyCalls)
			require.Equal(t, 1, flow.createCalls)
			require.True(t, proto.Equal(req, startup), "old records without an original request must use the entry request")
		})
	}
}

func TestQueuedRestartReadsHotplugAfterLifecycleLockWait(t *testing.T) {
	restoreNumaQueries(t, 0, 1)
	sb := newCubeboxWithStatusForTest("sb-hotplug-queued-lock", cubeboxstore.Status{StartedAt: 1})
	stale := resumeReplaceRequest(sb.ID)
	sb.FirstContainer().Config = proto.Clone(stale.Containers[0]).(*cubebox.ContainerConfig)
	require.NoError(t, sb.SetOriginalRequest(stale))
	var startup *cubebox.RunCubeSandboxRequest
	flow := &fakeCreateFlow{onCreate: func(opts *workflow.CreateContext) error {
		startup = opts.ReqInfo
		return nil
	}}
	s := queuedRestartServiceForTest(sb, flow)
	unlock := s.sandboxLifecycleLocks.Lock(sb.ID)
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	waiting := &queuedRestartLockWaitContext{Context: ctx, waiting: make(chan struct{})}
	done := make(chan struct{})
	t.Cleanup(func() { <-done })
	var rsp *cubebox.RunCubeSandboxResponse
	var class restartClass
	var restartErr error
	go func() {
		defer close(done)
		rsp, class, _, restartErr = s.restartClassified(waiting, stale)
	}()
	select {
	case <-waiting.waiting:
	case <-ctx.Done():
		t.Fatal("restart did not wait for the held lifecycle lock")
	}
	payload := hotplugVolumePayload{VolumeID: "data", ContainerPath: "/data", Driver: "cos", PrivateData: "config", ReadOnly: true}
	changed, err := mergeHotplugBinding(sb, payload)
	require.NoError(t, err)
	require.True(t, changed)
	require.Zero(t, flow.destroyCalls)
	require.Zero(t, flow.createCalls)
	unlock()
	unlock = nil
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("restart did not finish after releasing the lifecycle lock")
	}
	require.NoError(t, restartErr)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
	require.Equal(t, restartOK, class)
	require.Equal(t, 1, flow.destroyCalls)
	require.Equal(t, 1, flow.createCalls)
	complete, err := describeVolumeBinding(startup.GetVolumes(), requestMounts(startup), startup.GetAnnotations(), payload)
	require.NoError(t, err)
	require.True(t, complete, "a restart waiting for hotplug must read its request after acquiring the lock")
}

func TestQueuedRestartOriginalRequestWithoutDesiredID(t *testing.T) {
	restoreNumaQueries(t, 0, 1)
	sb := newCubeboxWithStatusForTest("sb-restart-legacy-id", cubeboxstore.Status{StartedAt: 1})
	req := resumeReplaceRequest(sb.ID)
	stored := proto.Clone(req).(*cubebox.RunCubeSandboxRequest)
	delete(stored.Annotations, constants.MasterAnnotationDesiredSandboxID)
	require.NoError(t, sb.SetOriginalRequest(stored))
	flow := &fakeCreateFlow{onCreate: func(opts *workflow.CreateContext) error {
		require.Equal(t, sb.ID, opts.SandboxID, "workflow must reuse the ID selected at restart entry")
		require.Empty(t, opts.ReqInfo.GetAnnotations()[constants.MasterAnnotationDesiredSandboxID])
		return nil
	}}
	rsp, err := queuedRestartServiceForTest(sb, flow).Restart(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
	require.Equal(t, sb.ID, rsp.GetSandboxID())
	require.Equal(t, 1, flow.createCalls)
}

func queuedRestartServiceForTest(sb *cubeboxstore.CubeBox, flow *fakeCreateFlow) *service {
	s := createServiceForTest(sb, flow, time.Minute)
	s.engine.AddFlow("destroy", &workflow.Workflow{
		Name: "destroy", Limiter: semaphore.NewLimiter(1),
		Steps: []*workflow.Step{{Name: flow.ID(), Actions: []workflow.Flow{flow}}},
	})
	return s
}

type queuedRestartLockWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *queuedRestartLockWaitContext) Done() <-chan struct{} {
	// LockContext reaches Done only after TryLock fails on the held lock.
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}
