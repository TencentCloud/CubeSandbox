// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"math"
	"math/rand"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/network"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"golang.org/x/sys/unix"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/statusclient"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
)

const (
	idlePrefix             = "cube.master.idle."
	idlePolicyKey          = idlePrefix + "policy_id"
	idleTimeoutSecondsKey  = idlePrefix + "timeout_seconds"
	idleNodeKey            = idlePrefix + "node_id"
	idleBootstrapBatchSize = 256
)

// idleTimer holds per-CubeBox idle detection state and its event-driven timer.
// Its mu is a leaf lock: never acquire CubeBox/lifecycle locks or perform I/O
// while holding mu.
type idleTimer struct {
	mu             sync.Mutex
	sandboxID      string
	policyID       string
	timeoutSeconds int64 // -1: never timeout; 0: immediate; >0: finite window
	ifindex        uint32
	baseMonoNS     uint64
	gen            uint64
	failCount      int
	timer          *time.Timer
	disarmed       bool
}

type idleMaster interface {
	IdlePolicies(context.Context, string, []string) ([]statusclient.IdlePolicy, []string, error)
	ReportIdle(context.Context, statusclient.IdleCandidate) (statusclient.IdleReportResult, error)
}

type idleObserver struct {
	ctx         context.Context
	node        string
	master      idleMaster
	store       cubes.CubeboxAPI
	read        func(string) (uint32, uint64, error)
	now         func() uint64
	jitter      func(time.Duration) time.Duration
	minInterval time.Duration // defaults to 1s when <= 0
	timerMu     sync.Mutex    // guards initial lazy creation of cb.IdleTimer
}

func idleClockNS() uint64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil || ts.Nano() <= 0 {
		return 0
	}
	return uint64(ts.Nano())
}

func defaultIdleJitter(window time.Duration) time.Duration {
	if window <= 0 {
		return 0
	}
	capJitter := min(2*time.Second, window/10)
	if capJitter <= 0 {
		return 0
	}
	return time.Duration(rand.Int63n(int64(capJitter)))
}

func (s *service) startIdleObserver(ctx context.Context) {
	node, _ := utils.GetInstanceID()
	s.startIdleControl(ctx, node)
}

func (s *service) startIdleControl(ctx context.Context, node string) {
	if node == "" {
		log.G(ctx).Warn("idle control disabled: missing node identity")
		return
	}
	r := &idleObserver{
		ctx:    ctx,
		node:   node,
		master: statusclient.NewFromConfig(),
		read:   network.ReadSandboxActivity,
		now:    idleClockNS,
		jitter: defaultIdleJitter,
	}
	if s.cubeboxMgr != nil {
		r.store = s.cubeboxMgr.cubeboxManger
	}
	s.idle = r
	if r.store != nil {
		go r.bootstrap(ctx)
	}
}

func idleContainerState(sb *cubeboxstore.CubeBox) (cubebox.ContainerState, bool) {
	if sb == nil {
		return cubebox.ContainerState_CONTAINER_UNKNOWN, false
	}
	sb.Lock()
	defer sb.Unlock()
	if sb.UserMarkDeletedTime != nil || sb.ID == "" || sb.ContainersMap == nil {
		return cubebox.ContainerState_CONTAINER_UNKNOWN, false
	}
	name := sb.FirstContainerName
	if name == "" {
		name = sb.ID
	}
	c, err := sb.ContainersMap.Get(name)
	if err != nil || c == nil || c.Status == nil {
		return cubebox.ContainerState_CONTAINER_UNKNOWN, false
	}
	st := c.Status.Get()
	if st.Removing || st.RollingBack || st.ExitUnobserved {
		return cubebox.ContainerState_CONTAINER_UNKNOWN, false
	}
	return st.State(), true
}

func idleStateIs(sb *cubeboxstore.CubeBox, state cubebox.ContainerState) bool {
	got, ok := idleContainerState(sb)
	return ok && got == state
}

