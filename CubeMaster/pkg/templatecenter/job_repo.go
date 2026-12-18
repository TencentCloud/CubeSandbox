// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func getTemplateImageJobRecordByID(ctx context.Context, jobID string) (*models.TemplateImageJob, error) {
	record := &models.TemplateImageJob{}
	if err := store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).
		Where("job_id = ?", jobID).First(record).Error; err != nil {
		return nil, err
	}
	return record, nil
}

// getTemplateImageJobWebhookRecordByID loads only the columns needed to
// reconstruct webhook build events, skipping large JSON columns such as
// request_json, result_json, and redo_scope_json.
func getTemplateImageJobWebhookRecordByID(ctx context.Context, jobID string) (*models.TemplateImageJob, error) {
	record := &models.TemplateImageJob{}
	if err := store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).
		Select("job_id, template_id, source_image_ref, instance_type, operation, status, ready_node_count, error_message").
		Where("job_id = ?", jobID).First(record).Error; err != nil {
		return nil, err
	}
	return record, nil
}

// GetTemplateImageJobRecordByID exports getTemplateImageJobRecordByID for the
// HTTP handler layer, which needs the persisted request_json to forward redo
// jobs to CubeTemplateCenter.
func GetTemplateImageJobRecordByID(ctx context.Context, jobID string) (*models.TemplateImageJob, error) {
	return getTemplateImageJobRecordByID(ctx, jobID)
}

func getCreateRedoImageJobByIDTx(tx *gorm.DB, templateID, jobID string) (*models.TemplateImageJob, error) {
	record := &models.TemplateImageJob{}
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Table(constants.TemplateImageJobTableName).
		Where("template_id = ? AND job_id = ? AND operation IN ?", templateID, jobID, createRedoJobOperations).
		First(record).Error
	if err != nil {
		return nil, err
	}
	return record, nil
}

// ErrTerminalJobStatusFlip is returned when a status callback tries to move a
// job OUT of a terminal state. The callback endpoint is unauthenticated, so its
// payloads are untrusted: without this guard any caller that can reach the
// internal route could flip an already-READY or already-FAILED job back to
// RUNNING/BUILT, resurrecting completed work or re-triggering the pipeline.
var ErrTerminalJobStatusFlip = errors.New("refusing to move a terminal template job back to a non-terminal status")

// templateJobTerminal reports whether a job status is terminal.
func templateJobTerminal(status string) bool {
	return status == JobStatusReady || status == JobStatusFailed
}

// ValidateTemplateJobStatusTransition checks that applying `newStatus` to job
// `jobID` is a legal transition. It exists to stop an unauthenticated status
// callback from flipping a terminal job back to life. The check is best-effort:
// a missing job (or an unreadable store) does not block the update, since the
// callback must still work for the very first report of a job.
//
// Allowed: any transition whose current state is NOT terminal, plus idempotent
// re-reporting of the same terminal state (a retried READY/FAILED callback is
// harmless). Forbidden: terminal -> a DIFFERENT status.
func ValidateTemplateJobStatusTransition(ctx context.Context, jobID, newStatus string) error {
	if !isReady() {
		return nil
	}
	job, err := getTemplateImageJobRecordByID(ctx, jobID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return nil // unreadable store: do not block the callback on a lookup error
	}
	if templateJobTerminal(job.Status) && job.Status != newStatus {
		return fmt.Errorf("%w: job %s is %s, cannot move to %s", ErrTerminalJobStatusFlip, jobID, job.Status, newStatus)
	}
	return nil
}

func getLatestTemplateImageJobByTemplateID(ctx context.Context, templateID string) (*models.TemplateImageJob, error) {
	return getLatestTemplateImageJobByTemplateIDTx(store.db.WithContext(ctx), templateID)
}

func getLatestTemplateImageJobByTemplateIDTx(tx *gorm.DB, templateID string) (*models.TemplateImageJob, error) {
	record := &models.TemplateImageJob{}
	err := tx.Table(constants.TemplateImageJobTableName).
		Where("template_id = ?", templateID).
		Order("attempt_no desc, id desc").First(record).Error
	if err != nil {
		return nil, err
	}
	return record, nil
}

func getLatestCreateRedoImageJobByTemplateIDTx(tx *gorm.DB, templateID string) (*models.TemplateImageJob, error) {
	record := &models.TemplateImageJob{}
	err := tx.Table(constants.TemplateImageJobTableName).
		Where("template_id = ? AND operation IN ?", templateID, createRedoJobOperations).
		Order("attempt_no desc, id desc").First(record).Error
	if err != nil {
		return nil, err
	}
	return record, nil
}

