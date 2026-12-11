// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package tcclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
)

// DeleteRootfsBlobObject must POST the object_key to
// /tc/api/v1/rootfs-blob/delete, carry the shared token header, and treat a
// 200 response as success.
func TestDeleteRootfsBlobObjectSuccess(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "s3cret")
	var gotPath, gotMethod, gotToken string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		gotToken = r.Header.Get(constants.TemplateCallbackTokenHeader)
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewClient(srv.URL)
	const objectKey = "erofs/layers/conv-1/deadbeef-cafebabe.erofs.zst"
	if err := c.DeleteRootfsBlobObject(context.Background(), objectKey); err != nil {
		t.Fatalf("DeleteRootfsBlobObject() error = %v, want nil", err)
	}
	if gotPath != "/tc/api/v1/rootfs-blob/delete" {
		t.Fatalf("path = %q, want /tc/api/v1/rootfs-blob/delete", gotPath)
	}
	if gotMethod != http.MethodPost {
		t.Fatalf("method = %q, want POST", gotMethod)
	}
	if gotToken != "s3cret" {
		t.Fatalf("token header = %q, want s3cret", gotToken)
	}
	if gotBody["object_key"] != objectKey {
		t.Fatalf("body object_key = %v, want %v", gotBody["object_key"], objectKey)
	}
}

// A non-200 response must surface as a *StatusError so the caller (the blob
// GC) knows the delete did not happen and must retry.
func TestDeleteRootfsBlobObjectNon200IsStatusError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"tc busy"}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL)
	err := c.DeleteRootfsBlobObject(context.Background(), "erofs/layers/conv-1/x.erofs.zst")
	if err == nil {
		t.Fatal("DeleteRootfsBlobObject() error = nil, want non-nil on 503")
	}
	var statusErr *StatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("error = %v (%T), want *StatusError", err, err)
	}
	if statusErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("StatusCode = %d, want 503", statusErr.StatusCode)
	}
}

// Network-level failures (TC unreachable) must also surface as an error.
func TestDeleteRootfsBlobObjectUnreachable(t *testing.T) {
	c := NewClient("http://127.0.0.1:1") // nothing listens here
	if err := c.DeleteRootfsBlobObject(context.Background(), "erofs/layers/conv-1/x.erofs.zst"); err == nil {
		t.Fatal("DeleteRootfsBlobObject() error = nil, want non-nil when TC is unreachable")
	}
}
