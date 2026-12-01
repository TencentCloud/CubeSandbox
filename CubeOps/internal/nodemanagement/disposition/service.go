// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package disposition owns the operator-facing node failure workflow: mark a
// node down, plan/run an evacuation, destroy the sandboxes left behind, and
// recover the node. The only persisted state is the mirrored
// cube.ops/disposition node label; there is no watcher and no database table.
package disposition

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	nodesvc "github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
)

// LabelDisposition mirrors StateDown onto the node so CubeMaster stops
// calling the node for destructive operations.
const LabelDisposition = model.LabelDisposition

// StateDown is the only disposition this service writes.
const StateDown = "down"

// MasterActions is the CubeMaster surface the operator actions use.
type MasterActions interface {
	EvacuateNode(ctx context.Context, nodeID string, body interface{}) (json.RawMessage, error)
	DestroyNodeSandboxes(ctx context.Context, nodeID string, body interface{}) (json.RawMessage, error)
}

// NodeView is the CubeOps node inventory surface the service needs.
type NodeView interface {
	ListNodes(ctx context.Context) ([]*model.NodeSnapshot, error)
	UpdateControlPlaneLabel(ctx context.Context, nodeID, key, value, operator string) error
	SetNodeSchedulingDisabled(ctx context.Context, nodeID string, disabled bool, operator, detail string) (*model.NodeSnapshot, error)
	RecordOperation(ctx context.Context, nodeID, opType, operator, detail string) error
}

var (
	ErrNodeNotFound      = errors.New("node is not registered")
	ErrNodeHealthy       = errors.New("node heartbeat is fresh; stop its cubelet or wait for the heartbeat to expire before marking it down")
	ErrHeartbeatNotFresh = errors.New("node heartbeat is not fresh")
	ErrOwnershipPending  = errors.New("node has not completed ownership reconciliation")
	ErrNotDown           = errors.New("node is not marked down")
	ErrConfirmRequired   = errors.New("confirm_node_id must match the node id")
)

// Service implements the operator-facing disposition actions.
type Service struct {
	nodes NodeView
	mc    MasterActions
}

func NewService(nodes NodeView, mc MasterActions) *Service {
	return &Service{nodes: nodes, mc: mc}
}

// RecoveryCheck is the read-only preflight the panel renders. A node is ready
// for recovery once its heartbeat is fresh and, when the Cubelet reports the
// condition, its ownership reconciliation is complete.
type RecoveryCheck struct {
	NodeID              string   `json:"node_id"`
	Disposition         string   `json:"disposition"`
	HeartbeatFresh      bool     `json:"heartbeat_fresh"`
	HeartbeatAgeSeconds int64    `json:"heartbeat_age_seconds"`
	OwnershipKnown      bool     `json:"ownership_known"`
	OwnershipReconciled bool     `json:"ownership_reconciled"`
	Ready               bool     `json:"ready"`
	Checks              []string `json:"checks"`
}

