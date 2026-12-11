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

var testDefaultedFields = map[string]bool{"mode": true, "uid": true, "gid": true, "atime": true, "ctime": true}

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
}

func newFakeVolumeContentServer(t *testing.T) (*fakeVolumeContentServer, *Client, *Volume) {
	t.Helper()
	f := &fakeVolumeContentServer{
		objects: map[string]fakeStoreObject{
			testVolumePrefix:                    {meta: map[string]string{"mode": strconv.Itoa(0o40755), "uid": "0", "gid": "0", "mtime": strconv.FormatInt(testVolumeModified, 10)}},
			testVolumePrefix + "note.txt":       {data: []byte("héllo"), meta: map[string]string{"mode": strconv.Itoa(0o100644), "uid": "1000", "gid": "1000", "mtime": "1600000000", "atime": "1600000001", "ctime": "1600000002"}},
			testVolumePrefix + "plain.bin":      {data: []byte{0x00, 0x01}},
			testVolumePrefix + "dir/":           {},
			testVolumePrefix + "dir/a.txt":      {data: []byte("a")},
			testVolumePrefix + "dir/sub/b.txt":  {data: []byte("bb")},
			testVolumePrefix + "implicit/c.txt": {data: []byte("c")},
		},
		signStatus:  http.StatusOK,
		storeStatus: http.StatusOK,
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	client := NewClient(Config{APIURL: srv.URL, APIKey: "secret-cube-key"})
	t.Cleanup(func() { _ = client.Close() })
	return f, client, client.Volume("vol")
}

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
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
	status, host := f.signStatus, f.overrideHost
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if status != http.StatusOK {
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
			resp.URLs = map[string]string{"file": obj(key), "dir": obj(key + "/"), "list": listing(key+"/", "1")}
		}
	default:
		resp.Prefix = testVolumePrefix
		if rel != "" {
			resp.Prefix = key + "/"
		}
		resp.URLs = map[string]string{"list": listing(resp.Prefix, "2")}
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (f *fakeVolumeContentServer) handleStore(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if auth := r.Header.Get("Authorization"); auth != "" {
		f.storeAuth = append(f.storeAuth, auth)
	}
	status, emptyPages := f.storeStatus, f.emptyPages
	f.mu.Unlock()

	if status != http.StatusOK {
		w.WriteHeader(status)
		if r.Method != http.MethodHead {
			fmt.Fprint(w, `<Error><Message>Request has expired</Message></Error>`)
		}
		return
	}
	if strings.HasSuffix(r.URL.Path, "/truncated.bin") {
		if conn, rw, err := w.(http.Hijacker).Hijack(); err == nil {
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\nxxxxxxxxxx")
			_ = rw.Flush()
			_ = conn.Close()
		}
		return
	}
	if strings.HasSuffix(r.URL.Path, "/slow.bin") {
		flusher, _ := w.(http.Flusher)
		w.WriteHeader(http.StatusOK)
		for range 6 {
			_, _ = w.Write([]byte("chunk-"))
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(60 * time.Millisecond):
			}
		}
		return
	}
	if strings.HasSuffix(r.URL.Path, "/stalled.bin") {
		flusher, _ := w.(http.Flusher)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("head"))
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
		return
	}
	if r.URL.Path != "/bucket" {
		obj, ok := f.objects[strings.TrimPrefix(r.URL.Path, "/bucket/")]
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
	prefix, delimiter := q.Get("prefix"), q.Get("delimiter")
	start, _ := strconv.Atoi(q.Get("continuation-token"))
	if emptyPages != "" {
		token := strconv.Itoa(start + 1)
		if emptyPages == "repeat" {
			token = "1"
		}
		fmt.Fprintf(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>%s</NextContinuationToken></ListBucketResult>`, token)
		return
	}

	keys := make([]string, 0, len(f.objects))
	for k := range f.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var items [][2]string
	seen := map[string]bool{}
	for _, key := range keys {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		if rest := key[len(prefix):]; delimiter != "" {
			if idx := strings.Index(rest, delimiter); idx >= 0 {
				if common := prefix + rest[:idx+1]; !seen[common] {
					seen[common] = true
					items = append(items, [2]string{"p", common})
				}
				continue
			}
		}
		items = append(items, [2]string{"k", key})
	}

	maxKeys, _ := strconv.Atoi(q.Get("max-keys"))
	if maxKeys <= 0 {
		maxKeys = 1000
	}
	page := items[min(start, len(items)):min(start+maxKeys, len(items))]
	more := start+len(page) < len(items)

	var b strings.Builder
	fmt.Fprintf(&b, `<ListBucketResult xmlns='http://s3.amazonaws.com/doc/2006-03-01/'><IsTruncated>%v</IsTruncated>`, more)
	if more {
		fmt.Fprintf(&b, `<NextContinuationToken>%d</NextContinuationToken>`, start+len(page))
	}
	for _, item := range page {
		var esc strings.Builder
		_ = xml.EscapeText(&esc, []byte(item[1]))
		if item[0] == "p" {
			fmt.Fprintf(&b, `<CommonPrefixes><Prefix>%s</Prefix></CommonPrefixes>`, esc.String())
		} else {
			fmt.Fprintf(&b, `<Contents><Key>%s</Key><Size>%d</Size><LastModified>2023-11-14T22:13:20.000Z</LastModified></Contents>`, esc.String(), len(f.objects[item[1]].data))
		}
	}
	b.WriteString(`</ListBucketResult>`)
	_, _ = io.WriteString(w, b.String())
}

func TestVolumeReadFileFormats(t *testing.T) {
	f, _, vol := newFakeVolumeContentServer(t)
	ctx := context.Background()

	gotText, err := vol.ReadFile(ctx, "/note.txt")
	if noErr(t, err); gotText != "héllo" {
		t.Fatalf("ReadFile(/note.txt) = %q", gotText)
	}
	raw, err := vol.ReadFileBytes(ctx, "/plain.bin")
	if noErr(t, err); !reflect.DeepEqual(raw, []byte{0x00, 0x01}) {
		t.Fatalf("ReadFileBytes(/plain.bin) = %v", raw)
	}
	stream, err := vol.ReadFileStream(ctx, "/dir/sub/b.txt")
	noErr(t, err)
	defer stream.Close()
	gotStream, err := io.ReadAll(stream)
	if noErr(t, err); string(gotStream) != "bb" {
		t.Fatalf("stream = %q", gotStream)
	}
	if last := f.signed[len(f.signed)-1]; last != (volumeContentRequest{Op: "read", Path: "/dir/sub/b.txt"}) {
		t.Fatalf("last signed = %+v", last)
	}
	if len(f.storeAuth) != 0 {
		t.Fatalf("object store requests must not carry CubeAPI Authorization header")
	}
	if _, err := vol.ReadFile(ctx, "/missing.txt"); !errors.Is(err, ErrVolumePathNotFound) || errors.Is(err, ErrVolume) {
		t.Fatalf("ReadFile(/missing.txt) err = %v", err)
	}
}

func TestVolumeStreamCutMidTransferHidesSignedURL(t *testing.T) {
	_, _, vol := newFakeVolumeContentServer(t)
	stream, err := vol.ReadFileStream(context.Background(), "/truncated.bin")
	noErr(t, err)
	defer stream.Close()
	_, err = io.ReadAll(stream)
	if !errors.Is(err, ErrVolume) || !strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), "Signature") {
		t.Fatalf("truncated stream err = %v", err)
	}
}

func TestVolumeManagementAndContentHandle(t *testing.T) {
	_, client, _ := newFakeVolumeContentServer(t)
	ctx := context.Background()

	vols, err := client.ListVolumes(ctx)
	if noErr(t, err); len(vols) != 1 || vols[0].VolumeID != "vol" {
		t.Fatalf("ListVolumes = %#v", vols)
	}
	vol, err := client.ConnectVolume(ctx, "vol")
	if noErr(t, err); vol.VolumeID != "vol" || vol.Token != "tok-123" {
		t.Fatalf("ConnectVolume = %#v", vol)
	}
	if s := vol.String(); strings.Contains(s, "tok-123") || !strings.Contains(s, "***") {
		t.Fatalf("Volume.String should mask token: %s", s)
	}
	entries, err := vol.List(ctx, "/", VolumeListOptions{})
	if noErr(t, err); len(entries) == 0 || entries[0].Path != "/dir" {
		t.Fatalf("vol.List(/) = %#v", entries)
	}
}

func TestVolumeGetInfoUsesS3FSMetadataAndNamesDefaults(t *testing.T) {
	_, _, vol := newFakeVolumeContentServer(t)
	ctx := context.Background()

	note, err := vol.GetInfo(ctx, "/note.txt")
	if noErr(t, err); note.Type != VolumeFileTypeFile || note.Size != 6 || note.Mode != 0o644 || note.UID != 1000 || len(note.Defaulted) != 0 ||
		note.Mtime.Unix() != 1600000000 || note.Ctime.Unix() != 1600000002 {
		t.Fatalf("note mismatch: %+v", note)
	}

	plain, err := vol.GetInfo(ctx, "/plain.bin")
	if noErr(t, err); plain.Mode != 0o640 || plain.UID != 0 || !reflect.DeepEqual(plain.Defaulted, testDefaultedFields) ||
		plain.Mtime.Unix() != testVolumeModified || plain.Atime.Unix() != testVolumeModified {
		t.Fatalf("plain mismatch: %+v", plain)
	}

	root, err := vol.GetInfo(ctx, "/")
	if noErr(t, err); root.Name != "/" || root.Path != "/" || root.Type != VolumeFileTypeDirectory || root.Mode != 0o755 ||
		!reflect.DeepEqual(root.Defaulted, map[string]bool{"atime": true, "ctime": true}) {
		t.Fatalf("root mismatch: %+v", root)
	}

	dir, err := vol.GetInfo(ctx, "/dir")
	if noErr(t, err); dir.Type != VolumeFileTypeDirectory {
		t.Fatalf("dir = %+v", dir)
	}

	implicit, err := vol.GetInfo(ctx, "/implicit")
	wantImplicit := map[string]bool{"mode": true, "uid": true, "gid": true, "atime": true, "ctime": true, "mtime": true}
	if noErr(t, err); implicit.Type != VolumeFileTypeDirectory || implicit.Mode != 0o750 || !reflect.DeepEqual(implicit.Defaulted, wantImplicit) {
		t.Fatalf("implicit mismatch: %+v", implicit)
	}

	ok1, err := vol.Exists(ctx, "/dir/a.txt")
	noErr(t, err)
	ok2, err := vol.Exists(ctx, "/nope")
	if noErr(t, err); !ok1 || ok2 {
		t.Fatalf("Exists = (%v, %v), want (true, false)", ok1, ok2)
	}
}

func TestVolumeListPagesAndDepth(t *testing.T) {
	f, _, vol := newFakeVolumeContentServer(t)
	ctx := context.Background()

	top, err := vol.List(ctx, "/", VolumeListOptions{})
	noErr(t, err)
	got := make([][2]string, len(top))
	for i, e := range top {
		got[i] = [2]string{e.Path, string(e.Type)}
	}
	want := [][2]string{{"/dir", "directory"}, {"/implicit", "directory"}, {"/note.txt", "file"}, {"/plain.bin", "file"}}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(top[2].Defaulted, testDefaultedFields) || top[2].Size != 6 {
		t.Fatalf("List(/) mismatch: got=%+v top[2]=%+v", got, top[2])
	}
	listCalls := 0
	for _, r := range f.signed {
		if r.Op == "list" {
			listCalls++
		}
	}
	if listCalls != 3 {
		t.Fatalf("listCalls = %d, want 3", listCalls)
	}

	deep, err := vol.List(ctx, "/dir", VolumeListOptions{Depth: 2})
	noErr(t, err)
	deepPaths := make([]string, len(deep))
	for i, e := range deep {
		deepPaths[i] = e.Path
	}
	if !reflect.DeepEqual(deepPaths, []string{"/dir/a.txt", "/dir/sub", "/dir/sub/b.txt"}) || !f.signed[len(f.signed)-1].Recursive {
		t.Fatalf("deep = %v, lastSigned = %+v", deepPaths, f.signed[len(f.signed)-1])
	}

	imp, err := vol.List(ctx, "/implicit", VolumeListOptions{})
	if noErr(t, err); len(imp) != 1 || imp[0].Path != "/implicit/c.txt" {
		t.Fatalf("List(/implicit) = %+v", imp)
	}
	if _, err := vol.List(ctx, "/note.txt", VolumeListOptions{}); !errors.Is(err, ErrVolume) || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("List(/note.txt) err = %v", err)
	}
	if _, err := vol.List(ctx, "/nope", VolumeListOptions{}); !errors.Is(err, ErrVolumePathNotFound) {
		t.Fatalf("List(/nope) err = %v", err)
	}
	for _, d := range []int{-1, 4} {
		if _, err := vol.List(ctx, "/", VolumeListOptions{Depth: d}); !errors.Is(err, ErrVolume) || !strings.Contains(err.Error(), "depth") {
			t.Fatalf("List(depth=%d) err = %v", d, err)
		}
	}
}

func TestVolumeListStopsOnEmptyTruncatedPages(t *testing.T) {
	f, _, vol := newFakeVolumeContentServer(t)
	ctx := context.Background()

	f.emptyPages = "increment"
	if _, err := vol.List(ctx, "/", VolumeListOptions{}); !errors.Is(err, ErrVolume) || !strings.Contains(err.Error(), "listing pages") || len(f.signed) != 20 {
		t.Fatalf("increment empty pages: err=%v calls=%d", err, len(f.signed))
	}

	f.emptyPages = "repeat"
	f.signed = nil
	if _, err := vol.List(ctx, "/", VolumeListOptions{}); !errors.Is(err, ErrVolume) || !strings.Contains(err.Error(), "repeated") || len(f.signed) != 2 {
		t.Fatalf("repeat empty pages: err=%v calls=%d", err, len(f.signed))
	}
}

func TestVolumeContentErrors(t *testing.T) {
	f, client, vol := newFakeVolumeContentServer(t)
	ctx := context.Background()

	f.signStatus = http.StatusNotFound
	if _, err := vol.ReadFile(ctx, "/note.txt"); !errors.Is(err, ErrVolumeNotFound) || !errors.Is(err, ErrVolumePathNotFound) {
		t.Fatalf("sign 404 ReadFile err = %v", err)
	}
	if _, err := vol.GetInfo(ctx, "/note.txt"); !errors.Is(err, ErrVolumePathNotFound) {
		t.Fatalf("sign 404 GetInfo err = %v", err)
	}
	if ok, err := vol.Exists(ctx, "/note.txt"); err != nil || ok {
		t.Fatalf("sign 404 Exists = %v, %v", ok, err)
	}

	f.signStatus = http.StatusNotImplemented
	_, err := vol.ReadFile(ctx, "/note.txt")
	var apiErr *APIError
	if !errors.Is(err, ErrVolume) || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotImplemented {
		t.Fatalf("sign 501 err = %v", err)
	}

	f.signStatus, f.storeStatus = http.StatusOK, http.StatusForbidden
	if _, err := vol.ReadFile(ctx, "/note.txt"); !errors.Is(err, ErrAuthentication) || !strings.Contains(err.Error(), "Request has expired") {
		t.Fatalf("store 403 err = %v", err)
	}

	f.storeStatus, f.overrideHost = http.StatusOK, "127.0.0.1:1"
	if _, err := vol.ReadFile(ctx, "/note.txt"); !errors.Is(err, ErrVolume) || !strings.Contains(err.Error(), "127.0.0.1:1") || strings.Contains(err.Error(), "Signature") {
		t.Fatalf("unreachable store err = %v", err)
	}

	if _, err := client.Volume("../escape").ReadFile(ctx, "/note.txt"); err == nil {
		t.Fatalf("expected validation error for unsafe volumeID")
	}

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

func TestVolumeIdleTimeoutOnSlowAndStalledDownloads(t *testing.T) {
	f, _, _ := newFakeVolumeContentServer(t)
	// Client with a 200ms RequestTimeout must still finish a 360ms slow read
	// while bytes keep arriving, and abort promptly when a stream stalls even
	// if ctx carries a much longer deadline.
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	client := NewClient(Config{APIURL: srv.URL, APIKey: "secret-cube-key", RequestTimeout: 200 * time.Millisecond})
	t.Cleanup(func() { _ = client.Close() })
	vol := client.Volume("vol")

	got, err := vol.ReadFile(context.Background(), "/slow.bin")
	if noErr(t, err); got != strings.Repeat("chunk-", 6) {
		t.Fatalf("ReadFile(/slow.bin) = %q", got)
	}

	origIdle := volumeStreamIdleTimeout
	volumeStreamIdleTimeout = 150 * time.Millisecond
	t.Cleanup(func() { volumeStreamIdleTimeout = origIdle })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	stream, err := vol.ReadFileStream(ctx, "/stalled.bin")
	noErr(t, err)
	defer stream.Close()
	_, err = io.ReadAll(stream)
	if !errors.Is(err, ErrVolume) || time.Since(start) > 2*time.Second {
		t.Fatalf("stalled stream: err=%v elapsed=%v", err, time.Since(start))
	}
}
