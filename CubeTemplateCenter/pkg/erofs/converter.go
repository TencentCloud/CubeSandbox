// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package erofs builds layered EROFS rootfs artifacts: one blob per OCI
// layer, an inject layer holding what CubeTemplateCenter adds to the image,
// and a meta image produced by mkfs.erofs rebuild mode. Every blob is stored
// as independently framed zstd under the object keys pkgs/rootfsmanifest
// defines, and the manifest that lists them is the artifact.
package erofs

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// uuidNamespace derives the filesystem UUID of every blob (UUIDv5) from the
// blob's identity, so the same input always converts to the same bytes.
var uuidNamespace = uuid.NewSHA1(uuid.NameSpaceURL, []byte("https://github.com/TencentCloud/CubeSandbox/rootfs/erofs"))

// Converter runs the pinned mkfs.erofs with the pinned parameters.
type Converter struct {
	bin string
}

// NewConverter locates mkfs.erofs (bin, or mkfs.erofs on PATH when bin is
// empty) and checks that it is the pinned version, so a build never produces
// blobs that do not match its converter id.
func NewConverter(ctx context.Context, bin string) (*Converter, error) {
	bin = strings.TrimSpace(bin)
	if bin == "" {
		bin = rootfsmanifest.ConverterTool
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return nil, fmt.Errorf("find %s: %w", bin, err)
	}
	out, err := exec.CommandContext(ctx, path, "--version").CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("%s --version: %w: %s", path, err, bytes.TrimSpace(out))
	}
	if got := converterVersion(string(out)); got != rootfsmanifest.ConverterVersion {
		return nil, fmt.Errorf("%s is version %q, CubeTemplateCenter converts with mkfs.erofs %s only",
			path, got, rootfsmanifest.ConverterVersion)
	}
	return &Converter{bin: path}, nil
}

// converterVersion extracts "1.9.4" from "mkfs.erofs (erofs-utils) 1.9.4".
func converterVersion(out string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return ""
	}
	return fields[len(fields)-1]
}

// ID returns the converter id the blobs of this converter are named by.
func (c *Converter) ID() string { return rootfsmanifest.ConverterID() }

// Path returns the mkfs.erofs binary the converter runs.
func (c *Converter) Path() string { return c.bin }

// ConvertTar converts one uncompressed tar stream into an EROFS image at out.
// uuidName identifies the input; it seeds the filesystem UUID.
func (c *Converter) ConvertTar(ctx context.Context, tarStream io.Reader, uuidName, out string) error {
	args := append(rootfsmanifest.LayerArgs(), "-U", blobUUID(uuidName), out)
	return c.run(ctx, tarStream, args)
}

// BuildMeta merges blobs (bottom layer first, inject last) into a meta image
// with mkfs.erofs rebuild mode.
func (c *Converter) BuildMeta(ctx context.Context, uuidName, out string, blobs []string) error {
	args := append(rootfsmanifest.MetaArgs(), "-U", blobUUID(uuidName), out)
	return c.run(ctx, nil, append(args, blobs...))
}

func (c *Converter) run(ctx context.Context, stdin io.Reader, args []string) error {
	cmd := exec.CommandContext(ctx, c.bin, args...)
	cmd.Stdin = stdin
	if stdin == nil {
		cmd.Stdin = nil
		devNull, err := os.Open(os.DevNull)
		if err == nil {
			defer devNull.Close()
			cmd.Stdin = devNull
		}
	}
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(output.String())
		if len(msg) > 2048 {
			msg = msg[len(msg)-2048:]
		}
		return fmt.Errorf("mkfs.erofs %s: %w: %s", strings.Join(args, " "), err, msg)
	}
	return nil
}

func blobUUID(name string) string {
	return uuid.NewSHA1(uuidNamespace, []byte(name)).String()
}
