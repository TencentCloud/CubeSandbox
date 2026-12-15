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
	label      string
	table      string
	column     string
	softDelete bool
}

var legacyS3RowScans = []legacyS3RowScan{
	{label: "templates", table: constants.TemplateDefinitionTableName, column: "storage_backend", softDelete: true},
	{label: "snapshots", table: constants.SnapshotTableName, column: "backend", softDelete: true},
	{label: "pause snapshots", table: constants.PauseSnapshotTableName, column: "backend"},
	{label: "sandbox specs", table: constants.SandboxSpecTableName, column: "backend", softDelete: true},
}

// checkRemovedS3BackendRows refuses to start on rows that still name the
// CubeS3lvol backend unless the operator explicitly confirms their removal.
func checkRemovedS3BackendRows(ctx context.Context, db *gorm.DB) error {
	if db == nil {
		return nil
	}
	var counts []int64
	var total int64
	for _, scan := range legacyS3RowScans {
		// Equality keeps the column index usable; the old releases stored the
		// normalized lowercase value, and MySQL's default collation already
		// matches case-insensitively.
		query := db.WithContext(ctx).Table(scan.table).Where(scan.column+" = ?", "s3")
		if scan.softDelete {
			query = query.Where("deleted_at IS NULL")
		}
		var n int64
		if err := query.Count(&n).Error; err != nil {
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
				"continuing because %s=1. Those rows cannot be restored; delete them or migrate to cubestor/jfs.",
			total, s3lvolRemovalConfirmEnv)
		return nil
	}
	return fmt.Errorf(
		"CubeS3lvol (backend \"s3\") was removed in v1.0.0, but the database still has %d rows that "+
			"this release cannot restore:%s\n"+
			"Delete or migrate these templates/snapshots/pause bindings/sandbox specs to \"cubestor\" or \"jfs\" "+
			"first. If you accept that the listed resources can no longer be restored, set %s=1 to start anyway",
		total, detail.String(), s3lvolRemovalConfirmEnv)
}
