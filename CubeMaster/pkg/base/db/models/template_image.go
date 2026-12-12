// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package models

import (
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"gorm.io/gorm"
)

type RootfsArtifact struct {
	gorm.Model
	ArtifactID              string `json:"artifact_id" gorm:"column:artifact_id"`
	TemplateSpecFingerprint string `json:"template_spec_fingerprint" gorm:"column:template_spec_fingerprint"`
	SourceImageRef          string `json:"source_image_ref" gorm:"column:source_image_ref"`
	SourceImageDigest       string `json:"source_image_digest" gorm:"column:source_image_digest"`
	MasterNodeID            string `json:"master_node_id" gorm:"column:master_node_id"`
	MasterNodeIP            string `json:"master_node_ip" gorm:"column:master_node_ip"`
	Ext4Path                string `json:"ext4_path" gorm:"column:ext4_path"`
	Ext4SHA256              string `json:"ext4_sha256" gorm:"column:ext4_sha256"`
	Ext4SizeBytes           int64  `json:"ext4_size_bytes" gorm:"column:ext4_size_bytes"`
	ImageConfigJSON         string `json:"image_config_json" gorm:"column:image_config_json"`
	GeneratedRequestJSON    string `json:"generated_request_json" gorm:"column:generated_request_json"`
	WritableLayerSize       string `json:"writable_layer_size" gorm:"column:writable_layer_size"`
	DownloadToken           string `json:"download_token" gorm:"column:download_token"`
	// ArtifactURL is the S3/MinIO presigned download URL persisted at build time.
	// CubeMaster/TC may re-sign it when proxying downloads, but Cubelets now
	// receive the stable CubeMaster download endpoint rather than this raw URL.
	ArtifactURL string `json:"artifact_url" gorm:"column:artifact_url"`
	// StorageBackend is "s3", "fs", or empty (legacy: infer from ArtifactURL).
	StorageBackend string `json:"storage_backend" gorm:"column:storage_backend"`
	// ObjectKey is the blobstore key. Empty means derive [prefix/]id.ext4.
	ObjectKey  string `json:"object_key" gorm:"column:object_key"`
	Status     string `json:"status" gorm:"column:status"`
	LastError  string `json:"last_error" gorm:"column:last_error"`
	GCDeadline int64  `json:"gc_deadline" gorm:"column:gc_deadline"`

	// CubeEgress CA bake metadata (see design/cube-egress-ca-bake.md).
	// Used for audit/triage; the artifact reuse cache key folds
	// CubeEgressCAFingerprint into TemplateSpecFingerprint, so a CA
	// rotation invalidates stale artifacts automatically.
	CubeEgressCABaked          bool   `json:"cube_egress_ca_baked" gorm:"column:cube_egress_ca_baked"`
	CubeEgressCAFingerprint    string `json:"cube_egress_ca_fingerprint" gorm:"column:cube_egress_ca_fingerprint"`
	CubeEgressCATargetsWritten int    `json:"cube_egress_ca_targets_written" gorm:"column:cube_egress_ca_targets_written"`

	// RootfsFormat is "ext4" (the Ext4* columns describe one image file) or
	// "erofs" (RootfsManifest lists the blobs in t_cube_rootfs_blob). Rows
	// written before the column existed read as ext4.
	RootfsFormat         string `json:"rootfs_format" gorm:"column:rootfs_format;default:ext4"`
	RootfsManifest       string `json:"rootfs_manifest" gorm:"column:rootfs_manifest"`
	RootfsManifestDigest string `json:"rootfs_manifest_digest" gorm:"column:rootfs_manifest_digest"`
}

func (RootfsArtifact) TableName() string {
	return constants.RootfsArtifactTableName
}

// RootfsBlob is one stored object of a layered EROFS rootfs artifact. Layer
// blobs are shared by every artifact built with the same converter that has
// the layer; meta and inject blobs belong to one artifact. Status moves
// AVAILABLE -> DELETE_PENDING once no artifact links the blob, and the blob
// GC moves an expired one to DELETING before it deletes the object and then
// the row.
type RootfsBlob struct {
	ID                  uint       `json:"id" gorm:"column:id;primaryKey"`
	BlobKey             string     `json:"blob_key" gorm:"column:blob_key;size:255;uniqueIndex:uniq_rootfs_blob_key"`
	Role                string     `json:"role" gorm:"column:role"`
	ConverterID         string     `json:"converter_id" gorm:"column:converter_id"`
	DiffID              string     `json:"diff_id" gorm:"column:diff_id"`
	SHA256              string     `json:"sha256" gorm:"column:sha256"`
	SizeBytes           int64      `json:"size_bytes" gorm:"column:size_bytes"`
	CompressedSizeBytes int64      `json:"compressed_size_bytes" gorm:"column:compressed_size_bytes"`
	ObjectKey           string     `json:"object_key" gorm:"column:object_key"`
	Status              string     `json:"status" gorm:"column:status"`
	DeletePendingAt     *time.Time `json:"delete_pending_at" gorm:"column:delete_pending_at"`
	// LeaseUntil holds the blob for a build that decided to reuse it: the
	// blob GC does not delete a blob whose lease has not expired.
	LeaseUntil     *time.Time `json:"lease_until" gorm:"column:lease_until"`
	DeleteAttempts int        `json:"delete_attempts" gorm:"column:delete_attempts"`
	CreatedAt      time.Time  `json:"created_at" gorm:"column:created_at"`
	UpdatedAt      time.Time  `json:"updated_at" gorm:"column:updated_at"`
}