// idleObservableState reports whether the sandbox is in a state where Cubelet
// should track idleness (RUNNING or a positively observed EXITED state).
// Cubelet does not interpret on_timeout; Master decides the action on report.
func idleObservableState(sb *cubeboxstore.CubeBox) bool {
	got, ok := idleContainerState(sb)
	return ok && (got == cubebox.ContainerState_CONTAINER_RUNNING || got == cubebox.ContainerState_CONTAINER_EXITED)
}

func validIdleTimeoutSeconds(seconds int64) bool {
	return seconds >= -1 && seconds <= math.MaxInt64/int64(time.Second)
}

func (r *idleObserver) timerFor(cb *cubeboxstore.CubeBox, create bool) *idleTimer {
	if cb == nil {
		return nil
	}
	r.timerMu.Lock()
	defer r.timerMu.Unlock()
	if t, ok := cb.IdleTimer.(*idleTimer); ok && t != nil {
		return t
	}
	if !create {
		return nil
	}
	t := &idleTimer{sandboxID: cb.ID}
	cb.IdleTimer = t
	return t
}

func (r *idleObserver) jitterDuration(window time.Duration) time.Duration {
	if r.jitter == nil {
		return 0
	}
	return r.jitter(window)
}

func (r *idleObserver) minDelay() time.Duration {
	if r != nil && r.minInterval > 0 {
		return r.minInterval
	}
	return time.Second
}

// Arm installs or updates the per-CubeBox idle timer. Equal (policyID, ifindex)
// revisions are idempotent and do not move the idle baseline.
func (r *idleObserver) Arm(cb *cubeboxstore.CubeBox, policyID string, timeoutSeconds int64, ifindex uint32) bool {
	return r.arm(cb, policyID, timeoutSeconds, ifindex, false, false, 0)
}

// ArmIfUnarmed installs an idle timer only when the sandbox has not yet been
// armed or disarmed. Asynchronous policy fetches (rolling-upgrade
// syncSinglePolicy) use this so a stale response cannot overwrite a newer
// policy pushed via Create/Resume annotations or idle_sync.
func (r *idleObserver) ArmIfUnarmed(cb *cubeboxstore.CubeBox, policyID string, timeoutSeconds int64, ifindex uint32) bool {
	return r.arm(cb, policyID, timeoutSeconds, ifindex, true, false, 0)
}

// ArmRecovered installs an idle timer for a surviving sandbox during Cubelet
// startup bootstrap without overwriting an already-armed timer, preserving the
// pre-restart last_active_ns timestamp so restarts do not reset idle windows.
func (r *idleObserver) ArmRecovered(cb *cubeboxstore.CubeBox, policyID string, timeoutSeconds int64, ifindex uint32, lastNS uint64) bool {
	return r.arm(cb, policyID, timeoutSeconds, ifindex, true, true, lastNS)
}

func (r *idleObserver) arm(cb *cubeboxstore.CubeBox, policyID string, timeoutSeconds int64, ifindex uint32, onlyIfUnarmed, recovered bool, lastNS uint64) bool {
	if r == nil || cb == nil || policyID == "" || ifindex == 0 || !validIdleTimeoutSeconds(timeoutSeconds) {
		return false
	}
	now := r.now()
	if now == 0 {
		return false
	}
	t := r.timerFor(cb, true)
	t.mu.Lock()
	defer t.mu.Unlock()
	if onlyIfUnarmed && (t.disarmed || t.policyID != "") {
		return false
	}
	if !t.disarmed && t.policyID == policyID && t.ifindex == ifindex {
		return t.timeoutSeconds == timeoutSeconds
	}
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.gen++
	t.failCount = 0
	t.disarmed = false
	t.policyID = policyID
	t.timeoutSeconds = timeoutSeconds
	t.ifindex = ifindex
	t.baseMonoNS = now
	if recovered && lastNS > 0 && lastNS <= now {
		t.baseMonoNS = 0
	}
	if timeoutSeconds == -1 {
		return true
	}
	delay := time.Duration(timeoutSeconds) * time.Second
	if recovered && lastNS > 0 && lastNS <= now {
		elapsed := now - lastNS
		window := uint64(timeoutSeconds) * uint64(time.Second)
		if elapsed >= window {
			delay = 0
		} else {
			delay = time.Duration(window - elapsed)
		}
	}
	if delay > 0 {
		delay += r.jitterDuration(delay)
	}
	if minD := r.minDelay(); delay < minD {
		delay = minD
	}
	gen := t.gen
	t.timer = time.AfterFunc(delay, func() { r.onFire(cb, t, gen) })
	return true
}

