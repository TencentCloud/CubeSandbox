// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSanitizeRelativeMetaPath(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"config.json", "config.json"},
		{"sub/dir/state.json", "sub/dir/state.json"},
		{"./meta.json", "meta.json"},
	}
	for _, tc := range valid {
		got, err := sanitizeRelativeMetaPath(tc.in)
		if err != nil {
			t.Fatalf("sanitizeRelativeMetaPath(%q) unexpected err: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("sanitizeRelativeMetaPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"",
		".",
		"..",
		"../escape",
		"a/../../escape",
		"/abs/path",
		"catalog.json",
		"sub/catalog.json",
	}
	for _, in := range invalid {
		if got, err := sanitizeRelativeMetaPath(in); err == nil {
			t.Fatalf("sanitizeRelativeMetaPath(%q) = %q, want error", in, got)
		}
	}
}

func TestStreamSparseFilePreservesExtentsAndSkipsHoles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sparse.img")
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create sparse file: %v", err)
	}
	const totalSize = 8 * 1024 * 1024 // 8 MiB
	if err := f.Truncate(totalSize); err != nil {
		f.Close()
		t.Fatalf("truncate: %v", err)
	}
	payload1 := bytes.Repeat([]byte("A"), 4096)
	payload2 := bytes.Repeat([]byte("Z"), 8192)
	const off1 = 0
	const off2 = 4 * 1024 * 1024 // 4 MiB
	if _, err := f.WriteAt(payload1, off1); err != nil {
		f.Close()
		t.Fatalf("write payload1: %v", err)
	}
	if _, err := f.WriteAt(payload2, off2); err != nil {
		f.Close()
		t.Fatalf("write payload2: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	type extent struct {
		offset uint64
		data   []byte
	}
	var chunks []extent
	sentBytes, err := streamSparseFile(context.Background(), path, func(offset uint64, data []byte) error {
		chunks = append(chunks, extent{
			offset: offset,
			data:   append([]byte(nil), data...),
		})
		return nil
	})
	if err != nil {
		t.Fatalf("streamSparseFile failed: %v", err)
	}
	if len(chunks) == 0 {
		t.Fatal("expected at least one chunk")
	}

	dstPath := filepath.Join(dir, "reconstructed.img")
	dst, err := os.Create(dstPath)
	if err != nil {
		t.Fatalf("create dst: %v", err)
	}
	if err := dst.Truncate(totalSize); err != nil {
		dst.Close()
		t.Fatalf("truncate dst: %v", err)
	}
	for _, ch := range chunks {
		if _, err := dst.WriteAt(ch.data, int64(ch.offset)); err != nil {
			dst.Close()
			t.Fatalf("WriteAt(%d): %v", ch.offset, err)
		}
	}
	if err := dst.Close(); err != nil {
		t.Fatalf("close dst: %v", err)
	}

	origBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read orig: %v", err)
	}
	gotBytes, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatalf("read dst: %v", err)
	}
	if !bytes.Equal(origBytes, gotBytes) {
		t.Fatal("reconstructed sparse file differs from original")
	}
	if sentBytes >= totalSize {
		t.Fatalf("expected sparse transfer to send less than %d bytes, sent %d", totalSize, sentBytes)
	}
}

func TestStreamMetaDirFilesExcludesCatalogJSON(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "catalog.json"), []byte(`{"skip":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"ok":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "empty.json"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "exact.bin"), bytes.Repeat([]byte("X"), snapshotTransferChunkBytes), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nested", "state.json"), []byte(`{"nested":2}`), 0o644); err != nil {
		t.Fatal(err)
	}

	seen := map[string][]byte{}
	eofSeen := map[string]int{}
	if err := streamMetaDirFiles(context.Background(), dir, func(relPath string, _ uint64, data []byte, eof bool) error {
		seen[relPath] = append(seen[relPath], data...)
		if eof {
			eofSeen[relPath]++
		}
		return nil
	}); err != nil {
		t.Fatalf("streamMetaDirFiles failed: %v", err)
	}

	if _, hasCatalog := seen["catalog.json"]; hasCatalog {
		t.Fatal("catalog.json must be excluded from meta stream")
	}
	if string(seen["config.json"]) != `{"ok":1}` {
		t.Fatalf("config.json = %q", string(seen["config.json"]))
	}
	if string(seen["nested/state.json"]) != `{"nested":2}` {
		t.Fatalf("nested/state.json = %q", string(seen["nested/state.json"]))
	}
	if len(seen["empty.json"]) != 0 {
		t.Fatalf("empty.json len = %d, want 0", len(seen["empty.json"]))
	}
	if len(seen["exact.bin"]) != snapshotTransferChunkBytes {
		t.Fatalf("exact.bin len = %d, want %d", len(seen["exact.bin"]), snapshotTransferChunkBytes)
	}
	for _, rel := range []string{"config.json", "empty.json", "exact.bin", "nested/state.json"} {
		if eofSeen[rel] != 1 {
			t.Fatalf("file %s eof count = %d, want 1", rel, eofSeen[rel])
		}
	}
}

func TestValidateChunkRange(t *testing.T) {
	if err := validateChunkRange(0, 4096, 8192); err != nil {
		t.Fatalf("expected valid range, got %v", err)
	}
	if err := validateChunkRange(4096, 4096, 8192); err != nil {
		t.Fatalf("expected exact boundary range valid, got %v", err)
	}
	if err := validateChunkRange(4097, 4096, 8192); err == nil {
		t.Fatal("expected out-of-bounds error")
	}
	if err := validateChunkRange(^uint64(0)-10, 100, ^uint64(0)); err == nil {
		t.Fatal("expected uint64 overflow error")
	}
	if err := validateChunkRange(uint64(1)<<63, 1, ^uint64(0)); err == nil {
		t.Fatal("expected > math.MaxInt64 offset error")
	}
}

func TestWrapExportStreamErrPreservesStatusCodes(t *testing.T) {
	if got := status.Code(wrapExportStreamErr(context.Canceled, "stream rootfs")); got != codes.Canceled {
		t.Fatalf("Canceled code = %v, want %v", got, codes.Canceled)
	}
	if got := status.Code(wrapExportStreamErr(context.DeadlineExceeded, "stream rootfs")); got != codes.DeadlineExceeded {
		t.Fatalf("DeadlineExceeded code = %v, want %v", got, codes.DeadlineExceeded)
	}
	existing := status.Error(codes.Unavailable, "peer down")
	if got := wrapExportStreamErr(existing, "stream rootfs"); got != existing {
		t.Fatalf("existing gRPC status was rewritten: got %v, want %v", got, existing)
	}
	if got := status.Code(wrapExportStreamErr(errors.New("io error"), "stream rootfs")); got != codes.Internal {
		t.Fatalf("plain error code = %v, want %v", got, codes.Internal)
	}
}
