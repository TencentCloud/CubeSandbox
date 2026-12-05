// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/statusclient"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
)

type idleErrMaster struct {
	idleMaster
	err error
}

func (m idleErrMaster) IdlePolicies(context.Context, string, string, []string) ([]statusclient.IdlePolicy, error) {
	return nil, m.err
}

func TestIdleNodeCredentialSources(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node-token")
	if err := os.WriteFile(path, []byte("per-node-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if idleNodeToken("", path) != "per-node-token" || idleNodeToken("env-token", "") != "env-token" {
		t.Fatal("valid source rejected")
	}
	for _, pair := range [][2]string{{"also-env", path}, {"", path + ".missing"}, {"", "relative"}, {"invalid\nvalue", ""}, {"", ""}} {
		if idleNodeToken(pair[0], pair[1]) != "" {
			t.Fatal("ambiguous or invalid credentials accepted")
		}
	}
}

func TestIdleLocalEvidence(t *testing.T) {
	second := uint64(time.Second)
	now, idx, last := 11*second, uint32(8), uint64(0)
	var readErr error
	r := &idleObserver{
		node:             "n",
		observationReady: true,
		policies:         make(map[string]idleLocalPolicy),
		owners:           make(map[uint32]string),
		retryAfter:       make(map[string]time.Time),
		now:              func() uint64 { return now },
		read:             func(string) (uint32, uint64, error) { return idx, last, readErr },
	}
	secs := int64(10)
	p := statusclient.IdlePolicy{SandboxID: "s", PolicyID: "p", TimeoutSeconds: &secs, OnTimeout: "kill"}
	if !r.apply("s", p, idx, second) || !r.apply("s", p, idx, now) {
		t.Fatal("policy rejected")
	}
	sb := newCubeboxWithStatusForTest("s", cubeboxstore.Status{StartedAt: 1})
	a := map[string]string{idleNodeKey: "n", idlePolicyKey: "p", idleIfindexKey: "8"}
	if !r.matchesRunning(sb, a, "kill") {
		t.Fatal("repeated pull extended the timeout")
	}
	exit := newCubeboxWithStatusForTest("s", cubeboxstore.Status{FinishedAt: 2})
	if !r.matchesRunning(exit, a, "kill") || idleEligible(exit, "pause") {
		t.Fatal("observed exit must allow only finite kill")
	}
	unknown := newCubeboxWithStatusForTest("s", cubeboxstore.Status{FinishedAt: 2, ExitUnobserved: true})
	if idleEligible(unknown, "kill") {
		t.Fatal("synthetic exit accepted")
	}
	// Fresh inbound activity must fail local verification.
	last = now
	if err := r.verifyRunningIdle(sb, a, "kill"); err == nil {
		t.Fatal("ignored fresh inbound activity")
	}
	if e := r.pausedEvidence(sb, now, r.policies["s"]); string(e[idleRemainingKey]) != "10000" || string(e[idleAgeKey]) != "0" {
		t.Fatalf("frozen remaining: %v", e)
	}
	// Even without a cached policy (fast pause before first scan), pausedEvidence
	// still supplies on-demand idle_age_ms from live BPF tap_activity.
	last = 9 * second
	if e := r.pausedEvidence(sb, now, idleLocalPolicy{}); string(e[idleAgeKey]) != "2000" {
		t.Fatalf("on-demand frozen idle age: %v", e)
	}
	// On-demand remainingInfo works even when PolicyID is newer than the cache.
	if e, err := r.remainingInfo(sb, "p-newer"); err != nil || string(e[idlePolicyKey]) != "p-newer" || string(e[idleAgeKey]) != "2000" {
		t.Fatalf("on-demand remainingInfo failed: %v err=%v", e, err)
	}
	last = 0
	idx++
	if r.matchesRunning(sb, a, "kill") {
		t.Fatal("reused sandbox binding accepted")
	}
	idx--
	last = now + 1
	if _, _, ok := r.remaining("s", 0); ok {
		t.Fatal("future timestamp accepted")
	}
	last = 0
	now = 0
	if _, _, ok := r.remaining("s", 0); ok {
		t.Fatal("missing monotonic clock accepted")
	}
	now = 11 * second
	readErr = errors.New("map unavailable")
	if _, _, ok := r.remaining("s", 0); ok {
		t.Fatal("missing map treated as idle")
	}
	readErr = nil
	p.PolicyID = "q"
	r.apply("s", p, idx, now)
	if r.matchesRunning(sb, a, "kill") {
		t.Fatal("superseded policy accepted")
	}
}

func TestIdleScanBatchPreservesBaselineOnTransientMasterError(t *testing.T) {
	second := uint64(time.Second)
	now := 50 * second
	r := &idleObserver{
		node:             "n",
		observationReady: true,
		master:           idleErrMaster{err: errors.New("master restarting")},
		policies:         map[string]idleLocalPolicy{"s": {id: "p", action: "kill", seconds: 60, ifindex: 8, base: 10 * second}},
		owners:           map[uint32]string{8: "s"},
		retryAfter:       map[string]time.Time{},
		inFlight:         map[string]bool{},
		queue:            make(chan statusclient.IdleCandidate, 2),
		now:              func() uint64 { return now },
		read:             func(string) (uint32, uint64, error) { return 8, 10 * second, nil },
	}
	sb := newCubeboxWithStatusForTest("s", cubeboxstore.Status{StartedAt: 1})
	r.scanBatch(context.Background(), []*cubeboxstore.CubeBox{sb})
	got, exists := r.policies["s"]
	if !exists || got.base != 10*second || got.id != "p" {
		t.Fatalf("transient policy refresh failure reset idle baseline: exists=%t policy=%+v", exists, got)
	}
}

type idleBatchMaster struct {
	idleMaster
	ids []string
}

func (m *idleBatchMaster) IdlePolicies(_ context.Context, _, _ string, ids []string) ([]statusclient.IdlePolicy, error) {
	m.ids = append(m.ids, ids...)
	zero := int64(0)
	return []statusclient.IdlePolicy{{SandboxID: "running", PolicyID: "p", TimeoutSeconds: &zero, OnTimeout: "pause"}}, nil
}

func TestIdleSweepReportsOnceAndSkipsPaused(t *testing.T) {
	m := &idleBatchMaster{}
	r := &idleObserver{node: "n", observationReady: true, master: m, policies: map[string]idleLocalPolicy{}, owners: map[uint32]string{}, retryAfter: map[string]time.Time{}, inFlight: map[string]bool{}, queue: make(chan statusclient.IdleCandidate, 5), now: func() uint64 { return 1 }, read: func(id string) (uint32, uint64, error) {
		if id != "running" {
			t.Fatalf("read activity for ineligible sandbox %s", id)
		}
		return 77, 0, nil
	}}
	rows := []*cubeboxstore.CubeBox{newCubeboxWithStatusForTest("running", cubeboxstore.Status{StartedAt: 1}), newCubeboxWithStatusForTest("paused", cubeboxstore.Status{PausedAt: 1})}
	r.scanBatch(context.Background(), rows)
	r.scanBatch(context.Background(), rows)
	if len(m.ids) != 1 || m.ids[0] != "running" || len(r.queue) != 1 {
		t.Fatalf("lookup %v; queued %d", m.ids, len(r.queue))
	}
	c := <-r.queue
	if c.SandboxID != "running" || c.Ifindex != "77" || c.NodeID != "n" || c.PolicyID != "p" {
		t.Fatalf("unexpected candidate %+v", c)
	}
}

func TestIdlePauseNotStartedOnlyForKnownRunning(t *testing.T) {
	req := &cubebox.UpdateCubeSandboxRequest{SandboxID: "s", RequestID: "req", Annotations: map[string]string{"cube.master.update_action": "idle_pause", "cube.master.pause.snapshot.id": "snap-pending", idleNodeKey: "n", idlePolicyKey: "p", idleIfindexKey: "7"}}
	for _, tc := range []struct {
		name  string
		st    cubeboxstore.Status
		stamp string
		want  bool
	}{
		{"known running", cubeboxstore.Status{StartedAt: 1}, "", true},
		{"already stopped", cubeboxstore.Status{PausedAt: 1}, "", false},
		{"unknown", cubeboxstore.Status{Unknown: true}, "", false},
		{"same snapshot may have started", cubeboxstore.Status{StartedAt: 1}, "snap-pending", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := newCubeboxWithStatusForTest("s", tc.st)
			stampPauseSnapshotID(sb, tc.stamp)
			s, _, _ := newDestroyLifecycleServiceForTest(sb)
			rsp, err := s.Update(context.Background(), req)
			if err != nil || rsp.GetRet().GetRetCode() != errorcode.ErrorCode_PreConditionFailed {
				t.Fatalf("unexpected response %+v: %v", rsp, err)
			}
			ext := rsp.GetExtInfo()
			if marked := string(ext[idlePrefix+"not_started"]) == "true"; marked != tc.want {
				t.Fatalf("not_started=%t want %t", marked, tc.want)
			}
			if tc.want && (rsp.RequestID != "req" || string(ext[idlePolicyKey]) != "p" || string(ext[idleIfindexKey]) != "7") {
				t.Fatal("incomplete evidence")
			}
		})
	}
}

