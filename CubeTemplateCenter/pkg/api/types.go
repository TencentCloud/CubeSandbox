// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package api

import (
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

// BuildJobRequest is the payload sent by CubeMaster to submit a build job.
type BuildJobRequest struct {
	JobID           string                            `json:"job_id" binding:"required"`
	Request         *types.CreateTemplateFromImageReq `json:"request" binding:"required"`
	DownloadBaseURL string                            `json:"download_base_url"`
	EnvdSHA256      string                            `json:"envd_sha256"`
	EnvdData        []byte                            `json:"envd_data"`
}

// BuildJobResponse is the response returned to CubeMaster after accepting a build job.
type BuildJobResponse struct {
	Status string `json:"status"`
	JobID  string `json:"job_id"`
}

// ErrorResponse is a generic error response.
type ErrorResponse struct {
	Error string `json:"error"`
}

// ArtifactDeleteRequest is the payload sent by CubeMaster to delete an artifact.
type ArtifactDeleteRequest struct {
	ArtifactID string `json:"artifact_id" binding:"required"`
}

// ArtifactDeleteResponse is the response returned after deleting an artifact.
type ArtifactDeleteResponse struct {
	Status     string `json:"status"`
	ArtifactID string `json:"artifact_id"`
}

// ArtifactUploadResponse is the response returned after ingesting an ext4 upload.
type ArtifactUploadResponse struct {
	Status        string `json:"status"`
	ArtifactID    string `json:"artifact_id"`
	Ext4Path      string `json:"ext4_path"`
	Ext4SHA256    string `json:"ext4_sha256"`
	Ext4SizeBytes int64  `json:"ext4_size_bytes"`
}

// RootfsBlobDeleteRequest is the payload sent by CubeMaster's blob GC to
// delete one stored object of a layered EROFS rootfs blob.
type RootfsBlobDeleteRequest struct {
	ObjectKey string `json:"object_key" binding:"required"`
}

// RootfsBlobDeleteResponse is the response returned after deleting a rootfs
// blob object.
type RootfsBlobDeleteResponse struct {
	Status    string `json:"status"`
	ObjectKey string `json:"object_key"`
}
