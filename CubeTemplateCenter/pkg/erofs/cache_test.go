// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofs

import (
	"os"
	"path/filepath"
	"testing"
)

// fakeDisk reports a fixed total and a used amount that callers mutate
// directly, so tests can simulate the disk filling up without touching a
// real file system.
type fakeDisk struct {
	total uint64
	used  uint64
}

func (d *fakeDisk) usage(string) (total, avail uint64, err error) {
	if d.used >= d.total {
		return d.total, 0, nil
	}
	return d.total, d.total - d.used, nil
}

func writeFileOfSize(t *testing.T, path string, n int) {
	t.Helper()
	if err := os.WriteFile(path, make([]byte, n), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestBlobCacheEvictsLeastRecentlyUsed(t *testing.T) {
	dir := t.TempDir()
	disk := &fakeDisk{total: 1000, used: 0}
	c, err := NewBlobCacheWithDisk(dir, 0.5, disk.usage)
	if err != nil {
		t.Fatalf("NewBlobCacheWithDisk: %v", err)
	}

	src1 := filepath.Join(t.TempDir(), "a")
	writeFileOfSize(t, src1, 100)
	if _, release, err := c.Add("a", src1); err != nil {
		t.Fatalf("Add a: %v", err)
	} else {
		release()
	}
	disk.used = 100

	src2 := filepath.Join(t.TempDir(), "b")
	writeFileOfSize(t, src2, 100)
	if _, release, err := c.Add("b", src2); err != nil {
		t.Fatalf("Add b: %v", err)
	} else {
		release()
	}
	disk.used = 200

	// Touch "a" so "b" becomes the least recently used entry, then push the
	// disk over the 50% limit (500 of 1000) to force an eviction.
	if _, release, ok := c.Acquire("a"); !ok {
		t.Fatal("Acquire a: not found")
	} else {
		release()
	}
	disk.used = 600
	c.Reclaim()

	if _, _, ok := c.Acquire("b"); ok {
		t.Fatal("b (least recently used) should have been evicted")
	}
	if _, release, ok := c.Acquire("a"); !ok {
		t.Fatal("a (more recently used) should still be cached")
	} else {
		release()
	}
}

func TestBlobCacheKeepsPinnedEntries(t *testing.T) {
	dir := t.TempDir()
	disk := &fakeDisk{total: 1000, used: 0}
	c, err := NewBlobCacheWithDisk(dir, 0.5, disk.usage)
	if err != nil {
		t.Fatalf("NewBlobCacheWithDisk: %v", err)
	}

	src := filepath.Join(t.TempDir(), "pinned")
	writeFileOfSize(t, src, 100)
	_, release, err := c.Add("pinned", src)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	disk.used = 900 // far over the limit while the entry is still pinned

	c.Reclaim()
	if _, err := os.Stat(filepath.Join(c.Dir(), "pinned")); err != nil {
		t.Fatalf("a pinned entry must not be evicted while held: %v", err)
	}
	release()
}

func TestBlobCacheAddRefusesWhenDiskStaysFull(t *testing.T) {
	dir := t.TempDir()
	disk := &fakeDisk{total: 1000, used: 950}
	c, err := NewBlobCacheWithDisk(dir, 0.5, disk.usage)
	if err != nil {
		t.Fatalf("NewBlobCacheWithDisk: %v", err)
	}

	src := filepath.Join(t.TempDir(), "x")
	writeFileOfSize(t, src, 10)
	if _, _, err := c.Add("x", src); err != ErrBlobCacheDiskFull {
		t.Fatalf("Add on a full disk = %v, want ErrBlobCacheDiskFull", err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("source file must be left in place when Add refuses it: %v", err)
	}
}

// TestBlobCacheAddOnExistingNamePinsExistingAndRemovesSrc checks that Add,
// when name is already cached, pins the existing entry instead of renaming
// a new src over it: another build may still be pinning (reading) the
// existing file, and overwriting it under that build would swap its content
// out from under it.
func TestBlobCacheAddOnExistingNamePinsExistingAndRemovesSrc(t *testing.T) {
	dir := t.TempDir()
	disk := &fakeDisk{total: 1000, used: 0}
	c, err := NewBlobCacheWithDisk(dir, 0.8, disk.usage)
	if err != nil {
		t.Fatalf("NewBlobCacheWithDisk: %v", err)
	}

	first := filepath.Join(t.TempDir(), "first")
	if err := os.WriteFile(first, []byte("original content"), 0o644); err != nil {
		t.Fatalf("write first: %v", err)
	}
	path1, release1, err := c.Add("dup", first)
	if err != nil {
		t.Fatalf("Add first: %v", err)
	}
	defer release1()

	second := filepath.Join(t.TempDir(), "second")
	if err := os.WriteFile(second, []byte("different content, must not land"), 0o644); err != nil {
		t.Fatalf("write second: %v", err)
	}
	path2, release2, err := c.Add("dup", second)
	if err != nil {
		t.Fatalf("Add second (same name): %v", err)
	}
	defer release2()

	if path1 != path2 {
		t.Fatalf("Add on an existing name returned a different path: %q vs %q", path1, path2)
	}
	got, err := os.ReadFile(path1)
	if err != nil {
		t.Fatalf("read cached entry: %v", err)
	}
	if string(got) != "original content" {
		t.Fatalf("cached entry content = %q, want the original content untouched", got)
	}
	if _, err := os.Stat(second); !os.IsNotExist(err) {
		t.Fatalf("src of the second Add must be removed, stat err = %v", err)
	}
}
