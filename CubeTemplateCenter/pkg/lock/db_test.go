// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package lock

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Each test exercises one named lock synchronously through a real sql.DB pool.
// Only the owning driver connection can unlock it or release it by closing.
type fakeLockServer struct {
	pool            *sql.DB
	owner           *fakeLockConn
	name            string
	boundedUnlock   bool
	cancelOnAcquire context.CancelFunc
	failRelease     bool
}

func (s *fakeLockServer) Connect(context.Context) (driver.Conn, error) {
	return &fakeLockConn{server: s}, nil
}

func (s *fakeLockServer) Driver() driver.Driver            { return s }
func (s *fakeLockServer) Open(string) (driver.Conn, error) { return s.Connect(context.Background()) }

type fakeLockConn struct {
	server *fakeLockServer
}

func (c *fakeLockConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *fakeLockConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }

func (c *fakeLockConn) Close() error {
	if c.server.owner == c {
		c.server.owner = nil
	}
	return nil
}

func (c *fakeLockConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(args) != 1 {
		return nil, fmt.Errorf("query %q: expected one lock name, got %d arguments", query, len(args))
	}
	name, valid := args[0].Value.(string)
	if !valid {
		return nil, fmt.Errorf("query %q: expected string lock name, got %T", query, args[0].Value)
	}
	s := c.server
	var ok bool
	switch {
	case strings.Contains(query, "GET_LOCK") || strings.Contains(query, "pg_try_advisory_lock"):
		ok = s.owner == nil || s.owner == c
		if ok {
			s.owner, s.name = c, name
		}
		if s.cancelOnAcquire != nil {
			// The server took the lock, but the caller canceled before the reply.
			s.cancelOnAcquire()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
	case strings.Contains(query, "RELEASE_LOCK") || strings.Contains(query, "pg_advisory_unlock"):
		if s.failRelease {
			return nil, errors.New("unlock read timeout")
		}
		ok = s.owner == c && s.name == name
		if ok {
			_, s.boundedUnlock = ctx.Deadline()
			s.owner = nil
		}
	default:
		return nil, fmt.Errorf("unexpected query %q", query)
	}
	if strings.Contains(query, "pg_") {
		return &singleValRows{val: ok}, nil
	}
	if ok {
		return &singleValRows{val: int64(1)}, nil
	}
	return &singleValRows{val: int64(0)}, nil
}

type singleValRows struct {
	val driver.Value
}

func (r *singleValRows) Columns() []string { return []string{"result"} }
func (r *singleValRows) Close() error      { return nil }
func (r *singleValRows) Next(dest []driver.Value) error {
	if r.val == nil {
		return io.EOF
	}
	dest[0], r.val = r.val, nil
	return nil
}

func openFakeLockDB(t *testing.T, dialect string) (*gorm.DB, *fakeLockServer) {
	t.Helper()
	srv := &fakeLockServer{}
	srv.pool = sql.OpenDB(srv)
	t.Cleanup(func() { _ = srv.pool.Close() })
	d := mysql.New(mysql.Config{Conn: srv.pool, SkipInitializeWithVersion: true})
	if dialect == "postgres" {
		d = postgres.New(postgres.Config{Conn: srv.pool})
	}
	db, err := gorm.Open(d, &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("gorm.Open(%s): %v", dialect, err)
	}
	return db, srv
}

type lockFunc func(context.Context, *gorm.DB, func() error) error

func TestSessionLock(t *testing.T) {
	fp := strings.Repeat("a", 64)
	build := func(ctx context.Context, db *gorm.DB, fn func() error) error {
		return WithBuildLock(ctx, db, fp, fn)
	}
	jobID := "job-uuid-1234-5678"
	jobLock := func(ctx context.Context, db *gorm.DB, fn func() error) error {
		return WithJobLock(ctx, db, jobID, fn)
	}
	for _, dialect := range []string{"mysql", "postgres"} {
		t.Run(dialect+"/WithBuildLock", func(t *testing.T) {
			testSessionLock(t, dialect, build, normalizeLockName("tc_build_"+fp), ErrBuildInProgress)
		})
		t.Run(dialect+"/WithJobLock", func(t *testing.T) {
			testSessionLock(t, dialect, jobLock, normalizeLockName("tc_job_"+jobID), ErrJobLockHeld)
		})
		t.Run(dialect+"/WithReconcileLock", func(t *testing.T) {
			testSessionLock(t, dialect, WithReconcileLock, "tc_reconcile_v1", nil)
		})
	}
}

func TestProbeJobLock(t *testing.T) {
	for _, dialect := range []string{"mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db, srv := openFakeLockDB(t, dialect)

			held, err := ProbeJobLock(t.Context(), db, "job-free")
			if err != nil || held {
				t.Fatalf("free lock: held=%v err=%v", held, err)
			}
			if srv.owner != nil {
				t.Fatal("ProbeJobLock left free lock held")
			}

			err = WithJobLock(t.Context(), db, "job-busy", func() error {
				held, probeErr := ProbeJobLock(t.Context(), db, "job-busy")
				if probeErr != nil || !held {
					t.Fatalf("busy lock: held=%v err=%v", held, probeErr)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("WithJobLock: %v", err)
			}

			held, err = ProbeJobLock(t.Context(), db, "job-busy")
			if err != nil || held {
				t.Fatalf("after release: held=%v err=%v", held, err)
			}
		})
	}
}

func testSessionLock(t *testing.T, dialect string, run lockFunc, name string, busyErr error) {
	t.Run("contention", func(t *testing.T) {
		db, srv := openFakeLockDB(t, dialect)
		err := run(t.Context(), db, func() error {
			if srv.name != name || srv.owner == nil {
				t.Fatalf("expected to hold %q, got %q", name, srv.name)
			}
			got := run(t.Context(), db, func() error {
				t.Fatal("contended callback ran")
				return nil
			})
			if !errors.Is(got, busyErr) {
				t.Fatalf("contended err=%v, want %v", got, busyErr)
			}
			return nil
		})
		if err != nil || srv.name != name || srv.owner != nil {
			t.Fatalf("err=%v lock=%q held=%v", err, srv.name, srv.owner != nil)
		}
	})

	t.Run("cancel_during_acquire", func(t *testing.T) {
		db, srv := openFakeLockDB(t, dialect)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		srv.cancelOnAcquire = cancel
		err := run(ctx, db, func() error {
			t.Fatal("callback ran after acquisition was canceled")
			return nil
		})
		if !errors.Is(err, context.Canceled) || srv.name != name {
			t.Fatalf("expected cancellation acquiring %q, got err=%v lock=%q", name, err, srv.name)
		}
		if srv.owner != nil || srv.pool.Stats().OpenConnections != 0 {
			t.Fatal("canceled acquisition did not discard the lock owner")
		}
	})

	t.Run("cancel_during_callback", func(t *testing.T) {
		db, srv := openFakeLockDB(t, dialect)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err := run(ctx, db, func() error {
			cancel()
			return ctx.Err()
		})
		if !errors.Is(err, context.Canceled) || !srv.boundedUnlock || srv.owner != nil {
			t.Fatalf("expected bounded unlock despite cancellation, err=%v", err)
		}
	})

	for _, tc := range []struct {
		name        string
		unlockError bool
		callbackErr error
		wantLog     string
	}{
		{"unlock_error", true, nil, "unlock read timeout"},
		{"both_errors", true, errors.New("callback failed"), "unlock read timeout"},
		{"not_owner", false, nil, "session did not hold lock at release"},
		{"not_owner_with_callback_error", false, errors.New("callback failed"), "session did not hold lock at release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, srv := openFakeLockDB(t, dialect)
			var logs strings.Builder
			testLog := CubeLog.GetLogger(t.Name())
			testLog.SetOutput(&logs)
			defer testLog.SetConsole()
			ctx := log.WithLogger(t.Context(), CubeLog.NewEntry(testLog))
			err := run(ctx, db, func() error {
				if tc.unlockError {
					srv.failRelease = true
				} else {
					srv.owner = nil // Simulate a known non-owner result.
				}
				return tc.callbackErr
			})
			discarded := srv.pool.Stats().OpenConnections == 0
			if discarded != tc.unlockError || srv.owner != nil {
				t.Fatalf("discarded=%v, lock held=%v", discarded, srv.owner != nil)
			}
			if err != tc.callbackErr {
				t.Fatalf("release changed callback result: got %v, want %v", err, tc.callbackErr)
			}
			if gotLogs := logs.String(); !strings.Contains(gotLogs, "WARN") || !strings.Contains(gotLogs, tc.wantLog) {
				t.Fatalf("expected warning %q in %q", tc.wantLog, gotLogs)
			}
		})
	}
}

