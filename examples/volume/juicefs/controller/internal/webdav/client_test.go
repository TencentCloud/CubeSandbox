// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package webdav

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMkdir(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		ok     bool
	}{
		{name: "created", status: http.StatusCreated, ok: true},
		{name: "exists", status: http.StatusMethodNotAllowed, ok: true},
		{name: "parent missing", status: http.StatusConflict, ok: false},
		{name: "denied", status: http.StatusForbidden, body: "permission denied", ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotMethod, gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotMethod, gotPath = r.Method, r.URL.Path
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			err := New(srv.URL+"/").Mkdir(context.Background(), "/volumes/abc/")
			if gotMethod != "MKCOL" {
				t.Fatalf("method = %q, want MKCOL", gotMethod)
			}
			if gotPath != "/volumes/abc/" {
				t.Fatalf("path = %q, want /volumes/abc/", gotPath)
			}
			if tc.ok && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.ok {
				var se *StatusError
				if !errors.As(err, &se) {
					t.Fatalf("want *StatusError, got %v", err)
				}
				if se.Code != tc.status {
					t.Fatalf("status = %d, want %d", se.Code, tc.status)
				}
			}
		})
	}
}

func TestRemoveAll(t *testing.T) {
	cases := []struct {
		name   string
		status int
		ok     bool
	}{
		{name: "no content", status: http.StatusNoContent, ok: true},
		{name: "missing", status: http.StatusNotFound, ok: true},
		{name: "denied", status: http.StatusForbidden, ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotMethod string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotMethod = r.Method
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()

			err := New(srv.URL).RemoveAll(context.Background(), "/volumes/abc/")
			if gotMethod != http.MethodDelete {
				t.Fatalf("method = %q, want DELETE", gotMethod)
			}
			if tc.ok && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.ok {
				var se *StatusError
				if !errors.As(err, &se) || se.Code != tc.status {
					t.Fatalf("want StatusError %d, got %v", tc.status, err)
				}
			}
		})
	}
}

func TestContextCanceled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := New(srv.URL).Mkdir(ctx, "/volumes/abc/")
	if err == nil {
		t.Fatal("expected an error for a canceled context")
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	// The client wraps errors via url.Error which unwraps to context.Canceled.
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}
