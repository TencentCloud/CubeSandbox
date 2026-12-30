// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestAliasStoreMySQL(t *testing.T) {
	env := newMySQLDockerEnv(t)
	defer env.teardown()
	gormDB := openMigratedMySQLGORM(t, env)
	oldDB := store.db
	store.db = gormDB
	defer func() { store.db = oldDB }()
	runAliasStoreCases(t, gormDB)
}

func TestAliasStorePostgreSQL(t *testing.T) {
	env := newPGDockerEnv(t)
	defer env.teardown()
	gormDB := openMigratedPostgresGORM(t, env)
	oldDB := store.db
	store.db = gormDB
	defer func() { store.db = oldDB }()
	runAliasStoreCases(t, gormDB)
}

func runAliasStoreCases(t *testing.T, db *gorm.DB) {
	t.Helper()
	t.Run("GetByAliasExcludesSnapshots", func(t *testing.T) {
		testGetByAliasExcludesSnapshots(t, db)
	})
	t.Run("NewerBuildTransfersAlias", func(t *testing.T) {
		testNewerBuildTransfersAlias(t, db)
	})
	t.Run("OlderBuildCannotReclaimAlias", func(t *testing.T) {
		testOlderBuildCannotReclaimAlias(t, db)
	})
	t.Run("ConcurrentBuildClaimsConvergeToNewer", func(t *testing.T) {
		testConcurrentBuildClaimsConvergeToNewer(t, db)
	})
	t.Run("UnorderedBuildDoesNotStealAlias", func(t *testing.T) {
		testUnorderedBuildDoesNotStealAlias(t, db)
	})
	t.Run("BuildClaimsAliasFromDeletingHolderWithoutJob", func(t *testing.T) {
		testBuildClaimsAliasFromDeletingHolderWithoutJob(t, db)
	})
	t.Run("BuildClearsDeletingHolderJobAlias", func(t *testing.T) {
		testBuildClearsDeletingHolderJobAlias(t, db)
	})
	t.Run("PublishStatusClaimsTrimmedAlias", func(t *testing.T) {
		testPublishStatusClaimsTrimmedAlias(t, db)
	})
	t.Run("SetAliasSyncsCreateRedoLeavesOthers", func(t *testing.T) {
		testSetAliasSyncsCreateRedoLeavesOthers(t, db)
	})
	t.Run("SetAliasSyncFailureRollsBackDisplayName", func(t *testing.T) {
		testSetAliasSyncFailureRollsBackDisplayName(t, db)
	})
	t.Run("OperatorClaimRejectsNonReadyTarget", func(t *testing.T) {
		testOperatorClaimRejectsNonReadyTarget(t, db)
	})
	t.Run("SetTemplateAliasIdempotentReclaim", func(t *testing.T) {
		testSetTemplateAliasIdempotentReclaim(t, db)
	})
	t.Run("AliasNoopKeepsCaches", func(t *testing.T) {
		testAliasNoopKeepsCaches(t, db)
	})
	t.Run("PublishStatusSemanticChanges", func(t *testing.T) {
		testPublishStatusSemanticChanges(t, db)
	})
	t.Run("PublishRetryEndsWithoutChanges", func(t *testing.T) {
		testPublishRetryEndsWithoutChanges(t, db)
	})
	t.Run("ClearAliasSyncsCreateRedoLeavesCommit", func(t *testing.T) {
		testClearAliasSyncsCreateRedoLeavesCommit(t, db)
	})
	t.Run("SetAliasInvalidatesQueryCaches", func(t *testing.T) {
		testSetAliasInvalidatesQueryCaches(t, db)
	})
	t.Run("SetAliasTransferInvalidatesBothQueryCaches", func(t *testing.T) {
		testSetAliasTransferInvalidatesBothQueryCaches(t, db)
	})
	t.Run("SetAliasTransferFromDeletingHolderInvalidatesBothQueryCaches", func(t *testing.T) {
		testSetAliasTransferFromDeletingHolderInvalidatesBothQueryCaches(t, db)
	})
	t.Run("SetAliasTransferUsesCurrentHolder", func(t *testing.T) {
		testSetAliasTransferUsesCurrentHolder(t, db, false)
	})
	t.Run("SetAliasTransferCurrentHolderSyncFailureRollsBack", func(t *testing.T) {
		testSetAliasTransferUsesCurrentHolder(t, db, true)
	})
	t.Run("SetAliasLocksHolderUntilCommit", func(t *testing.T) {
		testSetAliasLocksHolderUntilCommit(t, db)
	})
	t.Run("PublishCreateFailedLocksDefinitionAndJob", func(t *testing.T) {
		testPublishCreateFailedLocksDefinitionAndJob(t, db)
	})
	t.Run("ClaimAliasDoesNotReleaseConcurrentHolder", func(t *testing.T) {
		testClaimAliasDoesNotReleaseConcurrentHolder(t, db)
	})
	t.Run("PublishStatusTransferInvalidatesBothQueryCaches", func(t *testing.T) {
		testPublishStatusTransferInvalidatesBothQueryCaches(t, db)
	})
	t.Run("PublishStatusClaimFailureInvalidatesQueryCaches", func(t *testing.T) {
		testPublishStatusClaimFailureInvalidatesQueryCaches(t, db)
	})
}

func aliasCaseSuffix() string {
	return fmt.Sprintf("%d", time.Now().UnixNano())
}

func insertTemplate(t *testing.T, db *gorm.DB, templateID, status, displayName string) {
	t.Helper()
	require.NoError(t, db.Create(&models.TemplateDefinition{
		TemplateID:  templateID,
		Kind:        TemplateKindTemplate,
		Status:      status,
		DisplayName: displayName,
		RequestJSON: "{}",
	}).Error)
}

func insertReadyTemplate(t *testing.T, db *gorm.DB, templateID, displayName string) {
	t.Helper()
	insertTemplate(t, db, templateID, StatusReady, displayName)
}

func insertImageJob(t *testing.T, db *gorm.DB, job *models.TemplateImageJob) {
	t.Helper()
	require.NoError(t, db.Create(job).Error)
}

func cleanupTemplatesAndJobs(t *testing.T, db *gorm.DB, templateIDs, jobIDs []string) {
	t.Helper()
	t.Cleanup(func() {
		if len(jobIDs) > 0 {
			db.Unscoped().Where("job_id IN ?", jobIDs).Delete(&models.TemplateImageJob{})
		}
		if len(templateIDs) > 0 {
			db.Unscoped().Where("template_id IN ?", templateIDs).Delete(&models.TemplateDefinition{})
		}
	})
}

func testGetByAliasExcludesSnapshots(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	tplID := "tpl-test-" + suf
	snapID := "snap-test-" + suf
	tplAlias := "alias-tpl-" + suf
	snapAlias := "alias-snap-" + suf

	require.NoError(t, db.Create(&models.TemplateDefinition{
		TemplateID:  tplID,
		Kind:        TemplateKindTemplate,
		DisplayName: tplAlias,
		Status:      StatusReady,
		RequestJSON: "{}",
	}).Error)
	require.NoError(t, db.Create(&models.TemplateDefinition{
		TemplateID:  snapID,
		Kind:        TemplateKindSnapshot,
		DisplayName: snapAlias,
		Status:      StatusReady,
		RequestJSON: "{}",
	}).Error)
	cleanupTemplatesAndJobs(t, db, []string{tplID, snapID}, nil)

	got, err := GetTemplateByAlias(context.Background(), tplAlias)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, tplID, got.TemplateID)
	assert.Equal(t, TemplateKindTemplate, got.Kind)

	_, err = GetTemplateByAlias(context.Background(), snapAlias)
	assert.True(t, errors.Is(err, ErrTemplateNotFound),
		"a snapshot's alias must NOT resolve; got err=%v", err)
}

