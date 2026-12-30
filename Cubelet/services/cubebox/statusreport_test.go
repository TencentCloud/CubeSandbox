// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/statusclient"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
)

type fakeIdleMaster struct {
	mu       sync.Mutex
	policies []statusclient.IdlePolicy
	retryIDs []string
	polErr   error
	polIDs   []string
	reported []statusclient.IdleCandidate
	repRes   statusclient.IdleReportResult
	repErr   error
	repCh    chan statusclient.IdleCandidate
}

func (m *fakeIdleMaster) IdlePolicies(_ context.Context, _ string, ids []string) ([]statusclient.IdlePolicy, []string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.polIDs = append(m.polIDs, ids...)
	return m.policies, m.retryIDs, m.polErr
}

func (m *fakeIdleMaster) ReportIdle(_ context.Context, c statusclient.IdleCandidate) (statusclient.IdleReportResult, error) {
	m.mu.Lock()
	m.reported = append(m.reported, c)
	res, err := m.repRes, m.repErr
	ch := m.repCh
	m.mu.Unlock()
	if ch != nil {
		ch <- c
	}
	return res, err
}

func TestIdleLocalEvidenceAndArmIdempotency(t *testing.T) {
	second := uint64(time.Second)
	now, idx, last := second, uint32(8), uint64(0)
	r := &idleObserver{
		ctx:  context.Background(),
		node: "n",
		now:  func() uint64 { return now },
		read: func(string) (uint32, uint64, error) { return idx, last, nil },
	}
	sb := newCubeboxWithStatusForTest("s", cubeboxstore.Status{StartedAt: 1})
	t.Cleanup(func() { r.Disarm(sb) })
	if !r.Arm(sb, "p", 10, idx) {
		t.Fatal("initial Arm rejected")
	}
	// Equal (policyID, ifindex) must be idempotent and keep original baseMonoNS.
	now = 11 * second
	if !r.Arm(sb, "p", 10, idx) {
		t.Fatal("idempotent Arm rejected")
	}
	tm := r.timerFor(sb, false)
	tm.mu.Lock()
	if tm.baseMonoNS != second {
		tm.mu.Unlock()
		t.Fatalf("idempotent Arm moved baseMonoNS: got %d want %d", tm.baseMonoNS, second)
	}
	tm.mu.Unlock()
	// DeepCopy must never share the live IdleTimer pointer.
	if sb.DeepCopy().IdleTimer != nil {
		t.Fatal("DeepCopy leaked IdleTimer")
	}

	// Observed EXITED is observable; synthetic exit is ineligible.
	exit := newCubeboxWithStatusForTest("s", cubeboxstore.Status{FinishedAt: 2})
	if !idleObservableState(exit) {
		t.Fatal("observed exit rejected")
	}
	unknown := newCubeboxWithStatusForTest("s", cubeboxstore.Status{FinishedAt: 2, ExitUnobserved: true})
	if idleObservableState(unknown) {
		t.Fatal("synthetic exit accepted")
	}
}

