// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/guestfs"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

const (
	envdInjectionFileMode = 0o755
	envdInjectionDirMode  = 0o755
)

// ErrEnvdInjectImage marks an envd injection failure caused by the image rootfs
// layout (leaf symlink or non-regular file at the inject path, non-directory
// parent component, symlink loop, or path resolving to /). Rebuilding the same
// image cannot succeed.
var ErrEnvdInjectImage = errors.New("envd-inject: image rootfs layout")

// IsEnvdInjectImageError reports whether err from InjectEnvdPayloadIntoRootfs
// depends only on the image content.
func IsEnvdInjectImageError(err error) bool {
	return errors.Is(err, ErrEnvdInjectImage) || guestfs.IsImageLayoutError(err)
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

func wrapEnvdImageErr(op string, err error) error {
	if guestfs.IsImageLayoutError(err) {
		return fmt.Errorf("%w: %s: %w", ErrEnvdInjectImage, op, err)
	}
	return fmt.Errorf("envd-inject: %s: %w", op, err)
}

func injectEnvdPayloadIntoRootfs(ctx context.Context, rootfsDir string, payload *EnvdInjectionPayload) (string, error) {
	if payload == nil {
		return "", nil
	}
	if rootfsDir == "" {
		return "", fmt.Errorf("envd-inject: rootfsDir is empty")
	}
	root, err := guestfs.Open(rootfsDir)
	if err != nil {
		return "", fmt.Errorf("envd-inject: open rootfs %q: %w", rootfsDir, err)
	}
	defer root.Close()

	rel := strings.TrimPrefix(constants.CubeEnvdInImagePath, "/")
	parent, leaf := path.Split(rel)
	parent = strings.TrimSuffix(parent, "/")

	resolvedParent := ""
	if parent != "" {
		var parentInfo fs.FileInfo
		resolvedParent, parentInfo, err = root.Resolve(parent)
		if err != nil {
			return "", wrapEnvdImageErr("resolve parent", err)
		}
		if parentInfo != nil && !parentInfo.IsDir() {
			return "", fmt.Errorf("%w: %q is not a directory", ErrEnvdInjectImage, resolvedParent)
		}
		if parentInfo == nil {
			if err := root.MkdirAll(resolvedParent, envdInjectionDirMode); err != nil {
				return "", wrapEnvdImageErr(fmt.Sprintf("mkdir %q", resolvedParent), err)
			}
		}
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
		return "", wrapEnvdImageErr(fmt.Sprintf("stat %q", dst), statErr)
	}

	if err := root.WriteFileAtomic(dst, "envd-inject", payload.Data, envdInjectionFileMode); err != nil {
		return "", wrapEnvdImageErr(fmt.Sprintf("write %q", dst), err)
	}
	log.G(ctx).Infof("envd-inject: wrote uploaded envd -> rootfs%s sha256=%s", constants.CubeEnvdInImagePath, payload.SHA256)
	return payload.SHA256, nil
}
