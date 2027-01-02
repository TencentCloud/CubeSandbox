// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	snapshotv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/snapshot/v1"
	"gorm.io/gorm"
)

// commitSandboxRPCTimeout caps how long runTemplateCommitJob waits on the
// cubelet CommitSandbox RPC. The detached background context has no deadline
// of its own, so a hung cubelet would otherwise leave the job stuck in
// SNAPSHOTTING forever. Typical successful snapshots complete in 5-15s; the
// generous 5 minute ceiling accommodates large memory footprints while still
// guaranteeing eventual failure resolution.
const commitSandboxRPCTimeout = 5 * time.Minute

// cleanupTemplateRPCTimeout bounds the best-effort cleanup RPC used when the
// commit job rolls back after a partial success.
const cleanupTemplateRPCTimeout = 1 * time.Minute

// Bounds for waiting on cubestor's asynchronous publish before marking a
// committed template READY. Vars so tests can shorten them.
var (
	cubestorCommitPublishTimeout      = 5 * time.Minute
	cubestorCommitPublishWaitStep     = 30 * time.Second
	cubestorCommitPublishPollInterval = 1 * time.Second
)

// JobPhaseSnapshotting / JobPhaseRegistering are declared with the rest of
// the JobPhase* set in template_image.go; they are referenced here without
// re-declaration to avoid duplicate constants.

