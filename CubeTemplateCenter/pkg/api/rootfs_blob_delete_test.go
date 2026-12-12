// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/build"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/s3store"
)

func doRootfsBlobDelete(t *testing.T, body any) *httptest.ResponseRecorder {
	t.Helper()
	r := setupRouter()
	r.POST("/tc/api/v1/rootfs-blob/delete", handleRootfsBlobDelete)

	var payload []byte
	switch v := body.(type) {
	case string:
		payload = []byte(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		payload = b
	}

	req := httptest.NewRequest(http.MethodPost, "/tc/api/v1/rootfs-blob/delete", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestHandleRootfsBlobDeleteInvalidJSON(t *testing.T) {
	old := artifactDeleter
	defer func() { artifactDeleter = old }()
	artifactDeleter = build.NewArtifactDeleter(nil, nil)

	w := doRootfsBlobDelete(t, "{not-valid-json")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestHandleRootfsBlobDeleteMissingField(t *testing.T) {
	old := artifactDeleter
	defer func() { artifactDeleter = old }()
	artifactDeleter = build.NewArtifactDeleter(nil, nil)

	// object_key is binding:required, so an empty body fails validation -> 400.
	w := doRootfsBlobDelete(t, map[string]string{})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing object_key, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestHandleRootfsBlobDeleteNoDeleterInstalled(t *testing.T) {
	old := artifactDeleter
	defer func() { artifactDeleter = old }()
	artifactDeleter = nil

	w := doRootfsBlobDelete(t, map[string]string{"object_key": "erofs/layers/conv-1/x.erofs.zst"})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when deleter not initialized, got %d body=%s", w.Code, w.Body.String())
	}
	var resp ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	if resp.Error == "" {
		t.Fatal("expected error message in body")
	}
}

func TestHandleRootfsBlobDeleteMalformedKey(t *testing.T) {
	old := artifactDeleter
	defer func() { artifactDeleter = old }()
	artifactDeleter = build.NewArtifactDeleter(nil, nil)

	w := doRootfsBlobDelete(t, map[string]string{"object_key": "ext4/art-1.ext4"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a non-erofs object key, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestHandleRootfsBlobDeleteNoObjectStoreConfigured(t *testing.T) {
	old := artifactDeleter
	defer func() { artifactDeleter = old }()
	// A deleter with no s3Client: a well-formed key reaches
	// ErrArtifactObjectStoreNotConfigured -> 503.
	artifactDeleter = build.NewArtifactDeleter(nil, nil)

	w := doRootfsBlobDelete(t, map[string]string{"object_key": "erofs/layers/conv-1/deadbeef-cafebabe.erofs.zst"})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when the object store is not configured, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestHandleRootfsBlobDeleteSuccess(t *testing.T) {
	old := artifactDeleter
	defer func() { artifactDeleter = old }()
	client, err := s3store.NewClient(s3store.Config{Driver: "fs", FSRoot: t.TempDir()})
	if err != nil {
		t.Fatalf("s3store.NewClient: %v", err)
	}
	artifactDeleter = build.NewArtifactDeleter(nil, client)

	// Deleting an object that was never uploaded (the build failed before
	// it got there) must still succeed, matching the GC's idempotent delete.
	w := doRootfsBlobDelete(t, map[string]string{"object_key": "erofs/layers/conv-1/deadbeef-cafebabe.erofs.zst"})
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
	}
	var resp RootfsBlobDeleteResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Status != "deleted" {
		t.Fatalf("status = %q, want deleted", resp.Status)
	}
}
