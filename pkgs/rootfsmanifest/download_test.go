// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsmanifest_test

import (
	"net/url"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

func TestProxiedObjectURLSetsProxyAndKeepsOtherParams(t *testing.T) {
	objectURL := "https://master.example/cube/template/artifact/object?artifact_id=art-1&token=tok&key=erofs%2Flayers%2Fconv-1%2Fdeadbeef-cafebabe.erofs.zst"
	got, err := rootfsmanifest.ProxiedObjectURL(objectURL)
	if err != nil {
		t.Fatalf("ProxiedObjectURL: %v", err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if u.Path != "/cube/template/artifact/object" {
		t.Fatalf("path = %q, want unchanged /cube/template/artifact/object", u.Path)
	}
	q := u.Query()
	if q.Get("artifact_id") != "art-1" {
		t.Fatalf("artifact_id = %q, want preserved art-1", q.Get("artifact_id"))
	}
	if q.Get("token") != "tok" {
		t.Fatalf("token = %q, want preserved tok", q.Get("token"))
	}
	if q.Get("key") != "erofs/layers/conv-1/deadbeef-cafebabe.erofs.zst" {
		t.Fatalf("key = %q, want preserved", q.Get("key"))
	}
	if q.Get("proxy") != "1" {
		t.Fatalf("proxy = %q, want 1", q.Get("proxy"))
	}
}

// ProxiedObjectURL overwrites an existing proxy param rather than duplicating it.
func TestProxiedObjectURLOverwritesExistingProxyParam(t *testing.T) {
	objectURL := "https://master.example/cube/template/artifact/object?artifact_id=art-1&key=x&proxy=0"
	got, err := rootfsmanifest.ProxiedObjectURL(objectURL)
	if err != nil {
		t.Fatalf("ProxiedObjectURL: %v", err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if v := u.Query()["proxy"]; len(v) != 1 || v[0] != "1" {
		t.Fatalf("proxy query values = %v, want exactly [1]", v)
	}
}

func TestProxiedObjectURLRejectsNonObjectPath(t *testing.T) {
	_, err := rootfsmanifest.ProxiedObjectURL("https://master.example/cube/template/artifact/manifest?artifact_id=art-1")
	if err == nil {
		t.Fatal("expected error for a non-object path")
	}
}

func TestProxiedObjectURLRejectsUnparsableURL(t *testing.T) {
	_, err := rootfsmanifest.ProxiedObjectURL("://not a url")
	if err == nil {
		t.Fatal("expected error for an unparsable object url")
	}
}

// Sanity-check ProxiedObjectURL composes with ObjectURL the way a node does:
// derive the object URL from the manifest URL, then ask for it proxied.
func TestProxiedObjectURLComposesWithObjectURL(t *testing.T) {
	manifestURL := "https://master.example/cube/template/artifact/manifest?artifact_id=art-1&token=tok"
	key := "erofs/layers/conv-1/deadbeef-cafebabe.erofs.zst"
	objectURL, err := rootfsmanifest.ObjectURL(manifestURL, key)
	if err != nil {
		t.Fatalf("ObjectURL: %v", err)
	}
	proxied, err := rootfsmanifest.ProxiedObjectURL(objectURL)
	if err != nil {
		t.Fatalf("ProxiedObjectURL: %v", err)
	}
	u, err := url.Parse(proxied)
	if err != nil {
		t.Fatalf("parse result: %v", err)
	}
	q := u.Query()
	if q.Get("key") != key || q.Get("artifact_id") != "art-1" || q.Get("token") != "tok" || q.Get("proxy") != "1" {
		t.Fatalf("unexpected proxied object url %q", proxied)
	}
}
