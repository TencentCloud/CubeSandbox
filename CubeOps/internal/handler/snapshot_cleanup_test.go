// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/auth"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/store"
)

func TestSnapshotCleanup(t *testing.T) {
	jm := auth.NewJWTManager("test", time.Minute, time.Hour)
	token, err := jm.GenerateAccessToken("operator")
	require.NoError(t, err)
	calls := 0
	r := gin.New()
	r.GET("/cluster/snapshots/:snapshotID/cleanup", auth.Middleware(jm), SnapshotCleanup(func(ctx context.Context, id string) (store.SnapshotCleanupStatus, error) {
		calls++
		require.Equal(t, "operator", auth.UsernameFromContext(ctx))
		if id == "snap-error" {
			return store.SnapshotCleanupStatus{}, errors.New("sensitive backend error")
		}
		return store.SnapshotCleanupStatus{SnapshotID: id, Status: "pending", Reason: "active_references", RemainingReferences: 2}, nil
	}))
	for _, tc := range []struct {
		id, token string
		code      int
	}{
		{"snap-test", "", http.StatusUnauthorized},
		{"snap-test", "sdk-key", http.StatusUnauthorized},
		{"bad%20id", token, http.StatusBadRequest},
		{"snap-test", token, http.StatusOK},
		{"snap-error", token, http.StatusInternalServerError},
	} {
		req := httptest.NewRequest(http.MethodGet, "/cluster/snapshots/"+tc.id+"/cleanup", nil)
		req.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, tc.code, w.Code)
		require.NotContains(t, w.Body.String(), "sensitive")
		if tc.code == http.StatusOK {
			require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			require.JSONEq(t, `{"snapshotID":"snap-test","status":"pending","reason":"active_references","remainingReferences":2}`, w.Body.String())
		}
	}
	require.Equal(t, 2, calls)
}
