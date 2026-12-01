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
	PurgeNode(ctx context.Context, nodeID string, force bool) (json.RawMessage, error)
	DeleteSandbox(ctx context.Context, body interface{}) (json.RawMessage, error)
}

var (
	ErrNodeNotFound       = errors.New("node is not registered")
	ErrHeartbeatNotStable = errors.New("node heartbeat is not stable yet")
	ErrOwnershipPending   = errors.New("node has not completed ownership reconciliation")
	ErrNotDown            = errors.New("node is not in cubelet_down state")
	ErrNotRecovering      = errors.New("node is not reconciling; recovery requires a returned node that has stabilized")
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
	// Cleanup is populated by Recover with the per-sandbox cleanup outcome.
	// It is omitted from the read-only RecoveryCheck response.
	Cleanup *NeverCleanup `json:"cleanup,omitempty"`
}

// SandboxCleanupResult is one no_restart sandbox's recovery-cleanup outcome.
type SandboxCleanupResult struct {
	SandboxID    string `json:"sandbox_id"`
	RestartState string `json:"restart_state,omitempty"`
	Status       string `json:"status"` // deleted | skipped | failed
	Reason       string `json:"reason,omitempty"`
}

// NeverCleanup summarizes the no_restart cleanup performed by Recover.
type NeverCleanup struct {
	Deleted int                    `json:"deleted"`
	Skipped int                    `json:"skipped"`
	Failed  int                    `json:"failed"`
	Results []SandboxCleanupResult `json:"results,omitempty"`
}

// restartStateRunning is Cubelet's "Running" restart state. no_restart
// sandboxes in this state are skipped unless RecoverOptions.Force is set:
// deleting a live workload implicitly is too destructive for the default.
const restartStateRunning = "Running"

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
	// A fresh heartbeat alone is not stability: only the reconciling window
	// proves the node has stayed up long enough for ownership reconciliation to
	// settle. A down/cubelet_down row with a just-returned heartbeat is still
	// waiting for the watcher to promote it to reconciling.
	if rec != nil && rec.State == StateReconciling {
		stableFor := time.Since(rec.Since)
		out.ReconcilingFor = stableFor.Round(time.Second).String()
		out.Stable = stableFor >= recoverStableWindow
	} else {
		out.Stable = false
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
	// KeepExited leaves every no_restart sandbox in place.
	KeepExited bool
	// Force also deletes no_restart sandboxes whose restart state is Running.
	// The default skips them because recovering a node should not implicitly
	// destroy a live workload that survived the outage.
	Force bool
}

// persistDispositionAndLabel keeps the disposition row and the mirrored node
// label in sync; the label is updated only after the row write succeeds.
func persistDispositionAndLabel(ctx context.Context, st dispositionStore, nodes NodeView, rec *Record, prevVersion int64, operator string) (bool, error) {
	ok, err := st.Put(ctx, rec, prevVersion)
	if err != nil || !ok {
		return ok, err
	}
	if nodes != nil {
		if err := nodes.UpdateControlPlaneLabel(ctx, rec.NodeID, LabelDisposition, rec.State, operator); err != nil {
			return true, fmt.Errorf("mirror disposition label %s=%s: %w", rec.NodeID, rec.State, err)
		}
	}
	return true, nil
}

// clearDispositionAndLabel removes the persisted disposition row (if present)
// and clears the mirrored cube.ops/disposition label. For recovery the label is
// cleared before the row so CubeMaster stops treating the node as lost before
// any sandbox delete is issued; the second clear closes the tick race where a
// watcher that read the row just before it was deleted re-mirrors the label.
func clearDispositionAndLabel(ctx context.Context, st dispositionStore, nodes NodeView, rec *Record, operator string) error {
	if rec == nil {
		return nil
	}
	if nodes != nil {
		if err := nodes.UpdateControlPlaneLabel(ctx, rec.NodeID, LabelDisposition, "", operator); err != nil {
			return fmt.Errorf("clear disposition label %s: %w", rec.NodeID, err)
		}
	}
	ok, err := st.Delete(ctx, rec.NodeID, rec.Version)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("disposition row for %s changed concurrently; retry", rec.NodeID)
	}
	if nodes != nil {
		if err := nodes.UpdateControlPlaneLabel(ctx, rec.NodeID, LabelDisposition, "", operator); err != nil {
			return fmt.Errorf("clear disposition label %s: %w", rec.NodeID, err)
		}
	}
	return nil
}

