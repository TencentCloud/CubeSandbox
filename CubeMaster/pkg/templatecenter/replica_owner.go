// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The normal (already asynchronous) job still owns outstanding RPCs. The
// advisory lock lets another master distinguish live work from a crashed
// owner without retaining a transaction or introducing a durable queue.
var heldReplicaSessions atomic.Int32

func reserveReplicaSession() bool {
	db, err := store.db.DB()
	if err != nil {
		return false
	}
	limit := 8
	if maxOpen := db.Stats().MaxOpenConnections; maxOpen > 0 {
		limit = min(limit, maxOpen/4)
	}
	// Never exhaust the same pool needed to persist a worker's results.
	if int(heldReplicaSessions.Add(1)) > limit {
		heldReplicaSessions.Add(-1)
		return false
	}
	return true
}

func tryReplicaLock(ctx context.Context, jobID string) (*pinnedLock, error) {
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return tryPinnedLock(probe, normalizeArtifactLockName("replica_build_"+jobID))
}

// The publishing worker acquires the lock before exposing the definition.
// Only probe incomplete builds, including ones published by another master.
func checkReplicaOwner(ctx context.Context, job *models.TemplateImageJob) error {
	if job.Operation != JobOperationCreate || job.Status != JobStatusReady || job.ReadyNodeCount >= job.ExpectedNodeCount {
		return nil
	}
	lock, err := tryReplicaLock(ctx, job.JobID)
	if err != nil {
		return err
	}
	if lock == nil {
		return fmt.Errorf("%w: template %s still preparing replicas", ErrTemplateAttemptInProgress, job.TemplateID)
	}
	return lock.release()
}

// Workers already in flight at publication share this context. Drain pooled
// writes before exposing READY. Subsequent mutations must use the actual
// session owning the advisory lock: checking it and then writing through a
// different pool connection leaves a race with a replacement master.
type replicaOwnerKey struct{}
type replicaOwner struct {
	mu        sync.RWMutex
	sessionMu sync.Mutex
	writes    chan replicaMutation
	lock      *pinnedLock
	cancel    context.CancelCauseFunc
	done      chan struct{}
}

var errReplicaOwnershipLost = errors.New("replica build lost its database session")

func (o *replicaOwner) bind(ctx context.Context) context.Context {
	child, cancel := context.WithCancelCause(ctx)
	o.cancel = cancel
	return context.WithValue(child, replicaOwnerKey{}, o)
}

func withReplicaWriter(ctx context.Context, write func(*gorm.DB) error) error {
	o, _ := ctx.Value(replicaOwnerKey{}).(*replicaOwner)
	if o != nil {
		o.mu.RLock()
		defer o.mu.RUnlock()
		if o.lock != nil {
			o.sessionMu.Lock()
			defer o.sessionMu.Unlock()
			// A pinned connection permits one active result set. Keep the
			// critical section to a single statement and never hold it for RPCs.
			return write(o.session(ctx))
		}
	}
	return write(store.db.WithContext(ctx))
}

func (o *replicaOwner) session(ctx context.Context) *gorm.DB {
	return o.lock.db.Session(&gorm.Session{Context: ctx, SkipDefaultTransaction: true, NewDB: true})
}

func (o *replicaOwner) acquire(ctx context.Context, id string) bool {
	if !reserveReplicaSession() {
		return false
	}
	lock, err := tryReplicaLock(ctx, id)
	if err != nil || lock == nil {
		heldReplicaSessions.Add(-1)
		if err != nil {
			log.G(ctx).Warnf("defer early publication for job %s: %v", id, err)
		}
		return false
	}
	o.mu.Lock()
	o.lock = lock
	o.writes = make(chan replicaMutation, replicaWriteBatch)
	o.mu.Unlock()
	o.done = make(chan struct{})
	// Bound in-flight RPCs even when a slow node produces no database writes.
	go func() {
		defer close(o.done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case item := <-o.writes:
				o.flush(ctx, item)
			case <-ticker.C:
				if err := o.check(ctx); err != nil {
					return
				}
			}
		}
	}()
	return true
}

func (o *replicaOwner) check(ctx context.Context) error {
	o.sessionMu.Lock()
	defer o.sessionMu.Unlock()
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := o.lock.ping(probe); err != nil {
		cause := errors.Join(errReplicaOwnershipLost, err)
		o.cancel(cause)
		return cause
	}
	return context.Cause(ctx)
}

func (o *replicaOwner) close() error {
	if o.cancel != nil {
		o.cancel(nil)
	}
	if o.lock == nil {
		return nil
	}
	<-o.done
	heldReplicaSessions.Add(-1)
	return o.lock.release()
}

// Each worker has at most one outstanding write. Coalesce concurrent
// requests on the owning session without waiting for a batch to fill.
const replicaWriteBatch = 64

type replicaMutation struct {
	row  *models.TemplateReplica
	done chan error
}

func (o *replicaOwner) persist(ctx context.Context, templateID, instanceType string, r ReplicaStatus) error {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.lock == nil {
		return upsertReplicaTx(store.db.WithContext(ctx), templateID, instanceType, r)
	}
	// Fresh local builds immediately replace DISTRIBUTED with SNAPSHOTTING
	// before the next RPC. Keep the artifact placement, skip the transient row.
	if r.Phase == ReplicaPhaseDistributed {
		return nil
	}
	w := replicaMutation{row: replicaStatusToModel(templateID, instanceType, r), done: make(chan error, 1)}
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case o.writes <- w:
	}
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case err := <-w.done:
		return err
	}
}

func (o *replicaOwner) flush(ctx context.Context, first replicaMutation) {
	n := min(len(o.writes)+1, replicaWriteBatch)
	rows := make([]*models.TemplateReplica, n)
	batch := make([]replicaMutation, n)
	batch[0] = first
	for i := 1; i < n; i++ {
		batch[i] = <-o.writes
	}
	for i := range batch {
		rows[i] = batch[i].row
	}
	err := o.writeRows(ctx, rows)
	// A bad row must not suppress other workers' successful results. Retry
	// individually only if the same lock-owning connection is still alive.
	if err != nil && o.check(ctx) == nil && len(batch) > 1 {
		for i, w := range batch {
			w.done <- o.writeRows(ctx, rows[i:i+1])
		}
		return
	}
	for _, w := range batch {
		w.done <- err
	}
}

func (o *replicaOwner) writeRows(ctx context.Context, rows []*models.TemplateReplica) error {
	o.sessionMu.Lock()
	defer o.sessionMu.Unlock()
	return o.session(ctx).Omit("DeletedAt").Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "template_id"}, {Name: "node_id"}},
		UpdateAll: true,
	}).Create(&rows).Error
}
