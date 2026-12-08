// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestWriteCMErrorHidesTransportDetail(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)

	writeCMError(c, &url.Error{Op: "Post", URL: "http://10.0.0.5:8089/api", Err: errors.New("connection refused")})

	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", w.Code)
	}
	body := w.Body.String()
	if strings.Contains(body, "10.0.0.5") || strings.Contains(body, "8089") {
		t.Errorf("502 body leaks the internal CubeMaster URL: %s", body)
	}
	if !strings.Contains(body, "cubemaster unavailable") {
		t.Errorf("502 body = %s, want a generic upstream message", body)
	}
}
