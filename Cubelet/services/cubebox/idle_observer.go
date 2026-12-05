// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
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
	idlePrefix              = "cube.master.idle."
	idlePolicyKey           = idlePrefix + "policy_id"
	idleIfindexKey          = idlePrefix + "ifindex"
	idleNodeKey             = idlePrefix + "node_id"
	idleSnapshotKey         = idlePrefix + "snapshot_id"
	idleRemainingKey        = idlePrefix + "remaining_ms"
	idleAgeKey              = idlePrefix + "idle_age_ms"
	idleObservationReadyKey = idlePrefix + "observation_ready"
	idleBatch               = 128
)

func idleReceipt(rsp *cubebox.UpdateCubeSandboxResponse, a map[string]string) {
	if rsp.ExtInfo == nil {
		rsp.ExtInfo = make(map[string][]byte)
	}
	for _, k := range []string{idlePolicyKey, idleIfindexKey, idleSnapshotKey} {
		if a[k] != "" {
			rsp.ExtInfo[k] = []byte(a[k])
		}
	}
}

func hasIdleCondition(annotations map[string]string) bool {
	for k := range annotations {
		if strings.HasPrefix(k, idlePrefix) {
			return true
		}
	}
	return false
}

type idleLocalPolicy struct {
	id, action   string
	seconds      int64
	ifindex      uint32
	base, hint   uint64
	refreshAfter time.Time
}

type idleMaster interface {
	IdlePolicies(context.Context, string, string, []string) ([]statusclient.IdlePolicy, error)
	ReportIdle(context.Context, string, statusclient.IdleCandidate) error
}

type idleObserver struct {
	node, token      string
	observationReady bool
	master           idleMaster
	store            cubes.CubeboxAPI
	read             func(string) (uint32, uint64, error)
	now              func() uint64
	queue            chan statusclient.IdleCandidate
	mu               sync.Mutex
	policies         map[string]idleLocalPolicy
	owners           map[uint32]string
	inFlight         map[string]bool
	retryAfter       map[string]time.Time
}

func idleClockNS() uint64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil || ts.Nano() <= 0 {
		return 0
	}
	return uint64(ts.Nano())
}

