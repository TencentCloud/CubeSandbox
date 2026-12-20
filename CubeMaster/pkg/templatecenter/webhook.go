// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package templatecenter

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
)

const maxWebhookErrorMessageBytes = 4096

// truncateWebhookErrorMessage caps errorMsg within maxBytes at a valid UTF-8
// rune boundary so an oversized diagnostic string never causes Capture to
// drop the entire template.lifecycle.build.failed event.
func truncateWebhookErrorMessage(msg string, maxBytes int) string {
	if len(msg) <= maxBytes && utf8.ValidString(msg) {
		return msg
	}
	if !utf8.ValidString(msg) {
		msg = strings.ToValidUTF8(msg, "\ufffd")
	}
	if len(msg) <= maxBytes {
		return msg
	}
	const suffix = "...(truncated)"
	if maxBytes <= len(suffix) {
		return suffix[:maxBytes]
	}
	budget := maxBytes - len(suffix)
	cut := 0
	for cut < budget && cut < len(msg) {
		_, size := utf8.DecodeRuneInString(msg[cut:])
		if cut+size > budget {
			break
		}
		cut += size
	}
	return msg[:cut] + suffix
}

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
	if !lifecyclePublisher.EnabledFor(webhook.TypeCheckpointed) && !lifecyclePublisher.EnabledFor(webhook.TypeSnapshotCreated) {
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
	if !lifecyclePublisher.EnabledFor(webhook.TypeCheckpointed) {
		return
	}
	if notification, ok := checkpointNotificationFrom(ctx); ok {
		lifecyclePublisher.Publish(webhook.TypeCheckpointed, notification.sandboxID, notification.templateID, notification.fields)
	}
}

// PublishTemplateBuildStarted publishes the template.lifecycle.build.started event.
func PublishTemplateBuildStarted(ctx context.Context, templateID, buildID, sourceImageRef, instanceType, buildMode string) {
	if !lifecyclePublisher.EnabledFor(webhook.TypeTemplateBuildStarted) {
		return
	}
	fields := webhook.PrepareLifecycleFields(webhook.LifecycleFields{
		SourceImageRef: sourceImageRef,
		InstanceType:   instanceType,
		BuildMode:      buildMode,
	})
	lifecyclePublisher.PublishContext(webhook.WithBuildID(ctx, buildID), webhook.TypeTemplateBuildStarted, "", templateID, fields)
}

// PublishTemplateBuildCompleted publishes the template.lifecycle.build.completed event.
func PublishTemplateBuildCompleted(ctx context.Context, templateID, buildID, sourceImageRef, instanceType, buildMode, artifactID string, readyNodeCount int32) {
	if !lifecyclePublisher.EnabledFor(webhook.TypeTemplateBuildCompleted) {
		return
	}
	fields := webhook.PrepareLifecycleFields(webhook.LifecycleFields{
		SourceImageRef:    sourceImageRef,
		InstanceType:      instanceType,
		BuildMode:         buildMode,
		ArtifactID:        artifactID,
		ReadyNodeCount:    readyNodeCount,
		HasReadyNodeCount: readyNodeCount >= 0,
	})
	lifecyclePublisher.PublishContext(webhook.WithBuildID(ctx, buildID), webhook.TypeTemplateBuildCompleted, "", templateID, fields)
}

// PublishTemplateBuildFailed publishes the template.lifecycle.build.failed event.
func PublishTemplateBuildFailed(ctx context.Context, templateID, buildID, sourceImageRef, instanceType, buildMode, errorMsg string) {
	if !lifecyclePublisher.EnabledFor(webhook.TypeTemplateBuildFailed) {
		return
	}
	fields := webhook.PrepareLifecycleFields(webhook.LifecycleFields{
		SourceImageRef: sourceImageRef,
		InstanceType:   instanceType,
		BuildMode:      buildMode,
		ErrorMsg:       truncateWebhookErrorMessage(errorMsg, maxWebhookErrorMessageBytes),
	})
	lifecyclePublisher.PublishContext(webhook.WithBuildID(ctx, buildID), webhook.TypeTemplateBuildFailed, "", templateID, fields)
}

