// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofsimage

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/reflink"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// Cloner places length bytes of src, from its start, at dstOffset in dst.
type Cloner interface {
	CloneRange(dst, src *os.File, dstOffset, length int64) error
}

// FICloneRange shares the extents of src with dst, so the composite image
// takes no space beyond its blobs. The blob directory and the images must be
// on one reflink-capable filesystem (XFS with reflink=1); there is no copy
// fallback. Nodes where it does not work do not report the erofs format, so
// they are not sent EROFS artifacts.
type FICloneRange struct{}

func (FICloneRange) CloneRange(dst, src *os.File, dstOffset, length int64) error {
	if err := reflink.CloneRange(dst, src, dstOffset, length); err != nil {
		return fmt.Errorf("%w (the EROFS blob directory and the image must share a reflink-capable filesystem)", err)
	}
	return nil
}

// CopyCloner copies the bytes instead of sharing them. It is for tests and
// filesystems without reflink; production uses FICloneRange.
type CopyCloner struct{}

func (CopyCloner) CloneRange(dst, src *os.File, dstOffset, length int64) error {
	n, err := io.Copy(io.NewOffsetWriter(dst, dstOffset), io.NewSectionReader(src, 0, length))
	if err != nil {
		return err
	}
	if n != length {
		return fmt.Errorf("copied %d bytes, want %d", n, length)
	}
	return nil
}

// composeTempPrefix names the temporary image a compose writes in the
// artifact directory: .<id>.ext4.compose-*
func composeTempPrefix(imagePath string) string {
	return "." + filepath.Base(imagePath) + ".compose-"
}

// compose reflinks the blobs into a temporary image at the manifest's
// offsets, pads it to the composite size, checks the meta device table and
// every extent against the manifest, syncs it, keeps the manifest, records
// the format and digest, and renames the image into place.
func (p *Preparer) compose(m *rootfsmanifest.Manifest, digest, imagePath string) (err error) {
	cloner := p.Cloner
	if cloner == nil {
		cloner = FICloneRange{}
	}
	dir := filepath.Dir(imagePath)
	tmp, err := os.CreateTemp(dir, composeTempPrefix(imagePath)+"*")
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if err != nil {
			tmp.Close()
			if !renamed {
				os.Remove(tmp.Name())
			}
			err = fmt.Errorf("compose rootfs image %s: %w", imagePath, err)
		}
	}()
	for _, e := range m.Extents() {
		if err := cloneBlob(cloner, tmp, p.blobPath(e.Blob.SHA256), e.Offset, e.Blob.Size); err != nil {
			return fmt.Errorf("%s at offset %d: %w", e.Blob.ObjectKey, e.Offset, err)
		}
	}
	if err := tmp.Truncate(m.CompositeSize); err != nil {
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		return err
	}
	if err := m.VerifyMeta(tmp); err != nil {
		return err
	}
	if !pmem.HasErofsMagic(tmp) {
		return errors.New("composite image has no EROFS superblock")
	}
	// The stored blobs were trusted by size; reading the composite back
	// proves every extent, including blobs a previous prepare left behind.
	if err := m.VerifyComposite(tmp, m.CompositeSize); err != nil {
		// A stored blob that went bad would fail every retry on this node:
		// drop it so the next prepare downloads it again.
		p.dropCorruptBlobs(m)
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// The manifest and the record go first so that an image in place always
	// has both; a crash in between leaves them without an image, which the
	// next prepare rebuilds.
	if err := writeManifest(imagePath, m); err != nil {
		return err
	}
	if err := pmem.WriteRootfsRecord(imagePath, pmem.RootfsRecord{Format: pmem.FsTypeErofs, ManifestDigest: digest}); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), imagePath); err != nil {
		_ = pmem.RemoveRootfsRecord(imagePath)
		return err
	}
	renamed = true
	return syncDir(dir)
}

func cloneBlob(cloner Cloner, dst *os.File, blobPath string, offset, size int64) error {
	src, err := os.Open(blobPath) // NOCC:Path Traversal()
	if err != nil {
		return err
	}
	defer src.Close()
	return cloner.CloneRange(dst, src, offset, size)
}

// dropCorruptBlobs removes the stored blobs of m whose content no longer
// matches their sha256.
func (p *Preparer) dropCorruptBlobs(m *rootfsmanifest.Manifest) {
	seen := map[string]bool{}
	for _, e := range m.Extents() {
		if seen[e.Blob.SHA256] {
			continue
		}
		seen[e.Blob.SHA256] = true
		path := p.blobPath(e.Blob.SHA256)
		got, err := fileSHA256(path)
		if err == nil && got == e.Blob.SHA256 {
			continue
		}
		_ = os.Remove(path)
	}
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path) // NOCC:Path Traversal()
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir) // NOCC:Path Traversal()
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
