// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package guestfs

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestResolveSymlinkBeforeDotDotLinuxSemantics(t *testing.T) {
	dir := t.TempDir()
	// Layout:
	//   x/y/          (real dir)
	//   x/target.txt  (real file -> "from-x")
	//   a/target.txt  (decoy file -> "from-a")
	//   a/link -> /x/y
	//   entry -> a/link/../target.txt
	// Linux resolves a/link -> /x/y first, then .. -> /x, so entry resolves to x/target.txt.
	// Lexical path.Clean would mistakenly collapse a/link/.. to a and hit a/target.txt.
	for _, d := range []string{"x/y", "a"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "x/target.txt"), []byte("from-x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a/target.txt"), []byte("from-a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/x/y", filepath.Join(dir, "a/link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a/link/../target.txt", filepath.Join(dir, "entry")); err != nil {
		t.Fatal(err)
	}

	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	resolved, info, err := r.Resolve("entry")
	if err != nil {
		t.Fatalf("Resolve(entry): %v", err)
	}
	if info == nil {
		t.Fatalf("Resolve(entry): got missing, want x/target.txt")
	}
	if resolved != "x/target.txt" {
		t.Fatalf("Resolve(entry) = %q, want %q", resolved, "x/target.txt")
	}
	data, err := r.ReadRegularFile(resolved, 1024)
	if err != nil {
		t.Fatalf("ReadRegularFile: %v", err)
	}
	if string(data) != "from-x" {
		t.Fatalf("got %q, want %q", string(data), "from-x")
	}
}

func TestResolvePreservesBackslashInLinuxFilename(t *testing.T) {
	dir := t.TempDir()
	// Literal filename containing a backslash is valid on Linux and must not be
	// rewritten into a directory separator.
	if err := os.WriteFile(filepath.Join(dir, `foo\bar`), []byte("literal"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(`foo\bar`, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	resolved, info, err := r.Resolve("link")
	if err != nil {
		t.Fatalf("Resolve(link): %v", err)
	}
	if info == nil || resolved != `foo\bar` {
		t.Fatalf("Resolve(link) = (%q, %v), want (%q, non-nil)", resolved, info, `foo\bar`)
	}
}

func TestResolveHopLimitExactBoundary(t *testing.T) {
	for _, hops := range []int{SymlinkHopLimit, SymlinkHopLimit + 1} {
		t.Run(fmt.Sprintf("hops_%d", hops), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "target"), []byte("ok"), 0o644); err != nil {
				t.Fatal(err)
			}
			prev := "target"
			for i := 1; i <= hops; i++ {
				name := fmt.Sprintf("l%d", i)
				if err := os.Symlink(prev, filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
				prev = name
			}

			r, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()

			resolved, info, err := r.Resolve(prev)
			if hops <= SymlinkHopLimit {
				if err != nil || info == nil || resolved != "target" {
					t.Fatalf("hops=%d: got (%q, %v, %v), want (target, non-nil, nil)", hops, resolved, info, err)
				}
			} else {
				if err == nil || !IsImageLayoutError(err) {
					t.Fatalf("hops=%d: got (%q, %v), want ErrImageLayout", hops, resolved, err)
				}
			}
		})
	}
}

func TestResolveNonDirectoryIntermediateReturnsImageLayoutError(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "etc/ssl"), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	_, _, err = r.Resolve("etc/ssl/certs/ca-certificates.crt")
	if err == nil || !IsImageLayoutError(err) {
		t.Fatalf("got err=%v, want ErrImageLayout", err)
	}
}

func TestResolveEndingOnDotDotReturnsFileInfo(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a/b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/a/b/..", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	resolved, info, err := r.Resolve("link")
	if err != nil {
		t.Fatalf("Resolve(link): %v", err)
	}
	if resolved != "a" || info == nil || !info.IsDir() {
		t.Fatalf("Resolve(link) = (%q, %v), want (a, dir)", resolved, info)
	}
}

func TestReadRegularFileRejectsFIFODirSymlinkAndOversize(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "big"), []byte("0123456789abcdef"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("big", filepath.Join(dir, "sym")); err != nil {
		t.Fatal(err)
	}

	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	for _, tc := range []struct {
		name     string
		rel      string
		maxBytes int64
	}{
		{"fifo", "pipe", 1024},
		{"directory", "subdir", 1024},
		{"symlink", "sym", 1024},
		{"oversize", "big", 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := r.ReadRegularFile(tc.rel, tc.maxBytes); err == nil || !IsImageLayoutError(err) {
				t.Fatalf("ReadRegularFile(%q) err=%v, want ErrImageLayout", tc.rel, err)
			}
		})
	}
}

func TestWriteFileAtomicAppliesModeIgnoringUmask(t *testing.T) {
	dir := t.TempDir()
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	old := syscall.Umask(0o077)
	defer syscall.Umask(old)

	if err := r.WriteFileAtomic("bundle.crt", "test", []byte("pem"), 0o644); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, "bundle.crt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Fatalf("file mode = %04o, want 0644", got)
	}
}
