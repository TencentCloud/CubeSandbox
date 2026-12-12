// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package build implements the core template building logic for CubeTemplateCenter.
// It ONLY does the build work (pull image, mkfs ext4) and reports status back
// to CubeMaster via HTTP callback.
package build

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/buildstep"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/cube_egress_ca"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/image"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/lock"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/s3store"
	cubelog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"gorm.io/gorm"
)

// artifactBuildLocks serializes concurrent same-spec builds (fingerprint) in
// this process. The DB advisory lock is per connection, so two goroutines
// here could otherwise both hold it.
var artifactBuildLocks = newKeyedMutex()

var (
	getDB                = templatecenter.GetDB
	ensureBuildPreflight = image.EnsureArtifactBuildPreflight
	prepareBuildSource   = image.PrepareSource
	buildExt4Artifact    = image.BuildExt4
	checkBuildJobActive  = buildJobActive
)

// keyedMutex is a per-key mutex set with automatic cleanup of idle entries.
type keyedMutex struct {
	mu    sync.Mutex
	items map[string]*keyedMutexItem
}

type keyedMutexItem struct {
	token chan struct{}
	refs  int
}

func newKeyedMutex() *keyedMutex {
	return &keyedMutex{items: make(map[string]*keyedMutexItem)}
}

func (k *keyedMutex) acquireItem(key string) *keyedMutexItem {
	k.mu.Lock()
	defer k.mu.Unlock()
	it, ok := k.items[key]
	if !ok {
		it = &keyedMutexItem{token: make(chan struct{}, 1)}
		k.items[key] = it
	}
	it.refs++
	return it
}

func (k *keyedMutex) releaseItem(key string, it *keyedMutexItem) {
	k.mu.Lock()
	defer k.mu.Unlock()
	it.refs--
	if it.refs == 0 {
		delete(k.items, key)
	}
}

// Lock acquires the mutex for key and returns the unlock function.
func (k *keyedMutex) Lock(key string) func() {
	unlock, _ := k.LockContext(context.Background(), key, 0, nil)
	return unlock
}

// LockContext is Lock that gives up when ctx is done or when onWait, called
// every interval while waiting, returns an error.
func (k *keyedMutex) LockContext(ctx context.Context, key string, interval time.Duration, onWait func() error) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	it := k.acquireItem(key)
	var tick <-chan time.Time
	if interval > 0 && onWait != nil {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		tick = ticker.C
	}
	for {
		select {
		case it.token <- struct{}{}:
			return func() {
				<-it.token
				k.releaseItem(key, it)
			}, nil
		case <-ctx.Done():
			k.releaseItem(key, it)
			return nil, ctx.Err()
		case <-tick:
			if err := onWait(); err != nil {
				k.releaseItem(key, it)
				return nil, err
			}
		}
	}
}

