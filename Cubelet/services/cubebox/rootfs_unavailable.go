// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/server/images/ext4image"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

var ensurePmemRootfsFn = ext4image.EnsurePmemRootfs

// noSpaceLeft reports a failure message caused by a full disk (ENOSPC).
func noSpaceLeft(msg string) bool {
	return strings.Contains(msg, "no space left") || strings.Contains(msg, "No space left")
}

// reportsPluginVolumeAttach is true when Master holds a plugin volume
// reservation for this Create and settles it only from the
// ExtVolumeAttachNotStarted / ExtVolumeCreateRolledBack flags.
func reportsPluginVolumeAttach(req *cubebox.RunCubeSandboxRequest) bool {
	return req.GetAnnotations()[cubebox.AnnotationPluginVolumeSources] != "" || resumeFromPauseSandboxID(req) != ""
}

// ensureRootfsBeforeVolumeAttach prepares every ext4 rootfs of a Create that
// carries a plugin volume reservation, before the create flow can attach a
// volume.
//
// The flow runs images and storage in parallel. A rootfs failure there can
// cancel a volume attach half way, and Master then cannot tell whether the
// volume is held, so it keeps the reservation and the next node gets ErrBusy.
// Failing here instead is reported as ExtVolumeAttachNotStarted, which lets
// Master release the reservation and try another node. Other creates keep the
// parallel download.
func ensureRootfsBeforeVolumeAttach(ctx context.Context, req *cubebox.RunCubeSandboxRequest) error {
	if !reportsPluginVolumeAttach(req) {
		return nil
	}
	for _, c := range req.GetContainers() {
		spec := c.GetImage()
		if spec.GetStorageMedia() != cubeimages.ImageStorageMediaType_ext4.String() {
			continue
		}
		// A shared-image-volume rootfs is not a pmem artifact on this node:
		// the create flow attaches it as a Cubestor image volume, so
		// preparing an artifact here would download a rootfs it never uses
		// and fail the create on a download the volume does not depend on.
		// EnsureImage and PullImage skip the same annotation.
		if sharedImageVolume(spec) != "" {
			continue
		}
		if err := ensurePmemRootfsFn(constants.WithImageSpec(ctx, spec), req.GetInstanceType(), spec.GetImage()); err != nil {
			return err
		}
	}
	return nil
}
