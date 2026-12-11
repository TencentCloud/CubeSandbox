// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/restoreplace"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

// RootfsArtifactFormatResolver returns the rootfs format of a rootfs
// artifact ("erofs" or "ext4"). templatecenter installs it during CubeMaster
// initialization; this package cannot import templatecenter.
type RootfsArtifactFormatResolver func(ctx context.Context, artifactID string) (string, error)

var rootfsArtifactFormatResolver RootfsArtifactFormatResolver

// SetRootfsArtifactFormatResolver installs the artifact format lookup.
func SetRootfsArtifactFormatResolver(resolver RootfsArtifactFormatResolver) {
	rootfsArtifactFormatResolver = resolver
}

// pauseRootfsFormat returns the rootfs format of the artifact a pause binding
// pins: "erofs", or "" for ext4 or when nothing is pinned (or no resolver is
// installed). A failed lookup returns its error: the format is then unknown.
func pauseRootfsFormat(ctx context.Context, rec *pausesnap.Record) (string, error) {
	if rec == nil || rootfsArtifactFormatResolver == nil {
		return "", nil
	}
	artifactID := strings.TrimSpace(rec.RootfsArtifactID)
	if artifactID == "" {
		return "", nil
	}
	format, err := rootfsArtifactFormatResolver(ctx, artifactID)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(strings.TrimSpace(format), "erofs") {
		return "erofs", nil
	}
	return "", nil
}

// resumePlacementInput is pauseResumePlacementInput plus the rootfs format of
// the artifact the pause pinned, which decides the format even when the
// create spec is missing: a cross-node target must be able to prepare that
// rootfs. When the format cannot be read and the create spec does not name
// one, the resume is held on its origin rather than placed on a peer that
// may not run it. requestedScope is the caller's distribution_scope.
func resumePlacementInput(ctx context.Context, rec *pausesnap.Record, instanceType string, createReq *types.CreateCubeSandboxReq, requestedScope []string) restoreplace.Input {
	in := pauseResumePlacementInput(rec, instanceType, createReq, requestedScope)
	format, err := pauseRootfsFormat(ctx, rec)
	if err != nil {
		sandboxID := ""
		if rec != nil {
			sandboxID = rec.SandboxID
		}
		log.G(ctx).Warnf("resume: rootfs format of the artifact pinned for sandbox %s: %v", sandboxID, err)
		if in.ReqRes.RequiredRootfsFormat() == "" {
			in.RootfsFormatUnknown = true
		}
	}
	in.RootfsFormat = format
	return in
}