func insertCreateJob(t *testing.T, db *gorm.DB, templateID, jobID, alias string) {
	t.Helper()
	insertImageJob(t, db, &models.TemplateImageJob{
		JobID:       jobID,
		TemplateID:  templateID,
		RequestID:   "req-" + jobID,
		Operation:   JobOperationCreate,
		Status:      JobStatusReady,
		RequestJSON: `{"alias":"` + alias + `"}`,
	})
}

func testNewerBuildTransfersAlias(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	oldTemplateID := "tpl-ordered-old-" + suf
	newTemplateID := "tpl-ordered-new-" + suf
	oldJobID := "job-ordered-old-" + suf
	newJobID := "job-ordered-new-" + suf
	alias := "alias-ordered-" + suf
	insertReadyTemplate(t, db, oldTemplateID, alias)
	insertTemplate(t, db, newTemplateID, StatusPending, "")
	insertCreateJob(t, db, oldTemplateID, oldJobID, alias)
	insertImageJob(t, db, &models.TemplateImageJob{
		JobID:       newJobID,
		TemplateID:  newTemplateID,
		RequestID:   "req-" + newJobID,
		Operation:   JobOperationCreate,
		Status:      JobStatusRunning,
		RequestJSON: `{"alias":"` + alias + `"}`,
	})
	cleanupTemplatesAndJobs(t, db, []string{oldTemplateID, newTemplateID}, []string{oldJobID, newJobID})

	displayName, warning, err := publishTemplateStatusWithAlias(
		context.Background(), newTemplateID, newJobID, StatusReady, "",
	)
	require.NoError(t, err)
	assert.Empty(t, warning)
	assert.Equal(t, alias, displayName)

	holder, err := GetTemplateByAlias(context.Background(), alias)
	require.NoError(t, err)
	assert.Equal(t, newTemplateID, holder.TemplateID)
	oldDef, err := GetDefinition(context.Background(), oldTemplateID)
	require.NoError(t, err)
	assert.Empty(t, oldDef.DisplayName)
	newDef, err := GetDefinition(context.Background(), newTemplateID)
	require.NoError(t, err)
	assert.Equal(t, StatusReady, newDef.Status)
	assert.Equal(t, alias, newDef.DisplayName)
	var oldJob models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", oldJobID).First(&oldJob).Error)
	assert.Empty(t, aliasFromRequestJSON(oldJob.RequestJSON))
}

func testOlderBuildCannotReclaimAlias(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	oldTemplateID := "tpl-late-old-" + suf
	newTemplateID := "tpl-late-new-" + suf
	oldJobID := "job-late-old-" + suf
	newJobID := "job-late-new-" + suf
	alias := "alias-late-" + suf
	insertReadyTemplate(t, db, oldTemplateID, "")
	insertCreateJob(t, db, oldTemplateID, oldJobID, alias)
	insertReadyTemplate(t, db, newTemplateID, alias)
	insertCreateJob(t, db, newTemplateID, newJobID, alias)
	cleanupTemplatesAndJobs(t, db, []string{oldTemplateID, newTemplateID}, []string{oldJobID, newJobID})

	displayName, warning, err := publishTemplateStatusWithAlias(
		context.Background(), oldTemplateID, oldJobID, StatusReady, "",
	)
	require.NoError(t, err)
	assert.Empty(t, warning)
	assert.Empty(t, displayName)

	holder, err := GetTemplateByAlias(context.Background(), alias)
	require.NoError(t, err)
	assert.Equal(t, newTemplateID, holder.TemplateID)
}

func testConcurrentBuildClaimsConvergeToNewer(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	oldTemplateID := "tpl-concurrent-old-" + suf
	newTemplateID := "tpl-concurrent-new-" + suf
	oldJobID := "job-concurrent-old-" + suf
	newJobID := "job-concurrent-new-" + suf
	alias := "alias-concurrent-ordered-" + suf
	insertReadyTemplate(t, db, oldTemplateID, "")
	insertReadyTemplate(t, db, newTemplateID, "")
	insertCreateJob(t, db, oldTemplateID, oldJobID, alias)
	insertCreateJob(t, db, newTemplateID, newJobID, alias)
	cleanupTemplatesAndJobs(t, db, []string{oldTemplateID, newTemplateID}, []string{oldJobID, newJobID})

	errCh := make(chan error, 2)
	go func() {
		_, _, err := publishTemplateStatusWithAlias(context.Background(), oldTemplateID, oldJobID, StatusReady, "")
		errCh <- err
	}()
	go func() {
		_, _, err := publishTemplateStatusWithAlias(context.Background(), newTemplateID, newJobID, StatusReady, "")
		errCh <- err
	}()
	require.NoError(t, <-errCh)
	require.NoError(t, <-errCh)

	holder, err := GetTemplateByAlias(context.Background(), alias)
	require.NoError(t, err)
	assert.Equal(t, newTemplateID, holder.TemplateID)
}

func testUnorderedBuildDoesNotStealAlias(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	holderID := "tpl-unordered-holder-" + suf
	claimantID := "tpl-unordered-claimant-" + suf
	claimantJobID := "job-unordered-claimant-" + suf
	alias := "alias-unordered-" + suf
	insertReadyTemplate(t, db, holderID, alias)
	insertTemplate(t, db, claimantID, StatusPending, "")
	insertCreateJob(t, db, claimantID, claimantJobID, alias)
	cleanupTemplatesAndJobs(t, db, []string{holderID, claimantID}, []string{claimantJobID})

	displayName, warning, err := publishTemplateStatusWithAlias(
		context.Background(), claimantID, claimantJobID, StatusReady, "",
	)
	require.NoError(t, err)
	assert.Contains(t, warning, "has no CREATE/REDO job metadata")
	assert.Empty(t, displayName)

	holder, err := GetTemplateByAlias(context.Background(), alias)
	require.NoError(t, err)
	assert.Equal(t, holderID, holder.TemplateID)
}

func testBuildClaimsAliasFromDeletingHolderWithoutJob(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	holderID := "tpl-deleting-holder-" + suf
	claimantID := "tpl-deleting-claimant-" + suf
	claimantJobID := "job-deleting-claimant-" + suf
	alias := "alias-deleting-holder-" + suf
	insertTemplate(t, db, holderID, StatusDeleting, alias)
	insertTemplate(t, db, claimantID, StatusPending, "")
	insertCreateJob(t, db, claimantID, claimantJobID, alias)
	cleanupTemplatesAndJobs(t, db, []string{holderID, claimantID}, []string{claimantJobID})

	displayName, warning, err := publishTemplateStatusWithAlias(
		context.Background(), claimantID, claimantJobID, StatusReady, "",
	)
	require.NoError(t, err)
	assert.Empty(t, warning)
	assert.Equal(t, alias, displayName)

	holder, err := GetTemplateByAlias(context.Background(), alias)
	require.NoError(t, err)
	assert.Equal(t, claimantID, holder.TemplateID)
	deletingDef, err := GetDefinition(context.Background(), holderID)
	require.NoError(t, err)
	assert.Empty(t, deletingDef.DisplayName)
}

func testBuildClearsDeletingHolderJobAlias(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	holderID := "tpl-deleting-job-holder-" + suf
	claimantID := "tpl-deleting-job-claimant-" + suf
	holderJobID := "job-deleting-holder-" + suf
	claimantJobID := "job-deleting-job-claimant-" + suf
	alias := "alias-deleting-job-holder-" + suf
	insertTemplate(t, db, holderID, StatusDeleting, alias)
	insertTemplate(t, db, claimantID, StatusPending, "")
	insertCreateJob(t, db, holderID, holderJobID, alias)
	insertCreateJob(t, db, claimantID, claimantJobID, alias)
	cleanupTemplatesAndJobs(t, db, []string{holderID, claimantID}, []string{holderJobID, claimantJobID})

	displayName, warning, err := publishTemplateStatusWithAlias(
		context.Background(), claimantID, claimantJobID, StatusReady, "",
	)
	require.NoError(t, err)
	assert.Empty(t, warning)
	assert.Equal(t, alias, displayName)

	var holderJob models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", holderJobID).First(&holderJob).Error)
	assert.Empty(t, aliasFromRequestJSON(holderJob.RequestJSON))
}

