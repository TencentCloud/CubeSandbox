// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package templatecenter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func storageSuccess(req *cubebox.GetLocalSnapshotRequest) *cubebox.GetLocalSnapshotResponse {
	return &cubebox.GetLocalSnapshotResponse{Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_Success}, Snapshot: &cubebox.LocalSnapshotInfo{SnapshotID: req.SnapshotID, Backend: req.Backend, RootfsSizeBytes: 1 << 30}}
}

func TestReplicaStorageBackendsAndLegacy(t *testing.T) {
	for _, backend := range []string{"xfs", "cubecow", "jfs", "cubestor"} {
		t.Run(backend, func(t *testing.T) {
			info := &TemplateInfo{TemplateID: "tpl", StorageBackend: backend, Replicas: []ReplicaStatus{{NodeID: "node", NodeIP: "127.0.0.1", Status: ReplicaStatusReady, TemplateVariantID: "variant"}}}
			out := collectTemplateReplicaStorage(context.Background(), info, func(ctx context.Context, addr string, req *cubebox.GetLocalSnapshotRequest) (*cubebox.GetLocalSnapshotResponse, error) {
				assert.True(t, req.IncludeStorage)
				assert.NotEmpty(t, addr)
				deadline, ok := ctx.Deadline()
				assert.True(t, ok)
				assert.LessOrEqual(t, time.Until(deadline), replicaStorageNodeTimeout)
				if backend == "jfs" {
					assert.Equal(t, "variant", req.SnapshotID)
				} else {
					assert.Equal(t, "tpl", req.SnapshotID)
				}
				return storageSuccess(req), nil
			})
			require.Len(t, out.Replicas, 1)
			got := out.Replicas[0]
			require.Nil(t, got.Error)
			require.NotEmpty(t, got.CollectedAt)
			require.EqualValues(t, 1<<30, *got.Storage.RootfsLogicalSizeBytes)
			require.Nil(t, got.Storage.RootfsAllocatedSizeBytes)
			require.Nil(t, got.Storage.TotalAllocatedSizeBytes)
			require.NotEmpty(t, got.Warnings)
			encoded, err := json.Marshal(got)
			require.NoError(t, err)
			require.Contains(t, string(encoded), `"rootfsAllocatedSizeBytes":null`)
		})
	}
}

func TestReplicaStorageRemovedS3Backend(t *testing.T) {
	info := &TemplateInfo{TemplateID: "tpl", StorageBackend: "s3"}
	replica := ReplicaStatus{NodeID: "node", NodeIP: "127.0.0.1", Status: ReplicaStatusReady}
	got := collectReplicaStorage(context.Background(), info, replica, func(context.Context, string, *cubebox.GetLocalSnapshotRequest) (*cubebox.GetLocalSnapshotResponse, error) {
		t.Fatal("removed backend must not reach Cubelet")
		return nil, nil
	})
	require.Equal(t, "s3", got.Backend)
	require.NotNil(t, got.Error)
	require.Equal(t, "UNSUPPORTED_BACKEND", got.Error.Code)
	require.Nil(t, got.Storage)
}

