// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestBuiltSweepRetriesDeferredRegistration(t *testing.T) {
	for _, tc := range []struct {
		name    string
		adopted bool
	}{
		{"holder becomes READY", true},
		{"GC removes holder", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envBuiltStaleAfter, "")
			ctx := context.Background()
			db := newBuiltCallbackTestDB(t)
			require.NoError(t, db.AutoMigrate(&models.RootfsArtifact{}))
			holder := &models.RootfsArtifact{
				ArtifactID: "rfs-old", TemplateSpecFingerprint: "same-spec",
				Status: ArtifactStatusCleanupPending, DownloadToken: "original-token",
				Ext4SHA256: "sha256:abc", Ext4SizeBytes: 1024, MasterNodeIP: "http://master:8080",
			}
			require.NoError(t, db.Create(holder).Error)
			job := &models.TemplateImageJob{
				JobID: "job-new", TemplateID: "tpl-new", Status: JobStatusBuilt, Phase: JobPhaseReady,
				ArtifactID: "rfs-new", TemplateSpecFingerprint: "same-spec",
				RequestJSON: `{"template_id":"tpl-new","source_image_ref":"nginx:latest","writable_layer_size":"1Gi"}`,
				ResultJSON: fmt.Sprintf(`{"status":"BUILT","phase":"READY","artifact_id":"rfs-new",
					"template_spec_fingerprint":"same-spec","ext4_path":%q,"ext4_size_bytes":1024,
					"ext4_sha256":"sha256:def","image_config_json":"{}","master_node_ip":"http://master:8080"}`,
					writeFakeArtifactFile(t, "new.ext4")),
			}
			require.NoError(t, db.Create(job).Error)
			result, err := remoteBuildResultFromResultJSON(job.ResultJSON)
			require.NoError(t, err)
			continuation, err := PrepareTemplateImageJobAfterRemoteBuildCallback(ctx, job.JobID, result)
			require.ErrorIs(t, err, errArtifactRegisterRetryable)
			require.Nil(t, continuation)

			// Exercise the real registration and distribution claim, stopping before node RPCs.
			var resumed []*RemoteBuildContinuation
			patch := gomonkey.ApplyFunc(ContinueTemplateImageJobAfterRemoteBuild, func(_ context.Context, c *RemoteBuildContinuation) error {
				resumed = append(resumed, c)
				return nil
			})
			t.Cleanup(patch.Reset)
			age := func() {
				require.NoError(t, db.Model(job).UpdateColumn("updated_at", time.Now().Add(-2*time.Minute)).Error)
			}
			blocked := ArtifactStatusCleanupPending
			if !tc.adopted {
				blocked = ArtifactStatusDeleting
				require.NoError(t, db.Model(holder).Update("status", blocked).Error)
			}
			age()
			before := time.Now().Add(-time.Minute)
			require.NoError(t, resumeStuckBuiltJobs(ctx))
			waiting, err := getTemplateImageJobRecordByID(ctx, job.JobID)
			require.NoError(t, err)
			require.True(t, waiting.UpdatedAt.After(before), "a blocked retry must move to the back of the queue")
			require.Equal(t, JobStatusBuilt, waiting.Status)
			require.Equal(t, JobPhaseRegistering, waiting.Phase)
			require.Equal(t, job.ResultJSON, waiting.ResultJSON)
			require.Empty(t, resumed)
			old, err := getRootfsArtifactByID(ctx, holder.ArtifactID)
			require.NoError(t, err)
			require.Equal(t, blocked, old.Status)

			wantID := job.ArtifactID
			if tc.adopted {
				require.NoError(t, db.Model(holder).Update("status", ArtifactStatusReady).Error)
				wantID = holder.ArtifactID
			} else {
				require.NoError(t, db.Unscoped().Delete(holder).Error)
			}
			require.NoError(t, resumeStuckBuiltJobs(ctx))
			require.Empty(t, resumed, "a second immediate pass must respect the retry delay")
			age()
			require.NoError(t, resumeStuckBuiltJobs(ctx))
			require.Len(t, resumed, 1)
			require.Equal(t, tc.adopted, resumed[0].adopted)
			require.Equal(t, wantID, resumed[0].artifact.ArtifactID)
			require.Equal(t, ArtifactStatusReady, resumed[0].artifact.Status)
			if tc.adopted {
				require.Equal(t, holder.DownloadToken, resumed[0].artifact.DownloadToken)
			}
			claimed, err := getTemplateImageJobRecordByID(ctx, job.JobID)
			require.NoError(t, err)
			require.Equal(t, JobStatusRunning, claimed.Status)
			require.Equal(t, JobPhaseDistributing, claimed.Phase)
			require.Equal(t, wantID, claimed.ArtifactID)
		})
	}
}

