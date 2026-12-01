// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ownershipgate"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/statusclient"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

const (
	// ownershipBatchSize matches CubeMaster's per-request cap.
	ownershipBatchSize = 1000
	// ownershipBackoffMin/Max bound the retry loop while CubeMaster is
	// unreachable. Live sandboxes keep their probes throughout; only a dead
	// sandbox's restart waits, and waiting is the safe direction.
	ownershipBackoffMin = time.Second
	ownershipBackoffMax = 30 * time.Second
)

// ownershipReclaimedTotal counts sandboxes this node destroyed because another
// node owns them.
var ownershipReclaimedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "cubelet_ownership_reclaimed_total",
	Help: "Sandboxes reclaimed locally because another node owns them, by reason.",
}, []string{"reason"})

func init() {
	prometheus.MustRegister(ownershipReclaimedTotal)
	// Instantiate at zero so the metric is exported before the first reclaim.
	for _, reason := range []string{"moved", "deleted", "other"} {
		ownershipReclaimedTotal.WithLabelValues(reason)
	}
}

// ownershipCandidate is one sandbox found at startup whose owner this node
// has to confirm before it may keep running or restart it.
type ownershipCandidate struct {
	sandboxID  string
	epoch      int64
	dead       bool
	exitCode   int32
	exitReason restartpolicy.Reason
	req        *cubebox.RunCubeSandboxRequest
}

// ownershipGate reconciles the sandboxes on this node with CubeMaster's
// ownership rows after a Cubelet restart. It never blocks startup: probes for
// live sandboxes are armed by Recover, and only the dead-sandbox restart waits
// for a verdict.
type ownershipGate struct {
	client  *statusclient.Client
	hostID  string
	restart func(cand ownershipCandidate)
	reclaim func(ctx context.Context, sandboxID string, epoch int64, reason string) (
		[]workflow.VolumeRefEvent, error)
}

// reconcileOwnership runs the gate in the background. cands may be empty, in
// which case there is nothing to ask CubeMaster about.
func (m *restartMgr) reconcileOwnership(cands []ownershipCandidate) {
	gate := m.ownership
	if gate == nil || gate.client == nil || !config.StatusReportEnabled() {
		// Without a usable gate the node keeps the historical behaviour:
		// restart what the local store says should restart.
		ownershipgate.SetReconciled(true)
		for _, c := range cands {
			if c.dead {
				m.restartRecovered(c)
			}
		}
		return
	}
	go gate.run(cands)
}

func (g *ownershipGate) run(cands []ownershipCandidate) {
	backoff := ownershipBackoffMin
	for {
		verdicts, err := g.check(cands)
		if errors.Is(err, statusclient.ErrOwnershipUnsupported) {
			// Master predates the gate. Behave exactly as before the feature.
			log.G(context.Background()).Warnf(
				"ownership: CubeMaster has no ownership API; assuming all %d sandboxes belong to this node", len(cands))
			for _, c := range cands {
				if c.dead && g.restart != nil {
					g.restart(c)
				}
			}
			ownershipgate.SetReconciled(true)
			return
		}
		if err != nil {
			log.G(context.Background()).Warnf("ownership: batch check failed: %v", err)
			time.Sleep(backoff)
			if backoff < ownershipBackoffMax {
				backoff *= 2
				if backoff > ownershipBackoffMax {
					backoff = ownershipBackoffMax
				}
			}
			continue
		}
		if g.apply(cands, verdicts) {
			ownershipgate.SetReconciled(true)
		}
		return
	}
}

