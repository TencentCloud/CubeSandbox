// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube_egress_ca

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
)

// symlinkHopLimit matches Linux SYMLOOP_MAX. A longer chain is rejected
// instead of being walked forever.
const symlinkHopLimit = 40

// errImageLayout marks a bake failure caused by the image rootfs itself
// (symlink loop, path that cannot be resolved inside the guest). Retrying
// the same image through another export path cannot succeed.
var errImageLayout = errors.New("cube_egress_ca: image rootfs layout")

// IsImageError reports whether err from Bake is caused by the image
// content rather than a host I/O failure.
func IsImageError(err error) bool {
	return errors.Is(err, errImageLayout)
}

// bakeFS confines every CA bake read and write to one rootfs directory.
// Guest symlink resolution happens first so absolute in-image links
// (Android /etc -> /system/etc, RHEL CA bundle links) stay compatible;
// the subsequent I/O goes through os.Root so a resolution bug still
// cannot touch the build host.
type bakeFS struct {
	root *os.Root
}

func openBakeFS(rootfsDir string) (*bakeFS, error) {
	root, err := os.OpenRoot(rootfsDir)
	if err != nil {
		return nil, fmt.Errorf("cube_egress_ca: open rootfs %q: %w", rootfsDir, err)
	}
	return &bakeFS{root: root}, nil
}

func (b *bakeFS) Close() error {
	if b == nil || b.root == nil {
		return nil
	}
	return b.root.Close()
}

// resolve maps a rootfs-relative guest path onto a symlink-free relative
// path inside the same rootfs. Absolute symlink targets are interpreted
// in guest space and rebased at guest /. ".." is clamped at /. A missing
// component keeps missing semantics and returns the guest-visible path
// where a later create should land.
func (b *bakeFS) resolve(rel string) (resolved string, missing bool, err error) {
	guest, err := cleanGuestRel(rel)
	if err != nil {
		return "", false, err
	}
	hops := 0
	for {
		parts := strings.Split(guest, "/")
		cur := make([]string, 0, len(parts))
		restarted := false
		for i, part := range parts {
			if part == "" || part == "." {
				continue
			}
			if part == ".." {
				if len(cur) > 0 {
					cur = cur[:len(cur)-1]
				}
				continue
			}
			cur = append(cur, part)
			p := strings.Join(cur, "/")
			info, statErr := b.root.Lstat(p)
			if statErr != nil {
				if errors.Is(statErr, fs.ErrNotExist) {
					rest := strings.Join(parts[i+1:], "/")
					if rest != "" {
						p = p + "/" + rest
					}
					return p, true, nil
				}
				return "", false, statErr
			}
			if info.Mode()&os.ModeSymlink == 0 {
				continue
			}
			hops++
			if hops > symlinkHopLimit {
				return "", false, fmt.Errorf("%w: symlink chain too deep at %q (limit %d hops)", errImageLayout, rel, symlinkHopLimit)
			}
			target, readErr := b.root.Readlink(p)
			if readErr != nil {
				return "", false, readErr
			}
			next, nextErr := applySymlink(cur[:len(cur)-1], target)
			if nextErr != nil {
				return "", false, nextErr
			}
			rest := strings.Join(parts[i+1:], "/")
			if rest != "" {
				if next == "" {
					guest = rest
				} else {
					guest = next + "/" + rest
				}
			} else {
				guest = next
			}
			if guest == "" {
				return "", false, fmt.Errorf("%w: symlink %q resolved to the rootfs root", errImageLayout, rel)
			}
			restarted = true
			break
		}
		if !restarted {
			if len(cur) == 0 {
				return "", false, fmt.Errorf("%w: path %q resolved to the rootfs root", errImageLayout, rel)
			}
			return strings.Join(cur, "/"), false, nil
		}
	}
}

func cleanGuestRel(rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", fmt.Errorf("%w: empty path", errImageLayout)
	}
	cleaned := path.Clean("/" + strings.TrimPrefix(rel, "/"))
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "" || cleaned == "." {
		return "", fmt.Errorf("%w: path %q resolved to the rootfs root", errImageLayout, rel)
	}
	return cleaned, nil
}

func applySymlink(parent []string, target string) (string, error) {
	target = strings.ReplaceAll(target, "\\", "/")
	var guest string
	if path.IsAbs(target) {
		guest = strings.TrimPrefix(path.Clean(target), "/")
	} else {
		base := strings.Join(parent, "/")
		if base == "" {
			guest = strings.TrimPrefix(path.Clean("/"+target), "/")
		} else {
			guest = strings.TrimPrefix(path.Clean("/"+base+"/"+target), "/")
		}
	}
	if guest == "." {
		guest = ""
	}
	return guest, nil
}

func (b *bakeFS) readFile(rel string) ([]byte, error) {
	return b.root.ReadFile(rel)
}

func (b *bakeFS) stat(rel string) (fs.FileInfo, error) {
	return b.root.Stat(rel)
}

func (b *bakeFS) mkdirAll(rel string) error {
	if rel == "" || rel == "." {
		return nil
	}
	return b.root.MkdirAll(rel, 0o755)
}

// writeAtomic writes data to rel using an unpredictable sibling temp
// file and rename, both confined to the rootfs. The temp name is random
// so an image cannot plant a predictable <path>.cube-egress-tmp symlink.
func (b *bakeFS) writeAtomic(rel string, data []byte, perm os.FileMode) error {
	dir := path.Dir(rel)
	if dir != "." {
		if err := b.mkdirAll(dir); err != nil {
			return err
		}
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := rel + ".cube-egress-" + hex.EncodeToString(rnd[:])
	f, err := b.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		_ = b.root.Remove(tmp)
		return writeErr
	}
	if closeErr != nil {
		_ = b.root.Remove(tmp)
		return closeErr
	}
	if err := b.root.Rename(tmp, rel); err != nil {
		_ = b.root.Remove(tmp)
		return err
	}
	return nil
}
