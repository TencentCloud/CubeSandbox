// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/plugin"
)

func assertVolumeContentToken(t *testing.T, token, volumeID string) {
	t.Helper()
	_, ok := verifyVolumeContentToken(volumeContentKey(), token, volumeID, time.Now())
	assert.True(t, ok, "token must verify for %s", volumeID)
}

func TestVolumeContentToken(t *testing.T) {
	key := []byte("k")
	now := time.Unix(1700000000, 0)
	tok := signVolumeContentToken(key, "vol-a", 7, now.Add(time.Minute))

	rowID, ok := verifyVolumeContentToken(key, tok, "vol-a", now)
	require.True(t, ok)
	assert.Equal(t, uint(7), rowID)

	payload, sig, _ := strings.Cut(tok, ".")
	for name, bad := range map[string]struct {
		token, volumeID string
		key             []byte
		at              time.Time
	}{
		"other volume":   {tok, "vol-b", key, now},
		"expired":        {tok, "vol-a", key, now.Add(time.Minute)},
		"other key":      {tok, "vol-a", []byte("x"), now},
		"forged payload": {signVolumeContentToken([]byte("x"), "vol-a", 7, now.Add(time.Hour)), "vol-a", key, now},
		"swapped sig":    {payload + "." + strings.Repeat("A", len(sig)), "vol-a", key, now},
		"no signature":   {payload, "vol-a", key, now},
		"empty":          {"", "vol-a", key, now},
	} {
		_, ok := verifyVolumeContentToken(bad.key, bad.token, bad.volumeID, bad.at)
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
		return signVolumeContentToken(volumeContentKey(), volumeID, rec.ID, time.Now().Add(time.Minute))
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
	assert.Equal(t, 404, do("/cube/volumecontent/vol-c/file?path=a.txt", old).Code, "a token for a deleted volume stays rejected after a volume of the same name is recreated")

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
	req.Header.Set("Authorization", "Bearer "+signVolumeContentToken(volumeContentKey(), rec.VolumeID, rec.ID, time.Now().Add(time.Minute)))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "xxxx", string(body))
}

func writeS3PluginConf(t *testing.T, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "volume-s3.conf")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	t.Setenv("CUBE_S3_CONFIG", path)
}

// Production never sets CUBE_S3_CONFIG: one-click and the Helm chart put
// volume-s3.conf next to the plugin binary from volume_plugins.
func TestS3PluginStoreFindsTheConfigNextToThePluginBinary(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "volume-s3.conf"),
		[]byte("ACCESS_KEY_ID=ak\nSECRET_ACCESS_KEY=sk\nBUCKET=cube-volumes\nENDPOINT=http://minio:9000\n"), 0o600))
	cfg := config.GetConfig()
	require.NotNil(t, cfg)
	old := cfg.VolumePlugins
	cfg.VolumePlugins = []plugin.Config{
		{Name: "cos", Type: plugin.PluginTypeBinary, BinaryPath: "/other/dir/cube-volume-cos"},
		{Name: "s3", Type: plugin.PluginTypeBinary, BinaryPath: filepath.Join(dir, "cube-volume-s3")},
	}
	t.Cleanup(func() { cfg.VolumePlugins = old })

	opts, err := s3PluginStore("s3")
	require.NoError(t, err)
	assert.Equal(t, "cube-volumes", opts.Bucket)
	assert.Equal(t, "http://minio:9000", opts.Endpoint)

	// A driver with no volume-s3.conf next to it is unsupported, not a 500.
	_, err = s3PluginStore("cos")
	assert.ErrorIs(t, err, errVolumeContentUnsupported)
	_, err = s3PluginStore("unregistered")
	assert.ErrorIs(t, err, errVolumeContentUnsupported)
}

func TestS3PluginStoreReadsThePluginConfig(t *testing.T) {
	// The artifact store's CUBE_S3_* must not be used for volume data.
	t.Setenv("CUBE_S3_ENDPOINT", "http://artifacts:9000")
	t.Setenv("CUBE_S3_BUCKET", "artifacts")
	writeS3PluginConf(t, `# rendered by one-click
export ACCESS_KEY_ID='ak'
SECRET_ACCESS_KEY="sk"
BUCKET=cube-volumes # inline comment
ENDPOINT='http://minio:9000'
S3FS_EXTRA_OPTS='-ouse_path_request_style -oallow_other'
`)
	opts, err := s3PluginStore("s3")
	require.NoError(t, err)
	assert.Equal(t, "http://minio:9000", opts.Endpoint)
	assert.Equal(t, "cube-volumes", opts.Bucket)
	assert.Equal(t, "ak", opts.AccessKeyID)
	assert.Equal(t, "sk", opts.SecretAccessKey)
	assert.True(t, opts.PathStyle)

	for name, body := range map[string]string{
		"instance role":  "CREDENTIALS=instance_role\nBUCKET=b\nENDPOINT=https://s3.amazonaws.com\n",
		"no credentials": "BUCKET=b\nENDPOINT=http://minio:9000\n",
		"no bucket":      "ACCESS_KEY_ID=ak\nSECRET_ACCESS_KEY=sk\nENDPOINT=http://minio:9000\n",
	} {
		writeS3PluginConf(t, body)
		_, err := s3PluginStore("s3")
		assert.ErrorIs(t, err, errVolumeContentUnsupported, name)
	}

	t.Setenv("CUBE_S3_CONFIG", filepath.Join(t.TempDir(), "missing.conf"))
	_, err = s3PluginStore("s3")
	assert.ErrorIs(t, err, errVolumeContentUnsupported)
}