// The credential is provisioned just for this node; never log its contents.
func idleNodeToken(raw, path string) string {
	const limit = 4096
	if path != "" {
		if raw != "" || !filepath.IsAbs(path) {
			return ""
		}
		f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
		if err != nil {
			return ""
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() || st.Size() > limit {
			return ""
		}
		b, err := io.ReadAll(io.LimitReader(f, limit+1))
		if err != nil || len(b) > limit {
			return ""
		}
		raw = string(b)
	}
	raw = strings.TrimSpace(raw)
	if len(raw) == 0 || len(raw) > limit {
		return ""
	}
	for _, ch := range raw {
		if ch < '!' || ch > '~' {
			return ""
		}
	}
	return raw
}

func (s *service) startIdleObserver(ctx context.Context) {
	node, _ := utils.GetInstanceID()
	s.startIdleControl(ctx, node)
}

func (s *service) startIdleControl(ctx context.Context, node string) {
	token := idleNodeToken(os.Getenv("CUBE_IDLE_NODE_TOKEN"), os.Getenv("CUBE_IDLE_NODE_TOKEN_FILE"))
	if node == "" || token == "" {
		log.G(ctx).Warn("idle control disabled: missing node identity or credential")
		return
	}
	ready := os.Getenv("CUBE_IDLE_OBSERVATION_READY") == "true"
	r := &idleObserver{
		node:             node,
		token:            token,
		observationReady: ready,
		master:           statusclient.NewFromConfig(),
		read:             network.ReadSandboxActivity,
		now:              idleClockNS,
		policies:         make(map[string]idleLocalPolicy),
		owners:           make(map[uint32]string),
		inFlight:         make(map[string]bool),
		retryAfter:       make(map[string]time.Time),
	}
	s.idle = r
	// Passive activity reads (for Connect and manual pause expiry) remain
	// available even when automatic reclamation is disabled.
	if !ready {
		return
	}
	r.store = s.cubeboxMgr.cubeboxManger
	r.queue = make(chan statusclient.IdleCandidate, idleBatch)
	go r.scan(ctx)
	go r.consumeHints(ctx)
	for i := 0; i < 4; i++ {
		go r.report(ctx)
	}
}

func idleStateIs(sb *cubeboxstore.CubeBox, state cubebox.ContainerState) bool {
	if sb == nil {
		return false
	}
	sb.Lock()
	defer sb.Unlock()
	if sb.UserMarkDeletedTime != nil || sb.ID == "" || sb.ContainersMap == nil {
		return false
	}
	name := sb.FirstContainerName
	if name == "" {
		name = sb.ID
	}
	c, err := sb.ContainersMap.Get(name)
	if err != nil || c == nil || c.Status == nil {
		return false
	}
	st := c.Status.Get()
	return st.State() == state && !st.Removing && !st.RollingBack && !st.ExitUnobserved
}

func (r *idleObserver) scan(ctx context.Context) {
	var rows []*cubeboxstore.CubeBox
	for ctx.Err() == nil {
		if len(rows) == 0 {
			rows = r.store.List()
			live := make(map[string]bool, len(rows))
			for _, cb := range rows {
				if cb != nil {
					live[cb.ID] = true
				}
			}
			r.mu.Lock()
			for id := range r.policies {
				if !live[id] {
					r.forgetPolicy(id)
				}
			}
			for id := range r.retryAfter {
				if !live[id] {
					delete(r.retryAfter, id)
				}
			}
			r.mu.Unlock()
		}
		n := min(len(rows), idleBatch)
		r.scanBatch(ctx, rows[:n])
		rows = rows[n:]
		select {
		case <-ctx.Done():
			return
		case <-time.After(4*time.Second + time.Duration(rand.Int63n(int64(2*time.Second)))):
		}
	}
}

func (r *idleObserver) scanBatch(ctx context.Context, rows []*cubeboxstore.CubeBox) {
	need := make(map[string]uint32)
	var ids []string
	for _, sb := range rows {
		if !idleEligible(sb, "kill") {
			continue
		}
		id := sb.ID
		idx, _, err := r.read(id)
		if err != nil || idx == 0 {
			r.mu.Lock()
			r.forgetPolicy(id)
			r.mu.Unlock()
			continue
		}
		r.mu.Lock()
		p := r.policies[id]
		retry := r.retryAfter[id]
		r.mu.Unlock()
		if idx != p.ifindex || time.Now().After(p.refreshAfter) {
			if time.Now().After(retry) {
				need[id] = idx
				ids = append(ids, id)
			}
		}
	}
	if len(ids) != 0 {
		policies, err := r.master.IdlePolicies(ctx, r.token, r.node, ids)
		if err != nil {
			// Keep previously confirmed policy baselines across transient
			// Master/network failures so idle clocks are not reset to zero.
			log.G(ctx).Warnf("idle policy batch unavailable: %v", err)
			backoff := time.Now().Add(10 * time.Second)
			r.mu.Lock()
			for _, id := range ids {
				r.retryAfter[id] = backoff
			}
			r.mu.Unlock()
		} else {
			byID := make(map[string]statusclient.IdlePolicy, len(policies))
			for _, p := range policies {
				if _, dup := byID[p.SandboxID]; dup {
					p.PolicyID = ""
				}
				byID[p.SandboxID] = p
			}
			for _, id := range ids {
				p := byID[id]
				idx, _, readErr := r.read(id)
				now := r.now()
				r.mu.Lock()
				if readErr != nil || idx != need[id] || idx == 0 || now == 0 || !r.apply(id, p, idx, now) {
					r.forgetPolicy(id)
					r.retryAfter[id] = time.Now().Add(10 * time.Second)
				}
				r.mu.Unlock()
			}
		}
	}
	for _, sb := range rows {
		if !idleEligible(sb, "kill") {
			continue
		}
		id := sb.ID
		p, remaining, ok := r.remaining(id, 0)
		if !ok || remaining != 0 || !idleEligible(sb, p.action) {
			continue
		}
		candidate := statusclient.IdleCandidate{
			SandboxID: id,
			NodeID:    r.node,
			Ifindex:   strconv.FormatUint(uint64(p.ifindex), 10),
			PolicyID:  p.id,
		}
		r.mu.Lock()
		if !r.inFlight[id] && time.Now().After(r.retryAfter[id]) {
			select {
			case r.queue <- candidate:
				r.inFlight[id] = true
			default:
			}
		}
		r.mu.Unlock()
	}
}

func (r *idleObserver) forgetPolicy(id string) {
	idx := r.policies[id].ifindex
	if r.owners[idx] == id {
		delete(r.owners, idx)
	}
	delete(r.policies, id)
}

func validIdlePolicy(id string, p statusclient.IdlePolicy) bool {
	if p.PolicyID == "" || p.SandboxID != id || p.TimeoutSeconds == nil {
		return false
	}
	secs := *p.TimeoutSeconds
	if secs < -1 || secs > math.MaxInt64/int64(time.Second) {
		return false
	}
	return p.OnTimeout == "kill" || p.OnTimeout == "pause"
}

// apply runs under mu. Equal revisions do not move the idle baseline.
func (r *idleObserver) apply(id string, p statusclient.IdlePolicy, idx uint32, now uint64) bool {
	if !validIdlePolicy(id, p) {
		return false
	}
	old := r.policies[id]
	if old.ifindex != idx || old.id != p.PolicyID {
		r.forgetPolicy(id)
		old = idleLocalPolicy{
			id:      p.PolicyID,
			action:  p.OnTimeout,
			seconds: *p.TimeoutSeconds,
			ifindex: idx,
			base:    now,
		}
	} else if old.action != p.OnTimeout || old.seconds != *p.TimeoutSeconds {
		return false
	}
	old.refreshAfter = time.Now().Add(30 * time.Second)
	r.policies[id], r.owners[idx] = old, id
	return true
}

func (r *idleObserver) remainingWithReason(id string, at uint64) (idleLocalPolicy, int64, string) {
	if r == nil || r.read == nil || r.now == nil {
		return idleLocalPolicy{}, 0, "idle_reader_unavailable"
	}
	idx, last, err := r.read(id)
	if err != nil {
		return idleLocalPolicy{}, 0, "tap_activity_unavailable"
	}
	now := r.now()
	if now == 0 {
		return idleLocalPolicy{}, 0, "monotonic_clock_unavailable"
	}
	r.mu.Lock()
	p := r.policies[id]
	r.mu.Unlock()
	if p.id == "" {
		return p, 0, "policy_not_loaded"
	}
	if idx != p.ifindex {
		return p, 0, "binding_changed"
	}
	if p.base == 0 || p.base > now || last > now || p.hint > now {
		return p, 0, "invalid_clock_order"
	}
	if p.seconds == -1 {
		return p, -1, ""
	}
	if at == 0 {
		at = now
	}
	if at > now {
		return p, 0, "invalid_sample_time"
	}
	base := max(p.base, p.hint, last)
	var elapsed uint64
	if base < at {
		elapsed = at - base
	}
	window := uint64(p.seconds) * uint64(time.Second)
	if elapsed >= window {
		return p, 0, ""
	}
	return p, int64(window - elapsed), ""
}

func (r *idleObserver) remaining(id string, at uint64) (idleLocalPolicy, int64, bool) {
	p, ns, reason := r.remainingWithReason(id, at)
	return p, ns, reason == ""
}

func (r *idleObserver) readIdleAgeMS(id string, at uint64) (int64, string) {
	if r == nil || r.read == nil || r.now == nil {
		return 0, "idle_reader_unavailable"
	}
	idx, last, err := r.read(id)
	if err != nil || idx == 0 {
		return 0, "tap_activity_unavailable"
	}
	now := r.now()
	if now == 0 {
		return 0, "monotonic_clock_unavailable"
	}
	if last > now {
		return 0, "invalid_activity_timestamp"
	}
	if at == 0 {
		at = now
	}
	if at > now {
		return 0, "invalid_sample_time"
	}
	if last >= at {
		return 0, ""
	}
	return int64((at - last) / uint64(time.Millisecond)), ""
}

func (r *idleObserver) report(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case c := <-r.queue:
			id := c.SandboxID
			sb, err := r.store.Get(ctx, id)
			p, left, ok := r.remaining(id, 0)
			if err == nil && ok && left == 0 && p.id == c.PolicyID && strconv.FormatUint(uint64(p.ifindex), 10) == c.Ifindex && idleEligible(sb, p.action) {
				err = r.master.ReportIdle(ctx, r.token, c)
			}
			r.mu.Lock()
			delete(r.inFlight, id)
			r.retryAfter[id] = time.Now().Add(10 * time.Second)
			if err != nil {
				if cur, found := r.policies[id]; found {
					cur.refreshAfter = time.Time{}
					r.policies[id] = cur
				}
			}
			r.mu.Unlock()
			if err != nil {
				log.G(ctx).Warnf("idle candidate deferred for %s: %v", id, err)
			}
		}
	}
}