// armIfGen updates the timer only if its generation has not changed.
func (r *idleObserver) armIfGen(cb *cubeboxstore.CubeBox, t *idleTimer, gen uint64, policyID string, timeoutSeconds int64, ifindex uint32) bool {
	if r == nil || cb == nil || t == nil || policyID == "" || ifindex == 0 || !validIdleTimeoutSeconds(timeoutSeconds) {
		return false
	}
	now := r.now()
	if now == 0 {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.disarmed || t.gen != gen {
		return false
	}
	if t.policyID == policyID && t.ifindex == ifindex {
		return t.timeoutSeconds == timeoutSeconds
	}
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.gen++
	t.failCount = 0
	t.policyID = policyID
	t.timeoutSeconds = timeoutSeconds
	t.ifindex = ifindex
	t.baseMonoNS = now
	if timeoutSeconds == -1 {
		return true
	}
	delay := time.Duration(timeoutSeconds) * time.Second
	if delay > 0 {
		delay += r.jitterDuration(delay)
	}
	if minD := r.minDelay(); delay < minD {
		delay = minD
	}
	nextGen := t.gen
	t.timer = time.AfterFunc(delay, func() { r.onFire(cb, t, nextGen) })
	return true
}

func (r *idleObserver) disarmIfGen(t *idleTimer, gen uint64) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if !t.disarmed && t.gen == gen {
		t.disarmed = true
		t.gen++
		if t.timer != nil {
			t.timer.Stop()
			t.timer = nil
		}
	}
	t.mu.Unlock()
}

// TransferToRestarted disarms old and carries its idle policy and baseline onto next.
func (r *idleObserver) TransferToRestarted(old, next *cubeboxstore.CubeBox) {
	if r == nil || next == nil {
		return
	}
	var policyID string
	var timeoutSeconds int64
	var prevBaseNS uint64
	hasPolicy := false
	if old != nil {
		if t := r.timerFor(old, false); t != nil {
			t.mu.Lock()
			if !t.disarmed && t.policyID != "" {
				policyID = t.policyID
				timeoutSeconds = t.timeoutSeconds
				prevBaseNS = t.baseMonoNS
				hasPolicy = true
			}
			t.disarmed = true
			t.gen++
			if t.timer != nil {
				t.timer.Stop()
				t.timer = nil
			}
			t.mu.Unlock()
		}
	}
	if hasPolicy {
		if idx, lastNS, err := r.read(next.ID); err == nil && idx != 0 {
			baseline := max(prevBaseNS, lastNS)
			r.arm(next, policyID, timeoutSeconds, idx, false, baseline > 0, baseline)
			return
		}
	}
	if r.master != nil {
		time.AfterFunc(2*time.Second, func() {
			r.syncSinglePolicy(next)
		})
	}
}

// Disarm stops the sandbox's idle timer and fences any in-flight or late callback.
func (r *idleObserver) Disarm(cb *cubeboxstore.CubeBox) {
	if r == nil || cb == nil {
		return
	}
	t := r.timerFor(cb, true)
	t.mu.Lock()
	t.disarmed = true
	t.gen++
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.mu.Unlock()
}

// RearmAfterRollback restores the idle timer for a sandbox whose pause failed
// after Disarm and the VM was resumed. It reuses the policy the timer held
// before the pause; sandboxes without an armed policy are a no-op.
func (r *idleObserver) RearmAfterRollback(cb *cubeboxstore.CubeBox) {
	if r == nil || cb == nil {
		return
	}
	t := r.timerFor(cb, true)
	t.mu.Lock()
	if !t.disarmed || t.policyID == "" || t.ifindex == 0 {
		t.mu.Unlock()
		return
	}
	policyID, timeoutSeconds, ifindex := t.policyID, t.timeoutSeconds, t.ifindex
	t.mu.Unlock()
	r.Arm(cb, policyID, timeoutSeconds, ifindex)
}

