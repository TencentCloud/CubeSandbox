// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testVolumePrefix   = "volumes/vol/"
	testVolumeModified = int64(1_700_000_000)
)

var testDefaultedFields = map[string]bool{
	"mode":  true,
	"uid":   true,
	"gid":   true,
	"atime": true,
	"ctime": true,
}

type fakeStoreObject struct {
	data []byte
	meta map[string]string
}

type fakeVolumeContentServer struct {
	mu           sync.Mutex
	objects      map[string]fakeStoreObject
	signed       []volumeContentRequest
	signStatus   int
	storeStatus  int
	emptyPages   string // "", "increment", "repeat"
	overrideHost string
	storeAuth    []string
	server       *httptest.Server
}

func newFakeVolumeContentServer(t *testing.T) (*fakeVolumeContentServer, *Client, *Volume) {
	t.Helper()
	f := &fakeVolumeContentServer{
		objects: map[string]fakeStoreObject{
			testVolumePrefix: {
				data: nil,
				meta: map[string]string{"mode": strconv.Itoa(0o40755), "uid": "0", "gid": "0", "mtime": strconv.FormatInt(testVolumeModified, 10)},
			},
			testVolumePrefix + "note.txt": {
				data: []byte("héllo"),
				meta: map[string]string{
					"mode":  strconv.Itoa(0o100644),
					"uid":   "1000",
					"gid":   "1000",
					"mtime": "1600000000",
					"atime": "1600000001",
					"ctime": "1600000002",
				},
			},
			testVolumePrefix + "plain.bin":      {data: []byte{0x00, 0x01}},
			testVolumePrefix + "dir/":           {data: nil},
			testVolumePrefix + "dir/a.txt":      {data: []byte("a")},
			testVolumePrefix + "dir/sub/b.txt":  {data: []byte("bb")},
			testVolumePrefix + "implicit/c.txt": {data: []byte("c")},
		},
		signStatus:  http.StatusOK,
		storeStatus: http.StatusOK,
	}
	f.server = httptest.NewServer(f)
	t.Cleanup(f.server.Close)
	client := NewClient(Config{APIURL: f.server.URL, APIKey: "secret-cube-key"})
	t.Cleanup(func() { _ = client.Close() })
	return f, client, client.Volume("vol")
}

