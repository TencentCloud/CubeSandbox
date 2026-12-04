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

// Disarm stops the sandbox's idle timer and fences any in-flight callback.
func (r *idleObserver) Disarm(cb *cubeboxstore.CubeBox) {
	if r == nil || cb == nil {
		return
	}
	t := r.timerFor(cb, false)
	if t == nil {
		return
	}
	t.mu.Lock()
	t.disarmed = true
	t.gen++
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.mu.Unlock()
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
	const maxContentionRetries = 10
	contendedRetries := make(map[string]int)
	backoff := 2 * time.Second
	type activitySample struct {
		idx    uint32
		lastNS uint64
	}
	for len(pending) > 0 && ctx.Err() == nil {
		ids := make([]string, 0, len(pending))
		samples := make(map[string]activitySample, len(pending))
		for id, cb := range pending {
			if !idleObservableState(cb) {
				delete(pending, id)
				continue
			}
			idx, lastNS, err := r.read(id)
			if err != nil || idx == 0 {
				delete(pending, id)
				continue
			}
			samples[id] = activitySample{idx: idx, lastNS: lastNS}
			ids = append(ids, id)
		}
		if len(ids) == 0 {
			return
		}
		anyRetry := false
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
					contendedRetries[id]++
					if contendedRetries[id] < maxContentionRetries {
						anyRetry = true
						continue
					}
					log.G(ctx).Warnf("idle bootstrap giving up on contended sandbox %s after %d retries", id, contendedRetries[id])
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

func (r *idleObserver) reschedule(cb *cubeboxstore.CubeBox, t *idleTimer, gen uint64, delay time.Duration) {
	if minD := r.minDelay(); delay < minD {
		delay = minD
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.disarmed || t.gen != gen || t.timeoutSeconds < 0 {
		return
	}
	if t.timer != nil {
		t.timer.Stop()
	}
	t.timer = time.AfterFunc(delay, func() { r.onFire(cb, t, gen) })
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
	ifindex := t.ifindex
	baseMonoNS := t.baseMonoNS
	t.mu.Unlock()

	if !idleObservableState(cb) {
		r.Disarm(cb)
		return
	}

	idx, lastNS, err := r.read(cb.ID)
	if err != nil || idx == 0 {
		r.reschedule(cb, t, gen, 10*time.Second+r.jitterDuration(5*time.Second))
		return
	}
	if idx != ifindex {
		t.mu.Lock()
		if !t.disarmed && t.gen == gen {
			t.ifindex = idx
			ifindex = idx
		}
		t.mu.Unlock()
	}

	now := r.now()
	if now == 0 || lastNS > now || baseMonoNS > now {
		r.reschedule(cb, t, gen, 10*time.Second+r.jitterDuration(5*time.Second))
		return
	}

	// mvm_meta.last_active_ns is updated locklessly at most once per second, so
	// the idle boundary naturally has ~1s slack.
	base := max(baseMonoNS, lastNS)
	var elapsed uint64
	if base < now {
		elapsed = now - base
	}
	window := uint64(timeoutSeconds) * uint64(time.Second)
	if elapsed < window {
		remaining := time.Duration(window - elapsed)
		r.reschedule(cb, t, gen, remaining+r.jitterDuration(remaining))
		return
	}

	// Report synchronously inside the AfterFunc goroutine.
	exited := idleStateIs(cb, cubebox.ContainerState_CONTAINER_EXITED)
	candidate := statusclient.IdleCandidate{
		SandboxID: cb.ID,
		NodeID:    r.node,
		Ifindex:   strconv.FormatUint(uint64(ifindex), 10),
		PolicyID:  policyID,
		Exited:    exited,
	}
	res, err := r.master.ReportIdle(ctx, candidate)
	if err == nil {
		// Pause/Destroy normally disarmed the timer. If still armed with the
		// same generation, schedule a conservative recheck.
		r.reschedule(cb, t, gen, 10*time.Second+r.jitterDuration(5*time.Second))
		return
	}
	if res.StatusCode == http.StatusConflict &&
		res.Policy != nil && res.Policy.PolicyID != "" && res.Policy.TimeoutSeconds != nil {
		r.Arm(cb, res.Policy.PolicyID, *res.Policy.TimeoutSeconds, ifindex)
		return
	}
	// Do not disarm on Master error responses (including 404/410): a newly
	// created sandbox can race with Master publishing its route/policy, and
	// genuinely orphaned sandboxes are disarmed by Destroy/Pause/ownership GC
	// or an explicit never_timeout (-1) update.
	backoff := 10*time.Second + r.jitterDuration(5*time.Second)
	if exited || idleStateIs(cb, cubebox.ContainerState_CONTAINER_EXITED) {
		// Avoid rapid retries when Master's on_timeout is "pause" on an EXITED sandbox.
		backoff = 60*time.Second + r.jitterDuration(15*time.Second)
	}
	log.G(ctx).Warnf("idle candidate deferred for %s: %v", cb.ID, err)
	r.reschedule(cb, t, gen, backoff)
}
