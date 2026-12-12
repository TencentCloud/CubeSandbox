// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofsimage

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

const testToken = "token-1"

// fixture is an EROFS artifact: testdata/meta-3dev.erofs is a real
// mkfs.erofs rebuild meta whose device table expects two layers of 20 KiB
// and 16 KiB and an inject layer of 8 KiB. It is a copy of
// pkgs/rootfsmanifest/testdata/meta-3dev.erofs; regenerate it with that
// directory's gen-meta.sh and copy the result here again.
type fixture struct {
	manifest *rootfsmanifest.Manifest
	encoded  []byte
	digest   string
	blobs    map[string][]byte // object key -> uncompressed blob
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func randomBlob(t *testing.T, size int) []byte {
	t.Helper()
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// compress encodes b as the converter does: independent zstd frames.
func compress(t *testing.T, b []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	half := len(b) / 2
	return enc.EncodeAll(b[half:], enc.EncodeAll(b[:half], nil))
}

func newFixture(t *testing.T) *fixture {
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
	l1 := blob("erofs/layers/c/l1.erofs.zst", randomBlob(t, 16384))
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

// sharingFixture is a second artifact with the same meta and bottom layer as
// base, and its own top layer and inject layer.
func sharingFixture(t *testing.T, base *fixture) *fixture {
	t.Helper()
	f := &fixture{blobs: map[string][]byte{}}
	blob := func(key string, data []byte) rootfsmanifest.Blob {
		f.blobs[key] = data
		return rootfsmanifest.Blob{SHA256: digestOf(data), Size: int64(len(data)),
			CompressedSize: int64(len(compress(t, data))), ObjectKey: key}
	}
	l0 := blob("erofs/layers/c/l0.erofs.zst", base.blobs["erofs/layers/c/l0.erofs.zst"])
	l0.DiffID = digestOf([]byte("diff-0"))
	l1 := blob("erofs/layers/c/l1b.erofs.zst", randomBlob(t, 16384))
	l1.DiffID = digestOf([]byte("diff-1b"))
	m, err := rootfsmanifest.New("c", blob("erofs/artifacts/rfs-2/meta.erofs.zst", base.blobs["erofs/artifacts/rfs-1/meta.erofs.zst"]),
		[]rootfsmanifest.Blob{l0, l1}, blob("erofs/artifacts/rfs-2/inject.erofs.zst", randomBlob(t, 8192)))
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

// fakeMaster serves the fixture like CubeMaster's manifest and object
// endpoints.
type fakeMaster struct {
	*httptest.Server
	f         *fixture
	mu        sync.Mutex
	served    map[string]int
	override  map[string]func(w http.ResponseWriter, r *http.Request) // object key -> custom response
	delay     time.Duration
	inFlight  atomic.Int32
	maxFlight atomic.Int32
}

func newFakeMaster(t *testing.T, f *fixture) *fakeMaster {
	t.Helper()
	m := &fakeMaster{f: f, served: map[string]int{}, override: map[string]func(http.ResponseWriter, *http.Request){}}
	m.Server = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.Close)
	return m
}

func (m *fakeMaster) serve(w http.ResponseWriter, r *http.Request) {
	// The token belongs in the header only: a URL is what access logs record.
	if r.URL.Query().Has("token") {
		http.Error(w, "token in the URL", http.StatusBadRequest)
		return
	}
	if r.Header.Get(rootfsmanifest.DownloadTokenHeader) != testToken || r.URL.Query().Get("artifact_id") != "rfs-1" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	switch r.URL.Path {
	case "/cube/template/artifact/manifest":
		w.Header().Set(rootfsmanifest.ManifestDigestHeader, m.f.digest)
		_, _ = w.Write(m.f.encoded)
	case "/cube/template/artifact/object":
		n := m.inFlight.Add(1)
		defer m.inFlight.Add(-1)
		for {
			cur := m.maxFlight.Load()
			if n <= cur || m.maxFlight.CompareAndSwap(cur, n) {
				break
			}
		}
		time.Sleep(m.delay)
		key := r.URL.Query().Get("key")
		m.mu.Lock()
		m.served[key]++
		custom := m.override[key]
		m.mu.Unlock()
		if custom != nil {
			custom(w, r)
			return
		}
		data, ok := m.f.blobs[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(compressCached(data))
	default:
		http.NotFound(w, r)
	}
}

var compressCache sync.Map

func compressCached(b []byte) []byte {
	key := digestOf(b)
	if v, ok := compressCache.Load(key); ok {
		return v.([]byte)
	}
	enc, _ := zstd.NewWriter(nil)
	defer enc.Close()
	half := len(b) / 2
	out := enc.EncodeAll(b[half:], enc.EncodeAll(b[:half], nil))
	compressCache.Store(key, out)
	return out
}

func (m *fakeMaster) setOverride(key string, fn func(w http.ResponseWriter, r *http.Request)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if fn == nil {
		delete(m.override, key)
		return
	}
	m.override[key] = fn
}

func (m *fakeMaster) servedCount() map[string]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]int, len(m.served))
	for k, v := range m.served {
		out[k] = v
	}
	return out
}

func (m *fakeMaster) manifestURL() string {
	return m.URL + "/cube/template/artifact/manifest?" + url.Values{"artifact_id": {"rfs-1"}}.Encode()
}

// recordingCloner copies ranges (no reflink off XFS) and records each call.
type recordingCloner struct {
	mu      sync.Mutex
	offsets []int64
	failAt  int // 1-based call that fails; 0 never
}

func (c *recordingCloner) CloneRange(dst, src *os.File, dstOffset, length int64) error {
	c.mu.Lock()
	c.offsets = append(c.offsets, dstOffset)
	n := len(c.offsets)
	c.mu.Unlock()
	if c.failAt == n {
		return os.ErrInvalid
	}
	return CopyCloner{}.CloneRange(dst, src, dstOffset, length)
}

type env struct {
	blobDir   string
	imagePath string
	cloner    *recordingCloner
}

func newEnv(t *testing.T) *env {
	t.Helper()
	root := t.TempDir()
	imageDir := filepath.Join(root, "cubebox_os_image", "rfs-1")
	if err := os.MkdirAll(imageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return &env{
		blobDir:   filepath.Join(root, "cubebox_os_image", BlobDirName),
		imagePath: filepath.Join(imageDir, "rfs-1.ext4"),
		cloner:    &recordingCloner{},
	}
}

func (e *env) base() string { return filepath.Dir(e.blobDir) }

func (e *env) preparer() *Preparer {
	return &Preparer{BlobDir: e.blobDir, Cloner: e.cloner, RetryBackoff: time.Millisecond}
}

func (e *env) request(m *fakeMaster, f *fixture) Request {
	return Request{ManifestURL: m.manifestURL(), Token: testToken, ExpectedDigest: f.digest, ImagePath: e.imagePath}
}

// prepareAt prepares the fixture's image as artifact id under the pmem base.
func (e *env) prepareAt(t *testing.T, id string, f *fixture) string {
	t.Helper()
	m := newFakeMaster(t, f)
	imagePath := filepath.Join(e.base(), id, id+".ext4")
	req := Request{ManifestURL: m.manifestURL(), Token: testToken, ExpectedDigest: f.digest, ImagePath: imagePath}
	if err := e.preparer().Prepare(context.Background(), req); err != nil {
		t.Fatalf("Prepare %s: %v", id, err)
	}
	return imagePath
}

func (e *env) blobNames(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(e.blobDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names
}

func blobNamesOf(fs ...*fixture) []string {
	seen := map[string]bool{}
	var names []string
	for _, f := range fs {
		for _, data := range f.blobs {
			name := strings.TrimPrefix(digestOf(data), "sha256:")
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)
	return names
}

func requireSameStrings(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v\nwant %v", got, want)
	}
}

// requireNoLeftovers checks that no temporary file is left next to the blobs
// or the image, and that no image or record exists when wantImage is false.
func (e *env) requireNoLeftovers(t *testing.T, wantImage bool) {
	t.Helper()
	for _, dir := range []string{e.blobDir, filepath.Dir(e.imagePath)} {
		entries, err := os.ReadDir(dir)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".") {
				t.Errorf("temporary file left behind: %s", filepath.Join(dir, entry.Name()))
			}
		}
	}
	if wantImage {
		return
	}
	if _, err := os.Stat(e.imagePath); !os.IsNotExist(err) {
		t.Errorf("a failed prepare left the composite image (stat err=%v)", err)
	}
	if _, err := os.Stat(pmem.RootfsRecordPath(e.imagePath)); !os.IsNotExist(err) {
		t.Errorf("a failed prepare left the rootfs record (stat err=%v)", err)
	}
}

func (e *env) requireComposite(t *testing.T, f *fixture) {
	t.Helper()
	img, err := os.ReadFile(e.imagePath)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(e.imagePath); err != nil || st.Mode().Perm() != 0o644 {
		t.Fatalf("composite mode = %v (err=%v), want 0644 like ext4 images", st.Mode().Perm(), err)
	}
	if int64(len(img)) != f.manifest.CompositeSize {
		t.Fatalf("composite is %d bytes, want %d", len(img), f.manifest.CompositeSize)
	}
	// Offsets from the meta device table: meta @0, layers @4K and @24K,
	// inject @40K, zero padding from 48K to 2 MiB.
	want := map[int64]string{0: "erofs/artifacts/rfs-1/meta.erofs.zst", 4096: "erofs/layers/c/l0.erofs.zst",
		24576: "erofs/layers/c/l1.erofs.zst", 40960: "erofs/artifacts/rfs-1/inject.erofs.zst"}
	for off, key := range want {
		blob := f.blobs[key]
		if !bytes.Equal(img[off:off+int64(len(blob))], blob) {
			t.Errorf("composite at %d is not %s", off, key)
		}
	}
	if !bytes.Equal(img[49152:], make([]byte, len(img)-49152)) {
		t.Error("composite padding is not zero")
	}
	rec, ok, err := pmem.ReadRootfsRecord(e.imagePath)
	if err != nil || !ok || rec.Format != pmem.FsTypeErofs || rec.ManifestDigest != f.digest {
		t.Fatalf("rootfs record = %+v, %v, %v; want erofs %s", rec, ok, err, f.digest)
	}
	if fsType, err := pmem.ImageFsType(e.imagePath); err != nil || fsType != pmem.FsTypeErofs {
		t.Fatalf("ImageFsType = %q, %v; want erofs", fsType, err)
	}
	if !manifestKept(e.imagePath) {
		t.Fatal("the manifest was not kept next to the image")
	}
	for _, blob := range f.blobs {
		stored, err := os.ReadFile(filepath.Join(e.blobDir, strings.TrimPrefix(digestOf(blob), "sha256:")))
		if err != nil || !bytes.Equal(stored, blob) {
			t.Errorf("blob not stored uncompressed and read-only in blobs/ (err=%v)", err)
		}
		if st, err := os.Stat(filepath.Join(e.blobDir, strings.TrimPrefix(digestOf(blob), "sha256:"))); err == nil && st.Mode().Perm() != 0o444 {
			t.Errorf("blob mode = %v, want 0444", st.Mode().Perm())
		}
	}
}
