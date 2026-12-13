// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/store"
	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
)

var (
	ErrGlobalEgressValidation       = errors.New("invalid global egress policy")
	ErrGlobalEgressRevisionConflict = errors.New("global egress policy revision conflict")
)

const globalEgressCASRetries = 3

// BootstrapClusterGlobalEgressPolicy ensures the singleton cluster global
// egress policy row exists at CubeOps startup.
//
// Upgrade safety rules:
//   - Fresh install (row missing): inserts the configured bootstrap policy
//     (or RFC 6890 defaults if unconfigured) with source="bootstrap", revision=1.
//   - Existing row with source="runtime": NEVER overwritten on restart/upgrade.
//   - Existing row with source="bootstrap": updated only when the resolved
//     bootstrap spec differs from the stored spec.
func (svc *NodeService) BootstrapClusterGlobalEgressPolicy(ctx context.Context, cfg model.GlobalEgressBootstrapConfig) error {
	spec := resolveBootstrapGlobalEgressSpec(cfg)
	norm, err := model.NormalizeGlobalEgressSpec(spec)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrGlobalEgressValidation, err)
	}
	row, err := encodeGlobalEgressRow(norm, model.GlobalEgressSourceBootstrap, "bootstrap", 1)
	if err != nil {
		return err
	}

	existing, err := svc.store.GetClusterGlobalEgressPolicy(ctx)
	if errors.Is(err, store.ErrNotFound) {
		if createErr := svc.store.CreateClusterGlobalEgressPolicyIfAbsent(ctx, row); createErr != nil {
			return fmt.Errorf("create cluster global egress policy: %w", createErr)
		}
		logging.G(ctx).Infof("nodemgmt: bootstrapped cluster global egress policy enabled=%v deny=%d allow=%d",
			norm.Enabled, len(norm.DenyOut), len(norm.AllowOut))
		return nil
	}
	if err != nil {
		return fmt.Errorf("load cluster global egress policy: %w", err)
	}
	if existing.Source == model.GlobalEgressSourceRuntime {
		return nil
	}
	existingSpec, err := decodeGlobalEgressRow(existing)
	if err != nil {
		return fmt.Errorf("decode existing bootstrap global egress policy: %w", err)
	}
	if globalegress.EqualSpec(existingSpec, norm) {
		return nil
	}
	ok, err := svc.store.UpdateBootstrapClusterGlobalEgressPolicyIfRevision(ctx, row, existing.Revision)
	if err != nil {
		return fmt.Errorf("update bootstrap global egress policy: %w", err)
	}
	if ok {
		logging.G(ctx).Infof("nodemgmt: updated bootstrap cluster global egress policy rev=%d enabled=%v deny=%d allow=%d",
			existing.Revision+1, norm.Enabled, len(norm.DenyOut), len(norm.AllowOut))
	}
	return nil
}

func resolveBootstrapGlobalEgressSpec(cfg model.GlobalEgressBootstrapConfig) model.GlobalEgressSpec {
	spec := model.DefaultGlobalEgressSpec()
	if cfg.Enabled != nil {
		spec.Enabled = *cfg.Enabled
	}
	if cfg.DenyOut != nil {
		spec.DenyOut = append([]string(nil), (*cfg.DenyOut)...)
	}
	if cfg.AllowOut != nil {
		spec.AllowOut = append([]string(nil), cfg.AllowOut...)
	}
	if cfg.AutoAllowDefaultDNS != nil {
		spec.AutoAllowDefaultDNS = *cfg.AutoAllowDefaultDNS
	}
	if cfg.AutoDenyNodeLocal != nil {
		spec.AutoDenyNodeLocal = *cfg.AutoDenyNodeLocal
	}
	return spec
}