// ArmFromAnnotations arms a newly created/resumed sandbox from Master-provided
// annotations. When talking to an older Master that omits them, it falls back
// to a one-shot single-sandbox policy fetch.
func (r *idleObserver) ArmFromAnnotations(cb *cubeboxstore.CubeBox, annotations map[string]string) {
	if r == nil || cb == nil {
		return
	}
	policyID := annotations[idlePolicyKey]
	rawTimeout := annotations[idleTimeoutSecondsKey]
	if policyID != "" && rawTimeout != "" {
		if seconds, err := strconv.ParseInt(rawTimeout, 10, 64); err == nil && validIdleTimeoutSeconds(seconds) {
			if idx, _, err := r.read(cb.ID); err == nil && idx != 0 {
				r.Arm(cb, policyID, seconds, idx)
				return
			}
		}
	}
	// Rolling upgrade fallback: fetch policy once for this sandbox.
	if r.master != nil {
		time.AfterFunc(2*time.Second, func() {
			r.syncSinglePolicy(cb)
		})
	}
}

// ArmFromSync applies an explicit idle_sync Update pushed by Master after
// SetTimeout / Refresh / Connect.
func (r *idleObserver) ArmFromSync(cb *cubeboxstore.CubeBox, policyID string, timeoutSeconds int64) error {
	if r == nil {
		return errors.New("idle_control_disabled")
	}
	if cb == nil {
		return errors.New("sandbox_missing")
	}
	if policyID == "" {
		return errors.New("policy_id_missing")
	}
	if !validIdleTimeoutSeconds(timeoutSeconds) {
		return errors.New("invalid_timeout_seconds")
	}
	if !idleObservableState(cb) {
		return errors.New("sandbox_not_observable")
	}
	idx, _, err := r.read(cb.ID)
	if err != nil || idx == 0 {
		return errors.New("activity_unavailable")
	}
	if !r.Arm(cb, policyID, timeoutSeconds, idx) {
		return errors.New("arm_idle_timer_failed")
	}
	return nil
}

func (r *idleObserver) syncSinglePolicy(cb *cubeboxstore.CubeBox) {
	if r == nil || cb == nil || r.ctx == nil || r.ctx.Err() != nil || !idleObservableState(cb) {
		return
	}
	policies, _, err := r.master.IdlePolicies(r.ctx, r.node, []string{cb.ID})
	if err != nil {
		return
	}
	for _, p := range policies {
		if p.SandboxID == cb.ID && p.PolicyID != "" && p.TimeoutSeconds != nil {
			if idx, _, readErr := r.read(cb.ID); readErr == nil && idx != 0 {
				r.ArmIfUnarmed(cb, p.PolicyID, *p.TimeoutSeconds, idx)
			}
			return
		}
	}
}

