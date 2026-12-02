// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/store"
)

// Two-state node disposition. The only persisted state is the
// cube.ops/disposition label.
const (
	DispositionStateDown    = "down"
	DispositionStateHealthy = "healthy"
)

var (
	ErrNodeHealthy                    = errors.New("node heartbeat is fresh; stop its cubelet or wait for the heartbeat to expire before marking it down")
	ErrHeartbeatNotFresh              = errors.New("node heartbeat is not fresh")
	ErrNotDown                        = errors.New("node is not marked down")
	ErrConfirmRequired                = errors.New("confirm_node_id must match the node id")
	ErrMasterDispositionNotConfigured = errors.New("cubemaster client is not configured")
)

// MasterDispositionClient is the CubeMaster surface the disposition actions use.
type MasterDispositionClient interface {
	EvacuateNode(ctx context.Context, nodeID string, body interface{}) (json.RawMessage, error)
	DestroyNodeSandboxes(ctx context.Context, nodeID string, body interface{}) (json.RawMessage, error)
}

// NodeDispositionState is what the CLI and Web UI render after mark-down or
// recovery.
type NodeDispositionState struct {
	NodeID string `json:"node_id"`
	State  string `json:"state"`
}

// EvacuateNodeOptions previews an evacuation (DryRun) or executes it. Execution
// requires ConfirmNodeID == nodeID.
type EvacuateNodeOptions struct {
	ConfirmNodeID string
	SandboxIDs    []string
	DryRun        bool
}

func (svc *NodeService) SetMasterDispositionClient(c MasterDispositionClient) {
	svc.masterDisp = c
}

// MarkNodeDown labels the node down so CubeMaster handles its sandboxes
// through the control plane. Scheduling is disabled at the same time; marking
// a node that is already down is idempotent.
func (svc *NodeService) MarkNodeDown(ctx context.Context, nodeID, operator string) (*NodeDispositionState, error) {
	snap, err := svc.dispositionNode(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	alreadyDown := strings.EqualFold(strings.TrimSpace(snap.Labels[model.LabelDisposition]), DispositionStateDown)
	// A live node can still be contacted, so marking it down would let the
	// control plane and the node both act on the same sandboxes.
	if !alreadyDown && dispositionHeartbeatAge(snap, time.Now()) <= MetadataTimeout() {
		return nil, ErrNodeHealthy
	}
	// Cordon first: if the label write then fails, the node is isolated but
	// never advertised as down while the scheduler may still pick it.
	if !snap.SchedulingDisabled {
		if _, err := svc.SetNodeSchedulingDisabled(ctx, nodeID, true, operator, "marked down"); err != nil {
			return nil, err
		}
	}
	if err := svc.UpdateControlPlaneLabel(ctx, nodeID, model.LabelDisposition, DispositionStateDown); err != nil {
		return nil, err
	}
	svc.recordDispositionOperation(ctx, nodeID, model.OpMarkDown, operator, "state=down")
	return &NodeDispositionState{NodeID: nodeID, State: DispositionStateDown}, nil
}

// RecoverNode clears the down label of a healthy returned node. It deletes
// nothing and leaves scheduling untouched.
func (svc *NodeService) RecoverNode(ctx context.Context, nodeID, operator string) (*NodeDispositionState, error) {
	snap, err := svc.dispositionNode(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(strings.TrimSpace(snap.Labels[model.LabelDisposition]), DispositionStateDown) {
		return nil, ErrNotDown
	}
	if dispositionHeartbeatAge(snap, time.Now()) > MetadataTimeout() {
		return nil, ErrHeartbeatNotFresh
	}
	if err := svc.UpdateControlPlaneLabel(ctx, nodeID, model.LabelDisposition, ""); err != nil {
		return nil, err
	}
	svc.recordDispositionOperation(ctx, nodeID, model.OpRecover, operator, "state=healthy")
	return &NodeDispositionState{NodeID: nodeID, State: DispositionStateHealthy}, nil
}

// DestroyNodeSandboxes forwards a batch node-lost destroy to CubeMaster.
func (svc *NodeService) DestroyNodeSandboxes(ctx context.Context, nodeID, operator string, ids []string) (json.RawMessage, error) {
	if svc.masterDisp == nil {
		return nil, ErrMasterDispositionNotConfigured
	}
	raw, err := svc.masterDisp.DestroyNodeSandboxes(ctx, nodeID, map[string]any{
		"sandbox_ids": ids,
	})
	if err != nil {
		return nil, err
	}
	var result struct {
		Succeeded int `json:"succeeded"`
		Failed    int `json:"failed"`
	}
	_ = json.Unmarshal(raw, &result)
	svc.recordDispositionOperation(ctx, nodeID, model.OpDestroySandboxes, operator,
		fmt.Sprintf("sandbox_ids=%s succeeded=%d failed=%d",
			strings.Join(ids, ","), result.Succeeded, result.Failed))
	return raw, nil
}

// EvacuateNode runs a cross-node rebuild after the operator confirms the host
// is off. The node stays marked down afterwards until it recovers.
func (svc *NodeService) EvacuateNode(ctx context.Context, nodeID, operator string, opts EvacuateNodeOptions) (json.RawMessage, error) {
	if svc.masterDisp == nil {
		return nil, ErrMasterDispositionNotConfigured
	}
	if !opts.DryRun && opts.ConfirmNodeID != nodeID {
		return nil, ErrConfirmRequired
	}
	raw, err := svc.masterDisp.EvacuateNode(ctx, nodeID, map[string]any{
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
	svc.recordDispositionOperation(ctx, nodeID, model.OpEvacuate, operator,
		fmt.Sprintf("succeeded=%d failed=%d skipped=%d", summary.Succeeded, summary.Failed, summary.Skipped))
	return raw, nil
}

func (svc *NodeService) dispositionNode(ctx context.Context, nodeID string) (*model.NodeSnapshot, error) {
	snap, err := svc.GetNode(ctx, nodeID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrNodeNotFound, nodeID)
		}
		return nil, err
	}
	return snap, nil
}

// recordDispositionOperation is best-effort: the action already happened, and
// failing it afterwards would misreport the outcome.
func (svc *NodeService) recordDispositionOperation(ctx context.Context, nodeID, op, operator, detail string) {
	if err := svc.recordOperation(ctx, nodeID, op, operator, detail); err != nil {
		logging.G(ctx).Warnf("nodemgmt: disposition record %s for %s: %v", op, nodeID, err)
	}
}

// dispositionHeartbeatAge is how long ago the node last reported. A node that
// never reported counts as infinitely stale.
func dispositionHeartbeatAge(n *model.NodeSnapshot, now time.Time) time.Duration {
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
