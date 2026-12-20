// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func queuedRestartManager(t *testing.T, sb *cubeboxstore.CubeBox, flow *restartRecordingFlow) *restartMgr {
	t.Helper()
	restoreNumaQueries(t, 0, 1)
	setupQueuedRestart(t, sb, resumeReplaceRequest(sb.ID))
	s := queuedRestartServiceForTest(sb, flow)
	store := newMemBoxSet(sb)
	s.cubeboxMgr.cubeboxManger = store
	m := newRestartMgr(store)
	m.restarter, s.restarts = s, m
	m.slots = make(chan struct{}, 1)
	armRestartRun(m, sb, fastBackoff())
	t.Cleanup(func() { m.Stop(sb.ID) })
	return m
}

func waitForQueuedRestart(t *testing.T, m *restartMgr, id string) {
	t.Helper()
	require.Eventually(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		run := m.runs[id]
		return run == nil || !run.restarting
	}, 2*time.Second, time.Millisecond)
	select {
	case m.slots <- struct{}{}:
		m.releaseRestartSlot()
	case <-time.After(2 * time.Second):
		t.Fatal("restart did not release its rebuild slot")
	}
}

func TestQueuedRestartManagerIncludesHotplugDuringBackoff(t *testing.T) {
	sb := newCubeboxWithStatusForTest("sb-queued-manager", cubeboxstore.Status{StartedAt: 1})
	flow := &restartRecordingFlow{}
	m := queuedRestartManager(t, sb, flow)
	m.slots <- struct{}{} // Keep the rebuild queued until hotplug has completed.
	m.OnExit(sb.ID, 1, restartpolicy.ReasonError)
	require.Eventually(t, func() bool {
		sb.RLock()
		defer sb.RUnlock()
		return sb.RestartState == restartpolicy.StateBackOff && sb.NextRestartAt != 0
	}, 2*time.Second, time.Millisecond)

	payload := hotplugVolumePayload{VolumeID: "data", ContainerPath: "/data", Driver: "cos", PrivateData: "config", ReadOnly: true}
	changed, err := mergeHotplugBinding(sb, payload)
	require.NoError(t, err)
	require.True(t, changed)
	select {
	case <-m.slots:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out releasing the held rebuild slot")
	}
	waitForQueuedRestart(t, m, sb.ID)
	require.Equal(t, 1, flow.destroyCalls)
	require.Equal(t, 1, flow.createCalls)
	requireRestartBinding(t, flow.startup.ReqInfo, payload)

	// The next exit must still be scheduled and read the latest network policy.
	updated := &cubebox.CubeNetworkConfig{AllowOut: []string{"10.0.0.0/8"}}
	sb.CubeNetworkConfig = cloneCubeNetworkConfig(updated)
	m.OnExit(sb.ID, 1, restartpolicy.ReasonError)
	waitForQueuedRestart(t, m, sb.ID)
	require.Equal(t, 2, flow.createCalls)
	requireRestartBinding(t, flow.startup.ReqInfo, payload)
	require.True(t, proto.Equal(updated, flow.startup.ReqInfo.GetCubeNetworkConfig()))
}

func TestQueuedRestartManagerInvalidStoredRequestGivesUp(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     []byte
		message string
	}{
		{"missing", nil, "missing original create request"},
		{"corrupt", []byte{0xff}, "cannot decode original create request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLog(t)
			sb := newCubeboxWithStatusForTest("sb-queued-invalid", cubeboxstore.Status{StartedAt: 1})
			flow := &restartRecordingFlow{}
			m := queuedRestartManager(t, sb, flow)
			sb.RestartCount, sb.DestroyFailCount = 2, 1
			sb.OriginalRequest = tc.raw
			m.OnExit(sb.ID, 17, restartpolicy.ReasonError)
			waitForQueuedRestart(t, m, sb.ID)

			require.Equal(t, restartpolicy.StateGaveUp, sb.RestartState)
			require.Zero(t, sb.NextRestartAt)
			require.EqualValues(t, 2, sb.RestartCount)
			require.EqualValues(t, 1, sb.DestroyFailCount)
			require.EqualValues(t, 17, sb.LastExitCode)
			require.Equal(t, string(restartpolicy.ReasonError), sb.LastExitReason)
			require.Equal(t, tc.raw, sb.OriginalRequest)
			require.Zero(t, flow.destroyCalls)
			require.Zero(t, flow.createCalls)
			require.Contains(t, logs.String(), tc.message)
			require.NotContains(t, m.runs, sb.ID)
		})
	}
}

func TestQueuedRestartManagerExitDuringRebuild(t *testing.T) {
	for _, tc := range []struct {
		reason      restartpolicy.Reason
		code        int32
		wantCreates int
		wantState   string
	}{
		{restartpolicy.ReasonCompleted, 0, 1, restartpolicy.StateSucceeded},
		{restartpolicy.ReasonError, 1, 2, restartpolicy.StateRunning},
	} {
		t.Run(string(tc.reason), func(t *testing.T) {
			sb := newCubeboxWithStatusForTest("sb-queued-exit", cubeboxstore.Status{StartedAt: 1})
			flow := &restartRecordingFlow{}
			m := queuedRestartManager(t, sb, flow)
			flow.onCreate = func(*workflow.CreateContext) error {
				if flow.createCalls == 1 {
					m.OnExit(sb.ID, tc.code, tc.reason)
				}
				return nil
			}
			m.OnExit(sb.ID, 1, restartpolicy.ReasonError)
			waitForQueuedRestart(t, m, sb.ID)
			require.Equal(t, tc.wantCreates, flow.createCalls)
			require.Equal(t, tc.wantState, sb.RestartState)
			require.Equal(t, tc.wantState == restartpolicy.StateRunning, m.runs[sb.ID] != nil)
		})
	}
}