// bootstrap runs once after Cubelet recovery to arm timers for surviving
// sandboxes, then exits. There is no permanent periodic scanner goroutine.
func (r *idleObserver) bootstrap(ctx context.Context) {
	rows := r.store.List()
	pending := make(map[string]*cubeboxstore.CubeBox, len(rows))
	for _, cb := range rows {
		if cb != nil && idleObservableState(cb) {
			pending[cb.ID] = cb
		}
	}
	if len(pending) == 0 {
		return
	}
	const maxBootstrapRetries = 10
	itemRetries := make(map[string]int)
	backoff := 2 * time.Second
	type activitySample struct {
		idx    uint32
		lastNS uint64
	}
	for len(pending) > 0 && ctx.Err() == nil {
		ids := make([]string, 0, len(pending))
		samples := make(map[string]activitySample, len(pending))
		anyRetry := false
		for id, cb := range pending {
			if !idleObservableState(cb) {
				delete(pending, id)
				continue
			}
			idx, lastNS, err := r.read(id)
			if err != nil || idx == 0 {
				itemRetries[id]++
				if itemRetries[id] < maxBootstrapRetries {
					anyRetry = true
					continue
				}
				log.G(ctx).Warnf("idle bootstrap giving up on unreadable activity sandbox=%s after %d retries: %v", id, itemRetries[id], err)
				delete(pending, id)
				continue
			}
			samples[id] = activitySample{idx: idx, lastNS: lastNS}
			ids = append(ids, id)
		}
		for start := 0; start < len(ids) && ctx.Err() == nil; start += idleBootstrapBatchSize {
			batch := ids[start:min(start+idleBootstrapBatchSize, len(ids))]
			policies, retryIDs, err := r.master.IdlePolicies(ctx, r.node, batch)
			if err != nil {
				// Transport/5xx errors retry indefinitely (capped at 30s) until
				// Master recovers or Cubelet exits.
				log.G(ctx).Warnf("idle bootstrap policy batch failed (count=%d): %v", len(batch), err)
				anyRetry = true
				continue
			}
			byID := make(map[string]statusclient.IdlePolicy, len(policies))
			for _, p := range policies {
				byID[p.SandboxID] = p
			}
			retrySet := make(map[string]bool, len(retryIDs))
			for _, rid := range retryIDs {
				retrySet[rid] = true
			}
			for _, id := range batch {
				if retrySet[id] {
					itemRetries[id]++
					if itemRetries[id] < maxBootstrapRetries {
						anyRetry = true
						continue
					}
					log.G(ctx).Warnf("idle bootstrap giving up on contended sandbox %s after %d retries", id, itemRetries[id])
				}
				cb := pending[id]
				p, ok := byID[id]
				if ok && p.PolicyID != "" && p.TimeoutSeconds != nil {
					s := samples[id]
					r.ArmRecovered(cb, p.PolicyID, *p.TimeoutSeconds, s.idx, s.lastNS)
				}
				delete(pending, id)
			}
		}
		if !anyRetry || len(pending) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
			backoff = min(backoff*2, 30*time.Second)
		}
	}
}

func (r *idleObserver) recheckDelay() time.Duration {
	return 10*time.Second + r.jitterDuration(5*time.Second)
}

