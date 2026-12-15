// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsmanifest_test

import (
	"errors"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

func TestLayerObjectKey(t *testing.T) {
	key, err := rootfsmanifest.LayerObjectKey("erofs-utils-1.9.4-abc123", sha('c'), sha('b'))
	if err != nil {
		t.Fatalf("LayerObjectKey: %v", err)
	}
	want := "erofs/layers/erofs-utils-1.9.4-abc123/" + stringsRepeatByte('c', 64) + "-" + stringsRepeatByte('b', 16) + ".erofs.zst"
	if key != want {
		t.Fatalf("LayerObjectKey = %q, want %q", key, want)
	}
	if !rootfsmanifest.IsObjectKey(key) {
		t.Fatalf("IsObjectKey(%q) = false, want true", key)
	}
}

func TestLayerObjectKeyRejectsInvalidInput(t *testing.T) {
	cases := map[string]struct{ converterID, diffID, sha string }{
		"bad converter id":   {"../escape", sha('c'), sha('b')},
		"empty converter id": {"", sha('c'), sha('b')},
		"malformed diff id":  {"conv", "not-a-digest", sha('b')},
		"malformed sha256":   {"conv", sha('c'), "SHA256:" + stringsRepeatByte('b', 64)},
		"converter id dot":   {".hidden", sha('c'), sha('b')},
		"converter id slash": {"a/b", sha('c'), sha('b')},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := rootfsmanifest.LayerObjectKey(c.converterID, c.diffID, c.sha); !errors.Is(err, rootfsmanifest.ErrInvalid) {
				t.Fatalf("LayerObjectKey = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestArtifactObjectKey(t *testing.T) {
	key, err := rootfsmanifest.ArtifactObjectKey("art-1", rootfsmanifest.RoleMeta, sha('a'))
	if err != nil {
		t.Fatalf("ArtifactObjectKey: %v", err)
	}
	want := "erofs/artifacts/art-1/meta-" + stringsRepeatByte('a', 16) + ".erofs.zst"
	if key != want {
		t.Fatalf("ArtifactObjectKey = %q, want %q", key, want)
	}

	key2, err := rootfsmanifest.ArtifactObjectKey("art-1", rootfsmanifest.RoleInject, sha('f'))
	if err != nil {
		t.Fatalf("ArtifactObjectKey: %v", err)
	}
	want2 := "erofs/artifacts/art-1/inject-" + stringsRepeatByte('f', 16) + ".erofs.zst"
	if key2 != want2 {
		t.Fatalf("ArtifactObjectKey = %q, want %q", key2, want2)
	}
}

func TestArtifactObjectKeyRejectsNonArtifactRoles(t *testing.T) {
	if _, err := rootfsmanifest.ArtifactObjectKey("art-1", rootfsmanifest.RoleLayer, sha('a')); !errors.Is(err, rootfsmanifest.ErrInvalid) {
		t.Fatalf("ArtifactObjectKey(layer) = %v, want ErrInvalid: layers are shared across artifacts, not per-artifact objects", err)
	}
	if _, err := rootfsmanifest.ArtifactObjectKey("art-1", rootfsmanifest.Role("bogus"), sha('a')); !errors.Is(err, rootfsmanifest.ErrInvalid) {
		t.Fatalf("ArtifactObjectKey(bogus) = %v, want ErrInvalid", err)
	}
}

func TestArtifactObjectKeyRejectsInvalidInput(t *testing.T) {
	cases := map[string]struct{ artifactID, sha string }{
		"empty artifact id":     {"", sha('a')},
		"artifact id escape":    {"../escape", sha('a')},
		"artifact id leading .": {".hidden", sha('a')},
		"malformed sha256":      {"art-1", "not-a-digest"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := rootfsmanifest.ArtifactObjectKey(c.artifactID, rootfsmanifest.RoleMeta, c.sha); !errors.Is(err, rootfsmanifest.ErrInvalid) {
				t.Fatalf("ArtifactObjectKey = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestIsObjectKey(t *testing.T) {
	cases := map[string]bool{
		"erofs/layers/conv/" + stringsRepeatByte('a', 64) + "-" + stringsRepeatByte('b', 16) + ".erofs.zst": true,
		"erofs/artifacts/art/meta-" + stringsRepeatByte('a', 16) + ".erofs.zst":                             true,
		"":                                   false,
		"erofs":                              false,
		"erofs/layers":                       false,
		"notroot/layers/x.erofs.zst":         false,
		"erofs/layers/x.tar":                 false,
		"erofs/layers/../escape/x.erofs.zst": false,
		"erofs//double-slash.erofs.zst":      false,
	}
	for key, want := range cases {
		if got := rootfsmanifest.IsObjectKey(key); got != want {
			t.Errorf("IsObjectKey(%q) = %v, want %v", key, got, want)
		}
	}
}

func TestIsConverterID(t *testing.T) {
	cases := map[string]bool{
		"erofs-utils-1.9.4-abc123": true,
		"a.b_c-9":                  true,
		"":                         false,
		".hidden":                  false,
		"a/b":                      false,
		"a b":                      false,
	}
	for id, want := range cases {
		if got := rootfsmanifest.IsConverterID(id); got != want {
			t.Errorf("IsConverterID(%q) = %v, want %v", id, got, want)
		}
	}
	if !rootfsmanifest.IsConverterID(rootfsmanifest.ConverterID()) {
		t.Fatal("IsConverterID must accept the real ConverterID()")
	}
}

func TestIsDigest(t *testing.T) {
	cases := map[string]bool{
		sha('a'):                               true,
		"sha256:" + stringsRepeatByte('a', 63): false, // too short
		"sha256:" + stringsRepeatByte('a', 65): false, // too long
		"sha256:" + stringsRepeatByte('A', 64): false, // uppercase hex
		"SHA256:" + stringsRepeatByte('a', 64): false, // wrong prefix case
		stringsRepeatByte('a', 64):             false, // missing prefix
		"":                                     false,
	}
	for s, want := range cases {
		if got := rootfsmanifest.IsDigest(s); got != want {
			t.Errorf("IsDigest(%q) = %v, want %v", s, got, want)
		}
	}
}

func stringsRepeatByte(c byte, n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = c
	}
	return string(b)
}
