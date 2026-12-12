// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package globalegress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	cubelog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"

	"github.com/tencentcloud/CubeSandbox/OpsAgent/internal/upstream"
	"github.com/tencentcloud/CubeSandbox/OpsAgent/pkg/atomicfile"
)

type pushRequest struct {
	RequestID string `json:"request_id"`
	Revision  int64  `json:"revision"`
	SpecHash  string `json:"spec_hash,omitempty"`
	Spec      *Spec  `json:"spec"`
}

type pushResponse struct {
	RequestID string `json:"request_id"`
	Applied   bool   `json:"applied"`
	Noop      bool   `json:"noop,omitempty"`
	Error     string `json:"error,omitempty"`
}

// Puller abstracts the CubeOps pull endpoint for tests.
type Puller interface {
	PullGlobalEgressSpec(ctx context.Context, nodeID string) (*upstream.GlobalEgressSpecResponse, error)
}

// Domain implements the globalegress task domain.
type Domain struct {
	nodeID          string
	dynamicconfPath string
	backupKeep      int
	puller          Puller

	mu                  sync.Mutex
	lastAppliedRevision int64
	lastAppliedAt       time.Time
}

// New creates the global egress task domain for one node.
func New(nodeID, dynamicconfPath string, backupKeep int, puller Puller) *Domain {
	return &Domain{
		nodeID:          nodeID,
		dynamicconfPath: dynamicconfPath,
		backupKeep:      backupKeep,
		puller:          puller,
	}
}

func (d *Domain) Name() string { return "globalegress" }

func (d *Domain) Routes() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"POST /api/v1/config/global-egress": d.handlePush,
	}
}

const maxPushBodyBytes = 1 << 20 // 1 MiB

func (d *Domain) handlePush(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxPushBodyBytes)
	var req pushRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, pushResponse{Error: "invalid body: " + err.Error()})
		return
	}
	if req.Spec == nil {
		writeJSON(w, http.StatusBadRequest, pushResponse{RequestID: req.RequestID, Error: "spec is required"})
		return
	}

	resp := pushResponse{RequestID: req.RequestID}
	noop, err := d.apply(req.Spec, req.Revision, false)
	switch {
	case errors.Is(err, ErrValidation):
		cubelog.Infof("globalegress: push rejected: request=%s err=%v", req.RequestID, err)
		resp.Error = err.Error()
		writeJSON(w, http.StatusOK, resp)
		return
	case err != nil:
		cubelog.Errorf("globalegress: push failed: request=%s err=%v", req.RequestID, err)
		resp.Error = err.Error()
		writeJSON(w, http.StatusInternalServerError, resp)
		return
	case noop:
		resp.Applied, resp.Noop = true, true
	default:
		resp.Applied = true
	}

	cubelog.Infof("globalegress: push applied: request=%s revision=%d noop=%v", req.RequestID, req.Revision, resp.Noop)
	writeJSON(w, http.StatusOK, resp)
}

// apply updates dynamicconf/conf.yaml. When authoritative is true (periodic
// Reconcile pull from CubeOps), it bypasses the push-side isStale watermark
// and resets lastAppliedRevision/lastAppliedAt to the authoritative values so
// a spoofed or stale push can never permanently block reconciliation.
func (d *Domain) apply(spec *Spec, revision int64, authoritative bool) (noop bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	unlockFile := atomicfile.LockPath(d.dynamicconfPath)
	defer unlockFile()

	if !authoritative && isStale(revision, spec.UpdatedAt, d.lastAppliedRevision, d.lastAppliedAt) {
		cubelog.Infof("globalegress: stale apply skipped: revision=%d updated_at=%s < lastApplied=%d/%s",
			revision, spec.UpdatedAt.Format(time.RFC3339), d.lastAppliedRevision, d.lastAppliedAt.Format(time.RFC3339))
		return true, nil
	}

	norm, err := spec.Normalized()
	if err != nil {
		return false, err
	}
	current, err := os.ReadFile(d.dynamicconfPath)
	if err != nil {
		return false, fmt.Errorf("read dynamicconf: %w", err)
	}
	if matches, err := matchesNormalized(string(current), norm); err != nil {
		return false, fmt.Errorf("inspect dynamicconf: %w", err)
	} else if matches {
		d.lastAppliedRevision, d.lastAppliedAt = revision, spec.UpdatedAt
		return true, nil
	}

	merged, err := mergeNormalized(string(current), norm)
	if err != nil {
		return false, err
	}
	if _, err := atomicfile.Backup(d.dynamicconfPath, d.backupKeep); err != nil {
		return false, fmt.Errorf("backup dynamicconf: %w", err)
	}
	if err := atomicfile.Replace(d.dynamicconfPath, merged); err != nil {
		return false, fmt.Errorf("write dynamicconf: %w", err)
	}
	d.lastAppliedRevision, d.lastAppliedAt = revision, spec.UpdatedAt
	return false, nil
}

func isStale(revision int64, updatedAt time.Time, lastRevision int64, lastAt time.Time) bool {
	return revision < lastRevision && !updatedAt.IsZero() && !updatedAt.After(lastAt)
}

// Reconcile pulls the authoritative cluster global egress policy from CubeOps
// and heals any local drift in dynamicconf/conf.yaml.
func (d *Domain) Reconcile(ctx context.Context) {
	resp, err := d.puller.PullGlobalEgressSpec(ctx, d.nodeID)
	if err != nil {
		cubelog.Warnf("globalegress: reconcile pull failed: %v", err)
		return
	}
	if !resp.Managed || resp.Spec == nil {
		return
	}
	spec := &Spec{
		DenyOut:             append([]string(nil), resp.Spec.DenyOut...),
		AllowOut:            append([]string(nil), resp.Spec.AllowOut...),
		AutoAllowDefaultDNS: resp.Spec.AutoAllowDefaultDNS,
		AutoDenyNodeLocal:   resp.Spec.AutoDenyNodeLocal,
		UpdatedAt:           resp.Spec.UpdatedAt,
	}
	noop, err := d.apply(spec, resp.Revision, true)
	if err != nil {
		cubelog.Errorf("globalegress: reconcile apply failed: revision=%d err=%v", resp.Revision, err)
		return
	}
	if noop {
		return
	}
	cubelog.Infof("globalegress: reconcile applied revision=%d", resp.Revision)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
