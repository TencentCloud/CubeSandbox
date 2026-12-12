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
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/store"
)

var (
	ErrGlobalEgressValidation       = errors.New("global egress policy validation failed")
	ErrGlobalEgressRevisionConflict = errors.New("cluster global egress policy modified concurrently; retry")
)

func globalEgressReportFromReg(reg *store.NodeRegistration) *model.GlobalEgressReport {
	if reg == nil {
		return nil
	}
	if reg.GlobalEgressHash == "" && reg.GlobalEgressDenyCount == 0 && reg.GlobalEgressAllowCount == 0 && reg.GlobalEgressLastError == "" {
		return nil
	}
	return &model.GlobalEgressReport{
		SpecHash:   reg.GlobalEgressHash,
		DenyCount:  reg.GlobalEgressDenyCount,
		AllowCount: reg.GlobalEgressAllowCount,
		LastError:  reg.GlobalEgressLastError,
	}
}

func truncateString(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes])
}

func sanitizeStatusText(s string, maxRunes int) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	return truncateString(cleaned, maxRunes)
}

func (svc *NodeService) applyHeartbeatGlobalEgress(ctx context.Context, nodeID string, report *model.GlobalEgressReport, snap *model.NodeSnapshot) {
	if report.IsZero() {
		return
	}
	trimmedErr := sanitizeStatusText(report.LastError, 512)
	if snap.GlobalEgress != nil &&
		snap.GlobalEgress.SpecHash == report.SpecHash &&
		snap.GlobalEgress.DenyCount == report.DenyCount &&
		snap.GlobalEgress.AllowCount == report.AllowCount &&
		snap.GlobalEgress.LastError == trimmedErr {
		return
	}
	normalized := model.GlobalEgressReport{
		SpecHash:   report.SpecHash,
		DenyCount:  report.DenyCount,
		AllowCount: report.AllowCount,
		LastError:  trimmedErr,
	}
	if err := svc.store.UpdateGlobalEgressStatus(ctx, nodeID, normalized); err != nil {
		logging.G(ctx).Warnf("nodemgmt: persist global egress status failed: node=%s: %v", nodeID, err)
		return
	}
	snap.GlobalEgress = &normalized
}

func defaultGlobalEgressSpec() model.GlobalEgressSpec {
	deny := append([]string(nil), model.DefaultGlobalDenyOutCIDRs...)
	sort.Strings(deny)
	return model.GlobalEgressSpec{
		DenyOut:             deny,
		AllowOut:            []string{},
		AutoAllowDefaultDNS: true,
		AutoDenyNodeLocal:   true,
	}
}

func specFromGlobalEgressRow(row *store.ClusterGlobalEgressPolicy) (model.GlobalEgressSpec, error) {
	var deny, allow []string
	if err := json.Unmarshal([]byte(row.DenyOutJSON), &deny); err != nil {
		return model.GlobalEgressSpec{}, fmt.Errorf("decode cluster global egress deny_out_json: %w", err)
	}
	if err := json.Unmarshal([]byte(row.AllowOutJSON), &allow); err != nil {
		return model.GlobalEgressSpec{}, fmt.Errorf("decode cluster global egress allow_out_json: %w", err)
	}
	if deny == nil {
		deny = []string{}
	}
	if allow == nil {
		allow = []string{}
	}
	return model.GlobalEgressSpec{
		DenyOut:             deny,
		AllowOut:            allow,
		AutoAllowDefaultDNS: row.AutoAllowDefaultDNS,
		AutoDenyNodeLocal:   row.AutoDenyNodeLocal,
		UpdatedAt:           row.UpdatedAt,
	}, nil
}

