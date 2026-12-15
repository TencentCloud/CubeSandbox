// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsmanifest

import (
	"errors"
	"fmt"
)

// ErrInvalid reports a manifest that is not self-consistent.
var ErrInvalid = errors.New("rootfs manifest: invalid")

// maxCompositeBytes keeps every block address within 32 bits, the range the
// meta device table is read with (see VerifyMeta).
const maxCompositeBytes = int64(1) << 32 * BlockSize

// Validate checks that the manifest is self-consistent: format and
// converter id set, meta and inject present, at least one layer, every blob
// well formed (digests, sizes, an object key made of safe key segments) and
// block aligned, and CompositeSize equal to the padded layout size.
func (m *Manifest) Validate() error {
	if m.Format != FormatEROFS {
		return fmt.Errorf("%w: format %q, want %q", ErrInvalid, m.Format, FormatEROFS)
	}
	if m.ConverterID == "" {
		return fmt.Errorf("%w: missing converter id", ErrInvalid)
	}
	if len(m.Layers) == 0 {
		return fmt.Errorf("%w: no layers", ErrInvalid)
	}
	var end int64
	for _, e := range m.Extents() {
		if err := validateBlob(e); err != nil {
			return err
		}
		end += e.Blob.Size
		if end > maxCompositeBytes {
			return fmt.Errorf("%w: composite exceeds %d bytes", ErrInvalid, maxCompositeBytes)
		}
	}
	if want := alignUp(end, CompositeAlign); m.CompositeSize != want {
		return fmt.Errorf("%w: composite size %d, layout needs %d", ErrInvalid, m.CompositeSize, want)
	}
	return nil
}

func validateBlob(e Extent) error {
	b := e.Blob
	name := extentName(e)
	if b == (Blob{}) {
		return fmt.Errorf("%w: missing %s", ErrInvalid, name)
	}
	if e.Role == RoleLayer && b.DiffID == "" {
		return fmt.Errorf("%w: %s: missing diff id", ErrInvalid, name)
	}
	if b.DiffID != "" && !isDigest(b.DiffID) {
		return fmt.Errorf("%w: %s: malformed diff id %q", ErrInvalid, name, b.DiffID)
	}
	if !isDigest(b.SHA256) {
		return fmt.Errorf("%w: %s: malformed sha256 %q", ErrInvalid, name, b.SHA256)
	}
	if b.Size <= 0 || b.Size%BlockSize != 0 {
		return fmt.Errorf("%w: %s: size %d is not a positive multiple of %d", ErrInvalid, name, b.Size, BlockSize)
	}
	if b.CompressedSize <= 0 {
		return fmt.Errorf("%w: %s: missing compressed size", ErrInvalid, name)
	}
	if b.ObjectKey == "" {
		return fmt.Errorf("%w: %s: missing object key", ErrInvalid, name)
	}
	if !isKeyPath(b.ObjectKey) {
		return fmt.Errorf("%w: %s: malformed object key %q", ErrInvalid, name, b.ObjectKey)
	}
	return nil
}

// isDigest reports whether s is "sha256:" followed by 64 lowercase hex digits.
func isDigest(s string) bool {
	const prefix = "sha256:"
	if len(s) != len(prefix)+64 || s[:len(prefix)] != prefix {
		return false
	}
	for _, c := range s[len(prefix):] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func alignUp(n, unit int64) int64 {
	return (n + unit - 1) / unit * unit
}
