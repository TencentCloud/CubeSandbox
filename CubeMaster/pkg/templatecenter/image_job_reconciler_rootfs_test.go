// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
)

// remoteBuildResultFromResultJSON must hand back the decoded result together
// with the Validate error, so a caller that cannot replay the report (the
// job's build was never completed enough to register) can still identify
// and abandon the objects that build already stored.
func TestRemoteBuildResultFromResultJSONReturnsDecodedResultOnValidateFailure(t *testing.T) {
	m := testEROFSManifest(t, "art-reconcile-invalid", sha64('a'), sha64('b'), sha64('c'), sha64('d'))
	canonical, err := m.Marshal()
	require.NoError(t, err)
	// Missing master_node_ip: the manifest itself is well-formed, but
	// validateEROFS still rejects the report.
	payload := fmt.Sprintf(`{
		"artifact_id": "art-reconcile-invalid",
		"rootfs_format": "erofs",
		"rootfs_manifest": %q,
		"storage_backend": "fs"
	}`, string(canonical))

	result, err := remoteBuildResultFromResultJSON(payload)
	require.Error(t, err)
	require.Contains(t, err.Error(), "master_node_ip")
	require.NotNil(t, result, "the decoded result must still be returned so its blobs can be abandoned")
	require.Equal(t, "art-reconcile-invalid", result.ArtifactID)
	require.Equal(t, string(canonical), result.RootfsManifest)
}

// A stuck BUILT job whose result_json decodes but cannot be replayed must
// have its (real, decoded) objects handed to the blob GC, not just a bare
// abandon call with a nil or empty result.
func TestResumeStuckBuiltJobsAbandonsBlobsOfUnreplayableEROFSReport(t *testing.T) {
	db := newRootfsRegisterTestDB(t)
	ctx := context.Background()

	m := testEROFSManifest(t, "art-reconcile-stuck", sha64('a'), sha64('b'), sha64('c'), sha64('d'))
	canonical, err := m.Marshal()
	require.NoError(t, err)
	payload := fmt.Sprintf(`{
		"artifact_id": "art-reconcile-stuck",
		"rootfs_format": "erofs",
		"rootfs_manifest": %q,
		"storage_backend": "fs"
	}`, string(canonical))

	require.NoError(t, db.Table(constants.TemplateImageJobTableName).Create(&models.TemplateImageJob{
		JobID: "job-stuck-1", TemplateID: "tpl-stuck-1", Status: JobStatusBuilt, Phase: JobPhaseReady,
		ResultJSON: payload,
	}).Error)
	oldTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, db.Table(constants.TemplateImageJobTableName).
		Where("job_id = ?", "job-stuck-1").UpdateColumn("updated_at", oldTime).Error)

	require.NoError(t, resumeStuckBuiltJobs(ctx))

	var job models.TemplateImageJob
	require.NoError(t, db.Table(constants.TemplateImageJobTableName).Where("job_id = ?", "job-stuck-1").First(&job).Error)
	require.Equal(t, JobStatusFailed, job.Status)

	metaRow := getRootfsBlobRow(t, db, MetaBlobKey("art-reconcile-stuck"))
	require.Equal(t, RootfsBlobStatusDeletePending, metaRow.Status)
	injectRow := getRootfsBlobRow(t, db, InjectBlobKey("art-reconcile-stuck"))
	require.Equal(t, RootfsBlobStatusDeletePending, injectRow.Status)
	layerRow := getRootfsBlobRow(t, db, LayerBlobKey(m.ConverterID, sha64('b')))
	require.Equal(t, RootfsBlobStatusDeletePending, layerRow.Status)
}
