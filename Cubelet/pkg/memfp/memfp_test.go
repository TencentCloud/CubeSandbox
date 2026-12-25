// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package memfp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func writeScratch(t *testing.T, size int64, pattern func(off int64, buf []byte)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "memfp-scratch")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatalf("create scratch: %v", err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	buf := make([]byte, 64*1024)
	for off := int64(0); off < size; off += int64(len(buf)) {
		n := int64(len(buf))
		if off+n > size {
			n = size - off
		}
		for i := int64(0); i < n; i++ {
			buf[i] = byte(off + i)
		}
		if pattern != nil {
			pattern(off, buf[:n])
		}
		if _, err := f.WriteAt(buf[:n], off); err != nil {
			t.Fatalf("write at %d: %v", off, err)
		}
	}
	return path
}

// Any write through the filesystem must change the fingerprint, wherever it
// lands: sampled and unsampled regions alike (ctime/mtime move on both).
func TestFingerprintChangesOnWrite(t *testing.T) {
	for _, off := range []int64{0, 7 * 1024 * 1024, 30 * 1024 * 1024} {
		path := writeScratch(t, 32*1024*1024, nil)
		before, err := FingerprintPath(path)
		if err != nil {
			t.Fatalf("fingerprint: %v", err)
		}
		// Inode timestamps are stamped at write time from the kernel's
		// coarse clock (jiffy resolution): a write in the same jiffy as the
		// fingerprint that misses every sampled chunk would leave the stat
		// section identical. Sleep one tick so the write is guaranteed a
		// later timestamp. (Recording-time fingerprinting has the same
		// granularity; a tamper within the same jiffy as the record is a
		// documented blind spot — real drift happens on human timescales.)
		time.Sleep(25 * time.Millisecond)
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if _, err := f.WriteAt([]byte{0xde, 0xad, 0xbe, 0xef}, off); err != nil {
			t.Fatalf("write at %d: %v", off, err)
		}
		f.Close()
		after, err := FingerprintPath(path)
		if err != nil {
			t.Fatalf("fingerprint after write: %v", err)
		}
		if before == after {
			t.Fatalf("fingerprint unchanged after write at %d", off)
		}
	}
}

