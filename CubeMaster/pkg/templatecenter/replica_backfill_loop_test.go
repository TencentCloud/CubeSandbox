// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"gorm.io/gorm"
)

// runBackfillLoopForTest runs the loop on a fake clock for total and returns
// when each sweep started. wakes are the offsets at which a node turns
// schedulable; sweep gets the zero-based sweep number.
func runBackfillLoopForTest(t *testing.T, total time.Duration, wakes []time.Duration, sweep func(n int) error) []time.Duration {
	t.Helper()
	var started []time.Duration
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		wake := make(chan struct{}, 1)
		go runReplicaBackfillLoop(ctx, wake, func(context.Context) error {
			started = append(started, time.Since(start))
			return sweep(len(started) - 1)
		})
		for _, at := range wakes {
			time.Sleep(at - time.Since(start))
			select {
			case wake <- struct{}{}:
			default:
			}
		}
		time.Sleep(total - time.Since(start))
		cancel()
		synctest.Wait()
	})
	return started
}

func TestReplicaBackfillLoop(t *testing.T) {
	ok := func(int) error { return nil }
	fail := func(int) error { return errors.New("push failed") }
	tests := []struct {
		name  string
		total time.Duration
		wakes []time.Duration
		sweep func(n int) error
		want  []time.Duration
	}{
		{
			name:  "periodic only",
			total: 11 * time.Minute,
			sweep: ok,
			want:  []time.Duration{0, 5 * time.Minute, 10 * time.Minute},
		},
		{
			name:  "failed periodic sweep waits for the tick",
			total: 6 * time.Minute,
			sweep: fail,
			want:  []time.Duration{0, 5 * time.Minute},
		},
		{
			name:  "nodes joining together share one sweep",
			total: 4 * time.Minute,
			wakes: []time.Duration{60 * time.Second, 62 * time.Second, 64 * time.Second},
			sweep: ok,
			want:  []time.Duration{0, 65 * time.Second},
		},
		{
			name:  "flapping node is held to the cooldown",
			total: 100 * time.Second,
			wakes: []time.Duration{60 * time.Second, 66 * time.Second, 72 * time.Second},
			sweep: ok,
			want:  []time.Duration{0, 65 * time.Second, 95 * time.Second},
		},
		{
			name:  "woken sweep retries a bounded number of times",
			total: 4 * time.Minute,
			wakes: []time.Duration{60 * time.Second},
			sweep: fail,
			want:  []time.Duration{0, 65 * time.Second, 95 * time.Second, 125 * time.Second, 155 * time.Second},
		},
		{
			name:  "retries stop after a success",
			total: 4 * time.Minute,
			wakes: []time.Duration{60 * time.Second},
			sweep: func(n int) error {
				if n == 1 {
					return errors.New("cubelet not ready")
				}
				return nil
			},
			want: []time.Duration{0, 65 * time.Second, 95 * time.Second},
		},
		{
			name:  "failed periodic sweep after a woken success waits for the tick",
			total: 8 * time.Minute,
			wakes: []time.Duration{60 * time.Second},
			sweep: func(n int) error {
				if n == 2 {
					return errors.New("db down")
				}
				return nil
			},
			want: []time.Duration{0, 65 * time.Second, 5 * time.Minute},
		},
		{
			// The node may have joined after the running sweep resolved its
			// targets, so the wake-up must survive it. The cooldown counts
			// from the end of the slow sweep.
			name:  "wake-up during a sweep runs another one",
			total: 4 * time.Minute,
			wakes: []time.Duration{60 * time.Second, 80 * time.Second},
			sweep: func(n int) error {
				if n == 1 {
					time.Sleep(time.Minute)
				}
				return nil
			},
			want: []time.Duration{0, 65 * time.Second, 155 * time.Second},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := runBackfillLoopForTest(t, tt.total, tt.wakes, tt.sweep)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("sweeps started at %v, want %v", got, tt.want)
			}
		})
	}
}

// The sweep reports templates it could not backfill, but one with no healthy
// node in scope is not a failure: retrying it early cannot help.
func TestReconcileTemplateReplicaBackfillReportsIncomplete(t *testing.T) {
	oldDB, origList, origJob := store.db, listBackfillDefinitions, backfillLatestJob
	t.Cleanup(func() {
		store.db, listBackfillDefinitions, backfillLatestJob = oldDB, origList, origJob
	})
	store.db = &gorm.DB{}
	jobErr := map[string]error{"tpl-bad": errors.New("db down"), "tpl-none": ErrNoTemplateNodes}
	backfillLatestJob = func(_ context.Context, id string) (*models.TemplateImageJob, error) {
		return nil, jobErr[id]
	}
	for id, want := range map[string]error{"tpl-bad": errBackfillIncomplete, "tpl-none": nil} {
		listBackfillDefinitions = func(context.Context, int) ([]backfillDefinition, error) {
			return []backfillDefinition{{TemplateID: id}}, nil
		}
		if err := reconcileTemplateReplicaBackfill(context.Background()); !errors.Is(err, want) {
			t.Fatalf("%s: err = %v, want %v", id, err, want)
		}
	}
}

// The callback must never block the node sync, however many nodes arrive.
func TestStartTemplateReplicaBackfillHooksNodeSchedulable(t *testing.T) {
	prev := localcache.OnNodeSchedulable
	t.Cleanup(func() {
		localcache.OnNodeSchedulable = prev
		replicaBackfillOnce = sync.Once{}
	})
	localcache.OnNodeSchedulable = nil

	t.Setenv(envImageJobReconcileDisabled, "true")
	startTemplateReplicaBackfill(t.Context())
	if localcache.OnNodeSchedulable != nil {
		t.Fatal("backfill started although the reconciler is disabled")
	}

	t.Setenv(envImageJobReconcileDisabled, "")
	startTemplateReplicaBackfill(t.Context())
	if localcache.OnNodeSchedulable == nil {
		t.Fatal("backfill did not register the node callback")
	}
	for range 100 {
		localcache.OnNodeSchedulable("node-new")
	}
}