func (r *idleObserver) consumeHints(ctx context.Context) {
	for ctx.Err() == nil {
		reader, err := cubevs.NewActivityReader()
		if err == nil {
			stop := context.AfterFunc(ctx, func() { _ = reader.Close() })
			for {
				e, lost, err := reader.Read()
				if err != nil {
					break
				}
				if lost != 0 {
					continue
				}
				r.mu.Lock()
				id := r.owners[e.Ifindex]
				p := r.policies[id]
				if id != "" && p.ifindex == e.Ifindex && e.AtNS >= p.base && e.AtNS > p.hint {
					p.hint = e.AtNS
					r.policies[id] = p
				}
				r.mu.Unlock()
			}
			stop()
			_ = reader.Close()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func idleEvidence(policy string, ns int64, roundUp bool) map[string][]byte {
	ms := ns / int64(time.Millisecond)
	if ns < 0 {
		ms = -1
	} else if roundUp && ns%int64(time.Millisecond) != 0 {
		ms++
	}
	return map[string][]byte{idlePolicyKey: []byte(policy), idleRemainingKey: []byte(strconv.FormatInt(ms, 10))}
}

// remainingInfo answers Master's idle_remaining query for Connect(timeout=...).
// When observation is disabled, it signals observation_ready=false so Master
// falls back cleanly instead of returning 503. When observation is enabled but
// the local policy cache has not yet caught up (post-create / post-set_timeout),
// it falls back to on-demand live BPF tap_activity age.
func (r *idleObserver) remainingInfo(sb *cubeboxstore.CubeBox, policy string) (map[string][]byte, error) {
	if r == nil {
		return nil, errors.New("idle_control_disabled")
	}
	if sb == nil {
		return nil, errors.New("sandbox_missing")
	}
	if policy == "" {
		return nil, errors.New("policy_id_missing")
	}
	if !idleStateIs(sb, cubebox.ContainerState_CONTAINER_RUNNING) {
		return nil, errors.New("sandbox_not_running")
	}
	if !r.observationReady {
		out := map[string][]byte{
			idlePolicyKey:           []byte(policy),
			idleObservationReadyKey: []byte("false"),
		}
		if ageMS, reason := r.readIdleAgeMS(sb.ID, 0); reason == "" {
			out[idleAgeKey] = []byte(strconv.FormatInt(ageMS, 10))
		}
		return out, nil
	}
	if p, ns, reason := r.remainingWithReason(sb.ID, 0); reason == "" && p.id == policy {
		out := idleEvidence(p.id, ns, false)
		if ageMS, ageReason := r.readIdleAgeMS(sb.ID, 0); ageReason == "" {
			out[idleAgeKey] = []byte(strconv.FormatInt(ageMS, 10))
		}
		return out, nil
	}
	// Policy cache not yet scanned or stale after set_timeout/connect: read the
	// live BPF tap_activity age directly so Master can combine it with the
	// authoritative policy window under lock.
	ageMS, reason := r.readIdleAgeMS(sb.ID, 0)
	if reason != "" {
		return nil, errors.New(reason)
	}
	return map[string][]byte{
		idlePolicyKey: []byte(policy),
		idleAgeKey:    []byte(strconv.FormatInt(ageMS, 10)),
	}, nil
}

func (r *idleObserver) pausedEvidence(sb *cubeboxstore.CubeBox, freezeStart uint64, expected idleLocalPolicy) map[string][]byte {
	if r == nil || sb == nil || freezeStart == 0 {
		return nil
	}
	var out map[string][]byte
	if expected.id != "" {
		if p, ns, ok := r.remaining(sb.ID, freezeStart); ok && ns >= 0 && p.action == "kill" && expected.id == p.id && expected.ifindex == p.ifindex {
			out = idleEvidence(p.id, ns, true)
		}
	}
	if ageMS, reason := r.readIdleAgeMS(sb.ID, freezeStart); reason == "" {
		if out == nil {
			out = make(map[string][]byte, 1)
		}
		out[idleAgeKey] = []byte(strconv.FormatInt(ageMS, 10))
	}
	return out
}

// Only a positively observed exit (including restart backoff/gave-up) is
// eligible for kill, and only while its active network binding can be read.
func idleEligible(sb *cubeboxstore.CubeBox, action string) bool {
	return idleStateIs(sb, cubebox.ContainerState_CONTAINER_RUNNING) || (action == "kill" && idleStateIs(sb, cubebox.ContainerState_CONTAINER_EXITED))
}

func (r *idleObserver) matchesRunning(sb *cubeboxstore.CubeBox, a map[string]string, action string) bool {
	return r.verifyRunningIdle(sb, a, action) == nil
}

// verifyRunningIdle performs the local precondition check under Cubelet's
// per-sandbox lifecycle lock right before a running pause or kill. Master
// already holds the distributed sandbox lock and verified route + policy.
func (r *idleObserver) verifyRunningIdle(sb *cubeboxstore.CubeBox, a map[string]string, action string) error {
	if r == nil {
		return errors.New("idle_control_disabled")
	}
	if !r.observationReady {
		return errors.New("observation_disabled")
	}
	if sb == nil {
		return errors.New("sandbox_missing")
	}
	if a[idleNodeKey] != r.node {
		return fmt.Errorf("node_mismatch: got %q want %q", a[idleNodeKey], r.node)
	}
	if a[idleSnapshotKey] != "" {
		return errors.New("unexpected_snapshot_condition")
	}
	if !idleEligible(sb, action) {
		return errors.New("sandbox_not_eligible")
	}
	p, ns, reason := r.remainingWithReason(sb.ID, 0)
	if reason != "" {
		return errors.New(reason)
	}
	if p.action != action {
		return fmt.Errorf("action_mismatch: policy=%q request=%q", p.action, action)
	}
	if p.id != a[idlePolicyKey] {
		return errors.New("policy_stale")
	}
	if strconv.FormatUint(uint64(p.ifindex), 10) != a[idleIfindexKey] {
		return errors.New("ifindex_mismatch")
	}
	if ns != 0 {
		return errors.New("sandbox_active")
	}
	return nil
}
