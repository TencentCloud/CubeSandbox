// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// distributionFailure decides whether a distribution outcome is terminal, and
// returns the error to record when it is (nil means "keep going").
//
// Kept as a pure function so the whole outcome matrix is testable without a DB.
//
// There is deliberately NO minimum node count: expected==1 is a perfectly
// valid single-node deployment and 1 ready of 1 expected is success. What
// matters is only whether any node ended up ready.
//
// The two zero-ready cases are distinguished because they need different
// diagnoses, and conflating them is what made this failure mode opaque:
//
//	expected == 0  distribution never reached a node at all — no healthy node
//	               for the instance type, a distribution_scope matching
//	               nothing, or an artifact that failed the readiness guard.
//	               distErr is wrapped with %w so callers can still match it.
//	expected  > 0  every node was tried and every node failed.
//
// The earlier guard read `expected > 0 && ready == 0`, so the expected==0 case
// fell through it: the job still ended FAILED (summarizeStatus of zero replicas
// is FAILED), but only after writing a template_definition for a template that
// cannot have replicas, and finalizeTemplateReplicas then overwrote
// error_message with a generic "failed on all nodes", destroying the only
// explanation of what actually went wrong.
func distributionFailure(expected, ready int32, distErr error) error {
	if ready > 0 {
		return nil
	}
	if expected == 0 {
		// distErr is always set on this path today; keep a usable message if a
		// future caller ever returns zero targets without an error.
		if distErr == nil {
			distErr = ErrNoTemplateNodes
		}
		return fmt.Errorf("artifact distribution did not reach any node: %w", distErr)
	}
	return fmt.Errorf("artifact distribution failed on all %d node(s): %v", expected, distErr)
}