// BootstrapClusterGlobalEgressPolicy seeds t_cube_cluster_global_egress_policy
// on startup from install-time config. If an existing row has source="runtime",
// upgrades NEVER overwrite it.
func (svc *NodeService) BootstrapClusterGlobalEgressPolicy(ctx context.Context, cfg model.GlobalEgressBootstrapConfig) error {
	spec := defaultGlobalEgressSpec()
	if cfg.DenyOut != nil {
		spec.DenyOut = append([]string(nil), (*cfg.DenyOut)...)
	}
	if len(cfg.AllowOut) > 0 {
		spec.AllowOut = append([]string(nil), cfg.AllowOut...)
	}
	if cfg.AutoAllowDefaultDNS != nil {
		spec.AutoAllowDefaultDNS = *cfg.AutoAllowDefaultDNS
	}
	if cfg.AutoDenyNodeLocal != nil {
		spec.AutoDenyNodeLocal = *cfg.AutoDenyNodeLocal
	}

	norm, err := model.NormalizeGlobalEgressSpec(spec)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrGlobalEgressValidation, err)
	}
	hash := model.HashNormalizedGlobalEgressSpec(norm)

	existing, err := svc.store.GetClusterGlobalEgressPolicy(ctx)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("read cluster global egress policy: %w", err)
	}
	if existing != nil {
		if existing.Source == model.GlobalEgressSourceRuntime {
			logging.G(ctx).Infof("nodemgmt-global-egress: preserving runtime-managed policy (revision=%d spec_hash=%s)", existing.Revision, existing.SpecHash)
			return nil
		}
		if existing.SpecHash == hash {
			return nil
		}
		nextRow := &store.ClusterGlobalEgressPolicy{
			Scope:               store.ClusterGlobalEgressPolicyScope,
			DenyOutJSON:         model.MustJSON(norm.DenyOut),
			AllowOutJSON:        model.MustJSON(norm.AllowOut),
			AutoAllowDefaultDNS: norm.AutoAllowDefaultDNS,
			AutoDenyNodeLocal:   norm.AutoDenyNodeLocal,
			SpecHash:            hash,
			Source:              model.GlobalEgressSourceBootstrap,
			UpdatedBy:           "bootstrap",
		}
		nextRow.UpdatedAt = time.Now().UTC()
		updated, err := svc.store.UpdateBootstrapClusterGlobalEgressPolicyIfRevision(ctx, nextRow, existing.Revision)
		if err != nil {
			return fmt.Errorf("update bootstrap global egress policy: %w", err)
		}
		if !updated {
			logging.G(ctx).Infof("nodemgmt-global-egress: bootstrap update skipped (concurrent update or switched to runtime at revision=%d)", existing.Revision)
			return nil
		}
		logging.G(ctx).Infof("nodemgmt-global-egress: updated bootstrap policy revision=%d spec_hash=%s", existing.Revision+1, hash)
		return nil
	}

	row := &store.ClusterGlobalEgressPolicy{
		Scope:               store.ClusterGlobalEgressPolicyScope,
		DenyOutJSON:         model.MustJSON(norm.DenyOut),
		AllowOutJSON:        model.MustJSON(norm.AllowOut),
		AutoAllowDefaultDNS: norm.AutoAllowDefaultDNS,
		AutoDenyNodeLocal:   norm.AutoDenyNodeLocal,
		Revision:            1,
		SpecHash:            hash,
		Source:              model.GlobalEgressSourceBootstrap,
		UpdatedBy:           "bootstrap",
	}
	if err := svc.store.CreateClusterGlobalEgressPolicyIfAbsent(ctx, row); err != nil {
		return fmt.Errorf("seed cluster global egress policy: %w", err)
	}
	logging.G(ctx).Infof("nodemgmt-global-egress: seeded bootstrap policy revision=1 spec_hash=%s", hash)
	return nil
}

// GetGlobalEgressView returns the desired cluster global egress policy along
// with per-node sync/drift status.
func (svc *NodeService) GetGlobalEgressView(ctx context.Context) (*model.GlobalEgressView, error) {
	row, err := svc.store.GetClusterGlobalEgressPolicy(ctx)
	if err != nil {
		return nil, err
	}
	return svc.buildGlobalEgressView(ctx, row)
}

