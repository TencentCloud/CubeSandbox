// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

const replicaStorageConcurrency = 8
const replicaStorageTimeout = 10 * time.Second
const replicaStorageNodeTimeout = 3 * time.Second

type ReplicaStorageSizes struct {
	RootfsLogicalSizeBytes     *uint64 `json:"rootfsLogicalSizeBytes"`
	RootfsAllocatedSizeBytes   *uint64 `json:"rootfsAllocatedSizeBytes"`
	MemoryAllocatedSizeBytes   *uint64 `json:"memoryAllocatedSizeBytes"`
	MetadataAllocatedSizeBytes *uint64 `json:"metadataAllocatedSizeBytes"`
	TotalAllocatedSizeBytes    *uint64 `json:"totalAllocatedSizeBytes"`
}

type ReplicaStorageError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type ReplicaStorage struct {
	NodeID              string               `json:"nodeID"`
	NodeIP              string               `json:"nodeIP"`
	Status              string               `json:"status"`
	Backend             string               `json:"backend"`
	Storage             *ReplicaStorageSizes `json:"storage"`
	AllocationSemantics string               `json:"allocationSemantics,omitempty"`
	CollectedAt         string               `json:"collectedAt,omitempty"`
	Warnings            []string             `json:"warnings,omitempty"`
	Error               *ReplicaStorageError `json:"error,omitempty"`
}

type TemplateReplicaStorage struct {
	TemplateID string           `json:"templateID"`
	Replicas   []ReplicaStorage `json:"replicas"`
}

type snapshotStorageQuery func(context.Context, string, *cubebox.GetLocalSnapshotRequest) (*cubebox.GetLocalSnapshotResponse, error)

// CollectTemplateReplicaStorage preserves replica order, bounds both fan-out
// and the whole query, and represents unavailable nodes in their own results.
func CollectTemplateReplicaStorage(ctx context.Context, info *TemplateInfo) *TemplateReplicaStorage {
	return collectTemplateReplicaStorage(ctx, info, func(ctx context.Context, host string, req *cubebox.GetLocalSnapshotRequest) (*cubebox.GetLocalSnapshotResponse, error) {
		return cubelet.GetLocalSnapshot(ctx, cubelet.GetCubeletAddr(host), req)
	})
}

func collectTemplateReplicaStorage(ctx context.Context, info *TemplateInfo, query snapshotStorageQuery) *TemplateReplicaStorage {
	ctx, cancel := context.WithTimeout(ctx, replicaStorageTimeout)
	defer cancel()
	out := &TemplateReplicaStorage{TemplateID: info.TemplateID, Replicas: make([]ReplicaStorage, len(info.Replicas))}
	jobs := make(chan int)
	var workers sync.WaitGroup
	for worker := 0; worker < min(replicaStorageConcurrency, len(info.Replicas)); worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := range jobs {
				out.Replicas[i] = collectReplicaStorage(ctx, info, info.Replicas[i], query)
			}
		}()
	}
	for i := range info.Replicas {
		jobs <- i
	}
	close(jobs)
	workers.Wait()
	return out
}

func collectReplicaStorage(ctx context.Context, info *TemplateInfo, replica ReplicaStatus, query snapshotStorageQuery) ReplicaStorage {
	backend, backendErr := constants.NormalizeSnapshotBackend(firstNonEmpty(info.StorageBackend, info.Backend))
	out := ReplicaStorage{NodeID: replica.NodeID, NodeIP: replica.NodeIP, Status: replica.Status, Backend: backend}
	fail := func(code, message string) ReplicaStorage {
		out.Error = &ReplicaStorageError{Code: code, Message: message}
		return out
	}
	if backendErr != nil {
		out.Backend = firstNonEmpty(info.StorageBackend, info.Backend)
		return fail("UNSUPPORTED_BACKEND", "Template storage backend is not recognized")
	}
	if replica.Status != ReplicaStatusReady {
		return fail("REPLICA_NOT_READY", "Replica is not ready for storage inspection")
	}
	if ctx.Err() != nil {
		return fail("COLLECTION_TIMEOUT", "Storage collection deadline exceeded or request canceled")
	}
	if strings.TrimSpace(replica.NodeIP) == "" {
		return fail("CUBELET_UNAVAILABLE", "Replica has no node address")
	}
	snapshotID := info.TemplateID
	// JFS replicas use a host-compatible catalog variant, not the logical ID.
	if backend == constants.SnapshotBackendJFS && replica.TemplateVariantID != "" {
		snapshotID = replica.TemplateVariantID
	}
	nodeCtx, cancel := context.WithTimeout(ctx, replicaStorageNodeTimeout)
	defer cancel()
	response, err := query(nodeCtx, replica.NodeIP, &cubebox.GetLocalSnapshotRequest{SnapshotID: snapshotID, Backend: backend, IncludeStorage: true})
	if nodeCtx.Err() != nil {
		return fail("COLLECTION_TIMEOUT", "Storage collection deadline exceeded or request canceled")
	}
	if err != nil {
		return fail("CUBELET_UNAVAILABLE", "Failed to query Cubelet")
	}
	if response == nil || response.Ret == nil {
		return fail("COLLECTION_FAILED", "Cubelet returned an invalid response")
	}
	if response.Ret.RetCode != errorcode.ErrorCode_Success {
		if response.Ret.RetCode == errorcode.ErrorCode_PreConditionFailed {
			return fail("SNAPSHOT_NOT_FOUND", "Local snapshot is missing")
		}
		return fail("COLLECTION_FAILED", "Cubelet could not inspect the local snapshot")
	}
	snapshot := response.Snapshot
	if snapshot == nil || snapshot.SnapshotID != snapshotID {
		return fail("COLLECTION_FAILED", "Cubelet returned a missing or mismatched snapshot")
	}
	if snapshot.Backend != "" && snapshot.Backend != backend {
		return fail("COLLECTION_FAILED", "Cubelet returned a different storage backend")
	}
	out.Storage = &ReplicaStorageSizes{}
	// Zero in a legacy catalog means unknown, not an empty rootfs.
	if snapshot.RootfsSizeBytes > 0 {
		value := snapshot.RootfsSizeBytes
		out.Storage.RootfsLogicalSizeBytes = &value
	} else {
		out.Warnings = append(out.Warnings, "Logical rootfs size is not recorded in the local catalog")
	}
	out.CollectedAt = time.Now().UTC().Format(time.RFC3339Nano)
	out.AllocationSemantics = "unsupported"
	if usage := response.Storage; usage != nil {
		out.Storage.RootfsAllocatedSizeBytes = usage.RootfsAllocatedSizeBytes
		out.Storage.MemoryAllocatedSizeBytes = usage.MemoryAllocatedSizeBytes
		out.Storage.MetadataAllocatedSizeBytes = usage.MetadataAllocatedSizeBytes
		out.Storage.TotalAllocatedSizeBytes = usage.TotalAllocatedSizeBytes
		out.AllocationSemantics = usage.AllocationSemantics
		out.Warnings = append(out.Warnings, usage.Warnings...)
		if usage.CollectedAt != "" {
			out.CollectedAt = usage.CollectedAt
		}
	} else {
		out.Warnings = append(out.Warnings, "Cubelet does not support allocated storage inspection; upgrade Cubelet to enable it")
	}
	return out
}
