// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package types

import (
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// RootfsBlobLeaseRequest asks CubeMaster to look up the layer blobs a layered
// EROFS build may reuse and hold the stored ones for the build
// (POST /internal/template/rootfs-blobs/lease).
type RootfsBlobLeaseRequest struct {
	ConverterID string   `json:"converter_id"`
	DiffIDs     []string `json:"diff_ids"`
	// LeaseSeconds is how long to hold the blobs; zero means the default.
	// CubeMaster caps it. Repeating the request renews the lease.
	LeaseSeconds int64 `json:"lease_seconds,omitempty"`
}

// RootfsBlobLeaseResult is the outcome for one requested layer.
type RootfsBlobLeaseResult struct {
	DiffID string `json:"diff_id"`
	// Status is "available" (Blob is stored and held until LeaseUntil),
	// "missing" (convert and upload the layer) or "deleting" (the blob GC is
	// deleting the object: neither reuse it nor upload to its key until the
	// lookup stops reporting it).
	Status string `json:"status"`
	// Revived reports that the blob was waiting for deletion and the lease
	// made it available again; Stat the object before reusing it.
	Revived    bool                 `json:"revived,omitempty"`
	Blob       *rootfsmanifest.Blob `json:"blob,omitempty"`
	LeaseUntil *time.Time           `json:"lease_until,omitempty"`
}

// RootfsBlobLeaseResponse lists one result per requested diff id, in order.
type RootfsBlobLeaseResponse struct {
	Blobs []RootfsBlobLeaseResult `json:"blobs"`
}

// RootfsAbandonedBlob is one object a failed layered EROFS build may have
// stored.
type RootfsAbandonedBlob struct {
	Role string `json:"role"`
	rootfsmanifest.Blob
}

// RootfsBlobAbandonRequest hands the objects a failed build stored to the
// blob GC (POST /internal/template/rootfs-blobs/abandon).
type RootfsBlobAbandonRequest struct {
	ArtifactID  string                `json:"artifact_id"`
	ConverterID string                `json:"converter_id"`
	Blobs       []RootfsAbandonedBlob `json:"blobs"`
}