// Build is the TC-only entry point for template building.
//
// What TC does:
//   - Pull image (image.PrepareSource)
//   - Compute fingerprint + artifact ID (same helpers as local mode)
//   - Build ext4 (image.BuildExt4), baking envd + CubeEgress CA into rootfs
//   - Report status back to CubeMaster via HTTP callback
//
// What TC does NOT do (CubeMaster's job):
//   - Parameter validation (instance_type / image_ref legality)
//   - Write image_jobs (status updates arrive via the callback handler)
//   - Write rootfs_artifacts / template_definitions (the BUILT report carries
//     the artifact metadata in result_json; CubeMaster finalizes the record
//     when it resumes the job for distribution)
//   - Distribute artifact to Cubelet nodes
func Build(ctx context.Context, jobID string, req *types.CreateTemplateFromImageReq, downloadBaseURL string, envdSHA string, envdData []byte) (err error) {
	requestID := ""
	if req.Request != nil {
		requestID = req.Request.RequestID
	}
	ctx, buildSpan := telemetry.Start(ctx, telemetry.SpanTemplateImageBuild, trace.WithAttributes(
		attribute.String(telemetry.AttrJobID, jobID),
		attribute.String(telemetry.AttrTemplateID, req.TemplateID),
		attribute.String(telemetry.AttrRequestID, requestID),
	))
	defer func() { telemetry.End(buildSpan, err) }()

	logger := log.G(ctx).WithFields(map[string]any{
		"job_id":      jobID,
		"template_id": req.TemplateID,
		"image":       req.SourceImageRef,
	})

	reporter := NewReporter()
	defer reporter.Close()

	reportPhase := func(phase string, progress int) {
		reportBuildPhase(ctx, reporter, jobID, logger, phase, progress)
	}
	reportFailed := func(phase, errMsg string) {
		reportBuildFailed(ctx, reporter, jobID, logger, phase, errMsg)
	}
	// Native and dockerless pulls download layers inside BuildExt4, so the
	// pull is over when the last layer lands, not when PrepareSource returns.
	markUnpacking := sync.OnceFunc(func() {
		reportPhase(templatecenter.JobPhaseUnpacking, 20)
	})

	// Step 1: Preflight. Assert mkfs.ext4/truncate/cp (and losetup et al. when
	// loop-mount is enabled) exist and that mkfs.ext4 supports -d BEFORE
	// spending minutes pulling an image, so a misconfigured host fails fast
	// at PULLING with a clear message instead of deep inside BUILDING_EXT4.
	s3Client, s3CfgEnabled := SharedS3Client()
	if err := sharedS3.initErr; err != nil {
		// No build phase has started; this is a storage initialization failure.
		reportFailed("", err.Error())
		return err
	}
	reportPhase(templatecenter.JobPhasePulling, 5)
	defer reporter.StartHeartbeat(ctx, jobID, buildHeartbeatInterval)()
	if err := ensureBuildPreflight(ctx); err != nil {
		errMsg := fmt.Sprintf("build preflight fail: %v", err)
		logger.Errorf(errMsg)
		reportFailed(templatecenter.JobPhasePulling, errMsg)
		return fmt.Errorf("build preflight: %w", err)
	}

	// Step 2: Pull image. Progress callbacks stream into the shared Redis
	// live-snapshot sink so any CubeMaster replica can serve the progress query.
	pullProgress := newPullProgressSink(ctx, jobID).withReporter(reporter)
	prepareCtx, prepareSpan := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateImagePrepareSource,
		trace.WithAttributes(attribute.String(telemetry.AttrJobID, jobID)))
	source, err := prepareBuildSource(prepareCtx, image.SourceSpec{
		ImageRef:         req.SourceImageRef,
		RegistryUsername: req.RegistryUsername,
		RegistryPassword: req.RegistryPassword,
		DownloadBaseURL:  downloadBaseURL,
		OnPullProgress:   pullProgress.onProgress,
	})
	if source != nil {
		prepareSpan.SetAttributes(
			attribute.String(telemetry.AttrExportMode, source.ExportMode.Name()),
			attribute.Bool(telemetry.AttrPullDeferred, source.ExportMode != image.ExportModeDocker),
		)
	}
	telemetry.End(prepareSpan, err)
	if err != nil {
		pullProgress.flush(false)
		errMsg := fmt.Sprintf("pull image fail: %v", err)
		logger.Errorf(errMsg)
		reportFailed(templatecenter.JobPhasePulling, errMsg)
		return fmt.Errorf("pull image: %w", err)
	}
	if source.Cleanup != nil {
		// Cleanup must run even if the build was canceled.
		cleanupBase := telemetry.DetachTrace(context.Background(), ctx)
		defer func() {
			cleanupCtx, cleanupSpan := telemetry.StartIfTraced(cleanupBase, telemetry.SpanTemplateArtifactCleanup,
				trace.WithAttributes(attribute.String(telemetry.AttrJobID, jobID)))
			source.Cleanup(cleanupCtx)
			telemetry.End(cleanupSpan, nil)
		}()
	}
	// Docker/Podman engine pulls complete inside PrepareSource; dockerless and
	// native modes keep streaming during BuildExt4, so their flush waits.
	// Only native mode knows TotalLayers up front from the manifest; dockerless
	// and docker parsers count layers lazily as stdout lines appear, so they
	// must not infer pull completion from CompletedLayers >= TotalLayers.
	pullProgressFlushed := false
	switch source.ExportMode {
	case image.ExportModeDocker:
		pullProgress.flush(true)
		pullProgressFlushed = true
		markUnpacking()
	case image.ExportModeNative:
		baseOnProgress := source.OnPullProgress
		source.OnPullProgress = func(p image.PullProgress) {
			if baseOnProgress != nil {
				baseOnProgress(p)
			}
			if p.TotalLayers > 0 && p.CompletedLayers >= p.TotalLayers {
				markUnpacking()
			}
		}
	case image.ExportModeDockerless:
		source.OnPullComplete = markUnpacking
	}

	// Step 3: Resolve envd payload (same validation as local mode)
	var envdPayload *templatecenter.EnvdInjectionPayload
	if len(envdData) > 0 {
		envdPayload, err = templatecenter.NewEnvdInjectionPayloadFromBytes(envdData)
		if err != nil {
			if !pullProgressFlushed {
				pullProgress.flush(false)
				pullProgressFlushed = true
			}
			errMsg := fmt.Sprintf("validate envd payload fail: %v", err)
			logger.Errorf(errMsg)
			reportFailed("", errMsg)
			return fmt.Errorf("validate envd payload: %w", err)
		}
		// Trust the locally computed digest over the caller-supplied one.
		envdSHA = envdPayload.SHA256
	}

	// Step 4: Resolve CubeEgress CA (nil WithCubeCA defaults to true, same as
	// resolveWithCubeCA in local mode)
	withCubeCA := req.WithCubeCA == nil || *req.WithCubeCA
	caPEM, caFingerprint, err := LoadCubeEgressCA(ctx, withCubeCA)
	if err != nil {
		if !pullProgressFlushed {
			pullProgress.flush(false)
			pullProgressFlushed = true
		}
		errMsg := fmt.Sprintf("load cube egress CA fail: %v", err)
		logger.Errorf(errMsg)
		reportFailed("", errMsg)
		return fmt.Errorf("load cube egress CA: %w", err)
	}

	// Step 5: Fingerprint + artifact ID (identical to local mode so artifact
	// dedup stays compatible across build modes)
	fingerprint := templatecenter.BuildTemplateSpecFingerprintWithEnvdSHA(req, source.Digest, caFingerprint, envdSHA)
	artifactID := templatecenter.BuildArtifactID(fingerprint)
	if err := reporter.Report(ctx, jobID, map[string]any{
		"artifact_id":               artifactID,
		"template_spec_fingerprint": fingerprint,
		"source_image_digest":       source.Digest,
	}); err != nil {
		logger.Warnf("report fingerprint fail: %v", err)
	}

	// Step 6: Serialize same-spec builds (fingerprint, not artifactID — the
	// latter includes a UUID). The in-process lock protects filesystem work
	// between goroutines; the DB session lock excludes sibling TC replicas.
	// DB-less tests use only the in-process mutex. After waiting, reuse a
	// READY artifact another job already produced.
	_, waitSpan := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateImageBuildLockWait,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrTemplateID, req.TemplateID),
		))
	// While waiting, keep the job's updated_at moving so the reconciler does
	// not sweep a healthy waiter, and stop if the job has already ended.
	waitStarted := time.Now()
	lastBeat := waitStarted
	onWait := func() error {
		if time.Since(lastBeat) < lockWaitHeartbeatInterval {
			return nil
		}
		lastBeat = time.Now()
		active, status, err := checkBuildJobActive(ctx, jobID)
		if err != nil {
			logger.Warnf("check build job status while waiting: %v", err)
		} else if !active {
			return fmt.Errorf("%w: status is %s", errBuildJobNotActive, status)
		}
		logger.Infof("waiting for a same-spec build to finish: fingerprint=%s waited=%s",
			fingerprint[:min(16, len(fingerprint))], time.Since(waitStarted).Round(time.Second))
		phase, progress := reporter.CurrentPhase()
		reportPhase(phase, progress)
		return nil
	}
	abortWait := func(err error) error {
		telemetry.End(waitSpan, err)
		if errors.Is(err, errBuildJobNotActive) {
			logger.Warnf("stop waiting for a same-spec build: %v", err)
			return err
		}
		reportFailed("", fmt.Sprintf("wait for a same-spec build: %v", err))
		return err
	}

	unlockLocal, err := artifactBuildLocks.LockContext(ctx, fingerprint, buildLockPollInterval, onWait)
	if err != nil {
		return abortWait(err)
	}
	defer unlockLocal()

	db := getDB()
	if db == nil {
		telemetry.End(waitSpan, nil)
		return runBuildLocked(ctx, jobID, req, artifactID, fingerprint, source, reporter, caPEM, caFingerprint, envdPayload, pullProgress, pullProgressFlushed, s3CfgEnabled, s3Client, logger)
	}

	// Wait for the cross-instance lock, reusing any artifact published in the meantime.
	for {
		acquired := false
		err := lock.WithBuildLock(ctx, db, fingerprint, func() error {
			acquired = true
			telemetry.End(waitSpan, nil)
			return runBuildLocked(ctx, jobID, req, artifactID, fingerprint, source, reporter, caPEM, caFingerprint, envdPayload, pullProgress, pullProgressFlushed, s3CfgEnabled, s3Client, logger)
		})
		if acquired {
			return err
		}
		if !errors.Is(err, lock.ErrBuildInProgress) {
			return abortWait(err)
		}
		logger.Infof("another replica is building spec %s, waiting to reuse", fingerprint[:16])

		if existing, ok := reuseExistingArtifact(ctx, db, fingerprint, s3CfgEnabled, s3Client); ok {
			waitSpan.SetAttributes(attribute.Bool(telemetry.AttrReused, true))
			telemetry.End(waitSpan, nil)
			return reportExistingArtifact(ctx, jobID, existing, fingerprint, source, reporter, caPEM, caFingerprint, s3CfgEnabled, s3Client, logger)
		}

		select {
		case <-ctx.Done():
			return abortWait(ctx.Err())
		case <-time.After(buildLockPollInterval):
		}
		if ctx.Err() != nil {
			return abortWait(ctx.Err())
		}
		if err := onWait(); err != nil {
			return abortWait(err)
		}
	}
}