func encodeGlobalEgressRow(spec model.GlobalEgressSpec, source, updatedBy string, revision int64) (*store.ClusterGlobalEgressPolicy, error) {
	denyJSON, err := json.Marshal(spec.DenyOut)
	if err != nil {
		return nil, fmt.Errorf("marshal deny_out: %w", err)
	}
	allowJSON, err := json.Marshal(spec.AllowOut)
	if err != nil {
		return nil, fmt.Errorf("marshal allow_out: %w", err)
	}
	return &store.ClusterGlobalEgressPolicy{
		Scope:               store.ClusterGlobalEgressPolicyScope,
		Enabled:             spec.Enabled,
		DenyOutJSON:         string(denyJSON),
		AllowOutJSON:        string(allowJSON),
		AutoAllowDefaultDNS: spec.AutoAllowDefaultDNS,
		AutoDenyNodeLocal:   spec.AutoDenyNodeLocal,
		Revision:            revision,
		Source:              source,
		UpdatedBy:           updatedBy,
	}, nil
}

func decodeGlobalEgressRow(row *store.ClusterGlobalEgressPolicy) (model.GlobalEgressSpec, error) {
	var denyOut, allowOut []string
	if row.DenyOutJSON != "" {
		if err := json.Unmarshal([]byte(row.DenyOutJSON), &denyOut); err != nil {
			return model.GlobalEgressSpec{}, fmt.Errorf("unmarshal deny_out: %w", err)
		}
	}
	if row.AllowOutJSON != "" {
		if err := json.Unmarshal([]byte(row.AllowOutJSON), &allowOut); err != nil {
			return model.GlobalEgressSpec{}, fmt.Errorf("unmarshal allow_out: %w", err)
		}
	}
	if denyOut == nil {
		denyOut = []string{}
	}
	if allowOut == nil {
		allowOut = []string{}
	}
	return model.GlobalEgressSpec{
		Enabled:             row.Enabled,
		DenyOut:             denyOut,
		AllowOut:            allowOut,
		AutoAllowDefaultDNS: row.AutoAllowDefaultDNS,
		AutoDenyNodeLocal:   row.AutoDenyNodeLocal,
	}, nil
}

func (svc *NodeService) loadOrBootstrapGlobalEgressRow(ctx context.Context) (*store.ClusterGlobalEgressPolicy, model.GlobalEgressSpec, error) {
	row, err := svc.store.GetClusterGlobalEgressPolicy(ctx)
	if errors.Is(err, store.ErrNotFound) {
		if bErr := svc.BootstrapClusterGlobalEgressPolicy(ctx, model.GlobalEgressBootstrapConfig{}); bErr != nil {
			return nil, model.GlobalEgressSpec{}, bErr
		}
		row, err = svc.store.GetClusterGlobalEgressPolicy(ctx)
	}
	if err != nil {
		return nil, model.GlobalEgressSpec{}, err
	}
	spec, err := decodeGlobalEgressRow(row)
	if err != nil {
		return nil, model.GlobalEgressSpec{}, err
	}
	return row, spec, nil
}

// GetGlobalEgressView returns the cluster global egress policy together with
// per-node convergence status.
func (svc *NodeService) GetGlobalEgressView(ctx context.Context) (*model.GlobalEgressView, error) {
	row, spec, err := svc.loadOrBootstrapGlobalEgressRow(ctx)
	if err != nil {
		return nil, err
	}
	return svc.buildGlobalEgressView(ctx, row, spec)
}

