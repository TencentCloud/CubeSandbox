// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsmanifest

import (
	"fmt"
	"net/url"
	"path"
)

// Node-facing URLs. CubeMaster hands a node the manifest URL of an artifact;
// the node derives the URL of every object the manifest lists from it, so the
// two always share host, path prefix and credentials:
//
//	.../template/artifact/manifest?artifact_id=<id>&token=<token>
//	.../template/artifact/object?artifact_id=<id>&token=<token>&key=<object key>
const (
	manifestURLLeaf = "manifest"
	objectURLLeaf   = "object"
	objectURLKey    = "key"
)

// ObjectURL derives the URL of one object of an artifact from its manifest
// URL: the last path element "manifest" becomes "object" and the object key
// is added as the "key" query parameter. Every other query parameter, such
// as the artifact id and the download token, is kept.
func ObjectURL(manifestURL, objectKey string) (string, error) {
	if !isKeyPath(objectKey) {
		return "", fmt.Errorf("%w: malformed object key %q", ErrInvalid, objectKey)
	}
	u, err := url.Parse(manifestURL)
	if err != nil {
		return "", fmt.Errorf("parse manifest url: %w", err)
	}
	if path.Base(u.Path) != manifestURLLeaf {
		return "", fmt.Errorf("manifest url path %q does not end in /%s", u.Path, manifestURLLeaf)
	}
	u.Path = path.Join(path.Dir(u.Path), objectURLLeaf)
	u.RawPath = ""
	q := u.Query()
	q.Set(objectURLKey, objectKey)
	u.RawQuery = q.Encode()
	return u.String(), nil
}