// buildLockPollInterval is how often a job waiting on a same-spec build retries
// the lock; lockWaitHeartbeatInterval is how often it refreshes its status.
// Variables only so tests can shrink them.
var (
	buildLockPollInterval     = 5 * time.Second
	lockWaitHeartbeatInterval = time.Minute
	// buildHeartbeatInterval is how often the current phase is re-sent so a
	// lost phase report is repaired (see Reporter.StartHeartbeat).
	buildHeartbeatInterval = 15 * time.Second
)

var errBuildJobNotActive = errors.New("build job is no longer active")

// buildJobActive reports whether jobID is still PENDING or RUNNING.
func buildJobActive(ctx context.Context, jobID string) (bool, string, error) {
	db := getDB()
	if db == nil {
		return true, "", nil
	}
	record := &models.TemplateImageJob{}
	err := db.WithContext(ctx).Table(constants.TemplateImageJobTableName).
		Select("status").
		Where("job_id = ?", jobID).
		First(record).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, "deleted", nil
	}
	if err != nil {
		return true, "", err
	}
	return buildableJobStatus(record.Status), record.Status, nil
}

func reportBuildPhase(ctx context.Context, reporter *Reporter, jobID string, logger *cubelog.Entry, phase string, progress int) {
	if err := reporter.Report(ctx, jobID, map[string]any{
		"status":   templatecenter.JobStatusRunning,
		"phase":    phase,
		"progress": progress,
	}); err != nil {
		logger.Warnf("report %s phase fail: %v", phase, err)
	}
}