func testPublishStatusClaimsTrimmedAlias(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	templateID := "tpl-publish-" + suf
	jobID := "job-publish-" + suf
	alias := "alias-publish-" + suf
	insertTemplate(t, db, templateID, StatusPending, "")
	insertImageJob(t, db, &models.TemplateImageJob{
		JobID:       jobID,
		TemplateID:  templateID,
		RequestID:   "req-" + jobID,
		Operation:   JobOperationCreate,
		Status:      JobStatusRunning,
		RequestJSON: `{"alias":"  ` + alias + `  "}`,
	})
	cleanupTemplatesAndJobs(t, db, []string{templateID}, []string{jobID})

	displayName, warning, err := publishTemplateStatusWithAlias(
		context.Background(), templateID, jobID, StatusReady, "",
	)
	require.NoError(t, err)
	assert.Empty(t, warning)
	assert.Equal(t, alias, displayName)

	def, err := GetDefinition(context.Background(), templateID)
	require.NoError(t, err)
	assert.Equal(t, StatusReady, def.Status)
	assert.Equal(t, alias, def.DisplayName)

	holder, err := GetTemplateByAlias(context.Background(), alias)
	require.NoError(t, err)
	assert.Equal(t, templateID, holder.TemplateID)
}

func testSetAliasSyncsCreateRedoLeavesOthers(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	tplID := "tpl-json-" + suf
	alias := "alias-json-" + suf
	insertReadyTemplate(t, db, tplID, "")

	commitJSON := `{"request_id":"req-` + suf + `","cpu":"1"}`
	legacyJSON := `{"alias":"old","legacy":true}`
	snapJSON := `{"alias":"old","snapshot":true}`
	createJSON := `{"alias":"old","source_image_ref":"img"}`
	redoJSON := `{"alias":"old","source_image_ref":"img","redo":true}`

	jobs := []*models.TemplateImageJob{
		{JobID: "job-commit-" + suf, TemplateID: tplID, RequestID: "req-commit-" + suf, Operation: JobOperationCommit, Status: JobStatusReady, RequestJSON: commitJSON},
		{JobID: "job-legacy-" + suf, TemplateID: tplID, RequestID: "req-legacy-" + suf, Operation: JobOperationLegacy, Status: JobStatusReady, RequestJSON: legacyJSON},
		{JobID: "job-snap-" + suf, TemplateID: tplID, RequestID: "req-snap-" + suf, Operation: JobOperationSnapshotCreate, Status: JobStatusReady, RequestJSON: snapJSON},
		{JobID: "job-create-" + suf, TemplateID: tplID, RequestID: "req-create-" + suf, Operation: JobOperationCreate, Status: JobStatusReady, RequestJSON: createJSON},
		{JobID: "job-redo-" + suf, TemplateID: tplID, RequestID: "req-redo-" + suf, Operation: JobOperationRedo, Status: JobStatusReady, RequestJSON: redoJSON},
	}
	jobIDs := make([]string, 0, len(jobs))
	for i, job := range jobs {
		job.AttemptNo = int32(i + 1)
		insertImageJob(t, db, job)
		jobIDs = append(jobIDs, job.JobID)
	}
	cleanupTemplatesAndJobs(t, db, []string{tplID}, jobIDs)

	require.NoError(t, SetTemplateAlias(context.Background(), tplID, alias))

	loadJob := func(id string) models.TemplateImageJob {
		t.Helper()
		var job models.TemplateImageJob
		require.NoError(t, db.Where("job_id = ?", id).First(&job).Error)
		return job
	}
	assert.Equal(t, commitJSON, loadJob("job-commit-"+suf).RequestJSON, "COMMIT RequestJSON must be byte-identical")
	assert.Equal(t, legacyJSON, loadJob("job-legacy-"+suf).RequestJSON, "LEGACY RequestJSON must be byte-identical")
	assert.Equal(t, snapJSON, loadJob("job-snap-"+suf).RequestJSON, "SNAPSHOT_CREATE RequestJSON must be byte-identical")
	assert.Contains(t, loadJob("job-create-"+suf).RequestJSON, `"alias":"`+alias+`"`)
	assert.Contains(t, loadJob("job-redo-"+suf).RequestJSON, `"alias":"`+alias+`"`)

	def, err := GetDefinition(context.Background(), tplID)
	require.NoError(t, err)
	assert.Equal(t, alias, def.DisplayName)
}

func testSetAliasSyncFailureRollsBackDisplayName(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	tplID := "tpl-rollback-" + suf
	alias := "alias-rollback-" + suf
	jobID := "job-badjson-" + suf
	insertReadyTemplate(t, db, tplID, "")
	insertImageJob(t, db, &models.TemplateImageJob{
		JobID:       jobID,
		TemplateID:  tplID,
		RequestID:   "req-badjson-" + suf,
		Operation:   JobOperationCreate,
		Status:      JobStatusReady,
		RequestJSON: "not-json",
	})
	cleanupTemplatesAndJobs(t, db, []string{tplID}, []string{jobID})
	published := captureAliasInvalidations(t, nil)

	err := SetTemplateAlias(context.Background(), tplID, alias)
	require.Error(t, err)
	assert.Empty(t, published(), "rolled-back writes must not publish")

	def, err := GetDefinition(context.Background(), tplID)
	require.NoError(t, err)
	assert.Empty(t, def.DisplayName, "display_name must roll back when CREATE/REDO JSON sync fails")

	var job models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", jobID).First(&job).Error)
	assert.Equal(t, "not-json", job.RequestJSON)
}

func testOperatorClaimRejectsNonReadyTarget(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	tplID := "tpl-pending-" + suf
	holderID := "tpl-pending-holder-" + suf
	alias := "alias-pending-" + suf
	insertTemplate(t, db, tplID, StatusPending, "")
	insertReadyTemplate(t, db, holderID, alias)
	cleanupTemplatesAndJobs(t, db, []string{tplID, holderID}, nil)

	err := SetTemplateAlias(context.Background(), tplID, alias)
	require.ErrorIs(t, err, ErrTemplateNotReady)
	err = db.Transaction(func(tx *gorm.DB) error {
		displaced, err := claimTemplateAliasTx(tx, tplID, alias)
		assert.Empty(t, displaced)
		return err
	})
	require.ErrorIs(t, err, ErrTemplateNotReady)

	def, err := GetDefinition(context.Background(), tplID)
	require.NoError(t, err)
	assert.Empty(t, def.DisplayName, "non-READY operator claim must not write display_name")
	holder, err := GetDefinition(context.Background(), holderID)
	require.NoError(t, err)
	assert.Equal(t, alias, holder.DisplayName, "failed direct claim must roll back the holder release")
}

func testSetTemplateAliasIdempotentReclaim(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	tplID := "tpl-set-reclaim-" + suf
	alias := "alias-set-reclaim-" + suf
	insertReadyTemplate(t, db, tplID, alias)
	cleanupTemplatesAndJobs(t, db, []string{tplID}, nil)
	published := captureAliasInvalidations(t, nil)

	require.NoError(t, SetTemplateAlias(context.Background(), tplID, alias))
	assert.Empty(t, published())
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		displaced, err := claimTemplateAliasTx(tx, tplID, alias)
		assert.Empty(t, displaced, "idempotent reclaim must not report a displaced holder")
		return err
	}))
	def, err := GetDefinition(context.Background(), tplID)
	require.NoError(t, err)
	assert.Equal(t, alias, def.DisplayName)
}

