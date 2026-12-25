// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"gorm.io/gorm"
	"os"
	"strings"
)

var getTemplateImageJobPullProgress = localcache.GetTemplateImageJobPullProgress

func nextAttemptNoFromLatest(latestAttemptNo int32) int32 {
	if latestAttemptNo <= 0 {
		return 2
	}
	return latestAttemptNo + 1
}

func distributionScopeFromTargets(targets []*node.Node) []string {
	scope := make([]string, 0, len(targets))
	for _, target := range targets {
		if target == nil {
			continue
		}
		scope = append(scope, target.ID())
	}
	return scope
}

func newRedoWorkingRequest(sourceReq *types.CreateTemplateFromImageReq, templateID string, targets []*node.Node) types.CreateTemplateFromImageReq {
	workingReq := *sourceReq
	workingReq.TemplateID = templateID
	workingReq.Request = &types.Request{RequestID: uuid.NewString()}
	workingReq.DistributionScope = distributionScopeFromTargets(targets)
	return workingReq
}

func newCreateTemplateImageJobRecord(jobID string, normalized *types.CreateTemplateFromImageReq, requestSnapshot string, attemptNo int32, retryOfJobID string) *models.TemplateImageJob {
	return &models.TemplateImageJob{
		JobID:             jobID,
		TemplateID:        normalized.TemplateID,
		RequestID:         normalized.RequestID,
		AttemptNo:         attemptNo,
		RetryOfJobID:      retryOfJobID,
		Operation:         JobOperationCreate,
		SourceImageRef:    normalized.SourceImageRef,
		WritableLayerSize: normalized.WritableLayerSize,
		InstanceType:      normalized.InstanceType,
		NetworkType:       normalized.NetworkType,
		Status:            JobStatusPending,
		Phase:             JobPhasePulling,
		Progress:          0,
		RequestJSON:       requestSnapshot,
	}
}

func newRedoTemplateImageJobRecord(jobID string, normalized *types.RedoTemplateFromImageReq, latestJob *models.TemplateImageJob, sourceReq *types.CreateTemplateFromImageReq, requestSnapshot string, attemptNo int32, targetScope []string, replicas []models.TemplateReplica) *models.TemplateImageJob {
	resumePhase := determineRedoResumePhase(latestJob, replicas)
	return &models.TemplateImageJob{
		JobID:             jobID,
		TemplateID:        normalized.TemplateID,
		RequestID:         normalized.RequestID,
		AttemptNo:         attemptNo,
		RetryOfJobID:      latestJob.JobID,
		Operation:         JobOperationRedo,
		RedoMode:          determineRedoMode(normalized),
		RedoScopeJSON:     marshalRedoScope(targetScope),
		ResumePhase:       resumePhase,
		ArtifactID:        latestJob.ArtifactID,
		SourceImageRef:    sourceReq.SourceImageRef,
		WritableLayerSize: sourceReq.WritableLayerSize,
		InstanceType:      sourceReq.InstanceType,
		NetworkType:       sourceReq.NetworkType,
		Status:            JobStatusPending,
		Phase:             resumePhase,
		Progress:          0,
		RequestJSON:       requestSnapshot,
	}
}

// SubmitTemplateFromImage persists the image_jobs record (PENDING) but does
// NOT start any in-process build. CubeMaster no longer builds templates
// locally; the caller (HTTP handler) forwards the job to CubeTemplateCenter,
// which builds the artifact and reports status back via the internal callback.
func SubmitTemplateFromImage(ctx context.Context, req *types.CreateTemplateFromImageReq, downloadBaseURL string) (*types.TemplateImageJobInfo, error) {
	job, _, err := submitTemplateFromImage(ctx, req, downloadBaseURL, nil)
	return job, err
}

// SubmitTemplateFromImageWithoutBuild is the explicit remote-build entry point.
// Kept as a separate name so callers state the intent ("no local build") rather
// than relying on a flag.
//
// It also returns the NORMALIZED request — the exact object persisted into the
// job's request_json snapshot. The caller MUST forward this object (not the
// raw client request) to CubeTemplateCenter: TC binds the submitted payload to
// the persisted snapshot (build.ErrBuildJobRequestMismatch), and the raw
// client request differs from it (fresh template_id, defaults, trimmed
// fields), so forwarding the raw request would be rejected.
func SubmitTemplateFromImageWithoutBuild(ctx context.Context, req *types.CreateTemplateFromImageReq, downloadBaseURL string) (*types.TemplateImageJobInfo, *types.CreateTemplateFromImageReq, error) {
	return submitTemplateFromImage(ctx, req, downloadBaseURL, nil)
}

