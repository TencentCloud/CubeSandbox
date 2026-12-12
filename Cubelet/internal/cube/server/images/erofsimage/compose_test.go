// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofsimage

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// mismatchedMetaFixture builds a manifest whose declared layer[1] size
// disagrees with the real meta-3dev.erofs device table (which expects
// 16 KiB at that slot), while every blob is otherwise well formed and
// self-consistent (sha256 and size agree with its own bytes). Compose must
// still fail once it checks the composite against the meta device table.
func mismatchedMetaFixture(t *testing.T) *fixture {
	t.Helper()
	meta, err := os.ReadFile("testdata/meta-3dev.erofs")
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{blobs: map[string][]byte{}}
	blob := func(key string, data []byte) rootfsmanifest.Blob {
		f.blobs[key] = data
		return rootfsmanifest.Blob{SHA256: digestOf(data), Size: int64(len(data)),
			CompressedSize: int64(len(compress(t, data))), ObjectKey: key}
	}
	l0 := blob("erofs/layers/c/l0.erofs.zst", randomBlob(t, 20480))
	l0.DiffID = digestOf([]byte("diff-0"))
	// The real device table expects 16 KiB here; give it 20 KiB of
	// well-formed (but meta-disagreeing) data instead.
	l1 := blob("erofs/layers/c/l1.erofs.zst", randomBlob(t, 20480))
	l1.DiffID = digestOf([]byte("diff-1"))
	m, err := rootfsmanifest.New("c", blob("erofs/artifacts/rfs-1/meta.erofs.zst", meta),
		[]rootfsmanifest.Blob{l0, l1}, blob("erofs/artifacts/rfs-1/inject.erofs.zst", randomBlob(t, 8192)))
	if err != nil {
		t.Fatal(err)
	}
	f.manifest = m
	if f.encoded, err = m.Marshal(); err != nil {
		t.Fatal(err)
	}
	if f.digest, err = m.Digest(); err != nil {
		t.Fatal(err)
	}
	return f
}

// A manifest whose device table disagrees with the real EROFS meta fails
// VerifyMeta during compose, and no partial image, record or manifest is
// left behind.
func TestPrepareFailsWhenMetaDeviceTableDisagrees(t *testing.T) {
	f := mismatchedMetaFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)

	err := e.preparer().Prepare(context.Background(), e.request(m, f))
	if err == nil {
		t.Fatal("Prepare succeeded although the manifest disagrees with the meta device table")
	}
	if !strings.Contains(err.Error(), rootfsmanifest.ErrMetaMismatch.Error()) {
		t.Fatalf("Prepare = %v, want it to wrap rootfsmanifest.ErrMetaMismatch", err)
	}
	e.requireNoLeftovers(t, false)
	// The downloaded blobs stay: they matched their own sha256 and size, and
	// may be reused once the manifest is corrected.
	if _, err := os.Stat(e.preparer().blobPath(digestOf(f.blobs["erofs/layers/c/l0.erofs.zst"]))); err != nil {
		t.Errorf("a verified blob was removed after an unrelated meta mismatch: %v", err)
	}
}
