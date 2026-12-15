// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/config"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/store"
	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
)

var (
	ErrGlobalEgressValidation       = errors.New("invalid global egress policy")
	ErrGlobalEgressRevisionConflict = errors.New("global egress policy revision conflict")
)

// BootstrapClusterGlobalEgressPolicy seeds the singleton cluster global egress
// policy row at CubeOps startup when no record exists yet. Existing records are
// never overwritten on restart or upgrade; subsequent updates go through the
// CubeOps API / CLI.
func (svc *NodeService) BootstrapClusterGlobalEgressPolicy(ctx context.Context, cfg config.GlobalEgressConfig) error {
	if _, err := svc.store.GetClusterGlobalEgressPolicy(ctx); err == nil {
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("load cluster global egress policy: %w", err)
	}

	spec, err := initialGlobalEgressSpec(ctx, cfg, "/etc/resolv.conf")
	if err != nil {
		return fmt.Errorf("invalid initial global egress policy: %w", err)
	}
	if slices.Contains(spec.AllowOut, "0.0.0.0/0") {
		logging.G(ctx).Warnf("global allow_out 0.0.0.0/0 grants all sandboxes direct IPv4 egress, overriding global deny, sandbox restrictions and L7 proxy rules")
	}
	row, err := encodeGlobalEgressRow(spec, "bootstrap", 1)
	if err != nil {
		return err
	}
	if err := svc.store.CreateClusterGlobalEgressPolicyIfAbsent(ctx, row); err != nil {
		return fmt.Errorf("create cluster global egress policy: %w", err)
	}
	logging.G(ctx).Infof("nodemgmt: cluster global egress policy bootstrap complete")
	return nil
}

func initialGlobalEgressSpec(ctx context.Context, cfg config.GlobalEgressConfig, resolvPath string) (globalegress.Spec, error) {
	spec := globalegress.DefaultSpec()
	spec.DenyEnabled = cfg.DenyOutEnabled
	switch deny := strings.TrimSpace(cfg.InitialDenyOut); deny {
	case "": // Keep the built-in deny list.
	case "[]":
		spec.DenyOut = []string{}
	default:
		spec.DenyOut = strings.Split(deny, ",")
	}
	if allow := strings.TrimSpace(cfg.InitialAllowOut); allow != "" {
		spec.AllowOut = strings.Split(allow, ",")
	}
	spec, err := globalegress.NormalizeSpec(spec)
	if err != nil || !cfg.InitialAllowFollowDNS {
		return spec, err
	}

	ips, err := resolverIPv4s(resolvPath)
	if err != nil {
		logging.G(ctx).Warnf("nodemgmt: DNS discovery failed: %v; add DNS entries to global egress allow_out manually", err)
		return spec, nil
	}
	for _, ip := range ips {
		for _, target := range []string{ip + ":53:udp", ip + ":53:tcp"} {
			if !slices.Contains(spec.AllowOut, target) {
				spec.AllowOut = append(spec.AllowOut, target)
			}
		}
	}
	logging.G(ctx).Infof("nodemgmt: discovered CubeOps DNS servers %v; verify these match the DNS servers used on the nodes", ips)
	return globalegress.NormalizeSpec(spec)
}

func resolverIPv4s(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var ips []string
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		ip, err := netip.ParseAddr(fields[1])
		// Match the node entrypoint's follow-node DNS selection.
		if err == nil && ip.Is4() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !slices.Contains(ips, ip.String()) {
			ips = append(ips, ip.String())
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no IPv4 nameservers in %s", path)
	}
	return ips, nil
}

func encodeGlobalEgressRow(spec globalegress.Spec, updatedBy string, revision int64) (*store.ClusterGlobalEgressPolicy, error) {
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("marshal global egress spec: %w", err)
	}
	return &store.ClusterGlobalEgressPolicy{
		Scope:     store.ClusterGlobalEgressPolicyScope,
		Revision:  revision,
		SpecJSON:  string(specJSON),
		UpdatedBy: updatedBy,
	}, nil
}

func decodeGlobalEgressRow(row *store.ClusterGlobalEgressPolicy) (globalegress.Spec, error) {
	var spec globalegress.Spec
	if row.SpecJSON != "" {
		if err := json.Unmarshal([]byte(row.SpecJSON), &spec); err != nil {
			return globalegress.Spec{}, fmt.Errorf("unmarshal global egress spec: %w", err)
		}
	}
	if spec.DenyOut == nil {
		spec.DenyOut = []string{}
	}
	if spec.AllowOut == nil {
		spec.AllowOut = []string{}
	}
	return spec, nil
}

// GetGlobalEgressPolicy returns the cluster global egress policy configuration.
func (svc *NodeService) GetGlobalEgressPolicy(ctx context.Context) (*model.GlobalEgressPolicy, error) {
	row, err := svc.store.GetClusterGlobalEgressPolicy(ctx)
	if err != nil {
		return nil, err
	}
	spec, err := decodeGlobalEgressRow(row)
	if err != nil {
		return nil, err
	}
	return &model.GlobalEgressPolicy{
		Spec:      spec,
		Revision:  row.Revision,
		UpdatedBy: row.UpdatedBy,
		UpdatedAt: row.UpdatedAt,
	}, nil
}

// ReplaceGlobalEgressPolicy replaces the entire cluster global egress policy
// via PUT with single-shot optimistic concurrency control on req.Revision.
// A stale revision returns ErrGlobalEgressRevisionConflict (HTTP 409).
func (svc *NodeService) ReplaceGlobalEgressPolicy(ctx context.Context, req *model.GlobalEgressReplaceRequest, operator string) (*model.GlobalEgressPolicy, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: empty request", ErrGlobalEgressValidation)
	}
	if req.Revision == nil || *req.Revision <= 0 {
		return nil, fmt.Errorf("%w: revision is required and must be > 0", ErrGlobalEgressValidation)
	}
	norm, err := req.SpecInput.ValidateAndNormalize()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrGlobalEgressValidation, err)
	}
	if operator == "" {
		operator = "cli"
	}

	expectedRev := *req.Revision
	now := time.Now().UTC()
	nextRow, err := encodeGlobalEgressRow(norm, operator, expectedRev+1)
	if err != nil {
		return nil, err
	}
	nextRow.UpdatedAt = now

	ok, err := svc.store.UpdateClusterGlobalEgressPolicyIfRevision(ctx, nextRow, expectedRev)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: expected revision %d, policy was modified concurrently",
			ErrGlobalEgressRevisionConflict, expectedRev)
	}

	auditPayload, _ := json.Marshal(struct {
		Revision int64             `json:"revision"`
		Spec     globalegress.Spec `json:"spec"`
	}{
		Revision: nextRow.Revision,
		Spec:     norm,
	})
	if err := svc.store.CreateOperation(ctx, &store.NodeOperation{
		NodeID:    model.ClusterGlobalEgressAuditNodeID,
		Type:      model.OpSetGlobalEgress,
		Operator:  operator,
		Detail:    string(auditPayload),
		CreatedAt: now,
	}); err != nil {
		logging.G(ctx).Warnf("nodemgmt: audit global egress write failed: %v", err)
	}

	return &model.GlobalEgressPolicy{
		Spec:      norm,
		Revision:  nextRow.Revision,
		UpdatedBy: operator,
		UpdatedAt: now,
	}, nil
}

func cloneGlobalEgressReport(r *model.GlobalEgressReport) *model.GlobalEgressReport {
	if r.IsZero() {
		return nil
	}
	cp := *r
	return &cp
}