func (svc *NodeService) buildGlobalEgressView(ctx context.Context, row *store.ClusterGlobalEgressPolicy, spec model.GlobalEgressSpec) (*model.GlobalEgressView, error) {
	nodes, err := svc.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].NodeID < nodes[j].NodeID })

	view := &model.GlobalEgressView{
		Spec:      spec,
		Revision:  row.Revision,
		Source:    row.Source,
		UpdatedBy: row.UpdatedBy,
		UpdatedAt: row.UpdatedAt,
		Nodes:     make([]model.GlobalEgressNodeStatus, 0, len(nodes)),
	}
	for _, n := range nodes {
		st := model.GlobalEgressNodeStatus{
			NodeID: n.NodeID,
			HostIP: n.HostIP,
			Status: "unknown",
		}
		if n.GlobalEgress != nil && !n.GlobalEgress.IsZero() {
			st.AppliedRevision = n.GlobalEgress.AppliedRevision
			st.DenyCount = n.GlobalEgress.DenyCount
			st.AllowCount = n.GlobalEgress.AllowCount
			st.LastError = n.GlobalEgress.LastError
			switch {
			case st.LastError == "" && st.AppliedRevision == row.Revision:
				st.Status = "synced"
				view.SyncedCount++
			default:
				st.Status = "drifted"
				view.DriftedCount++
			}
		} else {
			view.UnknownCount++
		}
		view.Nodes = append(view.Nodes, st)
	}
	return view, nil
}

// ReplaceGlobalEgressPolicy replaces the cluster global egress policy via PUT.
// Nil pointer fields preserve the current stored value. When req.Revision is
// provided, optimistic concurrency control rejects stale writes with
// ErrGlobalEgressRevisionConflict (HTTP 409).
func (svc *NodeService) ReplaceGlobalEgressPolicy(ctx context.Context, req *model.GlobalEgressReplaceRequest, operator string) (*model.GlobalEgressView, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: empty request", ErrGlobalEgressValidation)
	}
	return svc.mutateGlobalEgressPolicy(ctx, req.Revision, operator, func(current model.GlobalEgressSpec) (model.GlobalEgressSpec, error) {
		next := current
		if req.Enabled != nil {
			next.Enabled = *req.Enabled
		}
		if req.DenyOut != nil {
			next.DenyOut = append([]string(nil), (*req.DenyOut)...)
		}
		if req.AllowOut != nil {
			next.AllowOut = append([]string(nil), (*req.AllowOut)...)
		}
		if req.AutoAllowDefaultDNS != nil {
			next.AutoAllowDefaultDNS = *req.AutoAllowDefaultDNS
		}
		if req.AutoDenyNodeLocal != nil {
			next.AutoDenyNodeLocal = *req.AutoDenyNodeLocal
		}
		return next, nil
	})
}

func (svc *NodeService) mutateGlobalEgressPolicy(
	ctx context.Context,
	clientExpectedRev *int64,
	operator string,
	transform func(current model.GlobalEgressSpec) (model.GlobalEgressSpec, error),
) (*model.GlobalEgressView, error) {
	if operator == "" {
		operator = "cli"
	}

	// When the caller supplies an explicit revision for optimistic concurrency
	// control, attempt at most once so a concurrent write immediately returns
	// 409 Conflict instead of silently overwriting it on retry.
	maxAttempts := globalEgressCASRetries
	if clientExpectedRev != nil {
		maxAttempts = 1
	}

	var updatedRow *store.ClusterGlobalEgressPolicy
	var updatedSpec model.GlobalEgressSpec

	for attempt := 0; attempt < maxAttempts; attempt++ {
		currentRow, currentSpec, err := svc.loadOrBootstrapGlobalEgressRow(ctx)
		if err != nil {
			return nil, err
		}
		if clientExpectedRev != nil && currentRow.Revision != *clientExpectedRev {
			return nil, fmt.Errorf("%w: expected revision %d, current revision is %d",
				ErrGlobalEgressRevisionConflict, *clientExpectedRev, currentRow.Revision)
		}
		candidate, err := transform(currentSpec)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrGlobalEgressValidation, err)
		}
		norm, err := model.NormalizeGlobalEgressSpec(candidate)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrGlobalEgressValidation, err)
		}
		nextRow, err := encodeGlobalEgressRow(norm, model.GlobalEgressSourceRuntime, operator, currentRow.Revision+1)
		if err != nil {
			return nil, err
		}
		now := time.Now().UTC()
		nextRow.UpdatedAt = now
		ok, err := svc.store.UpdateClusterGlobalEgressPolicyIfRevision(ctx, nextRow, currentRow.Revision)
		if err != nil {
			return nil, err
		}
		if !ok {
			if clientExpectedRev != nil {
				return nil, fmt.Errorf("%w: expected revision %d, policy was modified concurrently",
					ErrGlobalEgressRevisionConflict, *clientExpectedRev)
			}
			continue
		}
		updatedRow = nextRow
		updatedSpec = norm
		break
	}
	if updatedRow == nil {
		return nil, ErrGlobalEgressRevisionConflict
	}

	auditPayload, _ := json.Marshal(struct {
		Revision int64                  `json:"revision"`
		Spec     model.GlobalEgressSpec `json:"spec"`
	}{
		Revision: updatedRow.Revision,
		Spec:     updatedSpec,
	})
	if err := svc.store.CreateOperation(ctx, &store.NodeOperation{
		NodeID:    model.ClusterGlobalEgressAuditNodeID,
		Type:      model.OpSetGlobalEgress,
		Operator:  operator,
		Detail:    string(auditPayload),
		CreatedAt: updatedRow.UpdatedAt,
	}); err != nil {
		logging.G(ctx).Warnf("nodemgmt: audit global egress write failed: %v", err)
	}

	return svc.buildGlobalEgressView(ctx, updatedRow, updatedSpec)
}

