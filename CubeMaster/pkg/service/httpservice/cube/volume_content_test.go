// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
)

func assertVolumeContentToken(t *testing.T, token, volumeID string) {
	t.Helper()
	_, principal, ok := verifyVolumeContentToken(volumeContentKey(), token, volumeID, time.Now())
	require.True(t, ok, "token must verify for %s", volumeID)
	assert.Equal(t, "anonymous", principal)
}

func TestVolumeContentToken(t *testing.T) {
	key := []byte("k")
	now := time.Unix(1700000000, 0)
	tok := signVolumeContentToken(key, "vol-a", 7, "key:abc", now.Add(time.Minute))

	rowID, principal, ok := verifyVolumeContentToken(key, tok, "vol-a", now)
	require.True(t, ok)
	assert.Equal(t, uint(7), rowID)
	assert.Equal(t, "key:abc", principal)

	payload, sig, _ := strings.Cut(tok, ".")
	for name, bad := range map[string]struct {
		token, volumeID string
		key             []byte
		at              time.Time
	}{
		"other volume":   {tok, "vol-b", key, now},
		"expired":        {tok, "vol-a", key, now.Add(time.Minute)},
		"other key":      {tok, "vol-a", []byte("x"), now},
		"forged payload": {signVolumeContentToken([]byte("x"), "vol-a", 7, "p", now.Add(time.Hour)), "vol-a", key, now},
		"swapped sig":    {payload + "." + strings.Repeat("A", len(sig)), "vol-a", key, now},
		"no signature":   {payload, "vol-a", key, now},
		"empty":          {"", "vol-a", key, now},
	} {
		_, _, ok := verifyVolumeContentToken(bad.key, bad.token, bad.volumeID, bad.at)
		assert.False(t, ok, name)
	}
}

func TestVolumeContentPath(t *testing.T) {
	for raw, want := range map[string]string{"/": "", "a.txt": "a.txt", "/dir/a b.txt": "dir/a b.txt", "dir/": "dir", ".bashrc": ".bashrc"} {
		got, ok := volumeContentPath(raw)
		assert.True(t, ok, raw)
		assert.Equal(t, want, got, raw)
	}
	for _, raw := range []string{"", "..", "../x", "a/../b", "a//b", "./a", "a\\b", "a\x00b", "//a"} {
		_, ok := volumeContentPath(raw)
		assert.False(t, ok, "%q must be rejected", raw)
	}
}

type fakeContentBackend struct{ files map[string]string }

func (f fakeContentBackend) Open(_ context.Context, path string) (io.ReadCloser, int64, error) {
	body, ok := f.files[path]
	if !ok {
		return nil, 0, errVolumeContentNotFound
	}
	return io.NopCloser(strings.NewReader(body)), int64(len(body)), nil
}

func (f fakeContentBackend) Stat(_ context.Context, path string) (VolumeEntryStat, error) {
	if path == "" {
		return VolumeEntryStat{Type: "directory", Path: "/"}, nil
	}
	body, ok := f.files[path]
	if !ok {
		return VolumeEntryStat{}, errVolumeContentNotFound
	}
	return VolumeEntryStat{Name: path, Type: "file", Path: "/" + path, Size: int64(len(body))}, nil
}

func (f fakeContentBackend) List(ctx context.Context, path string, _ int) ([]VolumeEntryStat, error) {
	if path != "" {
		return nil, errVolumeContentNotDir
	}
	st, _ := f.Stat(ctx, "a.txt")
	return []VolumeEntryStat{st}, nil
}

