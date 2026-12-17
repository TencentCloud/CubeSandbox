// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package templatecenter

import (
	"context"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
)

var lifecyclePublisher webhook.PublisherHolder

func SetWebhookPublisher(p webhook.Publisher) { lifecyclePublisher.Set(p) }

type checkpointNotificationKey struct{}

type checkpointNotification struct {
	sandboxID, templateID string
	fields                webhook.LifecycleFields
}

// withCheckpointNotification snapshots the sandbox identity before the create
// request is cleaned up, so the checkpoint taken during create can publish
// sandbox.lifecycle.checkpointed and the companion snapshot event without the
// request. Delivery disabled means no preparation at all: the fields would be
// computed and dropped.
func withCheckpointNotification(ctx context.Context, req *sandboxtypes.CreateCubeSandboxReq, sandboxID string) context.Context {
	if !lifecyclePublisher.Enabled() {
		return ctx
	}
	template, fields := webhook.PrepareLifecycle(req)
	return context.WithValue(ctx, checkpointNotificationKey{}, checkpointNotification{sandboxID, template, fields})
}

// checkpointNotificationFrom returns the identity captured by
// withCheckpointNotification. The snapshot event republishes the same template
// the checkpoint carries, so both events describe one fork.
func checkpointNotificationFrom(ctx context.Context) (checkpointNotification, bool) {
	notification, ok := ctx.Value(checkpointNotificationKey{}).(checkpointNotification)
	return notification, ok
}

func publishCheckpoint(ctx context.Context) {
	if !lifecyclePublisher.Enabled() {
		return
	}
	if notification, ok := checkpointNotificationFrom(ctx); ok {
		lifecyclePublisher.Publish(webhook.TypeCheckpointed, notification.sandboxID, notification.templateID, notification.fields)
	}
}

// PublishTemplateBuildStarted publishes the template.lifecycle.build.started event.
func PublishTemplateBuildStarted(ctx context.Context, templateID, buildID, sourceImageRef, instanceType, buildMode string) {
	if !lifecyclePublisher.Enabled() {
		return
	}
	fields := webhook.PrepareTemplateLifecycle(webhook.TemplateLifecycleOpts{
		SourceImageRef: sourceImageRef,
		InstanceType:   instanceType,
		BuildMode:      buildMode,
	})
	lifecyclePublisher.PublishContext(webhook.WithBuildID(ctx, buildID), webhook.TypeTemplateBuildStarted, "", templateID, fields)
}

// PublishTemplateBuildCompleted publishes the template.lifecycle.build.completed event.
func PublishTemplateBuildCompleted(ctx context.Context, templateID, buildID, sourceImageRef, instanceType, buildMode, artifactID string, readyNodeCount int32) {
	if !lifecyclePublisher.Enabled() {
		return
	}
	fields := webhook.PrepareTemplateLifecycle(webhook.TemplateLifecycleOpts{
		SourceImageRef: sourceImageRef,
		InstanceType:   instanceType,
		BuildMode:      buildMode,
		ArtifactID:     artifactID,
		ReadyNodeCount: readyNodeCount,
	})
	lifecyclePublisher.PublishContext(webhook.WithBuildID(ctx, buildID), webhook.TypeTemplateBuildCompleted, "", templateID, fields)
}

// PublishTemplateBuildFailed publishes the template.lifecycle.build.failed event.
func PublishTemplateBuildFailed(ctx context.Context, templateID, buildID, sourceImageRef, instanceType, buildMode, errorMsg string) {
	if !lifecyclePublisher.Enabled() {
		return
	}
	fields := webhook.PrepareTemplateLifecycle(webhook.TemplateLifecycleOpts{
		SourceImageRef: sourceImageRef,
		InstanceType:   instanceType,
		BuildMode:      buildMode,
		ErrorMsg:       errorMsg,
	})
	lifecyclePublisher.PublishContext(webhook.WithBuildID(ctx, buildID), webhook.TypeTemplateBuildFailed, "", templateID, fields)
}