func testClearAliasSyncsCreateRedoLeavesCommit(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	tplID := "tpl-clear-" + suf
	alias := "alias-clear-" + suf
	insertReadyTemplate(t, db, tplID, alias)

	commitJSON := `{"request_id":"req-clear-` + suf + `","cpu":"1"}`
	createJSON := `{"alias":"` + alias + `","source_image_ref":"img"}`
	redoJSON := `{"alias":"` + alias + `","redo":true}`
	createID := "job-clear-create-" + suf
	redoID := "job-clear-redo-" + suf
	commitID := "job-clear-commit-" + suf
	insertImageJob(t, db, &models.TemplateImageJob{
		JobID: createID, TemplateID: tplID, RequestID: "req-clear-create-" + suf,
		Operation: JobOperationCreate, Status: JobStatusReady, RequestJSON: createJSON, AttemptNo: 1,
	})
	insertImageJob(t, db, &models.TemplateImageJob{
		JobID: redoID, TemplateID: tplID, RequestID: "req-clear-redo-" + suf,
		Operation: JobOperationRedo, Status: JobStatusReady, RequestJSON: redoJSON, AttemptNo: 2,
	})
	insertImageJob(t, db, &models.TemplateImageJob{
		JobID: commitID, TemplateID: tplID, RequestID: "req-clear-commit-" + suf,
		Operation: JobOperationCommit, Status: JobStatusReady, RequestJSON: commitJSON, AttemptNo: 3,
	})
	cleanupTemplatesAndJobs(t, db, []string{tplID}, []string{createID, redoID, commitID})

	require.NoError(t, SetTemplateAlias(context.Background(), tplID, ""))

	def, err := GetDefinition(context.Background(), tplID)
	require.NoError(t, err)
	assert.Empty(t, def.DisplayName)

	loadJob := func(id string) models.TemplateImageJob {
		t.Helper()
		var job models.TemplateImageJob
		require.NoError(t, db.Where("job_id = ?", id).First(&job).Error)
		return job
	}
	assert.NotContains(t, loadJob(createID).RequestJSON, `"alias"`)
	assert.NotContains(t, loadJob(redoID).RequestJSON, `"alias"`)
	assert.Equal(t, commitJSON, loadJob(commitID).RequestJSON, "COMMIT RequestJSON must be byte-identical after clear")
}

func testAliasNoopKeepsCaches(t *testing.T, db *gorm.DB) {
	for _, tc := range []struct {
		name                           string
		clear, locked, repair, badJSON bool
	}{
		{name: "SameAlias"},
		{name: "JobOnlyRepair", repair: true},
		{name: "BadJSONRollback", repair: true, badJSON: true},
		{name: "AlreadyEmptyClear", clear: true, repair: true},
		{name: "AlreadyEmptyLockedClear", clear: true, locked: true, repair: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			suf := aliasCaseSuffix()
			id, alias := "tpl-noop-"+suf, "alias-noop-"+suf
			if tc.clear {
				alias = ""
			}
			insertReadyTemplate(t, db, id, alias)
			payload := `{"alias":"` + alias + `","source_image_ref":"img"}`
			if tc.repair {
				payload = `{"alias":"stale","source_image_ref":"img"}`
			}
			jobs := []models.TemplateImageJob{
				{JobID: "create-" + suf, TemplateID: id, RequestID: "create-" + suf, Operation: JobOperationCreate, Status: JobStatusReady, AttemptNo: 1, RequestJSON: payload},
				{JobID: "redo-" + suf, TemplateID: id, RequestID: "redo-" + suf, Operation: JobOperationRedo, Status: JobStatusReady, AttemptNo: 2, RequestJSON: payload},
			}
			if tc.badJSON {
				jobs[0].RequestJSON = "not-json"
			}
			for i := range jobs {
				insertImageJob(t, db, &jobs[i])
			}
			cleanupTemplatesAndJobs(t, db, []string{id}, []string{jobs[0].JobID, jobs[1].JobID})
			t.Cleanup(func() { invalidateTemplateCaches(id) })
			primeTemplateQueryCaches(id)
			published := captureAliasInvalidations(t, nil)
			mutate := SetTemplateAlias
			if tc.locked {
				mutate = setTemplateAliasLocked
			}
			err := mutate(context.Background(), id, alias)
			if tc.badJSON {
				require.ErrorContains(t, err, jobs[0].JobID)
			} else {
				require.NoError(t, err)
			}
			assert.Empty(t, published())
			requireTemplateQueryCachesHit(t, id)
			def, err := GetDefinition(context.Background(), id)
			require.NoError(t, err)
			assert.Equal(t, alias, def.DisplayName)
			for _, before := range jobs {
				var after models.TemplateImageJob
				require.NoError(t, db.Where("job_id = ?", before.JobID).First(&after).Error)
				if tc.repair && !tc.clear && !tc.badJSON {
					assert.JSONEq(t, `{"alias":"`+alias+`","source_image_ref":"img"}`, after.RequestJSON)
				} else {
					assert.Equal(t, before.RequestJSON, after.RequestJSON)
				}
			}
		})
	}
}

func testPublishStatusSemanticChanges(t *testing.T, db *gorm.DB) {
	for _, tc := range []struct {
		name, mode, beforeStatus, beforeError, status, lastError string
	}{
		{"SelfHolderNoop", "self", StatusReady, "same", StatusReady, "same"},
		{"SelfHolderHistoricalWhitespace", "whitespace", StatusReady, "same", StatusReady, "same"},
		{"StatusOnly", "self", StatusPending, "same", StatusReady, "same"},
		{"LastErrorOnly", "self", StatusReady, "old", StatusReady, ""},
		{"FallbackNoop", "fallback", StatusReady, "same", StatusReady, "same"},
		{"FallbackStatusOnly", "fallback", StatusPending, "same", StatusReady, "same"},
		{"FallbackLastErrorOnly", "fallback", StatusReady, "old", StatusReady, ""},
		{"LosesArbitrationNoop", "loses", StatusReady, "same", StatusReady, "same"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			suf := aliasCaseSuffix()
			id, jobID, alias := "tpl-semantic-"+suf, "job-semantic-"+suf, "alias-semantic-"+suf
			beforeAlias := ""
			if tc.mode == "self" || tc.mode == "whitespace" {
				beforeAlias = alias
				if tc.mode == "whitespace" {
					beforeAlias += " "
				}
			} else if tc.mode == "fallback" {
				alias = strings.Repeat("a", 300)
			}
			insertTemplate(t, db, id, tc.beforeStatus, beforeAlias)
			require.NoError(t, db.Model(&models.TemplateDefinition{}).Where("template_id = ?", id).
				Updates(map[string]any{"last_error": tc.beforeError, "updated_at": time.Unix(1, 0)}).Error)
			insertCreateJob(t, db, id, jobID, alias)
			ids, jobIDs := []string{id}, []string{jobID}
			if tc.mode == "loses" {
				holderID, holderJobID := "holder-"+suf, "holder-job-"+suf
				insertReadyTemplate(t, db, holderID, alias)
				insertCreateJob(t, db, holderID, holderJobID, alias)
				ids, jobIDs = append(ids, holderID), append(jobIDs, holderJobID)
			}
			cleanupTemplatesAndJobs(t, db, ids, jobIDs)
			t.Cleanup(func() {
				for _, id := range ids {
					invalidateTemplateCaches(id)
				}
			})
			primeTemplateQueryCaches(ids...)
			published := captureAliasInvalidations(t, nil)
			_, warning, err := publishTemplateStatusWithAlias(context.Background(), id, jobID, tc.status, tc.lastError)
			require.NoError(t, err)
			if tc.mode == "fallback" {
				assert.Contains(t, warning, "could not be claimed")
			} else {
				assert.Empty(t, warning)
			}
			def, err := GetDefinition(context.Background(), id)
			require.NoError(t, err)
			assert.Equal(t, tc.status, def.Status)
			assert.Equal(t, tc.lastError, def.LastError)
			assert.True(t, def.UpdatedAt.After(time.Unix(1, 0)), "updated_at changes alone must not publish")
			if tc.mode == "whitespace" {
				assert.Contains(t, []string{beforeAlias, alias}, def.DisplayName)
			} else {
				assert.Equal(t, beforeAlias, def.DisplayName)
			}
			changed := def.DisplayName != beforeAlias || tc.beforeStatus != tc.status || tc.beforeError != tc.lastError
			if changed {
				assert.Equal(t, []string{id}, published())
				requireTemplateQueryCachesMiss(t, id)
			} else {
				assert.Empty(t, published())
				requireTemplateQueryCachesHit(t, ids...)
			}
		})
	}
}