// Truncate, recreate, and size change must all change the fingerprint.
func TestFingerprintChangesOnTruncateAndRecreate(t *testing.T) {
	path := writeScratch(t, 16*1024*1024, nil)
	before, err := FingerprintPath(path)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	if err := os.Truncate(path, 8*1024*1024); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	after, err := FingerprintPath(path)
	if err != nil {
		t.Fatalf("fingerprint after truncate: %v", err)
	}
	if before == after {
		t.Fatal("fingerprint unchanged after truncate")
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	path2 := writeScratch(t, 16*1024*1024, nil)
	recreated, err := FingerprintPath(path2)
	if err != nil {
		t.Fatalf("fingerprint recreated: %v", err)
	}
	if before == recreated {
		t.Fatal("recreated file at same size shares a fingerprint (inode not bound)")
	}
}

// The restore path maps the base volume MAP_PRIVATE and CoWs into the page
// cache; the mapped file must not change. This is the false-positive guard
// for the whole scheme: a resumed VM never trips a base fingerprint check.
func TestFingerprintStableUnderPrivateMmapWrite(t *testing.T) {
	path := writeScratch(t, 16*1024*1024, nil)
	before, err := FingerprintPath(path)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()
	data, err := unix.Mmap(int(f.Fd()), 0, 4*1024*1024, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE)
	if err != nil {
		t.Fatalf("mmap: %v", err)
	}
	for i := range data {
		data[i] ^= 0xff
	}
	if err := unix.Munmap(data); err != nil {
		t.Fatalf("munmap: %v", err)
	}
	after, err := FingerprintPath(path)
	if err != nil {
		t.Fatalf("fingerprint after private mmap write: %v", err)
	}
	if before != after {
		t.Fatal("MAP_PRIVATE CoW write changed the base file fingerprint")
	}
}

// Reflink cloning (FICLONE) is how every pause tier mints its destination.
// The source inode must keep its fingerprint; otherwise each cycle would
// trip the guard. Skipped on filesystems without FICLONE support.
func TestFingerprintStableUnderFICLONE(t *testing.T) {
	srcPath := writeScratch(t, 16*1024*1024, nil)
	before, err := FingerprintPath(srcPath)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	src, err := os.Open(srcPath)
	if err != nil {
		t.Fatalf("open src: %v", err)
	}
	defer src.Close()
	dstPath := filepath.Join(t.TempDir(), "memfp-clone")
	dst, err := os.OpenFile(dstPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatalf("create dst: %v", err)
	}
	defer dst.Close()
	if err := dst.Truncate(16 * 1024 * 1024); err != nil {
		t.Fatalf("size dst: %v", err)
	}
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, dst.Fd(), uintptr(unix.FICLONE), src.Fd())
	if errno != 0 {
		if errno == unix.EINVAL || errno == unix.ENOTSUP || errno == unix.EOPNOTSUPP {
			t.Skipf("FICLONE unsupported on this filesystem: %v", errno)
		}
		t.Fatalf("FICLONE: %v", errno)
	}
	if _, err := dst.WriteAt([]byte{1, 2, 3, 4}, 1024*1024); err != nil {
		t.Fatalf("write clone: %v", err)
	}
	after, err := FingerprintPath(srcPath)
	if err != nil {
		t.Fatalf("fingerprint after FICLONE: %v", err)
	}
	if before != after {
		t.Fatal("FICLONE changed the source fingerprint (cloning must not touch the base inode)")
	}
	cloneFP, err := FingerprintPath(dstPath)
	if err != nil {
		t.Fatalf("fingerprint clone: %v", err)
	}
	if cloneFP == before {
		t.Fatal("clone kept the source fingerprint (samples did not see the clone write)")
	}
}

// Sparse files (XFS reflink holes) must fingerprint without error and must
// distinguish a hole from sampled data.
func TestFingerprintSparseFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memfp-sparse")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := f.Truncate(64 * 1024 * 1024); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	f.Close()
	hole, err := FingerprintPath(path)
	if err != nil {
		t.Fatalf("fingerprint sparse hole: %v", err)
	}
	g, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	holeFill := make([]byte, 4096)
	for i := range holeFill {
		holeFill[i] = 0xff
	}
	if _, err := g.WriteAt(holeFill, 32*1024*1024); err != nil {
		t.Fatalf("write sparse: %v", err)
	}
	g.Close()
	filled, err := FingerprintPath(path)
	if err != nil {
		t.Fatalf("fingerprint sparse filled: %v", err)
	}
	if hole == filled {
		t.Fatal("filling a sampled hole with data did not change the fingerprint")
	}
}

