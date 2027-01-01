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

func TestQueuedRestartReadsHotplugAfterLifecycleLockWait(t *testing.T) {
	restoreNumaQueries(t, 0, 1)
	sb := newCubeboxWithStatusForTest("sb-hotplug-queued-lock", cubeboxstore.Status{StartedAt: 1})
	initial := resumeReplaceRequest(sb.ID)
	setupQueuedRestart(t, sb, initial)
	data := hotplugVolumePayload{VolumeID: "data", ContainerPath: "/data", Driver: "cos", PrivateData: "config", ReadOnly: true}
	_, err := mergeHotplugBinding(sb, data)
	require.NoError(t, err)

	flow := &restartRecordingFlow{}
	s := queuedRestartServiceForTest(sb, flow)
	logs := hotplugVolumePayload{VolumeID: "logs", ContainerPath: "/logs", Driver: "s3", PrivateData: "logs-config"}
	unlock := s.sandboxLifecycleLocks.Lock(sb.ID)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	waiting := &queuedRestartLockWaitContext{Context: ctx, waiting: make(chan struct{})}
	attached := make(chan error, 1)
	go func() {
		defer unlock()
		select {
		case <-waiting.waiting:
			_, err := mergeHotplugBinding(sb, logs)
			attached <- err
		case <-ctx.Done():
			attached <- ctx.Err()
		}
	}()

	rsp, class, err := s.restartClassified(waiting, sb.ID)
	select {
	case attachErr := <-attached:
		require.NoError(t, attachErr)
	case <-ctx.Done():
		t.Fatal("restart did not wait for the in-flight hotplug")
	}
	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_Success, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
	require.Equal(t, restartOK, class)
	require.Equal(t, 1, flow.destroyCalls)
	require.Equal(t, 1, flow.createCalls)
	startup := flow.startup.ReqInfo
	require.Equal(t, initial.GetRequestID(), startup.GetRequestID())
	require.Equal(t, initial.GetRequestID(), rsp.GetRequestID())
	require.Equal(t, sb.ID, startup.GetAnnotations()[constants.MasterAnnotationDesiredSandboxID])
	requireRestartBinding(t, startup, data)
	requireRestartBinding(t, startup, logs)
}

func TestQueuedRestartOriginalRequestWithoutDesiredID(t *testing.T) {
	restoreNumaQueries(t, 0, 1)
	sb := newCubeboxWithStatusForTest("sb-restart-legacy-id", cubeboxstore.Status{StartedAt: 1})
	setupQueuedRestart(t, sb, resumeReplaceRequest(""))
	flow := &restartRecordingFlow{}
	s := queuedRestartServiceForTest(sb, flow)
	rsp, class, err := s.restartClassified(t.Context(), sb.ID)
	require.NoError(t, err)
	require.Equal(t, restartOK, class)
	require.Equal(t, sb.ID, rsp.GetSandboxID())
	require.Equal(t, 1, flow.createCalls)
	require.Equal(t, sb.ID, flow.startup.SandboxID)
	require.Empty(t, flow.startup.ReqInfo.GetAnnotations()[constants.MasterAnnotationDesiredSandboxID])
}

func setupQueuedRestart(t *testing.T, sb *cubeboxstore.CubeBox, req *cubebox.RunCubeSandboxRequest) {
	t.Helper()
	req.RestartPolicy = restartpolicy.OnFailure
	sb.FirstContainer().Config = proto.Clone(req.Containers[0]).(*cubebox.ContainerConfig)
	require.NoError(t, sb.SetOriginalRequest(req))
}

func requireRestartBinding(t *testing.T, req *cubebox.RunCubeSandboxRequest, payload hotplugVolumePayload) {
	t.Helper()
	complete, err := describeVolumeBinding(req.GetVolumes(), requestMounts(req), req.GetAnnotations(), payload)
	require.NoError(t, err)
	require.True(t, complete, "rebuild must include volume %s", payload.VolumeID)
}

type restartRecordingFlow struct {
	fakeCreateFlow
	startup *workflow.CreateContext
}

func (f *restartRecordingFlow) Create(ctx context.Context, opts *workflow.CreateContext) error {
	f.startup = opts
	return f.fakeCreateFlow.Create(ctx, opts)
}

func queuedRestartServiceForTest(sb *cubeboxstore.CubeBox, flow workflow.Flow) *service {
	s := createServiceForTest(sb, flow, time.Minute)
	addRestartDestroyFlow(s, flow)
	return s
}

func addRestartDestroyFlow(s *service, flow workflow.Flow) {
	s.engine.AddFlow("destroy", &workflow.Workflow{
		Name: "destroy", Limiter: semaphore.NewLimiter(1),
		Steps: []*workflow.Step{{Name: flow.ID(), Actions: []workflow.Flow{flow}}},
	})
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