func SubmitTemplateCommit(ctx context.Context, requestID, sandboxID, nodeID, nodeIP, templateID string, override *sandboxtypes.CreateCubeSandboxReq) (info *sandboxtypes.TemplateImageJobInfo, err error) {
	requestID = strings.TrimSpace(requestID)
	reusedExistingJob := false
	jobID := ""
	ctx, submitSpan := telemetry.StartSpanIfTraced(ctx, telemetry.SpanTemplateCommitSubmit,
		telemetry.Str(telemetry.AttrRequestID, requestID),
		telemetry.Str(telemetry.AttrSandboxID, sandboxID),
		telemetry.Str(telemetry.AttrTemplateID, templateID),
		telemetry.Str(telemetry.AttrNodeID, nodeID),
		telemetry.Str(telemetry.AttrNodeIP, nodeIP),
	)
	defer func() {
		attrs := []telemetry.Attr{telemetry.Bool(telemetry.AttrReused, reusedExistingJob)}
		if jobID != "" {
			attrs = append(attrs, telemetry.Str(telemetry.AttrJobID, jobID))
		}
		submitSpan.SetAttrs(attrs...)
		submitSpan.End(err)
	}()

	if !isReady() {
		return nil, ErrTemplateStoreNotInitialized
	}
	if requestID == "" {
		return nil, errors.New("requestID is required for commit; retry should generate a new request id")
	}
	req, err := prepareTemplateCommitRequest(ctx, requestID, sandboxID, templateID, override)
	if err != nil {
		return nil, err
	}
	createReq, templateID, err := NormalizeRequest(req)
	if err != nil {
		return nil, err
	}
	storedReq, err := normalizeStoredTemplateRequest(req, false)
	if err != nil {
		return nil, err
	}
	requestSnapshot, err := marshalTemplateCommitJobRequest(storedReq)
	if err != nil {
		return nil, err
	}
	jobID = uuid.New().String()
	attemptNo := int32(1)
	retryOfJobID := ""
	if err := withTemplateWriteLock(templateID, func() error {
		// Idempotency: the same (request_id, COMMIT) tuple uniquely identifies a
		// commit attempt. Reuse a prior job when payload matches; reject on drift.
		if job, err := getTemplateImageJobByRequestOperation(ctx, requestID, JobOperationCommit); err == nil {
			if job.RequestJSON == requestSnapshot {
				jobID = job.JobID
				reusedExistingJob = true
				return nil
			}
			return fmt.Errorf("%w: request_id=%s already used with a different commit payload (job_id=%s)", ErrTemplateAttemptInProgress, requestID, job.JobID)
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		definitionFailed := false
		if def, err := GetDefinition(ctx, templateID); err == nil {
			if strings.EqualFold(def.Status, StatusFailed) {
				definitionFailed = true
			} else {
				return fmt.Errorf("template %s already exists; committed template specs are immutable", templateID)
			}
		} else if !errors.Is(err, ErrTemplateNotFound) {
			return err
		}

		if job, err := getActiveTemplateImageJobByTemplateID(ctx, templateID); err == nil {
			if job.RequestJSON == requestSnapshot {
				jobID = job.JobID
				reusedExistingJob = true
				return nil
			}
			return fmt.Errorf("%w: template %s is currently %s (job_id=%s)", ErrTemplateAttemptInProgress, templateID, strings.ToLower(job.Status), job.JobID)
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		var latestJob *models.TemplateImageJob
		if job, err := getLatestTemplateImageJobByTemplateID(ctx, templateID); err == nil {
			latestJob = job
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		if definitionFailed {
			if err := cleanupTemplateReplicas(ctx, templateID); err != nil {
				return err
			}
			if err := cleanupTemplateMetadata(ctx, templateID); err != nil {
				return err
			}
		}

		if latestJob != nil {
			attemptNo = nextAttemptNoFromLatest(latestJob.AttemptNo)
			retryOfJobID = latestJob.JobID
		}
		record := newCommitTemplateImageJobRecord(jobID, requestID, templateID, nodeID, nodeIP, createReq, requestSnapshot, attemptNo, retryOfJobID)
		record.SandboxID = sandboxID
		if createErr := store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).Create(record).Error; createErr != nil {
			// Concurrent writer may have inserted the same (request_id, COMMIT)
			// tuple between our lookup and create. Fall back to idempotent reuse.
			if isDuplicateKeyError(createErr) {
				if job, lookupErr := getTemplateImageJobByRequestOperation(ctx, requestID, JobOperationCommit); lookupErr == nil {
					if job.RequestJSON == requestSnapshot {
						jobID = job.JobID
						reusedExistingJob = true
						return nil
					}
					return fmt.Errorf("%w: request_id=%s already used with a different commit payload (job_id=%s)", ErrTemplateAttemptInProgress, requestID, job.JobID)
				}
			}
			return createErr
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if reusedExistingJob {
		return GetTemplateImageJobInfo(ctx, jobID)
	}

	// runTemplateCommitJob historically ran synchronously on the HTTP handler
	// goroutine, which (a) blocked the caller for the full snapshot duration
	// (≈10–30s for a 2C2000M sandbox) defeating the asynchronous build_id +
	// poll contract introduced by PR #227, and (b) made any panic inside the
	// job invisible to the response. Match the sibling SubmitTemplateImage()
	// path: detach the context (so HTTP client disconnects do not cancel the
	// background work) and dispatch onto a fresh goroutine.
	jobCtx := telemetry.DetachTrace(detachTemplateImageJobContext(ctx, "template_commit", map[string]any{
		"job_id":          jobID,
		"template_id":     templateID,
		"attempt_no":      attemptNo,
		"retry_of_job_id": retryOfJobID,
		"sandbox_id":      sandboxID,
		"node_id":         nodeID,
		"node_ip":         nodeIP,
	}), ctx)
	go runTemplateCommitJob(jobCtx, jobID, sandboxID, nodeID, nodeIP, createReq, storedReq)

	return GetTemplateImageJobInfo(ctx, jobID)
}

func prepareTemplateCommitRequest(ctx context.Context, requestID, sandboxID, templateID string, override *sandboxtypes.CreateCubeSandboxReq) (*sandboxtypes.CreateCubeSandboxReq, error) {
	base, err := loadSandboxCreateRequestFn(ctx, sandboxID)
	if err != nil {
		return nil, fmt.Errorf("load sandbox create request for template commit: %w", err)
	}
	if base == nil {
		return nil, errors.New("sandbox create request is empty")
	}

	source := base
	if override == nil {
		// Do not inherit a single sandbox's node placement pin onto the
		// committed template; callers that want a scoped template pass an
		// explicit override with distribution_scope.
		source.DistributionScope = nil
	} else {
		source, err = cloneCreateRequest(override)
		if err != nil {
			return nil, err
		}
		// The public create_request response deliberately omits the
		// template-managed QoS annotations. A commit override must recover
		// them from the sandbox spec; failing that lookup must fail the
		// commit instead of silently producing an unthrottled template.
		inheritTemplateManagedQosAnnotations(source, base)
		// Hotplug capacity ceilings are baked into the captured VM snapshot
		// metadata (cpu_max / memory_max) and must match the live sandbox.
		inheritVMHotplugLimitAnnotations(source, base)
		// Public create_request responses omit artifact download annotations and
		// image tokens. Restore them from the source sandbox when the override
		// still names the same artifact or image, then reject a request that
		// still cannot be downloaded or that replays a blank inject secret.
		if err := restoreCommitOverrideCredentials(source, base); err != nil {
			return nil, err
		}
		if err := validateCommitOverrideInjectSecrets(source.CubeNetworkConfig); err != nil {
			return nil, err
		}
	}
	if source.Request == nil {
		source.Request = &sandboxtypes.Request{}
	}
	source.RequestID = requestID
	source.Resources = nil
	if source.Annotations == nil {
		source.Annotations = map[string]string{}
	}
	source.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] = strings.TrimSpace(templateID)
	// Commit never sets display_name, so scrub the inherited alias to keep the
	// committed template from reporting the source template's alias.
	delete(source.Annotations, constants.CubeAnnotationAppSnapshotTemplateAlias)
	delete(source.Labels, constants.CubeAnnotationAppSnapshotTemplateAlias)
	// The committed template snapshot's boot spec is the sandbox's current spec.
	delete(source.Annotations, constants.CubeAnnotationVMSnapshotCPU)
	delete(source.Annotations, constants.CubeAnnotationVMSnapshotMemoryMB)
	return source, nil
}

func inheritVMHotplugLimitAnnotations(dst, src *sandboxtypes.CreateCubeSandboxReq) {
	if dst == nil || src == nil {
		return
	}
	if dst.Annotations == nil {
		dst.Annotations = make(map[string]string)
	}
	for _, key := range []string{
		constants.CubeAnnotationVMMaxCPU,
		constants.CubeAnnotationVMMaxMemoryMB,
	} {
		if value := strings.TrimSpace(src.Annotations[key]); value != "" {
			dst.Annotations[key] = value
		} else {
			delete(dst.Annotations, key)
		}
	}
}

func inheritTemplateManagedQosAnnotations(dst, src *sandboxtypes.CreateCubeSandboxReq) {
	if dst == nil || src == nil || src.Annotations == nil {
		return
	}
	if dst.Annotations == nil {
		dst.Annotations = make(map[string]string)
	}
	for _, key := range constants.TemplateManagedQosAnnotationKeys {
		if _, exists := dst.Annotations[key]; exists {
			continue
		}
		if value, ok := src.Annotations[key]; ok {
			dst.Annotations[key] = value
		}
	}
}

func rejectCallerSuppliedArtifactDownloadAnnotations(req *sandboxtypes.CreateCubeSandboxReq) error {
	if req == nil {
		return nil
	}
	checkMap := func(annotations map[string]string) error {
		for _, key := range constants.TemplateManagedArtifactDownloadAnnotationKeys {
			if _, ok := annotations[key]; ok {
				return fmt.Errorf("%w: %s is managed by CubeMaster and cannot be supplied", ErrInvalidCommitOverride, key)
			}
		}
		return nil
	}
	if err := checkMap(req.Annotations); err != nil {
		return err
	}
	for _, ctr := range req.Containers {
		if ctr == nil {
			continue
		}
		if err := checkMap(ctr.Annotations); err != nil {
			return err
		}
		if ctr.Image != nil {
			if err := checkMap(ctr.Image.Annotations); err != nil {
				return err
			}
		}
	}
	return nil
}

func restoreCommitOverrideCredentials(dst, src *sandboxtypes.CreateCubeSandboxReq) error {
	if dst == nil || src == nil {
		return nil
	}
	if err := rejectCallerSuppliedArtifactDownloadAnnotations(dst); err != nil {
		return err
	}
	topArtifactID := strings.TrimSpace(dst.Annotations[constants.CubeAnnotationRootfsArtifactID])
	matchedTopArtifact := false
	for i, dstCtr := range dst.Containers {
		if dstCtr == nil || dstCtr.Image == nil {
			continue
		}
		srcCtr := matchingCommitContainer(src.Containers, dstCtr, i)
		if srcCtr == nil || srcCtr.Image == nil {
			if artifactID := imageAnnotation(dstCtr.Image, constants.CubeAnnotationRootfsArtifactID); artifactID != "" {
				return fmt.Errorf("%w: container %d artifact %s has no download url", ErrInvalidCommitOverride, i, artifactID)
			}
			continue
		}
		if sameImageRef(dstCtr.Image, srcCtr.Image) &&
			strings.TrimSpace(dstCtr.Image.Token) == "" &&
			imageAnnotation(dstCtr.Image, constants.CubeAnnotationsImageToken) == "" {
			dstCtr.Image.Token = srcCtr.Image.Token
			copyMissingImageAnnotation(dstCtr.Image, srcCtr.Image, constants.CubeAnnotationsImageToken)
		}
		dstArtifactID := imageAnnotation(dstCtr.Image, constants.CubeAnnotationRootfsArtifactID)
		srcArtifactID := imageAnnotation(srcCtr.Image, constants.CubeAnnotationRootfsArtifactID)
		if dstArtifactID != "" && dstArtifactID == srcArtifactID {
			copyMissingImageAnnotation(dstCtr.Image, srcCtr.Image, constants.CubeAnnotationRootfsArtifactURL)
			copyMissingImageAnnotation(dstCtr.Image, srcCtr.Image, constants.CubeAnnotationRootfsArtifactToken)
		}
		if imageAnnotation(dstCtr.Image, constants.CubeAnnotationRootfsArtifactURL) != "" {
			if topArtifactID != "" && dstArtifactID == topArtifactID {
				matchedTopArtifact = true
			}
		} else if dstArtifactID != "" {
			return fmt.Errorf("%w: container %d artifact %s has no download url", ErrInvalidCommitOverride, i, dstArtifactID)
		}
	}
	if topArtifactID != "" && !matchedTopArtifact {
		return fmt.Errorf("%w: artifact %s has no download url", ErrInvalidCommitOverride, topArtifactID)
	}
	return nil
}

func matchingCommitContainer(containers []*sandboxtypes.Container, want *sandboxtypes.Container, index int) *sandboxtypes.Container {
	if want != nil && want.Name != "" {
		for _, candidate := range containers {
			if candidate != nil && candidate.Name == want.Name {
				return candidate
			}
		}
	}
	if index >= 0 && index < len(containers) {
		return containers[index]
	}
	return nil
}

func sameImageRef(dst, src *sandboxtypes.ImageSpec) bool {
	return dst != nil && src != nil && strings.TrimSpace(dst.Image) != "" && strings.TrimSpace(dst.Image) == strings.TrimSpace(src.Image)
}

func imageAnnotation(image *sandboxtypes.ImageSpec, key string) string {
	if image == nil || image.Annotations == nil {
		return ""
	}
	return strings.TrimSpace(image.Annotations[key])
}

func copyMissingImageAnnotation(dst, src *sandboxtypes.ImageSpec, key string) {
	if dst == nil || imageAnnotation(dst, key) != "" {
		return
	}
	value := imageAnnotation(src, key)
	if value == "" {
		return
	}
	if dst.Annotations == nil {
		dst.Annotations = map[string]string{}
	}
	dst.Annotations[key] = value
}

func validateCommitOverrideInjectSecrets(cfg *sandboxtypes.CubeNetworkConfig) error {
	if cfg == nil {
		return nil
	}
	for ruleIdx, rule := range cfg.Rules {
		if rule == nil || rule.Action == nil || !rule.Action.Allow {
			continue
		}
		for injectIdx, inject := range rule.Action.Inject {
			if inject != nil && strings.TrimSpace(inject.Secret) == "" {
				return fmt.Errorf(
					"%w: cube_network_config.rules[%d].action.inject[%d].secret is empty; "+
						"public create_request responses omit inject secrets, so re-supply the secret or omit create_request",
					ErrInvalidCommitOverride, ruleIdx, injectIdx,
				)
			}
		}
	}
	return nil
}

func runTemplateCommitJob(ctx context.Context, jobID, sandboxID, nodeID, nodeIP string, createReq, storedReq *sandboxtypes.CreateCubeSandboxReq) {
	nodeIP = localcache.ResolveNodeIP(nodeID, nodeIP)
	var jobErr error
	phase := JobPhaseSnapshotting
	commitInFlight := false
	templateID := createReq.Annotations[constants.CubeAnnotationAppSnapshotTemplateID]
	logger := log.G(ctx).WithFields(map[string]any{
		"job_id":      jobID,
		"template_id": templateID,
		"sandbox_id":  sandboxID,
		"node_id":     nodeID,
		"node_ip":     nodeIP,
	})
	ctx, runTrace := startTemplateCommitRun(ctx, jobID, createReq.RequestID, templateID, sandboxID, nodeID, nodeIP)
	// End spans after recover so a panic does not leak them.
	defer func() {
		if r := recover(); r != nil {
			stack := string(debug.Stack())
			logger.Errorf("template commit job panic: %v\n%s", r, stack)
			jobErr = fmt.Errorf("template commit job panic: %v", r)
			failure := map[string]any{
				"status":        JobStatusFailed,
				"phase":         phase,
				"progress":      100,
				"error_message": jobErr.Error(),
			}
			if commitInFlight {
				_ = recordCommitFailure(ctx, jobID, nodeID, nodeIP, failure)
			} else {
				_ = updateTemplateImageJob(ctx, jobID, failure)
			}
		}
		runTrace.finish(jobErr)
	}()
	snapshotCtx := runTrace.startSnapshot(ctx, sandboxID, templateID, nodeIP)
	_ = updateTemplateImageJob(snapshotCtx, jobID, map[string]any{
		"status":   JobStatusRunning,
		"phase":    JobPhaseSnapshotting,
		"progress": 10,
	})

	rawCommitBackend := storageBackendFromCreate(createReq)
	commitBackend, err := resolvePersistedCreateBackend(createReq)
	if err != nil {
		runTrace.endSnapshotErr(err)
		errMsg := fmt.Sprintf("invalid storage backend for template commit: %v", err)
		logger.Errorf("%s", errMsg)
		jobErr = errors.New(errMsg)
		_ = updateTemplateImageJob(ctx, jobID, map[string]any{
			"status":          JobStatusFailed,
			"phase":           JobPhaseSnapshotting,
			"progress":        100,
			"template_status": StatusFailed,
			"error_message":   errMsg,
		})
		return
	}
	commitCtx, commitCancel := context.WithTimeout(cubelet.WithBuildJobID(snapshotCtx, jobID), commitSandboxRPCTimeout)
	defer commitCancel()
	commitInFlight = true
	commitRsp, err := cubelet.CommitSandbox(buildContext(commitCtx, jobID), cubelet.GetCubeletAddr(nodeIP), &cubeboxv1.CommitSandboxRequest{
		RequestID:   uuid.NewString(),
		SandboxID:   sandboxID,
		TemplateID:  templateID,
		SnapshotDir: createReq.SnapshotDir,
		Backend:     rawCommitBackend,
	})
	commitInFlight = false
	commitCancel()
	if err != nil {
		runTrace.endSnapshotErr(err)
		errMsg := fmt.Sprintf("cubelet CommitSandbox transport error: %v", err)
		logger.Errorf("%s", errMsg)
		jobErr = errors.New(errMsg)
		_ = recordCommitFailure(ctx, jobID, nodeID, nodeIP, map[string]any{
			"status":        JobStatusFailed,
			"phase":         JobPhaseSnapshotting,
			"progress":      100,
			"error_message": errMsg,
		})
		return
	}
	// Cubelet returns errorcode.ErrorCode_Success (=200) on success, not 0.
	// All other call sites in CubeMaster compare against int(ErrorCode_Success);
	// this site is the only one that historically wrote `!= 0`, which silently
	// flipped every successful commit into a FAILED job with empty error_message.
	retCode := int(commitRsp.GetRet().GetRetCode())
	runTrace.endSnapshotCode(retCode)
	if commitRsp.GetRet() == nil || retCode != int(errorcode.ErrorCode_Success) {
		errMsg := buildCommitFailureMessage(commitRsp)
		logger.Errorf("cubelet CommitSandbox returned non-success: %s snapshot_path=%q", errMsg, commitRsp.GetSnapshotPath())
		jobErr = errors.New(errMsg)
		_ = recordCommitFailure(ctx, jobID, nodeID, nodeIP, map[string]any{
			"status":        JobStatusFailed,
			"phase":         JobPhaseSnapshotting,
			"progress":      100,
			"error_message": errMsg,
		})
		return
	}

	registerCtx := runTrace.startRegister(ctx, jobID, templateID)
	snapshotPath := commitRsp.GetSnapshotPath()
	phase = JobPhaseRegistering
	_ = updateTemplateImageJob(registerCtx, jobID, map[string]any{
		"phase":         phase,
		"progress":      70,
		"node_id":       nodeID,
		"node_ip":       nodeIP,
		"snapshot_path": snapshotPath,
	})

	definitionCreated := false
	cleanupOnFailure := func(cause error) {
		if cause == nil {
			cause = errors.New("template commit job failed: unknown cause")
		}
		// v4+: master no longer passes physical SnapshotPath/Objects to
		// cubelet on cleanup. Cubelet resolves them from its local snapshot
		// catalog written during CommitSandbox (with deterministic fallback).
		// We always attempt cleanup (even before cubelet reports a snapshot
		// path) because partial-failure rollback may need to remove a half-
		// written entry. The bounded RPC timeout protects the goroutine from
		// a hung cubelet.
		cleanupCtx, cleanupTrace := traceTemplateCommitCleanup(registerCtx, templateID, nodeIP)
		var spanErr error
		defer cleanupTrace.finish(&spanErr)
		rpcCtx, rpcCancel := context.WithTimeout(cleanupCtx, cleanupTemplateRPCTimeout)
		cleanupRsp, cleanupErr := cubelet.CleanupTemplate(rpcCtx, cubelet.GetCubeletAddr(nodeIP), &cubeboxv1.CleanupTemplateRequest{
			RequestID:  uuid.NewString(),
			TemplateID: templateID,
			Backend:    pinnedCleanupBackend(commitBackend),
		})
		rpcCancel()
		// A business Ret failure flags the span but is not folded into cause.
		originCleaned := cleanupErr == nil && cleanupRsp != nil && int(cleanupRsp.GetRet().GetRetCode()) == int(errorcode.ErrorCode_Success)
		spanErr = cleanupErr
		if spanErr == nil && !originCleaned {
			spanErr = fmt.Errorf("cleanup template returned non-success: ret_code=%d", int(cleanupRsp.GetRet().GetRetCode()))
		}
		if cleanupErr != nil {
			cause = errors.Join(cause, cleanupErr)
		}
		if definitionCreated && !originCleaned && isReady() {
			if _, markErr := markReplicaCleanupRequired(cleanupCtx, templateID, templateCleanupLocator{NodeID: nodeID, NodeIP: nodeIP}); markErr != nil {
				logger.Warnf("mark origin replica cleanup_required failed template=%s node=%s: %v", templateID, nodeID, markErr)
			}
		}
		if definitionCreated {
			if metaErr := cleanupTemplateMetadata(cleanupCtx, templateID); metaErr != nil {
				cause = errors.Join(cause, metaErr)
				spanErr = errors.Join(spanErr, metaErr)
			}
		}
		logger.Errorf("template commit job rolling back to FAILED: %v", cause)
		if writeErr := updateTemplateImageJob(cleanupCtx, jobID, map[string]any{
			"status":          JobStatusFailed,
			"phase":           JobPhaseRegistering,
			"progress":        100,
			"template_status": StatusFailed,
			"error_message":   cause.Error(),
		}); writeErr != nil {
			spanErr = errors.Join(spanErr, writeErr)
		}
		invalidateTemplateCaches(templateID)
		jobErr = cause
	}

	if constants.IsSharedRemoteBackend(commitBackend) {
		if err := waitForSharedTemplatePublish(registerCtx, nodeIP, templateID, commitBackend); err != nil {
			cleanupOnFailure(err)
			return
		}
	}

	originFactsJSON := originHostFactsJSON(registerCtx, nodeID)
	if err := createDefinitionWithOptions(registerCtx, templateID, storedReq, createReq.InstanceType, constants.GetAppSnapshotVersion(createReq.Annotations), definitionCreateOptions{
		OriginSandboxID:           sandboxID,
		OriginNodeID:              nodeID,
		OriginHostFactsJSON:       originFactsJSON,
		StorageBackend:            commitBackend,
		RootfsSizeBytesAtSnapshot: commitRsp.GetRootfsSizeBytes(),
	}); err != nil {
		cleanupOnFailure(err)
		return
	}
	definitionCreated = true
	if cacheErr := setTemplateRequestCache(templateID, storedReq); cacheErr != nil {
		logger.Warnf("set template request cache fail:%v", cacheErr)
	}

	healthy := healthyTemplateNodes(createReq.InstanceType)
	originMachineType := resolveOriginMachineTypeForCommit(nodeID, nodeIP, "", healthy)
	originReplica := ReplicaStatus{
		NodeID:              nodeID,
		NodeIP:              nodeIP,
		InstanceType:        createReq.InstanceType,
		Spec:                calculateRequestSpec(createReq),
		Status:              ReplicaStatusReady,
		Phase:               ReplicaPhaseReady,
		LastJobID:           jobID,
		OriginHostFactsJSON: originFactsJSON,
		OriginMachineType:   originMachineType,
	}
	bindGuestVersionToReplica(&originReplica, commitRsp.GetGuestImageVersion(), commitRsp.GetAgentVersion(), commitRsp.GetKernelVersion(), commitRsp.GetShimVersion())
	if err := UpsertReplica(registerCtx, templateID, createReq.InstanceType, originReplica); err != nil {
		cleanupOnFailure(err)
		return
	}

	allReplicas := []ReplicaStatus{originReplica}
	templateStatus := StatusReady
	lastError := ""
	expectedNodes := int32(1)
	readyNodes := int32(1)
	failedNodes := int32(0)

	// Shared-remote backends (jfs, cubestor) publish the committed snapshot into
	// shared storage so any host-compatible node in the cluster can restore from
	// it without copying the snapshot. Local backends (xfs) keep the committed
	// template pinned to the origin node only.
	if constants.IsSharedRemoteBackend(commitBackend) {
		scopedHealthy := filterCommitHealthyNodesByScope(healthy, createReq.DistributionScope)
		origin := commitOriginCompat{
			nodeID:      nodeID,
			facts:       parseFrozenHostFacts(originFactsJSON),
			machineType: originMachineType,
		}
		compatibleTargets, incompatible := partitionCommitTargetNodes(nodeID, nodeIP, origin, scopedHealthy)
		if len(incompatible) > 0 {
			logger.Infof("template commit %s: skipping %d incompatible target node(s) for warm snapshot restore; first=%v",
				templateID, len(incompatible), incompatible[0].err)
		}
		var baseFailed map[string]error
		if len(compatibleTargets) > 0 {
			baseFailed = ensureCommitBaseArtifactOnNodes(registerCtx, storedReq, templateID, jobID, compatibleTargets)
		}
		expectedNodes = int32(1 + len(compatibleTargets))
		failedNodes = int32(len(baseFailed))
		readyNodes = max(expectedNodes-failedNodes, 0)
		if failedNodes > 0 {
			templateStatus = StatusPartiallyReady
			lastError = firstCommitNodeError(compatibleTargets, baseFailed)
		}
	}

	if err := UpdateDefinitionStatus(registerCtx, templateID, templateStatus, lastError); err != nil {
		cleanupOnFailure(err)
		return
	}
	invalidateTemplateCaches(templateID)
	setTemplateLocalityCache(templateID, allReplicas)
	registerReadyTemplateReplicas(templateID, allReplicas)
	if writeErr := updateTemplateImageJob(registerCtx, jobID, map[string]any{
		"status":              JobStatusReady,
		"phase":               JobPhaseRegistering,
		"progress":            100,
		"expected_node_count": expectedNodes,
		"ready_node_count":    readyNodes,
		"failed_node_count":   failedNodes,
		"template_status":     templateStatus,
		"error_message":       lastError,
	}); writeErr != nil {
		jobErr = writeErr
	}
	logger.Infof("template commit job finished: template_status=%s expected=%d ready=%d failed=%d",
		templateStatus, expectedNodes, readyNodes, failedNodes)
}

// waitForSharedTemplatePublish blocks until the origin node finishes
// publishing a committed shared-remote template (cubestor or jfs) into the
// shared tier.
func waitForSharedTemplatePublish(ctx context.Context, nodeIP, templateID, backend string) error {
	normalized, err := constants.NormalizeSnapshotBackend(backend)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(cubestorCommitPublishTimeout)
	var lastState, lastMsg string
	var lastErr error

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if lastErr != nil {
				return fmt.Errorf("timed out waiting for %s template %s publish (last_error=%v)", normalized, templateID, lastErr)
			}
			return fmt.Errorf("timed out waiting for %s template %s publish (last_state=%q msg=%q)", normalized, templateID, lastState, lastMsg)
		}

		waitStep := cubestorCommitPublishWaitStep
		if waitStep <= 0 || waitStep > remaining {
			waitStep = remaining
		}
		rpcTimeout := waitStep + 10*time.Second
		if rpcTimeout > remaining+time.Second {
			rpcTimeout = remaining + time.Second
		}

		rpcCtx, cancel := context.WithTimeout(ctx, rpcTimeout)
		st, err := cubelet.SnapshotStatus(rpcCtx, cubelet.GetCubeletAddr(nodeIP), &snapshotv1.StatusRequest{
			RequestId:   uuid.NewString(),
			SnapshotId:  templateID,
			Backend:     normalized,
			WaitReadyMs: int32(waitStep.Milliseconds()),
		})
		cancel()

		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = err
		} else if st != nil {
			lastErr = nil
			lastState = strings.ToLower(strings.TrimSpace(st.GetState()))
			lastMsg = strings.TrimSpace(st.GetMessage())
			if st.GetRemoteReady() || lastState == constants.RemoteStatusReady {
				return nil
			}
			if lastState == constants.RemoteStatusFailed {
				if lastMsg == "" {
					lastMsg = "unknown publish error"
				}
				return fmt.Errorf("%s publish failed for template %s: %s", normalized, templateID, lastMsg)
			}
		}

		remaining = time.Until(deadline)
		if remaining <= 0 {
			continue
		}
		sleepDur := cubestorCommitPublishPollInterval
		if sleepDur <= 0 {
			sleepDur = 100 * time.Millisecond
		}
		if sleepDur > remaining {
			sleepDur = remaining
		}
		timer := time.NewTimer(sleepDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// buildCommitFailureMessage produces a never-empty error message for the failure
// branch of runTemplateCommitJob. Cubelet's CommitSandbox sometimes returns a
// non-success Ret with empty RetMsg; the previous implementation silently
// overwrote the fallback message with that empty string and stored an empty
// error_message in t_cube_template_image_job, making post-mortem impossible.
func buildCommitFailureMessage(commitRsp *cubeboxv1.CommitSandboxResponse) string {
	if commitRsp == nil {
		return "commit sandbox failed: cubelet returned nil response"
	}
	ret := commitRsp.GetRet()
	if ret == nil {
		return "commit sandbox failed: cubelet returned empty Ret"
	}
	retCode := int(ret.GetRetCode())
	retMsg := strings.TrimSpace(ret.GetRetMsg())
	if retMsg == "" {
		return fmt.Sprintf("commit sandbox failed: retCode=%d (empty retMsg)", retCode)
	}
	return fmt.Sprintf("commit sandbox failed: retCode=%d retMsg=%s", retCode, retMsg)
}

func newCommitTemplateImageJobRecord(
	jobID, requestID, templateID, nodeID, nodeIP string,
	createReq *sandboxtypes.CreateCubeSandboxReq,
	requestSnapshot string,
	attemptNo int32,
	retryOfJobID string,
) *models.TemplateImageJob {
	return &models.TemplateImageJob{
		JobID:                   jobID,
		TemplateID:              templateID,
		RequestID:               requestID,
		AttemptNo:               attemptNo,
		RetryOfJobID:            retryOfJobID,
		Operation:               JobOperationCommit,
		NodeID:                  nodeID,
		NodeIP:                  nodeIP,
		TemplateSpecFingerprint: buildCommitTemplateSpecFingerprintFromSnapshot(requestSnapshot),
		InstanceType:            createReq.InstanceType,
		NetworkType:             createReq.NetworkType,
		Status:                  JobStatusPending,
		Phase:                   JobPhaseSnapshotting,
		Progress:                0,
		RequestJSON:             requestSnapshot,
	}
}

func getTemplateImageJobByRequestOperation(ctx context.Context, requestID, operation string) (*models.TemplateImageJob, error) {
	record := &models.TemplateImageJob{}
	err := store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).
		Where("request_id = ? AND operation = ?", requestID, operation).
		Order("id desc").First(record).Error
	if err != nil {
		return nil, err
	}
	return record, nil
}

func isDuplicateKeyError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "1062") ||
		strings.Contains(msg, "duplicate entry") ||
		strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "duplicate key")
}

