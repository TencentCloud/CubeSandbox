// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsdownload

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
	"gorm.io/gorm"
)

const testArtifactID = "art-1"

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func blob(role rootfsmanifest.Role, index int, data []byte, diffID string) rootfsmanifest.Blob {
	sha := "sha256:" + sha256Hex(data)
	var key string
	var err error
	if role == rootfsmanifest.RoleLayer {
		key, err = rootfsmanifest.LayerObjectKey("conv-1", diffID, sha)
	} else {
		key, err = rootfsmanifest.ArtifactObjectKey(testArtifactID, role, sha)
	}
	if err != nil {
		panic(err)
	}
	size := int64(len(data))
	if size%rootfsmanifest.BlockSize != 0 {
		size += rootfsmanifest.BlockSize - size%rootfsmanifest.BlockSize
	}
	if size == 0 {
		size = rootfsmanifest.BlockSize
	}
	return rootfsmanifest.Blob{DiffID: diffID, SHA256: sha, Size: size, CompressedSize: int64(len(data) + 16), ObjectKey: key}
}

// testManifest builds a small, valid manifest with one layer whose object
// key and sha256 are derived from objectBytes, so a fakeStore keyed by
// object key can serve exactly those bytes.
func testManifest(t *testing.T, layerData []byte) (*rootfsmanifest.Manifest, string) {
	t.Helper()
	diffID := "sha256:" + sha256Hex([]byte("layer-content-seed"))
	meta := blob(rootfsmanifest.RoleMeta, 0, []byte("meta-blob-content"), "")
	layer := blob(rootfsmanifest.RoleLayer, 0, layerData, diffID)
	inject := blob(rootfsmanifest.RoleInject, 0, []byte("inject-blob-content"), "")
	m, err := rootfsmanifest.New("conv-1", meta, []rootfsmanifest.Blob{layer}, inject)
	if err != nil {
		t.Fatalf("rootfsmanifest.New: %v", err)
	}
	return m, layer.ObjectKey
}

func testArtifact(t *testing.T, manifest *rootfsmanifest.Manifest, token string) *models.RootfsArtifact {
	t.Helper()
	encoded, err := manifest.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return &models.RootfsArtifact{
		ArtifactID:     testArtifactID,
		RootfsFormat:   "erofs",
		RootfsManifest: string(encoded),
		DownloadToken:  token,
		StorageBackend: "s3",
	}
}

// fakeStore is a minimal in-memory ObjectStore for the handler's tests.
type fakeStore struct {
	backend string
	objects map[string][]byte
}

func newFakeStore(backend string) *fakeStore {
	return &fakeStore{backend: backend, objects: map[string][]byte{}}
}

func (s *fakeStore) put(key string, data []byte) { s.objects[key] = data }

func (s *fakeStore) GetKey(ctx context.Context, key string) (*blobstore.Object, error) {
	data, ok := s.objects[key]
	if !ok {
		return nil, blobstore.ErrNotExist
	}
	return &blobstore.Object{
		ObjectInfo: blobstore.ObjectInfo{Key: key, Size: int64(len(data))},
		Body:       &seekableCloser{Reader: bytes.NewReader(data)},
	}, nil
}

func (s *fakeStore) StatKey(ctx context.Context, key string) (blobstore.ObjectInfo, error) {
	data, ok := s.objects[key]
	if !ok {
		return blobstore.ObjectInfo{}, blobstore.ErrNotExist
	}
	return blobstore.ObjectInfo{Key: key, Size: int64(len(data))}, nil
}

func (s *fakeStore) BackendName() string { return s.backend }

// seekableCloser lets the fake store exercise the http.ServeContent /
// io.ReadSeeker path the handler prefers when available.
type seekableCloser struct {
	*bytes.Reader
}

func (s *seekableCloser) Close() error { return nil }

func newTestHandler(t *testing.T, lookup func(ctx context.Context, artifactID string) (*models.RootfsArtifact, error), store ObjectStore, presign func(ctx context.Context, key string) (string, error), directDisabled bool) *Handler {
	t.Helper()
	return &Handler{
		LookupArtifact:         lookup,
		Store:                  func() ObjectStore { return store },
		Presign:                presign,
		DirectDownloadDisabled: func() bool { return directDisabled },
	}
}

func testEngine(h *Handler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	h.Register(&r.RouterGroup)
	return r
}

