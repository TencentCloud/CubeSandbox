// SPDX-License-Identifier: Apache-2.0
//

package reconcile

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/lock"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// ---- durationOverride ----

func TestDurationOverride(t *testing.T) {
	fallback := 10 * time.Minute
	cases := []struct {
		name  string
		raw   string
		found bool
		want  time.Duration
	}{
		{"not found returns fallback", "", false, fallback},
		{"valid duration", "5m", true, 5 * time.Minute},
		{"valid hours", "2h", true, 2 * time.Hour},
		{"whitespace trimmed", "  30s  ", true, 30 * time.Second},
		{"invalid returns fallback", "abc", true, fallback},
		{"zero returns fallback", "0", true, fallback},
		{"negative returns fallback", "-5m", true, fallback},
		{"empty string found returns fallback", "", true, fallback},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := durationOverride(tc.raw, tc.found, fallback)
			if got != tc.want {
				t.Fatalf("durationOverride(%q, %v, %v) = %v, want %v", tc.raw, tc.found, fallback, got, tc.want)
			}
		})
	}
}

// ---- staleThresholdFor ----

func newTestReconciler() *Reconciler {
	return &Reconciler{
		pendingStaleAfter: 10 * time.Minute,
		pullingStaleAfter: 30 * time.Minute,
		runningStaleAfter: 1 * time.Hour,
	}
}

func TestStaleThresholdFor(t *testing.T) {
	r := newTestReconciler()
	cases := []struct {
		name   string
		status string
		phase  string
		want   time.Duration
	}{
		{"pending", "PENDING", "", 10 * time.Minute},
		{"pending ignores phase", "PENDING", "PULLING", 10 * time.Minute},
		{"running pulling", "RUNNING", "PULLING", 30 * time.Minute},
		{"running building_ext4", "RUNNING", "BUILDING_EXT4", 1 * time.Hour},
		{"running distributing", "RUNNING", "DISTRIBUTING", 1 * time.Hour},
		{"running empty phase", "RUNNING", "", 1 * time.Hour},
		{"built not swept", "BUILT", "", 0},
		{"ready not swept", "READY", "", 0},
		{"failed not swept", "FAILED", "", 0},
		{"lowercase status not matched", "pending", "", 0},
		{"unknown status", "UNKNOWN", "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := r.staleThresholdFor(tc.status, tc.phase)
			if got != tc.want {
				t.Fatalf("staleThresholdFor(%q, %q) = %v, want %v", tc.status, tc.phase, got, tc.want)
			}
		})
	}
}

// ---- staleMessage ----

func TestStaleMessage(t *testing.T) {
	r := newTestReconciler()
	updatedAt := time.Date(2026, 9, 5, 10, 0, 0, 0, time.UTC)

	t.Run("pending message mentions never picked up", func(t *testing.T) {
		job := staleJob{Status: "PENDING", Phase: "", UpdatedAt: updatedAt}
		msg := r.staleMessage(job, 10*time.Minute)
		if !strings.Contains(msg, "never picked up") {
			t.Fatalf("expected 'never picked up' in message, got: %s", msg)
		}
		if !strings.Contains(msg, "forwarding") {
			t.Fatalf("expected 'forwarding' in message, got: %s", msg)
		}
	})

	t.Run("pulling message mentions image pull stalled", func(t *testing.T) {
		job := staleJob{Status: "RUNNING", Phase: "PULLING", UpdatedAt: updatedAt}
		msg := r.staleMessage(job, 30*time.Minute)
		if !strings.Contains(msg, "image pull stalled") {
			t.Fatalf("expected 'image pull stalled' in message, got: %s", msg)
		}
		if !strings.Contains(msg, "registry") {
			t.Fatalf("expected 'registry' in message, got: %s", msg)
		}
	})

	t.Run("running other phase mentions phase name", func(t *testing.T) {
		job := staleJob{Status: "RUNNING", Phase: "BUILDING_EXT4", UpdatedAt: updatedAt}
		msg := r.staleMessage(job, 1*time.Hour)
		if !strings.Contains(msg, "BUILDING_EXT4") {
			t.Fatalf("expected phase name in message, got: %s", msg)
		}
		if !strings.Contains(msg, "interrupted") {
			t.Fatalf("expected 'interrupted' in message, got: %s", msg)
		}
	})

	t.Run("unexpected status uses default branch", func(t *testing.T) {
		job := staleJob{Status: "BUILT", Phase: "X", UpdatedAt: updatedAt}
		msg := r.staleMessage(job, time.Minute)
		if !strings.Contains(msg, "unexpected state") {
			t.Fatalf("expected 'unexpected state' in message, got: %s", msg)
		}
	})

	t.Run("message includes RFC3339 timestamp", func(t *testing.T) {
		job := staleJob{Status: "PENDING", Phase: "", UpdatedAt: updatedAt}
		msg := r.staleMessage(job, 10*time.Minute)
		if !strings.Contains(msg, updatedAt.Format(time.RFC3339)) {
			t.Fatalf("expected timestamp %s in message, got: %s", updatedAt.Format(time.RFC3339), msg)
		}
	})
}

