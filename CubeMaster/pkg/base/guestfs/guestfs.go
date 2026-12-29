// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package guestfs provides confined guest-space filesystem operations over an
// unpacked image rootfs directory. It resolves symlinks in guest space
// (rebasing absolute targets at guest /, clamping ".." at /, up to
// SymlinkHopLimit hops) and performs every underlying I/O through os.Root so a
// malicious image cannot read or overwrite build-host files.
package guestfs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"
)

// SymlinkHopLimit matches Linux SYMLOOP_MAX.
const SymlinkHopLimit = 40

// ErrImageLayout marks a failure caused by the image rootfs layout itself
// (symlink loop, non-directory path component, non-regular target file,
// oversized file, or path resolving to /). Retrying the same image through
// another export path cannot succeed.
var ErrImageLayout = errors.New("guestfs: image rootfs layout")

// IsImageLayoutError reports whether err was caused by the image rootfs layout
// rather than a transient host I/O failure.
func IsImageLayoutError(err error) bool {
	return errors.Is(err, ErrImageLayout)
}

func wrapPathErr(op, p string, err error) error {
	if errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.EISDIR) ||
		errors.Is(err, syscall.ELOOP) ||
		errors.Is(err, syscall.ENAMETOOLONG) {
		return fmt.Errorf("%w: %s %q: %w", ErrImageLayout, op, p, err)
	}
	return err
}

// Root confines every filesystem operation to a single unpacked rootfs.
type Root struct {
	root *os.Root
}

// Open opens rootfsDir as a confined guest rootfs.
func Open(rootfsDir string) (*Root, error) {
	root, err := os.OpenRoot(rootfsDir)
	if err != nil {
		return nil, fmt.Errorf("guestfs: open rootfs %q: %w", rootfsDir, err)
	}
	return &Root{root: root}, nil
}

// Close closes the underlying os.Root handle.
func (r *Root) Close() error {
	return r.root.Close()
}

// Lstat stats rel inside the rootfs without following a trailing symlink.
func (r *Root) Lstat(rel string) (fs.FileInfo, error) {
	info, err := r.root.Lstat(rel)
	if err != nil {
		return nil, wrapPathErr("stat", rel, err)
	}
	return info, nil
}

// MkdirAll creates rel and any missing parents inside the rootfs.
func (r *Root) MkdirAll(rel string, perm os.FileMode) error {
	if rel == "" || rel == "." {
		return nil
	}
	if err := r.root.MkdirAll(rel, perm); err != nil {
		return wrapPathErr("mkdir", rel, err)
	}
	return nil
}

// Resolve walks rel inside the rootfs, resolving symlinks in guest space
// (absolute targets rebased at guest /, ".." clamped at /, up to SymlinkHopLimit
// hops) with Linux symlink-before-".." semantics. It returns a symlink-free
// rootfs-relative path and the target's FileInfo. When a component does not
// exist, info is nil and resolved is the symlink-free path where a later create
// should land.
func (r *Root) Resolve(rel string) (resolved string, info fs.FileInfo, err error) {
	queue := strings.Split(rel, "/")
	cur := make([]string, 0, len(queue))
	var lastInfo fs.FileInfo
	hops := 0

	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if len(cur) > 0 {
				cur = cur[:len(cur)-1]
			}
			lastInfo = nil
			continue
		}
		cur = append(cur, comp)
		p := strings.Join(cur, "/")
		fi, statErr := r.root.Lstat(p)
		if statErr != nil {
			if errors.Is(statErr, fs.ErrNotExist) {
				tail := make([]string, 0, len(queue))
				for _, q := range queue {
					if q == "" || q == "." {
						continue
					}
					if q == ".." {
						return "", nil, fmt.Errorf("%w: missing path %q traverses '..'", ErrImageLayout, rel)
					}
					tail = append(tail, q)
				}
				if len(tail) > 0 {
					p = p + "/" + strings.Join(tail, "/")
				}
				return p, nil, nil
			}
			return "", nil, wrapPathErr("stat", p, statErr)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > SymlinkHopLimit {
				return "", nil, fmt.Errorf("%w: symlink chain too deep at %q (limit %d hops)", ErrImageLayout, rel, SymlinkHopLimit)
			}
			target, readErr := r.root.Readlink(p)
			if readErr != nil {
				return "", nil, wrapPathErr("readlink", p, readErr)
			}
			if strings.HasPrefix(target, "/") {
				cur = cur[:0]
			} else {
				cur = cur[:len(cur)-1]
			}
			lastInfo = nil
			queue = append(strings.Split(target, "/"), queue...)
			continue
		}
		if len(queue) > 0 && !fi.IsDir() {
			return "", nil, fmt.Errorf("%w: %q is not a directory", ErrImageLayout, p)
		}
		lastInfo = fi
	}

	if len(cur) == 0 {
		return "", nil, fmt.Errorf("%w: path %q resolved to the rootfs root", ErrImageLayout, rel)
	}
	p := strings.Join(cur, "/")
	if lastInfo == nil {
		fi, statErr := r.root.Lstat(p)
		if statErr != nil {
			if errors.Is(statErr, fs.ErrNotExist) {
				return p, nil, nil
			}
			return "", nil, wrapPathErr("stat", p, statErr)
		}
		lastInfo = fi
	}
	return p, lastInfo, nil
}

// ReadRegularFile reads a regular file at rel (which must already be
// symlink-free) without blocking on FIFOs or opening device nodes. Non-regular
// files and files exceeding maxBytes (when maxBytes > 0) return ErrImageLayout.
func (r *Root) ReadRegularFile(rel string, maxBytes int64) ([]byte, error) {
	info, err := r.root.Lstat(rel)
	if err != nil {
		return nil, wrapPathErr("stat", rel, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %q is not a regular file (mode %s)", ErrImageLayout, rel, info.Mode().Type())
	}
	f, err := r.root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, wrapPathErr("open", rel, err)
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !finfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %q is not a regular file (mode %s)", ErrImageLayout, rel, finfo.Mode().Type())
	}
	if maxBytes > 0 {
		data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > maxBytes {
			return nil, fmt.Errorf("%w: %q exceeds maximum size %d bytes", ErrImageLayout, rel, maxBytes)
		}
		return data, nil
	}
	return io.ReadAll(f)
}

// WriteFileAtomic writes data to rel via a random-named sibling temp file
// created with O_CREATE|O_EXCL, applies perm on the open file descriptor
// (immune to umask), and atomically renames it into place. The parent directory
// must already exist.
func (r *Root) WriteFileAtomic(rel, tmpTag string, data []byte, perm os.FileMode) error {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	if tmpTag == "" {
		tmpTag = "tmp"
	}
	tmp := rel + "." + tmpTag + "-" + hex.EncodeToString(rnd[:])
	f, err := r.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return wrapPathErr("create temp for", rel, err)
	}
	_, writeErr := f.Write(data)
	var chmodErr error
	if writeErr == nil {
		chmodErr = f.Chmod(perm)
	}
	closeErr := f.Close()
	if err := errors.Join(writeErr, chmodErr, closeErr); err != nil {
		_ = r.root.Remove(tmp)
		return err
	}
	if err := r.root.Rename(tmp, rel); err != nil {
		_ = r.root.Remove(tmp)
		return wrapPathErr("rename", rel, err)
	}
	return nil
}