func submitTemplateFromImage(ctx context.Context, req *types.CreateTemplateFromImageReq, downloadBaseURL string, envdPayload *EnvdInjectionPayload) (*types.TemplateImageJobInfo, *types.CreateTemplateFromImageReq, error) {
	if !isReady() {
		return nil, nil, ErrTemplateStoreNotInitialized
	}
	normalized, err := normalizeTemplateImageRequest(req)
	if err != nil {
		return nil, nil, err
	}
	log.G(ctx).Infof(
		"SubmitTemplateFromImage: template_id=%s image=%s network_type=%s cube_network_config=%s",
		normalized.TemplateID,
		normalized.SourceImageRef,
		normalized.NetworkType,
		formatTemplateImageCubeNetworkConfig(normalized.CubeNetworkConfig),
	)
	requestSnapshot, err := marshalTemplateImageJobRequest(normalized)
	if err != nil {
		return nil, nil, err
	}

	jobID := uuid.New().String()
	attemptNo := int32(1)
	retryOfJobID := ""
	reusedExistingJob := false
	if err := withTemplateWriteLock(normalized.TemplateID, func() error {
		definitionFailed := false
		if def, err := GetDefinition(ctx, normalized.TemplateID); err == nil {
			if strings.EqualFold(def.Status, StatusFailed) {
				definitionFailed = true
			} else {
				return fmt.Errorf("template %s already exists; rootfs template specs are immutable, use a new template id to change writable layer size or rootfs settings", normalized.TemplateID)
			}
		} else if !errors.Is(err, ErrTemplateNotFound) {
			return err
		}

		// NOTE: there used to be an early READY-artifact reuse check here,
		// keyed by BuildTemplateSpecFingerprintWithEnvdSHA(normalized, "", "",
		// "") -- i.e. computed with an EMPTY source image digest, CA
		// fingerprint, and envd SHA. CubeMaster does not resolve the image
		// digest at submit time (that happens in CubeTemplateCenter after
		// pulling image config), so that fingerprint could never equal the
		// real fingerprint stored on a completed artifact (which is computed
		// with the actual digest/CA/envd values in build.go). The check was
		// therefore permanently dead: it never found a match, never reused
		// anything, and needlessly created a job pre-populated with a bogus
		// JobStatusBuilt status that the HTTP handler would then forward to
		// TC anyway (TC only accepts PENDING/RUNNING jobs, so the forward
		// always 404'd and the job got wrongly marked FAILED).
		//
		// The correct dedup already exists in CubeTemplateCenter:
		// build.reuseExistingArtifact runs AFTER the image digest is
		// resolved, using the real fingerprint, and reports BUILT back to
		// Master via the normal callback without doing another build. So
		// Master always creates a PENDING job here and lets the HTTP handler
		// forward it to TC; TC decides reuse vs. rebuild with correct data.

		if job, err := getActiveTemplateImageJobByTemplateID(ctx, normalized.TemplateID); err == nil {
			if job.RequestJSON == requestSnapshot {
				jobID = job.JobID
				reusedExistingJob = true
				return nil
			}
			return fmt.Errorf("%w: template %s is currently %s (job_id=%s)", ErrTemplateAttemptInProgress, normalized.TemplateID, strings.ToLower(job.Status), job.JobID)
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		// Validate target nodes before creating a new build job. While distribution
		// re-checks node availability after the build, failing fast here avoids
		// minutes of image pulling and ext4 creation for an unreachable scope.
		// Kept after active-job lookup so idempotent retries reuse an in-flight job
		// even during transient node cache blips.
		if _, err := resolveTemplateNodes(normalized.InstanceType, normalized.DistributionScope); err != nil {
			return err
		}

		var latestJob *models.TemplateImageJob
		if job, err := getLatestTemplateImageJobByTemplateID(ctx, normalized.TemplateID); err == nil {
			latestJob = job
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		if definitionFailed {
			if err := cleanupTemplateReplicas(ctx, normalized.TemplateID); err != nil {
				return err
			}
			if err := cleanupTemplateMetadata(ctx, normalized.TemplateID); err != nil {
				return err
			}
		}

		if latestJob != nil {
			attemptNo = nextAttemptNoFromLatest(latestJob.AttemptNo)
			retryOfJobID = latestJob.JobID
		}
		record := newCreateTemplateImageJobRecord(jobID, normalized, requestSnapshot, attemptNo, retryOfJobID)
		return store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).Create(record).Error
	}); err != nil {
		return nil, nil, err
	}
	if reusedExistingJob {
		// The request being reused is identical to the one that created the
		// existing job (that is how the reuse was matched), so returning this
		// submission's normalized form still describes the persisted snapshot.
		info, infoErr := GetTemplateImageJobInfo(ctx, jobID)
		return info, normalized, infoErr
	}
	// No local build goroutine: CubeMaster only persists the job. The HTTP
	// handler forwards it to CubeTemplateCenter, which builds and calls back.
	info, err := GetTemplateImageJobInfo(ctx, jobID)
	return info, normalized, err
}

// RedoNeedsFullRebuild reports whether a redo job requires a full rootfs
// rebuild (true) or can reuse the existing artifact and only redistribute it
// (false). A rebuild is required when the job resumes at BUILDING_EXT4 or when
// its artifact is missing, failed, or not READY; reuse is possible only when
// the job resumes past BUILDING_EXT4 and the artifact row exists and is READY.
// Exported for the HTTP handler to decide whether to forward a redo to TC.
func RedoNeedsFullRebuild(ctx context.Context, jobID string) bool {
	job, err := getTemplateImageJobRecordByID(ctx, jobID)
	if err != nil {
		return true
	}
	if def, defErr := GetDefinition(ctx, job.TemplateID); defErr == nil && isCommittedTemplateDefinition(def) {
		return false
	}
	return redoJobRecordNeedsFullRebuild(ctx, job)
}

func redoJobRecordNeedsFullRebuild(ctx context.Context, job *models.TemplateImageJob) bool {
	if job == nil {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(job.ResumePhase), JobPhaseBuildingExt4) {
		return true
	}
	if strings.TrimSpace(job.ArtifactID) == "" {
		return true
	}
	artifact, err := getRootfsArtifactByID(ctx, job.ArtifactID)
	if err != nil || artifact == nil {
		return true
	}
	return !artifactStatusReusableForRedo(artifact.Status)
}

type redoSubmissionPlan struct {
	redoJob          *models.TemplateImageJob
	instanceType     string
	backend          string
	targetNodes      []*node.Node
	needsFullRebuild bool
	skipInUseCheck   bool
}

func buildRedoSubmissionPlan(ctx context.Context, db *gorm.DB, definition *models.TemplateDefinition, jobID string, normalized *types.RedoTemplateFromImageReq) (*redoSubmissionPlan, error) {
	if _, err := getActiveTemplateImageJobByTemplateIDTx(db, normalized.TemplateID); err == nil {
		return nil, fmt.Errorf("%w: template %s is currently running", ErrTemplateAttemptInProgress, normalized.TemplateID)
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	latestJob, err := getLatestTemplateImageJobByTemplateIDTx(db, normalized.TemplateID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrTemplateNotFound
		}
		return nil, err
	}
	if err := checkReplicaOwner(ctx, latestJob); err != nil {
		return nil, err
	}
	if err := allowRedoResumePhase(latestJob); err != nil {
		return nil, err
	}
	if isCommittedTemplateDefinition(definition) {
		return buildCommitRedoSubmissionPlan(ctx, definition, latestJob, jobID, normalized)
	}
	if strings.EqualFold(strings.TrimSpace(latestJob.Operation), JobOperationCommit) {
		return nil, fmt.Errorf("legacy committed template %s predates cross-node metadata; please re-commit", normalized.TemplateID)
	}
	sourceJob := latestJob
	if !isCreateRedoJobOperation(latestJob.Operation) {
		createRedoJob, lookupErr := getLatestCreateRedoImageJobByTemplateIDTx(db, normalized.TemplateID)
		if lookupErr == nil {
			sourceJob = createRedoJob
		} else if !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
			return nil, lookupErr
		}
	}
	sourceReq, err := unmarshalTemplateImageJobRequest(sourceJob.RequestJSON)
	if err != nil {
		return nil, fmt.Errorf("decode latest template image request fail: %w", err)
	}
	sourceReq.TemplateID = normalized.TemplateID
	if strings.TrimSpace(sourceReq.Backend) == "" {
		sourceReq.Backend = definition.StorageBackend
	}
	if strings.TrimSpace(sourceReq.InstanceType) == "" {
		sourceReq.InstanceType = strings.TrimSpace(definition.InstanceType)
	}
	if !isCreateRedoJobOperation(sourceJob.Operation) {
		sourceReq.Alias = ""
	}
	replicas, err := ListReplicas(ctx, normalized.TemplateID)
	if err != nil {
		return nil, err
	}
	targetNodes, err := resolveRedoTargets(sourceReq.InstanceType, normalized, replicas)
	if err != nil {
		return nil, err
	}
	targetScope := distributionScopeFromTargets(targetNodes)
	if normalized.AllNodes {
		// Explicitly clear any previous node scope so the persisted redo
		// request (and subsequent replica backfill sweeps) treat the template
		// as fleet-wide (unscoped). RedoScopeJSON still records targetScope.
		sourceReq.DistributionScope = nil
	} else {
		sourceReq.DistributionScope = append([]string(nil), targetScope...)
	}
	attemptNo := nextAttemptNoFromLatest(latestJob.AttemptNo)
	requestSnapshot, err := marshalTemplateImageJobRequest(sourceReq)
	if err != nil {
		return nil, err
	}
	redoJob := newRedoTemplateImageJobRecord(jobID, normalized, latestJob, sourceReq, requestSnapshot, attemptNo, targetScope, replicas)
	return &redoSubmissionPlan{
		redoJob:          redoJob,
		instanceType:     sourceReq.InstanceType,
		backend:          sourceReq.Backend,
		targetNodes:      targetNodes,
		needsFullRebuild: redoJobRecordNeedsFullRebuild(ctx, redoJob),
	}, nil
}