func testPublishRetryEndsWithoutChanges(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	holderID, id, alias := "tpl-retry-holder-"+suf, "tpl-retry-"+suf, "alias-retry-"+suf
	holderJobID, jobID := "job-retry-holder-"+suf, "job-retry-"+suf
	insertReadyTemplate(t, db, holderID, alias)
	insertTemplate(t, db, id, StatusPending, "")
	insertCreateJob(t, db, holderID, holderJobID, alias)
	insertCreateJob(t, db, id, jobID, alias)
	cleanupTemplatesAndJobs(t, db, []string{holderID, id}, []string{holderJobID, jobID})
	t.Cleanup(func() { invalidateTemplateCaches(holderID); invalidateTemplateCaches(id) })
	primeTemplateQueryCaches(holderID, id)
	published := captureAliasInvalidations(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, aliasQueryBarrierContextKey{}, true)
	reached, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	defer release()
	var attempts atomic.Int32
	var injected atomic.Bool
	name := "alias_retry_noop_" + suf
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		_, definition := tx.Statement.Dest.(*models.TemplateDefinition)
		_, locked := tx.Statement.Clauses["FOR"]
		if tx.Statement.Context.Value(aliasQueryBarrierContextKey{}) != true || !definition || !locked ||
			strings.Contains(fmt.Sprint(tx.Statement.Clauses["WHERE"]), "alias_key") {
			return
		}
		if attempts.Add(1) != 2 {
			return
		}
		close(reached)
		select {
		case <-resume:
		case <-ctx.Done():
			tx.AddError(ctx.Err())
		}
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Query().Remove(name)) })
	require.NoError(t, db.Callback().Update().After("gorm:update").Register(name, func(tx *gorm.DB) {
		values, _ := tx.Statement.Dest.(map[string]any)
		if _, metadata := values["last_error"]; !metadata || tx.Error != nil ||
			tx.Statement.Context.Value(aliasQueryBarrierContextKey{}) != true || !injected.CompareAndSwap(false, true) {
			return
		}
		if db.Dialector.Name() == "mysql" {
			tx.AddError(&mysql.MySQLError{Number: 1213, Message: "injected alias rollback"})
		} else {
			tx.AddError(&pgconn.PgError{Code: "40P01", Message: "injected alias rollback"})
		}
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Update().Remove(name)) })
	done := startPausedAliasMutation(t, release, func() error {
		_, _, err := publishTemplateStatusWithAlias(ctx, id, jobID, StatusReady, "")
		return err
	})
	waitForAliasMutationPause(t, ctx, reached, done)
	require.True(t, injected.Load())
	assert.Empty(t, published())
	requireTemplateQueryCachesHit(t, holderID, id)
	for templateID, wantAlias := range map[string]string{holderID: alias, id: ""} {
		def, err := GetDefinition(context.Background(), templateID)
		require.NoError(t, err)
		assert.Equal(t, wantAlias, def.DisplayName, "first transfer must roll back")
	}
	var holderJob models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", holderJobID).First(&holderJob).Error)
	assert.Equal(t, alias, aliasFromRequestJSON(holderJob.RequestJSON))
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.TemplateDefinition{}).Where("template_id = ?", holderID).Update("display_name", "").Error; err != nil {
			return err
		}
		if err := syncCreateRedoImageJobAliasTx(tx, holderID, ""); err != nil {
			return err
		}
		return tx.Model(&models.TemplateDefinition{}).Where("template_id = ?", id).
			Updates(map[string]any{"display_name": alias, "status": StatusReady, "last_error": ""}).Error
	}))
	release()
	require.NoError(t, waitForAliasMutation(t, ctx, done))
	assert.Equal(t, int32(2), attempts.Load())
	assert.Empty(t, published(), "the rolled-back displaced holder must not leak into the no-op retry")
	requireTemplateQueryCachesHit(t, holderID, id)
}

func captureAliasInvalidations(t *testing.T, observe func(string)) func() []string {
	t.Helper()
	oldPublish := publishTemplateCacheInvalidated
	var mu sync.Mutex
	var ids []string
	publishTemplateCacheInvalidated = func(_ context.Context, id string) {
		mu.Lock()
		defer mu.Unlock()
		ids = append(ids, id)
		if observe != nil {
			observe(id)
		}
	}
	t.Cleanup(func() { publishTemplateCacheInvalidated = oldPublish })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), ids...)
	}
}

func primeTemplateQueryCaches(templateIDs ...string) {
	infos := make([]TemplateInfo, 0, len(templateIDs))
	for _, templateID := range templateIDs {
		info := &TemplateInfo{TemplateID: templateID, Status: StatusReady, DisplayName: "cached-alias"}
		setTemplateInfoCache(templateID, info)
		templateDefinitionCache.Set(templateID, &sandboxtypes.CreateCubeSandboxReq{}, time.Minute)
		setTemplateLocalityCache(templateID, []ReplicaStatus{{NodeID: "alias-cache-node", Status: ReplicaStatusReady}})
		setTemplateKindCache(templateID, TemplateKindTemplate)
		templateCommitCompatCache.Set(templateID, templateCommitCompatMeta{committed: true}, time.Minute)
		localcache.RegisterTemplateReplica(templateID, "alias-cache-node", 1)
		infos = append(infos, *info)
	}
	setTemplateListCache(infos)
}

func requireTemplateQueryCachesHit(t *testing.T, templateIDs ...string) {
	t.Helper()
	for _, templateID := range templateIDs {
		_, ok := getCachedTemplateInfo(templateID)
		require.Truef(t, ok, "expected info cache hit for %s", templateID)
		_, hit, err := getCachedTemplateRequest(templateID)
		require.NoError(t, err)
		require.Truef(t, hit, "expected request cache hit for %s", templateID)
		_, hit = getCachedTemplateLocality(templateID)
		require.True(t, hit, "locality cache: %s", templateID)
		_, hit = getCachedTemplateKind(templateID)
		require.True(t, hit, "kind cache: %s", templateID)
		_, hit = templateCommitCompatCache.Get(templateID)
		require.True(t, hit, "compat cache: %s", templateID)
		require.NotNil(t, localcache.GetImageStateByNode(templateID, "alias-cache-node"))
	}
	_, ok := getCachedTemplateList()
	require.True(t, ok, "expected list cache hit")
}

func requireTemplateQueryCachesMiss(t *testing.T, templateIDs ...string) {
	t.Helper()
	for _, templateID := range templateIDs {
		_, ok := getCachedTemplateInfo(templateID)
		require.Falsef(t, ok, "expected info cache miss for %s", templateID)
		_, hit, err := getCachedTemplateRequest(templateID)
		require.NoError(t, err)
		require.Falsef(t, hit, "expected request cache miss for %s", templateID)
	}
	_, ok := getCachedTemplateList()
	require.False(t, ok, "expected list cache miss")
}