// getNewestCreateRedoImageJobByTemplateIDTx uses the global row ID rather
// than attempt_no because alias arbitration follows persisted submission order.
func getNewestCreateRedoImageJobByTemplateIDTx(tx *gorm.DB, templateID string) (*models.TemplateImageJob, error) {
	record := &models.TemplateImageJob{}
	err := tx.Table(constants.TemplateImageJobTableName).
		Where("template_id = ? AND operation IN ?", templateID, createRedoJobOperations).
		Order("id desc").First(record).Error
	if err != nil {
		return nil, err
	}
	return record, nil
}

func listCreateRedoImageJobsByTemplateIDTx(tx *gorm.DB, templateID string) ([]models.TemplateImageJob, error) {
	var records []models.TemplateImageJob
	err := tx.Table(constants.TemplateImageJobTableName).
		Select("job_id, operation, request_json").
		Where("template_id = ? AND operation IN ?", templateID, createRedoJobOperations).
		Order("attempt_no desc, id desc").Find(&records).Error
	return records, err
}

func getTemplateImageJobByTemplateID(ctx context.Context, templateID string) (*models.TemplateImageJob, error) {
	return getLatestTemplateImageJobByTemplateID(ctx, templateID)
}

func getActiveTemplateImageJobByTemplateID(ctx context.Context, templateID string) (*models.TemplateImageJob, error) {
	return getActiveTemplateImageJobByTemplateIDTx(store.db.WithContext(ctx), templateID)
}

// getActiveTemplateImageJobByTemplateIDTx finds the template's in-flight
// create/redo job. BUILT counts as in-flight (same as the delete path's
// hasActiveJob): the resume pipeline (register + distribute) still runs for
// a BUILT job, and one whose callback response was lost is replayed by the
// image-job reconciler — so a duplicate create/redo in that window must
// attach to / be rejected by the existing job instead of opening a second
// build and a second distribution.
func getActiveTemplateImageJobByTemplateIDTx(tx *gorm.DB, templateID string) (*models.TemplateImageJob, error) {
	record := &models.TemplateImageJob{}
	err := tx.Table(constants.TemplateImageJobTableName).
		Where("template_id = ? AND status IN ?", templateID, []string{JobStatusPending, JobStatusRunning, JobStatusBuilt}).
		Order("attempt_no desc, id desc").First(record).Error
	if err != nil {
		return nil, err
	}
	return record, nil
}

func getTemplateImageJobByRequestID(ctx context.Context, requestID string) (*models.TemplateImageJob, error) {
	record := &models.TemplateImageJob{}
	err := store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).
		Where("request_id = ?", requestID).
		Order("id desc").First(record).Error
	if err != nil {
		return nil, err
	}
	return record, nil
}

// getActiveSandboxJobBySandboxID is any pending or running job recorded
// against the sandbox. Snapshot create, rollback, and commit all qualify.
// Pause and resume do not: they hold the sandbox lock for the whole call.
func getActiveSandboxJobBySandboxID(ctx context.Context, sandboxID string) (*models.TemplateImageJob, error) {
	record := &models.TemplateImageJob{}
	err := store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).
		Where("sandbox_id = ? AND status IN ?", sandboxID, []string{JobStatusPending, JobStatusRunning}).
		Order("id desc").First(record).Error
	if err != nil {
		return nil, err
	}
	return record, nil
}

func getActiveSnapshotJobBySandboxID(ctx context.Context, sandboxID string) (*models.TemplateImageJob, error) {
	record := &models.TemplateImageJob{}
	err := store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).
		Where("sandbox_id = ? AND operation IN ? AND status IN ?", sandboxID,
			[]string{JobOperationSnapshotCreate, JobOperationSnapshotRollback},
			[]string{JobStatusPending, JobStatusRunning}).
		Order("id desc").First(record).Error
	if err != nil {
		return nil, err
	}
	return record, nil
}

func getActiveSnapshotJobByResourceID(ctx context.Context, resourceID string) (*models.TemplateImageJob, error) {
	record := &models.TemplateImageJob{}
	err := store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).
		Where("resource_id = ? AND operation IN ? AND status IN ?", resourceID,
			[]string{JobOperationSnapshotCreate, JobOperationSnapshotRollback, JobOperationSnapshotDelete},
			[]string{JobStatusPending, JobStatusRunning}).
		Order("id desc").First(record).Error
	if err != nil {
		return nil, err
	}
	return record, nil
}

func listTemplateImageJobsByTemplateID(ctx context.Context, templateID string) ([]models.TemplateImageJob, error) {
	var records []models.TemplateImageJob
	err := store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).
		Where("template_id = ?", templateID).
		Order("attempt_no desc, id desc").Find(&records).Error
	return records, err
}

