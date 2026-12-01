// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/restartpolicy"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/statusclient"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
)

const (
	statusReconcileEvery = 60 * time.Second
	statusFlushBackoff   = 30 * time.Second
)

// statusReporter batches restart status toward CubeMaster. Losing the
// master does not stop the node from restarting.
type statusReporter struct {
	client *statusclient.Client
	store  cubes.CubeboxAPI
	hostID string
	// revoke reclaims a sandbox Master says this node no longer owns. It
	// returns an ack to retry when the reclaim succeeded but the ack failed.
	revoke func(context.Context, statusclient.RevokedItem) *statusclient.ReclaimedItem

	mu         sync.Mutex
	pending    map[string]statusclient.Item
	acked      map[string]ackMark
	ackPending []statusclient.ReclaimedItem
}

type ackMark struct {
	seq  int64
	seen bool
}

func (m *restartMgr) startStatusReporter() {
	if m == nil || m.store == nil || !config.StatusReportEnabled() {
		return
	}
	host, _ := utils.GetInstanceID()
	r := &statusReporter{
		client:  statusclient.NewFromConfig(),
		store:   m.store,
		hostID:  host,
		revoke:  m.revokeFromStatus,
		pending: map[string]statusclient.Item{},
		acked:   map[string]ackMark{},
	}
	m.reporter = r
	go r.run()
}

func (m *restartMgr) observe(sandboxID string) {
	if m == nil || m.reporter == nil || sandboxID == "" {
		return
	}
	m.reporter.observe(sandboxID)
}

func (r *statusReporter) run() {
	r.reconcile()
	interval := config.StatusReportInterval()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	nextReconcile := time.Now().Add(statusJitter())
	backoff := time.Second
	for range ticker.C {
		if time.Now().After(nextReconcile) {
			r.reconcile()
			nextReconcile = time.Now().Add(statusJitter())
		}
		if err := r.flush(); err != nil {
			log.G(context.Background()).Warnf("sandbox status report: %v", err)
			if backoff < statusFlushBackoff {
				backoff *= 2
			}
			time.Sleep(backoff)
			continue
		}
		backoff = time.Second
	}
}

func statusJitter() time.Duration {
	span := int64(statusReconcileEvery) / 5
	return statusReconcileEvery - time.Duration(span) + time.Duration(rand.Int63n(span*2))
}

func (r *statusReporter) observe(sandboxID string) {
	cb, err := r.store.Get(context.Background(), sandboxID)
	if err != nil || cb == nil {
		return
	}
	item, ok := statusItem(cb, r.hostID)
	if !ok {
		return
	}
	r.enqueue(item)
}

func (r *statusReporter) reconcile() {
	if r == nil || r.store == nil {
		return
	}
	// The periodic pass is also the partition-recovery path: resend every live
	// row even when its seq did not change, so Master can revoke a copy whose
	// control-plane record was deleted while the node was unreachable.
	for _, cb := range r.store.List() {
		if cb == nil {
			continue
		}
		item, ok := statusItem(cb, r.hostID)
		if !ok {
			continue
		}
		r.enqueueForce(item)
	}
}

func (r *statusReporter) enqueueForce(item statusclient.Item) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if prev, ok := r.pending[item.SandboxID]; ok && prev.StatusSeq > item.StatusSeq {
		return
	}
	r.pending[item.SandboxID] = item
}

