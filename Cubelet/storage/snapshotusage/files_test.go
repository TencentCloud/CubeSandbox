// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package snapshotusage

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestSparseAllocationAndHardlinks(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "rootfs")
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Truncate(1 << 30); err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteAt([]byte("snapshot"), 1<<20); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(file)
	want := uint64(info.Sys().(*syscall.Stat_t).Blocks) * 512
	got, err := File(context.Background(), file)
	if err != nil {
		t.Fatal(err)
	}
	if got != want || got >= uint64(info.Size()) {
		t.Fatalf("allocated=%d want=%d logical=%d", got, want, info.Size())
	}
	link := filepath.Join(dir, "hardlink")
	if err = os.Link(file, link); err != nil {
		t.Fatal(err)
	}
	got, err = Files(context.Background(), file, link)
	if err != nil || got != want {
		t.Fatalf("hardlink allocation: %d %v", got, err)
	}
}

func TestMissingSymlinkCanceledAndSpecialFile(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", filepath.Join(dir, "missing"), link, "/dev/null"} {
		if _, err := Files(context.Background(), path); err == nil {
			t.Fatalf("accepted %q", path)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Files(ctx, dir); err == nil {
		t.Fatal("ignored cancellation")
	}
	if _, err := File(context.Background(), dir); err == nil {
		t.Fatal("accepted directory as backing file")
	}
}
