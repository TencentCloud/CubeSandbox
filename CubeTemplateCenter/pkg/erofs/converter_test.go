// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofs

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestConverterVersion(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want string
	}{
		{"pinned version", "mkfs.erofs (erofs-utils) 1.9.4\n", "1.9.4"},
		{"other version", "mkfs.erofs (erofs-utils) 1.9.3\n", "1.9.3"},
		{"extra whitespace", "  mkfs.erofs (erofs-utils) 1.9.4  \n", "1.9.4"},
		{"multi-line output", "mkfs.erofs (erofs-utils) 1.9.4\nsome extra banner line\n", "1.9.4"},
		{"empty", "", ""},
		{"blank line only", "\n\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := converterVersion(tc.out); got != tc.want {
				t.Fatalf("converterVersion(%q) = %q, want %q", tc.out, got, tc.want)
			}
		})
	}
}

// fakeMkfsErofs writes an executable shell script at dir/mkfs.erofs that
// answers --version with version and otherwise exits non-zero, so
// NewConverter's own run() path is never reached when the version mismatches.
func fakeMkfsErofs(t *testing.T, dir, version string) string {
	t.Helper()
	path := filepath.Join(dir, "mkfs.erofs")
	script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'mkfs.erofs (erofs-utils) " + version + "'; exit 0; fi\nexit 1\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake mkfs.erofs: %v", err)
	}
	return path
}

func TestNewConverterRejectsWrongVersion(t *testing.T) {
	path := fakeMkfsErofs(t, t.TempDir(), "1.9.3")
	if _, err := NewConverter(context.Background(), path); err == nil {
		t.Fatal("NewConverter must reject a binary reporting the wrong erofs-utils version")
	}
}

func TestNewConverterAcceptsPinnedVersionScript(t *testing.T) {
	path := fakeMkfsErofs(t, t.TempDir(), "1.9.4")
	conv, err := NewConverter(context.Background(), path)
	if err != nil {
		t.Fatalf("NewConverter: %v", err)
	}
	if conv.Path() != path {
		t.Fatalf("Path() = %q, want %q", conv.Path(), path)
	}
}

func TestNewConverterMissingBinary(t *testing.T) {
	if _, err := NewConverter(context.Background(), filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
		t.Fatal("NewConverter must fail when the binary does not exist")
	}
}
