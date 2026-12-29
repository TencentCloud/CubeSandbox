// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

const (
	envdInjectionFileMode = 0o755
	envdInjectionDirMode  = 0o755
	envdSymlinkHopLimit   = 40
)

// ErrEnvdInjectImage marks an envd injection failure caused by the image
// rootfs (symlink on the inject path, unusable parent). Rebuilding the
// same image cannot succeed.
var ErrEnvdInjectImage = errors.New("envd-inject: image rootfs layout")

// IsEnvdInjectImageError reports whether err from InjectEnvdPayloadIntoRootfs
// depends only on the image content.
func IsEnvdInjectImageError(err error) bool {
	return errors.Is(err, ErrEnvdInjectImage)
}

func ShouldInjectEnvdIntoTemplate(req *types.CreateTemplateFromImageReq) bool {
	if req == nil || req.ContainerOverrides == nil || req.ContainerOverrides.Annotations == nil {
		return false
	}
	return req.ContainerOverrides.Annotations[constants.CubeAnnotationsInjectEnvd] == constants.CubeAnnotationsInjectEnvdOptIn
}

type EnvdInjectionPayload struct {
	SHA256 string
	Data   []byte
}

func (p *EnvdInjectionPayload) ReleaseData() {
	if p != nil {
		p.Data = nil
	}
}

func NewEnvdInjectionPayloadFromBytes(data []byte) (*EnvdInjectionPayload, error) {
	if err := validateEnvdPayloadBytes(data); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	return &EnvdInjectionPayload{
		SHA256: hex.EncodeToString(sum[:]),
		Data:   data,
	}, nil
}

func validateEnvdPayloadBytes(data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("envd-inject: uploaded envd must not be empty")
	}
	if len(data) > constants.MaxEnvdPayloadBytes {
		return fmt.Errorf("envd-inject: uploaded envd exceeds 16MiB")
	}
	if len(data) < 4 || data[0] != 0x7f || data[1] != 'E' || data[2] != 'L' || data[3] != 'F' {
		return fmt.Errorf("envd-inject: uploaded envd must be an ELF binary")
	}
	return nil
}

// InjectEnvdPayloadIntoRootfs exports injectEnvdPayloadIntoRootfs so the
// standalone CubeTemplateCenter process can bake envd into the rootfs during
// remote builds (same code path as local mode).
func InjectEnvdPayloadIntoRootfs(ctx context.Context, rootfsDir string, payload *EnvdInjectionPayload) (string, error) {
	return injectEnvdPayloadIntoRootfs(ctx, rootfsDir, payload)
}

func injectEnvdPayloadIntoRootfs(ctx context.Context, rootfsDir string, payload *EnvdInjectionPayload) (string, error) {
	if payload == nil {
		return "", nil
	}
	if rootfsDir == "" {
		return "", fmt.Errorf("envd-inject: rootfsDir is empty")
	}
	root, err := os.OpenRoot(rootfsDir)
	if err != nil {
		return "", fmt.Errorf("envd-inject: open rootfs %q: %w", rootfsDir, err)
	}
	defer root.Close()

	rel := strings.TrimPrefix(constants.CubeEnvdInImagePath, "/")
	parent, leaf := path.Split(rel)
	parent = strings.TrimSuffix(parent, "/")
	resolvedParent, err := ensureGuestDir(root, parent)
	if err != nil {
		return "", err
	}
	dst := leaf
	if resolvedParent != "" {
		dst = resolvedParent + "/" + leaf
	}
	if info, statErr := root.Lstat(dst); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: refusing symlink at %s", ErrEnvdInjectImage, constants.CubeEnvdInImagePath)
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("%w: %s is not a regular file", ErrEnvdInjectImage, constants.CubeEnvdInImagePath)
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return "", fmt.Errorf("envd-inject: stat %q: %w", dst, statErr)
	}

	if err := writeEnvdAtomic(root, dst, payload.Data); err != nil {
		return "", err
	}
	log.G(ctx).Infof("envd-inject: wrote uploaded envd -> rootfs%s sha256=%s", constants.CubeEnvdInImagePath, payload.SHA256)
	return payload.SHA256, nil
}