func SubmitRedoTemplateFromImage(ctx context.Context, req *types.RedoTemplateFromImageReq, downloadBaseURL string) (*types.TemplateImageJobInfo, error) {
	if !isReady() {
		return nil, ErrTemplateStoreNotInitialized
	}
	normalized, err := normalizeRedoTemplateImageRequest(req)
	if err != nil {
		return nil, err
	}
	jobID := uuid.NewString()

	// Run the in-use Cubelet RPCs outside withTemplateWriteLock and the DB
	// transaction so unreachable nodes cannot block concurrent readers or hold
	// InnoDB row locks across RPC timeouts.
	definition, err := GetDefinition(ctx, normalized.TemplateID)
	if err != nil {
		return nil, err
	}
	preflightPlan, err := buildRedoSubmissionPlan(ctx, store.db.WithContext(ctx), definition, jobID, normalized)
	if err != nil {
		return nil, err
	}
	var checkedScope redoInUseScope
	if !preflightPlan.skipInUseCheck {
		checkedScope, err = checkRedoTemplateInUse(
			ctx, normalized.TemplateID, preflightPlan.instanceType, preflightPlan.backend,
			preflightPlan.needsFullRebuild, preflightPlan.targetNodes,
		)
		if err != nil {
			return nil, err
		}
	}

	var (
		redoJob          *models.TemplateImageJob
		needsFullRebuild bool
	)
	if err := withTemplateWriteLock(normalized.TemplateID, func() error {
		return store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			definition, err := lockTemplateDefinitionTx(tx, normalized.TemplateID)
			if err != nil {
				return err
			}
			plan, err := buildRedoSubmissionPlan(ctx, tx, definition, jobID, normalized)
			if err != nil {
				return err
			}
			if !plan.skipInUseCheck {
				if preflightPlan.skipInUseCheck {
					return ErrRedoTemplateScopeChanged
				}
				_, curScope := newRedoInUseScope(
					normalized.TemplateID, plan.instanceType, plan.backend,
					plan.needsFullRebuild, plan.targetNodes,
				)
				if !checkedScope.covers(curScope) {
					return ErrRedoTemplateScopeChanged
				}
			}
			redoJob = plan.redoJob
			needsFullRebuild = plan.needsFullRebuild
			return tx.Table(constants.TemplateImageJobTableName).Create(redoJob).Error
		})
	}); err != nil {
		return nil, err
	}
	info, err := GetTemplateImageJobInfo(ctx, jobID)
	if err != nil {
		return nil, err
	}
	// Carry the immutable submit-time decision back to the HTTP handler so it
	// does not re-read DB state after runRedoTemplateImageJob starts.
	info.NeedsFullRebuild = needsFullRebuild
	// Redo has two paths:
	//  1. Reuse artifact and redistribute only: no build needed, CubeMaster
	//     handles it locally (the artifact already exists).
	//  2. Full rebuild: the build is data-plane work owned by
	//     CubeTemplateCenter, same as create. The HTTP handler forwards the
	//     job to TC; CubeMaster only persists it here.
	if !needsFullRebuild {
		go runRedoTemplateImageJob(detachTemplateImageJobContext(ctx, "template_image_redo", map[string]any{
			"job_id":      jobID,
			"template_id": normalized.TemplateID,
		}), jobID, normalized, downloadBaseURL)
	}
	return info, nil
}

