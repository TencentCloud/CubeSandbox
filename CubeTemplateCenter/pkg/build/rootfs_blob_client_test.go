// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/erofs"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

func newTestRootfsBlobClient(url string) *rootfsBlobClient {
	return &rootfsBlobClient{masterURL: url, token: "test-callback-token", leaseTTL: time.Hour, httpClient: http.DefaultClient}
}

func TestRootfsBlobClientLeaseSendsTokenAndMapsStatuses(t *testing.T) {
	var gotToken string
	var gotReq types.RootfsBlobLeaseRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != rootfsBlobLeasePath {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		gotToken = r.Header.Get(constants.TemplateCallbackTokenHeader)
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		blob := rootfsmanifest.Blob{DiffID: "sha256:" + hexFill('a'), SHA256: "sha256:" + hexFill('b'), Size: 100, CompressedSize: 10}
		resp := types.RootfsBlobLeaseResponse{Blobs: []types.RootfsBlobLeaseResult{
			{DiffID: "sha256:a", Status: erofs.LeaseAvailable, Blob: &blob},
			{DiffID: "sha256:b", Status: erofs.LeaseMissing},
			{DiffID: "sha256:c", Status: erofs.LeaseDeleting, Revived: true},
		}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	c := newTestRootfsBlobClient(srv.URL)
	leases, err := c.Lease(context.Background(), "conv-1", []string{"sha256:a", "sha256:b", "sha256:c"})
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	if gotToken != "test-callback-token" {
		t.Fatalf("token header = %q, want %q", gotToken, "test-callback-token")
	}
	if gotReq.ConverterID != "conv-1" || len(gotReq.DiffIDs) != 3 {
		t.Fatalf("unexpected request: %+v", gotReq)
	}
	if len(leases) != 3 {
		t.Fatalf("got %d leases, want 3", len(leases))
	}
	if leases[0].Status != erofs.LeaseAvailable || leases[0].Blob.Size != 100 {
		t.Fatalf("lease 0 = %+v", leases[0])
	}
	if leases[1].Status != erofs.LeaseMissing {
		t.Fatalf("lease 1 = %+v", leases[1])
	}
	if leases[2].Status != erofs.LeaseDeleting || !leases[2].Revived {
		t.Fatalf("lease 2 = %+v", leases[2])
	}
}

func TestRootfsBlobClientLeaseAvailableWithoutBlobFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := types.RootfsBlobLeaseResponse{Blobs: []types.RootfsBlobLeaseResult{
			{DiffID: "sha256:a", Status: erofs.LeaseAvailable},
		}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	c := newTestRootfsBlobClient(srv.URL)
	if _, err := c.Lease(context.Background(), "conv-1", []string{"sha256:a"}); err == nil {
		t.Fatal("Lease must fail when a result is available without a blob record")
	}
}

func TestRootfsBlobClientAbandonBatchesAndFiltersEmptyBlobs(t *testing.T) {
	var mu sync.Mutex
	var batchSizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != rootfsBlobAbandonPath {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var req types.RootfsBlobAbandonRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		mu.Lock()
		batchSizes = append(batchSizes, len(req.Blobs))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := newTestRootfsBlobClient(srv.URL)
	stored := make([]erofs.StoredObject, 0, 600)
	for i := 0; i < 600; i++ {
		stored = append(stored, erofs.StoredObject{
			Role: rootfsmanifest.RoleLayer,
			Blob: rootfsmanifest.Blob{ObjectKey: "erofs/layers/conv-1/x.erofs.zst", Size: 100, CompressedSize: 10},
		})
	}
	// Objects whose upload never really started (size unknown) must be
	// skipped entirely, and never counted toward a batch.
	stored = append(stored,
		erofs.StoredObject{Role: rootfsmanifest.RoleLayer, Blob: rootfsmanifest.Blob{ObjectKey: "k1", Size: 0, CompressedSize: 10}},
		erofs.StoredObject{Role: rootfsmanifest.RoleLayer, Blob: rootfsmanifest.Blob{ObjectKey: "k2", Size: 100, CompressedSize: 0}},
		erofs.StoredObject{Role: rootfsmanifest.RoleLayer, Blob: rootfsmanifest.Blob{ObjectKey: "", Size: 100, CompressedSize: 10}},
	)

	n, err := c.Abandon(context.Background(), "artifact-1", "conv-1", stored)
	if err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	if n != 600 {
		t.Fatalf("Abandon reported %d blobs, want 600 (the 3 empty ones must be skipped)", n)
	}
	total := 0
	for _, b := range batchSizes {
		if b > rootfsBlobBatch {
			t.Fatalf("a single request carried %d blobs, want at most %d", b, rootfsBlobBatch)
		}
		total += b
	}
	if len(batchSizes) < 2 {
		t.Fatalf("600 blobs should have required more than one request, got %d", len(batchSizes))
	}
	if total != 600 {
		t.Fatalf("requests carried %d blobs total, want 600", total)
	}
}

func TestRootfsBlobClientPostRetries5xxNot4xx(t *testing.T) {
	t.Run("5xx is retried", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()
		c := newTestRootfsBlobClient(srv.URL)
		if _, err := c.Lease(context.Background(), "conv-1", []string{"sha256:a"}); err == nil {
			t.Fatal("Lease must eventually fail against a server that always 503s")
		}
		if got := hits.Load(); got != rootfsBlobAttempts {
			t.Fatalf("server was hit %d times, want %d", got, rootfsBlobAttempts)
		}
	})
	t.Run("4xx is not retried", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusBadRequest)
		}))
		defer srv.Close()
		c := newTestRootfsBlobClient(srv.URL)
		if _, err := c.Lease(context.Background(), "conv-1", []string{"sha256:a"}); err == nil {
			t.Fatal("Lease must fail against a 400 response")
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("server was hit %d times, want exactly 1 (no retry on 4xx)", got)
		}
	})
}
