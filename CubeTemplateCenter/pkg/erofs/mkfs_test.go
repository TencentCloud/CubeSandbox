// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofs

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore"
	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore/memory"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// realConverter returns the pinned mkfs.erofs, from
// CUBE_TEMPLATE_CENTER_MKFS_EROFS or PATH. In CI (CI set, or
// CUBE_REQUIRE_EROFS_TESTS=1) a missing or wrong-version mkfs.erofs fails the
// test instead of skipping it, so CI cannot silently lose this coverage; see
// pkg/image/shrink_e2e_test.go's requireExt4Tools for the same pattern.
// Outside CI it still skips, so a plain `go test` works without the binary.
func realConverter(t *testing.T) *Converter {
	t.Helper()
	conv, err := NewConverter(context.Background(), os.Getenv("CUBE_TEMPLATE_CENTER_MKFS_EROFS"))
	if err != nil {
		if os.Getenv("CI") != "" || os.Getenv("CUBE_REQUIRE_EROFS_TESTS") == "1" {
			t.Fatalf("mkfs.erofs %s is required in CI (set CUBE_TEMPLATE_CENTER_MKFS_EROFS): %v", rootfsmanifest.ConverterVersion, err)
		}
		t.Skipf("mkfs.erofs %s is not available (set CUBE_TEMPLATE_CENTER_MKFS_EROFS): %v", rootfsmanifest.ConverterVersion, err)
	}
	return conv
}

type tarEntry struct {
	name string
	typ  byte
	mode int64
	uid  int
	data string
	link string
}

func buildTar(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, Uid: e.uid, Gid: e.uid,
			ModTime: time.Unix(1700000000, 0), Linkname: e.link, Format: tar.FormatPAX}
		if e.typ == tar.TypeReg {
			hdr.Size = int64(len(e.data))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.data)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type memLayer struct {
	diffID string
	data   []byte
	opens  int
}

func newMemLayer(data []byte) *memLayer {
	sum := sha256.Sum256(data)
	return &memLayer{diffID: "sha256:" + hex.EncodeToString(sum[:]), data: data}
}

func (l *memLayer) DiffID() string { return l.diffID }
func (l *memLayer) Open(context.Context) (io.ReadCloser, error) {
	l.opens++
	return io.NopCloser(bytes.NewReader(l.data)), nil
}

// memStore adapts the in-memory blobstore to ObjectStore.
type memStore struct{ s *memory.Store }

func newMemStore() memStore { return memStore{s: memory.New(blobstore.Config{})} }

func (m memStore) PutIfNotExists(ctx context.Context, key string, r io.Reader, size int64, sha string) error {
	_, err := m.s.Put(ctx, key, r, blobstore.PutOptions{Size: size, SHA256: sha, IfNotExists: true})
	return err
}

func (m memStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	obj, err := m.s.Get(ctx, key, blobstore.GetOptions{})
	if err != nil {
		return nil, err
	}
	return obj.Body, nil
}

func (m memStore) Stat(ctx context.Context, key string) (int64, string, error) {
	info, err := m.s.Stat(ctx, key)
	return info.Size, info.SHA256, err
}

func (m memStore) object(t *testing.T, key string) []byte {
	t.Helper()
	rc, err := m.Get(context.Background(), key)
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	defer rc.Close()
	var buf bytes.Buffer
	if _, err := Decompress(&buf, rc); err != nil {
		t.Fatalf("decompress %s: %v", key, err)
	}
	return buf.Bytes()
}

type fixedIndex map[string]LayerLease

func (f fixedIndex) Lease(_ context.Context, _ string, diffIDs []string) ([]LayerLease, error) {
	out := make([]LayerLease, len(diffIDs))
	for i, d := range diffIDs {
		if l, ok := f[d]; ok {
			out[i] = l
			continue
		}
		out[i] = LayerLease{DiffID: d, Status: LeaseMissing}
	}
	return out, nil
}

func testImageLayers(t *testing.T) []*memLayer {
	base := buildTar(t, []tarEntry{
		{name: "etc/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/passwd", typ: tar.TypeReg, mode: 0o644, data: "root:x:0:0:root:/root:/bin/sh\nuser:x:1000:1000::/home/user:/bin/sh\n"},
		{name: "etc/ssl/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/ssl/certs/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/ssl/certs/ca-certificates.crt", typ: tar.TypeReg, mode: 0o644, data: "BASE BUNDLE\n"},
		{name: "usr/", typ: tar.TypeDir, mode: 0o755},
		{name: "usr/bin/", typ: tar.TypeDir, mode: 0o755},
		{name: "usr/bin/tool", typ: tar.TypeReg, mode: 0o755, data: "#!/bin/sh\necho base\n"},
		{name: "home/user/", typ: tar.TypeDir, mode: 0o700, uid: 1000},
		{name: "motd", typ: tar.TypeReg, mode: 0o644, data: "hello\n"},
	})
	top := buildTar(t, []tarEntry{
		{name: "usr/bin/", typ: tar.TypeDir, mode: 0o755},
		{name: "usr/bin/tool", typ: tar.TypeReg, mode: 0o755, data: "#!/bin/sh\necho top\n"},
		{name: ".wh.motd", typ: tar.TypeReg, mode: 0o644},
		{name: "usr/bin/link", typ: tar.TypeSymlink, mode: 0o777, link: "tool"},
	})
	return []*memLayer{newMemLayer(base), newMemLayer(top)}
}

