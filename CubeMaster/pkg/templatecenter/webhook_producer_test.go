// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/internal/webhooktest"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/webhook"
)

// TestBuildCompletionEventsOnlyAfterReadyWrite pins the boundary the completion
// helper claims: it announces build.completed only for a row that actually
// reached READY. finishTemplateImageJobAfterArtifact records a failed terminal
// write on its span instead of returning it, so a caller that saw no error can
// still be holding a RUNNING row.
func TestBuildCompletionEventsOnlyAfterReadyWrite(t *testing.T) {
	db := newBuiltCallbackTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-1", TemplateID: "tpl-1", SourceImageRef: "registry/img:1",
		InstanceType: "SA2", Operation: JobOperationRedo,
		Status: JobStatusRunning, ReadyNodeCount: 3,
	}).Error)

	p, err := webhook.NewBufferedPublisher(8)
	require.NoError(t, err)
	SetWebhookPublisher(p)
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	publishTemplateBuildCompletionForJob(context.Background(), "job-1", "art-1")
	require.Equal(t, 0, len(p.Events()), "must not announce completion from a non-READY row")

	require.NoError(t, db.Model(&models.TemplateImageJob{}).Where("job_id = ?", "job-1").
		Update("status", JobStatusReady).Error)

	publishTemplateBuildCompletionForJob(context.Background(), "job-1", "art-1")
	require.Equal(t, 2, len(p.Events()),
		"a READY redo publishes build.completed and migrated")
}

// TestBuildStartedCarriesRowBuildMode decodes the delivered payload: started,
// completed and failed all read build_mode off the row, so a redo reports
// redo:<instance> rather than the hard-coded "remote", and the build id travels
// in sandbox_build_id for correlation.
func TestBuildStartedCarriesRowBuildMode(t *testing.T) {
	db := newBuiltCallbackTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-2", TemplateID: "tpl-2", SourceImageRef: "registry/img:2",
		InstanceType: "SA2", Operation: JobOperationRedo, Status: JobStatusPending,
	}).Error)

	r, bodies := webhooktest.Runtime(t, webhook.TypeTemplateBuildStarted)
	SetWebhookPublisher(r.Publisher())
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	PublishTemplateBuildStartedForJob(context.Background(), "job-2")

	select {
	case body := <-bodies:
		var payload struct {
			BuildID   string         `json:"sandbox_build_id"`
			EventData map[string]any `json:"event_data"`
		}
		require.NoError(t, json.Unmarshal(body, &payload))
		require.Equal(t, "job-2", payload.BuildID)
		require.Equal(t, "redo:SA2", payload.EventData["build_mode"])
		require.Equal(t, "SA2", payload.EventData["instance_type"])
	case <-time.After(20 * time.Second):
		t.Fatal("build.started was not delivered")
	}
}

// awaitEvents collects delivered bodies until every wanted event type has
// arrived. The two events of one build can be delivered by different workers, so
// a helper that returns on the first match would drop the other one and then
// wait for an event that is already gone.
func awaitEvents(t *testing.T, bodies <-chan []byte, want ...string) map[string]map[string]any {
	t.Helper()
	got := make(map[string]map[string]any, len(want))
	deadline := time.After(20 * time.Second)
	for len(got) < len(want) {
		select {
		case raw := <-bodies:
			var payload map[string]any
			require.NoError(t, json.Unmarshal(raw, &payload))
			eventType, _ := payload["type"].(string)
			for _, expected := range want {
				if eventType == expected {
					got[expected] = payload
				}
			}
		case <-deadline:
			t.Fatalf("delivered %d of %d expected events: %v", len(got), len(want), got)
		}
	}
	return got
}

// TestSnapshotDeletedCarriesNoError pins the payload contract of the delete
// event: it fires only when the delete job committed, so there is no error to
// carry. The producer used to take instance_type/error_message parameters that
// every caller filled with empty strings, which is how the field table ended up
// promising a field that could never exist.
func TestSnapshotDeletedCarriesNoError(t *testing.T) {
	r, bodies := webhooktest.Runtime(t, webhook.TypeSnapshotDeleted)
	SetWebhookPublisher(r.Publisher())
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	PublishSnapshotDeleted(context.Background(), "snap-1")

	payload := awaitEvents(t, bodies, webhook.TypeSnapshotDeleted)[webhook.TypeSnapshotDeleted]
	require.Equal(t, "snap-1", payload["snapshot_id"])
	data, _ := payload["event_data"].(map[string]any)
	require.NotContains(t, data, "error_message")
}

