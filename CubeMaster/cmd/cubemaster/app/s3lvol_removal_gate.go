// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package app

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"gorm.io/gorm"
)

// s3lvolRemovalConfirmEnv lets an operator start CubeMaster on a database that
// still carries rows of the removed CubeS3lvol backend.
const s3lvolRemovalConfirmEnv = "CUBE_CONFIRM_S3LVOL_REMOVAL"

type legacyS3RowScan struct {
	table           string
	column          string
	softDelete      bool
	excludeStatuses []string
}

// tombstoneStatuses are terminal delete states. Snapshots are deleted by
// status (deleted_at is not written); template definitions are hard-deleted,
// but a row that still carries one of these statuses is already retired.
var tombstoneStatuses = []string{"DELETED", "DELETING"}

var legacyS3RowScans = []legacyS3RowScan{
	{table: constants.TemplateDefinitionTableName, column: "storage_backend", softDelete: true, excludeStatuses: tombstoneStatuses},
	{table: constants.SnapshotTableName, column: "backend", softDelete: true, excludeStatuses: tombstoneStatuses},
	{table: constants.PauseSnapshotTableName, column: "backend"},
	{table: constants.SandboxSpecTableName, column: "backend", softDelete: true},
}

// legacyS3RowsQuery matches the removed backend without dropping the column
// index and, for status-deleted tables, the live rows only.
func legacyS3RowsQuery(ctx context.Context, db *gorm.DB, scan legacyS3RowScan) *gorm.DB {
	query := db.WithContext(ctx).Table(scan.table).
		Where(scan.column+" IN ?", []string{"s3", "S3"})
	if scan.softDelete {
		query = query.Where("deleted_at IS NULL")
	}
	if len(scan.excludeStatuses) > 0 {
		query = query.Where("status NOT IN ?", scan.excludeStatuses)
	}
	return query
}

// checkRemovedS3BackendRows refuses to start on rows that still name the
// CubeS3lvol backend unless the operator explicitly confirms their removal.
func checkRemovedS3BackendRows(ctx context.Context, db *gorm.DB) error {
	var counts []int64
	var total int64
	for _, scan := range legacyS3RowScans {
		// Probe with LIMIT 1 first: a clean database is the normal case, so
		// avoid four COUNT scans on every startup.
		var id int64
		if err := legacyS3RowsQuery(ctx, db, scan).Select("id").Limit(1).Scan(&id).Error; err != nil {
			return fmt.Errorf("scan %s for removed s3 rows: %w", scan.table, err)
		}
		if id == 0 {
			counts = append(counts, 0)
			continue
		}
		var n int64
		if err := legacyS3RowsQuery(ctx, db, scan).Count(&n).Error; err != nil {
			return fmt.Errorf("scan %s for removed s3 rows: %w", scan.table, err)
		}
		counts = append(counts, n)
		total += n
	}
	if total == 0 {
		return nil
	}

	var detail strings.Builder
	for i, scan := range legacyS3RowScans {
		if counts[i] == 0 {
			continue
		}
		fmt.Fprintf(&detail, "\n  %s.%s='s3': %d", scan.table, scan.column, counts[i])
	}
	if strings.TrimSpace(os.Getenv(s3lvolRemovalConfirmEnv)) == "1" {
		CubeLog.WithContext(ctx).Warnf(
			"CubeS3lvol (backend \"s3\") was removed in v1.0.0, but the database still has %d rows; "+
				"continuing because %s=1. Those rows cannot be restored; delete them and recreate the resources on cubestor/jfs.",
			total, s3lvolRemovalConfirmEnv)
		return nil
	}
	return fmt.Errorf(
		"CubeS3lvol (backend \"s3\") was removed in v1.0.0, but the database still has %d rows that "+
			"this release cannot restore:%s\n"+
			"Delete these templates/snapshots/pause bindings/sandbox specs and recreate them on \"cubestor\" or \"jfs\"; "+
			"this release does not provide in-place s3 data migration. "+
			"If you accept that the listed resources can no longer be restored, set %s=1 to start anyway",
		total, detail.String(), s3lvolRemovalConfirmEnv)
}
