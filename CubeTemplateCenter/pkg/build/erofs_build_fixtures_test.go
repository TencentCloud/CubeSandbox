// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/erofs"
	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore"
	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore/memory"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// buildFakeLayerTar returns a minimal, valid uncompressed tar stream a real
// mkfs.erofs can convert: one directory and one regular file.
func buildFakeLayerTar(t *testing.T, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	entries := []*tar.Header{
		{Name: "usr/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: time.Unix(1700000000, 0), Format: tar.FormatPAX},
		{Name: "usr/marker", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content)), ModTime: time.Unix(1700000000, 0), Format: tar.FormatPAX},
	}
	for _, hdr := range entries {
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(content)); err != nil {
				t.Fatalf("write tar content: %v", err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	return buf.Bytes()
}

// realEROFSConverter returns the pinned mkfs.erofs from
// CUBE_TEMPLATE_CENTER_MKFS_EROFS. In CI (CI set, or
// CUBE_REQUIRE_EROFS_TESTS=1) a missing or wrong-version mkfs.erofs fails the
// test instead of skipping it, mirroring pkg/erofs/mkfs_test.go's
// realConverter (test files cannot be imported across packages).
func realEROFSConverter(t *testing.T) *erofs.Converter {
	t.Helper()
	conv, err := erofs.NewConverter(context.Background(), os.Getenv("CUBE_TEMPLATE_CENTER_MKFS_EROFS"))
	if err != nil {
		if os.Getenv("CI") != "" || os.Getenv("CUBE_REQUIRE_EROFS_TESTS") == "1" {
			t.Fatalf("mkfs.erofs %s is required in CI (set CUBE_TEMPLATE_CENTER_MKFS_EROFS): %v", rootfsmanifest.ConverterVersion, err)
		}
		t.Skipf("mkfs.erofs %s is not available (set CUBE_TEMPLATE_CENTER_MKFS_EROFS): %v", rootfsmanifest.ConverterVersion, err)
	}
	return conv
}

// fakeLayer is an in-memory erofs.Layer, mirroring pkg/erofs/mkfs_test.go's
// memLayer.
type fakeLayer struct {
	diffID string
	data   []byte
	opens  int
	// openErr, when set, is returned by Open instead of the data.
	openErr error
}

func newFakeLayer(data []byte) *fakeLayer {
	sum := sha256.Sum256(data)
	return &fakeLayer{diffID: "sha256:" + hex.EncodeToString(sum[:]), data: data}
}

func (l *fakeLayer) DiffID() string { return l.diffID }
func (l *fakeLayer) Open(context.Context) (io.ReadCloser, error) {
	l.opens++
	if l.openErr != nil {
		return nil, l.openErr
	}
	return io.NopCloser(&nopReader{data: l.data}), nil
}

type nopReader struct {
	data []byte
	off  int
}

func (r *nopReader) Read(p []byte) (int, error) {
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	return n, nil
}

// memObjectStore adapts pkgs/blobstore/memory to erofs.ObjectStore, mirroring
// pkg/erofs/mkfs_test.go's memStore.
type memObjectStore struct{ s *memory.Store }

func newMemObjectStore() memObjectStore { return memObjectStore{s: memory.New(blobstore.Config{})} }

func (m memObjectStore) PutIfNotExists(ctx context.Context, key string, r io.Reader, size int64, sha string) error {
	_, err := m.s.Put(ctx, key, r, blobstore.PutOptions{Size: size, SHA256: sha, IfNotExists: true})
	return err
}

func (m memObjectStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	obj, err := m.s.Get(ctx, key, blobstore.GetOptions{})
	if err != nil {
		return nil, err
	}
	return obj.Body, nil
}

func (m memObjectStore) Stat(ctx context.Context, key string) (int64, string, error) {
	info, err := m.s.Stat(ctx, key)
	return info.Size, info.SHA256, err
}

// minimalManifestFixture hand-builds a valid, minimal rootfs manifest
// without running mkfs.erofs, for tests that only need a well-formed
// manifest object (not a real EROFS image).
func minimalManifestFixture() (*rootfsmanifest.Manifest, error) {
	sha := func(seed string) string {
		sum := sha256.Sum256([]byte(seed))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	const converterID = "mkfs.erofs-1.9.4"
	metaSHA, layerSHA, injectSHA := sha("meta"), sha("layer-0"), sha("inject")
	diffID := sha("diff-0")

	metaKey, err := rootfsmanifest.ArtifactObjectKey("rfs-fixture-001", rootfsmanifest.RoleMeta, metaSHA)
	if err != nil {
		return nil, err
	}
	injectKey, err := rootfsmanifest.ArtifactObjectKey("rfs-fixture-001", rootfsmanifest.RoleInject, injectSHA)
	if err != nil {
		return nil, err
	}
	layerKey, err := rootfsmanifest.LayerObjectKey(converterID, diffID, layerSHA)
	if err != nil {
		return nil, err
	}

	meta := rootfsmanifest.Blob{SHA256: metaSHA, Size: rootfsmanifest.BlockSize, CompressedSize: 64, ObjectKey: metaKey}
	layer := rootfsmanifest.Blob{DiffID: diffID, SHA256: layerSHA, Size: rootfsmanifest.BlockSize, CompressedSize: 64, ObjectKey: layerKey}
	inject := rootfsmanifest.Blob{SHA256: injectSHA, Size: rootfsmanifest.BlockSize, CompressedSize: 64, ObjectKey: injectKey}
	return rootfsmanifest.New(converterID, meta, []rootfsmanifest.Blob{layer}, inject)
}

// fakeLeaseIndex is an erofsBlobRecords fake: Lease answers from a fixed
// table (looked up again on every call, so a test can mutate it between the
// build's own lease and a later lease renewal), and Abandon records every
// call it receives.
type fakeLeaseIndex struct {
	leases map[string]erofs.LayerLease

	leaseCalls   [][]string
	abandonCalls [][]erofs.StoredObject
	abandonErr   error
}

func newFakeLeaseIndex() *fakeLeaseIndex {
	return &fakeLeaseIndex{leases: map[string]erofs.LayerLease{}}
}

func (f *fakeLeaseIndex) Lease(_ context.Context, _ string, diffIDs []string) ([]erofs.LayerLease, error) {
	f.leaseCalls = append(f.leaseCalls, append([]string(nil), diffIDs...))
	out := make([]erofs.LayerLease, len(diffIDs))
	for i, d := range diffIDs {
		if l, ok := f.leases[d]; ok {
			out[i] = l
			continue
		}
		out[i] = erofs.LayerLease{DiffID: d, Status: erofs.LeaseMissing}
	}
	return out, nil
}

func (f *fakeLeaseIndex) Abandon(_ context.Context, _, _ string, stored []erofs.StoredObject) (int, error) {
	f.abandonCalls = append(f.abandonCalls, append([]erofs.StoredObject(nil), stored...))
	if f.abandonErr != nil {
		return 0, f.abandonErr
	}
	return len(stored), nil
}

// totalAbandoned flattens every Abandon call's stored objects.
func (f *fakeLeaseIndex) totalAbandoned() []erofs.StoredObject {
	var out []erofs.StoredObject
	for _, c := range f.abandonCalls {
		out = append(out, c...)
	}
	return out
}

// hexFill returns 64 repetitions of c, a cheap way to build syntactically
// valid sha256 hex digests for tests that do not care about real content.
func hexFill(c byte) string {
	b := make([]byte, 64)
	for i := range b {
		b[i] = c
	}
	return string(b)
}
