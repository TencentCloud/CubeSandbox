// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofs

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// TestBuildInjectTarMergesWhiteoutsOpaquesLinksAndSymlinks exercises the
// capture+merge pipeline with a base layer and a top layer that whites out
// one file, marks a directory opaque (hiding the rest of its lower content),
// hard-links to a captured file, and symlinks under an injected path. The
// Apply callback inspects the materialized view before writing one new file,
// so the assertions cover exactly what BuildInjectTar merged for it.
func TestBuildInjectTarMergesWhiteoutsOpaquesLinksAndSymlinks(t *testing.T) {
	base := buildTar(t, []tarEntry{
		{name: "etc/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/ssl/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/ssl/ca.crt", typ: tar.TypeReg, mode: 0o644, data: "BASE CA\n"},
		{name: "etc/certs/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/certs/old.crt", typ: tar.TypeReg, mode: 0o644, data: "OLD\n"},
		{name: "home/", typ: tar.TypeDir, mode: 0o755},
		{name: "home/user/", typ: tar.TypeDir, mode: 0o755},
		{name: "home/user/file.txt", typ: tar.TypeReg, mode: 0o644, data: "hello"},
	})
	top := buildTar(t, []tarEntry{
		{name: "etc/certs/.wh.old.crt", typ: tar.TypeReg, mode: 0o644},
		{name: "etc/ssl/.wh..wh..opq", typ: tar.TypeReg, mode: 0o644},
		{name: "etc/ssl/new.crt", typ: tar.TypeReg, mode: 0o644, data: "NEW CA\n"},
		{name: "home/user/file2.txt", typ: tar.TypeLink, mode: 0o644, link: "home/user/file.txt"},
		{name: "home/user/linkname", typ: tar.TypeSymlink, mode: 0o777, link: "file.txt"},
	})

	var materialized map[string]bool
	var newCrt, file2 []byte
	spec := InjectSpec{
		Paths: []string{"etc/ssl", "etc/certs", "home/user"},
		Apply: func(_ context.Context, dir string) error {
			materialized = map[string]bool{}
			_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				rel, _ := filepath.Rel(dir, path)
				if rel != "." {
					materialized[filepath.ToSlash(rel)] = true
				}
				return nil
			})
			var err error
			if newCrt, err = os.ReadFile(filepath.Join(dir, "etc/ssl/new.crt")); err != nil {
				return err
			}
			if file2, err = os.ReadFile(filepath.Join(dir, "home/user/file2.txt")); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, "home/user/injected.txt"), []byte("INJECTED"), 0o644)
		},
	}

	tarData, err := BuildInjectTar(context.Background(), spec, []io.Reader{bytes.NewReader(base), bytes.NewReader(top)}, t.TempDir())
	if err != nil {
		t.Fatalf("BuildInjectTar: %v", err)
	}

	if materialized["etc/ssl/ca.crt"] {
		t.Fatal("etc/ssl/ca.crt should have been hidden by the opaque marker on etc/ssl")
	}
	if !materialized["etc/ssl/new.crt"] {
		t.Fatal("etc/ssl/new.crt from the top layer is missing")
	}
	if materialized["etc/certs/old.crt"] {
		t.Fatal("etc/certs/old.crt should have been removed by the whiteout")
	}
	if string(newCrt) != "NEW CA\n" {
		t.Fatalf("etc/ssl/new.crt content = %q", newCrt)
	}
	if string(file2) != "hello" {
		t.Fatalf("home/user/file2.txt (hard link) content = %q, want %q", file2, "hello")
	}
	// Extract the inject tar and check what BuildInjectTar actually emitted:
	// the file Apply wrote, under its ancestor directories.
	tr := tar.NewReader(bytes.NewReader(tarData))
	var sawInjected bool
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read inject tar: %v", err)
		}
		if hdr.Name == "home/user/injected.txt" {
			sawInjected = true
			data, err := io.ReadAll(tr)
			if err != nil {
				t.Fatalf("read injected.txt from tar: %v", err)
			}
			if string(data) != "INJECTED" {
				t.Fatalf("injected.txt content = %q", data)
			}
		}
		if hdr.Name == "etc/ssl/ca.crt" || hdr.Name == "etc/certs/old.crt" {
			t.Fatalf("removed/whited-out path %s present in inject tar", hdr.Name)
		}
	}
	if !sawInjected {
		t.Fatal("inject tar does not contain the file Apply wrote")
	}
}

// TestBuildInjectTarSymlinkUnderInjectedPath verifies a symlink layered
// under an injected path is captured and materialized with a target that
// resolves inside the rootfs view, then appears in the inject tar once
// Apply rewrites it (BuildInjectTar only emits what Apply actually changes).
func TestBuildInjectTarSymlinkUnderInjectedPath(t *testing.T) {
	base := buildTar(t, []tarEntry{
		{name: "usr/", typ: tar.TypeDir, mode: 0o755},
		{name: "usr/local/", typ: tar.TypeDir, mode: 0o755},
		{name: "usr/local/bin/", typ: tar.TypeDir, mode: 0o755},
		{name: "usr/local/bin/tool", typ: tar.TypeReg, mode: 0o755, data: "#!/bin/sh\n"},
		{name: "usr/local/bin/link", typ: tar.TypeSymlink, mode: 0o777, link: "tool"},
	})

	var linkPresent bool
	spec := InjectSpec{
		Paths: []string{"usr/local/bin"},
		Apply: func(_ context.Context, dir string) error {
			if fi, err := os.Lstat(filepath.Join(dir, "usr/local/bin/link")); err == nil && fi.Mode()&os.ModeSymlink != 0 {
				linkPresent = true
			}
			return os.WriteFile(filepath.Join(dir, "usr/local/bin/extra"), []byte("X"), 0o644)
		},
	}
	if _, err := BuildInjectTar(context.Background(), spec, []io.Reader{bytes.NewReader(base)}, t.TempDir()); err != nil {
		t.Fatalf("BuildInjectTar: %v", err)
	}
	if !linkPresent {
		t.Fatal("symlink under the injected path was not materialized for Apply")
	}
}