func TestIdleTimerOnFireReportsAndHandles409And404(t *testing.T) {
	second := uint64(time.Second)
	now, last := 20*second, uint64(0)
	m := &fakeIdleMaster{repCh: make(chan statusclient.IdleCandidate, 4)}
	r := &idleObserver{
		ctx:    context.Background(),
		node:   "n",
		master: m,
		now:    func() uint64 { return now },
		read:   func(string) (uint32, uint64, error) { return 77, last, nil },
	}
	if r.minDelay() != time.Second {
		t.Fatalf("default minDelay = %v, want 1s", r.minDelay())
	}
	r.minInterval = 10 * time.Millisecond
	sb := newCubeboxWithStatusForTest("s", cubeboxstore.Status{StartedAt: 1})
	t.Cleanup(func() { r.Disarm(sb) })

	// 1. Timeout 0 fires after minDelay and reports candidate synchronously.
	m.repRes = statusclient.IdleReportResult{StatusCode: http.StatusOK}
	if !r.Arm(sb, "p1", 0, 77) {
		t.Fatal("Arm(0) failed")
	}
	select {
	case c := <-m.repCh:
		if c.SandboxID != "s" || c.NodeID != "n" || c.PolicyID != "p1" {
			t.Fatalf("unexpected candidate %+v", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for timer report")
	}

	// 2. 409 Conflict with updated policy re-arms timer in place (e.g. -1 stops timer).
	never := int64(-1)
	m.repRes = statusclient.IdleReportResult{
		StatusCode: http.StatusConflict,
		Policy:     &statusclient.IdlePolicy{SandboxID: "s", PolicyID: "p2", TimeoutSeconds: &never},
	}
	m.repErr = errors.New("http 409")
	r.Disarm(sb)
	r.Arm(sb, "p1", 0, 77)
	select {
	case <-m.repCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for 409 report")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		tm := r.timerFor(sb, false)
		tm.mu.Lock()
		gotPol, gotSecs := tm.policyID, tm.timeoutSeconds
		tm.mu.Unlock()
		if gotPol == "p2" && gotSecs == -1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	tm := r.timerFor(sb, false)
	tm.mu.Lock()
	if tm.policyID != "p2" || tm.timeoutSeconds != -1 || tm.timer != nil {
		tm.mu.Unlock()
		t.Fatalf("409 response did not re-arm timer: %+v", tm)
	}
	tm.mu.Unlock()

	// 3. 404 Not Found must NOT disarm the timer (Master may still be publishing
	// route/policy on Create(timeout=0)); it reschedules instead.
	m.repRes = statusclient.IdleReportResult{StatusCode: http.StatusNotFound}
	m.repErr = errors.New("http 404")
	r.Arm(sb, "p3", 0, 77)
	select {
	case <-m.repCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for 404 report")
	}
	time.Sleep(30 * time.Millisecond)
	tm.mu.Lock()
	if tm.disarmed || tm.timer == nil || tm.policyID != "p3" {
		tm.mu.Unlock()
		t.Fatalf("404 unexpectedly disarmed timer: %+v", tm)
	}
	tm.mu.Unlock()
}

func TestIdleArmIfUnarmedDoesNotClobberSyncOrDisarmed(t *testing.T) {
	now := uint64(time.Second)
	r := &idleObserver{
		ctx:         context.Background(),
		node:        "n",
		minInterval: 10 * time.Millisecond,
		now:         func() uint64 { return now },
		read:        func(string) (uint32, uint64, error) { return 9, 0, nil },
	}
	sb := newCubeboxWithStatusForTest("s", cubeboxstore.Status{StartedAt: 1})
	t.Cleanup(func() { r.Disarm(sb) })

	// Simulate idle_sync arming P2 (30s) before a stale bootstrap response P1 (-1) arrives.
	if !r.Arm(sb, "p2", 30, 9) {
		t.Fatal("Arm(p2) failed")
	}
	policy := func(timeout int64) statusclient.IdlePolicy {
		return statusclient.IdlePolicy{PolicyID: "p1", TimeoutSeconds: &timeout}
	}
	if r.ArmIfUnarmed(sb, policy(-1), 9, 0) {
		t.Fatal("ArmIfUnarmed overwrote an already-armed timer")
	}
	tm := r.timerFor(sb, false)
	tm.mu.Lock()
	if tm.policyID != "p2" || tm.timeoutSeconds != 30 || tm.timer == nil {
		tm.mu.Unlock()
		t.Fatalf("timer was clobbered: %+v", tm)
	}
	tm.mu.Unlock()

	// After Disarm, ArmIfUnarmed must also stay disarmed.
	r.Disarm(sb)
	if r.ArmIfUnarmed(sb, policy(10), 9, 0) {
		t.Fatal("ArmIfUnarmed re-armed a disarmed sandbox")
	}

	// On a fresh unarmed sandbox, ArmIfUnarmed succeeds.
	fresh := newCubeboxWithStatusForTest("fresh", cubeboxstore.Status{StartedAt: 1})
	t.Cleanup(func() { r.Disarm(fresh) })
	if !r.ArmIfUnarmed(fresh, policy(30), 9, 0) {
		t.Fatal("ArmIfUnarmed failed on fresh sandbox")
	}
}

func TestIdlePolicyWindow(t *testing.T) {
	recent, age := int64(2_000), int64(55_000)
	olderThanUptime := int64(101_000)
	for _, tc := range []struct {
		name       string
		source     string
		ageMs      *int64
		lastActive time.Duration
		want       time.Duration
	}{
		{"refresh after activity", "bootstrap", &recent, 10 * time.Second, 58 * time.Second},
		{"activity after refresh", "bootstrap", &age, 90 * time.Second, 50 * time.Second},
		{"policy older than host", "bootstrap", &olderThanUptime, 90 * time.Second, 50 * time.Second},
		{"single policy", "sync", &age, 10 * time.Second, 5 * time.Second},
		{"single policy from older Master", "sync", nil, 10 * time.Second, 60 * time.Second},
		{"stale candidate", "409", &age, 10 * time.Second, 5 * time.Second},
		{"stale candidate on older Master", "409", nil, 10 * time.Second, 60 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				timeout := int64(60)
				sb := newCubeboxWithStatusForTest("s", cubeboxstore.Status{StartedAt: 1})
				p := statusclient.IdlePolicy{SandboxID: sb.ID, PolicyID: "fresh", TimeoutSeconds: &timeout, PolicyAgeMs: tc.ageMs}
				m := &fakeIdleMaster{
					policies: []statusclient.IdlePolicy{p},
					repCh:    make(chan statusclient.IdleCandidate, 1),
				}
				r := &idleObserver{
					ctx:    t.Context(),
					node:   "n",
					master: m,
					store:  &memBoxes{cb: sb},
					now:    func() uint64 { return uint64(100*time.Second + time.Since(start)) },
					read:   func(string) (uint32, uint64, error) { return 77, uint64(tc.lastActive), nil },
				}
				defer r.Disarm(sb)
				switch tc.source {
				case "bootstrap":
					r.bootstrap(t.Context())
				case "sync":
					r.syncSinglePolicy(sb)
				case "409":
					m.repRes = statusclient.IdleReportResult{StatusCode: http.StatusConflict, Policy: &p}
					m.repErr = errors.New("http 409")
					r.Arm(sb, "stale", 0, 77)
					select {
					case c := <-m.repCh:
						if c.PolicyID != "stale" {
							t.Fatalf("unexpected initial candidate %+v", c)
						}
					case <-time.After(2 * time.Second):
						t.Fatal("no stale candidate")
					}
				}

				armed := time.Now()
				select {
				case c := <-m.repCh:
					if elapsed := time.Since(armed); elapsed != tc.want || c.PolicyID != "fresh" {
						t.Fatalf("got %+v after %v, want fresh policy after %v", c, elapsed, tc.want)
					}
				case <-time.After(61 * time.Second):
					t.Fatal("timer did not report")
				}
			})
		})
	}
}