func TestWithLockHonorsDeadlineWhilePoolExhausted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db, srv := openFakeLockDB(t, "mysql")
		pool := srv.pool
		pool.SetMaxOpenConns(1)
		conn, err := pool.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		// Unblock even a regressed Conn(context.Background()) on the fake clock.
		guard := time.AfterFunc(2*time.Second, func() { _ = pool.Close() })
		defer guard.Stop()
		err = WithBuildLock(ctx, db, "fp", func() error {
			t.Fatal("callback ran while the pool was exhausted")
			return nil
		})
		if !errors.Is(err, context.DeadlineExceeded) || pool.Stats().WaitCount != 1 || srv.name != "" {
			t.Fatalf("err=%v waits=%d lock=%q", err, pool.Stats().WaitCount, srv.name)
		}
	})
}

func TestWithLockPreCanceled(t *testing.T) {
	db, srv := openFakeLockDB(t, "mysql")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := WithBuildLock(ctx, db, "fp", func() error {
		t.Fatal("callback ran for canceled context")
		return nil
	})
	if !errors.Is(err, context.Canceled) || srv.name != "" {
		t.Fatalf("err=%v lock=%q", err, srv.name)
	}
}

func TestWithLockPanic(t *testing.T) {
	db, srv := openFakeLockDB(t, "mysql")
	defer func() {
		if recover() != "boom" || srv.name != "tc_build_fp" || srv.owner != nil {
			t.Fatal("expected panic to propagate after unlocking")
		}
	}()
	_ = WithBuildLock(t.Context(), db, "fp", func() error { panic("boom") })
}
