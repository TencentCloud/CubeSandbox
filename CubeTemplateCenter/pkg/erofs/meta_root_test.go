// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofs

import (
	"archive/tar"
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestSetRootModeOnRealMeta builds a tiny real EROFS image with the pinned
// mkfs.erofs, sets its root mode and checks the mode and superblock
// checksum the same way mkfs_test.go's checkRootMode does. It also checks,
// before touching the image at all, that SuperblockChecksum reproduces the
// checksum mkfs.erofs itself wrote: the function must be able to VERIFY a
// checksum it did not just write, not merely be self-consistent with its own
// output.
func TestSetRootModeOnRealMeta(t *testing.T) {
	conv := realConverter(t)
	dir := t.TempDir()
	tarData := buildTar(t, []tarEntry{
		{name: "etc/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/motd", typ: tar.TypeReg, mode: 0o644, data: "hi\n"},
	})
	layer := filepath.Join(dir, "layer.erofs")
	if err := conv.ConvertTar(t.Context(), bytes.NewReader(tarData), "setrootmode-layer", layer); err != nil {
		t.Fatalf("ConvertTar: %v", err)
	}
	meta := filepath.Join(dir, "meta.erofs")
	if err := conv.BuildMeta(t.Context(), "setrootmode-meta", meta, []string{layer}); err != nil {
		t.Fatalf("BuildMeta: %v", err)
	}

	before, err := os.ReadFile(meta)
	if err != nil {
		t.Fatalf("read meta before SetRootMode: %v", err)
	}
	assertSuperblockChecksumMatchesMkfs(t, before)

	if err := SetRootMode(meta, 0o755); err != nil {
		t.Fatalf("SetRootMode: %v", err)
	}
	data, err := os.ReadFile(meta)
	if err != nil {
		t.Fatalf("read meta: %v", err)
	}
	checkRootMode(t, data, 0o755)
	assertSuperblockChecksumMatchesMkfs(t, data)
}

// assertSuperblockChecksumMatchesMkfs checks that SuperblockChecksum,
// computed over meta's own block 0 with the checksum field zeroed, equals
// the checksum already stored in meta: a check against mkfs.erofs's own
// value, not a round trip through code under test on both sides.
func assertSuperblockChecksumMatchesMkfs(t *testing.T, meta []byte) {
	t.Helper()
	sb := meta[erofsSuperOffset:]
	if binary.LittleEndian.Uint32(sb[8:])&erofsCompatSBChecksum == 0 {
		t.Skip("this erofs image has no superblock checksum compat flag set")
	}
	blkszbits := uint(sb[12])
	block := slices.Clone(meta[erofsSuperOffset : 1<<blkszbits])
	stored := binary.LittleEndian.Uint32(block[4:])
	binary.LittleEndian.PutUint32(block[4:], 0)
	if got := SuperblockChecksum(block); got != stored {
		t.Fatalf("SuperblockChecksum = %#x, want %#x (the value mkfs.erofs itself wrote)", got, stored)
	}
}

func TestSetRootModeRejectsNonErofsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-erofs")
	if err := os.WriteFile(path, bytes.Repeat([]byte{0x00}, 4096), 0o644); err != nil {
		t.Fatalf("write fake file: %v", err)
	}
	if err := SetRootMode(path, 0o755); err == nil {
		t.Fatal("SetRootMode must fail on a file that is not an erofs image")
	}
}
