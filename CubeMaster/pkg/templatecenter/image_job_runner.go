// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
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
// The returned error mirrors what was written into the job row; the job status
// is always persisted, so callers may simply log it.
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
	// Keep the zero-distribution path free of definitions. The first
	// successful node registers it; concurrent successes share the result.
	register := sync.OnceValue(func() error {
		registryCtx, endRegistry := telemetry.StageIfTraced(ctx, telemetry.SpanTemplateRegistry,
			telemetry.Str(telemetry.AttrJobID, jobID),
			telemetry.Str(telemetry.AttrTemplateID, req.TemplateID),
		)
		storedReq, registryErr := normalizeStoredTemplateRequest(generatedReq, true)
		if registryErr == nil {
			_, registryErr = ensureTemplateDefinitionWithOptions(registryCtx, req.TemplateID, storedReq, generatedReq.InstanceType, constants.GetAppSnapshotVersion(generatedReq.Annotations), definitionCreateOptions{
				StorageBackend: req.Backend,
			})
		}
		endRegistry(registryErr)
		return registryErr
	})
	jobRecord.ArtifactID = artifact.ArtifactID
	opts := replicaRunOptions{TrackBuild: true, ArtifactID: artifact.ArtifactID, JobID: jobID}
	pipeline := newReplicaPipeline(jobRecord, req, generatedReq, opts, register)
	// Losing the replica lease cancels workers only. Finalization and
	// cleanup still need the parent context and the normal connection pool.
	workers := ctx
	if pipeline != nil && pipeline.target > 0 {
		workers = pipeline.owner.bind(ctx)
		defer func() {
			if releaseErr := pipeline.owner.close(); releaseErr != nil {
				logger.Warnf("release replica lock: %v", releaseErr)
			}
			if pipeline.published != nil && pipeline.ready < pipeline.expected {
				replicaBackfills.enqueue(backfillHint{templateID: req.TemplateID, jobID: jobID})
			}
		}()
	}
	readyTargets, expected, ready, failed, distErr := distributeForBuild(workers, req, generatedReq, artifact, req.TemplateID, jobID, pipeline)

	if pipeline != nil {
		if pipeline.published != nil {
			return pipeline.finishPublished(workers, distErr)
		}
		// Successful downloads are not necessarily schedulable snapshots.
		ready = int32(pipeline.ready)
		failed = expected - ready
	}
	// Logged at Info even on success: before this, the only way to tell a
	// distribution that failed on every node from one that never ran was that
	// template_definitions/replicas stayed empty, which looks identical to the
	// pipeline silently not executing at all.
	logger.Infof("distribute artifact: expected=%d ready=%d failed=%d err=%v",
		expected, ready, failed, distErr)
	// Successful pipelines persist the counts at REGISTERING below.
	// Keep the distribution checkpoint for failures and non-pipelined builds.
	if pipeline == nil || ready == 0 || pipeline.persistErr != nil {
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
	}
	// Zero ready nodes is terminal, whatever the reason.
	if failErr := distributionFailure(expected, int32(len(readyTargets)), distErr); failErr != nil {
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
	if registryErr := register(); registryErr != nil {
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

	var info *TemplateInfo
	var replicas []ReplicaStatus
	var persistErr error
	if pipeline != nil {
		replicas, persistErr = pipeline.finish(ctx)
	} else {
		replicas, persistErr = createTemplateReplicasOnNodes(ctx, req.TemplateID, generatedReq, readyTargets, opts)
	}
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
		if pipeline != nil && ready > 0 {
			_, err = pipeline.publish(finalizeCtx, replicas, int(ready), int(failed), false)
			endFinalize(err)
			return err
		}
		info, claimWarning, err = finalizeTemplateReplicas(finalizeCtx, req.TemplateID, jobID, generatedReq.InstanceType, constants.GetAppSnapshotVersion(generatedReq.Annotations), replicas)
	}
	if err != nil {
		endFinalize(err)
		if builtFreshArtifact {
			if cleanupErr := cleanupFailedRootfsArtifact(ctx, artifact, req.InstanceType, req.TemplateID); cleanupErr != nil {
				logger.Errorf("cleanup fresh rootfs artifact after create template error fail: %v", cleanupErr)
			}
		}
		failure := map[string]any{
			"phase":           JobPhaseCreatingTemplate,
			"progress":        100,
			"template_status": StatusFailed,
			"error_message":   err.Error(),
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
	// finalizeTemplateReplicas returns an error for StatusFailed above.
	jobRecord.ExpectedNodeCount, jobRecord.ReadyNodeCount, jobRecord.FailedNodeCount = expected, ready, failed
	err = recordReadyJob(finalizeCtx, jobRecord, info, claimWarning, replicas)
	endFinalize(err)
	return err
}

// Builds outside the local pipeline retain their existing finalization path.
// Only the winner of the conditional READY write owns the completion event.
func recordReadyJob(ctx context.Context, job *models.TemplateImageJob, info *TemplateInfo, warning string, replicas []ReplicaStatus) error {
	values, err := readyJobValues(job, info, warning, replicas)
	if err != nil {
		return err
	}
	transitioned, err := completeSnapshotJobTransition(ctx, job.JobID, JobStatusReady, replicas, values)
	if err != nil {
		return fmt.Errorf("record template job terminal status: %w", err)
	}
	if !transitioned {
		return fmt.Errorf("template job %s is already terminal", job.JobID)
	}
	publishTemplateBuildCompletionForJob(ctx, job.JobID, job.ArtifactID)
	return nil
}

func readyJobValues(job *models.TemplateImageJob, info *TemplateInfo, warning string, replicas []ReplicaStatus) (map[string]any, error) {
	values, err := replicaCoverage(job, info, replicas, int(job.ReadyNodeCount), int(job.FailedNodeCount))
	if err != nil {
		return nil, err
	}
	message := info.LastError
	if message == "" {
		message = warning
	}
	values["expected_node_count"] = job.ExpectedNodeCount
	values["phase"] = JobPhaseReady
	values["progress"] = 100
	values["template_status"] = info.Status
	values["error_message"] = message
	return values, nil
}

// Only these fields may change after a successful early publication.
func replicaCoverage(job *models.TemplateImageJob, info *TemplateInfo, replicas []ReplicaStatus, ready, failed int) (map[string]any, error) {
	result := *info
	result.Replicas = replicas
	payload, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"result_json":       string(mergeRemoteBuildReport(job.ResultJSON, payload)),
		"ready_node_count":  ready,
		"failed_node_count": failed,
	}, nil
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