func TestIdleBootstrapPreservesPreRestartIdleAge(t *testing.T) {
	second := uint64(time.Second)
	now := 100 * second
	lastNS := 80 * second // already idle for 20s before restart
	m := &fakeIdleMaster{repCh: make(chan statusclient.IdleCandidate, 2)}
	r := &idleObserver{
		ctx:         context.Background(),
		node:        "n",
		master:      m,
		minInterval: 10 * time.Millisecond,
		now:         func() uint64 { return now },
		read:        func(string) (uint32, uint64, error) { return 77, lastNS, nil },
	}
	sb := newCubeboxWithStatusForTest("sb-recovered", cubeboxstore.Status{StartedAt: 1})
	t.Cleanup(func() { r.Disarm(sb) })
	m.repRes = statusclient.IdleReportResult{StatusCode: http.StatusOK}

	// Timeout is 15s and pre-restart lastNS is 20s old: must fire immediately (minDelay),
	// NOT reset to a fresh 15s window.
	timeout := int64(15)
	if !r.ArmIfUnarmed(sb, statusclient.IdlePolicy{PolicyID: "p1", TimeoutSeconds: &timeout}, 77, lastNS) {
		t.Fatal("ArmIfUnarmed failed")
	}
	tm := r.timerFor(sb, false)
	tm.mu.Lock()
	base := tm.baseMonoNS
	tm.mu.Unlock()
	if base != 0 {
		t.Fatalf("ArmIfUnarmed set baseMonoNS=%d, want 0 so pre-restart lastNS is preserved", base)
	}
	select {
	case c := <-m.repCh:
		if c.SandboxID != "sb-recovered" || c.PolicyID != "p1" {
			t.Fatalf("unexpected candidate %+v", c)
		}
	case <-time.After(time.Second):
		t.Fatal("recovered overdue sandbox did not fire promptly")
	}
}

