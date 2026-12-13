// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package globalegress reconciles the cluster-wide platform global egress
// policy pulled from CubeOps into Cubelet's dedicated JSON policy file
// (<dynamicconf_dir>/global-egress.json).
package globalegress

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	cubelog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"

	"github.com/tencentcloud/CubeSandbox/OpsAgent/internal/upstream"
	"github.com/tencentcloud/CubeSandbox/OpsAgent/pkg/atomicfile"
)

// Puller abstracts the CubeOps pull endpoint for tests.
type Puller interface {
	PullGlobalEgressSpec(ctx context.Context, nodeID string) (*upstream.GlobalEgressSpecResponse, error)
}

// Domain implements the pull-only globalegress task domain.
type Domain struct {
	nodeID            string
	policyPath        string
	reconcileInterval time.Duration
	puller            Puller

	mu sync.Mutex
}

// New creates the global egress task domain for one node.
// dynamicconfPath is the Cubelet dynamicconf file path (e.g. .../dynamicconf/conf.yaml);
// global egress policy is written to the sibling file global-egress.json.
func New(nodeID, dynamicconfPath string, reconcileInterval time.Duration, puller Puller) *Domain {
	policyPath := filepath.Join(filepath.Dir(dynamicconfPath), globalegress.PolicyFileName)
	return &Domain{
		nodeID:            nodeID,
		policyPath:        policyPath,
		reconcileInterval: reconcileInterval,
		puller:            puller,
	}
}

func (d *Domain) Name() string { return "globalegress" }

// PolicyPath returns the node-local JSON policy file path managed by this domain.
func (d *Domain) PolicyPath() string { return d.policyPath }

// Routes returns nil: global egress policy uses pull-only reconciliation.
func (d *Domain) Routes() map[string]http.HandlerFunc { return nil }

// ReconcileInterval returns this domain's dedicated pull cadence.
func (d *Domain) ReconcileInterval() time.Duration { return d.reconcileInterval }

// Reconcile pulls the authoritative cluster global egress policy from CubeOps
// and atomically writes <dynamicconf_dir>/global-egress.json on change or drift.
func (d *Domain) Reconcile(ctx context.Context) {
	resp, err := d.puller.PullGlobalEgressSpec(ctx, d.nodeID)
	if err != nil {
		cubelog.Warnf("globalegress: reconcile pull failed: %v", err)
		return
	}
	if !resp.Managed || resp.Spec == nil {
		return
	}
	changed, err := d.syncFile(globalegress.PolicyFile{
		Revision: resp.Revision,
		Spec:     *resp.Spec,
	})
	if err != nil {
		cubelog.Errorf("globalegress: reconcile apply failed: revision=%d err=%v", resp.Revision, err)
		return
	}
	if !changed {
		return
	}
	cubelog.Infof("globalegress: reconciled %s revision=%d enabled=%v deny=%d allow=%d",
		d.policyPath, resp.Revision, resp.Spec.Enabled, len(resp.Spec.DenyOut), len(resp.Spec.AllowOut))
}

func (d *Domain) syncFile(pf globalegress.PolicyFile) (changed bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	unlockFile := atomicfile.LockPath(d.policyPath)
	defer unlockFile()

	desired, err := globalegress.NormalizePolicyFile(pf)
	if err != nil {
		return false, err
	}

	if existingRaw, readErr := os.ReadFile(d.policyPath); readErr == nil {
		if existing, parseErr := globalegress.ParsePolicyFile(existingRaw); parseErr == nil {
			if globalegress.EqualPolicyFile(existing, desired) {
				return false, nil
			}
		}
	}

	encoded, err := globalegress.MarshalPolicyFile(desired)
	if err != nil {
		return false, fmt.Errorf("marshal policy file: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(d.policyPath), 0o755); err != nil {
		return false, fmt.Errorf("create policy dir: %w", err)
	}
	if err := atomicfile.Replace(d.policyPath, string(encoded)); err != nil {
		return false, fmt.Errorf("write policy file: %w", err)
	}
	return true, nil
}