func (f *fakeVolumeContentServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/content-url"):
		f.handleSign(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/volumes":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"volumeID":"vol","name":"vol"}]`)
	case r.Method == http.MethodGet && r.URL.Path == "/volumes/vol":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"volumeID":"vol","name":"vol","token":"tok-123"}`)
	default:
		f.handleStore(w, r)
	}
}

func (f *fakeVolumeContentServer) handleSign(w http.ResponseWriter, r *http.Request) {
	var req volumeContentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.signed = append(f.signed, req)
	status := f.signStatus
	host := f.overrideHost
	f.mu.Unlock()

	if status != http.StatusOK {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"code":%d,"message":"nope"}`, status)
		return
	}
	if host == "" {
		host = r.Host
	}
	rel := strings.Trim(req.Path, "/")
	key := testVolumePrefix + rel
	base := "http://" + host + "/bucket"

	listing := func(prefix, maxKeys string) string {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}, "max-keys": {maxKeys}}
		if !req.Recursive {
			q.Set("delimiter", "/")
		}
		if req.Continuation != "" {
			q.Set("continuation-token", req.Continuation)
		}
		return base + "?" + q.Encode() + "&X-Amz-Signature=sig"
	}
	obj := func(k string) string {
		parts := strings.Split(k, "/")
		for i, p := range parts {
			parts[i] = url.PathEscape(p)
		}
		return base + "/" + strings.Join(parts, "/") + "?X-Amz-Signature=sig"
	}

	resp := volumeContentURLs{ExpiresAt: testVolumeModified * 2}
	switch req.Op {
	case "read":
		resp.URLs = map[string]string{"file": obj(key)}
	case "stat":
		if rel == "" {
			resp.URLs = map[string]string{"dir": obj(testVolumePrefix)}
		} else {
			resp.URLs = map[string]string{
				"file": obj(key),
				"dir":  obj(key + "/"),
				"list": listing(key+"/", "1"),
			}
		}
	default:
		if rel != "" {
			resp.Prefix = key + "/"
		} else {
			resp.Prefix = testVolumePrefix
		}
		resp.URLs = map[string]string{"list": listing(resp.Prefix, "2")}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (f *fakeVolumeContentServer) handleStore(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if auth := r.Header.Get("Authorization"); auth != "" {
		f.storeAuth = append(f.storeAuth, auth)
	}
	status := f.storeStatus
	emptyPages := f.emptyPages
	objects := make(map[string]fakeStoreObject, len(f.objects))
	for k, v := range f.objects {
		objects[k] = v
	}
	f.mu.Unlock()

	if status != http.StatusOK {
		w.WriteHeader(status)
		if r.Method != http.MethodHead {
			fmt.Fprint(w, `<Error><Message>Request has expired</Message></Error>`)
		}
		return
	}
	if strings.HasSuffix(r.URL.Path, "/truncated.bin") {
		hj, ok := w.(http.Hijacker)
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\nxxxxxxxxxx")
		_ = rw.Flush()
		_ = conn.Close()
		return
	}
	if r.URL.Path != "/bucket" {
		key := strings.TrimPrefix(r.URL.Path, "/bucket/")
		obj, ok := objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			if r.Method != http.MethodHead {
				fmt.Fprint(w, `<Error><Message>The specified key does not exist.</Message></Error>`)
			}
			return
		}
		w.Header().Set("Last-Modified", time.Unix(testVolumeModified, 0).UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		for k, v := range obj.meta {
			w.Header().Set("x-amz-meta-"+k, v)
		}
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(obj.data)
		}
		return
	}

	q := r.URL.Query()
	prefix := q.Get("prefix")
	delimiter := q.Get("delimiter")
	start, _ := strconv.Atoi(q.Get("continuation-token"))
	if emptyPages != "" {
		token := strconv.Itoa(start + 1)
		if emptyPages == "repeat" {
			token = "1"
		}
		fmt.Fprintf(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>%s</NextContinuationToken></ListBucketResult>`, token)
		return
	}

	keys := make([]string, 0, len(objects))
	for k := range objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	type listItem struct {
		kind  string
		value string
	}
	var items []listItem
	seen := map[string]bool{}
	for _, key := range keys {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		rest := key[len(prefix):]
		if delimiter != "" {
			if idx := strings.Index(rest, delimiter); idx >= 0 {
				common := prefix + rest[:idx+1]
				if !seen[common] {
					seen[common] = true
					items = append(items, listItem{"p", common})
				}
				continue
			}
		}
		items = append(items, listItem{"k", key})
	}

	maxKeys, _ := strconv.Atoi(q.Get("max-keys"))
	if maxKeys <= 0 {
		maxKeys = 1000
	}
	end := start + maxKeys
	if end > len(items) {
		end = len(items)
	}
	page := items[min(start, len(items)):end]
	more := start+len(page) < len(items)

	var b strings.Builder
	b.WriteString(`<ListBucketResult xmlns='http://s3.amazonaws.com/doc/2006-03-01/'>`)
	fmt.Fprintf(&b, `<IsTruncated>%v</IsTruncated>`, more)
	if more {
		fmt.Fprintf(&b, `<NextContinuationToken>%d</NextContinuationToken>`, start+len(page))
	}
	for _, item := range page {
		var escaped strings.Builder
		_ = xml.EscapeText(&escaped, []byte(item.value))
		if item.kind == "p" {
			fmt.Fprintf(&b, `<CommonPrefixes><Prefix>%s</Prefix></CommonPrefixes>`, escaped.String())
		} else {
			fmt.Fprintf(&b, `<Contents><Key>%s</Key><Size>%d</Size><LastModified>2023-11-14T22:13:20.000Z</LastModified></Contents>`, escaped.String(), len(objects[item.value].data))
		}
	}
	b.WriteString(`</ListBucketResult>`)
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, b.String())
}

func TestVolumeReadFileFormats(t *testing.T) {
	f, _, vol := newFakeVolumeContentServer(t)
	ctx := context.Background()

	text, err := vol.ReadFile(ctx, "/note.txt")
	if err != nil || text != "héllo" {
		t.Fatalf("ReadFile(/note.txt) = %q, %v", text, err)
	}
	raw, err := vol.ReadFileBytes(ctx, "/plain.bin")
	if err != nil || !reflect.DeepEqual(raw, []byte{0x00, 0x01}) {
		t.Fatalf("ReadFileBytes(/plain.bin) = %v, %v", raw, err)
	}
	stream, err := vol.ReadFileStream(ctx, "/dir/sub/b.txt")
	if err != nil {
		t.Fatalf("ReadFileStream: %v", err)
	}
	defer stream.Close()
	got, err := io.ReadAll(stream)
	if err != nil || string(got) != "bb" {
		t.Fatalf("ReadAll(stream) = %q, %v", got, err)
	}
	f.mu.Lock()
	last := f.signed[len(f.signed)-1]
	authCount := len(f.storeAuth)
	f.mu.Unlock()
	if last != (volumeContentRequest{Op: "read", Path: "/dir/sub/b.txt"}) {
		t.Fatalf("last signed = %+v", last)
	}
	if authCount != 0 {
		t.Fatalf("object store requests must not carry CubeAPI Authorization header")
	}

	_, err = vol.ReadFile(ctx, "/missing.txt")
	if !errors.Is(err, ErrVolumePathNotFound) || errors.Is(err, ErrVolume) {
		t.Fatalf("ReadFile(/missing.txt) err = %v", err)
	}
}

func TestVolumeStreamCutMidTransferHidesSignedURL(t *testing.T) {
	_, _, vol := newFakeVolumeContentServer(t)
	ctx := context.Background()

	stream, err := vol.ReadFileStream(ctx, "/truncated.bin")
	if err != nil {
		t.Fatalf("ReadFileStream(/truncated.bin) unexpected open err: %v", err)
	}
	defer stream.Close()
	_, err = io.ReadAll(stream)
	if !errors.Is(err, ErrVolume) {
		t.Fatalf("ReadAll(/truncated.bin) err = %v, want ErrVolume", err)
	}
	if !strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), "Signature") {
		t.Fatalf("error should contain host and hide signed URL: %v", err)
	}
}

func TestVolumeManagementAndContentHandle(t *testing.T) {
	_, client, _ := newFakeVolumeContentServer(t)
	ctx := context.Background()

	vols, err := client.ListVolumes(ctx)
	if err != nil || len(vols) != 1 || vols[0].VolumeID != "vol" {
		t.Fatalf("ListVolumes = %#v, %v", vols, err)
	}
	vol, err := client.ConnectVolume(ctx, "vol")
	if err != nil || vol.VolumeID != "vol" || vol.Token != "tok-123" {
		t.Fatalf("ConnectVolume = %#v, %v", vol, err)
	}
	if s := vol.String(); strings.Contains(s, "tok-123") || !strings.Contains(s, "***") {
		t.Fatalf("Volume.String should mask token: %s", s)
	}
	entries, err := vol.List(ctx, "/", VolumeListOptions{})
	if err != nil || len(entries) == 0 || entries[0].Path != "/dir" {
		t.Fatalf("vol.List(/) = %#v, %v", entries, err)
	}
}

func TestVolumeGetInfoUsesS3FSMetadataAndNamesDefaults(t *testing.T) {
	_, _, vol := newFakeVolumeContentServer(t)
	ctx := context.Background()

	note, err := vol.GetInfo(ctx, "/note.txt")
	if err != nil {
		t.Fatalf("GetInfo(/note.txt): %v", err)
	}
	if note.Type != VolumeFileTypeFile || note.Size != 6 || note.Mode != 0o644 || note.UID != 1000 || len(note.Defaulted) != 0 {
		t.Fatalf("note mismatch: %+v", note)
	}
	if note.Mtime.Unix() != 1600000000 || note.Ctime.Unix() != 1600000002 {
		t.Fatalf("note times: mtime=%d ctime=%d", note.Mtime.Unix(), note.Ctime.Unix())
	}

	plain, err := vol.GetInfo(ctx, "/plain.bin")
	if err != nil {
		t.Fatalf("GetInfo(/plain.bin): %v", err)
	}
	if plain.Mode != 0o640 || plain.UID != 0 || !reflect.DeepEqual(plain.Defaulted, testDefaultedFields) {
		t.Fatalf("plain mismatch: %+v", plain)
	}
	if plain.Mtime.Unix() != testVolumeModified || plain.Atime.Unix() != testVolumeModified {
		t.Fatalf("plain times: mtime=%d atime=%d", plain.Mtime.Unix(), plain.Atime.Unix())
	}

	root, err := vol.GetInfo(ctx, "/")
	if err != nil {
		t.Fatalf("GetInfo(/): %v", err)
	}
	wantRootDefaulted := map[string]bool{"atime": true, "ctime": true}
	if root.Name != "/" || root.Path != "/" || root.Type != VolumeFileTypeDirectory || root.Mode != 0o755 || !reflect.DeepEqual(root.Defaulted, wantRootDefaulted) {
		t.Fatalf("root mismatch: %+v", root)
	}

	dir, err := vol.GetInfo(ctx, "/dir")
	if err != nil || dir.Type != VolumeFileTypeDirectory {
		t.Fatalf("GetInfo(/dir) = %+v, %v", dir, err)
	}

	implicit, err := vol.GetInfo(ctx, "/implicit")
	if err != nil {
		t.Fatalf("GetInfo(/implicit): %v", err)
	}
	wantImplicitDefaulted := map[string]bool{"mode": true, "uid": true, "gid": true, "atime": true, "ctime": true, "mtime": true}
	if implicit.Type != VolumeFileTypeDirectory || implicit.Mode != 0o750 || !reflect.DeepEqual(implicit.Defaulted, wantImplicitDefaulted) {
		t.Fatalf("implicit mismatch: %+v", implicit)
	}

	ok, err := vol.Exists(ctx, "/dir/a.txt")
	if err != nil || !ok {
		t.Fatalf("Exists(/dir/a.txt) = %v, %v", ok, err)
	}
	ok, err = vol.Exists(ctx, "/nope")
	if err != nil || ok {
		t.Fatalf("Exists(/nope) = %v, %v", ok, err)
	}
}

func TestVolumeListPagesAndDepth(t *testing.T) {
	f, _, vol := newFakeVolumeContentServer(t)
	ctx := context.Background()

	top, err := vol.List(ctx, "/", VolumeListOptions{})
	if err != nil {
		t.Fatalf("List(/): %v", err)
	}
	type pair struct {
		path string
		kind VolumeFileType
	}
	got := make([]pair, len(top))
	for i, e := range top {
		got[i] = pair{e.Path, e.Type}
	}
	want := []pair{
		{"/dir", VolumeFileTypeDirectory},
		{"/implicit", VolumeFileTypeDirectory},
		{"/note.txt", VolumeFileTypeFile},
		{"/plain.bin", VolumeFileTypeFile},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("List(/) = %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(top[2].Defaulted, testDefaultedFields) || top[2].Size != 6 {
		t.Fatalf("top[2] = %+v", top[2])
	}
	f.mu.Lock()
	listCalls := 0
	for _, r := range f.signed {
		if r.Op == "list" {
			listCalls++
		}
	}
	f.mu.Unlock()
	if listCalls != 3 {
		t.Fatalf("listCalls = %d, want 3", listCalls)
	}

	deep, err := vol.List(ctx, "/dir", VolumeListOptions{Depth: 2})
	if err != nil {
		t.Fatalf("List(/dir, depth=2): %v", err)
	}
	deepPaths := make([]string, len(deep))
	for i, e := range deep {
		deepPaths[i] = e.Path
	}
	if !reflect.DeepEqual(deepPaths, []string{"/dir/a.txt", "/dir/sub", "/dir/sub/b.txt"}) {
		t.Fatalf("deepPaths = %v", deepPaths)
	}
	f.mu.Lock()
	lastSigned := f.signed[len(f.signed)-1]
	f.mu.Unlock()
	if !lastSigned.Recursive {
		t.Fatalf("expected recursive=true, got %+v", lastSigned)
	}

	imp, err := vol.List(ctx, "/implicit", VolumeListOptions{})
	if err != nil || len(imp) != 1 || imp[0].Path != "/implicit/c.txt" {
		t.Fatalf("List(/implicit) = %+v, %v", imp, err)
	}

	if _, err := vol.List(ctx, "/note.txt", VolumeListOptions{}); !errors.Is(err, ErrVolume) || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("List(/note.txt) err = %v", err)
	}
	if _, err := vol.List(ctx, "/nope", VolumeListOptions{}); !errors.Is(err, ErrVolumePathNotFound) {
		t.Fatalf("List(/nope) err = %v", err)
	}
	for _, badDepth := range []int{-1, 4} {
		if _, err := vol.List(ctx, "/", VolumeListOptions{Depth: badDepth}); !errors.Is(err, ErrVolume) || !strings.Contains(err.Error(), "depth") {
			t.Fatalf("List(depth=%d) err = %v", badDepth, err)
		}
	}
}

func TestVolumeListStopsOnEmptyTruncatedPages(t *testing.T) {
	f, _, vol := newFakeVolumeContentServer(t)
	ctx := context.Background()

	f.mu.Lock()
	f.emptyPages = "increment"
	f.mu.Unlock()
	if _, err := vol.List(ctx, "/", VolumeListOptions{}); !errors.Is(err, ErrVolume) || !strings.Contains(err.Error(), "listing pages") {
		t.Fatalf("expected listing pages error, got %v", err)
	}
	f.mu.Lock()
	if len(f.signed) != 20 {
		t.Fatalf("list calls = %d, want 20", len(f.signed))
	}
	f.emptyPages = "repeat"
	f.signed = nil
	f.mu.Unlock()

	if _, err := vol.List(ctx, "/", VolumeListOptions{}); !errors.Is(err, ErrVolume) || !strings.Contains(err.Error(), "repeated") {
		t.Fatalf("expected repeated token error, got %v", err)
	}
	f.mu.Lock()
	if len(f.signed) != 2 {
		t.Fatalf("list calls = %d, want 2", len(f.signed))
	}
	f.mu.Unlock()
}

func TestVolumeContentErrors(t *testing.T) {
	f, client, vol := newFakeVolumeContentServer(t)
	ctx := context.Background()

	f.mu.Lock()
	f.signStatus = http.StatusNotFound
	f.mu.Unlock()
	if _, err := vol.ReadFile(ctx, "/note.txt"); !errors.Is(err, ErrVolumeNotFound) || !errors.Is(err, ErrVolumePathNotFound) {
		t.Fatalf("sign 404 ReadFile err = %v", err)
	}
	if _, err := vol.GetInfo(ctx, "/note.txt"); !errors.Is(err, ErrVolumePathNotFound) {
		t.Fatalf("sign 404 GetInfo err = %v", err)
	}
	if ok, err := vol.Exists(ctx, "/note.txt"); err != nil || ok {
		t.Fatalf("sign 404 Exists = %v, %v", ok, err)
	}

	f.mu.Lock()
	f.signStatus = http.StatusNotImplemented
	f.mu.Unlock()
	_, err := vol.ReadFile(ctx, "/note.txt")
	var apiErr *APIError
	if !errors.Is(err, ErrVolume) || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotImplemented {
		t.Fatalf("sign 501 err = %v", err)
	}

	f.mu.Lock()
	f.signStatus = http.StatusOK
	f.storeStatus = http.StatusForbidden
	f.mu.Unlock()
	if _, err := vol.ReadFile(ctx, "/note.txt"); !errors.Is(err, ErrAuthentication) || !strings.Contains(err.Error(), "Request has expired") {
		t.Fatalf("store 403 err = %v", err)
	}

	f.mu.Lock()
	f.storeStatus = http.StatusOK
	f.overrideHost = "127.0.0.1:1"
	f.mu.Unlock()
	_, err = vol.ReadFile(ctx, "/note.txt")
	if !errors.Is(err, ErrVolume) || !strings.Contains(err.Error(), "127.0.0.1:1") || strings.Contains(err.Error(), "Signature") {
		t.Fatalf("unreachable store err = %v", err)
	}

	// Unsafe volumeID fails client-side before sending a request.
	if _, err := client.Volume("../escape").ReadFile(ctx, "/note.txt"); err == nil {
		t.Fatalf("expected validation error for unsafe volumeID")
	}

	// Read-only stubs return errors.ErrUnsupported.
	for _, callErr := range []error{
		func() error { _, err := vol.WriteFile(ctx, "/a", nil); return err }(),
		func() error { _, err := vol.MakeDir(ctx, "/d"); return err }(),
		func() error { _, err := vol.UpdateMetadata(ctx, "/a"); return err }(),
		vol.Remove(ctx, "/a"),
	} {
		if !errors.Is(callErr, errors.ErrUnsupported) {
			t.Fatalf("expected ErrUnsupported, got %v", callErr)
		}
	}
}
