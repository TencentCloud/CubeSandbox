// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package pmem

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func erofsBytes() []byte {
	b := make([]byte, 2048)
	binary.LittleEndian.PutUint32(b[erofsMagicOffset:], erofsMagic)
	return b
}

func ext4Bytes() []byte {
	return bytes.Repeat([]byte{0x42}, 2048)
}

func writeImage(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestImageFsType(t *testing.T) {
	t.Run("no record, ext4 bytes", func(t *testing.T) {
		img := filepath.Join(t.TempDir(), "x.ext4")
		writeImage(t, img, ext4Bytes())
		fsType, err := ImageFsType(img)
		if err != nil || fsType != FsTypeExt4 {
			t.Fatalf("ImageFsType = %q, %v; want ext4", fsType, err)
		}
	})

	t.Run("missing file, no record", func(t *testing.T) {
		img := filepath.Join(t.TempDir(), "x.ext4")
		fsType, err := ImageFsType(img)
		if err != nil || fsType != FsTypeExt4 {
			t.Fatalf("ImageFsType = %q, %v; want ext4", fsType, err)
		}
	})

	t.Run("record erofs, magic present", func(t *testing.T) {
		img := filepath.Join(t.TempDir(), "x.ext4")
		writeImage(t, img, erofsBytes())
		if err := WriteRootfsRecord(img, RootfsRecord{Format: FsTypeErofs, ManifestDigest: "sha256:" + strings.Repeat("a", 64)}); err != nil {
			t.Fatal(err)
		}
		fsType, err := ImageFsType(img)
		if err != nil || fsType != FsTypeErofs {
			t.Fatalf("ImageFsType = %q, %v; want erofs", fsType, err)
		}
	})

	t.Run("record erofs, no magic", func(t *testing.T) {
		img := filepath.Join(t.TempDir(), "x.ext4")
		writeImage(t, img, ext4Bytes())
		if err := WriteRootfsRecord(img, RootfsRecord{Format: FsTypeErofs}); err != nil {
			t.Fatal(err)
		}
		if _, err := ImageFsType(img); err == nil {
			t.Fatal("ImageFsType accepted an image recorded as erofs without the EROFS superblock")
		}
	})

	t.Run("magic present, no record", func(t *testing.T) {
		img := filepath.Join(t.TempDir(), "x.ext4")
		writeImage(t, img, erofsBytes())
		if _, err := ImageFsType(img); err == nil {
			t.Fatal("ImageFsType accepted an EROFS superblock with no format record")
		}
	})

	t.Run("record erofs, file missing", func(t *testing.T) {
		img := filepath.Join(t.TempDir(), "x.ext4")
		if err := WriteRootfsRecord(img, RootfsRecord{Format: FsTypeErofs, ManifestDigest: "sha256:" + strings.Repeat("a", 64)}); err != nil {
			t.Fatal(err)
		}
		if _, err := ImageFsType(img); err == nil {
			t.Fatal("ImageFsType accepted a missing image recorded as erofs")
		}
	})

	t.Run("unknown recorded format", func(t *testing.T) {
		img := filepath.Join(t.TempDir(), "x.ext4")
		writeImage(t, img, ext4Bytes())
		if err := WriteRootfsRecord(img, RootfsRecord{Format: "zfs"}); err != nil {
			t.Fatal(err)
		}
		if _, err := ImageFsType(img); err == nil {
			t.Fatal("ImageFsType accepted an unknown recorded format")
		}
	})

	t.Run("record ext4, ext4 bytes", func(t *testing.T) {
		img := filepath.Join(t.TempDir(), "x.ext4")
		writeImage(t, img, ext4Bytes())
		if err := WriteRootfsRecord(img, RootfsRecord{Format: FsTypeExt4}); err != nil {
			t.Fatal(err)
		}
		fsType, err := ImageFsType(img)
		if err != nil || fsType != FsTypeExt4 {
			t.Fatalf("ImageFsType = %q, %v; want ext4", fsType, err)
		}
	})
}

func imagePathOf(dir string) func(id string) string {
	return func(id string) string { return filepath.Join(dir, id+".ext4") }
}

func TestRecordedManifestDigests(t *testing.T) {
	dir := t.TempDir()
	path := imagePathOf(dir)
	writeImage(t, path("ext4-1"), ext4Bytes()) // no record: ext4, skipped.
	writeImage(t, path("erofs-1"), erofsBytes())
	if err := WriteRootfsRecord(path("erofs-1"), RootfsRecord{Format: FsTypeErofs, ManifestDigest: "sha256:" + strings.Repeat("a", 64)}); err != nil {
		t.Fatal(err)
	}

	digests, err := RecordedManifestDigests([]string{"ext4-1", "erofs-1"}, path)
	if err != nil {
		t.Fatalf("RecordedManifestDigests: %v", err)
	}
	if len(digests) != 1 || digests["erofs-1"] != "sha256:"+strings.Repeat("a", 64) {
		t.Fatalf("RecordedManifestDigests = %v, want only erofs-1", digests)
	}
	if _, ok := digests["ext4-1"]; ok {
		t.Fatal("an ext4 image must not appear in RecordedManifestDigests")
	}
}

func TestRecordedManifestDigestsErofsWithoutDigestIsAnError(t *testing.T) {
	dir := t.TempDir()
	path := imagePathOf(dir)
	writeImage(t, path("erofs-1"), erofsBytes())
	if err := WriteRootfsRecord(path("erofs-1"), RootfsRecord{Format: FsTypeErofs}); err != nil {
		t.Fatal(err)
	}
	if _, err := RecordedManifestDigests([]string{"erofs-1"}, path); err == nil {
		t.Fatal("RecordedManifestDigests accepted an EROFS record with no manifest digest")
	}
}

func TestVerifyManifestDigests(t *testing.T) {
	dir := t.TempDir()
	path := imagePathOf(dir)
	digest := "sha256:" + strings.Repeat("a", 64)
	writeImage(t, path("erofs-1"), erofsBytes())
	if err := WriteRootfsRecord(path("erofs-1"), RootfsRecord{Format: FsTypeErofs, ManifestDigest: digest}); err != nil {
		t.Fatal(err)
	}

	if err := VerifyManifestDigests(map[string]string{"erofs-1": digest}, path); err != nil {
		t.Fatalf("VerifyManifestDigests: %v", err)
	}

	other := "sha256:" + strings.Repeat("b", 64)
	err := VerifyManifestDigests(map[string]string{"erofs-1": other}, path)
	if !errors.Is(err, ErrRootfsManifestMismatch) {
		t.Fatalf("VerifyManifestDigests = %v, want ErrRootfsManifestMismatch", err)
	}
}

func TestEROFSImages(t *testing.T) {
	dir := t.TempDir()
	path := imagePathOf(dir)
	writeImage(t, path("ext4-1"), ext4Bytes())
	writeImage(t, path("erofs-1"), erofsBytes())
	if err := WriteRootfsRecord(path("erofs-1"), RootfsRecord{Format: FsTypeErofs, ManifestDigest: "sha256:" + strings.Repeat("a", 64)}); err != nil {
		t.Fatal(err)
	}

	got, err := EROFSImages([]string{"ext4-1", "erofs-1"}, path)
	if err != nil {
		t.Fatalf("EROFSImages: %v", err)
	}
	if len(got) != 1 || got[0] != "erofs-1" {
		t.Fatalf("EROFSImages = %v, want [erofs-1]", got)
	}
}

func TestVerifyRootfsManifestDigest(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "x.ext4")
	writeImage(t, img, erofsBytes())
	digest := "sha256:" + strings.Repeat("a", 64)
	if err := WriteRootfsRecord(img, RootfsRecord{Format: FsTypeErofs, ManifestDigest: digest}); err != nil {
		t.Fatal(err)
	}

	if err := VerifyRootfsManifestDigest(img, ""); err != nil {
		t.Fatalf("an empty want must require nothing: %v", err)
	}
	if err := VerifyRootfsManifestDigest(img, digest); err != nil {
		t.Fatalf("VerifyRootfsManifestDigest: %v", err)
	}
	if err := VerifyRootfsManifestDigest(img, "sha256:"+strings.Repeat("b", 64)); !errors.Is(err, ErrRootfsManifestMismatch) {
		t.Fatalf("VerifyRootfsManifestDigest = %v, want ErrRootfsManifestMismatch", err)
	}

	noDigest := filepath.Join(dir, "y.ext4")
	writeImage(t, noDigest, erofsBytes())
	if err := WriteRootfsRecord(noDigest, RootfsRecord{Format: FsTypeErofs}); err != nil {
		t.Fatal(err)
	}
	if err := VerifyRootfsManifestDigest(noDigest, digest); !errors.Is(err, ErrRootfsManifestMismatch) {
		t.Fatalf("VerifyRootfsManifestDigest(no recorded digest) = %v, want ErrRootfsManifestMismatch", err)
	}
}