func getRootfsArtifactByID(ctx context.Context, artifactID string) (*models.RootfsArtifact, error) {
	record := &models.RootfsArtifact{}
	err := store.db.WithContext(ctx).Table(constants.RootfsArtifactTableName).
		Where("artifact_id = ?", artifactID).First(record).Error
	if err != nil {
		return nil, err
	}
	return record, err
}

func getRootfsArtifactByIDUnscoped(ctx context.Context, artifactID string) (*models.RootfsArtifact, error) {
	record := &models.RootfsArtifact{}
	err := store.db.WithContext(ctx).Unscoped().Table(constants.RootfsArtifactTableName).
		Where("artifact_id = ?", artifactID).First(record).Error
	if err != nil {
		return nil, err
	}
	return record, err
}

func getRootfsArtifactByFingerprint(ctx context.Context, fingerprint string) (*models.RootfsArtifact, error) {
	record := &models.RootfsArtifact{}
	err := store.db.WithContext(ctx).Table(constants.RootfsArtifactTableName).
		Where("template_spec_fingerprint = ?", fingerprint).First(record).Error
	if err != nil {
		return nil, err
	}
	return record, err
}

func getRootfsArtifactByFingerprintUnscoped(ctx context.Context, fingerprint string) (*models.RootfsArtifact, error) {
	record := &models.RootfsArtifact{}
	err := store.db.WithContext(ctx).Unscoped().Table(constants.RootfsArtifactTableName).
		Where("template_spec_fingerprint = ?", fingerprint).First(record).Error
	if err != nil {
		return nil, err
	}
	return record, err
}

func updateTemplateImageJob(ctx context.Context, jobID string, values map[string]any) error {
	return updateTemplateImageJobTx(store.db.WithContext(ctx), jobID, values)
}

func updateTemplateImageJobTx(tx *gorm.DB, jobID string, values map[string]any) error {
	values["updated_at"] = time.Now()
	result := tx.Table(constants.TemplateImageJobTableName).
		Where("job_id = ?", jobID).Updates(values)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// claimBuildStartedAnnouncement marks the job as having announced
// template.lifecycle.build.started and reports whether this call is the one that
// did it. The conditional update is what makes the announcement durable and
// single-shot: a resumed or replayed build cannot announce the same start twice.
//
// The claim is also gated on the job not having ended: once a force delete has
// marked the job FAILED (and closed its pair with build.failed), a late
// forwarding goroutine must not flip the flag and announce an orphaned start.
func claimBuildStartedAnnouncement(ctx context.Context, jobID string) (bool, error) {
	result := store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).
		Where("job_id = ? AND announced_started = ?", jobID, false).
		Where("status NOT IN ?", []string{JobStatusReady, JobStatusFailed}).
		Updates(map[string]any{"announced_started": true, "updated_at": time.Now()})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// transitionTemplateImageJob applies a conditional update that moves a
// non-terminal job to a terminal status (READY or FAILED), with the terminal
// guard in the UPDATE's WHERE so a concurrent terminal writer cannot be
// overwritten. It reports whether this call performed the transition; a job
// that already ended (or does not exist) is not an error for the caller.
//
// values is copied: the caller's map is never mutated.
func transitionTemplateImageJob(ctx context.Context, jobID, status string, values map[string]any) (bool, error) {
	update := make(map[string]any, len(values)+2)
	for k, v := range values {
		update[k] = v
	}
	update["status"] = status
	update["updated_at"] = time.Now()
	var transitioned bool
	err := withReplicaWriter(ctx, func(db *gorm.DB) error {
		result := db.Table(constants.TemplateImageJobTableName).
			Where("job_id = ?", jobID).
			Where("status NOT IN ?", []string{JobStatusReady, JobStatusFailed}).
			Updates(update)
		transitioned = result.RowsAffected > 0
		return result.Error
	})
	return transitioned, err
}

// Refresh coverage without repeating a terminal transition or touching a
// failed job. Keep this write on the session that owns the replica build.
func updateReadyJobCoverage(ctx context.Context, jobID string, values map[string]any) error {
	return withReplicaWriter(ctx, func(db *gorm.DB) error {
		return updateTemplateImageJobTx(db.Where("status = ?", JobStatusReady), jobID, values)
	})
}

// UpdateTemplateImageJob exports updateTemplateImageJob for the internal
// status-callback handler used by the remote build mode (CubeTemplateCenter
// reports job progress back to CubeMaster).
func UpdateTemplateImageJob(ctx context.Context, jobID string, values map[string]any) error {
	return updateTemplateImageJob(ctx, jobID, values)
}

// UpdateTemplateImageJobIfTransitionAllowed applies a status-carrying
// callback update with the terminal-state guard folded into the UPDATE's
// WHERE (a conditional update, not SELECT-then-update): a terminal job
// (READY/FAILED) only accepts a rewrite with the SAME status, so a late
// RUNNING/BUILT report can never resurrect a job that distribution or
// force-delete already finished — and a lookup error can no longer fail open
// into an unguarded write. A refused write is read back once for a precise
// error; that read failing is safe because nothing was written.
func UpdateTemplateImageJobIfTransitionAllowed(ctx context.Context, jobID string, values map[string]any, newStatus string) error {
	values["updated_at"] = time.Now()
	tx := store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).
		Where("job_id = ?", jobID).
		Where("status NOT IN ? OR status = ?", []string{JobStatusReady, JobStatusFailed}, newStatus).
		Updates(values)
	if tx.Error != nil {
		return tx.Error
	}
	if tx.RowsAffected == 0 {
		job, err := getTemplateImageJobRecordByID(ctx, jobID)
		if err != nil {
			return err
		}
		return fmt.Errorf("%w: job %s is %s, cannot move to %s", ErrTerminalJobStatusFlip, jobID, job.Status, newStatus)
	}
	return nil
}

