// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/store"
	mysqldriver "gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type failConnector struct{ err error }

func (failConnector) Driver() driver.Driver { return failDriver{} }
func (c failConnector) Connect(context.Context) (driver.Conn, error) {
	return &failConn{err: c.err}, nil
}

type failDriver struct{}

func (failDriver) Open(string) (driver.Conn, error) { return nil, errors.New("open the connector") }

type failConn struct{ err error }

func (c *failConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare is not used")
}
func (c *failConn) Close() error              { return nil }
func (c *failConn) Begin() (driver.Tx, error) { return failTx{}, nil }
func (c *failConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return nil, c.err
}
func (c *failConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return nil, c.err
}

type failTx struct{}

func (failTx) Commit() error   { return nil }
func (failTx) Rollback() error { return nil }

func failingStore(t *testing.T, err error) *store.Store {
	t.Helper()
	sqlDB := sql.OpenDB(failConnector{err: err})
	t.Cleanup(func() { _ = sqlDB.Close() })
	gormDB, openErr := gorm.Open(mysqldriver.New(mysqldriver.Config{
		Conn:                      sqlDB,
		SkipInitializeWithVersion: true,
	}), &gorm.Config{Logger: logger.Discard})
	if openErr != nil {
		t.Fatalf("gorm.Open: %v", openErr)
	}
	return store.NewFromDB(gormDB)
}

func serveAgentHub(t *testing.T, h *AgentHubHandler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	h.Register(r.Group("/api/v1"))
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestListInstancesHidesStoreError(t *testing.T) {
	h := NewAgentHubHandler(failingStore(t, errors.New(storeErrorDetail)), nil)
	w := serveAgentHub(t, h, http.MethodGet, "/api/v1/agenthub/instances", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, secret := range []string{storeErrorDetail, "10.0.0.5", "3306", "dial tcp"} {
		if strings.Contains(body, secret) {
			t.Errorf("body leaks %q: %s", secret, body)
		}
	}
	if !strings.Contains(body, "internal server error") {
		t.Errorf("body = %s, want a generic message", body)
	}
}

func TestRegisterMarketTemplateDuplicateKeyIsConflict(t *testing.T) {
	h := NewAgentHubHandler(failingStore(t, errors.New("Error 1062: Duplicate entry 'tpl-x' for key 'PRIMARY'")), nil)
	w := serveAgentHub(t, h, http.MethodPost, "/api/v1/agenthub/templates/market", `{"templateId":"tpl-x"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "template already registered") {
		t.Errorf("body = %s, want the conflict message", body)
	}
	if strings.Contains(body, "Duplicate entry") || strings.Contains(body, "PRIMARY") {
		t.Errorf("body leaks the driver error: %s", body)
	}
}

func TestRegisterMarketTemplateStoreErrorIsGeneric(t *testing.T) {
	h := NewAgentHubHandler(failingStore(t, errors.New(storeErrorDetail)), nil)
	w := serveAgentHub(t, h, http.MethodPost, "/api/v1/agenthub/templates/market", `{"templateId":"tpl-x"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "10.0.0.5") || strings.Contains(w.Body.String(), "dial tcp") {
		t.Errorf("body leaks the driver error: %s", w.Body.String())
	}
}

func TestIsDuplicateKey(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"gorm sentinel", gorm.ErrDuplicatedKey, true},
		{"mysql duplicate", errors.New("Error 1062: Duplicate entry 'x' for key 'PRIMARY'"), true},
		{"postgres unique", errors.New("duplicate key value violates unique constraint"), true},
		{"driver error", errors.New(storeErrorDetail), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDuplicateKey(tc.err); got != tc.want {
				t.Errorf("isDuplicateKey = %v, want %v", got, tc.want)
			}
		})
	}
}