func testSetAliasInvalidatesQueryCaches(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	tplID := "tpl-cache-set-" + suf
	alias := "alias-cache-set-" + suf
	jobID := "job-cache-set-" + suf
	insertReadyTemplate(t, db, tplID, "")
	insertCreateJob(t, db, tplID, jobID, alias)
	cleanupTemplatesAndJobs(t, db, []string{tplID}, []string{jobID})
	t.Cleanup(func() { invalidateTemplateCaches(tplID) })
	published := captureAliasInvalidations(t, func(string) { requireTemplateQueryCachesMiss(t, tplID) })

	primeTemplateQueryCaches(tplID)
	requireTemplateQueryCachesHit(t, tplID)
	require.NoError(t, SetTemplateAlias(context.Background(), tplID, ""))
	assert.Empty(t, published())
	requireTemplateQueryCachesHit(t, tplID)
	var job models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", jobID).First(&job).Error)
	assert.Equal(t, `{"alias":"`+alias+`"}`, job.RequestJSON, "idempotent clear must preserve job JSON")

	primeTemplateQueryCaches(tplID)
	requireTemplateQueryCachesHit(t, tplID)
	require.NoError(t, SetTemplateAlias(context.Background(), tplID, alias))
	requireTemplateQueryCachesMiss(t, tplID)
	assert.Equal(t, []string{tplID}, published())

	primeTemplateQueryCaches(tplID)
	requireTemplateQueryCachesHit(t, tplID)
	require.NoError(t, SetTemplateAlias(context.Background(), tplID, ""))
	requireTemplateQueryCachesMiss(t, tplID)
	assert.Equal(t, []string{tplID, tplID}, published())
}

func testSetAliasTransferInvalidatesBothQueryCaches(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	oldTemplateID := "tpl-cache-transfer-old-" + suf
	newTemplateID := "tpl-cache-transfer-new-" + suf
	alias := "alias-cache-transfer-" + suf
	insertReadyTemplate(t, db, oldTemplateID, alias)
	insertReadyTemplate(t, db, newTemplateID, "")
	cleanupTemplatesAndJobs(t, db, []string{oldTemplateID, newTemplateID}, nil)
	t.Cleanup(func() {
		invalidateTemplateCaches(oldTemplateID)
		invalidateTemplateCaches(newTemplateID)
	})

	primeTemplateQueryCaches(oldTemplateID, newTemplateID)
	requireTemplateQueryCachesHit(t, oldTemplateID, newTemplateID)
	require.NoError(t, SetTemplateAlias(context.Background(), newTemplateID, alias))
	requireTemplateQueryCachesMiss(t, oldTemplateID, newTemplateID)

	oldDef, err := GetDefinition(context.Background(), oldTemplateID)
	require.NoError(t, err)
	assert.Empty(t, oldDef.DisplayName)
	newDef, err := GetDefinition(context.Background(), newTemplateID)
	require.NoError(t, err)
	assert.Equal(t, alias, newDef.DisplayName)
}

func testSetAliasTransferFromDeletingHolderInvalidatesBothQueryCaches(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	oldTemplateID := "tpl-cache-transfer-deleting-" + suf
	newTemplateID := "tpl-cache-transfer-claimant-" + suf
	oldJobID := "job-cache-transfer-deleting-" + suf
	alias := "alias-cache-transfer-deleting-" + suf
	// A DELETING holder is invisible to the status-filtered alias lookup, but
	// claimTemplateAliasTx still clears it by alias_key. This pins the
	// unfiltered holder resolution: the displaced DELETING holder's caches must
	// be invalidated too, not just the claimant's. The job row additionally pins
	// the behavior change that SetTemplateAlias now rewrites the deleting
	// holder's CREATE/REDO request JSON.
	insertTemplate(t, db, oldTemplateID, StatusDeleting, alias)
	insertReadyTemplate(t, db, newTemplateID, "")
	insertCreateJob(t, db, oldTemplateID, oldJobID, alias)
	cleanupTemplatesAndJobs(t, db, []string{oldTemplateID, newTemplateID}, []string{oldJobID})
	t.Cleanup(func() {
		invalidateTemplateCaches(oldTemplateID)
		invalidateTemplateCaches(newTemplateID)
	})

	primeTemplateQueryCaches(oldTemplateID, newTemplateID)
	requireTemplateQueryCachesHit(t, oldTemplateID, newTemplateID)
	require.NoError(t, SetTemplateAlias(context.Background(), newTemplateID, alias))
	requireTemplateQueryCachesMiss(t, oldTemplateID, newTemplateID)

	oldDef, err := GetDefinition(context.Background(), oldTemplateID)
	require.NoError(t, err)
	assert.Empty(t, oldDef.DisplayName)
	newDef, err := GetDefinition(context.Background(), newTemplateID)
	require.NoError(t, err)
	assert.Equal(t, alias, newDef.DisplayName)

	// With the unfiltered lookup, SetTemplateAlias now also rewrites the
	// deleting holder's CREATE/REDO request JSON (dropping the alias).
	var oldJob models.TemplateImageJob
	require.NoError(t, db.Where("job_id = ?", oldJobID).First(&oldJob).Error)
	assert.Empty(t, aliasFromRequestJSON(oldJob.RequestJSON))
}

type aliasQueryBarrierContextKey struct{}

func pauseAliasMutationQuery(t *testing.T, db *gorm.DB, match func(*gorm.DB) bool, prepare func(*gorm.DB)) (context.Context, <-chan struct{}, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	ctx = context.WithValue(ctx, aliasQueryBarrierContextKey{}, true)
	reached := make(chan struct{})
	resume := make(chan struct{})
	var paused atomic.Bool
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(resume) }) }
	name := "pause_alias_mutation_" + aliasCaseSuffix()
	require.NoError(t, db.Callback().Query().After("gorm:query").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Context.Value(aliasQueryBarrierContextKey{}) != true || !match(tx) || !paused.CompareAndSwap(false, true) {
			return
		}
		if prepare != nil {
			prepare(tx)
		}
		close(reached)
		select {
		case <-resume:
		case <-ctx.Done():
			tx.AddError(ctx.Err())
		}
	}))
	t.Cleanup(func() {
		cancel()
		release()
		require.NoError(t, db.Callback().Query().Remove(name))
	})
	return ctx, reached, release
}

func startPausedAliasMutation(t *testing.T, resume func(), run func() error) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		done <- run()
	}()
	t.Cleanup(func() {
		resume()
		select {
		case <-finished:
		case <-time.After(20 * time.Second):
			t.Error("alias mutation did not finish before cleanup")
		}
	})
	return done
}