func doRequest(r *gin.Engine, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestServeManifestTokenViaHeader(t *testing.T) {
	m, _ := testManifest(t, []byte("layer bytes"))
	artifact := testArtifact(t, m, "secret-token")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	h := newTestHandler(t, lookup, newFakeStore("fs"), nil, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodGet, "/template/artifact/manifest?artifact_id="+testArtifactID,
		map[string]string{rootfsmanifest.DownloadTokenHeader: "secret-token"})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
}

func TestServeManifestTokenViaQuery(t *testing.T) {
	m, _ := testManifest(t, []byte("layer bytes"))
	artifact := testArtifact(t, m, "secret-token")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	h := newTestHandler(t, lookup, newFakeStore("fs"), nil, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodGet, "/template/artifact/manifest?artifact_id="+testArtifactID+"&token=secret-token", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
}

func TestServeManifestWrongToken(t *testing.T) {
	m, _ := testManifest(t, []byte("layer bytes"))
	artifact := testArtifact(t, m, "secret-token")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	h := newTestHandler(t, lookup, newFakeStore("fs"), nil, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodGet, "/template/artifact/manifest?artifact_id="+testArtifactID+"&token=wrong", nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403, body=%s", w.Code, w.Body.String())
	}
}

func TestServeManifestUnknownArtifact(t *testing.T) {
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) {
		return nil, gorm.ErrRecordNotFound
	}
	h := newTestHandler(t, lookup, newFakeStore("fs"), nil, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodGet, "/template/artifact/manifest?artifact_id=missing", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404, body=%s", w.Code, w.Body.String())
	}
}

func TestServeManifestNonEROFSArtifact(t *testing.T) {
	artifact := &models.RootfsArtifact{ArtifactID: testArtifactID, RootfsFormat: "ext4"}
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	h := newTestHandler(t, lookup, newFakeStore("fs"), nil, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodGet, "/template/artifact/manifest?artifact_id="+testArtifactID, nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404, body=%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("is not a layered EROFS artifact")) {
		t.Fatalf("body = %q, want it to explain the artifact is not EROFS", w.Body.String())
	}
}

func TestServeManifestBodyMatchesCanonicalEncodingAndDigest(t *testing.T) {
	m, _ := testManifest(t, []byte("layer bytes"))
	artifact := testArtifact(t, m, "")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	h := newTestHandler(t, lookup, newFakeStore("fs"), nil, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodGet, "/template/artifact/manifest?artifact_id="+testArtifactID, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	wantEncoded, err := m.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !bytes.Equal(w.Body.Bytes(), wantEncoded) {
		t.Fatalf("body does not match the canonical encoding")
	}
	wantDigest, err := m.Digest()
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	if got := w.Header().Get(rootfsmanifest.ManifestDigestHeader); got != wantDigest {
		t.Fatalf("digest header = %q, want %q", got, wantDigest)
	}
	gotSHA := sha256Hex(w.Body.Bytes())
	wantSHA := sha256Hex(wantEncoded)
	if gotSHA != wantSHA {
		t.Fatalf("sha256 of body = %q, want %q (matching the manifest digest input)", gotSHA, wantSHA)
	}
}

func TestServeManifestHeadHasNoBodyButContentLength(t *testing.T) {
	m, _ := testManifest(t, []byte("layer bytes"))
	artifact := testArtifact(t, m, "")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	h := newTestHandler(t, lookup, newFakeStore("fs"), nil, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodHead, "/template/artifact/manifest?artifact_id="+testArtifactID, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if w.Body.Len() != 0 {
		t.Fatalf("HEAD response has a body of %d bytes, want none", w.Body.Len())
	}
	encoded, err := m.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if got := w.Header().Get("Content-Length"); got != strconv.Itoa(len(encoded)) {
		t.Fatalf("Content-Length = %q, want %d", got, len(encoded))
	}
}

func TestServeObjectUnknownKey(t *testing.T) {
	m, _ := testManifest(t, []byte("layer bytes"))
	artifact := testArtifact(t, m, "")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	h := newTestHandler(t, lookup, newFakeStore("fs"), nil, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodGet, "/template/artifact/object?artifact_id="+testArtifactID+"&key=not/a/real/key", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404, body=%s", w.Code, w.Body.String())
	}
}

func TestServeObjectStreamsFromStore(t *testing.T) {
	data := []byte("the quick brown fox jumps over the lazy dog")
	m, key := testManifest(t, data)
	artifact := testArtifact(t, m, "")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	store := newFakeStore("fs")
	store.put(key, data)
	h := newTestHandler(t, lookup, store, nil, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodGet, "/template/artifact/object?artifact_id="+testArtifactID+"&key="+key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	if !bytes.Equal(w.Body.Bytes(), data) {
		t.Fatalf("body = %q, want %q", w.Body.String(), data)
	}
}

func TestServeObjectHonorsRangeWhenSeekable(t *testing.T) {
	data := []byte("0123456789ABCDEFGHIJ")
	m, key := testManifest(t, data)
	artifact := testArtifact(t, m, "")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	store := newFakeStore("fs")
	store.put(key, data)
	h := newTestHandler(t, lookup, store, nil, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodGet, "/template/artifact/object?artifact_id="+testArtifactID+"&key="+key,
		map[string]string{"Range": "bytes=2-5"})
	if w.Code != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206, body=%s", w.Code, w.Body.String())
	}
	if want := data[2:6]; !bytes.Equal(w.Body.Bytes(), want) {
		t.Fatalf("ranged body = %q, want %q", w.Body.String(), want)
	}
}

func TestServeObjectHeadReturnsContentLength(t *testing.T) {
	data := []byte("some object bytes")
	m, key := testManifest(t, data)
	artifact := testArtifact(t, m, "")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	store := newFakeStore("fs")
	store.put(key, data)
	h := newTestHandler(t, lookup, store, nil, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodHead, "/template/artifact/object?artifact_id="+testArtifactID+"&key="+key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	if w.Body.Len() != 0 {
		t.Fatalf("HEAD object response has a body of %d bytes, want none", w.Body.Len())
	}
	if got := w.Header().Get("Content-Length"); got != strconv.Itoa(len(data)) {
		t.Fatalf("Content-Length = %q, want %d", got, len(data))
	}
}

func TestServeObjectRedirectsToPresignedURL(t *testing.T) {
	data := []byte("redirect me")
	m, key := testManifest(t, data)
	artifact := testArtifact(t, m, "")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	store := newFakeStore("s3")
	store.put(key, data)
	presign := func(ctx context.Context, k string) (string, error) { return "https://signed.example/" + k, nil }
	h := newTestHandler(t, lookup, store, presign, false)
	r := testEngine(h)

	req := httptest.NewRequest(http.MethodGet, "/template/artifact/object?artifact_id="+testArtifactID+"&key="+key, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want 307, body=%s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Location"); got != "https://signed.example/"+key {
		t.Fatalf("Location = %q, want the presigned URL", got)
	}
}

func TestServeObjectProxyParamForcesStreaming(t *testing.T) {
	data := []byte("stream me instead")
	m, key := testManifest(t, data)
	artifact := testArtifact(t, m, "")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	store := newFakeStore("s3")
	store.put(key, data)
	presign := func(ctx context.Context, k string) (string, error) {
		t.Fatal("Presign must not be called when proxy=1 is set")
		return "", nil
	}
	h := newTestHandler(t, lookup, store, presign, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodGet, "/template/artifact/object?artifact_id="+testArtifactID+"&key="+key+"&proxy=1", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	if !bytes.Equal(w.Body.Bytes(), data) {
		t.Fatalf("body = %q, want %q", w.Body.String(), data)
	}
}

func TestServeObjectDirectDownloadDisabledStreams(t *testing.T) {
	data := []byte("direct download disabled")
	m, key := testManifest(t, data)
	artifact := testArtifact(t, m, "")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	store := newFakeStore("s3")
	store.put(key, data)
	presign := func(ctx context.Context, k string) (string, error) {
		t.Fatal("Presign must not be called when direct download is disabled")
		return "", nil
	}
	h := newTestHandler(t, lookup, store, presign, true)
	r := testEngine(h)

	w := doRequest(r, http.MethodGet, "/template/artifact/object?artifact_id="+testArtifactID+"&key="+key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	if !bytes.Equal(w.Body.Bytes(), data) {
		t.Fatalf("body = %q, want %q", w.Body.String(), data)
	}
}

func TestServeObjectPresignErrorFallsBackToStreaming(t *testing.T) {
	data := []byte("presign failed")
	m, key := testManifest(t, data)
	artifact := testArtifact(t, m, "")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	store := newFakeStore("s3")
	store.put(key, data)
	presign := func(ctx context.Context, k string) (string, error) { return "", errors.New("signer unavailable") }
	h := newTestHandler(t, lookup, store, presign, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodGet, "/template/artifact/object?artifact_id="+testArtifactID+"&key="+key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (streamed fallback), body=%s", w.Code, w.Body.String())
	}
	if !bytes.Equal(w.Body.Bytes(), data) {
		t.Fatalf("body = %q, want %q", w.Body.String(), data)
	}
}

func TestServeObjectPresignEmptyURLFallsBackToStreaming(t *testing.T) {
	data := []byte("no url signed")
	m, key := testManifest(t, data)
	artifact := testArtifact(t, m, "")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	store := newFakeStore("s3")
	store.put(key, data)
	presign := func(ctx context.Context, k string) (string, error) { return "", nil }
	h := newTestHandler(t, lookup, store, presign, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodGet, "/template/artifact/object?artifact_id="+testArtifactID+"&key="+key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (streamed fallback), body=%s", w.Code, w.Body.String())
	}
	if !bytes.Equal(w.Body.Bytes(), data) {
		t.Fatalf("body = %q, want %q", w.Body.String(), data)
	}
}

func TestServeObjectFSBackendAlwaysStreams(t *testing.T) {
	data := []byte("fs backend never redirects")
	m, key := testManifest(t, data)
	artifact := testArtifact(t, m, "")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	store := newFakeStore("fs")
	store.put(key, data)
	presign := func(ctx context.Context, k string) (string, error) {
		t.Fatal("Presign must not be called for an fs-backed store")
		return "", nil
	}
	h := newTestHandler(t, lookup, store, presign, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodGet, "/template/artifact/object?artifact_id="+testArtifactID+"&key="+key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
}

func TestServeObjectNoStoreConfigured(t *testing.T) {
	data := []byte("x")
	m, key := testManifest(t, data)
	artifact := testArtifact(t, m, "")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	h := &Handler{
		LookupArtifact:         lookup,
		Store:                  func() ObjectStore { return nil },
		DirectDownloadDisabled: func() bool { return false },
	}
	r := testEngine(h)

	w := doRequest(r, http.MethodGet, "/template/artifact/object?artifact_id="+testArtifactID+"&key="+key, nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503, body=%s", w.Code, w.Body.String())
	}
}

// TestServeObjectHeadNeverRedirectsEvenOnS3Backend checks that HEAD is
// always answered from the store's Stat, never with a 307 to a presigned
// URL, even when every condition that would allow a GET to redirect holds
// (s3 backend, direct download not disabled, no proxy param).
func TestServeObjectHeadNeverRedirectsEvenOnS3Backend(t *testing.T) {
	data := []byte("head must stat, not redirect")
	m, key := testManifest(t, data)
	artifact := testArtifact(t, m, "")
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	store := newFakeStore("s3")
	store.put(key, data)
	presign := func(ctx context.Context, k string) (string, error) {
		t.Fatal("Presign must not be called for a HEAD request")
		return "", nil
	}
	h := newTestHandler(t, lookup, store, presign, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodHead, "/template/artifact/object?artifact_id="+testArtifactID+"&key="+key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", w.Code, w.Body.String())
	}
	if w.Body.Len() != 0 {
		t.Fatalf("HEAD object response has a body of %d bytes, want none", w.Body.Len())
	}
	if got := w.Header().Get("Content-Length"); got != strconv.Itoa(len(data)) {
		t.Fatalf("Content-Length = %q, want %d", got, len(data))
	}
}

// TestServeManifestTokenCompare checks both sides of the constant-time token
// comparison introduced for this check: the right token (whatever its
// length relative to the stored one) is accepted, and a wrong token of the
// SAME length as the stored one (the case a naive != could get right or
// wrong depending on timing, but subtle.ConstantTimeCompare must still get
// correct) is rejected.
func TestServeManifestTokenCompare(t *testing.T) {
	const stored = "same-length-token-1234"
	m, _ := testManifest(t, []byte("layer bytes"))
	artifact := testArtifact(t, m, stored)
	lookup := func(ctx context.Context, id string) (*models.RootfsArtifact, error) { return artifact, nil }
	h := newTestHandler(t, lookup, newFakeStore("fs"), nil, false)
	r := testEngine(h)

	w := doRequest(r, http.MethodGet, "/template/artifact/manifest?artifact_id="+testArtifactID+"&token="+stored, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("correct token: status = %d, want 200, body=%s", w.Code, w.Body.String())
	}

	wrongSameLength := "same-length-token-5678" // identical length, different bytes
	if len(wrongSameLength) != len(stored) {
		t.Fatalf("test setup: wrongSameLength is %d bytes, stored is %d", len(wrongSameLength), len(stored))
	}
	w = doRequest(r, http.MethodGet, "/template/artifact/manifest?artifact_id="+testArtifactID+"&token="+wrongSameLength, nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("wrong token of the same length: status = %d, want 403, body=%s", w.Code, w.Body.String())
	}
}

var _ io.ReadCloser = (*seekableCloser)(nil)
