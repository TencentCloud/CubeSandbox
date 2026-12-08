// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"context"
	"testing"
	"time"

	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/buildstep"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/image"
)

type liveWriteRecord struct {
	withTTL  bool
	progress basetypes.TemplateImageJobPullProgressMap
}

type liveDeleteRecord struct {
	jobID  string
	ctxErr error
}

type progressCacheSpy struct {
	writes  []liveWriteRecord
	deletes []liveDeleteRecord
	now     time.Time
}

func stubProgressCache(t *testing.T, start time.Time) *progressCacheSpy {
	t.Helper()
	spy := &progressCacheSpy{now: start}

	origSet := cachePullProgress
	origUpdate := updatePullProgressCache
	origDelete := deletePullProgressCache
	origNow := progressNow

	cachePullProgress = func(_ context.Context, progress *basetypes.TemplateImageJobPullProgressMap) error {
		spy.writes = append(spy.writes, liveWriteRecord{withTTL: true, progress: *progress})
		return nil
	}
	updatePullProgressCache = func(_ context.Context, progress *basetypes.TemplateImageJobPullProgressMap) error {
		spy.writes = append(spy.writes, liveWriteRecord{withTTL: false, progress: *progress})
		return nil
	}
	deletePullProgressCache = func(ctx context.Context, jobID string) error {
		spy.deletes = append(spy.deletes, liveDeleteRecord{jobID: jobID, ctxErr: ctx.Err()})
		return nil
	}
	progressNow = func() time.Time { return spy.now }

	t.Cleanup(func() {
		cachePullProgress = origSet
		updatePullProgressCache = origUpdate
		deletePullProgressCache = origDelete
		progressNow = origNow
	})
	return spy
}

func TestPullProgressSinkOnBuildStepThrottling(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	spy := stubProgressCache(t, t0)

	sink := newPullProgressSink(context.Background(), "job-step")
	// Seed completed pull state so we verify build-step writes preserve it.
	sink.onProgress(image.PullProgress{
		TotalBytes:      1000,
		DownloadedBytes: 1000,
		TotalLayers:     5,
		CompletedLayers: 5,
	})
	sink.flush(true)
	spy.writes = nil
	spy.deletes = nil

	// 1. First step writes immediately with a fresh TTL (since flush cleared cacheTTLSet)
	// and carries the completed pull numbers.
	sink.onBuildStep(buildstep.Progress{Step: "apply", Unit: buildstep.UnitLayers, Done: 1, Total: 5})
	if len(spy.writes) != 1 {
		t.Fatalf("after first step: writes = %d, want 1", len(spy.writes))
	}
	if !spy.writes[0].withTTL {
		t.Fatalf("first write after flush should set TTL")
	}
	if got := spy.writes[0].progress; got.BuildStep != "apply" || got.BuildStepDone != 1 || got.PullDownloadedBytes != 1000 || got.PullCompletedLayers != 5 {
		t.Fatalf("unexpected first write: %+v", got)
	}

	// 2. Same step within buildStepCacheInterval is throttled.
	spy.now = t0.Add(500 * time.Millisecond)
	sink.onBuildStep(buildstep.Progress{Step: "apply", Unit: buildstep.UnitLayers, Done: 2, Total: 5})
	if len(spy.writes) != 1 {
		t.Fatalf("throttled update should not write, got %d writes", len(spy.writes))
	}

	// 3. Once buildStepCacheInterval elapses, the next update writes without re-setting TTL.
	spy.now = t0.Add(buildStepCacheInterval)
	sink.onBuildStep(buildstep.Progress{Step: "apply", Unit: buildstep.UnitLayers, Done: 3, Total: 5})
	if len(spy.writes) != 2 {
		t.Fatalf("after interval: writes = %d, want 2", len(spy.writes))
	}
	if spy.writes[1].withTTL {
		t.Fatalf("subsequent write should use NoTTL")
	}
	if spy.writes[1].progress.BuildStepDone != 3 {
		t.Fatalf("after interval: done = %d, want 3", spy.writes[1].progress.BuildStepDone)
	}

	// 4. Completion (Done >= Total) bypasses throttle immediately.
	spy.now = t0.Add(buildStepCacheInterval + 100*time.Millisecond)
	sink.onBuildStep(buildstep.Progress{Step: "apply", Unit: buildstep.UnitLayers, Done: 5, Total: 5})
	if len(spy.writes) != 3 {
		t.Fatalf("completion should bypass throttle: writes = %d, want 3", len(spy.writes))
	}
	if spy.writes[2].progress.BuildStepDone != 5 {
		t.Fatalf("completion write: done = %d, want 5", spy.writes[2].progress.BuildStepDone)
	}

	// 5. Step change bypasses throttle immediately.
	spy.now = t0.Add(buildStepCacheInterval + 200*time.Millisecond)
	sink.onBuildStep(buildstep.Progress{Step: "mkfs", Unit: buildstep.UnitBytes, Done: 0, Total: 4096})
	if len(spy.writes) != 4 {
		t.Fatalf("step change should bypass throttle: writes = %d, want 4", len(spy.writes))
	}
	if spy.writes[3].progress.BuildStep != "mkfs" || spy.writes[3].progress.BuildStepUnit != buildstep.UnitBytes {
		t.Fatalf("step change write = %+v", spy.writes[3].progress)
	}

	// 6. Unit change on the same step bypasses throttle immediately.
	spy.now = t0.Add(buildStepCacheInterval + 300*time.Millisecond)
	sink.onBuildStep(buildstep.Progress{Step: "mkfs", Unit: buildstep.UnitPercent, Done: 10, Total: 100})
	if len(spy.writes) != 5 {
		t.Fatalf("unit change should bypass throttle: writes = %d, want 5", len(spy.writes))
	}
	if spy.writes[4].progress.BuildStepUnit != buildstep.UnitPercent || spy.writes[4].progress.BuildStepDone != 10 {
		t.Fatalf("unit change write = %+v", spy.writes[4].progress)
	}

	// 7. Once pullProgressTTLRefreshInterval elapses, the next write refreshes
	// the Redis key TTL so long builds cannot recreate an expired key without TTL.
	spy.now = t0.Add(pullProgressTTLRefreshInterval)
	sink.onBuildStep(buildstep.Progress{Step: "mkfs", Unit: buildstep.UnitPercent, Done: 50, Total: 100})
	if len(spy.writes) != 6 {
		t.Fatalf("after TTL refresh interval: writes = %d, want 6", len(spy.writes))
	}
	if !spy.writes[5].withTTL {
		t.Fatalf("write after pullProgressTTLRefreshInterval should refresh TTL")
	}
}