// ApplyTemplateImageJobBuiltReport persists a BUILT callback unless the job
// has already entered Master's post-build pipeline. A retried callback must
// not move RUNNING/DISTRIBUTING (or CREATING_TEMPLATE) back to BUILT and open
// a second continuation. false means the report was an idempotent replay.
func ApplyTemplateImageJobBuiltReport(ctx context.Context, jobID string, values map[string]any) (bool, error) {
	values["updated_at"] = time.Now()
	tx := store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).
		Where("job_id = ?", jobID).
		Where("status NOT IN ?", []string{JobStatusReady, JobStatusFailed}).
		Where("NOT (status = ? AND phase IN ?)", JobStatusRunning, []string{JobPhaseDistributing, JobPhaseCreatingTemplate}).
		Updates(values)
	if tx.Error != nil {
		return false, tx.Error
	}
	if tx.RowsAffected > 0 {
		return true, nil
	}
	job, err := getTemplateImageJobRecordByID(ctx, jobID)
	if err != nil {
		return false, err
	}
	// MySQL reports changed rows rather than matched rows unless
	// clientFoundRows is enabled. A byte-identical BUILT retry within the
	// datetime column's one-second precision can therefore reach this branch
	// even though the job is still waiting for post-build processing.
	return job.Status == JobStatusBuilt, nil
}

// claimTemplateImageJobDistribution atomically assigns the one continuation
// allowed to advance a registered BUILT job. The status CAS makes the claim
// safe across CubeMaster processes as well as concurrent callback handlers.
func claimTemplateImageJobDistribution(ctx context.Context, jobID string, values map[string]any) (bool, error) {
	values["updated_at"] = time.Now()
	tx := store.db.WithContext(ctx).Table(constants.TemplateImageJobTableName).
		Where("job_id = ? AND status = ?", jobID, JobStatusBuilt).
		Updates(values)
	if tx.Error != nil {
		return false, tx.Error
	}
	return tx.RowsAffected > 0, nil
}

// updateRootfsArtifactIfStatus applies values only while the row is still in
// fromStatus — a compare-and-swap so a duplicate finalizer (a second BUILT
// replay on another master that skipped the named register lock) cannot
// rotate the download_token of a row a peer already finalized. Returns false
// when the row was not in fromStatus.
func updateRootfsArtifactIfStatus(ctx context.Context, artifactID, fromStatus string, values map[string]any) (bool, error) {
	values["updated_at"] = time.Now()
	tx := store.db.WithContext(ctx).Table(constants.RootfsArtifactTableName).
		Where("artifact_id = ?", artifactID).
		Where("status = ?", fromStatus).
		Updates(values)
	if tx.Error != nil {
		return false, tx.Error
	}
	return tx.RowsAffected > 0, nil
}

func updateRootfsArtifact(ctx context.Context, artifactID string, values map[string]any) error {
	values["updated_at"] = time.Now()
	tx := store.db.WithContext(ctx).Table(constants.RootfsArtifactTableName).
		Where("artifact_id = ?", artifactID).Updates(values)
	if tx.Error != nil {
		return tx.Error
	}
	if tx.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// SetStoreDBForTest swaps the store's database handle and returns the previous
// one, so tests outside this package (the HTTP handlers' webhook producer
// tests) can drive real job rows without exporting the store type.
func SetStoreDBForTest(dbHandle *gorm.DB) *gorm.DB {
	previous := store.db
	store.db = dbHandle
	return previous
}
