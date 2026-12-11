// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore/configenv"
)

// EnvRootfsFormat selects the rootfs format of new template builds: "erofs"
// builds layered EROFS artifacts, anything else (including unset) builds
// ext4. EROFS needs an artifact object store (s3 with complete CUBE_S3_*
// credentials, or fs); with local-disk artifacts builds stay ext4. The switch
// only affects builds submitted after a change: existing artifacts of either
// format keep working.
const EnvRootfsFormat = "CUBE_ROOTFS_FORMAT"

var rootfsFormatWarnOnce sync.Map

// warnRootfsFormatOnce logs one warning per distinct message for the life of
// the process: the switch is read on every submit.
func warnRootfsFormatOnce(ctx context.Context, msg string) {
	if _, loaded := rootfsFormatWarnOnce.LoadOrStore(msg, struct{}{}); !loaded {
		log.G(ctx).Warnf("%s", msg)
	}
}

// artifactObjectStoreConfigured reports whether artifacts go to an object
// store EROFS blobs can live in: the fs store, or s3 with complete
// credentials. Without one artifacts stay on local disk.
var artifactObjectStoreConfigured = func() bool {
	if configenv.ArtifactStoreBackend() == "fs" {
		return true
	}
	return configenv.ParseArtifactS3().Enabled
}

// rootfsFormatForNewBuilds returns the format a build submitted now must
// produce: RootfsFormatEROFS when CUBE_ROOTFS_FORMAT=erofs and an artifact
// object store is configured, RootfsFormatExt4 otherwise.
func rootfsFormatForNewBuilds(ctx context.Context) string {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(EnvRootfsFormat)))
	switch raw {
	case "", RootfsFormatExt4:
		return RootfsFormatExt4
	case RootfsFormatEROFS:
		if !artifactObjectStoreConfigured() {
			warnRootfsFormatOnce(ctx, EnvRootfsFormat+"=erofs needs an artifact object store (s3 with CUBE_S3_* credentials, or fs); building ext4")
			return RootfsFormatExt4
		}
		return RootfsFormatEROFS
	default:
		warnRootfsFormatOnce(ctx, EnvRootfsFormat+"="+raw+" is not ext4 or erofs; building ext4")
		return RootfsFormatExt4
	}
}

// applyRootfsFormat stamps the format of a new build onto its request before
// the job snapshot is persisted, replacing whatever the caller sent. Ext4
// stays implicit (empty) so ext4 requests, and their fingerprints, are
// byte-identical to those of builds from before formats existed.
func applyRootfsFormat(ctx context.Context, req *types.CreateTemplateFromImageReq) {
	if req == nil {
		return
	}
	req.RootfsFormat = ""
	if rootfsFormatForNewBuilds(ctx) == RootfsFormatEROFS {
		req.RootfsFormat = RootfsFormatEROFS
	}
}

// requestRootfsFormat returns the format a build request asked for; requests
// without one are ext4.
func requestRootfsFormat(req *types.CreateTemplateFromImageReq) string {
	if req != nil && strings.EqualFold(strings.TrimSpace(req.RootfsFormat), RootfsFormatEROFS) {
		return RootfsFormatEROFS
	}
	return RootfsFormatExt4
}

// artifactRootfsFormat returns the format of an artifact row; rows written
// before the column existed are ext4.
func artifactRootfsFormat(record *models.RootfsArtifact) string {
	if record != nil && strings.EqualFold(strings.TrimSpace(record.RootfsFormat), RootfsFormatEROFS) {
		return RootfsFormatEROFS
	}
	return RootfsFormatExt4
}

// isEROFSArtifact reports whether record is a layered EROFS artifact: it has
// no ext4 image, and its Ext4SHA256 holds a layout digest.
func isEROFSArtifact(record *models.RootfsArtifact) bool {
	return artifactRootfsFormat(record) == RootfsFormatEROFS
}

// errRootfsArtifactNotExt4 rejects ext4 download requests for an EROFS
// artifact: it has no single image file; nodes fetch it through its manifest.
var errRootfsArtifactNotExt4 = errors.New("rootfs artifact is a layered EROFS artifact with no ext4 image")

// ErrNoRootfsFormatNodes reports that a template needs a rootfs format no
// node in its scope supports. Building or distributing it anyway could only
// fail, and falling back to ext4 would silently undo a format the operator
// turned on, so the work fails up front instead.
var ErrNoRootfsFormatNodes = errors.New("no node in scope supports the rootfs format")

// filterTargetsForRootfsFormat keeps the nodes that can run a rootfs of
// format. Nodes that cannot are left out of the target set entirely, so a
// template does not turn partially ready over them and the replica sweep does
// not keep failing on them; once a node reports the format it is a target
// again. When every node is left out it returns ErrNoRootfsFormatNodes, so
// the caller reports the real cause rather than an empty target set.
func filterTargetsForRootfsFormat(ctx context.Context, format string, targets []*node.Node) ([]*node.Node, error) {
	if format != RootfsFormatEROFS {
		return targets, nil
	}
	out := make([]*node.Node, 0, len(targets))
	var skipped []string
	for _, n := range targets {
		if nodemeta.NodeSupportsRootfsFormat(n, format) {
			out = append(out, n)
			continue
		}
		if n != nil {
			skipped = append(skipped, n.ID())
		}
	}
	if len(skipped) == 0 {
		return out, nil
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no node in scope reports %s=%s (%d node(s) checked: %s)",
			ErrNoRootfsFormatNodes, nodemeta.ComponentCubeletRootfsFormats, format, len(skipped), strings.Join(skipped, ","))
	}
	log.G(ctx).Infof("rootfs format %s: skipping %d node(s) that do not report %s=%s: %s",
		format, len(skipped), nodemeta.ComponentCubeletRootfsFormats, format, strings.Join(skipped, ","))
	return out, nil
}

// RootfsArtifactFormat returns the format of the artifact artifactID, for
// callers that only know the artifact id (a pause binding, a snapshot row).
// A missing row or an empty id reads as ext4; soft-deleted rows still count.
func RootfsArtifactFormat(ctx context.Context, artifactID string) (string, error) {
	artifactID = strings.TrimSpace(artifactID)
	if artifactID == "" || !isReady() {
		return RootfsFormatExt4, nil
	}
	var rows []models.RootfsArtifact
	if err := store.db.WithContext(ctx).Unscoped().Table(constants.RootfsArtifactTableName).
		Select("artifact_id", "rootfs_format").Where("artifact_id = ?", artifactID).
		Limit(1).Find(&rows).Error; err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return RootfsFormatExt4, nil
	}
	return artifactRootfsFormat(&rows[0]), nil
}