func TestS3fsBackendServesOnlyTheDefaultLayout(t *testing.T) {
	writeS3PluginConf(t, "ACCESS_KEY_ID=ak\nSECRET_ACCESS_KEY=sk\nBUCKET=cube-volumes\nENDPOINT=http://127.0.0.1:9000\n")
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
}

func TestS3fsRootUsesTheVolumeMarker(t *testing.T) {
	for name, tc := range map[string]struct {
		marker bool
		mode   uint32
		uid    uint32
	}{
		"marker with s3fs metadata": {true, 0o755, 1000},
		"no marker":                 {false, s3fsDefaultDirMode, 0},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodHead || r.URL.Path != "/cube-volumes/volumes/v/" || !tc.marker {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/x-directory")
			w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
			w.Header().Set("X-Amz-Meta-Mode", "16877") // S_IFDIR | 0755
			w.Header().Set("X-Amz-Meta-Uid", "1000")
		}))
		writeS3PluginConf(t, "ACCESS_KEY_ID=ak\nSECRET_ACCESS_KEY=sk\nBUCKET=cube-volumes\nREGION=us-east-1\nADDRESSING_STYLE=path\nENDPOINT="+srv.URL+"\n")
		b, err := newS3fsBackend(&models.VolumeRecord{VolumeID: "v", Driver: "s3"})
		require.NoError(t, err)
		root, err := b.Stat(context.Background(), "")
		require.NoError(t, err, name)
		assert.Equal(t, "directory", root.Type, name)
		assert.Equal(t, tc.mode, root.Mode, name)
		assert.Equal(t, tc.uid, root.UID, name)
		srv.Close()
	}
}

func TestS3fsStatDirectoryMarkerErrors(t *testing.T) {
	for name, markerStatus := range map[string]int{"implicit directory": http.StatusNotFound, "marker denied": http.StatusForbidden} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodHead && r.URL.Path == "/cube-volumes/volumes/v/d/":
				w.WriteHeader(markerStatus)
			case r.Method == http.MethodHead:
				w.WriteHeader(http.StatusNotFound)
			default:
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte(`<ListBucketResult><Name>cube-volumes</Name><IsTruncated>false</IsTruncated>` +
					`<Contents><Key>volumes/v/d/a.txt</Key><Size>1</Size><LastModified>2026-01-01T00:00:00Z</LastModified></Contents></ListBucketResult>`))
			}
		}))
		writeS3PluginConf(t, "ACCESS_KEY_ID=ak\nSECRET_ACCESS_KEY=sk\nBUCKET=cube-volumes\nREGION=us-east-1\nADDRESSING_STYLE=path\nENDPOINT="+srv.URL+"\n")
		b, err := newS3fsBackend(&models.VolumeRecord{VolumeID: "v", Driver: "s3"})
		require.NoError(t, err)
		st, err := b.Stat(context.Background(), "d")
		if markerStatus == http.StatusNotFound {
			require.NoError(t, err, name)
			assert.Equal(t, "directory", st.Type, name)
		} else {
			require.Error(t, err, name)
			assert.NotErrorIs(t, err, errVolumeContentNotFound, name)
		}
		srv.Close()
	}
}

// fakeListS3 answers ListObjectsV2 for one bucket with n files under prefix.
func fakeListS3(t *testing.T, prefix string, n int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		b.WriteString(`<ListBucketResult><Name>cube-volumes</Name><IsTruncated>false</IsTruncated>`)
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, `<Contents><Key>%sf%05d</Key><Size>1</Size><LastModified>2026-01-01T00:00:00Z</LastModified></Contents>`, prefix, i)
		}
		b.WriteString(`</ListBucketResult>`)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(b.String()))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestS3fsListStopsAtTheEntryLimit(t *testing.T) {
	for n, wantErr := range map[int]bool{3: false, volumeContentMaxEntries: false, volumeContentMaxEntries + 1: true} {
		srv := fakeListS3(t, "volumes/v/", n)
		writeS3PluginConf(t, "ACCESS_KEY_ID=ak\nSECRET_ACCESS_KEY=sk\nBUCKET=cube-volumes\nREGION=us-east-1\nADDRESSING_STYLE=path\nENDPOINT="+srv.URL+"\n")
		b, err := newS3fsBackend(&models.VolumeRecord{VolumeID: "v", Driver: "s3"})
		require.NoError(t, err)
		entries, err := b.List(context.Background(), "", 1)
		if wantErr {
			assert.ErrorIs(t, err, errVolumeContentTooMany, n)
			continue
		}
		require.NoError(t, err, n)
		assert.Len(t, entries, n)
	}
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
