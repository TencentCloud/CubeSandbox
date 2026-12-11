// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsmanifest_test

import (
	"errors"
	"os"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// testdata/meta-3dev.erofs is a real mkfs.erofs 1.9.4 rebuild-mode meta
// (regenerate with testdata/gen-meta.sh). Its device table records three devices:
// blocks 5 @ uniaddr 1, blocks 4 @ uniaddr 6, blocks 2 @ uniaddr 10.
func openMeta(t *testing.T) *os.File {
	t.Helper()
	f, err := os.Open("testdata/meta-3dev.erofs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestVerifyMetaAcceptsMatchingDeviceTable(t *testing.T) {
	if err := sampleManifest(t).VerifyMeta(openMeta(t)); err != nil {
		t.Fatalf("VerifyMeta: %v", err)
	}
}

func TestVerifyMetaRejectsMismatches(t *testing.T) {
	cases := map[string]struct {
		meta   rootfsmanifest.Blob
		layers []rootfsmanifest.Blob
		inject rootfsmanifest.Blob
	}{
		"layers out of order": {blob('a', 4096),
			[]rootfsmanifest.Blob{layer('d', 16384), layer('b', 20480)}, blob('f', 8192)},
		"missing layer": {blob('a', 4096),
			[]rootfsmanifest.Blob{layer('b', 20480)}, blob('f', 8192)},
		"layer size differs": {blob('a', 4096),
			[]rootfsmanifest.Blob{layer('b', 20480), layer('d', 12288)}, blob('f', 12288)},
		"meta size differs (shifts every uniaddr)": {blob('a', 8192),
			[]rootfsmanifest.Blob{layer('b', 20480), layer('d', 16384)}, blob('f', 8192)},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			m, err := rootfsmanifest.New("c", c.meta, c.layers, c.inject)
			if err != nil {
				t.Fatal(err)
			}
			err = m.VerifyMeta(openMeta(t))
			if !errors.Is(err, rootfsmanifest.ErrMetaMismatch) {
				t.Fatalf("VerifyMeta = %v, want ErrMetaMismatch", err)
			}
		})
	}
}

func TestVerifyMetaRejectsNonEROFS(t *testing.T) {
	zero := make([]byte, 8192)
	f, err := os.CreateTemp(t.TempDir(), "meta")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(zero); err != nil {
		t.Fatal(err)
	}
	if err := sampleManifest(t).VerifyMeta(f); !errors.Is(err, rootfsmanifest.ErrMetaMismatch) {
		t.Fatalf("VerifyMeta = %v, want ErrMetaMismatch", err)
	}
}