func TestReplicaStoragePartialFailures(t *testing.T) {
	info := &TemplateInfo{TemplateID: "tpl", Replicas: []ReplicaStatus{
		{NodeID: "ok", NodeIP: "ok", Status: ReplicaStatusReady},
		{NodeID: "down", NodeIP: "down", Status: ReplicaStatusReady},
		{NodeID: "missing", NodeIP: "missing", Status: ReplicaStatusReady},
		{NodeID: "pending", NodeIP: "pending", Status: "CREATING"},
		{NodeID: "invalid", NodeIP: "invalid", Status: ReplicaStatusReady},
		{NodeID: "no-address", Status: ReplicaStatusReady},
	}}
	out := collectTemplateReplicaStorage(context.Background(), info, func(_ context.Context, addr string, req *cubebox.GetLocalSnapshotRequest) (*cubebox.GetLocalSnapshotResponse, error) {
		switch {
		case len(addr) >= 4 && addr[:4] == "down":
			return nil, errors.New("connection refused")
		case len(addr) >= 7 && addr[:7] == "missing":
			return &cubebox.GetLocalSnapshotResponse{Ret: &errorcode.Ret{RetCode: errorcode.ErrorCode_PreConditionFailed}}, nil
		case len(addr) >= 7 && addr[:7] == "invalid":
			return nil, nil
		}
		rsp := storageSuccess(req)
		zero := uint64(0)
		rsp.Storage = &cubebox.SnapshotStorageUsage{RootfsAllocatedSizeBytes: &zero, AllocationSemantics: "referenced", Warnings: []string{"shared extents"}, CollectedAt: "2026-12-11T00:00:00Z"}
		return rsp, nil
	})
	require.Len(t, out.Replicas, 6)
	require.Nil(t, out.Replicas[0].Error)
	require.NotNil(t, out.Replicas[0].Storage.RootfsAllocatedSizeBytes)
	require.EqualValues(t, 0, *out.Replicas[0].Storage.RootfsAllocatedSizeBytes)
	for i, code := range []string{"CUBELET_UNAVAILABLE", "SNAPSHOT_NOT_FOUND", "REPLICA_NOT_READY", "COLLECTION_FAILED", "CUBELET_UNAVAILABLE"} {
		require.Equal(t, info.Replicas[i+1].NodeID, out.Replicas[i+1].NodeID)
		require.Equal(t, code, out.Replicas[i+1].Error.Code)
		require.Nil(t, out.Replicas[i+1].Storage)
	}
}

func TestReplicaStorageConcurrencyAndCancellation(t *testing.T) {
	info := &TemplateInfo{TemplateID: "tpl"}
	for i := 0; i < 40; i++ {
		info.Replicas = append(info.Replicas, ReplicaStatus{NodeID: fmt.Sprint(i), NodeIP: "127.0.0.1", Status: ReplicaStatusReady})
	}
	var active, peak, calls atomic.Int32
	entered := make(chan struct{}, replicaStorageConcurrency)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan *TemplateReplicaStorage, 1)
	go func() {
		done <- collectTemplateReplicaStorage(ctx, info, func(ctx context.Context, _ string, _ *cubebox.GetLocalSnapshotRequest) (*cubebox.GetLocalSnapshotResponse, error) {
			n := active.Add(1)
			defer active.Add(-1)
			calls.Add(1)
			for {
				old := peak.Load()
				if n <= old || peak.CompareAndSwap(old, n) {
					break
				}
			}
			entered <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		})
	}()
	for i := 0; i < replicaStorageConcurrency; i++ {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("workers did not start")
		}
	}
	cancel()
	select {
	case out := <-done:
		require.Len(t, out.Replicas, 40)
		for _, r := range out.Replicas {
			require.Equal(t, "COLLECTION_TIMEOUT", r.Error.Code)
		}
	case <-time.After(time.Second):
		t.Fatal("collection did not cancel")
	}
	require.EqualValues(t, replicaStorageConcurrency, peak.Load())
	require.EqualValues(t, replicaStorageConcurrency, calls.Load())
}

func TestReplicaStorageEmptyAndMalformed(t *testing.T) {
	out := collectTemplateReplicaStorage(context.Background(), &TemplateInfo{TemplateID: "tpl"}, nil)
	data, err := json.Marshal(out)
	require.NoError(t, err)
	require.Contains(t, string(data), `"replicas":[]`)
	for _, kind := range []string{"backend", "snapshot", "ret", "zero"} {
		t.Run(kind, func(t *testing.T) {
			info := &TemplateInfo{TemplateID: "tpl", Replicas: []ReplicaStatus{{NodeIP: "node", Status: ReplicaStatusReady}}}
			got := collectTemplateReplicaStorage(context.Background(), info, func(_ context.Context, _ string, req *cubebox.GetLocalSnapshotRequest) (*cubebox.GetLocalSnapshotResponse, error) {
				rsp := storageSuccess(req)
				switch kind {
				case "backend":
					rsp.Snapshot.Backend = "s3"
				case "snapshot":
					rsp.Snapshot.SnapshotID = "wrong"
				case "ret":
					rsp.Ret = nil
				case "zero":
					rsp.Snapshot.RootfsSizeBytes = 0
				}
				return rsp, nil
			}).Replicas[0]
			if kind == "zero" {
				require.Nil(t, got.Storage.RootfsLogicalSizeBytes)
			} else {
				require.Equal(t, "COLLECTION_FAILED", got.Error.Code)
			}
		})
	}
}