func TestIdleDeleteRunningDedicatedUpdate(t *testing.T) {
	sb := newCubeboxWithStatusForTest("s", cubeboxstore.Status{StartedAt: 1})
	s, _, flow := newDestroyLifecycleServiceForTest(sb)
	s.idle = &idleObserver{node: "n", observationReady: true, now: func() uint64 { return 5 }, read: func(string) (uint32, uint64, error) { return 8, 1, nil }, policies: map[string]idleLocalPolicy{"s": {id: "p", action: "kill", ifindex: 8, base: 1}}}
	a := map[string]string{"cube.master.update_action": "idle_delete_running", idleNodeKey: "wrong", idlePolicyKey: "p", idleIfindexKey: "8"}
	req := &cubebox.UpdateCubeSandboxRequest{SandboxID: "s", RequestID: "request", Annotations: a}
	rsp, err := s.Update(context.Background(), req)
	if err != nil || rsp.GetRet().GetRetCode() == errorcode.ErrorCode_Success || flow.destroyCalls != 0 {
		t.Fatal("mismatched node accepted")
	}
	a[idleNodeKey] = "n"
	rsp, err = s.Update(context.Background(), req)
	if err != nil || rsp.GetRet().GetRetCode() != errorcode.ErrorCode_Success || flow.destroyCalls != 1 || string(rsp.GetExtInfo()[idleIfindexKey]) != "8" || string(rsp.GetExtInfo()[idlePolicyKey]) != "p" {
		t.Fatalf("missing execution receipt: %+v %v", rsp, err)
	}
}