func TestPullProgressSinkClearLive(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	spy := stubProgressCache(t, t0)

	// Nil receiver must be a safe no-op.
	var nilSink *pullProgressSink
	nilSink.clearLive()
	if len(spy.deletes) != 0 {
		t.Fatalf("nil sink clearLive should not delete, got %+v", spy.deletes)
	}

	ctx, cancel := context.WithCancel(context.Background())
	sink := newPullProgressSink(ctx, "job-clear")
	sink.onBuildStep(buildstep.Progress{Step: "upload", Unit: buildstep.UnitBytes, Done: 512, Total: 1024})
	if len(spy.writes) != 1 || !spy.writes[0].withTTL {
		t.Fatalf("expected initial TTL write, got %+v", spy.writes)
	}

	// Even when the build context is canceled, clearLive detaches cancellation
	// so the Redis snapshot is still deleted.
	cancel()
	sink.clearLive()
	// A second clearLive (e.g. deferred after explicit clear) must not issue a duplicate DEL.
	sink.clearLive()

	if len(spy.deletes) != 1 {
		t.Fatalf("clearLive deletes = %d, want 1", len(spy.deletes))
	}
	if spy.deletes[0].jobID != "job-clear" || spy.deletes[0].ctxErr != nil {
		t.Fatalf("unexpected delete record: %+v", spy.deletes[0])
	}

	// After clearLive, lastStep and lastTTLAt are reset: a subsequent write
	// sets TTL again, re-arms clearLive, and carries no stale step if written via onProgress.
	sink.ctx = context.Background()
	sink.onProgress(image.PullProgress{TotalBytes: 100, DownloadedBytes: 50})
	if len(spy.writes) != 2 {
		t.Fatalf("expected post-clear write, got %d", len(spy.writes))
	}
	if !spy.writes[1].withTTL {
		t.Fatalf("first write after clearLive should re-establish TTL")
	}
	if spy.writes[1].progress.BuildStep != "" || spy.writes[1].progress.BuildStepDone != 0 {
		t.Fatalf("post-clear write carried stale step: %+v", spy.writes[1].progress)
	}
	sink.clearLive()
	if len(spy.deletes) != 2 {
		t.Fatalf("clearLive after new write: deletes = %d, want 2", len(spy.deletes))
	}
}
