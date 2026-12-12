// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofs

import (
	"archive/tar"
	"reflect"
	"testing"
)

func TestCaptureEncodeDecodeRoundTrip(t *testing.T) {
	c := newInjectCapture(InjectSpec{Paths: []string{"etc/ssl", "etc/passwd"}})
	ch := &layerChanges{
		whiteouts: []string{"etc/old"},
		opaques:   []string{"etc/ssl/certs"},
		entries: []injectEntry{
			{
				hdr: tar.Header{
					Name: "etc/passwd", Typeflag: tar.TypeReg, Mode: 0o644, Uid: 0, Gid: 0,
					Uname: "root", Gname: "root", ModTime: tar.Header{}.ModTime,
					PAXRecords: map[string]string{"SCHILY.xattr.user.foo": "bar", "other.record": "ignored"},
				},
				data: []byte("root:x:0:0:root:/root:/bin/sh\n"),
			},
			{
				hdr: tar.Header{Name: "etc/ssl", Typeflag: tar.TypeDir, Mode: 0o755},
			},
		},
	}

	data, err := c.encodeCapture(ch)
	if err != nil {
		t.Fatalf("encodeCapture: %v", err)
	}
	got, err := c.decodeCapture(data)
	if err != nil {
		t.Fatalf("decodeCapture: %v", err)
	}
	if !reflect.DeepEqual(got.whiteouts, ch.whiteouts) {
		t.Fatalf("whiteouts = %v, want %v", got.whiteouts, ch.whiteouts)
	}
	if !reflect.DeepEqual(got.opaques, ch.opaques) {
		t.Fatalf("opaques = %v, want %v", got.opaques, ch.opaques)
	}
	if len(got.entries) != len(ch.entries) {
		t.Fatalf("entries len = %d, want %d", len(got.entries), len(ch.entries))
	}
	if got.entries[0].hdr.Name != "etc/passwd" || string(got.entries[0].data) != string(ch.entries[0].data) {
		t.Fatalf("entry 0 = %+v", got.entries[0])
	}
	if xattr := got.entries[0].hdr.PAXRecords["SCHILY.xattr.user.foo"]; xattr != "bar" {
		t.Fatalf("entry 0 xattr = %q, want %q", xattr, "bar")
	}
	if _, ok := got.entries[0].hdr.PAXRecords["other.record"]; ok {
		t.Fatalf("entry 0 kept a non-xattr PAX record")
	}
	if got.entries[1].hdr.Typeflag != tar.TypeDir {
		t.Fatalf("entry 1 typeflag = %v, want dir", got.entries[1].hdr.Typeflag)
	}
}

func TestCaptureDecodeRejectsOtherPaths(t *testing.T) {
	c := newInjectCapture(InjectSpec{Paths: []string{"etc/ssl"}})
	ch := &layerChanges{}
	data, err := c.encodeCapture(ch)
	if err != nil {
		t.Fatalf("encodeCapture: %v", err)
	}

	other := newInjectCapture(InjectSpec{Paths: []string{"etc/ssl", "etc/passwd"}})
	if _, err := other.decodeCapture(data); err == nil {
		t.Fatal("decodeCapture with different inject paths must fail")
	}
}

func TestLayerCaptureObjectKey(t *testing.T) {
	cases := []struct {
		name    string
		key     string
		wantKey string
		wantOK  bool
	}{
		{"valid layer key", "erofs/layers/conv-1/deadbeef.erofs.zst", "erofs/layers/conv-1/deadbeef.capture.json.zst", true},
		{"empty", "", "", false},
		{"ext4 key", "ext4/art-1.ext4", "", false},
		{"missing suffix", "erofs/layers/conv-1/deadbeef", "", false},
		{"missing prefix", "layers/conv-1/deadbeef.erofs.zst", "", false},
		{"meta object, not a layer", "erofs/artifacts/art-1/meta-abc.erofs.zst", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := LayerCaptureObjectKey(tc.key)
			if ok != tc.wantOK || (ok && got != tc.wantKey) {
				t.Fatalf("LayerCaptureObjectKey(%q) = (%q, %v), want (%q, %v)", tc.key, got, ok, tc.wantKey, tc.wantOK)
			}
		})
	}
}