// GetOpsAgentGlobalEgressSpec serves the ops-agent pull endpoint.
func (svc *NodeService) GetOpsAgentGlobalEgressSpec(ctx context.Context, nodeID string) (*model.OpsAgentGlobalEgressSpecResponse, error) {
	if _, err := svc.store.GetRegistration(ctx, nodeID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrNodeNotFound
		}
		return nil, err
	}
	row, err := svc.store.GetClusterGlobalEgressPolicy(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return &model.OpsAgentGlobalEgressSpecResponse{Managed: false}, nil
	}
	if err != nil {
		return nil, err
	}
	spec, err := decodeGlobalEgressRow(row)
	if err != nil {
		return nil, err
	}
	return &model.OpsAgentGlobalEgressSpecResponse{
		Managed:  true,
		Revision: row.Revision,
		Spec:     &spec,
	}, nil
}

// applyHeartbeatGlobalEgress persists a heartbeat-reported global egress status
// change using diff-then-write so steady-state heartbeats do not write to DB.
func (svc *NodeService) applyHeartbeatGlobalEgress(ctx context.Context, nodeID string, report *model.GlobalEgressReport, snap *model.NodeSnapshot) {
	if report == nil || report.IsZero() {
		return
	}
	cleaned := *report
	cleaned.LastError = sanitizeStatusText(cleaned.LastError, 512)
	if snap.GlobalEgress != nil &&
		snap.GlobalEgress.AppliedRevision == cleaned.AppliedRevision &&
		snap.GlobalEgress.DenyCount == cleaned.DenyCount &&
		snap.GlobalEgress.AllowCount == cleaned.AllowCount &&
		snap.GlobalEgress.LastError == cleaned.LastError {
		return
	}
	if err := svc.store.UpdateGlobalEgressStatus(ctx, nodeID, cleaned); err != nil {
		logging.G(ctx).Warnf("nodemgmt: persist global egress status failed: node=%s: %v", nodeID, err)
	}
	cp := cleaned
	snap.GlobalEgress = &cp
}

func globalEgressReportFromReg(reg *store.NodeRegistration) *model.GlobalEgressReport {
	if reg == nil {
		return nil
	}
	if reg.GlobalEgressRevision == 0 && reg.GlobalEgressDenyCount == 0 && reg.GlobalEgressAllowCount == 0 && reg.GlobalEgressLastError == "" {
		return nil
	}
	return &model.GlobalEgressReport{
		AppliedRevision: reg.GlobalEgressRevision,
		DenyCount:       reg.GlobalEgressDenyCount,
		AllowCount:      reg.GlobalEgressAllowCount,
		LastError:       reg.GlobalEgressLastError,
	}
}

func sanitizeStatusText(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" || maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes])
}
