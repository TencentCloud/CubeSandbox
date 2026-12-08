// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package reconcile

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"gorm.io/gorm"
)

type jobRow struct {
	JobID        string    `gorm:"column:job_id"`
	Status       string    `gorm:"column:status"`
	Progress     int32     `gorm:"column:progress"`
	ErrorMessage string    `gorm:"column:error_message"`
	UpdatedAt    time.Time `gorm:"column:updated_at"`
}

func newJobTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	env := newMySQLDockerEnv(t)
	db := openMySQLGORM(t, env)
	if err := db.AutoMigrate(&models.TemplateImageJob{}); err != nil {
		t.Fatalf("AutoMigrate TemplateImageJob: %v", err)
	}
	resetJobTable(t, db)
	return db
}

// TestFailStaleJobsMySQL pins the sweep policy: per-(status, phase) staleness
// thresholds, terminal states left untouched, and the terminal fields written
// to the rows that are actually failed.
func TestFailStaleJobsMySQL(t *testing.T) {
	db := newJobTestDB(t)

	now := time.Now()
	cases := []struct {
		jobID      string
		status     string
		phase      string
		age        time.Duration
		wantErrSub string // empty means the sweep must leave the row untouched
	}{
		{"pending-stale", templatecenter.JobStatusPending, "", 20 * time.Minute, "never picked up"},
		{"pending-fresh", templatecenter.JobStatusPending, "", 2 * time.Minute, ""},
		{"pull-stale", templatecenter.JobStatusRunning, templatecenter.JobPhasePulling, 45 * time.Minute, "image pull stalled"},
		// Older than the PENDING cutoff but younger than the PULLING one: proves
		// the per-phase threshold is applied, not the scan cutoff.
		{"pull-young", templatecenter.JobStatusRunning, templatecenter.JobPhasePulling, 15 * time.Minute, ""},
		{"build-stale", templatecenter.JobStatusRunning, templatecenter.JobPhaseBuildingExt4, 75 * time.Minute, "BUILDING_EXT4"},
		{"build-young", templatecenter.JobStatusRunning, templatecenter.JobPhaseBuildingExt4, 45 * time.Minute, ""},
		{"built-old", templatecenter.JobStatusBuilt, "", 3 * time.Hour, ""},
		{"failed-old", templatecenter.JobStatusFailed, "", 3 * time.Hour, ""},
	}
	for _, tc := range cases {
		if err := db.Create(&models.TemplateImageJob{
			Model:        gorm.Model{UpdatedAt: now.Add(-tc.age)},
			JobID:        tc.jobID,
			TemplateID:   "tpl-" + tc.jobID,
			Status:       tc.status,
			Phase:        tc.phase,
			Progress:     33,
			ErrorMessage: "seeded",
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	r := &Reconciler{
		db:                db,
		pendingStaleAfter: 10 * time.Minute,
		pullingStaleAfter: 30 * time.Minute,
		runningStaleAfter: time.Hour,
	}
	if err := r.failStaleJobs(context.Background()); err != nil {
		t.Fatalf("failStaleJobs: %v", err)
	}

	rows := loadJobs(t, db)
	for _, tc := range cases {
		row, ok := rows[tc.jobID]
		if !ok {
			t.Fatalf("job %s disappeared", tc.jobID)
		}
		if tc.wantErrSub == "" {
			if row.Status != tc.status || row.Progress != 33 || row.ErrorMessage != "seeded" {
				t.Errorf("job %s was written by the sweep: status=%q progress=%d error=%q",
					tc.jobID, row.Status, row.Progress, row.ErrorMessage)
			}
			continue
		}
		if row.Status != templatecenter.JobStatusFailed || row.Progress != 100 {
			t.Errorf("job %s status=%q progress=%d, want FAILED/100", tc.jobID, row.Status, row.Progress)
		}
		if !strings.Contains(row.ErrorMessage, tc.wantErrSub) {
			t.Errorf("job %s error_message = %q, want it to mention %q", tc.jobID, row.ErrorMessage, tc.wantErrSub)
		}
		if !row.UpdatedAt.After(now) {
			t.Errorf("job %s updated_at = %v, want it refreshed past %v", tc.jobID, row.UpdatedAt, now)
		}
	}
}

// TestFailStaleJobsGuardedWriteMySQL covers both halves of the guard-write
// predicate: a job that converges to a terminal state between the scan and the
// UPDATE, and a live job that reports progress (refreshing updated_at while
// staying RUNNING) between the two. Neither may be overwritten — the
// RowsAffected==0 skip path.
func TestFailStaleJobsGuardedWriteMySQL(t *testing.T) {
	db := newJobTestDB(t)
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db.DB: %v", err)
	}

	cases := []struct {
		name       string
		jobID      string
		status     string
		phase      string
		age        time.Duration
		mutateSQL  string
		wantStatus string
	}{
		{
			// Status predicate: a builder finished the job while the sweep was
			// deciding, leaving updated_at alone.
			name:       "converged to a terminal state",
			jobID:      "job-converged",
			status:     templatecenter.JobStatusPending,
			age:        20 * time.Minute,
			mutateSQL:  "UPDATE " + constants.TemplateImageJobTableName + " SET status = '" + templatecenter.JobStatusBuilt + "' WHERE job_id = ?",
			wantStatus: templatecenter.JobStatusBuilt,
		},
		{
			// updated_at predicate: a progress report refreshed liveness while
			// status stayed RUNNING.
			name:       "progress reported",
			jobID:      "job-progressed",
			status:     templatecenter.JobStatusRunning,
			phase:      templatecenter.JobPhasePulling,
			age:        45 * time.Minute,
			mutateSQL:  "UPDATE " + constants.TemplateImageJobTableName + " SET updated_at = NOW(3) WHERE job_id = ?",
			wantStatus: templatecenter.JobStatusRunning,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetJobTable(t, db)
			if err := db.Create(&models.TemplateImageJob{
				Model:        gorm.Model{UpdatedAt: time.Now().Add(-tc.age)},
				JobID:        tc.jobID,
				TemplateID:   "tpl-" + tc.jobID,
				Status:       tc.status,
				Phase:        tc.phase,
				Progress:     33,
				ErrorMessage: "seeded",
			}).Error; err != nil {
				t.Fatal(err)
			}

			// Mutate the row right before the sweep's guarded UPDATE, exactly as
			// a concurrent builder or progress reporter would.
			var fired atomic.Bool
			const cbName = "test:mutate_before_sweep_update"
			if err := db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
				if tx.Statement.Table != constants.TemplateImageJobTableName || !fired.CompareAndSwap(false, true) {
					return
				}
				if _, err := sqlDB.Exec(tc.mutateSQL, tc.jobID); err != nil {
					tx.AddError(err)
				}
			}); err != nil {
				t.Fatalf("register callback: %v", err)
			}
			defer func() { _ = db.Callback().Update().Remove(cbName) }()

			r := &Reconciler{
				db:                db,
				pendingStaleAfter: 10 * time.Minute,
				pullingStaleAfter: 30 * time.Minute,
				runningStaleAfter: time.Hour,
			}
			if err := r.failStaleJobs(context.Background()); err != nil {
				t.Fatalf("failStaleJobs: %v", err)
			}
			if !fired.Load() {
				t.Fatal("update callback never fired; the guard path was not exercised")
			}

			row, ok := loadJobs(t, db)[tc.jobID]
			if !ok {
				t.Fatalf("job %s disappeared", tc.jobID)
			}
			if row.Status != tc.wantStatus {
				t.Errorf("status = %q, want %q (the guarded UPDATE must not overwrite a live job)",
					row.Status, tc.wantStatus)
			}
			if row.Progress != 33 || row.ErrorMessage != "seeded" {
				t.Errorf("job was written by the sweep: progress=%d error=%q", row.Progress, row.ErrorMessage)
			}
		})
	}
}

func resetJobTable(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Exec("DELETE FROM " + constants.TemplateImageJobTableName).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Exec("DELETE FROM " + constants.TemplateImageJobTableName).Error
	})
}

func loadJobs(t *testing.T, db *gorm.DB) map[string]jobRow {
	t.Helper()
	var rows []jobRow
	if err := db.Table(constants.TemplateImageJobTableName).
		Select("job_id, status, progress, error_message, updated_at").
		Find(&rows).Error; err != nil {
		t.Fatalf("load jobs: %v", err)
	}
	out := make(map[string]jobRow, len(rows))
	for _, row := range rows {
		out[row.JobID] = row
	}
	return out
}