// reportBuildFailed reports FAILED. An empty phase means "the phase the build
// was last reported in", so a failure is attributed where it happened.
func reportBuildFailed(ctx context.Context, reporter *Reporter, jobID string, logger *cubelog.Entry, phase, errMsg string) {
	if phase == "" {
		phase, _ = reporter.CurrentPhase()
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		errMsg = "build aborted because TemplateCenter stopped it: " + errMsg
	}
	if err := reporter.Report(ctx, jobID, map[string]any{
		"status":        templatecenter.JobStatusFailed,
		"phase":         phase,
		"progress":      100,
		"error_message": errMsg,
	}); err != nil {
		logger.Warnf("report FAILED status fail: %v", err)
	}
}

// runBuildLocked performs the reuse check, ext4 conversion, S3 upload and
// BUILT report while holding the per-artifact lock. It is used both by the
// in-process fallback and by the cross-instance DB session lock.
func runBuildLocked(
	ctx context.Context,
	jobID string,
	req *types.CreateTemplateFromImageReq,
	artifactID string,
	fingerprint string,
	source *image.PreparedSource,
	reporter *Reporter,
	caPEM []byte,
	caFingerprint string,
	envdPayload *templatecenter.EnvdInjectionPayload,
	pullProgress *pullProgressSink,
	pullProgressFlushed bool,
	s3CfgEnabled bool,
	s3Client *s3store.Client,
	logger *cubelog.Entry,
) error {
	reportPhase := func(phase string, progress int) {
		reportBuildPhase(ctx, reporter, jobID, logger, phase, progress)
	}
	reportFailed := func(phase, errMsg string) {
		reportBuildFailed(ctx, reporter, jobID, logger, phase, errMsg)
	}

	if db := getDB(); db != nil {
		if existing, ok := reuseExistingArtifact(ctx, db, fingerprint, s3CfgEnabled, s3Client); ok {
			logger.Infof("artifact already built by a sibling job, reusing: artifact_id=%s path=%s", existing.ArtifactID, existing.Ext4Path)
			// The reused ext4 already contains the CA baked at build time; report
			// the fingerprint we resolved so CubeMaster records it consistently.
			trace.SpanFromContext(ctx).SetAttributes(attribute.Bool(telemetry.AttrReused, true))
			return reportExistingArtifact(ctx, jobID, existing, fingerprint, source, reporter, caPEM, caFingerprint, s3CfgEnabled, s3Client, logger)
		}
	}

	// Step 7: Build ext4 (export rootfs, bake envd + CA, mkfs). The pull and
	// unpack also run inside BuildExt4 for native/dockerless sources, so
	// BUILDING_EXT4 is reported once the rootfs is exported, not here.
	if pullProgress != nil {
		ctx = buildstep.WithReporter(ctx, pullProgress.onBuildStep)
		defer pullProgress.clearLive()
	}
	var caBakeResult cube_egress_ca.Result
	var resolvedUser *templatecenter.ResolvedTemplateUser
	willUpload := s3CfgEnabled && s3Client != nil
	opts := image.BuildOptions{ArtifactID: artifactID, SkipSHA256: willUpload}
	opts.PostRootfsExport = func(ctx context.Context, rootfsDir string) error {
		// Resolve --user against the image's own /etc/passwd before anything
		// is baked in. Requests without a user skip this entirely.
		user, err := templatecenter.ResolveTemplateUserFromRootfs(rootfsDir, req)
		if err != nil {
			// Only failures caused by the image content are permanent. Host
			// I/O errors keep the phase-1 fallback reachable.
			if templatecenter.IsTemplateUserImageError(err) {
				return fmt.Errorf("%w: resolve template user: %w", image.ErrPostExportPermanent, err)
			}
			return fmt.Errorf("resolve template user: %w", err)
		}
		if user != nil {
			if !user.InPasswd {
				logger.Warnf("template user uid %d has no /etc/passwd entry in the image; running with gid %d and HOME=/", user.UID, user.GID)
			}
			logger.Infof("template user resolved: uid=%d gid=%d", user.UID, user.GID)
		}
		resolvedUser = user
		if _, err := templatecenter.InjectEnvdPayloadIntoRootfs(ctx, rootfsDir, envdPayload); err != nil {
			return err
		}
		if envdPayload != nil {
			envdPayload.ReleaseData()
		}
		caBakeResult, err = ApplyCubeEgressCAToRootfs(ctx, rootfsDir, caPEM, caFingerprint)
		if err != nil {
			return err
		}
		reportPhase(templatecenter.JobPhaseBuildingExt4, 40)
		return nil
	}
	result, err := buildExt4Artifact(ctx, source, opts)
	if !pullProgressFlushed {
		// Dockerless / native modes stream pull progress during BuildExt4, so
		// flush only once all pull callbacks can no longer fire.
		pullProgress.flush(err == nil)
		pullProgressFlushed = true
	}
	if err != nil {
		errMsg := fmt.Sprintf("build ext4 fail: %v", err)
		logger.Errorf(errMsg)
		// Remove the half-written store dir so a failed build does not leak
		// disk. BuildExt4 cleans up on its own error paths, but a partially
		// created dir (or a PostRootfsExport failure) can survive.
		cleanupCtx, cleanupSpan := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateArtifactCleanup,
			trace.WithAttributes(
				attribute.String(telemetry.AttrJobID, jobID),
				attribute.String(telemetry.AttrArtifactID, artifactID),
			))
		cleanupErr := cleanupArtifactResidue(cleanupCtx, artifactID)
		telemetry.End(cleanupSpan, cleanupErr)
		if cleanupErr != nil {
			logger.Warnf("cleanup artifact residue after failed build: %v", cleanupErr)
		}
		reportFailed("", errMsg)
		return fmt.Errorf("build ext4: %w", err)
	}

	// Step 8: Upload to the configured blob backend, then report BUILT.
	// A failed Put now fails the build in every backend. The old s3 branch
	// fell back to reporting BUILT with no storage backend, which serves the
	// artifact from TC's disk -- and that only works when CubeMaster happens to
	// share THIS replica's artifact directory. With a remote Master, or with a
	// second TC replica, the row then points at a file that is not there.
	// Failing keeps the outcome independent of topology, lets the job retry,
	// and stops the ext4 leaking on every failed upload.
	artifactURL := ""
	uploaded := false
	if willUpload {
		publishCtx, publishSpan := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateArtifactPublish,
			trace.WithAttributes(
				attribute.String(telemetry.AttrJobID, jobID),
				attribute.String(telemetry.AttrArtifactID, artifactID),
				attribute.String(telemetry.AttrStorageBackend, s3Client.BackendName()),
			))
		url, err := uploadBuiltArtifact(publishCtx, s3Client, artifactID, &result, logger)
		telemetry.End(publishSpan, err)
		if err != nil {
			logger.Errorf("%v", err)
			reportFailed(templatecenter.JobPhaseBuildingExt4, err.Error())
			return err
		}
		uploaded = true
		artifactURL = url
		if artifactURL == "" && s3Client.BackendName() == "s3" {
			// PUT established the durable copy even if HEAD or presigning failed.
			artifactURL = blobstore.ObjectLocator("s3", s3Client.FullObjectKey(artifactID))
		}
	}

	// Step 9: Report BUILT. CubeMaster persists the payload into result_json
	// and resumes the job: finalize rootfs_artifacts, distribute to Cubelet
	// nodes, register template_definitions.
	pullProgress.clearLive()
	if err := reportArtifactBuilt(ctx, jobID, &result, artifactID, fingerprint, source, reporter, caBakeResult, artifactURL, uploaded, s3Client, "", resolvedUser, logger); err != nil {
		return err
	}

	// Step 10: Reclaim the local ext4. In s3 mode the bucket is the copy
	// CubeMaster serves from, so the file this build wrote is leftover the
	// moment BUILT is reported. Deliberately after the report: a failed report
	// must still leave the artifact complete somewhere this replica controls.
	backend := ""
	if s3Client != nil {
		backend = s3Client.BackendName()
	}
	purged := purgeBuiltArtifactAfterReport(result.Ext4Path, uploaded, artifactURL, backend, logger)

	logger.Infof("template build completed: artifact_id=%s sha256=%s size=%d local_copy_purged=%t",
		artifactID, result.SHA256, result.SizeBytes, purged)
	return nil
}