// PublishTemplateBuildFailedForJob publishes template.lifecycle.build.failed for
// a job that has just been persisted as FAILED, rebuilding the build metadata
// from the job row. It is the single publish exit for every failure path, and
// it re-reads the row so it decides on the state that actually landed: the
// event is emitted only when the row is FAILED.
//
// A persisted FAILED is a fact subscribers need regardless of pairing: a job
// created before announced_started existed, or a failure before the start
// boundary (e.g. the forward itself could not be delivered), has no start
// event to close and still announces its failure. The announcement to avoid
// is a late or duplicate build.started, which the claim's terminal guard and
// single-shot write prevent.
func PublishTemplateBuildFailedForJob(ctx context.Context, jobID string) {
	if !lifecyclePublisher.EnabledFor(webhook.TypeTemplateBuildFailed) {
		return
	}
	job, err := getTemplateImageJobWebhookRecordByID(ctx, jobID)
	if err != nil {
		log.G(ctx).Warnf("publish template build failed: load job fail: job_id=%s err=%v", jobID, err)
		return
	}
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
// The claim is a conditional UPDATE that is single-shot and refuses a
// terminal row: a resumed, replayed or already-ended build returns here without
// a second or orphaned start. It is persisted before the event is published, so
// a crash in between records a start the subscriber never received.
func PublishTemplateBuildStartedForJob(ctx context.Context, jobID string) {
	if !lifecyclePublisher.EnabledFor(webhook.TypeTemplateBuildStarted) {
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
	job, err := getTemplateImageJobWebhookRecordByID(ctx, jobID)
	if err != nil {
		log.G(ctx).Warnf("publish template build started: load job fail: job_id=%s err=%v", jobID, err)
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
	if !lifecyclePublisher.EnabledFor(webhook.TypeTemplateBuildCompleted) &&
		!lifecyclePublisher.EnabledFor(webhook.TypeTemplateMigrated) {
		return
	}
	job, err := getTemplateImageJobWebhookRecordByID(ctx, jobID)
	if err != nil {
		log.G(ctx).Warnf("publish template build completed: load job fail: job_id=%s err=%v", jobID, err)
		return
	}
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

// failTemplateImageJob is the single "conditionally mark FAILED + publish if
// transitioned" entry point for a build job. The conditional write
// (transitionTemplateImageJob) only touches a non-terminal row, so a job that
// already reached READY (or was failed by a concurrent writer) is left alone
// and nothing is announced; build.failed is published only when this call was
// the one that moved the row to FAILED.
//
// A missing row still returns the load error: a bad job id is not a lost race.
func failTemplateImageJob(ctx context.Context, jobID string, values map[string]any) (bool, error) {
	failed, err := transitionTemplateImageJob(ctx, jobID, JobStatusFailed, values)
	if err != nil {
		return false, err
	}
	if !failed {
		if _, loadErr := getTemplateImageJobWebhookRecordByID(ctx, jobID); loadErr != nil {
			return false, loadErr
		}
		log.G(ctx).Warnf("template job is no longer active, FAILED write skipped: job_id=%s", jobID)
		return false, nil
	}
	PublishTemplateBuildFailedForJob(ctx, jobID)
	return true, nil
}

// FailTemplateImageJob is the exported form used by callers outside this
// package (the builder callback and the forward-to-TC path) that share the
// same conditional FAILED write + build.failed publish contract as local
// build paths. It reports whether this call transitioned the row to FAILED.
func FailTemplateImageJob(ctx context.Context, jobID string, values map[string]any) (bool, error) {
	return failTemplateImageJob(ctx, jobID, values)
}

// PublishTemplateDeleted publishes the template.lifecycle.deleted event.
func PublishTemplateDeleted(ctx context.Context, templateID, instanceType string) {
	if !lifecyclePublisher.EnabledFor(webhook.TypeTemplateDeleted) {
		return
	}
	fields := webhook.PrepareLifecycleFields(webhook.LifecycleFields{
		InstanceType: instanceType,
	})
	lifecyclePublisher.PublishContext(ctx, webhook.TypeTemplateDeleted, "", templateID, fields)
}

// PublishTemplateMigrated publishes the template.lifecycle.migrated event once a
// redo has redistributed a template to its new node set and the job reached a
// terminal READY status.
func PublishTemplateMigrated(ctx context.Context, templateID, buildID, instanceType string, readyNodeCount int32) {
	if !lifecyclePublisher.EnabledFor(webhook.TypeTemplateMigrated) {
		return
	}
	fields := webhook.PrepareLifecycleFields(webhook.LifecycleFields{
		InstanceType:      instanceType,
		ReadyNodeCount:    readyNodeCount,
		HasReadyNodeCount: readyNodeCount >= 0,
	})
	lifecyclePublisher.PublishContext(webhook.WithBuildID(ctx, buildID), webhook.TypeTemplateMigrated, "", templateID, fields)
}

// PublishSnapshotCreated publishes the template.lifecycle.snapshot.created event.
// It fires at the same boundary as sandbox.lifecycle.checkpointed: the snapshot
// exists and the template row is READY.
func PublishSnapshotCreated(ctx context.Context, snapshotID, sandboxID, templateID, backend string) {
	if !lifecyclePublisher.EnabledFor(webhook.TypeSnapshotCreated) {
		return
	}
	fields := webhook.PrepareLifecycleFields(webhook.LifecycleFields{
		SnapshotBackend: backend,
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
	if !lifecyclePublisher.EnabledFor(webhook.TypeSnapshotDeleted) {
		return
	}
	lifecyclePublisher.PublishSnapshotContext(ctx, webhook.TypeSnapshotDeleted, "", "", snapshotID, webhook.LifecycleFields{})
}

// PublishSnapshotRollback publishes the template.lifecycle.snapshot.rollback.completed event.
func PublishSnapshotRollback(ctx context.Context, snapshotID, sandboxID string, newGen uint32) {
	if !lifecyclePublisher.EnabledFor(webhook.TypeSnapshotRollback) {
		return
	}
	fields := webhook.PrepareLifecycleFields(webhook.LifecycleFields{
		NewGen: newGen,
	})
	lifecyclePublisher.PublishSnapshotContext(ctx, webhook.TypeSnapshotRollback, sandboxID, "", snapshotID, fields)
}