func statusItem(cb *cubeboxstore.CubeBox, host string) (statusclient.Item, bool) {
	cb.Lock()
	item := statusclient.Item{
		SandboxID:               cb.ID,
		HostID:                  host,
		Phase:                   cb.RestartState,
		RestartState:            cb.RestartState,
		RestartCount:            cb.RestartCount,
		LastExitReason:          cb.LastExitReason,
		StatusSeq:               cb.StatusSeq,
		OwnerEpoch:              cb.OwnerEpoch,
		LastRestartAt:           unixNanoTime(cb.LastRestartAt),
		LastSuccessfulRestartAt: unixNanoTime(cb.LastSuccessfulRestartAt),
		LastFailedRestartAt:     unixNanoTime(cb.LastFailedRestartAt),
		NextRestartAt:           unixNanoTime(cb.NextRestartAt),
	}
	if cb.LastExitReason != string(restartpolicy.ReasonLivenessFailed) && (cb.LastExitReason != "" || cb.LastExitCode != 0) {
		code := cb.LastExitCode
		item.LastExitCode = &code
	}
	if cb.Labels != nil {
		item.RestartPolicy = cb.Labels[restartpolicy.Label]
	}
	cb.Unlock()
	if item.SandboxID == "" {
		return statusclient.Item{}, false
	}
	if item.RestartPolicy == "" {
		if req, err := cb.CopyOriginalRequest(); err == nil && req != nil {
			item.RestartPolicy = req.GetRestartPolicy()
		}
	}
	return item, true
}

func unixNanoTime(ns int64) *time.Time {
	if ns <= 0 {
		return nil
	}
	t := time.Unix(0, ns).UTC()
	return &t
}

func (r *statusReporter) enqueue(item statusclient.Item) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if mark, ok := r.acked[item.SandboxID]; ok && mark.seen && mark.seq >= item.StatusSeq {
		return
	}
	if prev, ok := r.pending[item.SandboxID]; ok && prev.StatusSeq > item.StatusSeq {
		return
	}
	r.pending[item.SandboxID] = item
}

func (r *statusReporter) flush() error {
	r.flushPendingAcks()
	items := r.take(config.StatusReportBatchSize())
	if len(items) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := r.client.Report(ctx, r.hostID, items)
	if err != nil {
		r.restore(items)
		return err
	}
	revoked := map[string]bool{}
	if resp != nil {
		for _, rv := range resp.Revoked {
			revoked[rv.SandboxID] = true
		}
	}
	acked := make([]statusclient.Item, 0, len(items))
	for _, item := range items {
		if !revoked[item.SandboxID] {
			acked = append(acked, item)
		}
	}
	r.ack(acked)
	if resp != nil && r.revoke != nil {
		for _, rv := range resp.Revoked {
			if pending := r.revoke(ctx, rv); pending != nil {
				r.mu.Lock()
				r.ackPending = append(r.ackPending, *pending)
				r.mu.Unlock()
			}
		}
	}
	return nil
}

func (r *statusReporter) flushPendingAcks() {
	r.mu.Lock()
	pending := append([]statusclient.ReclaimedItem(nil), r.ackPending...)
	r.ackPending = nil
	r.mu.Unlock()
	if len(pending) == 0 || r.client == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := r.client.AckOwnership(ctx, r.hostID, pending); err != nil &&
		!errors.Is(err, statusclient.ErrOwnershipUnsupported) {
		log.G(context.Background()).Warnf("sandbox status: retry ownership ack: %v", err)
		r.mu.Lock()
		r.ackPending = append(r.ackPending, pending...)
		r.mu.Unlock()
	}
}

func (r *statusReporter) take(n int) []statusclient.Item {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n <= 0 {
		n = 100
	}
	out := make([]statusclient.Item, 0, n)
	for id, item := range r.pending {
		if len(out) >= n {
			break
		}
		out = append(out, item)
		delete(r.pending, id)
	}
	return out
}

func (r *statusReporter) restore(items []statusclient.Item) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, item := range items {
		if prev, ok := r.pending[item.SandboxID]; ok && prev.StatusSeq > item.StatusSeq {
			continue
		}
		r.pending[item.SandboxID] = item
	}
}

func (r *statusReporter) ack(items []statusclient.Item) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, item := range items {
		prev := r.acked[item.SandboxID]
		if !prev.seen || prev.seq < item.StatusSeq {
			r.acked[item.SandboxID] = ackMark{seq: item.StatusSeq, seen: true}
		}
	}
}