func nodeMachineTypeForCommit(n *node.Node) string {
	if n == nil {
		return ""
	}
	if mt := strings.TrimSpace(n.NodeLabels[constants.LabelMachineType]); mt != "" {
		return mt
	}
	return nodemeta.NodeMachineType(n.ID(), n.HostIP())
}

type commitIncompatibleNode struct {
	node *node.Node
	err  error
}

type commitOriginCompat struct {
	nodeID      string
	facts       *nodemeta.HostFacts
	machineType string
}

func (o commitOriginCompat) checkNode(target *node.Node) error {
	if target == nil {
		return commitNodeCompatibilityError(o.facts, o.machineType, nil)
	}
	effectiveMT := effectiveOriginMachineTypeForTarget(o.nodeID, target.ID(), o.machineType, nodeMachineTypeForCommit(target))
	return commitNodeCompatibilityError(o.facts, effectiveMT, target)
}

func commitNodeCompatibilityError(originFacts *nodemeta.HostFacts, originMachineType string, target *node.Node) error {
	if originFacts == nil {
		return nil
	}
	if target == nil || target.HostFacts == nil {
		nodeID := ""
		if target != nil {
			nodeID = target.ID()
		}
		return fmt.Errorf("target node %s incompatible for warm snapshot restore: %s", nodeID, RestoreCompatReasonTargetNodeUnknown)
	}
	dims := hostFactDimensionsFor(originFacts, target.HostFacts, originMachineType, nodeMachineTypeForCommit(target), true)
	if allRequiredDimensionsMatch(dims) {
		return nil
	}
	reason := rejectionReason(dims, false)
	if reason == "" {
		reason = "incompatible host facts for warm snapshot restore"
	}
	return fmt.Errorf("target node %s incompatible for warm snapshot restore: %s", target.ID(), reason)
}