func (s *Service) RecoveryCheck(ctx context.Context, nodeID string) (*RecoveryCheck, error) {
	snap, err := s.findNode(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	out := &RecoveryCheck{
		NodeID:      nodeID,
		Disposition: strings.TrimSpace(snap.Labels[LabelDisposition]),
	}
	age := heartbeatAge(snap, time.Now())
	out.HeartbeatAgeSeconds = int64(age.Seconds())
	out.HeartbeatFresh = age <= nodesvc.MetadataTimeout()
	if out.HeartbeatFresh {
		out.Checks = append(out.Checks, "heartbeat_fresh")
	} else {
		out.Checks = append(out.Checks, "heartbeat_expired")
	}
	for _, c := range snap.Conditions {
		if c.Type == "OwnershipReconciled" {
			out.OwnershipKnown = true
			out.OwnershipReconciled = c.Status == "True"
		}
	}
	if !out.OwnershipKnown {
		// An old Cubelet does not report the condition. Do not block; warn.
		out.Checks = append(out.Checks, "ownership_condition_missing")
	} else if out.OwnershipReconciled {
		out.Checks = append(out.Checks, "ownership_reconciled")
	} else {
		out.Checks = append(out.Checks, "ownership_pending")
	}
	out.Ready = out.HeartbeatFresh && (!out.OwnershipKnown || out.OwnershipReconciled)
	return out, nil
}

// MarkDownResult is what the CLI and Web UI render after marking a node down.
type MarkDownResult struct {
	NodeID string `json:"node_id"`
	State  string `json:"state"`
}

// MarkDown labels the node down so CubeMaster handles its sandboxes through
// the control plane. Scheduling is disabled at the same time; marking a node
// that is already down is idempotent.
func (s *Service) MarkDown(ctx context.Context, nodeID, operator string) (*MarkDownResult, error) {
	snap, err := s.findNode(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	alreadyDown := strings.EqualFold(strings.TrimSpace(snap.Labels[LabelDisposition]), StateDown)
	// A live node can still be contacted, so marking it down would let the
	// control plane and the node both act on the same sandboxes.
	if !alreadyDown && heartbeatAge(snap, time.Now()) <= nodesvc.MetadataTimeout() {
		return nil, ErrNodeHealthy
	}
	// Cordon first: if the label write then fails, the node is isolated but
	// never advertised as down while the scheduler may still pick it.
	if !snap.SchedulingDisabled {
		if _, err := s.nodes.SetNodeSchedulingDisabled(ctx, nodeID, true, operator, "marked down"); err != nil {
			return nil, err
		}
	}
	if err := s.nodes.UpdateControlPlaneLabel(ctx, nodeID, LabelDisposition, StateDown, operator); err != nil {
		return nil, err
	}
	s.audit(ctx, nodeID, model.OpMarkDown, operator, "state=down")
	return &MarkDownResult{NodeID: nodeID, State: StateDown}, nil
}

// Recover clears the down label of a returned node once its heartbeat is fresh
// and ownership reconciliation is complete. It deletes nothing and does not
// re-enable scheduling.
func (s *Service) Recover(ctx context.Context, nodeID, operator string) (*RecoveryCheck, error) {
	check, err := s.RecoveryCheck(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if check.Disposition != StateDown {
		return check, ErrNotDown
	}
	if !check.HeartbeatFresh {
		return check, ErrHeartbeatNotFresh
	}
	if check.OwnershipKnown && !check.OwnershipReconciled {
		return check, ErrOwnershipPending
	}
	if err := s.nodes.UpdateControlPlaneLabel(ctx, nodeID, LabelDisposition, "", operator); err != nil {
		return check, err
	}
	s.audit(ctx, nodeID, model.OpRecover, operator, "state=healthy")
	check.Disposition = ""
	return check, nil
}

// DestroySandboxes forwards a batch node-lost destroy to CubeMaster.
func (s *Service) DestroySandboxes(ctx context.Context, nodeID, operator string, groups, ids []string) (json.RawMessage, error) {
	if s.mc == nil {
		return nil, errors.New("cubemaster client is not configured")
	}
	raw, err := s.mc.DestroyNodeSandboxes(ctx, nodeID, map[string]any{
		"sandbox_ids": ids,
		"groups":      groups,
	})
	if err != nil {
		return nil, err
	}
	var result struct {
		Succeeded int `json:"succeeded"`
		Failed    int `json:"failed"`
	}
	_ = json.Unmarshal(raw, &result)
	s.audit(ctx, nodeID, model.OpDestroySandboxes, operator,
		fmt.Sprintf("groups=%s sandbox_ids=%s succeeded=%d failed=%d",
			strings.Join(groups, ","), strings.Join(ids, ","), result.Succeeded, result.Failed))
	return raw, nil
}

// Plan returns the evacuation preview.
func (s *Service) Plan(ctx context.Context, nodeID string) (json.RawMessage, error) {
	if s.mc == nil {
		return nil, errors.New("cubemaster client is not configured")
	}
	return s.mc.EvacuateNode(ctx, nodeID, map[string]any{"dry_run": true})
}

// EvacuateOptions is the operator's confirmed evacuation request.
type EvacuateOptions struct {
	ConfirmNodeID string
	SandboxIDs    []string
	DryRun        bool
}

// Evacuate runs a cross-node rebuild after the operator confirms the host is
// off. The node stays marked down afterwards until it recovers.
func (s *Service) Evacuate(ctx context.Context, nodeID, operator string, opts EvacuateOptions) (json.RawMessage, error) {
	if s.mc == nil {
		return nil, errors.New("cubemaster client is not configured")
	}
	if !opts.DryRun && opts.ConfirmNodeID != nodeID {
		return nil, ErrConfirmRequired
	}
	raw, err := s.mc.EvacuateNode(ctx, nodeID, map[string]any{
		"dry_run":     opts.DryRun,
		"sandbox_ids": opts.SandboxIDs,
	})
	if err != nil {
		return nil, err
	}
	if opts.DryRun {
		return raw, nil
	}
	var summary struct {
		Succeeded int `json:"succeeded"`
		Failed    int `json:"failed"`
		Skipped   int `json:"skipped"`
	}
	_ = json.Unmarshal(raw, &summary)
	s.audit(ctx, nodeID, model.OpEvacuate, operator,
		fmt.Sprintf("succeeded=%d failed=%d skipped=%d", summary.Succeeded, summary.Failed, summary.Skipped))
	return raw, nil
}

// audit records an operator action in the node operation log. It is
// best-effort: the action already happened, and failing it afterwards would
// misreport the outcome.
func (s *Service) audit(ctx context.Context, nodeID, op, operator, detail string) {
	if s.nodes == nil {
		return
	}
	if err := s.nodes.RecordOperation(ctx, nodeID, op, operator, detail); err != nil {
		logging.G(ctx).Warnf("disposition: record %s for %s: %v", op, nodeID, err)
	}
}

func (s *Service) findNode(ctx context.Context, nodeID string) (*model.NodeSnapshot, error) {
	nodes, err := s.nodes.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		if n != nil && n.NodeID == nodeID {
			return n, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrNodeNotFound, nodeID)
}

// heartbeatAge is how long ago the node last reported. A node that never
// reported counts as infinitely stale.
func heartbeatAge(n *model.NodeSnapshot, now time.Time) time.Duration {
	hb := n.HeartbeatReceivedAt
	if hb.IsZero() {
		hb = n.HeartbeatTime
	}
	if hb.IsZero() {
		return 24 * time.Hour
	}
	age := now.Sub(hb)
	if age < 0 {
		return 0
	}
	return age
}
