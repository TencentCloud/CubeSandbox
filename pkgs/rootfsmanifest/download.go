// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsmanifest

import (
	"fmt"
	"net/url"
	"path"
)

// The manifest and object endpoints a node downloads a layered EROFS
// artifact through (see ObjectURL):
//
//   - Both take the artifact's download token in DownloadTokenHeader; the
//     "token" query parameter is accepted too.
//   - A manifest answer carries its digest in ManifestDigestHeader; the body
//     is the canonical encoding, so its sha256 is that digest.
//   - An object request may be answered with 307 to a short-lived direct
//     object store URL. A node that cannot use it asks again with
//     ObjectProxyParam set (ProxiedObjectURL), and the object is then always
//     streamed through CubeMaster.
const (
	DownloadTokenHeader  = "X-Cube-Artifact-Token"
	ManifestDigestHeader = "X-Cube-Rootfs-Manifest-Digest"
	ObjectProxyParam     = "proxy"
)

// ProxiedObjectURL returns objectURL with ObjectProxyParam set, asking for
// the object to be streamed instead of redirected to the object store.
func ProxiedObjectURL(objectURL string) (string, error) {
	u, err := url.Parse(objectURL)
	if err != nil {
		return "", fmt.Errorf("parse object url: %w", err)
	}
	if path.Base(u.Path) != objectURLLeaf {
		return "", fmt.Errorf("object url path %q does not end in /%s", u.Path, objectURLLeaf)
	}
	q := u.Query()
	q.Set(ObjectProxyParam, "1")
	u.RawQuery = q.Encode()
	return u.String(), nil
}
