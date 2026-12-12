// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package reflink

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Probe on a plain directory either succeeds (the test filesystem happens to
// support FICLONERANGE) or fails cleanly; either way it must not leave its
// probe files behind.
func TestProbeLeavesNoFilesBehindEitherWay(t *testing.T) {
	dir := t.TempDir()
	_ = Probe(dir) // result depends on the test filesystem; not asserted here.

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".reflink-probe-") {
			t.Errorf("Probe left a temporary file behind: %s", e.Name())
		}
	}
}

// Probe's error, when it fails, does not leak the random temporary file
// name: a probe that keeps failing the same way should report the same
// error text across calls.
func TestProbeErrorIsStableAcrossCalls(t *testing.T) {
	dir := t.TempDir()
	err1 := Probe(dir)
	err2 := Probe(dir)
	if (err1 == nil) != (err2 == nil) {
		t.Fatalf("Probe outcome changed between calls: %v, then %v", err1, err2)
	}
	if err1 != nil && err1.Error() != err2.Error() {
		t.Fatalf("Probe error text changed between calls on the same directory:\n%v\n%v", err1, err2)
	}
}

// Probe on a directory that does not exist fails without panicking.
func TestProbeMissingDirectory(t *testing.T) {
	if err := Probe(filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
		t.Fatal("Probe succeeded on a missing directory")
	}
}

// Probe calls probeClone exactly once, at the 4 KiB aligned offset and
// 8 KiB length composing a layered EROFS image uses.
func TestProbeCallsProbeCloneWithTheComposeAlignment(t *testing.T) {
	orig := probeClone
	t.Cleanup(func() { probeClone = orig })
	var calls int
	var gotOffset, gotLength int64
	probeClone = func(dst, src *os.File, dstOffset, length int64) error {
		calls++
		gotOffset, gotLength = dstOffset, length
		return nil
	}

	dir := t.TempDir()
	if err := Probe(dir); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if calls != 1 {
		t.Fatalf("probeClone called %d times, want 1", calls)
	}
	if gotOffset != 4096 || gotLength != 8192 {
		t.Fatalf("probeClone(dstOffset=%d, length=%d), want (4096, 8192)", gotOffset, gotLength)
	}
}

// An error from probeClone makes Probe fail and leaves no probe files
// behind, the same as a real FICLONERANGE failure would.
func TestProbeFailsWhenProbeCloneFailsAndLeavesNoFiles(t *testing.T) {
	orig := probeClone
	t.Cleanup(func() { probeClone = orig })
	probeClone = func(dst, src *os.File, dstOffset, length int64) error {
		return errors.New("simulated clone failure")
	}

	dir := t.TempDir()
	if err := Probe(dir); err == nil {
		t.Fatal("Probe succeeded although probeClone failed")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".reflink-probe-") {
			t.Errorf("Probe left a temporary file behind after probeClone failed: %s", e.Name())
		}
	}
}

// TestCloneRangeOnReflinkCapableFilesystem exercises the real FICLONERANGE
// syscall, cloning like Probe does: an 8 KiB source to the 4 KiB aligned
// offset 4096 of the destination. It needs a directory on a reflink-capable
// filesystem (XFS with reflink=1, or btrfs); set CUBELET_REFLINK_TEST_DIR to
// such a directory to run it. Skipped when the env var is unset, since most
// dev and CI filesystems (tmpfs, overlay, ext4) do not support it.
//
// To run it: make a loopback XFS with reflink=1 (truncate a file, mkfs.xfs
// -m reflink=1, mount -o loop; needs root or a --privileged container),
// point CUBELET_REFLINK_TEST_DIR at the mount, and run go test. See
// Cubelet/hack/reflink-xfs-test.sh, which does exactly this and is run by
// `make cubelet-mount-test`.
func TestCloneRangeOnReflinkCapableFilesystem(t *testing.T) {
	dir := os.Getenv("CUBELET_REFLINK_TEST_DIR")
	if dir == "" {
		t.Skip("CUBELET_REFLINK_TEST_DIR is not set; skipping the privileged FICLONERANGE test")
	}

	if err := Probe(dir); err != nil {
		t.Fatalf("Probe failed on a directory that is supposed to be reflink-capable: %v", err)
	}

	const (
		blockSize = 4096
		cloneSize = 8192
		cloneAt   = 4096
		dstTrunc  = cloneAt + cloneSize
	)
	srcPath := filepath.Join(dir, "reflink-src")
	dstPath := filepath.Join(dir, "reflink-dst")
	t.Cleanup(func() {
		os.Remove(srcPath)
		os.Remove(dstPath)
	})

	block := make([]byte, cloneSize)
	for i := range block {
		block[i] = byte(i)
	}
	if err := os.WriteFile(srcPath, block, 0o644); err != nil {
		t.Fatal(err)
	}
	src, err := os.OpenFile(srcPath, os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	dst, err := os.OpenFile(dstPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if err := dst.Truncate(dstTrunc); err != nil {
		t.Fatal(err)
	}

	if err := CloneRange(dst, src, cloneAt, cloneSize); err != nil {
		t.Fatalf("CloneRange: %v", err)
	}

	got := make([]byte, cloneSize)
	if _, err := dst.ReadAt(got, cloneAt); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, block) {
		t.Fatal("CloneRange did not place the source bytes at the destination offset (4096..12288)")
	}
	// Bytes before the cloned range must be untouched (still zero from Truncate).
	zero := make([]byte, blockSize)
	before := make([]byte, blockSize)
	if _, err := dst.ReadAt(before, 0); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, zero) {
		t.Fatal("CloneRange touched bytes outside its destination range (0..4096)")
	}
}