func asLayers(ls []*memLayer) []Layer {
	out := make([]Layer, len(ls))
	for i, l := range ls {
		out[i] = l
	}
	return out
}

func testInject() InjectSpec {
	return InjectSpec{
		Paths: []string{"etc/ssl", "usr/local/bin/envd", "etc/passwd"},
		Apply: func(_ context.Context, dir string) error {
			if err := os.MkdirAll(filepath.Join(dir, "usr/local/bin"), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, "usr/local/bin/envd"), []byte("ENVD"), 0o755); err != nil {
				return err
			}
			bundle := filepath.Join(dir, "etc/ssl/certs/ca-certificates.crt")
			data, err := os.ReadFile(bundle)
			if err != nil {
				return err
			}
			if err := os.WriteFile(bundle+".tmp", append(data, "CUBE CA\n"...), 0o644); err != nil {
				return err
			}
			return os.Rename(bundle+".tmp", bundle)
		},
	}
}

func buildWith(t *testing.T, conv *Converter, store memStore, id string, layers []*memLayer, index LayerIndex) *BuildResult {
	t.Helper()
	res, err := Build(context.Background(), BuildParams{
		ArtifactID: id, Converter: conv, Layers: asLayers(layers), Inject: testInject(),
		Store: store, Index: index, WorkDir: t.TempDir(), Logf: t.Logf,
	})
	if err != nil {
		t.Fatalf("build %s: %v", id, err)
	}
	return res
}

// TestBuildWithRealConverter builds an artifact with the real mkfs.erofs and
// checks it end to end: the meta matches the manifest, its root is 0755 with
// a valid superblock checksum, the composite verifies, conversion is
// deterministic, and stored layers are reused.
func TestBuildWithRealConverter(t *testing.T) {
	conv := realConverter(t)
	store := newMemStore()
	layers := testImageLayers(t)

	a := buildWith(t, conv, store, "rfs-a", layers, nil)
	m := a.Manifest
	if len(m.Layers) != 2 || a.ConvertedLayers != 2 || a.ReusedLayers != 0 || len(a.ReusedDiffIDs) != 0 {
		t.Fatalf("unexpected result: %+v", a)
	}
	if len(a.Stored) != 4 {
		t.Fatalf("stored %d objects, want 2 layers + inject + meta", len(a.Stored))
	}
	for i, l := range m.Layers {
		want, _ := rootfsmanifest.LayerObjectKey(conv.ID(), layers[i].diffID, l.SHA256)
		if l.ObjectKey != want || l.DiffID != layers[i].diffID {
			t.Fatalf("layer %d: key %s diff %s, want %s %s", i, l.ObjectKey, l.DiffID, want, layers[i].diffID)
		}
		if _, ok := LayerCaptureObjectKey(l.ObjectKey); !ok {
			t.Fatalf("layer %d key %s has no capture key", i, l.ObjectKey)
		}
		capKey, _ := LayerCaptureObjectKey(l.ObjectKey)
		if _, _, err := store.Stat(context.Background(), capKey); err != nil {
			t.Fatalf("capture of layer %d not stored: %v", i, err)
		}
	}

	meta := store.object(t, m.Meta.ObjectKey)
	if err := m.VerifyMeta(bytes.NewReader(meta)); err != nil {
		t.Fatalf("VerifyMeta: %v", err)
	}
	checkRootMode(t, meta, 0o755)

	// Compose the image the way a node does and verify it.
	var composite bytes.Buffer
	for _, e := range m.Extents() {
		composite.Write(store.object(t, e.Blob.ObjectKey))
	}
	composite.Write(make([]byte, m.CompositeSize-int64(composite.Len())))
	if err := m.VerifyComposite(bytes.NewReader(composite.Bytes()), int64(composite.Len())); err != nil {
		t.Fatalf("VerifyComposite: %v", err)
	}
	extractAndCheck(t, m, store)

	// The same input converts to the same bytes.
	b := buildWith(t, conv, newMemStore(), "rfs-b", layers, nil)
	for i := range m.Layers {
		if b.Manifest.Layers[i].SHA256 != m.Layers[i].SHA256 || b.Manifest.Layers[i].ObjectKey != m.Layers[i].ObjectKey {
			t.Fatalf("layer %d converted differently: %s vs %s", i, b.Manifest.Layers[i].SHA256, m.Layers[i].SHA256)
		}
	}
	if b.Manifest.Meta.SHA256 != m.Meta.SHA256 || b.Manifest.Inject.SHA256 != m.Inject.SHA256 {
		t.Fatalf("meta or inject converted differently")
	}

	// A build that leases the bottom layer reuses it and stores neither it
	// nor its capture again.
	opensBefore := layers[0].opens
	index := fixedIndex{layers[0].diffID: {DiffID: layers[0].diffID, Status: LeaseAvailable, Blob: m.Layers[0]}}
	c := buildWith(t, conv, store, "rfs-c", layers, index)
	if c.ReusedLayers != 1 || !slices.Equal(c.ReusedDiffIDs, []string{layers[0].diffID}) {
		t.Fatalf("reuse: %+v", c)
	}
	if layers[0].opens != opensBefore {
		t.Fatalf("a reused layer with a stored capture was read again")
	}
	for _, o := range c.Stored {
		if o.Blob.DiffID == layers[0].diffID {
			t.Fatalf("reused layer listed as stored: %+v", o)
		}
	}
	if c.Manifest.Layers[0] != m.Layers[0] || c.Manifest.Meta.SHA256 != m.Meta.SHA256 {
		t.Fatalf("reused build differs: %+v", c.Manifest)
	}
}