func GetTemplateImageJobInfo(ctx context.Context, jobID string) (*types.TemplateImageJobInfo, error) {
	if !isReady() {
		return nil, ErrTemplateStoreNotInitialized
	}
	record := &models.TemplateImageJob{}
	if err := store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).
		Where("job_id = ?", jobID).First(record).Error; err != nil {
		// Translate the driver-level miss into a domain error. Leaking
		// gorm.ErrRecordNotFound made every handler classify "this job does not
		// exist" as an internal error and answer 500 instead of NotFound.
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("%w: job_id=%s", ErrTemplateImageJobNotFound, jobID)
		}
		return nil, err
	}
	info, err := jobModelToInfo(ctx, record)
	if err != nil {
		return nil, err
	}
	overlayTemplateImageJobPullProgress(ctx, info)
	// A READY job can still have failed replicas with persisted diagnostics.
	if (info.Status == JobStatusFailed || info.TemplateStatus == StatusPartiallyReady) &&
		(isCreateRedoJobOperation(info.Operation) || info.Operation == JobOperationCommit) {
		info.Diagnostics = buildDiagnosticsForJob(record)
	}
	return info, nil
}

func overlayTemplateImageJobPullProgress(ctx context.Context, info *types.TemplateImageJobInfo) {
	if info == nil || info.JobID == "" || info.Status != JobStatusRunning {
		return
	}
	progress, ok := getTemplateImageJobPullProgress(ctx, info.JobID)
	if !ok || progress == nil {
		return
	}
	applyTemplateImageJobPullProgress(info, progress)
}

