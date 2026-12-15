// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"context"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/buildstep"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/image"
)

// pullProgressSink turns the high-frequency pull-progress callbacks emitted by
// the image package into Redis live snapshots, and pushes the durable terminal
// snapshot to CubeMaster through the status callback.
//
// Writes to the shared Redis live-progress key
// (localcache.SetTemplateImageJobPullProgress), so a progress query served by
// ANY CubeMaster replica sees TC's live snapshot — this is what makes
// remote-mode progress reporting work without request affinity (design §9.4).
type pullProgressSink struct {
	ctx      context.Context
	jobID    string
	reporter *Reporter

	mu            sync.Mutex
	lastBytes     int64
	lastSpeedAt   time.Time
	lastSnap      image.PullProgress
	lastStep      buildstep.Progress
	lastStepAt    time.Time
	lastTTLAt     time.Time
	liveCleared   bool
	lastHeartbeat time.Time
}

var (
	cachePullProgress       = localcache.SetTemplateImageJobPullProgress
	updatePullProgressCache = localcache.SetTemplateImageJobPullProgressNoTTL
	deletePullProgressCache = localcache.DeleteTemplateImageJobPullProgress
	progressNow             = time.Now
)

const pullProgressFlushTimeout = 5 * time.Second

// pullProgressTTLRefreshInterval refreshes the Redis key's 1h TTL during
// multi-hour pulls or ext4 builds so a later HSET cannot recreate an expired
// key without a TTL.
const pullProgressTTLRefreshInterval = 30 * time.Minute

// buildStepCacheInterval throttles Redis writes for a running build step;
// step changes and completions are always written.
const buildStepCacheInterval = time.Second

// pullProgressHeartbeatInterval is how often a long pull also refreshes the
// job row's updated_at in the DB, not just the Redis live snapshot. Without
// this, a pull that runs longer than the reconciler's staleAfter (2h) leaves
// updated_at untouched and a HEALTHY build gets swept as FAILED mid-pull --
// after which the eventual BUILT callback flips FAILED back to BUILT. The
// interval must be comfortably below staleAfter.
const pullProgressHeartbeatInterval = 60 * time.Second

func newPullProgressSink(ctx context.Context, jobID string) *pullProgressSink {
	return &pullProgressSink{ctx: ctx, jobID: jobID}
}

// withReporter attaches a reporter so flush can persist the terminal snapshot
// through CubeMaster (TC never writes image_jobs directly).
func (s *pullProgressSink) withReporter(r *Reporter) *pullProgressSink {
	s.reporter = r
	return s
}

// onProgress is the image.ProgressFunc handed to PrepareSource. It is invoked
// from the streaming goroutines, so it must stay goroutine-safe.
func (s *pullProgressSink) onProgress(p image.PullProgress) {
	now := progressNow()

	s.mu.Lock()
	p.SpeedBPS = s.computeSpeedLocked(p.DownloadedBytes, now)
	s.lastSnap = p
	step := s.lastStep
	s.mu.Unlock()

	if !s.writeLive(p, step, now) {
		return
	}

	// Heartbeat: periodically persist an intermediate progress update to the
	// DB so updated_at keeps moving during a long pull. This is what stops the
	// reconciler from sweeping a healthy multi-hour pull as FAILED. Throttled
	// to pullProgressHeartbeatInterval so a fast pull does not hammer the DB.
	s.mu.Lock()
	dueHeartbeat := s.reporter != nil && (s.lastHeartbeat.IsZero() || now.Sub(s.lastHeartbeat) >= pullProgressHeartbeatInterval)
	if dueHeartbeat {
		s.lastHeartbeat = now
	}
	s.mu.Unlock()
	if dueHeartbeat {
		s.flushProgress(p)
	}
}

// onBuildStep is the buildstep.Func installed on the build context. Steps only
// live in the Redis snapshot; MySQL keeps the phase.
func (s *pullProgressSink) onBuildStep(p buildstep.Progress) {
	now := progressNow()
	s.mu.Lock()
	complete := p.Total > 0 && p.Done >= p.Total
	transition := p.Step != s.lastStep.Step || (complete && (s.lastStep.Total <= 0 || s.lastStep.Done < s.lastStep.Total))
	due := p.Step != s.lastStep.Step || p.Unit != s.lastStep.Unit ||
		(p.Total > 0 && p.Done >= p.Total) || now.Sub(s.lastStepAt) >= buildStepCacheInterval
	s.lastStep = p
	if due {
		s.lastStepAt = now
	}
	pull := s.lastSnap
	s.mu.Unlock()
	if due {
		s.writeLive(pull, p, now)
	}
	if transition && p.Step != "" && s.reporter != nil {
		// Progress events never change job state or block a build on retries.
		ctx, cancel := context.WithTimeout(s.ctx, time.Second)
		defer cancel()
		s.reporter.reportBuildStep(ctx, s.jobID, p.Step, complete)
	}
}