func checkRootMode(t *testing.T, meta []byte, want fs.FileMode) {
	t.Helper()
	sb := meta[erofsSuperOffset:]
	blkszbits := uint(sb[12])
	rootNID := int64(binary.LittleEndian.Uint16(sb[14:]))
	metaBlkAddr := int64(binary.LittleEndian.Uint32(sb[40:]))
	modeOff := metaBlkAddr<<blkszbits + rootNID<<5 + 4
	if got := fs.FileMode(binary.LittleEndian.Uint16(meta[modeOff:]) & 0o7777); got != want {
		t.Fatalf("root mode %#o, want %#o", got, want)
	}
	if binary.LittleEndian.Uint32(sb[8:])&erofsCompatSBChecksum == 0 {
		return
	}
	block := slices.Clone(meta[erofsSuperOffset : 1<<blkszbits])
	stored := binary.LittleEndian.Uint32(block[4:])
	binary.LittleEndian.PutUint32(block[4:], 0)
	if got := SuperblockChecksum(block); got != stored {
		t.Fatalf("superblock checksum %#x, want %#x", stored, got)
	}
}

// extractAndCheck extracts the artifact with fsck.erofs (next to the pinned
// mkfs.erofs, else on PATH; the meta image with every blob as an extra
// device, in manifest order) and checks the merged content. Without
// fsck.erofs the check is skipped, except in CI, where it fails.
func extractAndCheck(t *testing.T, m *rootfsmanifest.Manifest, store memStore) {
	t.Helper()
	fsck := "fsck.erofs"
	if mkfs := os.Getenv("CUBE_TEMPLATE_CENTER_MKFS_EROFS"); mkfs != "" {
		fsck = filepath.Join(filepath.Dir(mkfs), "fsck.erofs")
	}
	if _, err := exec.LookPath(fsck); err != nil {
		if os.Getenv("CI") != "" || os.Getenv("CUBE_REQUIRE_EROFS_TESTS") == "1" {
			t.Fatalf("fsck.erofs is required in CI next to mkfs.erofs: %v", err)
		}
		t.Logf("fsck.erofs not found, skipping content check: %v", err)
		return
	}
	dir := t.TempDir()
	args := []string{}
	var metaPath string
	for i, e := range m.Extents() {
		p := filepath.Join(dir, fmt.Sprintf("blob-%02d.erofs", i))
		if err := os.WriteFile(p, store.object(t, e.Blob.ObjectKey), 0o644); err != nil {
			t.Fatal(err)
		}
		if e.Role == rootfsmanifest.RoleMeta {
			metaPath = p
			continue
		}
		args = append(args, "--device="+p)
	}
	out := filepath.Join(dir, "root")
	args = append(args, "--extract="+out, "--no-preserve", metaPath)
	if b, err := exec.Command(fsck, args...).CombinedOutput(); err != nil {
		t.Fatalf("fsck.erofs %v: %v: %s", args, err, b)
	}
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join(out, p))
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		return string(b)
	}
	if got := read("usr/bin/tool"); got != "#!/bin/sh\necho top\n" {
		t.Fatalf("usr/bin/tool = %q", got)
	}
	if got := read("usr/local/bin/envd"); got != "ENVD" {
		t.Fatalf("envd = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(out, "motd")); err == nil {
		t.Fatalf("whited-out motd is present")
	}
	if !strings.HasPrefix(read("etc/passwd"), "root:x:0:0") {
		t.Fatalf("etc/passwd lost")
	}
	if got := read("etc/ssl/certs/ca-certificates.crt"); got != "BASE BUNDLE\nCUBE CA\n" {
		t.Fatalf("ca bundle = %q", got)
	}
}