func (svc *NodeService) buildGlobalEgressView(ctx context.Context, row *store.ClusterGlobalEgressPolicy) (*model.GlobalEgressView, error) {
	spec, err := specFromGlobalEgressRow(row)
	if err != nil {
		return nil, err
	}
	nodes, err := svc.ListNodes(ctx)
	if err != nil {
		return nil, err
	}

	view := &model.GlobalEgressView{
		Spec:      spec,
		Revision:  row.Revision,
		SpecHash:  row.SpecHash,
		Source:    row.Source,
		UpdatedBy: row.UpdatedBy,
		UpdatedAt: row.UpdatedAt,
		Nodes:     make([]model.GlobalEgressNodeStatus, 0, len(nodes)),
	}

	for _, n := range nodes {
		st := model.GlobalEgressNodeStatus{
			NodeID: n.NodeID,
			HostIP: n.HostIP,
			Online: n.Healthy,
			Status: "unknown",
		}
		if n.GlobalEgress != nil {
			st.ActualHash = n.GlobalEgress.SpecHash
			st.DenyCount = n.GlobalEgress.DenyCount
			st.AllowCount = n.GlobalEgress.AllowCount
			st.LastError = n.GlobalEgress.LastError
			switch {
			case st.ActualHash == "":
				st.Status = "unknown"
			case st.ActualHash == row.SpecHash && st.LastError == "":
				st.Status = "synced"
			default:
				st.Status = "drifted"
			}
		}
		switch st.Status {
		case "synced":
			view.SyncedCount++
		case "drifted":
			view.DriftedCount++
		default:
			view.UnknownCount++
		}
		view.Nodes = append(view.Nodes, st)
	}
	sort.Slice(view.Nodes, func(i, j int) bool { return view.Nodes[i].NodeID < view.Nodes[j].NodeID })
	return view, nil
}

// ReplaceGlobalEgressPolicy atomically replaces the cluster policy, marks
// source="runtime", records audit history, and fans out to ops-agent instances.
func (svc *NodeService) ReplaceGlobalEgressPolicy(ctx context.Context, req *model.GlobalEgressReplaceRequest, operator string) (*model.GlobalEgressView, *model.GlobalEgressPropagation, error) {
	currentRow, err := svc.store.GetClusterGlobalEgressPolicy(ctx)
	if err != nil {
		return nil, nil, err
	}
	currentSpec, err := specFromGlobalEgressRow(currentRow)
	if err != nil {
		return nil, nil, err
	}

	denyOut := append([]string(nil), currentSpec.DenyOut...)
	if req.DenyOut != nil {
		denyOut = append([]string(nil), (*req.DenyOut)...)
	}
	allowOut := append([]string(nil), currentSpec.AllowOut...)
	if req.AllowOut != nil {
		allowOut = append([]string(nil), (*req.AllowOut)...)
	}
	next := model.GlobalEgressSpec{
		DenyOut:             denyOut,
		AllowOut:            allowOut,
		AutoAllowDefaultDNS: currentSpec.AutoAllowDefaultDNS,
		AutoDenyNodeLocal:   currentSpec.AutoDenyNodeLocal,
	}
	if req.AutoAllowDefaultDNS != nil {
		next.AutoAllowDefaultDNS = *req.AutoAllowDefaultDNS
	}
	if req.AutoDenyNodeLocal != nil {
		next.AutoDenyNodeLocal = *req.AutoDenyNodeLocal
	}
	return svc.saveAndFanOutGlobalEgress(ctx, currentRow, next, model.OpSetGlobalEgress, operator)
}

