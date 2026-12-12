// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsmanifest_test

import (
	"errors"
	"net/url"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

func TestObjectURLSwapsLeafAndKeepsOtherParams(t *testing.T) {
	manifestURL := "https://master.example/cube/template/artifact/manifest?artifact_id=art-1&token=tok"
	key := "erofs/layers/conv-1/deadbeef-cafebabe.erofs.zst"
	got, err := rootfsmanifest.ObjectURL(manifestURL, key)
	if err != nil {
		t.Fatalf("ObjectURL: %v", err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if u.Path != "/cube/template/artifact/object" {
		t.Fatalf("path = %q, want /cube/template/artifact/object", u.Path)
	}
	q := u.Query()
	if q.Get("artifact_id") != "art-1" {
		t.Fatalf("artifact_id = %q, want preserved art-1", q.Get("artifact_id"))
	}
	if q.Get("token") != "tok" {
		t.Fatalf("token = %q, want preserved tok", q.Get("token"))
	}
	if q.Get("key") != key {
		t.Fatalf("key = %q, want %q", q.Get("key"), key)
	}
}

func TestObjectURLRejectsNonManifestPath(t *testing.T) {
	_, err := rootfsmanifest.ObjectURL("https://master.example/cube/template/artifact/download?artifact_id=art-1", "erofs/layers/conv-1/x.erofs.zst")
	if err == nil {
		t.Fatal("expected error for a non-manifest path")
	}
}

func TestObjectURLRejectsMalformedKey(t *testing.T) {
	for _, key := range []string{"", "../escape", "ext4/art.ext4/../x"} {
		_, err := rootfsmanifest.ObjectURL("https://master.example/cube/template/artifact/manifest?artifact_id=art-1", key)
		if !errors.Is(err, rootfsmanifest.ErrInvalid) {
			t.Errorf("ObjectURL(key=%q) = %v, want ErrInvalid", key, err)
		}
	}
}

func TestObjectURLRejectsUnparsableURL(t *testing.T) {
	_, err := rootfsmanifest.ObjectURL("://not a url", "erofs/layers/conv-1/x.erofs.zst")
	if err == nil {
		t.Fatal("expected error for an unparsable manifest url")
	}
}