func (r *idleObserver) reschedule(cb *cubeboxstore.CubeBox, t *idleTimer, gen uint64, delay time.Duration, resetFail bool) {
	if minD := r.minDelay(); delay < minD {
		delay = minD
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.disarmed || t.gen != gen || t.timeoutSeconds < 0 {
		return
	}
	if resetFail {
		t.failCount = 0
	}
	if t.timer != nil {
		t.timer.Stop()
	}
	t.timer = time.AfterFunc(delay, func() { r.onFire(cb, t, gen) })
}

func (r *idleObserver) rescheduleFailure(cb *cubeboxstore.CubeBox, t *idleTimer, gen uint64, exited bool) {
	t.mu.Lock()
	if t.disarmed || t.gen != gen || t.timeoutSeconds < 0 {
		t.mu.Unlock()
		return
	}
	if t.failCount < 3 {
		t.failCount++
	}
	shift := t.failCount - 1
	t.mu.Unlock()

	var delay time.Duration
	if exited {
		delay = 60*time.Second + r.jitterDuration(15*time.Second)
	} else {
		base := min(10*time.Second<<shift, 60*time.Second)
		delay = base + r.jitterDuration(5*time.Second)
	}
	r.reschedule(cb, t, gen, delay, false)
}

func (r *idleObserver) onFire(cb *cubeboxstore.CubeBox, t *idleTimer, gen uint64) {
	ctx := r.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	t.mu.Lock()
	if t.disarmed || t.gen != gen || t.timeoutSeconds < 0 {
		t.mu.Unlock()
		return
	}
	policyID := t.policyID
	timeoutSeconds := t.timeoutSeconds
	baseMonoNS := t.baseMonoNS
	t.mu.Unlock()

	state, ok := idleContainerState(cb)
	if !ok || (state != cubebox.ContainerState_CONTAINER_RUNNING && state != cubebox.ContainerState_CONTAINER_EXITED) {
		r.disarmIfGen(t, gen)
		return
	}

	idx, lastNS, err := r.read(cb.ID)
	now := r.now()
	if err != nil || idx == 0 || now == 0 || baseMonoNS > now {
		r.rescheduleFailure(cb, t, gen, false)
		return
	}

	// mvm_meta.last_active_ns is updated locklessly at most once per second (~1s slack).
	// A packet arriving between r.read and r.now yields lastNS > now -> elapsed = 0.
	base := max(baseMonoNS, lastNS)
	var elapsed uint64
	if base < now {
		elapsed = now - base
	}
	window := uint64(timeoutSeconds) * uint64(time.Second)
	if elapsed < window {
		remaining := time.Duration(window - elapsed)
		r.reschedule(cb, t, gen, remaining+r.jitterDuration(remaining), true)
		return
	}

	// Report synchronously inside the AfterFunc goroutine.
	exited := state == cubebox.ContainerState_CONTAINER_EXITED
	candidate := statusclient.IdleCandidate{
		SandboxID: cb.ID,
		NodeID:    r.node,
		PolicyID:  policyID,
		Exited:    exited,
	}
	res, err := r.reportIdle(ctx, candidate, timeoutSeconds, elapsed)
	if err == nil {
		r.reschedule(cb, t, gen, r.recheckDelay(), true)
		return
	}
	if res.StatusCode == http.StatusConflict &&
		res.Policy != nil && res.Policy.PolicyID != "" && res.Policy.TimeoutSeconds != nil {
		if r.armIfGen(cb, t, gen, res.Policy.PolicyID, *res.Policy.TimeoutSeconds, idx) {
			return
		}
		t.mu.Lock()
		stale := t.disarmed || t.gen != gen
		t.mu.Unlock()
		if stale {
			return
		}
	}
	// Do not disarm on Master error responses (including 404/410): a newly
	// created sandbox can race with Master publishing its route/policy, and
	// genuinely orphaned sandboxes are disarmed by Destroy/Pause/ownership GC
	// or an explicit never_timeout (-1) update.
	log.G(ctx).Warnf("idle candidate deferred for %s: %v", cb.ID, err)
	r.rescheduleFailure(cb, t, gen, exited || idleStateIs(cb, cubebox.ContainerState_CONTAINER_EXITED))
}

// checkIdleAction is called under the sandbox lifecycle lock immediately before
// admitting an idle action. It rechecks node, policy, interface and activity;
// this is an admission point, not a promise that packets cannot arrive later.
func (r *idleObserver) checkIdleAction(cb *cubeboxstore.CubeBox, annotations map[string]string, allowExited bool) error {
	if r == nil || cb == nil || r.read == nil || r.now == nil {
		return errors.New("idle observer unavailable")
	}
	if annotations[idleNodeKey] == "" || annotations[idleNodeKey] != r.node {
		return errors.New("idle node changed")
	}
	state, ok := idleContainerState(cb)
	if !ok || (state != cubebox.ContainerState_CONTAINER_RUNNING && !(allowExited && state == cubebox.ContainerState_CONTAINER_EXITED)) {
		return errors.New("sandbox no longer eligible for idle action")
	}
	t := r.timerFor(cb, false)
	if t == nil {
		return errors.New("idle timer unavailable")
	}
	t.mu.Lock()
	policy, gen, base, window, idx := t.policyID, t.gen, t.baseMonoNS, t.timeoutSeconds, t.ifindex
	valid := !t.disarmed && window >= 0 && policy != "" && policy == annotations[idlePolicyKey]
	t.mu.Unlock()
	if !valid {
		return errors.New("idle policy changed")
	}
	currentIdx, last, err := r.read(cb.ID)
	now := r.now()
	if err != nil || currentIdx == 0 || currentIdx != idx || now == 0 || base > now || last > now {
		return errors.New("idle activity unavailable or interface changed")
	}
	t.mu.Lock()
	unchanged := !t.disarmed && t.gen == gen
	t.mu.Unlock()
	if !unchanged {
		return errors.New("idle timer changed")
	}
	if now-max(base, last) < uint64(window)*uint64(time.Second) {
		return errors.New("sandbox became active")
	}
	return nil
}
