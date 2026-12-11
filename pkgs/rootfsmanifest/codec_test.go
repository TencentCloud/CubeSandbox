// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsmanifest_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// canonicalSample is the pinned canonical encoding of sampleManifest. If it
// changes, every stored manifest digest changes: treat that as a format break.
const canonicalSample = `{"format":"erofs","converter_id":"erofs-utils-1.9.4-abc123",` +
	`"meta":{"sha256":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size":4096,"compressed_size":2048,"object_key":"rootfs/blobs/a"},` +
	`"layers":[` +
	`{"diff_id":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc","sha256":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","size":20480,"compressed_size":10240,"object_key":"rootfs/blobs/b"},` +
	`{"diff_id":"sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee","sha256":"sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd","size":16384,"compressed_size":8192,"object_key":"rootfs/blobs/d"}],` +
	`"inject":{"sha256":"sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff","size":8192,"compressed_size":4096,"object_key":"rootfs/blobs/f"},` +
	`"composite_size":2097152}`

// sampleDigest was computed once from canonicalSample with an independent tool (Python hashlib).
const sampleDigest = "sha256:677e87a52b566d29d9314d5cc25c08cd7d107e2af76546cea8328780bce4b053"

func TestMarshalIsCanonical(t *testing.T) {
	got, err := sampleManifest(t).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != canonicalSample {
		t.Fatalf("Marshal =\n%s\nwant\n%s", got, canonicalSample)
	}
}

func TestDigestIsPinned(t *testing.T) {
	got, err := sampleManifest(t).Digest()
	if err != nil {
		t.Fatal(err)
	}
	if got != sampleDigest {
		t.Fatalf("Digest = %s, want %s", got, sampleDigest)
	}
}

func TestDigestIgnoresKeyOrderWhitespaceAndEmptyOptionalFields(t *testing.T) {
	reordered := `{
	  "composite_size": 2097152,
	  "inject": {"object_key": "rootfs/blobs/f", "compressed_size": 4096, "size": 8192,
	             "sha256": "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", "diff_id": ""},
	  "layers": [
	    {"size": 20480, "object_key": "rootfs/blobs/b", "compressed_size": 10240,
	     "sha256": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	     "diff_id": "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},
	    {"diff_id": "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
	     "sha256": "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	     "object_key": "rootfs/blobs/d", "size": 16384, "compressed_size": 8192}
	  ],
	  "meta": {"diff_id": "", "sha256": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	           "size": 4096, "compressed_size": 2048, "object_key": "rootfs/blobs/a"},
	  "converter_id": "erofs-utils-1.9.4-abc123",
	  "format": "erofs"
	}`
	m, err := rootfsmanifest.Parse([]byte(reordered))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	got, err := m.Digest()
	if err != nil {
		t.Fatal(err)
	}
	if got != sampleDigest {
		t.Fatalf("Digest = %s, want %s", got, sampleDigest)
	}
}

func TestParseRoundTrip(t *testing.T) {
	want := sampleManifest(t)
	m, err := rootfsmanifest.Parse([]byte(canonicalSample))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !reflect.DeepEqual(m, want) {
		t.Fatalf("Parse = %+v, want %+v", m, want)
	}
}

func TestParseRejects(t *testing.T) {
	cases := map[string]string{
		"malformed json": `{"format":`,
		"unknown field":  canonicalSample[:len(canonicalSample)-1] + `,"extra":1}`,
		"trailing data":  canonicalSample + `{}`,
		"inconsistent composite size": `{"format":"erofs","converter_id":"c",` +
			`"meta":{"sha256":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size":4096,"compressed_size":1,"object_key":"m"},` +
			`"layers":[{"diff_id":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc","sha256":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","size":4096,"compressed_size":1,"object_key":"l"}],` +
			`"inject":{"sha256":"sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff","size":4096,"compressed_size":1,"object_key":"i"},` +
			`"composite_size":12288}`,
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := rootfsmanifest.Parse([]byte(in)); !errors.Is(err, rootfsmanifest.ErrInvalid) {
				t.Fatalf("Parse = %v, want ErrInvalid", err)
			}
		})
	}
}