func TestIdleDestroyRejectsStaleTombstoneBeforeMark(t *testing.T) {
	sb := newCubeboxWithStatusForTest("sb", cubeboxstore.Status{StartedAt: 1})
	s, mgr, flow := newDestroyLifecycleServiceForTest(sb)
	s.idle = &idleObserver{node: "n"}
	rsp, err := s.Destroy(context.Background(), &cubebox.DestroyCubeSandboxRequest{SandboxID: "sb", RequestID: "request", Annotations: map[string]string{
		"cube.pause.delete_tombstone": "true", idleNodeKey: "n", idlePolicyKey: "p", idleSnapshotKey: "previous"}})
	if err != nil || rsp.GetRet().GetRetCode() != errorcode.ErrorCode_PreConditionFailed || sb.UserMarkDeletedTime != nil || len(mgr.syncIDs) != 0 || flow.destroyCalls != 0 {
		t.Fatalf("stale delete affected running sandbox: %+v err=%v", rsp, err)
	}
}

func TestIdleControlWithoutObservation(t *testing.T) {
	t.Setenv("CUBE_IDLE_OBSERVATION_READY", "false")
	t.Setenv("CUBE_IDLE_NODE_TOKEN_FILE", "")
	s := &service{}
	t.Setenv("CUBE_IDLE_NODE_TOKEN", "")
	s.startIdleControl(context.Background(), "n")
	if s.idle != nil {
		t.Fatal("idle control initialized without a credential")
	}
	t.Setenv("CUBE_IDLE_NODE_TOKEN", "test-token")
	s.startIdleControl(context.Background(), "n")
	r := s.idle
	if r == nil || r.token != "test-token" || r.master == nil || r.observationReady {
		t.Fatal("credentialed idle control was not initialized as observation-disabled")
	}
	a := map[string]string{idleNodeKey: r.node, idlePolicyKey: "p", idleIfindexKey: "8"}
	running := newCubeboxWithStatusForTest("s", cubeboxstore.Status{StartedAt: 1})
	// When observation is disabled, remainingInfo reports ONLY
	// observation_ready=false (no BPF idle_age_ms) and pausedEvidence returns
	// nil so unverified traffic data cannot arm paused expiry.
	r.read = func(string) (uint32, uint64, error) { return 8, 1, nil }
	ev, err := r.remainingInfo(running, "p")
	if err != nil || string(ev[idleObservationReadyKey]) != "false" || len(ev[idleAgeKey]) != 0 {
		t.Fatalf("disabled observation must return only observation_ready=false, got ev=%v err=%v", ev, err)
	}
	if pev := r.pausedEvidence(running, uint64(time.Second), idleLocalPolicy{}); pev != nil {
		t.Fatalf("disabled observation must not emit pause evidence, got %v", pev)
	}
	for _, action := range []string{"kill", "pause"} {
		if err := r.verifyRunningIdle(running, a, action); err == nil {
			t.Fatalf("disabled observation allowed running %s", action)
		}
	}
}

