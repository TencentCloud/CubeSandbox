// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package app

import (
	"context"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newGateTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	for _, stmt := range []string{
		"CREATE TABLE " + constants.TemplateDefinitionTableName + " (id INTEGER PRIMARY KEY AUTOINCREMENT, storage_backend TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', deleted_at DATETIME)",
		"CREATE TABLE " + constants.SnapshotTableName + " (id INTEGER PRIMARY KEY AUTOINCREMENT, backend TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', deleted_at DATETIME)",
		"CREATE TABLE " + constants.PauseSnapshotTableName + " (id INTEGER PRIMARY KEY AUTOINCREMENT, backend TEXT NOT NULL DEFAULT '')",
		"CREATE TABLE " + constants.SandboxSpecTableName + " (id INTEGER PRIMARY KEY AUTOINCREMENT, backend TEXT NOT NULL DEFAULT '', deleted_at DATETIME)",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("create table: %v", err)
		}
	}
	return db
}

func TestCheckRemovedS3BackendRowsClean(t *testing.T) {
	t.Setenv(s3lvolRemovalConfirmEnv, "")
	db := newGateTestDB(t)
	if err := checkRemovedS3BackendRows(context.Background(), db); err != nil {
		t.Fatalf("empty database must pass, got %v", err)
	}
}

func TestCheckRemovedS3BackendRowsBlocksEachTable(t *testing.T) {
	cases := []struct {
		table  string
		column string
	}{
		{constants.TemplateDefinitionTableName, "storage_backend"},
		{constants.SnapshotTableName, "backend"},
		{constants.PauseSnapshotTableName, "backend"},
		{constants.SandboxSpecTableName, "backend"},
	}
	for _, tc := range cases {
		t.Run(tc.table, func(t *testing.T) {
			t.Setenv(s3lvolRemovalConfirmEnv, "")
			db := newGateTestDB(t)
			if err := db.Exec("INSERT INTO " + tc.table + " (" + tc.column + ") VALUES ('s3')").Error; err != nil {
				t.Fatalf("insert: %v", err)
			}
			err := checkRemovedS3BackendRows(context.Background(), db)
			if err == nil {
				t.Fatalf("row in %s must block startup", tc.table)
			}
			if !strings.Contains(err.Error(), tc.table) {
				t.Fatalf("error %q does not name %s", err, tc.table)
			}
		})
	}
}

func TestCheckRemovedS3BackendRowsIgnoresSoftDeleted(t *testing.T) {
	t.Setenv(s3lvolRemovalConfirmEnv, "")
	db := newGateTestDB(t)
	for _, tc := range []struct {
		table  string
		column string
	}{
		{constants.TemplateDefinitionTableName, "storage_backend"},
		{constants.SnapshotTableName, "backend"},
		{constants.SandboxSpecTableName, "backend"},
	} {
		stmt := "INSERT INTO " + tc.table + " (" + tc.column + ", deleted_at) VALUES ('s3', CURRENT_TIMESTAMP)"
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("insert soft-deleted row into %s: %v", tc.table, err)
		}
	}
	if err := checkRemovedS3BackendRows(context.Background(), db); err != nil {
		t.Fatalf("soft-deleted rows must not block, got %v", err)
	}
}

func TestCheckRemovedS3BackendRowsIgnoresTombstonedRows(t *testing.T) {
	t.Setenv(s3lvolRemovalConfirmEnv, "")
	db := newGateTestDB(t)
	for _, tc := range []struct {
		table  string
		column string
	}{
		{constants.TemplateDefinitionTableName, "storage_backend"},
		{constants.SnapshotTableName, "backend"},
	} {
		for _, status := range []string{"DELETED", "DELETING"} {
			stmt := "INSERT INTO " + tc.table + " (" + tc.column + ", status) VALUES ('s3', ?)"
			if err := db.Exec(stmt, status).Error; err != nil {
				t.Fatalf("insert %s row into %s: %v", status, tc.table, err)
			}
		}
	}
	if err := checkRemovedS3BackendRows(context.Background(), db); err != nil {
		t.Fatalf("tombstoned rows must not block, got %v", err)
	}

	if err := db.Exec("INSERT INTO " + constants.SnapshotTableName + " (backend, status) VALUES ('s3', 'READY')").Error; err != nil {
		t.Fatalf("insert live row: %v", err)
	}
	if err := checkRemovedS3BackendRows(context.Background(), db); err == nil {
		t.Fatal("a live s3 snapshot must still block")
	}
}

func TestCheckRemovedS3BackendRowsMatchesUpperCase(t *testing.T) {
	t.Setenv(s3lvolRemovalConfirmEnv, "")
	db := newGateTestDB(t)
	if err := db.Exec("INSERT INTO " + constants.SandboxSpecTableName + " (backend) VALUES ('S3')").Error; err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := checkRemovedS3BackendRows(context.Background(), db); err == nil {
		t.Fatal("upper-case S3 must be detected")
	}
}

func TestCheckRemovedS3BackendRowsConfirmEnvAllowsStartup(t *testing.T) {
	t.Setenv(s3lvolRemovalConfirmEnv, "1")
	db := newGateTestDB(t)
	if err := db.Exec("INSERT INTO " + constants.SandboxSpecTableName + " (backend) VALUES ('s3')").Error; err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := checkRemovedS3BackendRows(context.Background(), db); err != nil {
		t.Fatalf("%s=1 must allow startup, got %v", s3lvolRemovalConfirmEnv, err)
	}
}

func TestCheckRemovedS3BackendRowsPropagatesQueryError(t *testing.T) {
	t.Setenv(s3lvolRemovalConfirmEnv, "")
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := checkRemovedS3BackendRows(context.Background(), db); err == nil {
		t.Fatal("missing tables must surface the query error")
	}
}
