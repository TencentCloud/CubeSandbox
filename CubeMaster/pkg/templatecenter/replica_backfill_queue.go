// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
)

// These are hints, not a second source of truth. The periodic database sweep
// still covers queue overflow, a restart and failures that outlast retries.
var replicaBackfills = newBackfillQueue(imageJobReconcileBatch)

type backfillQueue struct {
	ready   chan backfillHint
	waiting chan struct{}
}

func newBackfillQueue(capacity int) *backfillQueue {
	return &backfillQueue{
		ready:   make(chan backfillHint, capacity),
		waiting: make(chan struct{}, capacity),
	}
}

type backfillHint struct {
	templateID, jobID string
	retries           int
}

func (q *backfillQueue) enqueue(h backfillHint) {
	select {
	case q.ready <- h:
	default:
	}
}

// The existing reconciler owns both paths. A targeted turn holds the same
// cross-master lock for at most one batch. Return to the queue after each
// batch so other templates and the normal sweep get a turn.
func (q *backfillQueue) run(ctx context.Context, h backfillHint) {
	if ctx.Err() != nil || !isReady() || earlyReplicaTarget() == 0 {
		return
	}
	batch := backfillBatch{jobID: h.jobID}
	acquired := false
	err := withImageJobReconcileLock(ctx, func() error {
		acquired = true
		d, err := GetDefinition(ctx, h.templateID)
		if errors.Is(err, ErrTemplateNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.Status != StatusReady || d.OriginSandboxID != "" {
			return nil
		}
		return batch.run(ctx, backfillDefinition{
			TemplateID:       d.TemplateID,
			InstanceType:     d.InstanceType,
			StorageBackend:   d.StorageBackend,
			RootfsArtifactID: d.RootfsArtifactID,
			RequestJSON:      d.RequestJSON,
		})
	})
	if err != nil {
		log.G(ctx).Warnf("queued replica backfill for template %s: %v", h.templateID, err)
	}
	if ctx.Err() != nil {
		return
	}
	if batch.prepared > 0 && batch.prepared < batch.missing {
		h.retries = 0
		q.enqueue(h)
	} else if !acquired || err != nil || batch.prepared < batch.missing {
		q.retry(ctx, h)
	}
}

// Lock contention or no progress. Do not block the reconciler, keep a
// database connection open or accumulate unbounded timers during an outage.
func (q *backfillQueue) retry(ctx context.Context, h backfillHint) {
	if h.retries >= 3 || ctx.Err() != nil {
		return
	}
	select {
	case q.waiting <- struct{}{}:
	default:
		return
	}
	delay := time.Second << h.retries
	h.retries++
	time.AfterFunc(delay, func() {
		defer func() { <-q.waiting }()
		if ctx.Err() == nil {
			q.enqueue(h)
		}
	})
}