func TestIdleSyncUpdateArmsTimer(t *testing.T) {
	sb := newCubeboxWithStatusForTest("s", cubeboxstore.Status{StartedAt: 1})
	s, _, _ := newDestroyLifecycleServiceForTest(sb)
	s.idle = &idleObserver{
		ctx:  context.Background(),
		node: "n",
		now:  func() uint64 { return uint64(time.Second) },
		read: func(string) (uint32, uint64, error) { return 9, 0, nil },
	}
	t.Cleanup(func() { s.idle.Disarm(sb) })

	rsp, err := s.Update(context.Background(), &cubebox.UpdateCubeSandboxRequest{
		SandboxID: "s", RequestID: "req-sync",
		Annotations: map[string]string{
			"cube.master.update_action": "idle_sync",
			idleNodeKey:                 "n",
			idlePolicyKey:               "p-sync",
			idleTimeoutSecondsKey:       "120",
		},
	})
	if err != nil || rsp.GetRet().GetRetCode() != errorcode.ErrorCode_Success {
		t.Fatalf("idle_sync failed: %+v err=%v", rsp, err)
	}
	tm := s.idle.timerFor(sb, false)
	if tm == nil {
		t.Fatal("idle_sync did not attach timer")
	}
	tm.mu.Lock()
	if tm.policyID != "p-sync" || tm.timeoutSeconds != 120 || tm.ifindex != 9 || tm.disarmed {
		tm.mu.Unlock()
		t.Fatalf("unexpected timer state: %+v", tm)
	}
	tm.mu.Unlock()
}

