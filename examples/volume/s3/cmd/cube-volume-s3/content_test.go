// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/tencentcloud/CubeSandbox/examples/volume/s3/internal/binding"
)

func runPresign(t *testing.T, opts *options) (presignResponse, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	runErr := doPresign(context.Background(), opts)
	os.Stdout = stdout
	w.Close()
	out, _ := io.ReadAll(r)
	var resp presignResponse
	if runErr == nil {
		if err := json.Unmarshal(out, &resp); err != nil {
			t.Fatalf("decode %q: %v", out, err)
		}
	}
	return resp, runErr
}

func TestPresignSignsOnlyTheVolumeKeys(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "volume-s3.conf")
	os.WriteFile(conf, []byte("ACCESS_KEY_ID=ak\nSECRET_ACCESS_KEY=sk\nBUCKET=cube-volumes\n"+
		"ENDPOINT=http://10.0.0.1:9000\nCONTENT_ENDPOINT=https://s3.example.com\nADDRESSING_STYLE=path\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "user-a.conf"), []byte("ACCESS_KEY_ID=ak2\nSECRET_ACCESS_KEY=sk2\nENDPOINT=http://10.0.0.2:9000\n"), 0o600)
	t.Setenv("CUBE_S3_CONFIG", conf)
	t.Setenv("CUBE_S3_CREDENTIALS_DIR", dir)
	dynamic, err := binding.EncodeState(binding.Binding{Bucket: "user-bucket", Prefix: "ws/a/", CredRef: "user-a", Dynamic: true})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, state, op, path                              string
		recursive                                          bool
		url, wantHost, wantPath, wantPrefix, wantDelimiter string
	}{
		{name: "read", op: "read", path: "a/b.txt", url: "file", wantHost: "s3.example.com", wantPath: "/cube-volumes/volumes/vol-1/a/b.txt"},
		{name: "stat dir marker", op: "stat", path: "a", url: "dir", wantHost: "s3.example.com", wantPath: "/cube-volumes/volumes/vol-1/a/"},
		{name: "stat root", op: "stat", url: "dir", wantHost: "s3.example.com", wantPath: "/cube-volumes/volumes/vol-1/"},
		{name: "list", op: "list", path: "a", url: "list", wantHost: "s3.example.com", wantPath: "/cube-volumes/", wantPrefix: "volumes/vol-1/a/", wantDelimiter: "/"},
		{name: "recursive list", op: "list", recursive: true, url: "list", wantHost: "s3.example.com", wantPath: "/cube-volumes/", wantPrefix: "volumes/vol-1/"},
		{name: "cred_ref", state: dynamic, op: "read", path: "x", url: "file", wantHost: "10.0.0.2:9000", wantPath: "/user-bucket/ws/a/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := runPresign(t, &options{volumeID: "vol-1", privateData: tc.state, contentOp: tc.op, path: tc.path, recursive: tc.recursive})
			if err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(resp.URLs[tc.url])
			if err != nil {
				t.Fatal(err)
			}
			q := u.Query()
			if u.Host != tc.wantHost || u.Path != tc.wantPath || q.Get("X-Amz-Expires") != "900" || q.Get("X-Amz-Signature") == "" {
				t.Fatalf("url = %s", u)
			}
			if q.Get("prefix") != tc.wantPrefix || q.Get("delimiter") != tc.wantDelimiter || (tc.op == "list" && resp.Prefix != tc.wantPrefix) {
				t.Fatalf("url = %s, prefix = %q", u, resp.Prefix)
			}
		})
	}

	for _, p := range []string{"/a", "a/../b", "a//b", "a\\b", "./a"} {
		if _, err := runPresign(t, &options{volumeID: "vol-1", contentOp: "read", path: p}); err == nil {
			t.Fatalf("path %q was signed", p)
		}
	}
	if _, err := runPresign(t, &options{volumeID: "vol-1", contentOp: "read"}); err == nil {
		t.Fatal("the volume root was signed for read")
	}
}