func reportExistingArtifact(
	ctx context.Context,
	jobID string,
	existing *models.RootfsArtifact,
	fingerprint string,
	source *image.PreparedSource,
	reporter *Reporter,
	caPEM []byte,
	caFingerprint string,
	s3CfgEnabled bool,
	s3Client *s3store.Client,
	logger *cubelog.Entry,
) error {
	inStore := false
	objectKey := ""
	if s3Client != nil {
		exists, err := s3Client.Stat(ctx, existing.ArtifactID)
		if err == nil && exists {
			inStore = true
			objectKey = strings.TrimSpace(existing.ObjectKey)
		}
	}
	artifactURL := artifactPresignedURL(ctx, s3CfgEnabled, s3Client, existing.ArtifactID, logger)
	// Reuse the build-time metadata (including the verified CA bundle path),
	// not a fresh registry config which knows nothing about the baked rootfs.
	reusedSource := *source
	if existing.ImageConfigJSON != "" {
		reusedSource.ConfigJSON = existing.ImageConfigJSON
	}
	return reportArtifactBuilt(ctx, jobID, &image.BuildResult{
		Ext4Path:  existing.Ext4Path,
		SHA256:    existing.Ext4SHA256,
		SizeBytes: existing.Ext4SizeBytes,
	}, existing.ArtifactID, fingerprint, &reusedSource, reporter, cube_egress_ca.Result{
		Baked:       len(caPEM) > 0,
		Fingerprint: caFingerprint,
	}, artifactURL, inStore, s3Client, objectKey, nil, logger)
}

