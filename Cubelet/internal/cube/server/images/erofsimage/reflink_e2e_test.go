// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofsimage

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestPrepareWithRealFICloneRange exercises the production path end to end:
// the default Cloner (FICloneRange{}), reflinking blobs into the composite
// on a real reflink-capable filesystem. Set CUBELET_REFLINK_TEST_DIR to a
// directory on such a filesystem (XFS with reflink=1, or btrfs) to run it.
// Skipped when the env var is unset, since most dev and CI filesystems do
// not support FICLONERANGE.
//
// To run it: make a loopback XFS with reflink=1 (truncate a file, mkfs.xfs
// -m reflink=1, mount -o loop; needs root or a --privileged container),
// point CUBELET_REFLINK_TEST_DIR at the mount, and run go test. See
// Cubelet/hack/reflink-xfs-test.sh, which does exactly this (together with
// pkg/reflink's TestCloneRangeOnReflinkCapableFilesystem) and is run by
// `make cubelet-mount-test`.
func TestPrepareWithRealFICloneRange(t *testing.T) {
	dir := os.Getenv("CUBELET_REFLINK_TEST_DIR")
	if dir == "" {
		t.Skip("CUBELET_REFLINK_TEST_DIR is not set; skipping the privileged FICLONERANGE end-to-end test")
	}

	f := newFixture(t)
	m := newFakeMaster(t, f)
	root, err := os.MkdirTemp(dir, "erofsimage-reflink-e2e-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	imageDir := filepath.Join(root, "cubebox_os_image", "rfs-1")
	if err := os.MkdirAll(imageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	e := &env{
		blobDir:   filepath.Join(root, "cubebox_os_image", BlobDirName),
		imagePath: filepath.Join(imageDir, "rfs-1.ext4"),
	}
	// No Cloner override: Prepare uses the production default, FICloneRange.
	p := &Preparer{BlobDir: e.blobDir, RetryBackoff: time.Millisecond}

	if err := p.Prepare(context.Background(), e.request(m, f)); err != nil {
		t.Fatalf("Prepare with real FICLONERANGE: %v", err)
	}
	e.requireComposite(t, f)
}