func applyTemplateImageJobPullProgress(info *types.TemplateImageJobInfo, progress *basetypes.TemplateImageJobPullProgressMap) {
	if info == nil || progress == nil {
		return
	}
	info.PullTotalBytes = progress.PullTotalBytes
	info.PullDownloadedBytes = progress.PullDownloadedBytes
	info.PullTotalLayers = progress.PullTotalLayers
	info.PullCompletedLayers = progress.PullCompletedLayers
	info.PullSpeedBPS = progress.PullSpeedBPS
	info.BuildStep = progress.BuildStep
	info.BuildStepUnit = progress.BuildStepUnit
	info.BuildStepDone = progress.BuildStepDone
	info.BuildStepTotal = progress.BuildStepTotal
}

func GetRootfsArtifactInfo(ctx context.Context, artifactID string) (*types.RootfsArtifactInfo, error) {
	record, err := getRootfsArtifactByID(ctx, artifactID)
	if err != nil {
		return nil, err
	}
	return artifactModelToInfo(record), nil
}

// GetRootfsArtifactForRedirect loads the artifact row and validates the
// download token, but does NOT open the ext4 file. Used by the download
// handler to decide whether to 302-redirect to the artifact's presigned S3
// URL (artifact_url non-empty) or fall through to the local-file stream
// (artifact_url empty, i.e. legacy/local-disk artifacts).
func GetRootfsArtifactForRedirect(ctx context.Context, artifactID, token string) (*models.RootfsArtifact, error) {
	record, err := getRootfsArtifactByID(ctx, artifactID)
	if err != nil {
		return nil, err
	}
	if record.DownloadToken != "" && token != record.DownloadToken {
		return nil, fmt.Errorf("invalid artifact token")
	}
	return record, nil
}

func OpenRootfsArtifact(ctx context.Context, artifactID, token string) (*models.RootfsArtifact, *os.File, error) {
	record, err := getRootfsArtifactByID(ctx, artifactID)
	if err != nil {
		return nil, nil, err
	}
	if record.DownloadToken != "" && token != record.DownloadToken {
		return nil, nil, fmt.Errorf("invalid artifact token")
	}
	f, err := os.Open(record.Ext4Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// This is where the row/file drift is usually discovered: the row is
			// READY, distribution accepted it, and a cubelet is pulling right now.
			//
			// resolveMissingArtifact decides whether it is safe to demote. If this
			// node owns the artifact the row is demoted so the next create
			// rebuilds it, instead of every retry taking the reuse path and dying
			// on this same line forever (issue #852). If the artifact belongs to
			// another CubeMaster the row is left alone and the error says so:
			// the pull was routed to a node that never had the file (issue #1005),
			// and demoting here would destroy an artifact that is perfectly fine
			// elsewhere.
			if verdict := resolveMissingArtifact(ctx, record); verdict != artifactMissingVerdictNone {
				return nil, nil, fmt.Errorf("artifact source missing: %w", missingArtifactError(record, verdict))
			}
			return nil, nil, fmt.Errorf("artifact source missing: %w", err)
		}
		return nil, nil, err
	}
	return record, f, nil
}