// TestRedoFailurePairsWithItsOwnStart covers the pair that the redistribution
// redo could not produce before: it runs in-process instead of being forwarded,
// so it announces its own build.started and every persisted FAILED on it closes
// that start with build.failed. The announcement is recorded on the row, so the
// resumed path cannot announce the same start twice.
func TestRedoFailurePairsWithItsOwnStart(t *testing.T) {
	db := newBuiltCallbackTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-redo", TemplateID: "tpl-redo", SourceImageRef: "registry/img:3",
		InstanceType: "SA2", Operation: JobOperationRedo,
		Status: JobStatusRunning, Phase: JobPhaseDistributing,
	}).Error)

	r, bodies := webhooktest.Runtime(t, webhook.TypeTemplateBuildStarted, webhook.TypeTemplateBuildFailed)
	SetWebhookPublisher(r.Publisher())
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	PublishTemplateBuildStartedForJob(context.Background(), "job-redo")
	PublishTemplateBuildStartedForJob(context.Background(), "job-redo")
	failRedoTemplateImageJob(context.Background(), "job-redo", JobPhaseDistributing,
		"artifact redistribution failed on all 2 nodes")

	events := awaitEvents(t, bodies, webhook.TypeTemplateBuildStarted, webhook.TypeTemplateBuildFailed)

	startedData, _ := events[webhook.TypeTemplateBuildStarted]["event_data"].(map[string]any)
	require.Equal(t, "redo:SA2", startedData["build_mode"])

	failedData, _ := events[webhook.TypeTemplateBuildFailed]["event_data"].(map[string]any)
	require.Equal(t, "redo:SA2", failedData["build_mode"])
	require.Equal(t, "artifact redistribution failed on all 2 nodes", failedData["error_message"])

	// Still one start for this build after it failed: the row is the record, so
	// a late report cannot open a second pair.
	PublishTemplateBuildStartedForJob(context.Background(), "job-redo")
	select {
	case raw := <-bodies:
		var payload map[string]any
		require.NoError(t, json.Unmarshal(raw, &payload))
		t.Fatalf("unexpected duplicate event %v", payload["type"])
	case <-time.After(300 * time.Millisecond):
	}

	var row models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", "job-redo").First(&row).Error)
	require.True(t, row.AnnouncedStarted)
	require.Equal(t, JobStatusFailed, row.Status)
}

// TestFailTemplateImageJobLeavesAFinishedRowAlone pins the guard on the shared
// failure writer. Widening its reach to every redo path widened the window in
// which the job can reach READY between the decision to fail it and the write,
// so a finished row must keep its state and announce nothing — while a missing
// row stays an error, because that is not a lost race.
func TestFailTemplateImageJobLeavesAFinishedRowAlone(t *testing.T) {
	db := newBuiltCallbackTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-ready", TemplateID: "tpl-ready", Operation: JobOperationRedo,
		Status: JobStatusReady,
	}).Error)

	p, err := webhook.NewBufferedPublisher(4)
	require.NoError(t, err)
	SetWebhookPublisher(p)
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	require.NoError(t, failTemplateImageJob(context.Background(), "job-ready", map[string]any{
		"error_message": "late failure",
	}))
	require.Empty(t, p.Events(), "a finished job has no failure to announce")

	var row models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", "job-ready").First(&row).Error)
	require.Equal(t, JobStatusReady, row.Status)
	require.Empty(t, row.ErrorMessage)

	// BUILT is not terminal: failing a job stuck there is exactly what the
	// reconciler does when a build cannot be replayed, so a guard that only
	// accepted PENDING/RUNNING would leave those jobs stuck forever.
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-built", TemplateID: "tpl-built", Operation: JobOperationCreate,
		Status: JobStatusBuilt,
	}).Error)
	require.NoError(t, failTemplateImageJob(context.Background(), "job-built", map[string]any{
		"error_message": "cannot be replayed",
	}))
	var built models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", "job-built").First(&built).Error)
	require.Equal(t, JobStatusFailed, built.Status)

	require.Error(t, failTemplateImageJob(context.Background(), "job-that-does-not-exist", map[string]any{}))
}

// TestRedoJobAnnouncesItsStartOnTheRealPath drives runRedoTemplateImageJob, the
// function that actually runs a redistribution-only redo, instead of the
// producers — so deleting the announcement from the run fails this test. The run
// is made to fail at its first real step (decoding the persisted request), which
// is already past the announcement, and both event types are required: a start
// with no failure after it and a failure with no start before it each fail here.
func TestRedoJobAnnouncesItsStartOnTheRealPath(t *testing.T) {
	db := newBuiltCallbackTestDB(t)
	require.NoError(t, db.Create(&models.TemplateImageJob{
		JobID: "job-run-redo", TemplateID: "tpl-run-redo", SourceImageRef: "registry/img:5",
		InstanceType: "SA2", Operation: JobOperationRedo, Status: JobStatusPending,
		// Not a request JSON: the run fails immediately after announcing.
		RequestJSON: "not-a-request",
	}).Error)

	r, bodies := webhooktest.Runtime(t, webhook.TypeTemplateBuildStarted, webhook.TypeTemplateBuildFailed)
	SetWebhookPublisher(r.Publisher())
	t.Cleanup(func() { SetWebhookPublisher(nil) })

	runRedoTemplateImageJob(context.Background(), "job-run-redo",
		&types.RedoTemplateFromImageReq{TemplateID: "tpl-run-redo"}, "")

	events := awaitEvents(t, bodies, webhook.TypeTemplateBuildStarted, webhook.TypeTemplateBuildFailed)

	startedData, _ := events[webhook.TypeTemplateBuildStarted]["event_data"].(map[string]any)
	require.Equal(t, "redo:SA2", startedData["build_mode"])

	failedData, _ := events[webhook.TypeTemplateBuildFailed]["event_data"].(map[string]any)
	require.Equal(t, "redo:SA2", failedData["build_mode"])
	require.NotEmpty(t, failedData["error_message"])

	var row models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", "job-run-redo").First(&row).Error)
	require.Equal(t, JobStatusFailed, row.Status)
	require.True(t, row.AnnouncedStarted)
}