func TestVolumeContentHTTP(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "test-secret")
	r, db, _ := newVolumeTestEngine(t)
	for _, rec := range []*models.VolumeRecord{
		{VolumeID: "vol-c", Name: "vol-c", Driver: "fake-vol"},
		{VolumeID: "vol-nfs", Name: "vol-nfs", Driver: "nfs"},
		{VolumeID: "vol-broken", Name: "vol-broken", Driver: "broken"},
	} {
		require.NoError(t, db.Create(rec).Error)
	}
	orig := contentBackendFor
	contentBackendFor = func(rec *models.VolumeRecord) (contentBackend, error) {
		switch rec.Driver {
		case "fake-vol":
			return fakeContentBackend{files: map[string]string{"a.txt": "hello"}}, nil
		case "broken":
			return nil, errors.New("bad endpoint")
		}
		return nil, errVolumeContentUnsupported
	}
	t.Cleanup(func() { contentBackendFor = orig })

	token := func(volumeID string) string {
		var rec models.VolumeRecord
		db.Where("volume_id = ?", volumeID).First(&rec)
		return signVolumeContentToken(volumeContentKey(), volumeID, rec.ID, "anonymous", time.Now().Add(time.Minute))
	}
	do := func(url, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	for name, tc := range map[string]struct {
		url, token string
		status     int
		message    string
	}{
		"no token":         {"/cube/volumecontent/vol-c/file?path=a.txt", "", 401, "invalid or expired volume token"},
		"missing path":     {"/cube/volumecontent/vol-c/file", token("vol-c"), 400, "invalid path"},
		"backend error":    {"/cube/volumecontent/vol-broken/file?path=a.txt", token("vol-broken"), 500, "volume storage error"},
		"other volume":     {"/cube/volumecontent/vol-c/file?path=a.txt", token("vol-x"), 401, "invalid or expired volume token"},
		"volume not found": {"/cube/volumecontent/vol-x/file?path=a.txt", token("vol-x"), 404, "volume not found"},
		"path not found":   {"/cube/volumecontent/vol-c/file?path=b.txt", token("vol-c"), 404, "path not found"},
		"unsupported":      {"/cube/volumecontent/vol-nfs/file?path=a.txt", token("vol-nfs"), 501, errVolumeContentUnsupported.Error()},
		"traversal":        {"/cube/volumecontent/vol-c/file?path=../vol-x/a.txt", token("vol-c"), 400, "invalid path"},
		"depth too large":  {"/cube/volumecontent/vol-c/dir?path=/&depth=4", token("vol-c"), 400, "depth must be between 1 and 3"},
		"list a file":      {"/cube/volumecontent/vol-c/dir?path=a.txt", token("vol-c"), 400, "path is not a directory"},
	} {
		w := do(tc.url, tc.token)
		assert.Equal(t, tc.status, w.Code, name)
		var body struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), name)
		assert.Equal(t, strconv.Itoa(tc.status), body.Code, name)
		assert.Equal(t, tc.message, body.Message, name)
	}

	w := do("/cube/volumecontent/vol-c/file?path=/a.txt", token("vol-c"))
	assert.Equal(t, 200, w.Code)
	assert.Equal(t, "hello", w.Body.String())
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))

	w = do("/cube/volumecontent/vol-c/dir?path=/", token("vol-c"))
	require.Equal(t, 200, w.Code)
	var entries []VolumeEntryStat
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &entries))
	require.Len(t, entries, 1)
	assert.Equal(t, "/a.txt", entries[0].Path)

	w = do("/cube/volumecontent/vol-c/path?path=a.txt", token("vol-c"))
	require.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), `"type":"file"`)

	req := httptest.NewRequest(http.MethodGet, "/cube/volumecontent/vol-c/file?path=a.txt", nil)
	req.Header.Set("Authorization", token("vol-c"))
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Equal(t, 401, w.Code, "a token without the Bearer scheme is rejected")

	old := token("vol-c")
	require.NoError(t, db.Where("volume_id = ?", "vol-c").Delete(&models.VolumeRecord{}).Error)
	require.NoError(t, db.Create(&models.VolumeRecord{VolumeID: "vol-c", Name: "vol-c", Driver: "fake-vol"}).Error)
	assert.Equal(t, 401, do("/cube/volumecontent/vol-c/file?path=a.txt", old).Code, "a recreated volume rejects the old token")

	t.Setenv(constants.TemplateCallbackTokenEnv, "")
	assert.Equal(t, 503, do("/cube/volumecontent/vol-c/file?path=a.txt", "x").Code)
}

type slowReader struct{ chunks int }

func (r *slowReader) Read(p []byte) (int, error) {
	if r.chunks == 0 {
		return 0, io.EOF
	}
	r.chunks--
	time.Sleep(150 * time.Millisecond)
	p[0] = 'x'
	return 1, nil
}

type slowBackend struct{ fakeContentBackend }

func (slowBackend) Open(context.Context, string) (io.ReadCloser, int64, error) {
	return io.NopCloser(&slowReader{chunks: 4}), 4, nil
}

