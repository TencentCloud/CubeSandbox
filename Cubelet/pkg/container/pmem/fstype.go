// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package pmem

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Filesystem types a template rootfs pmem may carry.
const (
	// FsTypeExt4 is the historical template rootfs format.
	FsTypeExt4 = "ext4"
	// FsTypeErofs is a layered (multi-device, flatdev) EROFS composite image.
	FsTypeErofs = "erofs"
)

const (
	// erofsMagicOffset is the EROFS superblock (EROFS_SUPER_OFFSET); its
	// first field is the little-endian magic.
	erofsMagicOffset = 1024
	erofsMagic       = 0xE0F5E1E2
)

// RootfsRecord sits next to a template rootfs image and says how the image
// was prepared. An image without one is ext4, as every image was before
// layered EROFS.
type RootfsRecord struct {
	Format string `json:"format"`
	// ManifestDigest identifies the rootfs manifest an EROFS composite image
	// was built from.
	ManifestDigest string `json:"manifest_digest,omitempty"`
}

// RootfsRecordPath is where the record of imagePath lives.
func RootfsRecordPath(imagePath string) string { return imagePath + ".rootfs.json" }

// ReadRootfsRecord returns the record of imagePath; ok is false when there is
// none.
func ReadRootfsRecord(imagePath string) (rec RootfsRecord, ok bool, err error) {
	data, err := os.ReadFile(RootfsRecordPath(imagePath)) // NOCC:Path Traversal()
	if errors.Is(err, os.ErrNotExist) {
		return RootfsRecord{}, false, nil
	}
	if err != nil {
		return RootfsRecord{}, false, err
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return RootfsRecord{}, false, fmt.Errorf("rootfs record %s: %w", RootfsRecordPath(imagePath), err)
	}
	return rec, true, nil
}

// WriteRootfsRecord atomically writes and syncs the record of imagePath.
func WriteRootfsRecord(imagePath string, rec RootfsRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return WriteFileAtomic(RootfsRecordPath(imagePath), data)
}

// RemoveRootfsRecord deletes the record of imagePath, if any.
func RemoveRootfsRecord(imagePath string) error {
	if err := os.Remove(RootfsRecordPath(imagePath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// WriteFileAtomic writes data to a temporary file next to path, syncs it and
// renames it into place, so a reader sees either the old or the new content.
func WriteFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// HasErofsMagic reports whether r carries the EROFS superblock magic.
func HasErofsMagic(r io.ReaderAt) bool {
	var magic [4]byte
	if _, err := r.ReadAt(magic[:], erofsMagicOffset); err != nil {
		return false
	}
	return binary.LittleEndian.Uint32(magic[:]) == erofsMagic
}

// ImageFsType returns the pmem fs_type of a template rootfs image. The
// format comes from the image's record and the superblock magic must agree
// with it: an image recorded as erofs without the EROFS magic, or carrying
// the magic without being recorded as erofs, is an error. An unrecorded image
// is ext4; when it cannot be opened the answer stays ext4, as before.
func ImageFsType(imagePath string) (string, error) {
	rec, recorded, err := ReadRootfsRecord(imagePath)
	if err != nil {
		return "", err
	}
	recordedErofs := recorded && rec.Format == FsTypeErofs
	if recorded && !recordedErofs && rec.Format != FsTypeExt4 {
		return "", fmt.Errorf("rootfs image %s is recorded with unknown format %q", imagePath, rec.Format)
	}
	erofs := false
	if f, err := os.Open(imagePath); err == nil { // NOCC:Path Traversal()
		erofs = HasErofsMagic(f)
		f.Close()
	} else if recordedErofs {
		return "", fmt.Errorf("EROFS rootfs image %s: %w", imagePath, err)
	}
	switch {
	case recordedErofs && !erofs:
		return "", fmt.Errorf("rootfs image %s is recorded as erofs but has no EROFS superblock", imagePath)
	case recordedErofs:
		return FsTypeErofs, nil
	case erofs:
		return "", fmt.Errorf("rootfs image %s has an EROFS superblock but is not recorded as erofs", imagePath)
	default:
		return FsTypeExt4, nil
	}
}

// ErrRootfsManifestMismatch means a template rootfs image was not built from
// the rootfs manifest a create or restore requires.
var ErrRootfsManifestMismatch = errors.New("rootfs image does not match the required manifest")

// RootfsManifestDigest returns the manifest digest recorded for imagePath:
// empty for an image without a record, such as an ext4 artifact.
func RootfsManifestDigest(imagePath string) (string, error) {
	rec, ok, err := ReadRootfsRecord(imagePath)
	if err != nil || !ok {
		return "", err
	}
	return rec.ManifestDigest, nil
}

// VerifyRootfsManifestDigest checks that imagePath exists and is recorded as
// built from the manifest with digest want. Only the record is read, never
// the image, so the check costs the same for any image size. An empty want
// requires nothing.
func VerifyRootfsManifestDigest(imagePath, want string) error {
	if want == "" {
		return nil
	}
	got, err := RootfsManifestDigest(imagePath)
	if err != nil {
		return err
	}
	if got == "" {
		return fmt.Errorf("%w: %s has no recorded manifest digest, want %s", ErrRootfsManifestMismatch, imagePath, want)
	}
	if got != want {
		return fmt.Errorf("%w: %s was built from manifest %s, want %s", ErrRootfsManifestMismatch, imagePath, got, want)
	}
	if _, err := os.Stat(imagePath); err != nil {
		return fmt.Errorf("%w: %s: %v", ErrRootfsManifestMismatch, imagePath, err)
	}
	return nil
}

// RecordedManifestDigests maps each of imageIDs whose template rootfs image
// (at imagePath(id)) is a layered EROFS composite to the manifest digest it
// was built from. A snapshot keeps this map so that its restore can require
// exactly those images. ext4 images have no digest and are left out; an
// EROFS image without a recorded digest is an error, because a snapshot
// taken on it could never be checked.
func RecordedManifestDigests(imageIDs []string, imagePath func(id string) string) (map[string]string, error) {
	var digests map[string]string
	for _, id := range imageIDs {
		rec, ok, err := ReadRootfsRecord(imagePath(id))
		if err != nil {
			return nil, fmt.Errorf("template rootfs %s: %w", id, err)
		}
		if !ok || rec.Format != FsTypeErofs {
			continue
		}
		if rec.ManifestDigest == "" {
			return nil, fmt.Errorf("template rootfs %s: EROFS image records no manifest digest", id)
		}
		if digests == nil {
			digests = map[string]string{}
		}
		digests[id] = rec.ManifestDigest
	}
	return digests, nil
}

// VerifyManifestDigests checks every image a snapshot requires against its
// record; see VerifyRootfsManifestDigest.
func VerifyManifestDigests(want map[string]string, imagePath func(id string) string) error {
	for id, digest := range want {
		if err := VerifyRootfsManifestDigest(imagePath(id), digest); err != nil {
			return fmt.Errorf("template rootfs %s: %w", id, err)
		}
	}
	return nil
}

// EROFSImages returns the ids among imageIDs whose template rootfs image is
// recorded as a layered EROFS composite.
func EROFSImages(imageIDs []string, imagePath func(id string) string) ([]string, error) {
	var out []string
	for _, id := range imageIDs {
		rec, ok, err := ReadRootfsRecord(imagePath(id))
		if err != nil {
			return nil, fmt.Errorf("template rootfs %s: %w", id, err)
		}
		if ok && rec.Format == FsTypeErofs {
			out = append(out, id)
		}
	}
	return out, nil
}