func TestIdleControlEnabledByDefaultWithNodeID(t *testing.T) {
	s := &service{}
	s.startIdleControl(context.Background(), "")
	if s.idle != nil {
		t.Fatal("idle control initialized without a node identity")
	}
	s.startIdleControl(context.Background(), "n")
	if s.idle == nil || s.idle.node != "n" || s.idle.master == nil || s.idle.read == nil {
		t.Fatal("idle control was not enabled by default")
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

type blockingIdleMaster struct {
	fakeIdleMaster
	started chan struct{}
	release chan struct{}
}

func (m *blockingIdleMaster) ReportIdle(ctx context.Context, c statusclient.IdleCandidate) (statusclient.IdleReportResult, error) {
	if m.started != nil {
		close(m.started)
	}
	if m.release != nil {
		<-m.release
	}
	return m.fakeIdleMaster.ReportIdle(ctx, c)
}

func TestIdleLate409DoesNotOverwriteNewerSync(t *testing.T) {
	never := int64(-1)
	master := &blockingIdleMaster{
		fakeIdleMaster: fakeIdleMaster{
			repRes: statusclient.IdleReportResult{
				StatusCode: http.StatusConflict,
				Policy:     &statusclient.IdlePolicy{SandboxID: "s", PolicyID: "p-stale-never", TimeoutSeconds: &never},
			},
			repErr: errors.New("http 409"),
		},
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	now := uint64(10 * time.Second)
	r := &idleObserver{
		ctx:         context.Background(),
		node:        "n",
		master:      master,
		minInterval: 5 * time.Millisecond,
		now:         func() uint64 { return now },
		read:        func(string) (uint32, uint64, error) { return 9, 0, nil },
	}
	sb := newCubeboxWithStatusForTest("s", cubeboxstore.Status{StartedAt: 1})
	t.Cleanup(func() { r.Disarm(sb) })

	if !r.Arm(sb, "p-old", 0, 9) {
		t.Fatal("Arm(p-old) failed")
	}
	tm := r.timerFor(sb, false)
	tm.mu.Lock()
	oldGen := tm.gen
	if tm.timer != nil {
		tm.timer.Stop()
		tm.timer = nil
	}
	tm.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		r.onFire(sb, tm, oldGen)
	}()
	<-master.started

	if err := r.ArmFromSync(sb, "p-new", 30); err != nil {
		t.Fatalf("ArmFromSync failed: %v", err)
	}
	close(master.release)
	<-done

	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.policyID != "p-new" || tm.timeoutSeconds != 30 || tm.disarmed || tm.timer == nil {
		t.Fatalf("late 409 clobbered newer timer: %+v", tm)
	}
}

func TestIdleTransferToRestartedPreservesPolicyAndDisarmsOld(t *testing.T) {
	second := uint64(time.Second)
	now := 50 * second
	lastNS := 20 * second
	r := &idleObserver{
		ctx:         context.Background(),
		node:        "n",
		minInterval: 5 * time.Millisecond,
		now:         func() uint64 { return now },
		read:        func(string) (uint32, uint64, error) { return 11, lastNS, nil },
	}
	oldSB := newCubeboxWithStatusForTest("sb-restart", cubeboxstore.Status{StartedAt: 1})
	newSB := newCubeboxWithStatusForTest("sb-restart", cubeboxstore.Status{StartedAt: 2})
	t.Cleanup(func() {
		r.Disarm(oldSB)
		r.Disarm(newSB)
	})

	if !r.Arm(oldSB, "pol-live", 45, 7) {
		t.Fatal("Arm(oldSB) failed")
	}
	// Simulate 30s elapsed before restart (old base was 10s, now is 50s).
	oldTm := r.timerFor(oldSB, false)
	oldTm.mu.Lock()
	oldTm.baseMonoNS = 10 * second
	oldTm.mu.Unlock()

	r.TransferToRestarted(oldSB, newSB)

	oldTm.mu.Lock()
	if !oldTm.disarmed || oldTm.timer != nil {
		oldTm.mu.Unlock()
		t.Fatalf("old timer was not disarmed: %+v", oldTm)
	}
	oldTm.mu.Unlock()

	newTm := r.timerFor(newSB, false)
	if newTm == nil {
		t.Fatal("new CubeBox has no idle timer after restart")
	}
	newTm.mu.Lock()
	if newTm.disarmed || newTm.policyID != "pol-live" || newTm.timeoutSeconds != 45 || newTm.ifindex != 11 || newTm.baseMonoNS != 0 || newTm.timer == nil {
		newTm.mu.Unlock()
		t.Fatalf("unexpected restarted timer: %+v", newTm)
	}
	newTm.mu.Unlock()
}

func TestIdleDisarmBeforeBootstrapBlocksLateArm(t *testing.T) {
	now := uint64(100 * time.Second)
	r := &idleObserver{
		ctx:         context.Background(),
		node:        "n",
		minInterval: 5 * time.Millisecond,
		now:         func() uint64 { return now },
		read:        func(string) (uint32, uint64, error) { return 9, 90 * uint64(time.Second), nil },
	}
	sb := newCubeboxWithStatusForTest("sb-disarm-early", cubeboxstore.Status{StartedAt: 1})
	// Disarm before any timer is installed (e.g. Destroy races in-flight bootstrap).
	r.Disarm(sb)
	timeout := int64(30)
	p := statusclient.IdlePolicy{PolicyID: "p1", TimeoutSeconds: &timeout}
	if r.ArmIfUnarmed(sb, p, 9, 90*uint64(time.Second)) {
		t.Fatal("ArmIfUnarmed must not arm a sandbox disarmed before bootstrap returned")
	}
	if r.ArmIfUnarmed(sb, p, 9, 0) {
		t.Fatal("ArmIfUnarmed must not arm a sandbox disarmed before sync returned")
	}
}

func TestIdleOnFireTreatsFutureLastNSAsActive(t *testing.T) {
	second := uint64(time.Second)
	now := 50 * second
	lastNS := 50*second + 500 // packet arrived between r.read and r.now
	m := &fakeIdleMaster{repCh: make(chan statusclient.IdleCandidate, 1)}
	r := &idleObserver{
		ctx:         context.Background(),
		node:        "n",
		master:      m,
		minInterval: 5 * time.Millisecond,
		now:         func() uint64 { return now },
		read:        func(string) (uint32, uint64, error) { return 7, lastNS, nil },
	}
	sb := newCubeboxWithStatusForTest("sb-future", cubeboxstore.Status{StartedAt: 1})
	t.Cleanup(func() { r.Disarm(sb) })
	if !r.Arm(sb, "p1", 10, 7) {
		t.Fatal("Arm failed")
	}
	tm := r.timerFor(sb, false)
	tm.mu.Lock()
	tm.failCount = 2
	gen := tm.gen
	if tm.timer != nil {
		tm.timer.Stop()
		tm.timer = nil
	}
	tm.mu.Unlock()

	r.onFire(sb, tm, gen)

	tm.mu.Lock()
	gotFails := tm.failCount
	hasTimer := tm.timer != nil
	tm.mu.Unlock()
	if gotFails != 0 || !hasTimer {
		t.Fatalf("future lastNS should reset failCount and reschedule active window: fails=%d hasTimer=%t", gotFails, hasTimer)
	}
	select {
	case c := <-m.repCh:
		t.Fatalf("future lastNS must not report idle candidate: %+v", c)
	default:
	}
}

func TestStatusItemIncludesRouteOnlyWhenRunningLive(t *testing.T) {
	now := time.Now()
	makeBox := func(state string, paused bool, deleted bool) *cubeboxstore.CubeBox {
		st := cubeboxstore.Status{StartedAt: 1}
		if paused {
			st.PausedAt = 2
		}
		cb := newCubeboxWithStatusForTest("sb-route", st)
		cb.RestartState = state
		cb.StatusSeq = 4
		cb.IP = "172.16.0.2"
		cb.PortMappings = []*cubebox.PortMapping{
			{ContainerPort: 49983, HostPort: 20002},
			{ContainerPort: 49999, HostPort: 20003},
			{ContainerPort: 0, HostPort: 20004},
			nil,
		}
		if deleted {
			cb.UserMarkDeletedTime = &now
		}
		return cb
	}

	item, ok := statusItem(makeBox(restartpolicy.StateRunning, false, false), "node-1")
	if !ok {
		t.Fatal("expected running item to be reported")
	}
	if item.SandboxIP != "172.16.0.2" {
		t.Fatalf("SandboxIP = %q, want 172.16.0.2", item.SandboxIP)
	}
	if len(item.ContainerToHostPorts) != 2 ||
		item.ContainerToHostPorts["49983"] != "20002" ||
		item.ContainerToHostPorts["49999"] != "20003" {
		t.Fatalf("ContainerToHostPorts = %+v, want {49983:20002, 49999:20003}", item.ContainerToHostPorts)
	}

	for _, tc := range []struct {
		name string
		cb   *cubeboxstore.CubeBox
	}{
		{"backoff", makeBox(restartpolicy.StateBackOff, false, false)},
		{"restarting", makeBox(restartpolicy.StateRestarting, false, false)},
		{"paused", makeBox(restartpolicy.StateRunning, true, false)},
		{"deleting", makeBox(restartpolicy.StateRunning, false, true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := statusItem(tc.cb, "node-1")
			if !ok {
				t.Fatalf("%s: expected item to be reported", tc.name)
			}
			if got.SandboxIP != "" || len(got.ContainerToHostPorts) != 0 {
				t.Fatalf("%s: must not carry route fields, got ip=%q ports=%+v", tc.name, got.SandboxIP, got.ContainerToHostPorts)
			}
		})
	}
}
