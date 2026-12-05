// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

const (
	RuntimeVolumeAttachAction     = "attachRuntimeVolume"
	AnnotationRuntimeVolumeAttach = "cube-runtime-volume-attach"
	ExtRuntimeVolumeAttachResult  = "cube-runtime-volume-attach-result"
	// AnnotationRuntimeVolumeRestoreMounts is set by Master from a frozen
	// snapshot request, after filtering caller-provided annotations.
	AnnotationRuntimeVolumeRestoreMounts = "cube-runtime-volume-restore-mounts"
)

// RuntimeVolumeAttachBinding identifies one Master request and its selected
// Cubelet execution. ExecutionID is checked by Cubelet and never sent to Shim.
type RuntimeVolumeAttachBinding struct {
	SandboxID      string `json:"sandbox_id"`
	RequestID      string `json:"request_id"`
	ExecutionID    string `json:"execution_id"`
	VolumeID       string `json:"volume_id"`
	ContainerPath  string `json:"container_path"`
	VolumeRecordID uint64 `json:"volume_record_id"`
	Readonly       bool   `json:"readonly"`
}

// RuntimeVolumeAttachRequest is private Master-to-Cubelet metadata. Driver and
// PrivateData come from the VolumeRecord reserved by Master, not the caller.
type RuntimeVolumeAttachRequest struct {
	Binding     RuntimeVolumeAttachBinding `json:"binding"`
	Driver      string                     `json:"driver"`
	PrivateData string                     `json:"private_data"`
}

// RuntimeVolumeAttachResult describes the original binding: published confirms
// the mount; not_started proves the attempt never prepared storage or sent an
// attach RPC to Shim.
// Other or missing outcomes leave Master's reservation unresolved.
type RuntimeVolumeAttachResult struct {
	Binding RuntimeVolumeAttachBinding `json:"binding"`
	Outcome string                     `json:"outcome"`
}

// RuntimeVolumeRestoreMount identifies a saved hot-plug device without
// carrying an earlier execution's request receipt into the restored VM.
type RuntimeVolumeRestoreMount struct {
	VolumeID       string `json:"volume_id"`
	VolumeRecordID uint64 `json:"volume_record_id"`
	ContainerPath  string `json:"container_path"`
	Readonly       bool   `json:"readonly"`
}
