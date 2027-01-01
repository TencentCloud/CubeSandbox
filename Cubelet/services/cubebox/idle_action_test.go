// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package cubebox

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/telemetry"
	pb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	ec "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func TestIdleActionRejectsChangedEvidence(t *testing.T) {
	for _, kind := range []string{"active", "policy", "node", "interface", "read-error", "future-clock", "disarmed", "no-observer", "debug-cleanup", "idle"} {
		t.Run(kind, func(t *testing.T) {
			sb := newCubeboxWithStatusForTest("idle-guard", cubeboxstore.Status{StartedAt: 1})
			sb.FirstContainer().Container = &fakeDestroyContainer{}
			s, _, flow := newDestroyLifecycleServiceForTest(sb)
			now := uint64(time.Second)
			last := uint64(0)
			idx := uint32(9)
			var readErr error
			obs := &idleObserver{ctx: context.Background(), node: "n", now: func() uint64 { return now }, read: func(string) (uint32, uint64, error) { return idx, last, readErr }}
			s.idle = obs
			require.True(t, obs.Arm(sb, "p", 5, 9))
			defer obs.Disarm(sb)
			timer := obs.timerFor(sb, false)
			timer.mu.Lock()
			timer.timer.Stop()
			timer.timer = nil
			timer.mu.Unlock()
			now = 20 * uint64(time.Second)
			ann := map[string]string{constants.MasterAnnotationsUpdateAction: pb.UpdateActionIdleDestroy, idlePolicyKey: "p", idleNodeKey: "n"}
			switch kind {
			case "debug-cleanup":
				ann["cube.debug.cleanup"] = "true"
				last = now
			case "active":
				last = now
			case "policy":
				ann[idlePolicyKey] = "old"
			case "node":
				ann[idleNodeKey] = "other"
			case "interface":
				idx = 10
			case "read-error":
				readErr = errors.New("map offline")
			case "future-clock":
				last = now + 1
			case "disarmed":
				obs.Disarm(sb)
			case "no-observer":
				s.idle = nil
			}
			rsp, err := s.Update(context.Background(), &pb.UpdateCubeSandboxRequest{SandboxID: sb.ID, Annotations: ann})
			require.NoError(t, err)
			if kind == "idle" {
				require.Equal(t, ec.ErrorCode_Success, rsp.Ret.RetCode)
				require.Equal(t, 1, flow.destroyCalls)
			} else {
				require.Equal(t, ec.ErrorCode_PreConditionFailed, rsp.Ret.RetCode)
				require.Equal(t, "1", string(rsp.ExtInfo[pb.ExtIdleActionNotStarted]))
				require.Zero(t, flow.destroyCalls)
				require.Nil(t, sb.UserMarkDeletedTime)
			}
		})
	}
}

func TestIdleActionRechecksAfterLifecycleLock(t *testing.T) {
	sb := newCubeboxWithStatusForTest("idle-wait", cubeboxstore.Status{StartedAt: 1})
	sb.FirstContainer().Container = &fakeDestroyContainer{}
	s, _, flow := newDestroyLifecycleServiceForTest(sb)
	var now, last atomic.Uint64
	now.Store(uint64(time.Second))
	obs := &idleObserver{ctx: context.Background(), node: "n", now: now.Load, read: func(string) (uint32, uint64, error) { return 9, last.Load(), nil }}
	s.idle = obs
	require.True(t, obs.Arm(sb, "p", 5, 9))
	defer obs.Disarm(sb)
	timer := obs.timerFor(sb, false)
	timer.mu.Lock()
	timer.timer.Stop()
	timer.timer = nil
	timer.mu.Unlock()
	now.Store(uint64(20 * time.Second))
	unlock := s.sandboxLifecycleLocks.Lock(sb.ID)
	done := make(chan *pb.UpdateCubeSandboxResponse, 1)
	go func() {
		rsp, _ := s.Update(context.Background(), &pb.UpdateCubeSandboxRequest{SandboxID: sb.ID, Annotations: map[string]string{constants.MasterAnnotationsUpdateAction: pb.UpdateActionIdleDestroy, idlePolicyKey: "p", idleNodeKey: "n"}})
		done <- rsp
	}()
	last.Store(now.Load())
	unlock()
	select {
	case rsp := <-done:
		require.Equal(t, ec.ErrorCode_PreConditionFailed, rsp.Ret.RetCode)
	case <-time.After(5 * time.Second):
		t.Fatal("guarded destroy deadlocked")
	}
	require.Zero(t, flow.destroyCalls)
	require.Nil(t, sb.UserMarkDeletedTime)
}

func TestIdlePauseRejectsBeforeSnapshotWork(t *testing.T) {
	sb := newCubeboxWithStatusForTest("pause-guard", cubeboxstore.Status{StartedAt: 1})
	s, _, flow := newDestroyLifecycleServiceForTest(sb)
	s.idle = &idleObserver{ctx: context.Background(), node: "n", now: func() uint64 { return uint64(time.Second) }, read: func(string) (uint32, uint64, error) { return 9, uint64(time.Second), nil }}
	require.True(t, s.idle.Arm(sb, "p", 5, 9))
	defer s.idle.Disarm(sb)
	rsp, err := s.Update(context.Background(), &pb.UpdateCubeSandboxRequest{SandboxID: sb.ID, Annotations: map[string]string{constants.MasterAnnotationsUpdateAction: pb.UpdateActionIdlePause, idlePolicyKey: "p", idleNodeKey: "n"}})
	require.NoError(t, err)
	require.Equal(t, ec.ErrorCode_PreConditionFailed, rsp.Ret.RetCode)
	require.Equal(t, "1", string(rsp.ExtInfo[pb.ExtIdleActionNotStarted]))
	require.Zero(t, flow.destroyCalls)
	require.Nil(t, sb.UserMarkDeletedTime)
}

func TestIdlePauseCancelledWhileWaitingForLock(t *testing.T) {
	rec, flush := setupSnapshotTracer(t)
	sb := newCubeboxWithStatusForTest("idle-pause-lock", cubeboxstore.Status{StartedAt: 1})
	s, _, flow := newDestroyLifecycleServiceForTest(sb)
	unlock := s.sandboxLifecycleLocks.Lock(sb.ID)
	defer unlock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rsp, err := s.Update(ctx, &pb.UpdateCubeSandboxRequest{SandboxID: sb.ID, Annotations: map[string]string{constants.MasterAnnotationsUpdateAction: pb.UpdateActionIdlePause, idlePolicyKey: "p", idleNodeKey: "n"}})
	require.NoError(t, err)
	require.Equal(t, ec.ErrorCode_PreConditionFailed, rsp.Ret.RetCode)
	require.Equal(t, "1", string(rsp.ExtInfo[pb.ExtIdleActionNotStarted]))
	require.Zero(t, flow.destroyCalls)
	flush()
	require.Len(t, rec.named(telemetry.SpanPauseLock), 1)
	spans := rec.named(telemetry.SpanPause)
	require.Len(t, spans, 1)
	code, ok := retCodeAttr(spans[0])
	require.True(t, ok)
	require.Equal(t, int(ec.ErrorCode_PreConditionFailed), code)
}
