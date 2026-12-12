// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofsimage

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// bigWindowCompress streams data through a zstd encoder configured for the
// given window. Streaming (Write/Close, not EncodeAll) is what makes the
// frame header declare the configured window outright instead of shrinking
// it to the actual payload size -- but only once the payload is at least as
// large as that window; a smaller payload still gets a shrunk window.
func bigWindowCompress(t *testing.T, data []byte, window int) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf, zstd.WithWindowSize(window), zstd.WithSingleSegment(false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Sanity check on the test helper itself: confirm the frame really declares
// a window above MaxDecoderWindow, so the Prepare-level test below is
// exercising what it claims to.
func TestBigWindowCompressDeclaresAWindowAboveTheLimit(t *testing.T) {
	const window = 2 * MaxDecoderWindow
	data := bytes.Repeat([]byte{0x5a}, window) // payload must be >= window, or the header shrinks it.
	encoded := bigWindowCompress(t, data, window)

	// NewReader does not parse the frame header until the first Read, so
	// the window check must be provoked by actually reading.
	hdr, err := zstd.NewReader(bytes.NewReader(encoded)) // no WithDecoderMaxWindow: default limit is MaxWindowSize.
	if err != nil {
		t.Fatalf("default-limit reader rejected the frame: %v", err)
	}
	if _, err := hdr.Read(make([]byte, 1)); err != nil {
		t.Fatalf("default-limit reader failed to read the frame: %v", err)
	}
	hdr.Close()

	limited, err := zstd.NewReader(bytes.NewReader(encoded), zstd.WithDecoderMaxWindow(MaxDecoderWindow))
	if err != nil {
		t.Fatalf("NewReader itself failed: %v", err)
	}
	defer limited.Close()
	if _, err := io.ReadAll(limited); err == nil {
		t.Fatal("a decoder limited to MaxDecoderWindow accepted a frame declaring a bigger window")
	} else if !strings.Contains(strings.ToLower(err.Error()), "window") {
		t.Fatalf("rejection error %v does not look like a window size error", err)
	}
}

// oversizedWindowFixture is a manifest whose one layer is compressed with a
// zstd window above MaxDecoderWindow. It never reaches compose (the
// download itself must fail), so its meta and inject blobs need not be a
// real EROFS image: Validate only checks that every blob is well formed.
func oversizedWindowFixture(t *testing.T) (*fixture, []byte) {
	t.Helper()
	const window = 2 * MaxDecoderWindow
	bigLayer := bytes.Repeat([]byte{0x5a}, window)
	bigLayerCompressed := bigWindowCompress(t, bigLayer, window)

	f := &fixture{blobs: map[string][]byte{}}
	blob := func(key string, data []byte, compressed []byte) rootfsmanifest.Blob {
		f.blobs[key] = data
		return rootfsmanifest.Blob{SHA256: digestOf(data), Size: int64(len(data)),
			CompressedSize: int64(len(compressed)), ObjectKey: key}
	}
	metaData := randomBlob(t, 4096)
	injectData := randomBlob(t, 4096)
	layer := blob("erofs/layers/c/l0.erofs.zst", bigLayer, bigLayerCompressed)
	layer.DiffID = digestOf([]byte("diff-0"))
	m, err := rootfsmanifest.New("c",
		blob("erofs/artifacts/rfs-1/meta.erofs.zst", metaData, compress(t, metaData)),
		[]rootfsmanifest.Blob{layer},
		blob("erofs/artifacts/rfs-1/inject.erofs.zst", injectData, compress(t, injectData)),
	)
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
	return f, bigLayerCompressed
}

// An object compressed with a zstd window above MaxDecoderWindow is
// rejected by Prepare and leaves no blob stored; objects with the default
// (small) window still pass, as every other Prepare test already shows.
func TestPrepareRejectsAnObjectWithAnOversizedZstdWindow(t *testing.T) {
	f, bigLayerCompressed := oversizedWindowFixture(t)
	m := newFakeMaster(t, f)
	e := newEnv(t)
	key := "erofs/layers/c/l0.erofs.zst"
	m.setOverride(key, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(bigLayerCompressed) })

	err := e.preparer().Prepare(context.Background(), e.request(m, f))
	if err == nil {
		t.Fatal("Prepare accepted an object compressed with an oversized zstd window")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "window") {
		t.Fatalf("Prepare = %v, want an error naming the window size, not some other failure", err)
	}
	e.requireNoLeftovers(t, false)
	if _, statErr := os.Stat(e.preparer().blobPath(digestOf(f.blobs[key]))); !os.IsNotExist(statErr) {
		t.Fatal("an object rejected for its oversized zstd window must not be stored as a blob")
	}
}
