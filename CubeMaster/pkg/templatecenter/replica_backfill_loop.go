// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
)

// Template replica backfill loop.
//
// The sweep runs at startup, on every periodic tick, and shortly after a node
// becomes healthy and schedulable: until it holds a replica such a node cannot
// serve any existing template, so it should not wait for the next tick. Every
// run is the same idempotent sweep; a wake-up only changes when it happens.

const (
	// replicaBackfillLock is separate from imageJobReconcileLock: a push can
	// take minutes and must not make the image-job duties skip their tick.
	replicaBackfillLock = "cubemaster_templatecenter_replica_backfill_v1"

	replicaBackfillInterval = imageJobReconcileInterval
	// replicaBackfillDebounce batches nodes that come up together.
	replicaBackfillDebounce = 5 * time.Second
	// replicaBackfillCooldown is the minimum gap between the end of a sweep
	// and a woken one, so a flapping node cannot cause back-to-back sweeps.
	replicaBackfillCooldown = 30 * time.Second
	// replicaBackfillWakeRetries bounds the early retries after a wake-up: a
	// cubelet that just came up may still refuse the first push. After that
	// the periodic tick takes over.
	replicaBackfillWakeRetries = 3
)

var replicaBackfillOnce sync.Once

// startTemplateReplicaBackfill launches the backfill loop. It honours the
// image-job reconciler's kill switch, which has always covered this sweep.
func startTemplateReplicaBackfill(ctx context.Context) {
	if imageJobReconcileDisabled() {
		return
	}
	replicaBackfillOnce.Do(func() {
		// One slot is enough: a sweep covers every node, and a wake-up that
		// arrives during a sweep stays queued for the next one.
		wake := make(chan struct{}, 1)
		localcache.OnNodeSchedulable = func(string) {
			select {
			case wake <- struct{}{}:
			default:
			}
		}
		go runReplicaBackfillLoop(ctx, wake, runReplicaBackfillPass)
	})
}

// runReplicaBackfillPass performs one sweep under the backfill lock. When
// another CubeMaster replica holds the lock there is nothing to do: that
// replica watches the same nodes and is woken by them too.
func runReplicaBackfillPass(ctx context.Context) error {
	if !isReady() {
		return nil
	}
	ctx = detachTemplateImageJobContext(ctx, "template_replica_backfill", nil)
	err := withReconcileLock(ctx, replicaBackfillLock, func() error {
		return reconcileTemplateReplicaBackfill(ctx)
	})
	if err != nil && !errors.Is(err, errBackfillIncomplete) {
		log.G(ctx).WithFields(map[string]any{"component": "template_replica_backfill"}).
			Errorf("template replica backfill sweep: %v", err)
	}
	return err
}

// runReplicaBackfillLoop calls sweep until ctx is done.
func runReplicaBackfillLoop(ctx context.Context, wake <-chan struct{}, sweep func(context.Context) error) {
	ticker := time.NewTicker(replicaBackfillInterval)
	defer ticker.Stop()

	retries := 0
	for {
		err := sweep(ctx)
		cooldown := time.After(replicaBackfillCooldown)

		// Retry only what a wake-up started; a failed periodic sweep waits
		// for the next tick.
		var retry <-chan time.Time
		if err == nil {
			retries = 0
		} else if retries > 0 {
			retry = cooldown
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-retry:
			retries--
		case <-wake:
			retries = replicaBackfillWakeRetries
			for _, wait := range []<-chan time.Time{time.After(replicaBackfillDebounce), cooldown} {
				select {
				case <-ctx.Done():
					return
				case <-wait:
				}
			}
			// The sweep about to run covers every node that arrived meanwhile.
			select {
			case <-wake:
			default:
			}
		}
	}
}