// finishTemplateImageJobAfterArtifact runs every step that follows a ready
// rootfs artifact: distribute to nodes, write template_definitions, create
// replicas, claim the alias, aggregate status and write the job's terminal row.
//
// Extracted from runTemplateImageJob so the remote build path
// (ResumeTemplateImageJobAfterRemoteBuild) executes the exact same logic —
// duplicating it would let local and remote modes drift apart.
//
// builtFreshArtifact tells the failure paths whether this call owns the
// artifact (and may therefore delete it) or merely reused an existing one.
// The returned error may include raw database details. Only log it. On CREATE
// replica persistence failures the stored message is sanitized (see §3.2a).
func finishTemplateImageJobAfterArtifact(
	ctx context.Context,
	jobID string,
	req *types.CreateTemplateFromImageReq,
	artifact *models.RootfsArtifact,
	generatedReq *types.CreateCubeSandboxReq,
	builtFreshArtifact bool,
) (err error) {
	logger := log.G(ctx).WithFields(map[string]any{
		"job_id":      jobID,
		"template_id": req.TemplateID,
		"artifact_id": artifact.ArtifactID,
	})
	ctx, endComplete := telemetry.StageIfTraced(ctx, telemetry.SpanTemplateImageComplete,
		telemetry.Str(telemetry.AttrJobID, jobID),
		telemetry.Str(telemetry.AttrTemplateID, req.TemplateID),
		telemetry.Str(telemetry.AttrArtifactID, artifact.ArtifactID),
	)
	defer func() { endComplete(err) }()

	readyTargets, expected, ready, failed, distErr := distributeRootfsArtifact(ctx, req, generatedReq, artifact, req.TemplateID, jobID)
	// Logged at Info even on success: before this, the only way to tell a
	// distribution that failed on every node from one that never ran was that
	// template_definitions/replicas stayed empty, which looks identical to the
	// pipeline silently not executing at all.
	logger.Infof("distribute artifact: expected=%d ready=%d failed=%d err=%v",
		expected, ready, failed, distErr)
	if updated, err := transitionTemplateImageJob(ctx, jobID, JobStatusRunning, map[string]any{
		"phase":               JobPhaseCreatingTemplate,
		"progress":            85,
		"expected_node_count": expected,
		"ready_node_count":    ready,
		"failed_node_count":   failed,
		"error_message":       errorString(distErr),
	}); err != nil {
		logger.Errorf("update distribution status fail: %v", err)
	} else if !updated {
		logger.Warnf("template job is already terminal, distribution status update skipped: job_id=%s", jobID)
	}
	// Zero ready nodes is terminal, whatever the reason.
	if failErr := distributionFailure(expected, ready, distErr); failErr != nil {
		logger.Errorf("%v; template_definitions/replicas are intentionally NOT written for this job", failErr)
		// Persist the diagnosis BEFORE cleaning up. Cleanup deletes this
		// template's per-node replica rows along with the artifact, so the
		// per-node error messages recorded during distribution do not survive
		// it; the job row is the only place the reason can still be read
		// afterwards, and it must be written even if cleanup then fails.
		// The write is conditional and publishes build.failed when it lands.
		if _, err := failTemplateImageJob(ctx, jobID, map[string]any{
			"phase":         JobPhaseDistributing,
			"progress":      100,
			"error_message": failErr.Error(),
		}); err != nil {
			logger.Errorf("record distribution failure on job fail: %v", err)
		}
		if builtFreshArtifact {
			if cleanupErr := cleanupFailedRootfsArtifact(ctx, artifact, req.InstanceType, req.TemplateID); cleanupErr != nil {
				logger.Errorf("cleanup fresh rootfs artifact after distribution failure fail: %v", cleanupErr)
			}
		}
		return failErr
	}
	jobRecord, err := getTemplateImageJobRecordByID(ctx, jobID)
	if err != nil {
		if _, writeErr := failTemplateImageJob(ctx, jobID, map[string]any{
			"phase":         JobPhaseCreatingTemplate,
			"progress":      100,
			"error_message": fmt.Sprintf("load template image job before replica creation: %v", err),
		}); writeErr != nil {
			logger.Errorf("record job failure on job fail: %v", writeErr)
		}
		return err
	}
	if jobRecord.Operation == JobOperationRedo {
		existingReplicas, listErr := ListReplicas(ctx, req.TemplateID)
		if listErr == nil {
			listErr = prepareRedoTemplateReplicas(ctx, req.TemplateID, generatedReq.InstanceType, existingReplicas, readyTargets, storageBackendFromCreate(generatedReq))
		}
		if listErr != nil {
			if _, writeErr := failTemplateImageJob(ctx, jobID, map[string]any{
				"phase":           JobPhaseCreatingTemplate,
				"progress":        100,
				"template_status": StatusFailed,
				"error_message":   listErr.Error(),
			}); writeErr != nil {
				logger.Errorf("record job failure on job fail: %v", writeErr)
			}
			return listErr
		}
	}
	registryCtx, endRegistry := telemetry.StageIfTraced(ctx, telemetry.SpanTemplateRegistry,
		telemetry.Str(telemetry.AttrJobID, jobID),
		telemetry.Str(telemetry.AttrTemplateID, req.TemplateID),
	)
	var info *TemplateInfo
	storedReq, registryErr := normalizeStoredTemplateRequest(generatedReq, true)
	if registryErr == nil {
		_, registryErr = ensureTemplateDefinitionWithOptions(registryCtx, req.TemplateID, storedReq, generatedReq.InstanceType, constants.GetAppSnapshotVersion(generatedReq.Annotations), definitionCreateOptions{
			StorageBackend: req.Backend,
		})
	}
	endRegistry(registryErr)
	if registryErr != nil {
		err = registryErr
		if _, writeErr := failTemplateImageJob(ctx, jobID, map[string]any{
			"phase":           JobPhaseCreatingTemplate,
			"progress":        100,
			"template_status": StatusFailed,
			"error_message":   registryErr.Error(),
		}); writeErr != nil {
			logger.Errorf("record job failure on job fail: %v", writeErr)
		}
		return err
	}

	logger.Infof("template definition written; creating replicas on %d node(s)", len(readyTargets))
	replicas, persistErr := createTemplateReplicasOnNodes(ctx, req.TemplateID, generatedReq, readyTargets, replicaRunOptions{
		TrackBuild: true,
		ArtifactID: artifact.ArtifactID,
		JobID:      jobID,
	})
	claimWarning := ""
	endFinalize := func(error) {}
	finalizeCtx := ctx
	if persistErr != nil {
		err = persistErr
	} else {
		finalizeCtx, endFinalize = telemetry.StageIfTraced(ctx, telemetry.SpanTemplateFinalize,
			telemetry.Str(telemetry.AttrJobID, jobID),
			telemetry.Str(telemetry.AttrTemplateID, req.TemplateID),
		)
		info, claimWarning, err = finalizeTemplateReplicas(finalizeCtx, req.TemplateID, jobID, generatedReq.InstanceType, constants.GetAppSnapshotVersion(generatedReq.Annotations), replicas)
	}
	if err != nil {
		endFinalize(err)
		var jobErrMsg string
		if persistErr != nil && jobRecord.Operation == JobOperationCreate {
			// In-memory READY replicas may not have been persisted. Finalizing
			// them would publish a usable template and could claim its alias.
			jobErrMsg, err = markDefinitionFailedOnPersistErr(ctx, req.TemplateID, jobID, len(readyTargets), persistErr)
		} else {
			jobErrMsg = err.Error()
		}
		if builtFreshArtifact {
			if cleanupErr := cleanupFailedRootfsArtifact(ctx, artifact, req.InstanceType, req.TemplateID); cleanupErr != nil {
				logger.Errorf("cleanup fresh rootfs artifact after create template error fail: %v", cleanupErr)
			}
		}
		failure := map[string]any{
			"phase":           JobPhaseCreatingTemplate,
			"progress":        100,
			"template_status": StatusFailed,
			"error_message":   jobErrMsg,
		}
		var step string
		switch {
		case persistErr != nil:
			step = "PersistReplica"
		case info == nil:
			step = "FinalizeTemplate"
		default:
			// A non-nil result with an error means all replicas failed.
			step = "AppSnapshot"
		}
		failed, writeErr := completeReplicaJobTransition(ctx, jobID, replicas, step, JobStatusFailed, failure)
		if writeErr != nil {
			logger.Errorf("record template failure on job fail: %v", writeErr)
		} else if failed {
			PublishTemplateBuildFailedForJob(ctx, jobID)
		}
		return err
	}
	resultPayload, _ := json.Marshal(info)
	resultPayload = preserveRemoteBuildReport(ctx, jobID, resultPayload)
	jobStatus := JobStatusReady
	jobPhase := JobPhaseReady
	if info.Status == StatusFailed {
		if builtFreshArtifact {
			if cleanupErr := cleanupFailedRootfsArtifact(ctx, artifact, req.InstanceType, req.TemplateID); cleanupErr != nil {
				logger.Errorf("cleanup fresh rootfs artifact after failed template status fail: %v", cleanupErr)
			}
		}
		jobStatus = JobStatusFailed
		jobPhase = JobPhaseCreatingTemplate
	}
	errorMessage := info.LastError
	if errorMessage == "" && claimWarning != "" {
		errorMessage = claimWarning
	}
	transitioned, writeErr := completeSnapshotJobTransition(finalizeCtx, jobID, jobStatus, replicas, map[string]any{
		"phase":           jobPhase,
		"progress":        100,
		"template_status": info.Status,
		"result_json":     string(resultPayload),
		"error_message":   errorMessage,
	})
	spanErr := writeErr
	if spanErr == nil && info.Status == StatusFailed {
		spanErr = errors.New("template status failed")
	}
	endFinalize(spanErr)
	if writeErr != nil {
		// The terminal write did not land: the row is still active and the
		// caller must not announce a state it never persisted.
		return fmt.Errorf("record template job terminal status: %w", writeErr)
	}
	if !transitioned {
		// A concurrent terminal writer (force delete) already ended this job;
		// its outcome, not this one, is what the row and subscribers see.
		return fmt.Errorf("template job %s is already terminal", jobID)
	}
	if jobStatus == JobStatusFailed {
		PublishTemplateBuildFailedForJob(ctx, jobID)
		return fmt.Errorf("template creation failed: %s", errorMessage)
	}
	return nil
}

