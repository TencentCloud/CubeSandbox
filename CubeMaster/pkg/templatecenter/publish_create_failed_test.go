// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newPublishCreateFailedTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	old := store.db
	store.db = db
	t.Cleanup(func() {
		store.db = old
		require.NoError(t, pool.Close())
	})
	require.NoError(t, db.AutoMigrate(&models.TemplateDefinition{}, &models.TemplateImageJob{}, &models.TemplateReplica{}))
	return db
}

func TestPublishCreateFailedIfLatestJob(t *testing.T) {
	const templateID = "tpl-persist"
	for _, tc := range []struct {
		name, definition, operation, jobStatus, newerOperation string
		wantPublished                                          bool
	}{
		{"running create", StatusPending, JobOperationCreate, JobStatusRunning, "", true},
		{"swept create", StatusPending, JobOperationCreate, JobStatusFailed, "", true},
		{"unrelated newer job", StatusPending, JobOperationCreate, JobStatusRunning, JobOperationCommit, true},
		{"newer create", StatusPending, JobOperationCreate, JobStatusBuilt, JobOperationCreate, false},
		{"newer redo", StatusPending, JobOperationCreate, JobStatusFailed, JobOperationRedo, false},
		{"job removed", StatusPending, "", "", "", false},
		{"redo", StatusPending, JobOperationRedo, JobStatusRunning, "", false},
		{"successful job", StatusPending, JobOperationCreate, JobStatusReady, "", false},
		{"ready definition", StatusReady, JobOperationCreate, JobStatusRunning, "", false},
		{"partially ready", StatusPartiallyReady, JobOperationCreate, JobStatusRunning, "", false},
		{"already failed", StatusFailed, JobOperationCreate, JobStatusFailed, "", false},
		{"deleting", StatusDeleting, JobOperationCreate, JobStatusRunning, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newPublishCreateFailedTestDB(t)
			insertTemplate(t, db, templateID, tc.definition, "")
			if tc.operation != "" {
				insertImageJob(t, db, &models.TemplateImageJob{
					TemplateID: templateID, JobID: "job-old", Operation: tc.operation, Status: tc.jobStatus, AttemptNo: 3,
				})
			}
			if tc.newerOperation != "" {
				// A re-created template can restart its attempt counter. Row ID wins.
				insertImageJob(t, db, &models.TemplateImageJob{
					TemplateID: templateID, JobID: "job-new", Operation: tc.newerOperation, Status: JobStatusRunning, AttemptNo: 1,
				})
			}
			primeTemplateQueryCaches(templateID)
			t.Cleanup(func() { invalidateTemplateCaches(templateID) })
			invalidations := captureAliasInvalidations(t, nil)

			published, err := publishCreateFailedIfLatestJob(t.Context(), templateID, "job-old", "sanitized")
			require.NoError(t, err)
			require.Equal(t, tc.wantPublished, published)
			def, err := GetDefinition(t.Context(), templateID)
			require.NoError(t, err)
			if tc.wantPublished {
				require.Equal(t, StatusFailed, def.Status)
				require.Equal(t, "sanitized", def.LastError)
				requireTemplateQueryCachesMiss(t, templateID)
				require.Equal(t, []string{templateID}, invalidations())
			} else {
				require.Equal(t, tc.definition, def.Status)
				require.Empty(t, def.LastError)
				requireTemplateQueryCachesHit(t, templateID)
				require.Empty(t, invalidations())
			}
		})
	}
}

func TestPublishCreateFailedIfLatestJobMissingDefinition(t *testing.T) {
	newPublishCreateFailedTestDB(t)
	published, err := publishCreateFailedIfLatestJob(t.Context(), "tpl-gone", "job-old", "sanitized")
	require.ErrorIs(t, err, ErrTemplateNotFound)
	require.False(t, published)
}

func TestPublishCreateFailedIfLatestJobWithoutStore(t *testing.T) {
	old := store.db
	store.db = nil
	t.Cleanup(func() { store.db = old })

	published, err := publishCreateFailedIfLatestJob(t.Context(), "tpl-1", "job-1", "sanitized")
	require.ErrorIs(t, err, ErrTemplateStoreNotInitialized)
	require.False(t, published)
}