// writeLive stores the whole live snapshot: every write sets all tagged fields
// of the Redis hash via AddFlat, so pull and step state always travel together.
func (s *pullProgressSink) writeLive(p image.PullProgress, step buildstep.Progress, now time.Time) bool {
	s.mu.Lock()
	cacheWithTTL := s.lastTTLAt.IsZero() || now.Sub(s.lastTTLAt) >= pullProgressTTLRefreshInterval
	s.liveCleared = false
	s.mu.Unlock()

	progress := &basetypes.TemplateImageJobPullProgressMap{
		JobID:               s.jobID,
		PullTotalBytes:      p.TotalBytes,
		PullDownloadedBytes: p.DownloadedBytes,
		PullTotalLayers:     int32(p.TotalLayers),
		PullCompletedLayers: int32(p.CompletedLayers),
		PullSpeedBPS:        p.SpeedBPS,
		UpdatedAtMs:         now.UnixMilli(),
		BuildStep:           step.Step,
		BuildStepUnit:       step.Unit,
		BuildStepDone:       step.Done,
		BuildStepTotal:      step.Total,
	}

	cacheFn := updatePullProgressCache
	if cacheWithTTL {
		cacheFn = cachePullProgress
	}
	if err := cacheFn(s.ctx, progress); err != nil {
		log.G(s.ctx).Debugf("cache pull progress for job %s failed: %v", s.jobID, err)
		return false
	}
	if cacheWithTTL {
		s.mu.Lock()
		s.lastTTLAt = now
		s.mu.Unlock()
	}
	return true
}

// clearLive drops the Redis live snapshot once the build steps are over, so a
// finished step is not shown in the phases CubeMaster runs after BUILT. It is
// idempotent until the next writeLive so explicit clear + defer clear only
// issue one DEL.
func (s *pullProgressSink) clearLive() {
	if s == nil {
		return
	}
	s.mu.Lock()
	alreadyCleared := s.liveCleared
	s.liveCleared = true
	s.lastStep = buildstep.Progress{}
	s.lastTTLAt = time.Time{}
	s.mu.Unlock()
	if alreadyCleared {
		return
	}
	ctx, cancel := s.flushContext()
	defer cancel()
	if err := deletePullProgressCache(ctx, s.jobID); err != nil {
		log.G(s.ctx).Warnf("delete pull progress cache for job %s failed: %v", s.jobID, err)
	}
}

// flushProgress persists an intermediate (non-terminal) progress update through
// CubeMaster. Best-effort: a transient callback failure must not fail the pull,
// and the next heartbeat retries. Unlike flush (terminal), this carries no
// status/phase transition semantics -- only refreshed progress + updated_at.
func (s *pullProgressSink) flushProgress(p image.PullProgress) {
	if s.reporter == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), pullProgressFlushTimeout)
	defer cancel()
	values := map[string]any{
		"pull_total_bytes":      p.TotalBytes,
		"pull_downloaded_bytes": p.DownloadedBytes,
		"pull_total_layers":     p.TotalLayers,
		"pull_completed_layers": p.CompletedLayers,
		"pull_speed_bps":        p.SpeedBPS,
	}
	if err := s.reporter.Report(ctx, s.jobID, values); err != nil {
		log.G(s.ctx).Debugf("heartbeat progress report for job %s failed: %v", s.jobID, err)
	}
}

// flush pushes the latest snapshot to CubeMaster as the durable terminal value
// and drops the Redis live snapshot. completed must only be true when the pull
// actually succeeded, so failure paths keep partial numbers honest.
func (s *pullProgressSink) flush(completed bool) {
	s.mu.Lock()
	p := s.lastSnap
	s.mu.Unlock()

	if completed && p.TotalBytes > 0 {
		p.DownloadedBytes = p.TotalBytes
	}
	if completed && p.TotalLayers > 0 {
		p.CompletedLayers = p.TotalLayers
	}
	p.SpeedBPS = 0
	// Later build steps recreate the live snapshot, so they must carry the
	// final pull numbers and set a fresh TTL.
	s.mu.Lock()
	s.lastSnap = p
	s.lastTTLAt = time.Time{}
	s.liveCleared = true
	s.mu.Unlock()

	flushCtx, cancel := s.flushContext()
	defer cancel()

	if s.reporter != nil {
		if err := s.reporter.Report(flushCtx, s.jobID, map[string]any{
			"pull_total_bytes":      p.TotalBytes,
			"pull_downloaded_bytes": p.DownloadedBytes,
			"pull_total_layers":     p.TotalLayers,
			"pull_completed_layers": p.CompletedLayers,
			"pull_speed_bps":        int64(0),
		}); err != nil {
			log.G(s.ctx).Warnf("flush pull progress for job %s failed: %v", s.jobID, err)
		}
	}
	if err := deletePullProgressCache(flushCtx, s.jobID); err != nil {
		log.G(s.ctx).Warnf("delete pull progress cache for job %s failed: %v", s.jobID, err)
	}
}

func (s *pullProgressSink) flushContext() (context.Context, context.CancelFunc) {
	if s.ctx == nil {
		return context.WithTimeout(context.Background(), pullProgressFlushTimeout)
	}
	return context.WithTimeout(context.WithoutCancel(s.ctx), pullProgressFlushTimeout)
}

// computeSpeedLocked derives bytes/sec from the delta against the previous
// snapshot. The caller must hold s.mu.
func (s *pullProgressSink) computeSpeedLocked(downloaded int64, now time.Time) int64 {
	defer func() {
		s.lastBytes = downloaded
		s.lastSpeedAt = now
	}()
	if s.lastSpeedAt.IsZero() {
		return 0
	}
	dt := now.Sub(s.lastSpeedAt).Seconds()
	if dt <= 0 {
		return 0
	}
	delta := downloaded - s.lastBytes
	if delta <= 0 {
		return 0
	}
	return int64(float64(delta) / dt)
}
