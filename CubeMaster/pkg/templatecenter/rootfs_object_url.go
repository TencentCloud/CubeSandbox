// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// rootfsObjectPresignExpiry bounds the direct URLs signed for layered EROFS
// blob objects. It is separate from, and much shorter than, the 7-day
// s3PresignExpiry: a blob URL is signed right before one node downloads one
// object, never stored, so it only has to outlive that download.
const rootfsObjectPresignExpiry = 15 * time.Minute

// presignRootfsObjectGetURL signs a direct GET URL for one layered EROFS blob
// object by its object key, relative to the artifact store (the store adds
// its own prefix). Unlike presignArtifactGetURL it is keyed by object, not
// artifact, and never falls back to <id>.ext4: a key that is not a rootfs
// blob object key is rejected. An empty URL with a nil error means the store
// cannot hand out direct URLs, so the object must be served through the
// proxy. It is a seam so tests can stub signing.
var presignRootfsObjectGetURL = func(ctx context.Context, objectKey string) (string, error) {
	if !rootfsmanifest.IsObjectKey(objectKey) {
		return "", fmt.Errorf("presign rootfs object: %q is not a rootfs blob object key", objectKey)
	}
	st := sharedArtifactStore()
	if st == nil {
		return "", errS3PresignNotConfigured
	}
	u, err := st.store.SignedGetURL(ctx, objectKey, rootfsObjectPresignExpiry)
	if err != nil {
		if errors.Is(err, blobstore.ErrUnsupported) {
			return "", nil
		}
		return "", fmt.Errorf("presign rootfs object %s: %w", objectKey, err)
	}
	if blobstore.IsObjectLocator(u) {
		return "", nil
	}
	return u, nil
}

// PresignRootfsObjectGetURL signs a direct GET URL for one layered EROFS blob
// object; see presignRootfsObjectGetURL.
func PresignRootfsObjectGetURL(ctx context.Context, objectKey string) (string, error) {
	return presignRootfsObjectGetURL(ctx, objectKey)
}
