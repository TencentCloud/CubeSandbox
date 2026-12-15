// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
)

// GetSnapshotRestoreSource must surface the format of the artifact the
// snapshot pins, so restoreplace.Decide can exclude nodes that do not
// support it, and must normalize ext4 to "" so an ext4 restore is never
// treated as format-constrained by callers that only check for a non-empty
// RootfsFormat.
func TestGetSnapshotRestoreSourceReportsRootfsFormat(t *testing.T) {
	db := newMigrateSharedStoreTestDB(t)
	ctx := context.Background()

	require.NoError(t, db.Create(&models.RootfsArtifact{
		ArtifactID: "rfs-restore-source-erofs", TemplateSpecFingerprint: "rfs-restore-source-erofs", RootfsFormat: RootfsFormatEROFS,
	}).Error)
	require.NoError(t, db.Create(&models.RootfsArtifact{
		ArtifactID: "rfs-restore-source-ext4", TemplateSpecFingerprint: "rfs-restore-source-ext4", RootfsFormat: RootfsFormatExt4,
	}).Error)

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	var pinnedArtifactID string
	patches.ApplyFunc(getSnapshotRecord, func(_ context.Context, snapshotID string) (*models.SnapshotRecord, error) {
		return &models.SnapshotRecord{SnapshotID: snapshotID, Status: StatusReady, RootfsArtifactID: pinnedArtifactID}, nil
	})

	pinnedArtifactID = "rfs-restore-source-erofs"
	src, err := GetSnapshotRestoreSource(ctx, "snap-erofs")
	require.NoError(t, err)
	require.Equal(t, RootfsFormatEROFS, src.RootfsFormat)

	pinnedArtifactID = "rfs-restore-source-ext4"
	src, err = GetSnapshotRestoreSource(ctx, "snap-ext4")
	require.NoError(t, err)
	require.Empty(t, src.RootfsFormat, "ext4 must normalize to empty, not the literal ext4 format string")

	// No pinned artifact at all (a binding written before pause pinning
	// existed, or a snapshot that never named one): also reads as
	// ext4/empty, never errors.
	pinnedArtifactID = ""
	src, err = GetSnapshotRestoreSource(ctx, "snap-none")
	require.NoError(t, err)
	require.Empty(t, src.RootfsFormat)
}