func TestStatusSeqZeroIsSentOnce(t *testing.T) {
	cb := &cubeboxstore.CubeBox{ContainersMap: &cubeboxstore.ContainersMap{}}
	cb.ID = "sb"
	cb.RestartState = restartpolicy.StateRunning
	r := &statusReporter{
		pending: map[string]statusclient.Item{},
		acked:   map[string]ackMark{},
	}
	item, ok := statusItem(cb, "host")
	if !ok || item.StatusSeq != 0 {
		t.Fatalf("item %+v ok=%v", item, ok)
	}
	r.enqueue(item)
	if _, exists := r.pending["sb"]; !exists {
		t.Fatal("first seq 0 report was skipped")
	}
	delete(r.pending, "sb")
	r.ack([]statusclient.Item{item})
	r.enqueue(item)
	if _, exists := r.pending["sb"]; exists {
		t.Fatal("seq 0 was sent again")
	}
	item.StatusSeq = 2
	r.enqueue(item)
	if got := r.pending["sb"].StatusSeq; got != 2 {
		t.Fatalf("newer seq %d", got)
	}
	older := item
	older.StatusSeq = 1
	r.enqueue(older)
	if got := r.pending["sb"].StatusSeq; got != 2 {
		t.Fatalf("older seq replaced %d", got)
	}
}

func TestLivenessFailureOmitsExitCode(t *testing.T) {
	cb := &cubeboxstore.CubeBox{ContainersMap: &cubeboxstore.ContainersMap{}}
	cb.ID = "sb"
	cb.RestartState = restartpolicy.StateBackOff
	cb.LastExitReason = string(restartpolicy.ReasonLivenessFailed)
	item, ok := statusItem(cb, "host")
	if !ok || item.LastExitCode != nil {
		t.Fatalf("exit code %+v ok=%v", item.LastExitCode, ok)
	}
}