// check asks CubeMaster about every candidate, one bounded batch at a time.
func (g *ownershipGate) check(cands []ownershipCandidate) (map[string]statusclient.OwnershipVerdict, error) {
	out := make(map[string]statusclient.OwnershipVerdict, len(cands))
	for start := 0; start < len(cands); start += ownershipBatchSize {
		end := start + ownershipBatchSize
		if end > len(cands) {
			end = len(cands)
		}
		batch := cands[start:end]
		items := make([]statusclient.OwnershipItem, 0, len(batch))
		for _, c := range batch {
			items = append(items, statusclient.OwnershipItem{SandboxID: c.sandboxID, OwnerEpoch: c.epoch})
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		rsp, err := g.client.CheckOwnership(ctx, g.hostID, items)
		cancel()
		if err != nil {
			return nil, err
		}
		for _, v := range rsp.Items {
			if v.SandboxID != "" {
				out[v.SandboxID] = v
			}
		}
	}
	return out, nil
}

// apply turns verdicts into local actions. Reclaims run with bounded
// concurrency (a returning node can carry hundreds of revoked copies), and
// their volume 1→0 events are collected into one ack. It reports false when
// any reclaim or the ack failed, so the node does not advertise a clean
// reconciliation.
func (g *ownershipGate) apply(cands []ownershipCandidate, verdicts map[string]statusclient.OwnershipVerdict) bool {
	type reclaimJob struct {
		cand   ownershipCandidate
		reason string
	}
	var jobs []reclaimJob
	allOK := true
	for _, c := range cands {
		v, ok := verdicts[c.sandboxID]
		if !ok {
			v = statusclient.OwnershipVerdict{SandboxID: c.sandboxID, Verdict: statusclient.VerdictUnknown}
		}
		switch strings.ToLower(strings.TrimSpace(v.Verdict)) {
		case statusclient.VerdictRevoked:
			if g.reclaim == nil {
				allOK = false
				continue
			}
			jobs = append(jobs, reclaimJob{cand: c, reason: v.Reason})
		default:
			// owned / unknown: a dead sandbox goes back to the normal
			// backoff loop; a live one keeps the probe Recover already armed.
			if c.dead && g.restart != nil {
				g.restart(c)
			}
		}
	}
	if len(jobs) == 0 {
		return allOK
	}
	var (
		mu        sync.Mutex
		reclaimed []statusclient.ReclaimedItem
		wg        sync.WaitGroup
	)
	sem := make(chan struct{}, 8)
	for _, job := range jobs {
		job := job
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			events, err := g.reclaimWithRetry(context.Background(), job.cand.sandboxID, job.cand.epoch, job.reason)
			if err != nil {
				log.G(context.Background()).Warnf(
					"ownership: reclaim %s epoch=%d reason=%s: %v",
					job.cand.sandboxID, job.cand.epoch, job.reason, err)
				mu.Lock()
				allOK = false
				mu.Unlock()
				return
			}
			log.G(context.Background()).Warnf(
				"ownership: reclaimed sandbox %s epoch=%d (reason=%s)",
				job.cand.sandboxID, job.cand.epoch, job.reason)
			ownershipReclaimedTotal.WithLabelValues(normalizeReclaimReason(job.reason)).Inc()
			mu.Lock()
			reclaimed = append(reclaimed, statusclient.ReclaimedItem{
				SandboxID:   job.cand.sandboxID,
				OwnerEpoch:  job.cand.epoch,
				Reason:      job.reason,
				VolumeEvent: events,
			})
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(reclaimed) == 0 || g.client == nil {
		return allOK
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := g.client.AckOwnership(ctx, g.hostID, reclaimed); err != nil &&
		!errors.Is(err, statusclient.ErrOwnershipUnsupported) {
		log.G(context.Background()).Warnf("ownership: ack %d reclaimed sandboxes: %v", len(reclaimed), err)
		allOK = false
	}
	return allOK
}

// revokeFromStatus reclaims a sandbox Master revoked in a status response.
// This is the partition-recovery path: the node never restarted, but its
// control-plane record is gone or owned elsewhere.
func (m *restartMgr) revokeFromStatus(ctx context.Context, rv statusclient.RevokedItem) *statusclient.ReclaimedItem {
	if m == nil || m.ownership == nil || rv.SandboxID == "" {
		return nil
	}
	g := m.ownership
	events, err := g.reclaimWithRetry(ctx, rv.SandboxID, rv.OwnerEpoch, rv.Reason)
	if err != nil {
		log.G(ctx).Warnf("ownership: status revoke %s epoch=%d reason=%s: %v",
			rv.SandboxID, rv.OwnerEpoch, rv.Reason, err)
		return nil
	}
	log.G(ctx).Warnf("ownership: reclaimed sandbox %s epoch=%d from status (reason=%s)",
		rv.SandboxID, rv.OwnerEpoch, rv.Reason)
	ownershipReclaimedTotal.WithLabelValues(normalizeReclaimReason(rv.Reason)).Inc()
	item := statusclient.ReclaimedItem{
		SandboxID:   rv.SandboxID,
		OwnerEpoch:  rv.OwnerEpoch,
		Reason:      rv.Reason,
		VolumeEvent: events,
	}
	ackCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := g.client.AckOwnership(ackCtx, g.hostID, []statusclient.ReclaimedItem{item}); err != nil &&
		!errors.Is(err, statusclient.ErrOwnershipUnsupported) {
		log.G(ctx).Warnf("ownership: status revoke ack %s: %v", rv.SandboxID, err)
		return &item
	}
	return nil
}

// normalizeReclaimReason keeps the label cardinality bounded: reasons come
// from the control plane, and an unexpected value must not mint a new series.
func normalizeReclaimReason(reason string) string {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "moved":
		return "moved"
	case "deleted":
		return "deleted"
	default:
		return "other"
	}
}

// reclaimRetryAttempts bounds one startup's reclaim attempts. A leftover row
// keeps its pending-reclaim entry, so the next boot retries rather than
// leaking the instance.
const reclaimRetryAttempts = 5

func (g *ownershipGate) reclaimWithRetry(ctx context.Context, sandboxID string, epoch int64, reason string) ([]workflow.VolumeRefEvent, error) {
	if g.reclaim == nil {
		return nil, nil
	}
	delay := 2 * time.Second
	var lastErr error
	for attempt := 0; attempt < reclaimRetryAttempts; attempt++ {
		events, err := g.reclaim(ctx, sandboxID, epoch, reason)
		if err == nil {
			return events, nil
		}
		lastErr = err
		log.G(ctx).Warnf("ownership: reclaim %s attempt %d/%d: %v",
			sandboxID, attempt+1, reclaimRetryAttempts, err)
		time.Sleep(delay)
		if delay < ownershipBackoffMax {
			delay *= 2
			if delay > ownershipBackoffMax {
				delay = ownershipBackoffMax
			}
		}
	}
	return nil, lastErr
}

// reclaimOwnedByAnother destroys a sandbox this node no longer owns. Disks are
// generation-scoped, so deleting them cannot touch the new owner; the epoch
// compare closes the race with a newer instance on this node.
func (s *service) reclaimOwnedByAnother(ctx context.Context, sandboxID string, epoch int64, reason string) ([]workflow.VolumeRefEvent, error) {
	if s == nil || s.cubeboxMgr == nil || s.engine == nil || sandboxID == "" {
		return nil, nil
	}
	unlock, err := s.sandboxLifecycleLocks.LockContext(ctx, sandboxID)
	if err != nil {
		return nil, fmt.Errorf("lock sandbox %s: %w", sandboxID, err)
	}
	defer unlock()

	cb, err := s.cubeboxMgr.cubeboxManger.Get(ctx, sandboxID)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not found") {
			return nil, nil
		}
		return nil, fmt.Errorf("load sandbox %s: %w", sandboxID, err)
	}
	if cb == nil {
		return nil, nil
	}
	if cb.OwnerEpoch != epoch {
		log.G(ctx).Infof(
			"ownership: skip reclaim of %s: local epoch %d != revoked epoch %d",
			sandboxID, cb.OwnerEpoch, epoch)
		return nil, nil
	}

	// A running instance that lost ownership must stop probing before its
	// network and disks go away.
	if s.restarts != nil {
		s.restarts.Stop(sandboxID)
	}

	// The store delete accepts only a row already marked deleted. A
	// control-plane reclaim must stamp the mark before destroying.
	requestID := utils.GenerateID()
	cb.Lock()
	if cb.UserMarkDeletedTime == nil {
		now := time.Now()
		cb.UserMarkDeletedTime = &now
	}
	cb.DeleteRequestID = requestID
	if err := s.cubeboxMgr.cubeboxManger.SyncByID(ctx, sandboxID); err != nil {
		log.G(ctx).Warnf("ownership: persist delete mark for %s: %v", sandboxID, err)
	}
	cb.Unlock()

	deadline := defaultDestroyDeadline
	if s.config != nil && s.config.destroyDeadline > 0 {
		deadline = s.config.destroyDeadline
	}
	ns := cb.Namespace
	if ns == "" {
		ns = namespaces.Default
	}
	base := namespaces.WithNamespace(ctx, ns)
	destroyCtx, cancel := context.WithTimeout(base, deadline)
	defer cancel()
	trace := restartRequestTrace(nil, sandboxID, s.engine.ID(), "Destroy")
	trace.Action = "Reclaim"
	trace.Caller = "ownership-gate"
	destroyCtx = CubeLog.WithRequestTrace(destroyCtx, trace)

	info := &workflow.DestroyContext{
		DestroyInfo: &cubebox.DestroyCubeSandboxRequest{
			RequestID: requestID,
			SandboxID: sandboxID,
			Annotations: map[string]string{
				constants.MasterAnnotationDesiredSandboxID: sandboxID,
			},
		},
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: sandboxID},
	}
	if err := s.engine.Destroy(destroyCtx, info); err != nil {
		return nil, err
	}
	return info.VolumeRefEvents, nil
}