// ensureGuestDir walks dir inside root, following in-image symlinks in
// guest space, and creates missing directories at the resolved location.
// Absolute symlink targets are rebased at guest /. The returned path is
// symlink-free and relative to root.
func ensureGuestDir(root *os.Root, dir string) (string, error) {
	if dir == "" || dir == "." {
		return "", nil
	}
	guest, err := cleanEnvdGuestRel(dir)
	if err != nil {
		return "", err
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
			cur = append(cur, part)
			p := strings.Join(cur, "/")
			info, statErr := root.Lstat(p)
			if statErr != nil {
				if !errors.Is(statErr, fs.ErrNotExist) {
					return "", fmt.Errorf("envd-inject: stat %q: %w", p, statErr)
				}
				if err := root.Mkdir(p, envdInjectionDirMode); err != nil {
					if !errors.Is(err, fs.ErrExist) {
						return "", fmt.Errorf("envd-inject: mkdir %q: %w", p, err)
					}
					info, statErr = root.Lstat(p)
					if statErr != nil {
						return "", fmt.Errorf("envd-inject: stat %q: %w", p, statErr)
					}
					if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
						return "", fmt.Errorf("%w: %q is not a directory", ErrEnvdInjectImage, p)
					}
				}
				rest := strings.Join(parts[i+1:], "/")
				if rest == "" {
					return p, nil
				}
				guest = p + "/" + rest
				restarted = true
				break
			}
			if info.Mode()&os.ModeSymlink != 0 {
				hops++
				if hops > envdSymlinkHopLimit {
					return "", fmt.Errorf("%w: symlink chain too deep at %q", ErrEnvdInjectImage, dir)
				}
				target, readErr := root.Readlink(p)
				if readErr != nil {
					return "", fmt.Errorf("envd-inject: readlink %q: %w", p, readErr)
				}
				next := applyEnvdSymlink(cur[:len(cur)-1], target)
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
					return "", fmt.Errorf("%w: symlink %q resolved to the rootfs root", ErrEnvdInjectImage, dir)
				}
				restarted = true
				break
			}
			if !info.IsDir() {
				return "", fmt.Errorf("%w: %q is not a directory", ErrEnvdInjectImage, p)
			}
		}
		if !restarted {
			return strings.Join(cur, "/"), nil
		}
	}
}

func writeEnvdAtomic(root *os.Root, dst string, data []byte) error {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("envd-inject: temp name: %w", err)
	}
	tmp := dst + ".envd-inject-" + hex.EncodeToString(rnd[:])
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, envdInjectionFileMode)
	if err != nil {
		return fmt.Errorf("envd-inject: write %q: %w", dst, err)
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("envd-inject: write %q: %w", dst, writeErr)
	}
	if closeErr != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("envd-inject: write %q: %w", dst, closeErr)
	}
	if err := root.Chmod(tmp, envdInjectionFileMode); err != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("envd-inject: chmod %q: %w", dst, err)
	}
	if err := root.Rename(tmp, dst); err != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("envd-inject: write %q: %w", dst, err)
	}
	return nil
}

func cleanEnvdGuestRel(rel string) (string, error) {
	cleaned := path.Clean("/" + strings.TrimPrefix(rel, "/"))
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "" || cleaned == "." {
		return "", fmt.Errorf("%w: path %q resolved to the rootfs root", ErrEnvdInjectImage, rel)
	}
	return cleaned, nil
}

func applyEnvdSymlink(parent []string, target string) string {
	target = strings.ReplaceAll(target, "\\", "/")
	if path.IsAbs(target) {
		guest := strings.TrimPrefix(path.Clean(target), "/")
		if guest == "." {
			return ""
		}
		return guest
	}
	base := strings.Join(parent, "/")
	var guest string
	if base == "" {
		guest = strings.TrimPrefix(path.Clean("/"+target), "/")
	} else {
		guest = strings.TrimPrefix(path.Clean("/"+base+"/"+target), "/")
	}
	if guest == "." {
		return ""
	}
	return guest
}
