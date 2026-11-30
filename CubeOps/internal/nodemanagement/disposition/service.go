// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package disposition

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/config"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	nodesvc "github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/service"
)

// MasterActions is the CubeMaster surface the operator actions use.
type MasterActions interface {
	MasterReader
	NodeSandboxes(ctx context.Context, nodeID string) (json.RawMessage, error)
	EvacuateNode(ctx context.Context, nodeID string, body interface{}) (json.RawMessage, error)
	DestroyNodeSandboxes(ctx context.Context, nodeID string, body interface{}) (json.RawMessage, error)
	PurgeNode(ctx context.Context, nodeID string) (json.RawMessage, error)
	DeleteSandbox(ctx context.Context, body interface{}) (json.RawMessage, error)
}

var (
	ErrNodeNotFound       = errors.New("node is not registered")
	ErrHeartbeatNotStable = errors.New("node heartbeat is not stable yet")
	ErrOwnershipPending   = errors.New("node has not completed ownership reconciliation")
	ErrNotDown            = errors.New("node is not in cubelet_down state")
	ErrConfirmRequired    = errors.New("confirm_node_id must match the node id")
)

// dispositionStore is the minimal persistence surface Service uses. *Store
// implements it; tests can substitute an in-memory fake.
type dispositionStore interface {
	Get(ctx context.Context, nodeID string) (*Record, error)
	Put(ctx context.Context, rec *Record, prevVersion int64) (bool, error)
	Delete(ctx context.Context, nodeID string, prevVersion int64) (bool, error)
}

// Service implements the operator-facing disposition actions.
type Service struct {
	store dispositionStore
	nodes NodeView
	mc    MasterActions
	cfg   config.NodeDownWatcherConfig
}

func NewService(store *Store, nodes NodeView, mc MasterActions, cfg config.NodeDownWatcherConfig) *Service {
	return &Service{store: store, nodes: nodes, mc: mc, cfg: cfg}
}

func (s *Service) Get(ctx context.Context, nodeID string) (*Record, error) {
	return s.store.Get(ctx, nodeID)
}

