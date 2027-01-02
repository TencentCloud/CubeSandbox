// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

// AnnotationPluginVolumeSources carries the driver and state read by Master
// from volume records.
const AnnotationPluginVolumeSources = "plugin-volume-sources"

// AnnotationRuntimeVolumeHotplug is the Update annotation that carries one
// plugin volume to attach to a running sandbox. CubeMaster writes it and
// Cubelet reads it. It is not stored on the sandbox spec.
const AnnotationRuntimeVolumeHotplug = "cube.runtime.volume.hotplug"

// ExtPausePluginVolumeIDs is the complete JSON list of plugin volumes in a
// pause package, including volumes still referenced by the node after Pause.
const ExtPausePluginVolumeIDs = "cube-pause-plugin-volume-ids"

// ExtPauseRolledBack is set to "true" by Cubelet when a failed Pause left the
// sandbox as it was: a keep_vm Pause whose paused VM was resumed cleanly or
// whose shim failed before freezing the guest, or any Pause that failed in
// Cubelet before the guest was touched. Master treats the pause as retryable
// and aborts the pause binding instead of marking it FAILED.
const ExtPauseRolledBack = "cube-pause-rolled-back"

// ExtVolumeAttachNotStarted is set to "true" by Cubelet for a failed Create
// or Update(attach-volume) that never attempted to attach a plugin volume.
const ExtVolumeAttachNotStarted = "cube-volume-attach-not-started"

// ExtVolumeCreateRolledBack confirms that a failed Create or
// Update(attach-volume) released all of its plugin volume holds. The same
// response can carry node last-detach events.
const ExtVolumeCreateRolledBack = "cube-volume-create-rolled-back"

// ExtVolumeAttachStatus carries VolumeAttachStatusAttached or
// VolumeAttachStatusAbsent on Update(attach-volume-status) responses.
const ExtVolumeAttachStatus = "cube-volume-attach-status"

const (
	VolumeAttachStatusAttached = "attached"
	VolumeAttachStatusAbsent   = "absent"
)

// ExtVolumeCreateReportFailed confirms Create completed before Cubelet
// failed to collect the volume reference report.
const ExtVolumeCreateReportFailed = "cube-volume-create-report-failed"

// Create-from-pause did not fit this node.
const ExtResumeCapacityRejected = "cube.resume.capacity_rejected"

// ExtResumeRollbackPending preserves the original Create error while telling
// Master to reconcile this target before dispatching another resume.
const ExtResumeRollbackPending = "cube.resume.rollback_pending"