// PublishTemplateBuildFailedForJob publishes template.lifecycle.build.failed for
// a job that has just been persisted as FAILED, rebuilding the build metadata
// from the job row. Failure paths do not all carry the original request (the
// builder callback only knows the job id, and the resume/reconcile paths keep
// the request in different shapes), so the row is the one place the source
// image, instance type and error message are always available.
func PublishTemplateBuildFailedForJob(ctx context.Context, jobID string) {
	if !lifecyclePublisher.Enabled() {
		return
	}
	job, err := getTemplateImageJobRecordByID(ctx, jobID)
	if err != nil {
		log.G(ctx).Warnf("publish template build failed: load job fail: job_id=%s err=%v", jobID, err)
		return
	}
	// Same rule as the completion helper, in the other direction: the failure
	// producers write the terminal row best-effort and drop the write error, so
	// "the caller saw an error" does not prove the row reached FAILED.
	if !strings.EqualFold(job.Status, JobStatusFailed) {
		log.G(ctx).Warnf("publish template build failed skipped: job is %s, not %s: job_id=%s",
			job.Status, JobStatusFailed, jobID)
		return
	}
	PublishTemplateBuildFailed(ctx, job.TemplateID, jobID, job.SourceImageRef, job.InstanceType,
		templateBuildMode(job), job.ErrorMessage)
}

// PublishTemplateBuildStartedForJob publishes template.lifecycle.build.started
// for a job that has been accepted for a build, and records that the event
// exists. The build identity is rebuilt from the job row so started, completed
// and failed describe the same build (same build_mode) without every caller
// having to reconstruct the request.
//
// The record comes first and the event second, so no failure can be published
// for a job whose start was never announced: a subscriber that sees
// build.failed always had the chance to see its build.started. Announcing is
// single-shot — a resumed or replayed build returns here without a second event.
func PublishTemplateBuildStartedForJob(ctx context.Context, jobID string) {
	if !lifecyclePublisher.Enabled() {
		return
	}
	job, err := getTemplateImageJobRecordByID(ctx, jobID)
	if err != nil {
		log.G(ctx).Warnf("publish template build started: load job fail: job_id=%s err=%v", jobID, err)
		return
	}
	claimed, err := claimBuildStartedAnnouncement(ctx, jobID)
	if err != nil {
		log.G(ctx).Warnf("publish template build started: claim announcement fail: job_id=%s err=%v", jobID, err)
		return
	}
	if !claimed {
		return
	}
	PublishTemplateBuildStarted(ctx, job.TemplateID, jobID, job.SourceImageRef, job.InstanceType, templateBuildMode(job))
}

// publishTemplateBuildCompletionForJob publishes the terminal success events of
// a build once its job row is READY. build_mode and ready_node_count come from
// the row: the completion call site only knows the artifact, and hard-coding
// them made every successful build report build_mode=remote and 0 ready nodes,
// which also made completed uncorrelatable with the started/failed pair.
//
// A redo also publishes template.lifecycle.migrated: the same terminal boundary
// that finishes its build has redistributed the template onto its new node set,
// which is exactly what the redistribution-only redo path reports.
func publishTemplateBuildCompletionForJob(ctx context.Context, jobID, artifactID string) {
	if !lifecyclePublisher.Enabled() {
		return
	}
	job, err := getTemplateImageJobRecordByID(ctx, jobID)
	if err != nil {
		log.G(ctx).Warnf("publish template build completed: load job fail: job_id=%s err=%v", jobID, err)
		return
	}
	// finishTemplateImageJobAfterArtifact records a failed terminal write on its
	// span instead of returning it, so "no error" does not prove the row reached
	// READY. Announcing completed from a row that is still RUNNING would
	// contradict the after-the-write rule build.failed follows.
	if job.Status != JobStatusReady {
		log.G(ctx).Warnf("publish template build completed skipped: job is %s, not %s: job_id=%s",
			job.Status, JobStatusReady, jobID)
		return
	}
	PublishTemplateBuildCompleted(ctx, job.TemplateID, jobID, job.SourceImageRef, job.InstanceType,
		templateBuildMode(job), artifactID, job.ReadyNodeCount)
	if job.Operation == JobOperationRedo {
		PublishTemplateMigrated(ctx, job.TemplateID, jobID, job.InstanceType, job.ReadyNodeCount)
	}
}

// publishTemplateMigratedForJob announces template.lifecycle.migrated for a redo
// whose terminal row is READY, taking instance_type and ready_node_count from
// the row so the event describes the state that was actually persisted: the
// producer's in-memory status is not evidence the write landed.
func publishTemplateMigratedForJob(ctx context.Context, jobID string) {
	if !lifecyclePublisher.Enabled() {
		return
	}
	job, err := getTemplateImageJobRecordByID(ctx, jobID)
	if err != nil {
		log.G(ctx).Warnf("publish template migrated: load job fail: job_id=%s err=%v", jobID, err)
		return
	}
	if job.Status != JobStatusReady {
		log.G(ctx).Warnf("publish template migrated skipped: job is %s, not %s: job_id=%s",
			job.Status, JobStatusReady, jobID)
		return
	}
	PublishTemplateMigrated(ctx, job.TemplateID, jobID, job.InstanceType, job.ReadyNodeCount)
}

