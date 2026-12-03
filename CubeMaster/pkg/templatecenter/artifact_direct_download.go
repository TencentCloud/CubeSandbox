// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"os"
	"strconv"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
)

// envArtifactDirectDownloadDisabled turns off handing Cubelets a presigned
// object-store URL. Every Cubelet then downloads through CubeMaster only.
const envArtifactDirectDownloadDisabled = "CUBE_MASTER_ARTIFACT_DIRECT_DOWNLOAD_DISABLED"

func artifactDirectDownloadDisabled() bool {
	v, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(envArtifactDirectDownloadDisabled)))
	return err == nil && v
}

// currentArtifactStoreBackend is indirected so tests can pick a backend
// without opening a real store.
var currentArtifactStoreBackend = func() string {
	if st := sharedArtifactStore(); st != nil {
		return st.backend
	}
	return ""
}

// artifactDirectDownloadURL returns a presigned S3 URL Cubelet may fetch the
// artifact from directly, or "" to keep it on the CubeMaster route only.
// Cubelet falls back to the CubeMaster URL whenever this one fails, so any
// reason not to sign simply means no direct URL.
func artifactDirectDownloadURL(ctx context.Context, artifact *models.RootfsArtifact) string {
	if artifactDirectDownloadDisabled() || currentArtifactStoreBackend() != "s3" || !ArtifactUsesObjectStore(artifact) {
		return ""
	}
	if backend := strings.TrimSpace(artifact.StorageBackend); backend != "" && backend != "s3" {
		return ""
	}
	u, err := presignArtifactGetURL(ctx, artifact)
	if err != nil {
		log.G(ctx).Warnf("presign direct download url for artifact %s failed, cubelets use the CubeMaster route: %v", artifact.ArtifactID, err)
		return ""
	}
	return u
}