// PatchGlobalEgressPolicy applies incremental add/remove edits to the cluster
// global egress policy.
func (svc *NodeService) PatchGlobalEgressPolicy(ctx context.Context, req *model.GlobalEgressPatchRequest, operator string) (*model.GlobalEgressView, *model.GlobalEgressPropagation, error) {
	if len(req.AddDenyOut) > model.MaxGlobalEgressPolicyEntries ||
		len(req.RemoveDenyOut) > model.MaxGlobalEgressPolicyEntries ||
		len(req.AddAllowOut) > model.MaxGlobalEgressPolicyEntries ||
		len(req.RemoveAllowOut) > model.MaxGlobalEgressPolicyEntries {
		return nil, nil, fmt.Errorf("%w: patch list exceeds max entries (%d)", ErrGlobalEgressValidation, model.MaxGlobalEgressPolicyEntries)
	}
	currentRow, err := svc.store.GetClusterGlobalEgressPolicy(ctx)
	if err != nil {
		return nil, nil, err
	}
	cur, err := specFromGlobalEgressRow(currentRow)
	if err != nil {
		return nil, nil, err
	}

	denySet := make(map[string]struct{}, len(cur.DenyOut)+len(req.AddDenyOut))
	for _, item := range cur.DenyOut {
		denySet[item] = struct{}{}
	}
	for _, raw := range req.AddDenyOut {
		c, err := model.ValidateGlobalDenyTarget(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: add_deny_out %q: %v", ErrGlobalEgressValidation, raw, err)
		}
		denySet[c] = struct{}{}
	}
	for _, raw := range req.RemoveDenyOut {
		c, err := model.ValidateGlobalDenyTarget(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: remove_deny_out %q: %v", ErrGlobalEgressValidation, raw, err)
		}
		delete(denySet, c)
	}

	allowSet := make(map[string]struct{}, len(cur.AllowOut)+len(req.AddAllowOut))
	for _, item := range cur.AllowOut {
		allowSet[item] = struct{}{}
	}
	for _, raw := range req.AddAllowOut {
		c, err := model.ValidateGlobalAllowTarget(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: add_allow_out %q: %v", ErrGlobalEgressValidation, raw, err)
		}
		allowSet[c] = struct{}{}
	}
	for _, raw := range req.RemoveAllowOut {
		c, err := model.ValidateGlobalAllowTarget(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: remove_allow_out %q: %v", ErrGlobalEgressValidation, raw, err)
		}
		delete(allowSet, c)
	}

	next := model.GlobalEgressSpec{
		DenyOut:             mapKeysSorted(denySet),
		AllowOut:            mapKeysSorted(allowSet),
		AutoAllowDefaultDNS: cur.AutoAllowDefaultDNS,
		AutoDenyNodeLocal:   cur.AutoDenyNodeLocal,
	}
	if req.AutoAllowDefaultDNS != nil {
		next.AutoAllowDefaultDNS = *req.AutoAllowDefaultDNS
	}
	if req.AutoDenyNodeLocal != nil {
		next.AutoDenyNodeLocal = *req.AutoDenyNodeLocal
	}
	return svc.saveAndFanOutGlobalEgress(ctx, currentRow, next, model.OpSetGlobalEgress, operator)
}

// ResetGlobalEgressPolicy restores the built-in RFC 6890 defaults (with empty
// allow_out and both auto flags true), preserving source="runtime".
func (svc *NodeService) ResetGlobalEgressPolicy(ctx context.Context, operator string) (*model.GlobalEgressView, *model.GlobalEgressPropagation, error) {
	currentRow, err := svc.store.GetClusterGlobalEgressPolicy(ctx)
	if err != nil {
		return nil, nil, err
	}
	return svc.saveAndFanOutGlobalEgress(ctx, currentRow, defaultGlobalEgressSpec(), model.OpResetGlobalEgress, operator)
}

func (svc *NodeService) saveAndFanOutGlobalEgress(ctx context.Context, currentRow *store.ClusterGlobalEgressPolicy, next model.GlobalEgressSpec, opType, operator string) (*model.GlobalEgressView, *model.GlobalEgressPropagation, error) {
	norm, err := model.NormalizeGlobalEgressSpec(next)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrGlobalEgressValidation, err)
	}
	now := time.Now().UTC()
	norm.UpdatedAt = now
	hash := model.HashNormalizedGlobalEgressSpec(norm)

	row := &store.ClusterGlobalEgressPolicy{
		Scope:               store.ClusterGlobalEgressPolicyScope,
		DenyOutJSON:         model.MustJSON(norm.DenyOut),
		AllowOutJSON:        model.MustJSON(norm.AllowOut),
		AutoAllowDefaultDNS: norm.AutoAllowDefaultDNS,
		AutoDenyNodeLocal:   norm.AutoDenyNodeLocal,
		Revision:            currentRow.Revision + 1,
		SpecHash:            hash,
		Source:              model.GlobalEgressSourceRuntime,
		UpdatedBy:           operator,
	}
	row.UpdatedAt = now

	updated, err := svc.store.UpdateClusterGlobalEgressPolicyIfRevision(ctx, row, currentRow.Revision)
	if err != nil {
		return nil, nil, fmt.Errorf("persist cluster global egress policy: %w", err)
	}
	if !updated {
		return nil, nil, ErrGlobalEgressRevisionConflict
	}

	prop := svc.fanOutGlobalEgress(ctx, row, &norm)

	detail := model.MustJSON(map[string]any{
		"revision":               row.Revision,
		"spec_hash":              row.SpecHash,
		"deny_out":               norm.DenyOut,
		"allow_out":              norm.AllowOut,
		"auto_allow_default_dns": norm.AutoAllowDefaultDNS,
		"auto_deny_node_local":   norm.AutoDenyNodeLocal,
		"propagation":            prop,
	})
	auditCtx := context.WithoutCancel(ctx)
	if err := svc.store.CreateOperation(auditCtx, &store.NodeOperation{
		NodeID:    model.ClusterGlobalEgressAuditNodeID,
		Type:      opType,
		Operator:  operator,
		Detail:    detail,
		CreatedAt: now,
	}); err != nil {
		logging.G(auditCtx).Warnf("nodemgmt-global-egress: audit write failed: %v", err)
	}

	view, err := svc.buildGlobalEgressView(ctx, row)
	if err != nil {
		return nil, prop, err
	}
	return view, prop, nil
}

