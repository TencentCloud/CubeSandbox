// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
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

// ownershipCandidate is one sandbox found at startup whose owner this node
// has to confirm before it may keep running or restart it.
type ownershipCandidate struct {
	sandboxID  string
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
	reclaim func(ctx context.Context, sandboxID string) error
}

// reconcileOwnership runs the gate in the background. cands may be empty, in
// which case there is nothing to ask CubeMaster about.
func (m *restartMgr) reconcileOwnership(cands []ownershipCandidate) {
	gate := m.ownership
	if gate == nil || gate.client == nil || !config.StatusReportEnabled() {
		// Without a usable gate the node keeps the historical behaviour:
		// restart what the local store says should restart.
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
		g.apply(cands, verdicts)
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
		ids := make([]string, 0, end-start)
		for _, c := range cands[start:end] {
			ids = append(ids, c.sandboxID)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		rsp, err := g.client.CheckOwnership(ctx, g.hostID, ids)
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

// apply reclaims revoked copies and restarts dead owned ones. A failed
// reclaim is logged and retried at the next boot.
func (g *ownershipGate) apply(cands []ownershipCandidate, verdicts map[string]statusclient.OwnershipVerdict) {
	for _, c := range cands {
		v := verdicts[c.sandboxID]
		if strings.EqualFold(strings.TrimSpace(v.Verdict), statusclient.VerdictRevoked) {
			if g.reclaim == nil {
				continue
			}
			if err := g.reclaim(context.Background(), c.sandboxID); err != nil {
				log.G(context.Background()).Warnf(
					"ownership: reclaim %s reason=%s: %v", c.sandboxID, v.Reason, err)
				continue
			}
			log.G(context.Background()).Warnf(
				"ownership: reclaimed sandbox %s reason=%s", c.sandboxID, v.Reason)
			continue
		}
		// Owned: a dead sandbox is restarted; a live one keeps its probe.
		if c.dead && g.restart != nil {
			g.restart(c)
		}
	}
}

// reclaimOwnedByAnother destroys a sandbox this node no longer owns.
func (s *service) reclaimOwnedByAnother(ctx context.Context, sandboxID string) error {
	if s == nil || s.cubeboxMgr == nil || s.engine == nil || sandboxID == "" {
		return nil
	}
	unlock, err := s.sandboxLifecycleLocks.LockContext(ctx, sandboxID)
	if err != nil {
		return fmt.Errorf("lock sandbox %s: %w", sandboxID, err)
	}
	defer unlock()

	cb, err := s.cubeboxMgr.cubeboxManger.Get(ctx, sandboxID)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not found") {
			return nil
		}
		return fmt.Errorf("load sandbox %s: %w", sandboxID, err)
	}
	if cb == nil {
		return nil
	}

	// A running instance that lost ownership must stop probing before its
	// network and disks go away.
	if s.restarts != nil {
		s.restarts.Stop(sandboxID)
	}
	if s.idle != nil {
		s.idle.Disarm(cb)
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
	return s.engine.Destroy(destroyCtx, info)
}
