// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofs

import (
	"bytes"
	"context"
	"testing"
)

func decompressAll(t *testing.T, compressed []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	if _, err := Decompress(&buf, bytes.NewReader(compressed)); err != nil {
		t.Fatalf("Decompress: %v", err)
	}
	return buf.Bytes()
}

func TestCompressDecompressRoundTrip(t *testing.T) {
	src := bytes.Repeat([]byte("the quick brown fox jumps over the lazy dog "), 1000)
	var compressed bytes.Buffer
	n, err := Compress(context.Background(), &compressed, bytes.NewReader(src), 4)
	if err != nil {
		t.Fatalf("Compress: %v", err)
	}
	if n != int64(compressed.Len()) {
		t.Fatalf("Compress returned %d, wrote %d", n, compressed.Len())
	}
	got := decompressAll(t, compressed.Bytes())
	if !bytes.Equal(got, src) {
		t.Fatalf("round trip mismatch: got %d bytes, want %d", len(got), len(src))
	}
}

func TestCompressOutputIndependentOfWorkerCount(t *testing.T) {
	src := bytes.Repeat([]byte("abcdefghijklmnopqrstuvwxyz0123456789"), 400000)

	var c1, c4 bytes.Buffer
	if _, err := Compress(context.Background(), &c1, bytes.NewReader(src), 1); err != nil {
		t.Fatalf("Compress workers=1: %v", err)
	}
	if _, err := Compress(context.Background(), &c4, bytes.NewReader(src), 4); err != nil {
		t.Fatalf("Compress workers=4: %v", err)
	}

	got1 := decompressAll(t, c1.Bytes())
	got4 := decompressAll(t, c4.Bytes())
	if !bytes.Equal(got1, src) || !bytes.Equal(got4, src) {
		t.Fatalf("decompressed output does not match source")
	}
	if !bytes.Equal(got1, got4) {
		t.Fatalf("decompressed output differs between worker counts")
	}
}

func TestCompressIndependentFrames(t *testing.T) {
	// Larger than one FrameSize so the stream has more than one independent
	// frame; decompressing either compression must still reproduce the
	// source exactly regardless of how the frames were split across workers.
	src := bytes.Repeat([]byte{0xAB, 0xCD, 0xEF, 0x01}, (FrameSize*2+37)/4)

	var low, high bytes.Buffer
	if _, err := Compress(context.Background(), &low, bytes.NewReader(src), 1); err != nil {
		t.Fatalf("Compress workers=1: %v", err)
	}
	if _, err := Compress(context.Background(), &high, bytes.NewReader(src), 8); err != nil {
		t.Fatalf("Compress workers=8: %v", err)
	}
	if got := decompressAll(t, low.Bytes()); !bytes.Equal(got, src) {
		t.Fatalf("workers=1 decompressed mismatch: got %d bytes, want %d", len(got), len(src))
	}
	if got := decompressAll(t, high.Bytes()); !bytes.Equal(got, src) {
		t.Fatalf("workers=8 decompressed mismatch: got %d bytes, want %d", len(got), len(src))
	}
}

func TestCompressEmptyInput(t *testing.T) {
	var compressed bytes.Buffer
	n, err := Compress(context.Background(), &compressed, bytes.NewReader(nil), 2)
	if err != nil {
		t.Fatalf("Compress: %v", err)
	}
	if n != int64(compressed.Len()) || compressed.Len() == 0 {
		t.Fatalf("Compress of empty input wrote %d bytes (n=%d), want at least the empty zstd frame", compressed.Len(), n)
	}
	got := decompressAll(t, compressed.Bytes())
	if len(got) != 0 {
		t.Fatalf("decompressed empty input to %d bytes, want 0", len(got))
	}
}