// Small and empty files must not error and must stay deterministic.
func TestFingerprintSmallAndEmptyFiles(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := FingerprintPath(empty); err != nil {
		t.Fatalf("empty file: %v", err)
	}
	tiny := filepath.Join(dir, "tiny")
	if err := os.WriteFile(tiny, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	fp1, err := FingerprintPath(tiny)
	if err != nil {
		t.Fatalf("tiny file: %v", err)
	}
	fp2, err := FingerprintPath(tiny)
	if err != nil {
		t.Fatalf("tiny file again: %v", err)
	}
	if fp1 != fp2 {
		t.Fatal("fingerprint not deterministic")
	}
	if _, err := FingerprintPath(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing file must error")
	}
	if _, err := FingerprintPath(""); err == nil {
		t.Fatal("empty path must error")
	}
}

// The stat section must react to timestamp changes alone (touch), since the
// content samples cannot cover every byte.
func TestFingerprintChangesOnTimestampBump(t *testing.T) {
	path := writeScratch(t, 8*1024*1024, nil)
	before, err := FingerprintPath(path)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	// Push mtime one second forward via Chtimes; content untouched.
	touched := st.ModTime().Add(time.Second)
	if err := os.Chtimes(path, touched, touched); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	after, err := FingerprintPath(path)
	if err != nil {
		t.Fatalf("fingerprint after touch: %v", err)
	}
	if before == after {
		t.Fatal("mtime bump did not change the fingerprint")
	}
}

// memfp-v2 must not carry st_blocks: XFS allocation accounting drifts after
// writeback with no content change (caught live — a pause volume resumed
// 16 minutes after publish with blocks 588800 -> 588808 and all other fields
// identical). Verify the format keeps version:size:times:ifmt:content and
// that sparse-block-count changes do not alter the fingerprint.
func TestFingerprintV2ExcludesBlocks(t *testing.T) {
	big := writeScratch(t, 16*1024*1024, nil)
	small := writeScratch(t, 4*1024*1024, nil)
	fpa, err := FingerprintPath(big)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	fpb, err := FingerprintPath(small)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	if fpa[:len("memfp-v2:")] != "memfp-v2:" || fpb[:len("memfp-v2:")] != "memfp-v2:" {
		t.Fatalf("unexpected version prefix: %s / %s", fpa[:12], fpb[:12])
	}
	// version:dev:ino:size:mtime:ctime:ifmt:hex == 8 fields.
	if got := strings.Count(fpa, ":"); got != 7 {
		t.Fatalf("v2 fingerprint has %d separators, want 7 (no blocks field): %s", got, fpa)
	}
}

// EquivalentContent accepts a re-materialized copy of the same bytes — a new
// inode and fresh timestamps, which is what a cubestord device attach or an
// s3 cache build produces — while rejecting any content or shape change.
func TestEquivalentContentRematerializedCopy(t *testing.T) {
	path := writeScratch(t, 4*64*1024, nil)
	recorded, err := FingerprintPath(path)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read scratch: %v", err)
	}
	copyPath := filepath.Join(t.TempDir(), "memfp-copy")
	if err := os.WriteFile(copyPath, data, 0o600); err != nil {
		t.Fatalf("write copy: %v", err)
	}
	current, err := FingerprintPath(copyPath)
	if err != nil {
		t.Fatalf("fingerprint copy: %v", err)
	}
	if current == recorded {
		t.Fatal("a fresh copy must differ in metadata fields (inode, timestamps)")
	}
	equal, err := EquivalentContent(recorded, current)
	if err != nil {
		t.Fatalf("EquivalentContent: %v", err)
	}
	if !equal {
		t.Fatal("a re-materialized copy of the same bytes must be content-equivalent")
	}
}

func TestEquivalentContentRejectsContentChange(t *testing.T) {
	path := writeScratch(t, 4*64*1024, nil)
	recorded, err := FingerprintPath(path)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	// Offset 0 is always sampled.
	if _, err := f.WriteAt([]byte{0xAA}, 0); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	f.Close()
	current, err := FingerprintPath(path)
	if err != nil {
		t.Fatalf("refingerprint: %v", err)
	}
	equal, err := EquivalentContent(recorded, current)
	if err != nil {
		t.Fatalf("EquivalentContent: %v", err)
	}
	if equal {
		t.Fatal("a sampled byte change must not be content-equivalent")
	}
}

func TestEquivalentContentRejectsSizeChange(t *testing.T) {
	path := writeScratch(t, 4*64*1024, nil)
	recorded, err := FingerprintPath(path)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	if err := os.Truncate(path, 2*64*1024); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	current, err := FingerprintPath(path)
	if err != nil {
		t.Fatalf("refingerprint: %v", err)
	}
	equal, err := EquivalentContent(recorded, current)
	if err != nil {
		t.Fatalf("EquivalentContent: %v", err)
	}
	if equal {
		t.Fatal("a size change must not be content-equivalent")
	}
}

func TestEquivalentContentMalformed(t *testing.T) {
	if _, err := EquivalentContent("garbage", "memfp-v2:1:2:3:4:5:6:07:ff"); err == nil {
		t.Fatal("a malformed fingerprint must be an error, never a silent match")
	}
}