// Recover clears the disposition of a returned, stabilized node and, unless
// KeepExited, deletes the node's no_restart sandboxes that survived the outage.
// It refuses to delete anything unless the node is in the reconciling state,
// has a fresh heartbeat, has been reconciling for the stable window, and has
// completed ownership reconciliation (when the Cubelet reports the condition).
func (s *Service) Recover(ctx context.Context, nodeID, operator string, opts RecoverOptions) (*RecoveryCheck, error) {
	check, err := s.RecoveryCheck(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	rec, err := s.store.Get(ctx, nodeID)
	if err != nil {
		return check, err
	}
	if rec == nil || rec.State != StateReconciling {
		return check, ErrNotRecovering
	}
	if !check.HeartbeatFresh || !check.Stable {
		return check, ErrHeartbeatNotStable
	}
	if check.OwnershipKnown && !check.OwnershipReconciled {
		return check, ErrOwnershipPending
	}

	// Clear the orchestration/authorization state first. CubeMaster reads the
	// mirrored label, so once it is gone the cleanup deletes below take the
	// normal reachable-node path instead of the node-lost branch.
	if err := clearDispositionAndLabel(ctx, s.store, s.nodes, rec, operator); err != nil {
		return check, err
	}

	var cleanupErr error
	if !opts.KeepExited {
		cleanup, err := s.destroyNeverSandboxes(ctx, nodeID, opts.Force)
		check.Cleanup = &cleanup
		cleanupErr = err
	}

	// Un-isolate only when the watcher isolated the node. An operator-managed
	// isolation is not ours to undo.
	if rec.IsolatedByWatcher && s.nodes != nil {
		if _, err := s.nodes.SetNodeSchedulingDisabled(ctx, nodeID, false, operator, "node recovered"); err != nil {
			return check, err
		}
	}
	postEventBestEffort(ctx, s.mc, nodeID, "", EventDispositionOK, "info", map[string]any{
		"operator":    operator,
		"keep_exited": opts.KeepExited,
		"force":       opts.Force,
	})
	return check, cleanupErr
}

// destroyNeverSandboxes synchronously deletes the node's no_restart sandboxes
// from CubeMaster's inventory. Dependence on the control-plane inventory (not
// the node) makes the result deterministic. Running sandboxes are skipped
// unless force is set, and per-sandbox failures are collected rather than
// swallowed.
func (s *Service) destroyNeverSandboxes(ctx context.Context, nodeID string, force bool) (NeverCleanup, error) {
	var out NeverCleanup
	if s.mc == nil {
		return out, errors.New("cubemaster client is not configured")
	}
	raw, err := s.mc.NodeSandboxes(ctx, nodeID)
	if err != nil {
		return out, fmt.Errorf("list node sandboxes: %w", err)
	}
	var plan struct {
		Sandboxes []struct {
			SandboxID    string `json:"sandbox_id"`
			Group        string `json:"group"`
			RestartState string `json:"restart_state"`
		} `json:"sandboxes"`
	}
	if err := json.Unmarshal(raw, &plan); err != nil {
		return out, fmt.Errorf("decode node sandboxes: %w", err)
	}
	var failures []error
	for _, sb := range plan.Sandboxes {
		if sb.Group != "no_restart" || sb.SandboxID == "" {
			continue
		}
		result := SandboxCleanupResult{SandboxID: sb.SandboxID, RestartState: sb.RestartState}
		if sb.RestartState == restartStateRunning && !force {
			result.Status = "skipped"
			result.Reason = "running_no_restart (pass force=true to delete)"
			out.Skipped++
			out.Results = append(out.Results, result)
			continue
		}
		if _, err := s.mc.DeleteSandbox(ctx, map[string]any{
			"sandbox_id":  sb.SandboxID,
			"kill_reason": "node_recovered",
			"sync":        true,
		}); err != nil {
			result.Status = "failed"
			result.Reason = err.Error()
			out.Failed++
			out.Results = append(out.Results, result)
			failures = append(failures, fmt.Errorf("delete sandbox %s: %w", sb.SandboxID, err))
			continue
		}
		result.Status = "deleted"
		out.Deleted++
		out.Results = append(out.Results, result)
	}
	return out, errors.Join(failures...)
}

// MarkDown promotes a cubelet_down node to down once the operator confirms the
// node's sandboxes should be handled via control-plane destroy or evacuation.
// Calling it on a node that is already down is idempotent.
//
// force is the operator override for the mass-unreachable guard: it creates a
// down row even when no disposition row exists and overrides any non-down
// state. CubeMaster still requires the mirrored label, which force writes, so
// destructive paths remain gated on an explicit operator decision.
func (s *Service) MarkDown(ctx context.Context, nodeID, operator string, force bool) (*Record, error) {
	rec, err := s.store.Get(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		if !force {
			return nil, ErrNotDown
		}
		if _, err := s.findNode(ctx, nodeID); err != nil {
			return nil, err
		}
		next := &Record{
			NodeID:     nodeID,
			State:      StateDown,
			Since:      time.Now(),
			IncidentID: incidentID(nodeID, time.Now()),
		}
		if _, err := persistDispositionAndLabel(ctx, s.store, s.nodes, next, -1, operator); err != nil {
			return nil, err
		}
		s.audit(ctx, nodeID, model.OpMarkDown, operator, "from=absent force=true")
		return next, nil
	}
	if !force && !markDownAllowed(rec.State) {
		return rec, ErrNotDown
	}
	next := *rec
	next.State = StateDown
	if rec.State != StateDown {
		next.Since = time.Now()
	}
	if _, err := persistDispositionAndLabel(ctx, s.store, s.nodes, &next, rec.Version, operator); err != nil {
		return nil, err
	}
	detail := "from=" + rec.State
	if force {
		detail += " force=true"
	}
	s.audit(ctx, nodeID, model.OpMarkDown, operator, detail)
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

// OnNodeDeleted runs before CubeOps removes a node's metadata. The node is
// always purged through CubeMaster so pending reclaim rows and volume
// references cannot outlive the node record: a disposition row may exist
// (down/reconciling) or a force-deleted node may still own reclaim rows
// without one. force is used unless the node is in the plain "down" state,
// where CubeMaster can already treat it as known-lost. A purge failure is
// returned so the delete is aborted instead of silently leaking rows.
func (s *Service) OnNodeDeleted(ctx context.Context, nodeID string) error {
	rec, err := s.store.Get(ctx, nodeID)
	if err != nil {
		return err
	}
	force := rec == nil || rec.State != StateDown
	_, err = s.Purge(ctx, nodeID, "node-delete", force)
	return err
}

// Purge releases the node's remaining reclaim rows through CubeMaster. force
// lets the caller clear rows for a node CubeMaster does not currently see as
// down/lost (for example a reconciling or already-unregistered node).
func (s *Service) Purge(ctx context.Context, nodeID, operator string, force bool) (json.RawMessage, error) {
	if s.mc == nil {
		return nil, errors.New("cubemaster client is not configured")
	}
	raw, err := s.mc.PurgeNode(ctx, nodeID, force)
	if err != nil {
		return nil, err
	}
	rec, err := s.store.Get(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if rec != nil {
		if err := clearDispositionAndLabel(ctx, s.store, s.nodes, rec, operator); err != nil {
			return nil, err
		}
	} else if s.nodes != nil {
		if err := s.nodes.UpdateControlPlaneLabel(ctx, nodeID, LabelDisposition, "", operator); err != nil {
			return nil, err
		}
	}
	s.audit(ctx, nodeID, model.OpPurge, operator, fmt.Sprintf("force=%t released pending reclaim rows and volume references", force))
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