func TestBuiltSweepThresholdsAndBatchOrder(t *testing.T) {
	t.Setenv(envBuiltStaleAfter, "")
	db := newBuiltCallbackTestDB(t)
	now := time.Now().Truncate(time.Second)
	add := func(id, status, phase string, age time.Duration) {
		t.Helper()
		job := &models.TemplateImageJob{JobID: id, Status: status, Phase: phase}
		job.UpdatedAt = now.Add(-age)
		require.NoError(t, db.Create(job).Error)
	}
	selected := func() []string {
		t.Helper()
		jobs, err := listBuiltJobsForReplay(context.Background(), now)
		require.NoError(t, err)
		var ids []string
		for _, job := range jobs {
			ids = append(ids, job.JobID)
		}
		return ids
	}
	add("ordinary", JobStatusBuilt, JobPhaseReady, 10*time.Minute)
	add("deferred", JobStatusBuilt, JobPhaseRegistering, 2*time.Minute)
	add("stale", JobStatusBuilt, JobPhaseReady, 16*time.Minute)
	add("recent", JobStatusBuilt, JobPhaseRegistering, 30*time.Second)
	add("snapshot", JobStatusRunning, JobPhaseRegistering, time.Hour)
	require.Equal(t, []string{"stale", "deferred"}, selected())

	t.Setenv(envBuiltStaleAfter, "10s")
	require.Equal(t, []string{"stale", "ordinary", "deferred", "recent"}, selected())

	// A full batch of newer deferrals must not crowd out an older job inserted last.
	for i := range imageJobReconcileBatch {
		add(fmt.Sprintf("queued-%d", i), JobStatusBuilt, JobPhaseRegistering, 2*time.Minute)
	}
	add("oldest", JobStatusBuilt, JobPhaseReady, time.Hour)
	ids := selected()
	require.Len(t, ids, imageJobReconcileBatch)
	require.Equal(t, []string{"oldest", "stale", "ordinary", "deferred", "queued-0"}, ids[:5])
}

func TestBuiltRegistrationDoesNotOverwriteConcurrentTransition(t *testing.T) {
	ctx := context.Background()
	db := newBuiltCallbackTestDB(t)
	result := validRemoteBuildResultForCallbackTest(t)
	for i, tc := range []struct {
		status, phase string
		registerErr   error
	}{
		{JobStatusRunning, JobPhaseDistributing, errArtifactRegisterRetryable},
		{JobStatusReady, JobPhaseReady, errArtifactRegisterRetryable},
		{JobStatusFailed, JobPhaseCreatingTemplate, errArtifactRegisterRetryable},
		{JobStatusReady, JobPhaseReady, errors.New("permanent registration failure")},
	} {
		job := &models.TemplateImageJob{
			JobID: fmt.Sprintf("job-%d", i), TemplateID: "tpl-new", Status: JobStatusBuilt, Phase: JobPhaseReady,
			RequestJSON: `{"template_id":"tpl-new","source_image_ref":"nginx:latest","writable_layer_size":"1Gi"}`,
		}
		require.NoError(t, db.Create(job).Error)
		register := func(context.Context, *types.CreateTemplateFromImageReq, *RemoteBuildResult) (*models.RootfsArtifact, *types.CreateCubeSandboxReq, bool, error) {
			require.NoError(t, db.Model(job).Updates(map[string]any{"status": tc.status, "phase": tc.phase}).Error)
			return nil, nil, false, tc.registerErr
		}
		_, err := prepareTemplateImageJobAfterRemoteBuild(ctx, job.JobID, result, register, false)
		require.ErrorIs(t, err, tc.registerErr)
		got, err := getTemplateImageJobRecordByID(ctx, job.JobID)
		require.NoError(t, err)
		require.Equal(t, tc.status, got.Status)
		require.Equal(t, tc.phase, got.Phase)
	}
}