// markDefinitionFailedOnPersistErr returns a public message for the job row
// and preserves the underlying errors for the caller's logs.
func markDefinitionFailedOnPersistErr(ctx context.Context, templateID, jobID string, targetCount int, persistErr error) (string, error) {
	logger := log.G(ctx)
	logger.Errorf("replica persist error, template=%s job=%s err=%v", templateID, jobID, persistErr)
	msg := fmt.Sprintf("failed to persist replica records on up to %d target node(s); see CubeMaster logs for job %s", targetCount, jobID)

	// As in completeReplicaJobTransition, cancellation may be the reason the
	// replica write failed. Give the failure record its own bounded attempt.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	published, err := publishCreateFailedIfLatestJob(writeCtx, templateID, jobID, msg)
	if errors.Is(err, ErrTemplateNotFound) {
		// A concurrent force delete already removed the definition.
		return msg, persistErr
	}
	if err != nil {
		logger.Errorf("mark template definition FAILED, template=%s job=%s err=%v", templateID, jobID, err)
		return msg + "; template status could not be updated", errors.Join(persistErr, fmt.Errorf("mark template definition failed: %w", err))
	}
	if !published {
		logger.Warnf("skipped stale or inapplicable CREATE failure, template=%s job=%s", templateID, jobID)
	}
	return msg, persistErr
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func detachTemplateImageJobContext(ctx context.Context, name string, fields map[string]any) context.Context {
	detached := context.Background()
	rt := CubeLog.GetTraceInfo(ctx)
	if rt == nil {
		// Background workers (e.g. the snapshot reconciler) run without an
		// incoming request and therefore carry no trace. Synthesize one so the
		// detached context always has a usable trace and emits meaningful
		// metric labels. The caller names the operation explicitly so each
		// distinct job type gets its own trace label instead of sharing a
		// generic fallback.
		if strings.TrimSpace(name) == "" {
			name = "template_job"
		}
		rt = &CubeLog.RequestTrace{
			Action:         name,
			Caller:         name,
			Callee:         constants.CubeMasterServiceID,
			CalleeEndpoint: "localhost",
			Timestamp:      time.Now(),
		}
	} else {
		// Copy the inherited trace so mutations on the detached context do not
		// leak back into the originating request's trace.
		rt = rt.DeepCopy()
	}
	detached = CubeLog.WithRequestTrace(detached, rt)
	return log.WithLogger(detached, log.G(ctx).WithFields(fields))
}
