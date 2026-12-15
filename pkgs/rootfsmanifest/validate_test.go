// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package rootfsmanifest_test

import (
	"errors"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

func TestNewRejectsInconsistentInput(t *testing.T) {
	good := func() (string, rootfsmanifest.Blob, []rootfsmanifest.Blob, rootfsmanifest.Blob) {
		return "conv", blob('a', 4096), []rootfsmanifest.Blob{layer('b', 20480), layer('d', 16384)}, blob('f', 8192)
	}
	cases := map[string]func(conv *string, meta *rootfsmanifest.Blob, layers *[]rootfsmanifest.Blob, inject *rootfsmanifest.Blob){
		"missing converter id": func(c *string, _ *rootfsmanifest.Blob, _ *[]rootfsmanifest.Blob, _ *rootfsmanifest.Blob) { *c = "" },
		"missing meta": func(_ *string, m *rootfsmanifest.Blob, _ *[]rootfsmanifest.Blob, _ *rootfsmanifest.Blob) {
			*m = rootfsmanifest.Blob{}
		},
		"missing inject": func(_ *string, _ *rootfsmanifest.Blob, _ *[]rootfsmanifest.Blob, i *rootfsmanifest.Blob) {
			*i = rootfsmanifest.Blob{}
		},
		"no layers": func(_ *string, _ *rootfsmanifest.Blob, l *[]rootfsmanifest.Blob, _ *rootfsmanifest.Blob) { *l = nil },
		"meta not block aligned": func(_ *string, m *rootfsmanifest.Blob, _ *[]rootfsmanifest.Blob, _ *rootfsmanifest.Blob) {
			m.Size = 4097
		},
		"layer not block aligned": func(_ *string, _ *rootfsmanifest.Blob, l *[]rootfsmanifest.Blob, _ *rootfsmanifest.Blob) {
			(*l)[1].Size = 16000
		},
		"inject not block aligned": func(_ *string, _ *rootfsmanifest.Blob, _ *[]rootfsmanifest.Blob, i *rootfsmanifest.Blob) {
			i.Size = 100
		},
		"layer without diffID": func(_ *string, _ *rootfsmanifest.Blob, l *[]rootfsmanifest.Blob, _ *rootfsmanifest.Blob) {
			(*l)[0].DiffID = ""
		},
		"malformed diffID": func(_ *string, _ *rootfsmanifest.Blob, l *[]rootfsmanifest.Blob, _ *rootfsmanifest.Blob) {
			(*l)[0].DiffID = "sha256:xyz"
		},
		"malformed sha256": func(_ *string, m *rootfsmanifest.Blob, _ *[]rootfsmanifest.Blob, _ *rootfsmanifest.Blob) {
			m.SHA256 = "ABC"
		},
		"uppercase sha256": func(_ *string, m *rootfsmanifest.Blob, _ *[]rootfsmanifest.Blob, _ *rootfsmanifest.Blob) {
			m.SHA256 = sha('A')
		},
		"missing object key": func(_ *string, _ *rootfsmanifest.Blob, l *[]rootfsmanifest.Blob, _ *rootfsmanifest.Blob) {
			(*l)[0].ObjectKey = ""
		},
		"missing compressed size": func(_ *string, _ *rootfsmanifest.Blob, _ *[]rootfsmanifest.Blob, i *rootfsmanifest.Blob) {
			i.CompressedSize = 0
		},
		"malformed object key": func(_ *string, _ *rootfsmanifest.Blob, l *[]rootfsmanifest.Blob, _ *rootfsmanifest.Blob) {
			(*l)[0].ObjectKey = "../escape"
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			conv, meta, layers, inject := good()
			mutate(&conv, &meta, &layers, &inject)
			if _, err := rootfsmanifest.New(conv, meta, layers, inject); !errors.Is(err, rootfsmanifest.ErrInvalid) {
				t.Fatalf("New = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestValidateRejectsWrongCompositeSizeAndFormat(t *testing.T) {
	m := sampleManifest(t)
	m.CompositeSize = 48 << 10 // data end, not padded
	if err := m.Validate(); !errors.Is(err, rootfsmanifest.ErrInvalid) {
		t.Fatalf("Validate = %v, want ErrInvalid", err)
	}
	m = sampleManifest(t)
	m.Format = "ext4"
	if err := m.Validate(); !errors.Is(err, rootfsmanifest.ErrInvalid) {
		t.Fatalf("Validate = %v, want ErrInvalid", err)
	}
}
