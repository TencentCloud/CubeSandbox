// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofs

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestSetRootModeOnRealMeta builds a tiny real EROFS image with the pinned
// mkfs.erofs, sets its root mode and checks the mode and superblock
// checksum the same way mkfs_test.go's checkRootMode does.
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
	if err := SetRootMode(meta, 0o755); err != nil {
		t.Fatalf("SetRootMode: %v", err)
	}
	data, err := os.ReadFile(meta)
	if err != nil {
		t.Fatalf("read meta: %v", err)
	}
	checkRootMode(t, data, 0o755)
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