// reportArtifactBuilt emits the BUILT callback to CubeMaster.
func reportArtifactBuilt(
	ctx context.Context,
	jobID string,
	result *image.BuildResult,
	artifactID string,
	fingerprint string,
	source *image.PreparedSource,
	reporter *Reporter,
	caResult cube_egress_ca.Result,
	artifactURL string,
	inStore bool,
	s3Client *s3store.Client,
	objectKey string,
	resolvedUser *templatecenter.ResolvedTemplateUser,
	logger *cubelog.Entry,
) error {
	// Two fields deserve explanation:
	//
	// image_config_json lets CubeMaster generate the template's
	// create-sandbox request (Entrypoint/Cmd/Env/WorkingDir/User) without
	// re-inspecting the image: TC pulled it, so TC reports it.
	//
	// master_node_ip is misleadingly named: it holds the artifact DOWNLOAD
	// BASE URL (image.PrepareSource sets it to
	// NormalizeBaseURL(spec.DownloadBaseURL)). CubeMaster passed its own
	// request base URL down when submitting the job, so echoing it back
	// keeps the data plane identical to local mode: Cubelet pulls the ext4
	// from CubeMaster, not from TC. distributeRootfsArtifact rejects an
	// empty value, so it must be reported.
	configJSON, err := imageConfigWithCABundle(source.ConfigJSON, caResult.BundlePath)
	if err != nil {
		return err
	}
	payload := map[string]any{
		"status":                         templatecenter.JobStatusBuilt,
		"phase":                          templatecenter.JobPhaseReady,
		"progress":                       100,
		"artifact_id":                    artifactID,
		"artifact_status":                templatecenter.ArtifactStatusReady,
		"template_spec_fingerprint":      fingerprint,
		"source_image_digest":            source.Digest,
		"ext4_path":                      result.Ext4Path,
		"ext4_sha256":                    result.SHA256,
		"ext4_size_bytes":                result.SizeBytes,
		"image_config_json":              configJSON,
		"master_node_ip":                 source.MasterNodeIP,
		"cube_egress_ca_baked":           caResult.Baked || caResult.BundlePath != "",
		"cube_egress_ca_fingerprint":     caResult.Fingerprint,
		"cube_egress_ca_targets_written": caResult.TargetsWritten,
	}
	if artifactURL != "" {
		payload["artifact_url"] = artifactURL
	}
	if resolvedUser != nil {
		payload["resolved_user"] = resolvedUser
	}
	// Only stamp backend/key after a successful upload (or reuse of an
	// already-stored object). Local-only builds leave these fields empty.
	if inStore && s3Client != nil {
		payload["storage_backend"] = s3Client.BackendName()
		if objectKey == "" {
			objectKey = s3Client.FullObjectKey(artifactID)
		}
		payload["object_key"] = objectKey
		if s3Client.BackendName() == "s3" && strings.TrimSpace(artifactURL) == "" {
			// Both a completed upload and a verified reused object are durable.
			payload["artifact_url"] = blobstore.ObjectLocator("s3", objectKey)
		}
	}
	callbackCtx, callbackSpan := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateArtifactCallback,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrArtifactID, artifactID),
		))
	err = reporter.Report(callbackCtx, jobID, payload)
	telemetry.End(callbackSpan, err)
	if err != nil {
		logger.Errorf("report BUILT status fail: %v", err)
		return fmt.Errorf("report BUILT status: %w", err)
	}
	return nil
}

// artifactS3Ops is the subset of s3store.Client artifactPresignedURL needs;
// an interface so tests can fake the bucket.
type artifactS3Ops interface {
	Stat(ctx context.Context, artifactID string) (bool, error)
	PresignedGetURL(ctx context.Context, artifactID string) (string, error)
}

// artifactPresignedURL returns a presigned URL for an S3-backed artifact, or
// an empty string when S3 is disabled, the object is missing, or URL
// generation fails.
//
// The Stat guard matters on the REUSE path: reuseExistingArtifact can match a
// legacy artifact that predates S3 (built local-only, artifact_url empty,
// ext4 still on disk). Presigning a URL for an object that was never uploaded
// hands Cubelets a signed URL that 404s (NoSuchKey) -- worse than no URL at
// all, because the row then looks S3-backed and the local-file serving path
// is skipped. Returning "" keeps the artifact on the local-disk download path
// (and `tpl merge` can migrate it to S3 later).
func artifactPresignedURL(ctx context.Context, s3CfgEnabled bool, s3Client artifactS3Ops, artifactID string, logger *cubelog.Entry) string {
	url, _ := artifactDownloadURL(ctx, s3CfgEnabled, s3Client, artifactID, logger)
	return url
}

// artifactDownloadURL distinguishes a confirmed missing object from a failed
// HEAD or presign request. Only a confirmed absence contradicts a successful PUT.
func artifactDownloadURL(ctx context.Context, s3CfgEnabled bool, s3Client artifactS3Ops, artifactID string, logger *cubelog.Entry) (url string, missing bool) {
	if !s3CfgEnabled || s3Client == nil {
		return "", false
	}
	exists, err := s3Client.Stat(ctx, artifactID)
	if err != nil {
		logger.Warnf("stat s3 object before presign fail: %v", err)
		return "", false
	}
	if !exists {
		logger.Warnf("artifact %s has no s3 object (predates s3 or was never uploaded); not presigning, keeping the local-disk download path", artifactID)
		return "", true
	}
	url, err = s3Client.PresignedGetURL(ctx, artifactID)
	if err != nil {
		if !errors.Is(err, blobstore.ErrUnsupported) {
			logger.Warnf("generate s3 presigned url fail: %v", err)
		}
		return "", false
	}
	if blobstore.IsObjectLocator(url) {
		return "", false
	}
	return url, false
}