func (RootfsBlob) TableName() string {
	return constants.RootfsBlobTableName
}

// RootfsArtifactBlob links an artifact to one of its blobs at its position
// in the composite image (0 is meta, then layers bottom first, inject last).
type RootfsArtifactBlob struct {
	ID         uint      `json:"id" gorm:"column:id;primaryKey"`
	ArtifactID string    `json:"artifact_id" gorm:"column:artifact_id;size:128;uniqueIndex:uniq_rootfs_artifact_blob_index,priority:1"`
	BlobIndex  int       `json:"blob_index" gorm:"column:blob_index;uniqueIndex:uniq_rootfs_artifact_blob_index,priority:2"`
	Role       string    `json:"role" gorm:"column:role"`
	BlobKey    string    `json:"blob_key" gorm:"column:blob_key;size:255;index:idx_rootfs_artifact_blob_key"`
	CreatedAt  time.Time `json:"created_at" gorm:"column:created_at"`
}

func (RootfsArtifactBlob) TableName() string {
	return constants.RootfsArtifactBlobTableName
}

type TemplateImageJob struct {
	gorm.Model
	JobID                   string `json:"job_id" gorm:"column:job_id"`
	TemplateID              string `json:"template_id" gorm:"column:template_id"`
	RequestID               string `json:"request_id" gorm:"column:request_id"`
	SandboxID               string `json:"sandbox_id" gorm:"column:sandbox_id"`
	ResourceType            string `json:"resource_type" gorm:"column:resource_type"`
	ResourceID              string `json:"resource_id" gorm:"column:resource_id"`
	AttemptNo               int32  `json:"attempt_no" gorm:"column:attempt_no"`
	RetryOfJobID            string `json:"retry_of_job_id" gorm:"column:retry_of_job_id"`
	Operation               string `json:"operation" gorm:"column:operation"`
	RedoMode                string `json:"redo_mode" gorm:"column:redo_mode"`
	RedoScopeJSON           string `json:"redo_scope_json" gorm:"column:redo_scope_json"`
	ResumePhase             string `json:"resume_phase" gorm:"column:resume_phase"`
	NodeID                  string `json:"node_id" gorm:"column:node_id"`
	NodeIP                  string `json:"node_ip" gorm:"column:node_ip"`
	SnapshotPath            string `json:"snapshot_path" gorm:"column:snapshot_path"`
	ArtifactID              string `json:"artifact_id" gorm:"column:artifact_id"`
	TemplateSpecFingerprint string `json:"template_spec_fingerprint" gorm:"column:template_spec_fingerprint"`
	SourceImageRef          string `json:"source_image_ref" gorm:"column:source_image_ref"`
	SourceImageDigest       string `json:"source_image_digest" gorm:"column:source_image_digest"`
	WritableLayerSize       string `json:"writable_layer_size" gorm:"column:writable_layer_size"`
	InstanceType            string `json:"instance_type" gorm:"column:instance_type"`
	NetworkType             string `json:"network_type" gorm:"column:network_type"`
	Status                  string `json:"status" gorm:"column:status"`
	Phase                   string `json:"phase" gorm:"column:phase"`
	Progress                int32  `json:"progress" gorm:"column:progress"`
	ErrorMessage            string `json:"error_message" gorm:"column:error_message"`
	ExpectedNodeCount       int32  `json:"expected_node_count" gorm:"column:expected_node_count"`
	ReadyNodeCount          int32  `json:"ready_node_count" gorm:"column:ready_node_count"`
	FailedNodeCount         int32  `json:"failed_node_count" gorm:"column:failed_node_count"`
	TemplateStatus          string `json:"template_status" gorm:"column:template_status"`
	ArtifactStatus          string `json:"artifact_status" gorm:"column:artifact_status"`
	PullTotalBytes          int64  `json:"pull_total_bytes" gorm:"column:pull_total_bytes"`
	PullDownloadedBytes     int64  `json:"pull_downloaded_bytes" gorm:"column:pull_downloaded_bytes"`
	PullTotalLayers         int32  `json:"pull_total_layers" gorm:"column:pull_total_layers"`
	PullCompletedLayers     int32  `json:"pull_completed_layers" gorm:"column:pull_completed_layers"`
	PullSpeedBPS            int64  `json:"pull_speed_bps" gorm:"column:pull_speed_bps"`
	RequestJSON             string `json:"request_json" gorm:"column:request_json"`
	ResultJSON              string `json:"result_json" gorm:"column:result_json"`
}

func (TemplateImageJob) TableName() string {
	return constants.TemplateImageJobTableName
}
