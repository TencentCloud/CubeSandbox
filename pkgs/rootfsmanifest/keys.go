// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsmanifest

import (
	"fmt"
	"strings"
)

// Object keys of stored blobs, relative to the artifact store (the store adds
// its own prefix). Every key ends in the first 16 hex digits of the blob's
// uncompressed sha256, so an upload with IfNotExists never accepts different
// bytes under an existing key:
//
//	erofs/layers/<converter id>/<diffID hex>-<sha256 hex[:16]>.erofs.zst
//	erofs/artifacts/<artifact id>/<role>-<sha256 hex[:16]>.erofs.zst
//
// Layer objects are shared by every artifact built with the same converter
// that contains the layer; meta and inject objects belong to one artifact.
const (
	objectKeyRoot     = "erofs"
	layerObjectDir    = objectKeyRoot + "/layers"
	artifactObjectDir = objectKeyRoot + "/artifacts"
	objectKeySuffix   = ".erofs.zst"
	objectKeySHAChars = 16
)

// LayerObjectKey returns the object key of the layer blob converterID
// converted from the layer diffID, whose uncompressed digest is sha256.
func LayerObjectKey(converterID, diffID, sha256 string) (string, error) {
	if !isKeySegment(converterID) {
		return "", fmt.Errorf("%w: converter id %q cannot be part of an object key", ErrInvalid, converterID)
	}
	if !isDigest(diffID) {
		return "", fmt.Errorf("%w: malformed diff id %q", ErrInvalid, diffID)
	}
	if !isDigest(sha256) {
		return "", fmt.Errorf("%w: malformed sha256 %q", ErrInvalid, sha256)
	}
	return layerObjectDir + "/" + converterID + "/" + digestHex(diffID) + "-" +
		digestHex(sha256)[:objectKeySHAChars] + objectKeySuffix, nil
}

// ArtifactObjectKey returns the object key of the meta or inject blob of
// artifactID whose uncompressed digest is sha256.
func ArtifactObjectKey(artifactID string, role Role, sha256 string) (string, error) {
	if role != RoleMeta && role != RoleInject {
		return "", fmt.Errorf("%w: role %q has no per-artifact object", ErrInvalid, role)
	}
	if !isKeySegment(artifactID) {
		return "", fmt.Errorf("%w: artifact id %q cannot be part of an object key", ErrInvalid, artifactID)
	}
	if !isDigest(sha256) {
		return "", fmt.Errorf("%w: malformed sha256 %q", ErrInvalid, sha256)
	}
	return artifactObjectDir + "/" + artifactID + "/" + string(role) + "-" +
		digestHex(sha256)[:objectKeySHAChars] + objectKeySuffix, nil
}

// IsConverterID reports whether id can name a converter in object keys and
// blob keys: a non-empty run of ASCII letters, digits, '.', '_' and '-' that
// does not start with '.'.
func IsConverterID(id string) bool { return isKeySegment(id) }

// IsDigest reports whether s is "sha256:" followed by 64 lowercase hex
// digits, the form of every diff id and blob sha256 in a manifest.
func IsDigest(s string) bool { return isDigest(s) }

// IsObjectKey reports whether key is a well-formed blob object key under the
// erofs/ root. It checks the shape only, not who owns the object.
func IsObjectKey(key string) bool {
	if !strings.HasPrefix(key, objectKeyRoot+"/") || !strings.HasSuffix(key, objectKeySuffix) {
		return false
	}
	return isKeyPath(key)
}

// isKeyPath reports whether every slash-separated segment of key is a valid
// key segment, the same rule the artifact store applies to keys.
func isKeyPath(key string) bool {
	if key == "" {
		return false
	}
	for _, seg := range strings.Split(key, "/") {
		if !isKeySegment(seg) {
			return false
		}
	}
	return true
}

// isKeySegment allows ASCII letters, digits, '.', '_' and '-'; a segment
// cannot be empty or start with '.', which also rules out "." and "..".
func isKeySegment(seg string) bool {
	if seg == "" || seg[0] == '.' {
		return false
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// digestHex returns the hex part of a "sha256:<hex>" digest.
func digestHex(d string) string {
	return strings.TrimPrefix(d, "sha256:")
}
