// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsmanifest_test

import (
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

func sha(c byte) string { return "sha256:" + strings.Repeat(string(c), 64) }

func blob(c byte, size int64) rootfsmanifest.Blob {
	return rootfsmanifest.Blob{
		SHA256:         sha(c),
		Size:           size,
		CompressedSize: size / 2,
		ObjectKey:      "rootfs/blobs/" + string(c),
	}
}

func layer(c byte, size int64) rootfsmanifest.Blob {
	b := blob(c, size)
	b.DiffID = sha(c + 1)
	return b
}

// sampleManifest mirrors testdata/meta-3dev.erofs: a 4 KiB meta followed by
// two layer blobs (20 KiB, 16 KiB) and a 8 KiB inject layer.
func sampleManifest(t *testing.T) *rootfsmanifest.Manifest {
	t.Helper()
	m, err := rootfsmanifest.New("erofs-utils-1.9.4-abc123",
		blob('a', 4096),
		[]rootfsmanifest.Blob{layer('b', 20480), layer('d', 16384)},
		blob('f', 8192))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return m
}

func TestExtentsPlaceBlobsBackToBackInBlockUnits(t *testing.T) {
	m := sampleManifest(t)
	type want struct {
		role   rootfsmanifest.Role
		index  int
		offset int64
		length int64
	}
	wants := []want{
		{rootfsmanifest.RoleMeta, 0, 0, 4096},
		{rootfsmanifest.RoleLayer, 0, 4096, 20480},
		{rootfsmanifest.RoleLayer, 1, 24576, 16384},
		{rootfsmanifest.RoleInject, 0, 40960, 8192},
	}
	got := m.Extents()
	if len(got) != len(wants) {
		t.Fatalf("got %d extents, want %d", len(got), len(wants))
	}
	for i, w := range wants {
		e := got[i]
		if e.Role != w.role || e.Index != w.index || e.Offset != w.offset || e.Blob.Size != w.length {
			t.Errorf("extent %d = {%s %d off=%d len=%d}, want {%s %d off=%d len=%d}",
				i, e.Role, e.Index, e.Offset, e.Blob.Size, w.role, w.index, w.offset, w.length)
		}
	}
}

func TestCompositeSizeIsPaddedTo2MiB(t *testing.T) {
	m := sampleManifest(t)
	if m.CompositeSize != 2<<20 {
		t.Fatalf("CompositeSize = %d, want %d", m.CompositeSize, 2<<20)
	}
	big, err := rootfsmanifest.New("c", blob('a', 8192),
		[]rootfsmanifest.Blob{layer('b', 2<<20)}, blob('f', 4096))
	if err != nil {
		t.Fatal(err)
	}
	// 8 KiB + 2 MiB + 4 KiB spills into a second 2 MiB unit.
	if big.CompositeSize != 4<<20 {
		t.Fatalf("CompositeSize = %d, want %d", big.CompositeSize, 4<<20)
	}
}
