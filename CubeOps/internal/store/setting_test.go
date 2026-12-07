// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"

	mysqldriver "gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// scriptBehavior is one scripted query or exec result.
type scriptBehavior struct {
	queryErr error
	execErr  error
	noRows   bool
	null     bool
	value    string
}

type scriptConnector struct{ b scriptBehavior }

func (scriptConnector) Driver() driver.Driver { return scriptDriver{} }

func (c scriptConnector) Connect(context.Context) (driver.Conn, error) {
	return &scriptConn{b: c.b}, nil
}

type scriptDriver struct{}

func (scriptDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("open the connector")
}

type scriptConn struct{ b scriptBehavior }

func (c *scriptConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare is not used")
}
func (c *scriptConn) Close() error              { return nil }
func (c *scriptConn) Begin() (driver.Tx, error) { return scriptTx{}, nil }

func (c *scriptConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	if c.b.queryErr != nil {
		return nil, c.b.queryErr
	}
	return &scriptRows{b: c.b}, nil
}

func (c *scriptConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	if c.b.execErr != nil {
		return nil, c.b.execErr
	}
	return scriptResult{}, nil
}

type scriptTx struct{}

func (scriptTx) Commit() error   { return nil }
func (scriptTx) Rollback() error { return nil }

type scriptRows struct {
	b    scriptBehavior
	done bool
}

func (r *scriptRows) Columns() []string { return []string{"col"} }
func (r *scriptRows) Close() error      { return nil }
func (r *scriptRows) Next(dest []driver.Value) error {
	if r.done || r.b.noRows {
		return io.EOF
	}
	r.done = true
	if r.b.null {
		dest[0] = nil
		return nil
	}
	dest[0] = r.b.value
	return nil
}

type scriptResult struct{}

func (scriptResult) LastInsertId() (int64, error) { return 0, nil }
func (scriptResult) RowsAffected() (int64, error) { return 1, nil }

func openScriptStore(t *testing.T, b scriptBehavior, dryRun bool) *Store {
	t.Helper()
	sqlDB := sql.OpenDB(scriptConnector{b: b})
	t.Cleanup(func() { _ = sqlDB.Close() })
	gormDB, err := gorm.Open(mysqldriver.New(mysqldriver.Config{
		Conn:                      sqlDB,
		SkipInitializeWithVersion: true,
	}), &gorm.Config{Logger: logger.Discard, DryRun: dryRun})
	if err != nil {
		t.Fatalf("gorm.Open: %v", err)
	}
	return &Store{db: gormDB}
}

func TestQueryStringAgainstGORM(t *testing.T) {
	ctx := context.Background()
	getters := []struct {
		name string
		get  func(*Store) (string, error)
		what string
	}{
		{"GetSystemSetting", func(s *Store) (string, error) { return s.GetSystemSetting(ctx, "secret_master_key") }, `get system setting "secret_master_key"`},
		{"GetSetting", func(s *Store) (string, error) { return s.GetSetting(ctx, "llm_api_key") }, `get agenthub setting "llm_api_key"`},
		{"GetUserPassword", func(s *Store) (string, error) { return s.GetUserPassword(ctx, "admin") }, "get user password"},
	}
	cases := []struct {
		name    string
		b       scriptBehavior
		want    string
		wantErr string
	}{
		{"absent", scriptBehavior{noRows: true}, "", ""},
		{"null", scriptBehavior{null: true}, "", ""},
		{"empty", scriptBehavior{value: ""}, "", ""},
		{"value", scriptBehavior{value: "secret"}, "secret", ""},
		{"driver error", scriptBehavior{queryErr: errors.New("dial tcp 10.0.0.5:3306: connect: connection refused")}, "", "dial tcp 10.0.0.5:3306"},
	}
	for _, g := range getters {
		for _, tc := range cases {
			t.Run(g.name+"/"+tc.name, func(t *testing.T) {
				got, err := g.get(openScriptStore(t, tc.b, false))
				if tc.wantErr != "" {
					if err == nil {
						t.Fatal("error was swallowed")
					}
					if !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), g.what) {
						t.Errorf("error = %q, want %q and %q", err, tc.wantErr, g.what)
					}
					if got != "" {
						t.Errorf("value = %q, want empty alongside the error", got)
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got != tc.want {
					t.Errorf("value = %q, want %q", got, tc.want)
				}
			})
		}
	}
}

func TestQueryStringNilRowDoesNotPanic(t *testing.T) {
	s := openScriptStore(t, scriptBehavior{}, true)
	got, err := s.GetSystemSetting(context.Background(), "secret_master_key")
	if err == nil || !strings.Contains(err.Error(), "query did not execute") {
		t.Fatalf("GetSystemSetting = %q, %v; want a nil-row error", got, err)
	}
}