// ---- SetDeleter ----

func TestSetDeleter(t *testing.T) {
	r := newTestReconciler()
	if r.deleter != nil {
		t.Fatalf("expected nil deleter initially")
	}
	d := &fakeDeleter{}
	r.SetDeleter(d)
	if r.deleter != d {
		t.Fatalf("expected deleter set")
	}
	// Nil deleter disables sweep.
	r.SetDeleter(nil)
	if r.deleter != nil {
		t.Fatalf("expected deleter cleared")
	}
}

type fakeDeleter struct {
	deleted []string
	err     error
}

func (f *fakeDeleter) Delete(_ context.Context, artifactID string) error {
	f.deleted = append(f.deleted, artifactID)
	return f.err
}

// cleanupPendingArtifacts with a nil deleter must be a no-op (does not touch
// the DB), which is the only branch testable without a database handle.
func TestCleanupPendingArtifactsNilDeleter(t *testing.T) {
	r := newTestReconciler()
	r.deleter = nil
	// db is nil; a nil-deleter sweep must return nil without dereferencing it.
	if err := r.cleanupPendingArtifacts(context.Background()); err != nil {
		t.Fatalf("expected nil for nil deleter, got %v", err)
	}
}

// deferredArtifactPlacementCountFilter keeps the backstop from waiting forever
// on placements CubeMaster deferred because their node is never coming back.
func TestDeferredArtifactPlacementCountFilter(t *testing.T) {
	if !strings.Contains(deferredArtifactPlacementCountFilter, "deferred_at = 0") {
		t.Fatalf("placement count must ignore deferred rows, got %q", deferredArtifactPlacementCountFilter)
	}
}

// ---- failOrphanedJobs ----

type fakeOrphanDB struct {
	hasBuilderID     bool
	hasColQueryCount int
	rows             []orphanedJob
	updates          []fakeOrphanUpdate
}

type fakeOrphanUpdate struct {
	query string
	args  []driver.NamedValue
}

func (f *fakeOrphanDB) Connect(context.Context) (driver.Conn, error) { return f, nil }
func (f *fakeOrphanDB) Driver() driver.Driver                        { return nil }
func (f *fakeOrphanDB) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("unused") }
func (f *fakeOrphanDB) Close() error                                 { return nil }
func (f *fakeOrphanDB) Begin() (driver.Tx, error)                    { return nil, errors.New("unused") }

func (f *fakeOrphanDB) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(strings.ToLower(query), "information_schema.columns") {
		f.hasColQueryCount++
		var count int64
		if f.hasBuilderID {
			count = 1
		}
		return &sliceRows{cols: []string{"count"}, data: [][]driver.Value{{count}}}, nil
	}
	if strings.Contains(query, "builder_id") {
		data := make([][]driver.Value, 0, len(f.rows))
		for _, j := range f.rows {
			data = append(data, []driver.Value{j.JobID, j.TemplateID, j.Status, j.Phase, j.BuilderID, j.UpdatedAt})
		}
		return &sliceRows{
			cols: []string{"job_id", "template_id", "status", "phase", "builder_id", "updated_at"},
			data: data,
		}, nil
	}
	return &sliceRows{}, nil
}

func (f *fakeOrphanDB) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	f.updates = append(f.updates, fakeOrphanUpdate{query: query, args: args})
	return driver.RowsAffected(1), nil
}

type sliceRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *sliceRows) Columns() []string { return r.cols }
func (r *sliceRows) Close() error      { return nil }
func (r *sliceRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func openFakeOrphanDB(t *testing.T, f *fakeOrphanDB) *gorm.DB {
	t.Helper()
	sqlDB := sql.OpenDB(f)
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(gormmysql.New(gormmysql.Config{
		Conn:                      sqlDB,
		SkipInitializeWithVersion: true,
	}), &gorm.Config{Logger: logger.Discard, SkipDefaultTransaction: true})
	if err != nil {
		t.Fatalf("gorm.Open: %v", err)
	}
	return db
}

func TestFailOrphanedJobs(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("skips gracefully when builder_id column is missing", func(t *testing.T) {
		fake := &fakeOrphanDB{hasBuilderID: false}
		r := &Reconciler{db: openFakeOrphanDB(t, fake)}
		if err := r.failOrphanedJobs(context.Background()); err != nil {
			t.Fatalf("expected nil error when column missing, got %v", err)
		}
		if len(fake.updates) != 0 {
			t.Fatalf("expected 0 updates, got %d", len(fake.updates))
		}
	})

	t.Run("fails only unlocked foreign jobs and caches HasColumn", func(t *testing.T) {
		fake := &fakeOrphanDB{
			hasBuilderID: true,
			rows: []orphanedJob{
				{JobID: "job-dead", TemplateID: "tpl-1", Status: "RUNNING", Phase: "PULLING", BuilderID: "tc-old-1", UpdatedAt: now},
				{JobID: "job-self", TemplateID: "tpl-self", Status: "RUNNING", Phase: "BUILDING_EXT4", BuilderID: "tc-self-1", UpdatedAt: now},
				{JobID: "job-alive", TemplateID: "tpl-2", Status: "RUNNING", Phase: "PULLING", BuilderID: "tc-live-1", UpdatedAt: now},
				{JobID: "job-lock-err", TemplateID: "tpl-3", Status: "RUNNING", Phase: "BUILDING_EXT4", BuilderID: "tc-live-2", UpdatedAt: now},
			},
		}
		origLock := withJobLockFn
		t.Cleanup(func() { withJobLockFn = origLock })
		withJobLockFn = func(_ context.Context, _ *gorm.DB, jobID string, fn func() error) error {
			switch jobID {
			case "job-dead":
				return fn()
			case "job-alive":
				return lock.ErrJobLockHeld
			default:
				return errors.New("transient db error")
			}
		}

		r := &Reconciler{db: openFakeOrphanDB(t, fake)}
		r.SetBuilderID("tc-self-1")
		if err := r.failOrphanedJobs(context.Background()); err != nil {
			t.Fatalf("failOrphanedJobs: %v", err)
		}
		if len(fake.updates) != 1 {
			t.Fatalf("expected exactly 1 update (job-dead only), got %d", len(fake.updates))
		}
		var sawJobID, sawMsg bool
		for _, a := range fake.updates[0].args {
			if s, ok := a.Value.(string); ok {
				if s == "job-dead" {
					sawJobID = true
				}
				if strings.Contains(s, "no longer holds the job lock") && strings.Contains(s, "tc-old-1") && strings.Contains(s, "PULLING") {
					sawMsg = true
				}
			}
		}
		if !sawJobID || !sawMsg {
			t.Fatalf("unexpected update args: %+v", fake.updates[0].args)
		}

		// Second sweep must reuse the cached HasColumn result.
		fake.rows = nil
		if err := r.failOrphanedJobs(context.Background()); err != nil {
			t.Fatalf("second failOrphanedJobs: %v", err)
		}
		if fake.hasColQueryCount != 1 {
			t.Fatalf("expected 1 HasColumn query across 2 sweeps, got %d", fake.hasColQueryCount)
		}
	})

	t.Run("tcOwnedBuildPhases excludes CubeMaster phases", func(t *testing.T) {
		for _, p := range tcOwnedBuildPhases {
			if p == "DISTRIBUTING" || p == "CREATING_TEMPLATE" {
				t.Fatalf("tcOwnedBuildPhases must not include CubeMaster phase %q", p)
			}
		}
	})
}