// RecoveryCheck is the read-only preflight the panel renders.
type RecoveryCheck struct {
	NodeID              string   `json:"node_id"`
	HeartbeatFresh      bool     `json:"heartbeat_fresh"`
	HeartbeatAgeSeconds int64    `json:"heartbeat_age_seconds"`
	ReconcilingFor      string   `json:"reconciling_for,omitempty"`
	Stable              bool     `json:"stable"`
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
	rec, _ := s.store.Get(ctx, nodeID)
	out := &RecoveryCheck{NodeID: nodeID}
	out.HeartbeatAgeSeconds = int64(heartbeatAge(snap, time.Now()).Seconds())
	out.HeartbeatFresh = out.HeartbeatAgeSeconds <= int64(nodesvc.MetadataTimeout().Seconds())
	if out.HeartbeatFresh {
		out.Checks = append(out.Checks, "heartbeat_fresh")
	} else {
		out.Checks = append(out.Checks, "heartbeat_expired")
	}
	if rec != nil && rec.State == StateReconciling {
		stableFor := time.Since(rec.Since)
		out.ReconcilingFor = stableFor.Round(time.Second).String()
		out.Stable = stableFor >= recoverStableWindow
	} else {
		out.Stable = out.HeartbeatFresh
	}
	if out.Stable {
		out.Checks = append(out.Checks, "heartbeat_stable")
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
	out.Ready = out.HeartbeatFresh && out.Stable && (!out.OwnershipKnown || out.OwnershipReconciled)
	return out, nil
}

// RecoverOptions mirrors cubeopscli node recover.
type RecoverOptions struct {
	KeepExited bool
}

// persistDispositionAndLabel keeps the disposition row and the mirrored node
// label in sync; the label is updated only after the row write succeeds.
func persistDispositionAndLabel(ctx context.Context, st dispositionStore, nodes NodeView, rec *Record, prevVersion int64, operator string) (bool, error) {
	ok, err := st.Put(ctx, rec, prevVersion)
	if err != nil || !ok {
		return ok, err
	}
	if nodes != nil {
		if err := nodes.UpdateNodeLabels(ctx, rec.NodeID, map[string]string{LabelDisposition: rec.State}, operator); err != nil {
			return true, fmt.Errorf("mirror disposition label %s=%s: %w", rec.NodeID, rec.State, err)
		}
	}
	return true, nil
}

// clearDispositionAndLabel removes the persisted disposition row (if present)
// and clears the mirrored cube.ops/disposition label.
func clearDispositionAndLabel(ctx context.Context, st dispositionStore, nodes NodeView, rec *Record, operator string) error {
	if rec != nil {
		if _, err := st.Delete(ctx, rec.NodeID, rec.Version); err != nil {
			return err
		}
	}
	if nodes != nil {
		if err := nodes.DeleteNodeLabel(ctx, rec.NodeID, LabelDisposition, operator); err != nil {
			logging.G(ctx).Warnf("disposition: delete label %s: %v", rec.NodeID, err)
		}
	}
	return nil
}

// Recover clears the disposition and, unless KeepExited, deletes the node's
// Never-policy sandboxes that survived the outage.
func (s *Service) Recover(ctx context.Context, nodeID, operator string, opts RecoverOptions) (*RecoveryCheck, error) {
	check, err := s.RecoveryCheck(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if !check.HeartbeatFresh || !check.Stable {
		return check, ErrHeartbeatNotStable
	}
	if check.OwnershipKnown && !check.OwnershipReconciled {
		return check, ErrOwnershipPending
	}
	if !opts.KeepExited {
		s.destroyNeverSandboxes(ctx, nodeID)
	}
	if rec, _ := s.store.Get(ctx, nodeID); rec != nil {
		if err := clearDispositionAndLabel(ctx, s.store, s.nodes, rec, operator); err != nil {
			return check, err
		}
		if rec.IsolatedByWatcher {
			if _, err := s.nodes.SetNodeSchedulingDisabled(ctx, nodeID, false, operator, "node recovered"); err != nil {
				return check, err
			}
		}
	} else if s.nodes != nil {
		_ = s.nodes.DeleteNodeLabel(ctx, nodeID, LabelDisposition, operator)
	}
	postEventBestEffort(ctx, s.mc, nodeID, "", EventDispositionOK, "info", map[string]any{"operator": operator, "keep_exited": opts.KeepExited})
	return check, nil
}

func (s *Service) destroyNeverSandboxes(ctx context.Context, nodeID string) {
	if s.mc == nil {
		return
	}
	raw, err := s.mc.NodeSandboxes(ctx, nodeID)
	if err != nil {
		return
	}
	var plan struct {
		Sandboxes []struct {
			SandboxID string `json:"sandbox_id"`
			Group     string `json:"group"`
		} `json:"sandboxes"`
	}
	if json.Unmarshal(raw, &plan) != nil {
		return
	}
	for _, sb := range plan.Sandboxes {
		if sb.Group != "no_restart" || sb.SandboxID == "" {
			continue
		}
		_, _ = s.mc.DeleteSandbox(ctx, map[string]any{
			"sandbox_id":  sb.SandboxID,
			"kill_reason": "node_lost",
		})
	}
}

// MarkDown promotes a cubelet_down node to down once the operator confirms the
// node's sandboxes should be handled via control-plane destroy or evacuation.
// Calling it on a node that is already down is idempotent.
func (s *Service) MarkDown(ctx context.Context, nodeID, operator string) (*Record, error) {
	rec, err := s.store.Get(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if rec == nil || !markDownAllowed(rec.State) {
		return rec, ErrNotDown
	}
	next := *rec
	next.State = StateDown
	if _, err := persistDispositionAndLabel(ctx, s.store, s.nodes, &next, rec.Version, operator); err != nil {
		return nil, err
	}
	s.audit(ctx, nodeID, model.OpMarkDown, operator, "from="+rec.State)
	return &next, nil
}

// markDownAllowed reports the states an operator may confirm as down.
func markDownAllowed(state string) bool {
	return state == StateCubeletDown || state == StateDown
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
	postEventBestEffort(ctx, s.mc, nodeID, "", EventSandboxesKilled, "info", map[string]any{
		"operator":  operator,
		"succeeded": result.Succeeded,
		"failed":    result.Failed,
		"groups":    groups,
	})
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
// off. The node stays in down state afterwards until it recovers or is deleted.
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
	rec, _ := s.store.Get(ctx, nodeID)
	next := &Record{NodeID: nodeID, State: StateDown, Since: time.Now()}
	if rec != nil {
		cp := *rec
		next = &cp
		next.State = StateDown
		if rec.State != StateDown {
			next.Since = time.Now()
		}
	}
	if _, err := persistDispositionAndLabel(ctx, s.store, s.nodes, next, versionOf(rec), operator); err != nil {
		return raw, err
	}
	var summary struct {
		Succeeded int `json:"succeeded"`
		Failed    int `json:"failed"`
		Skipped   int `json:"skipped"`
	}
	_ = json.Unmarshal(raw, &summary)
	postEventBestEffort(ctx, s.mc, nodeID, next.IncidentID, EventEvacuationDone, "info", map[string]any{
		"operator":  operator,
		"succeeded": summary.Succeeded,
		"failed":    summary.Failed,
		"skipped":   summary.Skipped,
	})
	return raw, nil
}

func versionOf(rec *Record) int64 {
	if rec == nil {
		return -1
	}
	return rec.Version
}

// OnNodeDeleted runs before CubeOps removes a node's metadata. A down node is
// purged through CubeMaster so pending reclaim rows and volume references do
// not outlive the node record. Healthy nodes need nothing here.
func (s *Service) OnNodeDeleted(ctx context.Context, nodeID string) error {
	rec, err := s.store.Get(ctx, nodeID)
	if err != nil {
		return err
	}
	if rec == nil || rec.State != StateDown {
		return nil
	}
	_, err = s.Purge(ctx, nodeID, "node-delete")
	return err
}

// Purge releases the node's remaining reclaim rows through CubeMaster.
func (s *Service) Purge(ctx context.Context, nodeID, operator string) (json.RawMessage, error) {
	if s.mc == nil {
		return nil, errors.New("cubemaster client is not configured")
	}
	raw, err := s.mc.PurgeNode(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if rec, _ := s.store.Get(ctx, nodeID); rec != nil {
		_ = clearDispositionAndLabel(ctx, s.store, s.nodes, rec, operator)
	} else if s.nodes != nil {
		_ = s.nodes.DeleteNodeLabel(ctx, nodeID, LabelDisposition, operator)
	}
	s.audit(ctx, nodeID, model.OpPurge, operator, "released pending reclaim rows and volume references")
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