func TestVolumeContentDownloadOutlivesServerWriteTimeout(t *testing.T) {
	t.Setenv(constants.TemplateCallbackTokenEnv, "test-secret")
	r, db, _ := newVolumeTestEngine(t)
	rec := &models.VolumeRecord{VolumeID: "vol-slow", Name: "vol-slow", Driver: "fake-vol"}
	require.NoError(t, db.Create(rec).Error)
	orig := contentBackendFor
	contentBackendFor = func(*models.VolumeRecord) (contentBackend, error) { return slowBackend{}, nil }
	t.Cleanup(func() { contentBackendFor = orig })

	srv := httptest.NewUnstartedServer(r)
	srv.Config.WriteTimeout = 300 * time.Millisecond
	srv.Start()
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/cube/volumecontent/vol-slow/file?path=a", nil)
	req.Header.Set("Authorization", "Bearer "+signVolumeContentToken(volumeContentKey(), rec.VolumeID, rec.ID, "anonymous", time.Now().Add(time.Minute)))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "xxxx", string(body))
}

func TestS3fsBackendServesOnlyTheDefaultLayout(t *testing.T) {
	t.Setenv("CUBE_S3_ENDPOINT", "http://127.0.0.1:9000")
	t.Setenv("CUBE_S3_BUCKET", "cube-volumes")
	t.Setenv("CUBE_S3_ACCESS_KEY_ID", "ak")
	t.Setenv("CUBE_S3_SECRET_ACCESS_KEY", "sk")
	for state, supported := range map[string]bool{
		"":                 true,
		"volumes/vol-1/":   true,
		`"volumes/vol-1/"`: true,
		"volumes/vol-2/":   false,
		`{"version":1,"bucket":"b","prefix":"p/","cred_ref":"r"}`: false,
	} {
		b, err := newS3fsBackend(&models.VolumeRecord{VolumeID: "vol-1", Driver: "s3", PrivateData: state})
		if !supported {
			assert.ErrorIs(t, err, errVolumeContentUnsupported, state)
			continue
		}
		require.NoError(t, err, state)
		assert.Equal(t, "volumes/vol-1/", b.(*s3fsBackend).prefix)
	}

	t.Setenv("CUBE_S3_ENDPOINT", "")
	_, err := newS3fsBackend(&models.VolumeRecord{VolumeID: "vol-1", Driver: "s3"})
	assert.ErrorIs(t, err, errVolumeContentUnsupported)
}

func TestS3fsEntryMetadata(t *testing.T) {
	mtime := time.Unix(1700000000, 0).UTC()
	h := http.Header{}
	h.Set("X-Amz-Meta-Mode", "33188") // 0100644
	h.Set("X-Amz-Meta-Uid", "1000")
	h.Set("X-Amz-Meta-Gid", "1001")
	h.Set("X-Amz-Meta-Ctime", "1700000100")
	st := s3fsEntry("dir/a.txt", minio.ObjectInfo{Size: 3, LastModified: mtime, Metadata: h}, false)
	assert.Equal(t, VolumeEntryStat{Name: "a.txt", Type: "file", Path: "/dir/a.txt", Size: 3, Mode: 0o644, UID: 1000, GID: 1001,
		Atime: mtime, Mtime: mtime, Ctime: time.Unix(1700000100, 0).UTC()}, st)

	listed := s3fsEntry("c.txt", minio.ObjectInfo{UserMetadata: minio.StringMap{"X-Amz-Meta-Mode": "33152", "Uid": "7"}}, false)
	assert.Equal(t, uint32(0o600), listed.Mode)
	assert.Equal(t, uint32(7), listed.UID)

	plain := s3fsEntry("b.txt", minio.ObjectInfo{Size: 5, LastModified: mtime}, false)
	assert.Equal(t, uint32(s3fsDefaultFileMode), plain.Mode)
	assert.Equal(t, mtime, plain.Ctime)

	implicitDir := s3fsEntry("d", minio.ObjectInfo{}, true)
	assert.Equal(t, "directory", implicitDir.Type)
	assert.Equal(t, uint32(s3fsDefaultDirMode), implicitDir.Mode)
	assert.Equal(t, time.Unix(0, 0).UTC(), implicitDir.Mtime)
}