// templateBuildMode rebuilds the build mode carried by build.started so a
// failure event describes the same build as its start event.
func templateBuildMode(job *models.TemplateImageJob) string {
	mode := "remote"
	if job.Operation == JobOperationRedo {
		mode = "redo"
	}
	if job.InstanceType != "" {
		mode += ":" + job.InstanceType
	}
	return mode
}

// failTemplateImageJob persists the terminal FAILED state of a build job and
// publishes template.lifecycle.build.failed once the write lands, so a write
// that failed cannot announce a state that was never persisted.
//
// The write is conditional on the job not having ended yet. Every remote build
// failure and now every redo failure routes through here, so the window in which
// a job could reach READY between the decision to fail it and the write is wide
// enough to matter: a forced FAILED would rewrite the success that won and then
// announce a failure for a build subscribers saw complete.
func failTemplateImageJob(ctx context.Context, jobID string, values map[string]any) error {
	failed, err := failTemplateImageJobUnlessTerminal(ctx, jobID, values)
	if err != nil {
		return err
	}
	if !failed {
		// A missing row is not a lost race and stays an error; an already
		// terminal one is the race resolving in the other direction, and
		// there is nothing left to fail or announce.
		if _, loadErr := getTemplateImageJobRecordByID(ctx, jobID); loadErr != nil {
			return loadErr
		}
		log.G(ctx).Warnf("template job is no longer active, FAILED write skipped: job_id=%s", jobID)
		return nil
	}
	PublishTemplateBuildFailedForJob(ctx, jobID)
	return nil
}

// PublishTemplateDeleted publishes the template.lifecycle.deleted event.
func PublishTemplateDeleted(ctx context.Context, templateID, instanceType string) {
	if !lifecyclePublisher.Enabled() {
		return
	}
	fields := webhook.PrepareTemplateLifecycle(webhook.TemplateLifecycleOpts{
		InstanceType: instanceType,
	})
	lifecyclePublisher.PublishContext(ctx, webhook.TypeTemplateDeleted, "", templateID, fields)
}

// PublishTemplateMigrated publishes the template.lifecycle.migrated event once a
// redo has redistributed a template to its new node set and the job reached a
// terminal READY status.
func PublishTemplateMigrated(ctx context.Context, templateID, buildID, instanceType string, readyNodeCount int32) {
	if !lifecyclePublisher.Enabled() {
		return
	}
	fields := webhook.PrepareTemplateLifecycle(webhook.TemplateLifecycleOpts{
		InstanceType:   instanceType,
		ReadyNodeCount: readyNodeCount,
	})
	lifecyclePublisher.PublishContext(webhook.WithBuildID(ctx, buildID), webhook.TypeTemplateMigrated, "", templateID, fields)
}

// PublishSnapshotCreated publishes the template.lifecycle.snapshot.created event.
// It fires at the same boundary as sandbox.lifecycle.checkpointed: the snapshot
// exists and the template row is READY.
func PublishSnapshotCreated(ctx context.Context, snapshotID, sandboxID, templateID, backend string) {
	if !lifecyclePublisher.Enabled() {
		return
	}
	fields := webhook.PrepareTemplateLifecycle(webhook.TemplateLifecycleOpts{
		InstanceType: backend,
	})
	lifecyclePublisher.PublishSnapshotContext(ctx, webhook.TypeSnapshotCreated, sandboxID, templateID, snapshotID, fields)
}

// PublishSnapshotDeleted publishes the template.lifecycle.snapshot.deleted event.
//
// It fires only on the committed boundary — the snapshot files and the record
// are gone — and a delete that fails leaves the snapshot in place and publishes
// nothing. There is therefore no error to carry, and the signature says so: the
// previous instance_type/error_message parameters were only ever called with
// empty strings, so the payload table promised a field that could never exist.
func PublishSnapshotDeleted(ctx context.Context, snapshotID string) {
	if !lifecyclePublisher.Enabled() {
		return
	}
	lifecyclePublisher.PublishSnapshotContext(ctx, webhook.TypeSnapshotDeleted, "", "", snapshotID, webhook.LifecycleFields{})
}

// PublishSnapshotRollback publishes the template.lifecycle.snapshot.rollback.completed event.
func PublishSnapshotRollback(ctx context.Context, snapshotID, sandboxID string, newGen uint32) {
	if !lifecyclePublisher.Enabled() {
		return
	}
	fields := webhook.PrepareTemplateLifecycle(webhook.TemplateLifecycleOpts{
		NewGen: newGen,
	})
	lifecyclePublisher.PublishSnapshotContext(ctx, webhook.TypeSnapshotRollback, sandboxID, "", snapshotID, fields)
}