func waitForAliasMutationPause(t *testing.T, ctx context.Context, reached <-chan struct{}, done <-chan error) {
	t.Helper()
	select {
	case <-reached:
	case err := <-done:
		t.Fatalf("alias mutation returned before query barrier: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func waitForAliasMutation(t *testing.T, ctx context.Context, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return ctx.Err()
	}
}

func testSetAliasTransferUsesCurrentHolder(t *testing.T, db *gorm.DB, failHolderSync bool) {
	suf := aliasCaseSuffix()
	originalID := "tpl-current-original-" + suf
	holderID := "tpl-current-holder-" + suf
	claimantID := "tpl-current-claimant-" + suf
	alias := "alias-current-holder-" + suf
	originalJobID := "job-current-original-" + suf
	holderJobID := "job-current-holder-" + suf
	claimantJobID := "job-current-claimant-" + suf
	insertReadyTemplate(t, db, originalID, alias)
	insertReadyTemplate(t, db, holderID, "")
	insertReadyTemplate(t, db, claimantID, "")
	insertCreateJob(t, db, originalID, originalJobID, alias)
	insertCreateJob(t, db, holderID, holderJobID, "")
	insertCreateJob(t, db, claimantID, claimantJobID, "")
	jobIDs := []string{originalJobID, holderJobID, claimantJobID}
	for _, id := range []string{holderID, claimantID} {
		insertImageJob(t, db, &models.TemplateImageJob{JobID: "redo-" + id, TemplateID: id, RequestID: "req-redo-" + id,
			Operation: JobOperationRedo, Status: JobStatusReady, RequestJSON: `{"alias":""}`, AttemptNo: 2})
		jobIDs = append(jobIDs, "redo-"+id)
	}
	cleanupTemplatesAndJobs(t, db, []string{originalID, holderID, claimantID}, jobIDs)
	t.Cleanup(func() {
		invalidateTemplateCaches(originalID)
		invalidateTemplateCaches(holderID)
		invalidateTemplateCaches(claimantID)
	})
	var finalTransfer atomic.Bool
	published := captureAliasInvalidations(t, func(string) {
		if !finalTransfer.Load() {
			return
		}
		readCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Independent reads must see committed definitions and both job kinds.
		for id, wantAlias := range map[string]string{holderID: "", claimantID: alias} {
			var def models.TemplateDefinition
			assert.NoError(t, db.WithContext(readCtx).Where("template_id = ?", id).First(&def).Error)
			assert.Equal(t, wantAlias, def.DisplayName, id)
			var jobs []models.TemplateImageJob
			assert.NoError(t, db.WithContext(readCtx).Where("template_id = ?", id).Find(&jobs).Error)
			assert.Len(t, jobs, 2)
			for _, job := range jobs {
				assert.Equal(t, wantAlias, aliasFromRequestJSON(job.RequestJSON), job.JobID)
			}
			_, hit := getCachedTemplateInfo(id)
			assert.False(t, hit, id)
			_, hit, err := getCachedTemplateRequest(id)
			assert.NoError(t, err)
			assert.False(t, hit, id)
		}
		_, hit := getCachedTemplateList()
		assert.False(t, hit)
	})

	ctx, reached, resume := pauseAliasMutationQuery(t, db, func(tx *gorm.DB) bool {
		def, ok := tx.Statement.Dest.(*models.TemplateDefinition)
		_, locked := tx.Statement.Clauses["FOR"]
		return ok && locked && def.TemplateID == claimantID
	}, func(tx *gorm.DB) {
		var snapshot models.TemplateDefinition
		if err := tx.Session(&gorm.Session{NewDB: true}).Where("template_id = ?", originalID).First(&snapshot).Error; err != nil {
			tx.AddError(err)
		} else if snapshot.DisplayName != alias {
			tx.AddError(fmt.Errorf("unexpected initial alias holder: %q", snapshot.DisplayName))
		}
	})
	defer resume()
	done := startPausedAliasMutation(t, resume, func() error {
		return SetTemplateAlias(ctx, claimantID, alias)
	})
	waitForAliasMutationPause(t, ctx, reached, done)
	assert.Empty(t, published(), "an uncommitted mutation must not publish")

	require.NoError(t, SetTemplateAlias(context.Background(), holderID, alias))
	assert.ElementsMatch(t, []string{holderID, originalID}, published())
	if failHolderSync {
		require.NoError(t, db.Model(&models.TemplateImageJob{}).Where("job_id = ?", holderJobID).Update("request_json", "not-json").Error)
	}
	primeTemplateQueryCaches(originalID, holderID, claimantID)
	requireTemplateQueryCachesHit(t, originalID, holderID, claimantID)
	finalTransfer.Store(true)
	resume()
	err := waitForAliasMutation(t, ctx, done)
	if failHolderSync {
		require.ErrorContains(t, err, holderJobID)
		assert.ElementsMatch(t, []string{holderID, originalID}, published(), "rollback must not publish")
		requireTemplateQueryCachesHit(t, originalID, holderID, claimantID)
	} else {
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{holderID, originalID, claimantID, holderID}, published())
		requireTemplateQueryCachesMiss(t, holderID, claimantID)
		_, ok := getCachedTemplateInfo(originalID)
		require.True(t, ok, "the snapshot holder was not displaced by the final transfer")
	}

	for _, templateID := range []string{originalID, holderID, claimantID} {
		def, err := GetDefinition(context.Background(), templateID)
		require.NoError(t, err)
		wantAlias := ""
		if (failHolderSync && templateID == holderID) || (!failHolderSync && templateID == claimantID) {
			wantAlias = alias
		}
		assert.Equal(t, wantAlias, def.DisplayName, templateID)
	}
	for _, jobID := range jobIDs {
		var job models.TemplateImageJob
		require.NoError(t, db.Where("job_id = ?", jobID).First(&job).Error)
		if failHolderSync && jobID == holderJobID {
			assert.Equal(t, "not-json", job.RequestJSON)
			continue
		}
		wantAlias := ""
		if (failHolderSync && job.TemplateID == holderID) || (!failHolderSync && job.TemplateID == claimantID) {
			wantAlias = alias
		}
		assert.Equal(t, wantAlias, aliasFromRequestJSON(job.RequestJSON), jobID)
		if failHolderSync && job.TemplateID == claimantID {
			assert.Equal(t, `{"alias":""}`, job.RequestJSON, "claimant jobs must roll back unchanged")
		}
	}
}

func testSetAliasLocksHolderUntilCommit(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	holderID := "tpl-locked-holder-" + suf
	claimantID := "tpl-locked-claimant-" + suf
	holderJobID := "job-locked-holder-" + suf
	claimantJobID := "job-locked-claimant-" + suf
	alias := "alias-locked-holder-" + suf
	insertReadyTemplate(t, db, holderID, alias)
	insertReadyTemplate(t, db, claimantID, "")
	insertCreateJob(t, db, holderID, holderJobID, alias)
	insertCreateJob(t, db, claimantID, claimantJobID, "")
	cleanupTemplatesAndJobs(t, db, []string{holderID, claimantID}, []string{holderJobID, claimantJobID})
	t.Cleanup(func() {
		invalidateTemplateCaches(holderID)
		invalidateTemplateCaches(claimantID)
	})
	primeTemplateQueryCaches(holderID, claimantID)
	ctx, reached, resume := pauseAliasMutationQuery(t, db, func(tx *gorm.DB) bool {
		_, ok := tx.Statement.Dest.(*models.TemplateDefinition)
		return ok && strings.Contains(tx.Statement.SQL.String(), "alias_key =")
	}, nil)
	defer resume()
	done := startPausedAliasMutation(t, resume, func() error {
		return SetTemplateAlias(ctx, claimantID, alias)
	})
	waitForAliasMutationPause(t, ctx, reached, done)

	requireRowLocked(t, db.WithContext(ctx), &models.TemplateDefinition{TemplateID: holderID})
	requireTemplateQueryCachesHit(t, holderID, claimantID)
	resume()
	require.NoError(t, waitForAliasMutation(t, ctx, done))
	requireTemplateQueryCachesMiss(t, holderID, claimantID)
	for jobID, wantAlias := range map[string]string{holderJobID: "", claimantJobID: alias} {
		var job models.TemplateImageJob
		require.NoError(t, db.Where("job_id = ?", jobID).First(&job).Error)
		assert.Equal(t, wantAlias, aliasFromRequestJSON(job.RequestJSON))
	}
}

func requireRowLocked(t *testing.T, db *gorm.DB, row any) {
	t.Helper()
	err := db.Transaction(func(tx *gorm.DB) error {
		return tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "NOWAIT"}).Where(row).First(row).Error
	})
	if db.Dialector.Name() == "mysql" {
		var lockErr *mysql.MySQLError
		require.ErrorAs(t, err, &lockErr)
		assert.Equal(t, uint16(3572), lockErr.Number)
	} else {
		var lockErr *pgconn.PgError
		require.ErrorAs(t, err, &lockErr)
		assert.Equal(t, "55P03", lockErr.Code)
	}
}

func testPublishCreateFailedLocksDefinitionAndJob(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	templateID, jobID := "tpl-persist-"+suf, "job-persist-"+suf
	cleanupTemplatesAndJobs(t, db, []string{templateID}, []string{jobID})
	insertTemplate(t, db, templateID, StatusPending, "")
	insertImageJob(t, db, &models.TemplateImageJob{
		JobID: jobID, TemplateID: templateID, RequestID: "req-" + jobID,
		Operation: JobOperationCreate, Status: JobStatusRunning, RequestJSON: "{}",
	})

	// Pause after reading the job, before the definition UPDATE can take a lock itself.
	ctx, reached, resume := pauseAliasMutationQuery(t, db, func(tx *gorm.DB) bool {
		job, ok := tx.Statement.Dest.(*models.TemplateImageJob)
		return ok && job.JobID == jobID
	}, nil)
	defer resume()
	done := startPausedAliasMutation(t, resume, func() error {
		_, err := publishCreateFailedIfLatestJob(ctx, templateID, jobID, "sanitized")
		return err
	})
	waitForAliasMutationPause(t, ctx, reached, done)
	requireRowLocked(t, db.WithContext(ctx), &models.TemplateDefinition{TemplateID: templateID})
	requireRowLocked(t, db.WithContext(ctx), &models.TemplateImageJob{JobID: jobID})
	resume()
	require.NoError(t, waitForAliasMutation(t, ctx, done))
	def, err := GetDefinition(ctx, templateID)
	require.NoError(t, err)
	assert.Equal(t, StatusFailed, def.Status)
	assert.Equal(t, "sanitized", def.LastError)
}

