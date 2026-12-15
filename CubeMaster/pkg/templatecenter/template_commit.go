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
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	snapshotv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/snapshot/v1"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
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
	ctx, submitSpan := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateCommitSubmit,
		trace.WithAttributes(
			attribute.String(telemetry.AttrRequestID, requestID),
			attribute.String(telemetry.AttrSandboxID, sandboxID),
			attribute.String(telemetry.AttrTemplateID, templateID),
			attribute.String(telemetry.AttrNodeID, nodeID),
			attribute.String(telemetry.AttrNodeIP, nodeIP),
		))
	defer func() {
		attrs := []attribute.KeyValue{attribute.Bool(telemetry.AttrReused, reusedExistingJob)}
		if jobID != "" {
			attrs = append(attrs, attribute.String(telemetry.AttrJobID, jobID))
		}
		submitSpan.SetAttributes(attrs...)
		telemetry.End(submitSpan, err)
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
	if override != nil {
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

func runTemplateCommitJob(ctx context.Context, jobID, sandboxID, nodeID, nodeIP string, createReq, storedReq *sandboxtypes.CreateCubeSandboxReq) {
	nodeIP = localcache.ResolveNodeIP(nodeID, nodeIP)
	var jobErr error
	templateID := createReq.Annotations[constants.CubeAnnotationAppSnapshotTemplateID]
	logger := log.G(ctx).WithFields(map[string]any{
		"job_id":      jobID,
		"template_id": templateID,
		"sandbox_id":  sandboxID,
		"node_id":     nodeID,
		"node_ip":     nodeIP,
	})
	ctx, runSpan := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateCommitRun,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrRequestID, createReq.RequestID),
			attribute.String(telemetry.AttrTemplateID, templateID),
			attribute.String(telemetry.AttrSandboxID, sandboxID),
			attribute.String(telemetry.AttrNodeID, nodeID),
			attribute.String(telemetry.AttrNodeIP, nodeIP),
		))
	var snapshotSpan, registerSpan trace.Span
	// End spans after recover so a panic does not leak them.
	defer func() {
		if r := recover(); r != nil {
			stack := string(debug.Stack())
			logger.Errorf("template commit job panic: %v\n%s", r, stack)
			jobErr = fmt.Errorf("template commit job panic: %v", r)
			_ = updateTemplateImageJob(ctx, jobID, map[string]any{
				"status":        JobStatusFailed,
				"phase":         JobPhaseSnapshotting,
				"progress":      100,
				"error_message": jobErr.Error(),
			})
		}
		telemetry.End(registerSpan, jobErr)
		telemetry.End(snapshotSpan, jobErr)
		telemetry.End(runSpan, jobErr)
	}()
	snapshotCtx, snapshotSpan := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateCommitSnapshot,
		trace.WithAttributes(
			attribute.String(telemetry.AttrSandboxID, sandboxID),
			attribute.String(telemetry.AttrTemplateID, templateID),
			attribute.String(telemetry.AttrNodeIP, nodeIP),
		))
	_ = updateTemplateImageJob(snapshotCtx, jobID, map[string]any{
		"status":   JobStatusRunning,
		"phase":    JobPhaseSnapshotting,
		"progress": 10,
	})

	commitBackend := storageBackendFromCreate(createReq)
	commitCtx, commitCancel := context.WithTimeout(snapshotCtx, commitSandboxRPCTimeout)
	defer commitCancel()
	target := &node.Node{InsID: nodeID, IP: nodeIP}
	commitCtx, flushLogs := observeBuildLogs(commitCtx, jobID, target, JobPhaseSnapshotting)
	defer flushLogs()
	commitRsp, err := cubelet.CommitSandbox(commitCtx, cubelet.GetCubeletAddr(nodeIP), &cubeboxv1.CommitSandboxRequest{
		RequestID:   uuid.NewString(),
		SandboxID:   sandboxID,
		TemplateID:  templateID,
		SnapshotDir: createReq.SnapshotDir,
		Backend:     commitBackend,
	})
	commitCancel()
	flushLogs()
	event := BuildEvent{JobID: jobID, Component: "CubeMaster", NodeID: nodeID, NodeIP: nodeIP, Phase: JobPhaseSnapshotting, Level: "info", Message: "Snapshot committed", BudgetMS: commitSandboxRPCTimeout.Milliseconds()}
	if err != nil || commitRsp.GetRet() == nil || int(commitRsp.GetRet().GetRetCode()) != int(errorcode.ErrorCode_Success) {
		event.Level = "error"
		event.Message = "Snapshot commit failed"
	}
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "deadline") {
		event.Message = "Snapshot commit deadline exceeded"
	}
	recordBuildEvent(ctx, event)
	if err != nil {
		telemetry.End(snapshotSpan, err)
		snapshotSpan = nil
		errMsg := fmt.Sprintf("cubelet CommitSandbox transport error: %v", err)
		logger.Errorf("%s", errMsg)
		jobErr = errors.New(errMsg)
		_ = updateTemplateImageJob(ctx, jobID, map[string]any{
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
	telemetry.EndWithCode(snapshotSpan, retCode)
	snapshotSpan = nil
	if commitRsp.GetRet() == nil || retCode != int(errorcode.ErrorCode_Success) {
		errMsg := buildCommitFailureMessage(commitRsp)
		logger.Errorf("cubelet CommitSandbox returned non-success: %s snapshot_path=%q", errMsg, commitRsp.GetSnapshotPath())
		jobErr = errors.New(errMsg)
		_ = updateTemplateImageJob(ctx, jobID, map[string]any{
			"status":        JobStatusFailed,
			"phase":         JobPhaseSnapshotting,
			"progress":      100,
			"error_message": errMsg,
		})
		return
	}

	registerCtx, registerSpan := telemetry.StartIfTraced(ctx, telemetry.SpanTemplateCommitRegister,
		trace.WithAttributes(
			attribute.String(telemetry.AttrJobID, jobID),
			attribute.String(telemetry.AttrTemplateID, templateID),
		))
	snapshotPath := commitRsp.GetSnapshotPath()
	_ = updateTemplateImageJob(registerCtx, jobID, map[string]any{
		"phase":         JobPhaseRegistering,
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
		cleanupCtx, cleanupSpan := telemetry.StartIfTraced(registerCtx, telemetry.SpanTemplateCommitCleanup,
			trace.WithAttributes(
				attribute.String(telemetry.AttrTemplateID, templateID),
				attribute.String(telemetry.AttrNodeIP, nodeIP),
			))
		var spanErr error
		defer func() {
			if r := recover(); r != nil {
				telemetry.End(cleanupSpan, errors.New("cleanup panicked"))
				panic(r)
			}
			telemetry.End(cleanupSpan, spanErr)
		}()
		rpcCtx, rpcCancel := context.WithTimeout(cleanupCtx, cleanupTemplateRPCTimeout)
		cleanupRsp, cleanupErr := cubelet.CleanupTemplate(rpcCtx, cubelet.GetCubeletAddr(nodeIP), &cubeboxv1.CleanupTemplateRequest{
			RequestID:  uuid.NewString(),
			TemplateID: templateID,
			Backend:    pinnedCleanupBackend(commitBackend),
		})
		rpcCancel()
		// A business Ret failure flags the span but is not folded into cause.
		spanErr = cleanupErr
		if spanErr == nil && int(cleanupRsp.GetRet().GetRetCode()) != int(errorcode.ErrorCode_Success) {
			spanErr = fmt.Errorf("cleanup template returned non-success: ret_code=%d", int(cleanupRsp.GetRet().GetRetCode()))
		}
		if cleanupErr != nil {
			cause = errors.Join(cause, cleanupErr)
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

	if constants.IsCubestorBackend(commitBackend) {
		if err := waitForCubestorTemplatePublish(registerCtx, nodeIP, templateID); err != nil {
			cleanupOnFailure(err)
			return
		}
	}

	if err := createDefinition(registerCtx, templateID, storedReq, createReq.InstanceType, constants.GetAppSnapshotVersion(createReq.Annotations)); err != nil {
		cleanupOnFailure(err)
		return
	}
	definitionCreated = true
	if cacheErr := setTemplateRequestCache(templateID, storedReq); cacheErr != nil {
		logger.Warnf("set template request cache fail:%v", cacheErr)
	}

	replica := ReplicaStatus{
		NodeID:       nodeID,
		NodeIP:       nodeIP,
		InstanceType: createReq.InstanceType,
		Spec:         calculateRequestSpec(createReq),
		Status:       ReplicaStatusReady,
	}
	bindGuestVersionToReplica(&replica, commitRsp.GetGuestImageVersion(), commitRsp.GetAgentVersion(), commitRsp.GetKernelVersion(), commitRsp.GetShimVersion())
	if err := UpsertReplica(registerCtx, templateID, createReq.InstanceType, replica); err != nil {
		cleanupOnFailure(err)
		return
	}
	setTemplateLocalityCache(templateID, []ReplicaStatus{replica})

	templateStatus := StatusReady
	expectedNodes := int32(localcache.GetHealthyNodesByInstanceType(-1, createReq.InstanceType).Len())
	if expectedNodes > 1 {
		templateStatus = StatusPartiallyReady
	}
	if err := UpdateDefinitionStatus(registerCtx, templateID, templateStatus, ""); err != nil {
		cleanupOnFailure(err)
		return
	}

	localcache.RegisterTemplateReplica(templateID, nodeID, 1)
	if writeErr := updateTemplateImageJob(registerCtx, jobID, map[string]any{
		"status":              JobStatusReady,
		"phase":               JobPhaseRegistering,
		"progress":            100,
		"expected_node_count": expectedNodes,
		"ready_node_count":    1,
		"failed_node_count":   max(expectedNodes-1, 0),
		"template_status":     templateStatus,
		"error_message":       "",
	}); writeErr != nil {
		jobErr = writeErr
	}
	logger.Infof("template commit job finished successfully")
}

func max(a, b int32) int32 {
	if a > b {
		return a
	}
	return b
}

// waitForCubestorTemplatePublish blocks until the origin node finishes
// publishing a committed cubestor template into the shared tier. Because
// sharedJFSTemplate skips per-node locality checks for cubestor, announcing
// READY before sync completes would allow peers to read an unpublished or
// stale template image.
func waitForCubestorTemplatePublish(ctx context.Context, nodeIP, templateID string) error {
	deadline := time.Now().Add(cubestorCommitPublishTimeout)
	var lastState, lastMsg string
	var lastErr error

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if lastErr != nil {
				return fmt.Errorf("timed out waiting for cubestor template %s publish (last_error=%v)", templateID, lastErr)
			}
			return fmt.Errorf("timed out waiting for cubestor template %s publish (last_state=%q msg=%q)", templateID, lastState, lastMsg)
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
			Backend:     constants.SnapshotBackendCubestor,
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
				return fmt.Errorf("cubestor publish failed for template %s: %s", templateID, lastMsg)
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