// cleanupArtifactResidue removes the work dir and the artifact store dir for a
// failed build so a retry starts from a clean slate and disk is not leaked.
// TC owns no DB rows, so this is purely filesystem cleanup.
func cleanupArtifactResidue(ctx context.Context, artifactID string) error {
	var errs []string

	workDir := filepath.Join(image.ArtifactWorkRootDir(), artifactID)
	if err := os.RemoveAll(workDir); err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Sprintf("remove work dir %s: %v", workDir, err))
	}

	storeDir, err := image.ResolveArtifactStoreDir(ctx, artifactID)
	switch {
	case err != nil:
		errs = append(errs, fmt.Sprintf("resolve store dir: %v", err))
	case isBuildInProgress(storeDir):
		// Another build already owns this directory. The per-artifact lock keeps
		// TC's own builds apart, but CubeMaster may have started a local build
		// for the same fingerprint in its own process, and the native exporter
		// keeps its layer prefetch dir in here. Wiping it would break that
		// build with a bogus "prefetched layer ... no such file" error, so the
		// residue is left for whoever finishes last.
		log.G(ctx).Warnf("skip removing artifact store dir %s: %s",
			storeDir, image.DescribeArtifactBuildMarker(storeDir))
	default:
		if err := os.RemoveAll(storeDir); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Sprintf("remove store dir %s: %v", storeDir, err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// isBuildInProgress reports whether another build currently owns an artifact
// directory. TC's own build has already released its marker by the time the
// residue cleanup runs, so a live marker here always belongs to someone else.
func isBuildInProgress(storeDir string) bool {
	inProgress, _ := image.ArtifactBuildInProgress(storeDir)
	return inProgress
}

// artifactUploader is the slice of *s3store.Client the post-build stage needs.
// An interface so the upload-failure and reclaim matrix is exercised by tests
// without a live bucket.
type artifactUploader interface {
	Upload(ctx context.Context, artifactID, localPath, sha256 string) (string, string, error)
	BackendName() string
	Stat(ctx context.Context, artifactID string) (bool, error)
	PresignedGetURL(ctx context.Context, artifactID string) (string, error)
}

// uploadBuiltArtifact puts the ext4 this build just produced into the durable
// store and returns the download address to report with BUILT.
//
// A failed Put fails the build and removes the local copy. Reporting BUILT
// anyway (the old s3 branch) left storage_backend empty, which makes CubeMaster
// serve the artifact from TC's disk -- correct only when Master shares this
// replica's artifact directory, and wrong on a remote Master or a second TC
// replica. Deleting the copy here is safe precisely because the build fails: no
// row will ever reference that file, and the retry rebuilds from scratch.
func uploadBuiltArtifact(
	ctx context.Context,
	store artifactUploader,
	artifactID string,
	result *image.BuildResult,
	logger *cubelog.Entry,
) (string, error) {
	if store == nil {
		return "", nil
	}
	_, sum, err := store.Upload(ctx, artifactID, result.Ext4Path, result.SHA256)
	if err != nil {
		logger.Warnf("upload artifact %s to %s store failed, discarding the local copy: %v",
			artifactID, store.BackendName(), err)
		purgeLocalArtifactCopy(result.Ext4Path, logger)
		return "", fmt.Errorf("upload artifact to %s store: %w", store.BackendName(), err)
	}
	if result.SHA256 == "" {
		result.SHA256 = strings.TrimSpace(sum)
	}
	if result.SHA256 == "" {
		logger.Warnf("artifact %s upload to %s store returned no sha256; hashing local copy",
			artifactID, store.BackendName())
		localSum, _, hashErr := image.ComputeFileSHA256(ctx, result.Ext4Path)
		if hashErr != nil {
			return "", fmt.Errorf("compute fallback sha256 for artifact %s: %w", artifactID, hashErr)
		}
		result.SHA256 = localSum
	}
	url, missing := artifactDownloadURL(ctx, true, store, artifactID, logger)
	if missing {
		// Do not advertise a missing object or discard the remaining local copy.
		return "", fmt.Errorf("artifact %s is missing from %s store after upload", artifactID, store.BackendName())
	}
	return url, nil
}

// purgeBuiltArtifactAfterReport removes the local ext4 once BUILT has been
// reported and a durable copy exists that CubeMaster can address.
//
// Three cases keep the file:
//
//   - no upload happened: nothing durable exists to fall back to.
//   - backend other than "s3": with CUBE_ARTIFACT_STORE_BACKEND=fs the store
//     root may BE this artifact directory, so the file is the durable copy.
//   - uploaded but no download URL: TC has then stamped storage_backend=s3
//     while artifact_url stayed empty, and CubeMaster answers 502 for such a
//     row (artifactDownloadURL returns "" for an empty stored URL and the s3
//     branch never falls back to TC's disk). Deleting the bytes would leave no
//     recoverable copy on this replica, so they are kept -- loudly, because the
//     artifact is unservable until the store signing is fixed.
func purgeBuiltArtifactAfterReport(ext4Path string, uploaded bool, artifactURL, backend string, logger *cubelog.Entry) bool {
	if !uploaded || backend != "s3" {
		return false
	}
	if strings.TrimSpace(artifactURL) == "" {
		logger.Warnf("keeping local artifact copy %s: the upload succeeded but no download URL was recorded, "+
			"so CubeMaster cannot serve this artifact (it answers 502 for an s3-backed row without one)", ext4Path)
		return false
	}
	return purgeLocalArtifactCopy(ext4Path, logger)
}

// purgeLocalArtifactCopy unlinks the artifact's ext4 and, when that leaves the
// per-artifact directory empty, the directory itself. It reports whether the
// file was actually removed.
//
// Only the FILE is unlinked, never the directory tree: that directory can still
// hold an in-progress marker or a native-exporter prefetch dir from a concurrent
// build, and RemoveAll there would delete another build's working data. An empty
// directory is removed because the store layout is <root>/<artifactID>/ and a
// leftover empty dir is invisible disk usage; if the removal fails the directory
// simply stays, which is harmless.
//
// For a loop-mount build this also frees the loop device eventually: the device
// stays attached to the deleted inode until the next build's
// reclaimOrphanLoopDevices detaches it (that is exactly the "(deleted)" backing
// file it looks for).
func purgeLocalArtifactCopy(ext4Path string, logger *cubelog.Entry) bool {
	abs, err := filepath.Abs(ext4Path)
	if err != nil {
		logger.Warnf("purge local artifact copy: resolve %s failed: %v", ext4Path, err)
		return false
	}
	dir := filepath.Dir(abs)
	// Same guard the artifact deleter uses: never unlink outside the roots TC
	// writes artifacts to, so a bad path cannot delete arbitrary files.
	// managedArtifactDir resolves symlinks, which matters here because
	// os.Remove(path THROUGH a symlinked directory) deletes the target and TC
	// runs as root.
	//
	// The unlink below then goes through the SAME canonical directory the guard
	// approved, so a symlink cannot be swapped in between the check and the
	// removal to redirect the unlink elsewhere.
	canonicalDir, ok := managedArtifactDirCanonical(dir)
	if !ok {
		logger.Warnf("purge local artifact copy: %s is outside the managed artifact roots, refusing", ext4Path)
		return false
	}
	target := filepath.Join(canonicalDir, filepath.Base(abs))
	if err := os.Remove(target); err != nil {
		if os.IsNotExist(err) {
			// Already gone (sibling replica, `tpl merge`, previous run).
			return false
		}
		logger.Warnf("purge local artifact copy %s failed: %v", ext4Path, err)
		return false
	}
	if err := os.Remove(canonicalDir); err != nil && !os.IsNotExist(err) {
		logger.Debugf("keeping local artifact dir %s after purge (not empty): %v", canonicalDir, err)
	}
	logger.Infof("purged local artifact copy %s; the durable copy is in the object store", target)
	return true
}

// reuseExistingArtifact returns a READY artifact for fingerprint when its
// data is still present (object store HEAD, or local ext4). Used so a
// sibling replica's just-finished build is reused instead of rebuilt.
func reuseExistingArtifact(ctx context.Context, db *gorm.DB, fingerprint string, s3CfgEnabled bool, s3Client *s3store.Client) (*models.RootfsArtifact, bool) {
	var artifact models.RootfsArtifact
	err := db.WithContext(ctx).
		Table(constants.RootfsArtifactTableName).
		Where("template_spec_fingerprint = ?", fingerprint).
		Where("status = ?", "READY").
		Where("deleted_at IS NULL").
		Order("created_at DESC").
		First(&artifact).Error
	if err != nil {
		return nil, false
	}

	var statS3 func() (bool, error)
	if s3CfgEnabled && s3Client != nil {
		statS3 = func() (bool, error) { return s3Client.Stat(ctx, artifact.ArtifactID) }
	}
	reason, ok := artifactDataExists(&artifact, statS3)
	if !ok {
		log.G(ctx).Warnf("reuse check: artifact %s is READY but data is missing: %s", artifact.ArtifactID, reason)
		return nil, false
	}

	log.G(ctx).Infof("reuse check: found READY artifact %s for fingerprint %s (%s)",
		artifact.ArtifactID, fingerprint[:16], reason)
	return &artifact, true
}

// artifactDataExists decides whether a READY artifact's underlying data is
// still present, and returns a short human-readable reason for logging.
//
//   - Object-store artifacts (StorageBackend or ArtifactURL set) are verified
//     via statS3 (a HEAD against the bucket), NOT os.Stat. Multiple TC
//     replicas do not necessarily share local disk when S3/MinIO is
//     configured -- checking only os.Stat(Ext4Path) meant a replica other
//     than the one that built the artifact would always see the local file
//     "missing" and silently fall through to a full rebuild.
//   - If HEAD errors, check any retained local copy (for example, from a
//     legacy build or a failed callback). New S3 builds remove that copy after
//     the BUILT callback succeeds, so a HEAD error normally forces a rebuild.
//   - Local-only artifacts (no ArtifactURL, or S3 not configured on this
//     replica) are verified with os.Stat only, since that IS the artifact's
//     only copy in that mode.
func artifactDataExists(artifact *models.RootfsArtifact, statS3 func() (bool, error)) (string, bool) {
	if templatecenter.ArtifactUsesObjectStore(artifact) && statS3 != nil {
		exists, err := statS3()
		switch {
		case err == nil && exists:
			return "s3 object confirmed", true
		case err == nil && !exists:
			return "s3 object missing", false
		default:
			// err != nil: fall through to the local-disk check below.
		}
	}

	if _, err := os.Stat(artifact.Ext4Path); err != nil {
		return fmt.Sprintf("ext4 file %s missing: %v", artifact.Ext4Path, err), false
	}
	return fmt.Sprintf("ext4: %s, %d bytes", artifact.Ext4Path, artifact.Ext4SizeBytes), true
}