func testClaimAliasDoesNotReleaseConcurrentHolder(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	holderID := "tpl-empty-holder-" + suf
	claimantID := "tpl-empty-claimant-" + suf
	holderJobID := "job-empty-holder-" + suf
	claimantJobID := "job-empty-claimant-" + suf
	alias := "alias-empty-holder-" + suf
	insertReadyTemplate(t, db, holderID, "")
	insertReadyTemplate(t, db, claimantID, "")
	insertCreateJob(t, db, holderID, holderJobID, "")
	insertCreateJob(t, db, claimantID, claimantJobID, "")
	cleanupTemplatesAndJobs(t, db, []string{holderID, claimantID}, []string{holderJobID, claimantJobID})
	t.Cleanup(func() {
		invalidateTemplateCaches(holderID)
		invalidateTemplateCaches(claimantID)
	})
	ctx, reached, resume := pauseAliasMutationQuery(t, db, func(tx *gorm.DB) bool {
		return errors.Is(tx.Error, gorm.ErrRecordNotFound) && strings.Contains(tx.Statement.SQL.String(), "alias_key =")
	}, nil)
	defer resume()
	done := startPausedAliasMutation(t, resume, func() error {
		return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if _, err := lockTemplateDefinitionTx(tx, claimantID); err != nil {
				return err
			}
			_, err := claimTemplateAliasTx(tx, claimantID, alias)
			return err
		}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	})
	waitForAliasMutationPause(t, ctx, reached, done)
	require.NoError(t, SetTemplateAlias(context.Background(), holderID, alias))
	primeTemplateQueryCaches(holderID, claimantID)
	resume()
	err := waitForAliasMutation(t, ctx, done)
	require.Error(t, err)
	require.True(t, IsDuplicateAliasError(err), "concurrent alias claim must preserve the HTTP 409 error: %v", err)
	requireTemplateQueryCachesHit(t, holderID, claimantID)
	holder, err := GetTemplateByAlias(context.Background(), alias)
	require.NoError(t, err)
	assert.Equal(t, holderID, holder.TemplateID)
	claimant, err := GetDefinition(context.Background(), claimantID)
	require.NoError(t, err)
	assert.Empty(t, claimant.DisplayName)
	for jobID, wantAlias := range map[string]string{holderJobID: alias, claimantJobID: ""} {
		var job models.TemplateImageJob
		require.NoError(t, db.Where("job_id = ?", jobID).First(&job).Error)
		assert.Equal(t, wantAlias, aliasFromRequestJSON(job.RequestJSON))
	}
}

func testPublishStatusTransferInvalidatesBothQueryCaches(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	oldTemplateID := "tpl-cache-publish-old-" + suf
	newTemplateID := "tpl-cache-publish-new-" + suf
	oldJobID := "job-cache-publish-old-" + suf
	newJobID := "job-cache-publish-new-" + suf
	alias := "alias-cache-publish-" + suf
	insertReadyTemplate(t, db, oldTemplateID, alias)
	insertTemplate(t, db, newTemplateID, StatusPending, "")
	insertCreateJob(t, db, oldTemplateID, oldJobID, alias)
	insertImageJob(t, db, &models.TemplateImageJob{
		JobID:       newJobID,
		TemplateID:  newTemplateID,
		RequestID:   "req-" + newJobID,
		Operation:   JobOperationCreate,
		Status:      JobStatusRunning,
		RequestJSON: `{"alias":"` + alias + `"}`,
	})
	cleanupTemplatesAndJobs(t, db, []string{oldTemplateID, newTemplateID}, []string{oldJobID, newJobID})
	t.Cleanup(func() {
		invalidateTemplateCaches(oldTemplateID)
		invalidateTemplateCaches(newTemplateID)
	})

	published := captureAliasInvalidations(t, func(string) {
		requireTemplateQueryCachesMiss(t, oldTemplateID, newTemplateID)
		readCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for id, wantAlias := range map[string]string{oldTemplateID: "", newTemplateID: alias} {
			var def models.TemplateDefinition
			require.NoError(t, db.WithContext(readCtx).Where("template_id = ?", id).First(&def).Error)
			assert.Equal(t, StatusReady, def.Status)
			assert.Equal(t, wantAlias, def.DisplayName)
		}
	})
	primeTemplateQueryCaches(oldTemplateID, newTemplateID)
	requireTemplateQueryCachesHit(t, oldTemplateID, newTemplateID)
	displayName, warning, err := publishTemplateStatusWithAlias(context.Background(), newTemplateID, newJobID, StatusReady, "")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{newTemplateID, oldTemplateID}, published())
	require.Empty(t, warning)
	require.Equal(t, alias, displayName)
	requireTemplateQueryCachesMiss(t, oldTemplateID, newTemplateID)

	holder, err := GetTemplateByAlias(context.Background(), alias)
	require.NoError(t, err)
	assert.Equal(t, newTemplateID, holder.TemplateID)
	oldDef, err := GetDefinition(context.Background(), oldTemplateID)
	require.NoError(t, err)
	assert.Empty(t, oldDef.DisplayName)
}

func testPublishStatusClaimFailureInvalidatesQueryCaches(t *testing.T, db *gorm.DB) {
	suf := aliasCaseSuffix()
	templateID := "tpl-cache-claim-fail-" + suf
	jobID := "job-cache-claim-fail-" + suf
	// publishTemplateStatusWithAlias does not validate job aliases itself; an
	// over-length value makes the claim fail inside the transaction, forcing
	// the fallback status publish. This exercises its cache invalidation path
	// against both MySQL and PostgreSQL varchar(256) display_name columns.
	alias := strings.Repeat("a", 300)
	insertTemplate(t, db, templateID, StatusPending, "")
	insertImageJob(t, db, &models.TemplateImageJob{
		JobID:       jobID,
		TemplateID:  templateID,
		RequestID:   "req-" + jobID,
		Operation:   JobOperationCreate,
		Status:      JobStatusRunning,
		RequestJSON: `{"alias":"` + alias + `"}`,
	})
	cleanupTemplatesAndJobs(t, db, []string{templateID}, []string{jobID})
	t.Cleanup(func() { invalidateTemplateCaches(templateID) })

	published := captureAliasInvalidations(t, func(string) {
		requireTemplateQueryCachesMiss(t, templateID)
		readCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var def models.TemplateDefinition
		require.NoError(t, db.WithContext(readCtx).Where("template_id = ?", templateID).First(&def).Error)
		assert.Equal(t, StatusReady, def.Status)
		assert.Empty(t, def.DisplayName)
	})
	primeTemplateQueryCaches(templateID)
	requireTemplateQueryCachesHit(t, templateID)
	displayName, warning, err := publishTemplateStatusWithAlias(context.Background(), templateID, jobID, StatusReady, "")
	require.NoError(t, err)
	assert.Equal(t, []string{templateID}, published(), "only the committed fallback may publish")
	assert.Empty(t, displayName)
	assert.Contains(t, warning, "could not be claimed")
	requireTemplateQueryCachesMiss(t, templateID)

	def, err := GetDefinition(context.Background(), templateID)
	require.NoError(t, err)
	assert.Equal(t, StatusReady, def.Status)
	assert.Empty(t, def.DisplayName)
}