func (svc *NodeService) fanOutGlobalEgress(ctx context.Context, row *store.ClusterGlobalEgressPolicy, spec *model.GlobalEgressSpec) *model.GlobalEgressPropagation {
	prop := &model.GlobalEgressPropagation{}
	regs, err := svc.store.ListRegistrations(ctx)
	if err != nil {
		logging.G(ctx).Warnf("nodemgmt-global-egress: list registrations for fan-out failed: %v", err)
		return prop
	}
	prop.Total = len(regs)
	if svc.opsAgentPusher == nil {
		prop.Skipped = len(regs)
		return prop
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for _, r := range regs {
		reg := r
		if reg.HostIP == "" {
			mu.Lock()
			prop.Skipped++
			mu.Unlock()
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			pushCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			req := model.OpsAgentGlobalEgressPushRequest{
				RequestID: uuid.NewString(),
				Revision:  row.Revision,
				SpecHash:  row.SpecHash,
				Spec:      spec,
			}
			applied, pushErr := svc.opsAgentPusher.PushGlobalEgress(pushCtx, reg.HostIP, req)
			mu.Lock()
			defer mu.Unlock()
			if pushErr != nil || !applied {
				prop.Failed++
				logging.G(pushCtx).Warnf("nodemgmt-global-egress: push failed (pull reconcile will converge): node=%s ip=%s applied=%v err=%v",
					reg.NodeID, reg.HostIP, applied, pushErr)
				return
			}
			prop.Pushed++
		}()
	}
	wg.Wait()
	return prop
}

// GetOpsAgentGlobalEgressSpec serves the ops-agent pull reconcile endpoint.
func (svc *NodeService) GetOpsAgentGlobalEgressSpec(ctx context.Context, _ string) (*model.OpsAgentGlobalEgressSpecResponse, error) {
	row, err := svc.store.GetClusterGlobalEgressPolicy(ctx)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return &model.OpsAgentGlobalEgressSpecResponse{Managed: false}, nil
		}
		return nil, err
	}
	spec, err := specFromGlobalEgressRow(row)
	if err != nil {
		return nil, err
	}
	return &model.OpsAgentGlobalEgressSpecResponse{
		Managed:  true,
		Revision: row.Revision,
		SpecHash: row.SpecHash,
		Spec:     &spec,
	}, nil
}

// ListGlobalEgressHistory returns recent cluster global egress policy audit entries.
func (svc *NodeService) ListGlobalEgressHistory(ctx context.Context, limit int) ([]model.GlobalEgressHistoryEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	ops, err := svc.store.ListOperationsByTypes(ctx, model.ClusterGlobalEgressAuditNodeID, []string{
		model.OpSetGlobalEgress,
		model.OpResetGlobalEgress,
	}, limit)
	if err != nil {
		return nil, err
	}
	out := make([]model.GlobalEgressHistoryEntry, 0, len(ops))
	for _, op := range ops {
		out = append(out, model.GlobalEgressHistoryEntry{
			Type:      op.Type,
			Operator:  op.Operator,
			Detail:    op.Detail,
			CreatedAt: op.CreatedAt,
		})
	}
	return out, nil
}

func mapKeysSorted(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