func TestWriteRootfsRecordAtomic(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "x.ext4")
	if err := WriteRootfsRecord(img, RootfsRecord{Format: FsTypeErofs, ManifestDigest: "sha256:" + strings.Repeat("a", 64)}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Errorf("WriteRootfsRecord left a temporary file: %s", e.Name())
		}
	}
	rec, ok, err := ReadRootfsRecord(img)
	if err != nil || !ok || rec.Format != FsTypeErofs {
		t.Fatalf("ReadRootfsRecord = %+v, %v, %v", rec, ok, err)
	}
	if st, err := os.Stat(RootfsRecordPath(img)); err != nil || st.Mode().Perm() != 0o644 {
		t.Fatalf("record mode = %v (err=%v), want 0644", st.Mode().Perm(), err)
	}
}

func TestReadRootfsRecordMissing(t *testing.T) {
	img := filepath.Join(t.TempDir(), "x.ext4")
	rec, ok, err := ReadRootfsRecord(img)
	if err != nil || ok || rec != (RootfsRecord{}) {
		t.Fatalf("ReadRootfsRecord of a missing record = %+v, %v, %v; want zero value, false, nil", rec, ok, err)
	}
}

func TestRemoveRootfsRecord(t *testing.T) {
	img := filepath.Join(t.TempDir(), "x.ext4")
	if err := RemoveRootfsRecord(img); err != nil {
		t.Fatalf("removing a record that never existed must not error: %v", err)
	}
	if err := WriteRootfsRecord(img, RootfsRecord{Format: FsTypeExt4}); err != nil {
		t.Fatal(err)
	}
	if err := RemoveRootfsRecord(img); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ReadRootfsRecord(img); err != nil || ok {
		t.Fatalf("record still present after RemoveRootfsRecord (ok=%v, err=%v)", ok, err)
	}
}

func TestHasErofsMagic(t *testing.T) {
	erofs := filepath.Join(t.TempDir(), "erofs")
	writeImage(t, erofs, erofsBytes())
	f, err := os.Open(erofs) // NOCC:Path Traversal()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if !HasErofsMagic(f) {
		t.Fatal("HasErofsMagic = false for an EROFS superblock")
	}

	ext4 := filepath.Join(t.TempDir(), "ext4")
	writeImage(t, ext4, ext4Bytes())
	f2, err := os.Open(ext4) // NOCC:Path Traversal()
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	if HasErofsMagic(f2) {
		t.Fatal("HasErofsMagic = true for ext4 bytes")
	}

	tooShort := filepath.Join(t.TempDir(), "short")
	writeImage(t, tooShort, []byte{1, 2, 3})
	f3, err := os.Open(tooShort) // NOCC:Path Traversal()
	if err != nil {
		t.Fatal(err)
	}
	defer f3.Close()
	if HasErofsMagic(f3) {
		t.Fatal("HasErofsMagic = true for a file too short to hold the superblock")
	}
}