func filterCommitHealthyNodesByScope(healthy []*node.Node, scope []string) []*node.Node {
	if len(scope) == 0 {
		return healthy
	}
	allowed := make(map[string]struct{}, len(scope))
	for _, item := range scope {
		if item = strings.TrimSpace(item); item != "" {
			allowed[item] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		return healthy
	}
	filtered := make([]*node.Node, 0, len(healthy))
	for _, n := range healthy {
		if n == nil {
			continue
		}
		if _, ok := allowed[strings.TrimSpace(n.ID())]; ok {
			filtered = append(filtered, n)
		} else if _, ok := allowed[strings.TrimSpace(n.HostIP())]; ok {
			filtered = append(filtered, n)
		}
	}
	return filtered
}

func firstCommitNodeError(compatible []*node.Node, baseFailed map[string]error) string {
	for _, n := range compatible {
		if n == nil {
			continue
		}
		if err := baseFailed[n.ID()]; err != nil {
			return err.Error()
		}
	}
	return ""
}

func sameNodeRef(n *node.Node, nodeID, nodeIP string) bool {
	if n == nil {
		return false
	}
	if id := strings.TrimSpace(nodeID); id != "" && strings.TrimSpace(n.ID()) == id {
		return true
	}
	if ip := strings.TrimSpace(nodeIP); ip != "" && strings.TrimSpace(n.HostIP()) == ip {
		return true
	}
	return false
}

func frozenOriginMachineTypeFromReplicas(replicas []models.TemplateReplica, originNodeID string) string {
	originNodeID = strings.TrimSpace(originNodeID)
	var fallback string
	for i := range replicas {
		rep := &replicas[i]
		if !isReplicaSchedulable(replicaModelToStatus(*rep)) {
			continue
		}
		mt := strings.TrimSpace(rep.OriginMachineType)
		if mt == "" {
			continue
		}
		if originNodeID != "" && strings.TrimSpace(rep.NodeID) == originNodeID {
			return mt
		}
		if fallback == "" {
			fallback = mt
		}
	}
	return fallback
}

func resolveCommitOriginCompat(def *models.TemplateDefinition, replicas []models.TemplateReplica, healthy []*node.Node) commitOriginCompat {
	if def == nil {
		return commitOriginCompat{}
	}
	originNodeID := strings.TrimSpace(def.OriginNodeID)
	return commitOriginCompat{
		nodeID:      originNodeID,
		facts:       parseFrozenHostFacts(def.OriginHostFactsJSON),
		machineType: resolveOriginMachineTypeForCommit(originNodeID, "", frozenOriginMachineTypeFromReplicas(replicas, originNodeID), healthy),
	}
}

// resolveOriginMachineTypeForCommit returns the frozen machine type when set;
// otherwise it falls back to the origin node's live label.
func resolveOriginMachineTypeForCommit(originNodeID, originNodeIP, frozenMachineType string, healthy []*node.Node) string {
	if mt := strings.TrimSpace(frozenMachineType); mt != "" {
		return mt
	}
	for _, n := range healthy {
		if sameNodeRef(n, originNodeID, originNodeIP) {
			return nodeMachineTypeForCommit(n)
		}
	}
	return nodemeta.NodeMachineType(originNodeID, originNodeIP)
}

func partitionCommitTargetNodes(excludeNodeID, excludeNodeIP string, origin commitOriginCompat, targets []*node.Node) (compatible []*node.Node, incompatible []commitIncompatibleNode) {
	for _, n := range targets {
		if n == nil || sameNodeRef(n, excludeNodeID, excludeNodeIP) {
			continue
		}
		if err := origin.checkNode(n); err != nil {
			incompatible = append(incompatible, commitIncompatibleNode{node: n, err: err})
		} else {
			compatible = append(compatible, n)
		}
	}
	return compatible, incompatible
}

// ResolveSharedCommittedTemplateScope narrows scheduling scope for a committed
// template on a shared-remote backend (cubestor/jfs) when heterogeneous nodes
// are present in the cluster. Returns scoped=false when the template is not a
// committed template, has no frozen OriginHostFactsJSON, or all candidate nodes
// are host-compatible. Transient database errors are propagated instead of
// failing open.
func ResolveSharedCommittedTemplateScope(ctx context.Context, templateID, instanceType string, existingScope []string) ([]string, bool, error) {
	templateID = strings.TrimSpace(templateID)
	if templateID == "" {
		return nil, false, nil
	}
	var meta templateCommitCompatMeta
	if v, ok := templateCommitCompatCache.Get(templateID); ok {
		meta, _ = v.(templateCommitCompatMeta)
	} else {
		def, err := GetDefinition(ctx, templateID)
		if err != nil {
			if errors.Is(err, ErrTemplateNotFound) || errors.Is(err, ErrTemplateStoreNotInitialized) {
				return nil, false, nil
			}
			return nil, false, err
		}
		meta = templateCommitCompatMeta{
			committed:           isCommittedTemplateDefinition(def),
			originNodeID:        strings.TrimSpace(def.OriginNodeID),
			originHostFactsJSON: def.OriginHostFactsJSON,
			instanceType:        strings.TrimSpace(def.InstanceType),
		}
		if meta.committed {
			replicas, repErr := ListReplicas(ctx, templateID)
			if repErr != nil && !errors.Is(repErr, ErrTemplateStoreNotInitialized) {
				return nil, false, repErr
			}
			if repErr == nil {
				meta.originMachineType = frozenOriginMachineTypeFromReplicas(replicas, meta.originNodeID)
			}
		}
		templateCommitCompatCache.Set(templateID, meta, templateCacheSetTTL())
	}
	if !meta.committed {
		return nil, false, nil
	}
	originFacts := parseFrozenHostFacts(meta.originHostFactsJSON)
	if originFacts == nil {
		return nil, false, nil
	}
	it := strings.TrimSpace(instanceType)
	if it == "" {
		it = strings.TrimSpace(meta.instanceType)
	}
	allHealthy := healthyTemplateNodes(it)
	candidates := filterCommitHealthyNodesByScope(allHealthy, existingScope)
	if len(candidates) == 0 {
		return nil, false, nil
	}
	origin := commitOriginCompat{
		nodeID:      meta.originNodeID,
		facts:       originFacts,
		machineType: resolveOriginMachineTypeForCommit(meta.originNodeID, "", meta.originMachineType, allHealthy),
	}
	compatible := make([]*node.Node, 0, len(candidates))
	hasIncompatible := false
	for _, n := range candidates {
		if n == nil {
			continue
		}
		if err := origin.checkNode(n); err != nil {
			hasIncompatible = true
		} else {
			compatible = append(compatible, n)
		}
	}
	if !hasIncompatible {
		return nil, false, nil
	}
	if len(compatible) == 0 {
		return nil, false, fmt.Errorf("template %s has no healthy host-compatible nodes for warm snapshot restore", templateID)
	}
	return distributionScopeFromTargets(compatible), true, nil
}

// ensureCommitBaseArtifactOnNodes pre-caches the read-only ext4 base artifact
// (if any) on compatible peer nodes for shared-remote committed templates,
// returning target node IDs that failed to receive the artifact. Templates
// backed by a Cubestor shared OS image volume (img-<artifactID>) already expose
// the base image cluster-wide and skip local per-node downloads.
func ensureCommitBaseArtifactOnNodes(ctx context.Context, storedReq *sandboxtypes.CreateCubeSandboxReq, templateID, jobID string, targets []*node.Node) map[string]error {
	if !isReady() || storedReq == nil || len(targets) == 0 || hasSharedImageVolume(storedReq) {
		return nil
	}
	artifactID := rootfsArtifactIDFromCreateRequest(storedReq)
	if artifactID == "" {
		return nil
	}
	artifact, err := getRootfsArtifactByID(ctx, artifactID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		log.G(ctx).Warnf("lookup commit base artifact %s for template %s failed: %v", artifactID, templateID, err)
		failedByNode := make(map[string]error, len(targets))
		for _, n := range targets {
			if n != nil {
				failedByNode[n.ID()] = fmt.Errorf("lookup base rootfs artifact %s failed: %w", artifactID, err)
			}
		}
		return failedByNode
	}
	if artifact == nil {
		return nil
	}
	missing := targets
	if placements, err := listArtifactNodePlacements(ctx, artifact.ArtifactID); err == nil {
		missing = nodesWithoutArtifactPlacement(placements, targets)
	}
	if len(missing) == 0 {
		return nil
	}
	if err := ensureArtifactDistributable(ctx, artifact); err != nil {
		log.G(ctx).Warnf("commit base artifact %s not distributable for template %s: %v", artifactID, templateID, err)
		failedByNode := make(map[string]error, len(missing))
		for _, n := range missing {
			if n != nil {
				failedByNode[n.ID()] = fmt.Errorf("base rootfs artifact %s unavailable: %w", artifactID, err)
			}
		}
		return failedByNode
	}
	req := &sandboxtypes.CreateTemplateFromImageReq{
		Request:           &sandboxtypes.Request{RequestID: uuid.NewString()},
		TemplateID:        templateID,
		InstanceType:      storedReq.InstanceType,
		WritableLayerSize: artifact.WritableLayerSize,
		Backend:           storageBackendFromCreate(storedReq),
	}
	readyTargets, _, ready, failed, distErr := distributeRootfsArtifactToNodes(ctx, req, storedReq, artifact, templateID, jobID, missing, replicaWriteNone)
	log.G(ctx).Infof("commit base artifact %s pre-cache for template %s: targets=%d ready=%d failed=%d err=%v",
		artifactID, templateID, len(missing), ready, failed, distErr)
	if failed == 0 && len(readyTargets) == len(missing) {
		return nil
	}
	readySet := make(map[string]struct{}, len(readyTargets))
	for _, n := range readyTargets {
		if n != nil {
			readySet[n.ID()] = struct{}{}
		}
	}
	failedByNode := make(map[string]error, len(missing))
	for _, n := range missing {
		if n == nil {
			continue
		}
		if _, ok := readySet[n.ID()]; ok {
			continue
		}
		if distErr != nil {
			failedByNode[n.ID()] = fmt.Errorf("distribute base rootfs artifact %s failed: %w", artifactID, distErr)
		} else {
			failedByNode[n.ID()] = fmt.Errorf("distribute base rootfs artifact %s failed on node %s", artifactID, n.ID())
		}
	}
	return failedByNode
}
