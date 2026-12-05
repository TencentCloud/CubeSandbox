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
