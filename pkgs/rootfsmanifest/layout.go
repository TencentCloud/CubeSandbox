// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsmanifest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
)

// layoutDigestPrefix marks a layout digest. It is deliberately not "sha256:":
// a layout digest is not the sha256 of the composite file, and a caller that
// hashes a file and compares it with a layout digest must fail rather than
// match by accident.
const layoutDigestPrefix = "erofs-layout-sha256:"

// layoutVersion is the first line of the encoded layout. Changing the
// encoding changes every layout digest, so it must be bumped with it.
const layoutVersion = "erofs-layout/v1"

// ErrCompositeMismatch reports that a composite image does not hold exactly
// the bytes a manifest describes.
var ErrCompositeMismatch = errors.New("rootfs manifest: composite does not match manifest")

// CompositeDigest returns "erofs-layout-sha256:<hex>", the digest of the
// composite image's layout: its padded size and, for every blob in composite
// order, its role, offset, size and sha256. It is computed from the manifest
// alone and identifies the composite bytes: two manifests describe the same
// composite image exactly when their layout digests are equal.
//
// It is not the sha256 of the composite file; SHA-256 cannot be combined
// from the digests of the parts. Use VerifyComposite to check a file.
func (m *Manifest) CompositeDigest() (string, error) {
	if err := m.Validate(); err != nil {
		return "", err
	}
	return layoutDigest(m.CompositeSize, m.Extents()), nil
}

// IsLayoutDigest reports whether s has the form CompositeDigest returns.
func IsLayoutDigest(s string) bool {
	if !strings.HasPrefix(s, layoutDigestPrefix) {
		return false
	}
	h := s[len(layoutDigestPrefix):]
	if len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func layoutDigest(compositeSize int64, extents []Extent) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\ncomposite_size %d\n", layoutVersion, compositeSize)
	for _, e := range extents {
		fmt.Fprintf(&b, "%s %d %d %d %s\n", e.Role, e.Index, e.Offset, e.Blob.Size, e.Blob.SHA256)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return layoutDigestPrefix + hex.EncodeToString(sum[:])
}

// VerifyComposite checks that r, of the given size, is exactly the composite
// image of the manifest: size equals CompositeSize, every blob's bytes at its
// offset hash to its sha256, and the padding after the last blob is zero.
func (m *Manifest) VerifyComposite(r io.ReaderAt, size int64) error {
	if err := m.Validate(); err != nil {
		return err
	}
	if size != m.CompositeSize {
		return fmt.Errorf("%w: size %d, manifest composite size is %d", ErrCompositeMismatch, size, m.CompositeSize)
	}
	var end int64
	for _, e := range m.Extents() {
		h := sha256.New()
		if _, err := io.Copy(h, io.NewSectionReader(r, e.Offset, e.Blob.Size)); err != nil {
			return fmt.Errorf("%w: read %s at offset %d: %v", ErrCompositeMismatch, extentName(e), e.Offset, err)
		}
		if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != e.Blob.SHA256 {
			return fmt.Errorf("%w: %s at offset %d is %s, manifest says %s",
				ErrCompositeMismatch, extentName(e), e.Offset, got, e.Blob.SHA256)
		}
		end = e.Offset + e.Blob.Size
	}
	return verifyZero(r, end, m.CompositeSize-end)
}

// verifyZero checks that n bytes of r starting at off are all zero.
func verifyZero(r io.ReaderAt, off, n int64) error {
	buf := make([]byte, 64<<10)
	zero := make([]byte, len(buf))
	for n > 0 {
		chunk := int64(len(buf))
		if n < chunk {
			chunk = n
		}
		if _, err := r.ReadAt(buf[:chunk], off); err != nil {
			return fmt.Errorf("%w: read padding at offset %d: %v", ErrCompositeMismatch, off, err)
		}
		if !bytes.Equal(buf[:chunk], zero[:chunk]) {
			return fmt.Errorf("%w: padding at offset %d is not zero", ErrCompositeMismatch, off)
		}
		off += chunk
		n -= chunk
	}
	return nil
}

func extentName(e Extent) string {
	if e.Role == RoleLayer {
		return fmt.Sprintf("layer[%d]", e.Index)
	}
	return string(e.Role)
}
