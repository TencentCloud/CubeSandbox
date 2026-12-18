// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestQueuedRestartManagerKeepsEffectiveRequest(t *testing.T) {
	restoreNumaQueries(t, 0, 1)
	sb := newCubeboxWithStatusForTest("sb-queued-manager", cubeboxstore.Status{StartedAt: 1})
	initial := resumeReplaceRequest(sb.ID)
	initial.RestartPolicy = restartpolicy.OnFailure
	sb.FirstContainer().Config = proto.Clone(initial.Containers[0]).(*cubebox.ContainerConfig)
	require.NoError(t, sb.SetOriginalRequest(initial))
	sb.CubeNetworkConfig = &cubebox.CubeNetworkConfig{AllowOut: []string{"10.0.0.0/8"}}
	var startup *cubebox.RunCubeSandboxRequest
	flow := &fakeCreateFlow{onCreate: func(opts *workflow.CreateContext) error {
		startup = proto.Clone(opts.ReqInfo).(*cubebox.RunCubeSandboxRequest)
		return nil
	}}
	store := newMemBoxSet(sb)
	s := queuedRestartServiceForTest(sb, flow)
	s.cubeboxMgr.cubeboxManger = store
	m := newRestartMgr(store)
	m.restarter, s.restarts = s, m
	m.slots = make(chan struct{}, 1)
	m.slots <- struct{}{} // Hold the rebuild until after OnExit captures the request.
	t.Cleanup(func() { m.Stop(sb.ID) })
	armRestartRun(m, sb, fastBackoff())
	m.OnExit(sb.ID, 1, restartpolicy.ReasonError)
	require.Eventually(t, func() bool {
		sb.RLock()
		defer sb.RUnlock()
		return sb.RestartState == restartpolicy.StateBackOff && sb.NextRestartAt != 0
	}, 2*time.Second, time.Millisecond)

	unlock := s.sandboxLifecycleLocks.Lock(sb.ID)
	payload := hotplugVolumePayload{VolumeID: "data", ContainerPath: "/data", Driver: "cos", PrivateData: "config", ReadOnly: true}
	changed, err := mergeHotplugBinding(sb, payload)
	unlock()
	require.NoError(t, err)
	require.True(t, changed)
	latest, err := sb.CopyOriginalRequest()
	require.NoError(t, err)
	m.noteHotplug(sb.ID, latest)
	<-m.slots
	require.Eventually(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		run := m.runs[sb.ID]
		return run != nil && !run.restarting
	}, 2*time.Second, time.Millisecond)
	// The slot is released after runOneRestart returns, including Start.
	select {
	case m.slots <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("the restart did not release its rebuild slot")
	}
	m.mu.Lock()
	cached := proto.Clone(m.runs[sb.ID].req).(*cubebox.RunCubeSandboxRequest)
	m.mu.Unlock()
	require.Equal(t, 1, flow.createCalls)
	require.Equal(t, 1, flow.destroyCalls)
	for _, req := range []*cubebox.RunCubeSandboxRequest{startup, cached} {
		complete, err := describeVolumeBinding(req.GetVolumes(), requestMounts(req), req.GetAnnotations(), payload)
		require.NoError(t, err)
		require.True(t, complete, "both the actual rebuild and subsequent scheduling must include the volume")
		require.Equal(t, sb.ID, req.GetAnnotations()[constants.MasterAnnotationDesiredSandboxID])
	}
	for _, req := range []*cubebox.RunCubeSandboxRequest{startup, cached} {
		require.True(t, proto.Equal(sb.CubeNetworkConfig, req.CubeNetworkConfig), "the current network policy must survive the rebuild and cache refresh")
	}
}

func TestQueuedRestartManagerCorruptRequestGivesUp(t *testing.T) {
	logs := captureLog(t)
	sb := newCubeboxWithStatusForTest("sb-queued-corrupt", cubeboxstore.Status{StartedAt: 1})
	initial := resumeReplaceRequest(sb.ID)
	initial.RestartPolicy = restartpolicy.OnFailure
	require.NoError(t, sb.SetOriginalRequest(initial))
	sb.RestartCount, sb.DestroyFailCount = 2, 1
	store := newMemBoxSet(sb)
	flow := &fakeCreateFlow{}
	s := queuedRestartServiceForTest(sb, flow)
	s.cubeboxMgr.cubeboxManger = store
	m := newRestartMgr(store)
	m.restarter, s.restarts = s, m
	m.slots = make(chan struct{}, 1)
	t.Cleanup(func() { m.Stop(sb.ID) })
	armRestartRun(m, sb, fastBackoff())
	sb.Lock()
	sb.OriginalRequest = []byte{0xff}
	sb.Unlock()
	m.OnExit(sb.ID, 17, restartpolicy.ReasonError)
	require.Eventually(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		run := m.runs[sb.ID]
		return run == nil || !run.restarting
	}, 2*time.Second, time.Millisecond)
	// Join the attempt before inspecting its log and workflow counters.
	select {
	case m.slots <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("the failed attempt did not release its rebuild slot")
	}
	sb.RLock()
	state, next := sb.RestartState, sb.NextRestartAt
	count, destroyFails := sb.RestartCount, sb.DestroyFailCount
	raw := append([]byte(nil), sb.OriginalRequest...)
	code, reason := sb.LastExitCode, sb.LastExitReason
	sb.RUnlock()
	require.Equal(t, restartpolicy.StateGaveUp, state)
	require.Zero(t, next)
	m.mu.Lock()
	_, tracked := m.runs[sb.ID]
	m.mu.Unlock()
	require.False(t, tracked)
	require.EqualValues(t, 2, count)
	require.EqualValues(t, 1, destroyFails)
	require.EqualValues(t, 17, code)
	require.Equal(t, string(restartpolicy.ReasonError), reason)
	require.Equal(t, []byte{0xff}, raw)
	require.Zero(t, flow.destroyCalls)
	require.Zero(t, flow.createCalls)
	require.Contains(t, logs.String(), sb.ID)
	require.Contains(t, logs.String(), "cannot decode original create request")
}

func TestQueuedRestartManagerUsesEffectivePolicyForQueuedExit(t *testing.T) {
	restoreNumaQueries(t, 0, 1)
	sb := newCubeboxWithStatusForTest("sb-queued-policy", cubeboxstore.Status{StartedAt: 1})
	captured := resumeReplaceRequest(sb.ID)
	captured.RestartPolicy = restartpolicy.OnFailure
	latest := proto.Clone(captured).(*cubebox.RunCubeSandboxRequest)
	// Distinct policies expose which request the queued-exit decision uses.
	latest.RestartPolicy = restartpolicy.Always
	require.NoError(t, sb.SetOriginalRequest(latest))
	store := newMemBoxSet(sb)
	m := newRestartMgr(store)
	armRestartRun(m, sb, fastBackoff())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.mu.Lock()
	run := m.runs[sb.ID]
	run.restarting, run.cancel = true, cancel
	m.mu.Unlock()
	t.Cleanup(func() { m.Stop(sb.ID) })
	flow := &fakeCreateFlow{onCreate: func(*workflow.CreateContext) error {
		m.OnExit(sb.ID, 0, restartpolicy.ReasonCompleted)
		return nil
	}}
	s := queuedRestartServiceForTest(sb, flow)
	s.cubeboxMgr.cubeboxManger = store
	m.restarter, s.restarts = s, m
	require.Equal(t, restartLoopAgain, m.runOneRestart(ctx, sb.ID, captured))
	m.mu.Lock()
	sameRun := m.runs[sb.ID] == run
	queued, suppressed, restarting := run.queued, run.suppressArmed, run.restarting
	m.mu.Unlock()
	require.True(t, sameRun, "continuing a queued restart must not call Start or replace the run")
	require.NoError(t, ctx.Err(), "Start must not cancel the loop before its next attempt")
	require.Nil(t, queued)
	require.True(t, suppressed, "destroy exits remain suppressed until a rebuild is accepted")
	require.True(t, restarting)
	require.Equal(t, restartpolicy.StateBackOff, sb.RestartState)
	require.Equal(t, string(restartpolicy.ReasonCompleted), sb.LastExitReason)
	require.Equal(t, 1, flow.createCalls)
}
