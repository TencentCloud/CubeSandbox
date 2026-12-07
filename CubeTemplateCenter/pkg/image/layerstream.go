// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/containerd/containerd/archive/compression"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/cube_egress_ca"
	"golang.org/x/sync/errgroup"
)

// layerStreamEnv turns off the layer-stream build when set to false.
const layerStreamEnv = "CUBE_TEMPLATE_CENTER_LAYER_STREAM_EXT4_ENABLED"

const (
	whiteoutPrefix = ".wh."
	opaqueMarker   = ".wh..wh..opq"
	// heldFileMaxBytes bounds the files kept in memory for the post-export hook.
	heldFileMaxBytes = 64 << 20
	// mke2fs -d keeps only this extended attribute when it reads a tarball.
	keptXattr = "SCHILY.xattr.security.capability"
)

// errLayerStreamUnsupported marks layer content this path cannot reproduce;
// BuildExt4 falls back to the other build paths.
var errLayerStreamUnsupported = errors.New("unsupported by the layer-stream ext4 build")

func layerStreamEnabled() bool {
	v := strings.TrimSpace(os.Getenv(layerStreamEnv))
	if v == "" {
		return true
	}
	enabled, err := strconv.ParseBool(v)
	return err == nil && enabled
}

var (
	mke2fsTarOnce sync.Once
	mke2fsTarOK   bool
	mke2fsVersion = regexp.MustCompile(`mke2fs (\d+)\.(\d+)(?:\.(\d+))?`)
)

// mke2fsReadsTar reports whether mke2fs accepts a tarball for -d, which
// e2fsprogs supports since 1.47.1.
func mke2fsReadsTar() bool {
	mke2fsTarOnce.Do(func() {
		out, _ := exec.Command("mke2fs", "-V").CombinedOutput()
		mke2fsTarOK = mke2fsVersionReadsTar(string(out))
	})
	return mke2fsTarOK
}

func mke2fsVersionReadsTar(versionOutput string) bool {
	m := mke2fsVersion.FindStringSubmatch(versionOutput)
	if m == nil {
		return false
	}
	v := [3]int{}
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return v[0] > 1 || (v[0] == 1 && (v[1] > 47 || (v[1] == 47 && v[2] >= 1)))
}

type entryKind uint8

const (
	kindOther entryKind = iota // regular file, symlink, device, fifo
	kindDir
	kindLink
	kindWhiteout
	kindOpaque
)

type scanEntry struct {
	path   string
	kind   entryKind
	hdr    *tar.Header // directories only: the metadata to emit
	target string      // hard links only
	// lossy is set when mke2fs -d would drop some of the entry's metadata.
	lossy bool
}

// layerPlan is the flattened view of all layers: which layer provides each
// surviving path.
type layerPlan struct {
	owner  map[string]int
	dirHdr map[string]*tar.Header
	// unsupported names the first surviving entry this path cannot reproduce.
	unsupported string
}

// holdPaths are the files the post-export hook reads or rewrites. They are
// kept out of the stream, run through the hook in a scratch directory, and
// emitted last.
func holdPaths() map[string]bool {
	paths := map[string]bool{"etc/passwd": true, "etc/group": true}
	paths[strings.TrimPrefix(constants.CubeEnvdInImagePath, "/")] = true
	for _, p := range cube_egress_ca.BundleFiles() {
		paths[p] = true
	}
	for _, d := range cube_egress_ca.AnchorDirs() {
		paths[path.Join(d, cube_egress_ca.AnchorFileName)] = true
	}
	return paths
}

func normalizeEntryName(name string) string {
	return strings.TrimPrefix(path.Clean("/"+name), "/")
}

func lossyHeader(hdr *tar.Header) bool {
	for k := range hdr.PAXRecords {
		if k == keptXattr {
			continue
		}
		if strings.HasPrefix(k, "SCHILY.xattr.") || strings.HasPrefix(k, "SCHILY.acl.") || strings.HasPrefix(k, "LIBARCHIVE.xattr.") {
			return true
		}
	}
	return false
}

func scanLayer(r io.Reader) ([]scanEntry, error) {
	tr := tar.NewReader(r)
	var out []scanEntry
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		p := normalizeEntryName(hdr.Name)
		if p == "" {
			continue
		}
		dir, base := path.Split(p)
		dir = strings.TrimSuffix(dir, "/")
		e := scanEntry{path: p, lossy: lossyHeader(hdr)}
		switch {
		case base == opaqueMarker:
			e = scanEntry{path: dir, kind: kindOpaque}
		case strings.HasPrefix(base, whiteoutPrefix):
			e = scanEntry{path: path.Join(dir, base[len(whiteoutPrefix):]), kind: kindWhiteout}
		case hdr.Typeflag == tar.TypeDir:
			h := *hdr
			e.kind, e.hdr = kindDir, &h
		case hdr.Typeflag == tar.TypeLink:
			e.kind, e.target = kindLink, normalizeEntryName(hdr.Linkname)
		}
		out = append(out, e)
	}
}

// resolveLayers walks the layers top-down and assigns each visible path to the
// topmost layer that provides it, honoring whiteouts, opaque directories and
// directories replaced by non-directories.
func resolveLayers(scans [][]scanEntry) *layerPlan {
	plan := &layerPlan{owner: map[string]int{}, dirHdr: map[string]*tar.Header{}}
	whiteoutAt := map[string]int{}
	opaqueAt := map[string]int{}
	nondirAt := map[string]int{}
	hidden := func(p string, layer int) bool {
		for a := p; ; {
			if w, ok := whiteoutAt[a]; ok && w > layer {
				return true
			}
			if a != p {
				if o, ok := opaqueAt[a]; ok && o > layer {
					return true
				}
				if n, ok := nondirAt[a]; ok && n > layer {
					return true
				}
			}
			i := strings.LastIndexByte(a, '/')
			if i < 0 {
				o, ok := opaqueAt[""]
				return ok && o > layer
			}
			a = a[:i]
		}
	}
	var links []scanEntry
	linkLayer := map[string]int{}
	for layer := len(scans) - 1; layer >= 0; layer-- {
		for _, e := range scans[layer] {
			if e.kind == kindWhiteout || e.kind == kindOpaque {
				continue
			}
			if _, claimed := plan.owner[e.path]; claimed || hidden(e.path, layer) {
				continue
			}
			plan.owner[e.path] = layer
			switch {
			case e.kind == kindDir:
				plan.dirHdr[e.path] = e.hdr
			case e.kind == kindLink:
				links = append(links, e)
				linkLayer[e.path] = layer
			}
			if e.lossy && plan.unsupported == "" {
				plan.unsupported = e.path + ": extended attributes other than security.capability"
			}
		}
		for _, e := range scans[layer] {
			switch e.kind {
			case kindWhiteout:
				if _, ok := whiteoutAt[e.path]; !ok {
					whiteoutAt[e.path] = layer
				}
			case kindOpaque:
				if _, ok := opaqueAt[e.path]; !ok {
					opaqueAt[e.path] = layer
				}
			case kindOther, kindLink:
				if plan.owner[e.path] == layer {
					if _, ok := nondirAt[e.path]; !ok {
						nondirAt[e.path] = layer
					}
				}
			}
		}
	}
	// A hard link resolves inside its own layer; when an upper layer replaced
	// the target, the flattened rootfs no longer holds those bytes.
	for _, l := range links {
		if owner, ok := plan.owner[l.target]; (!ok || owner != linkLayer[l.path]) && plan.unsupported == "" {
			plan.unsupported = l.path + ": hard link to " + l.target + " crosses layers"
		}
	}
	return plan
}

type heldEntry struct {
	hdr  *tar.Header
	data []byte
}

// flatStream writes the flattened rootfs as one tar stream: every directory is
// emitted before its children, with its final metadata.
type flatStream struct {
	tw      *tar.Writer
	plan    *layerPlan
	emitted map[string]bool
	hold    map[string]bool
	held    map[string]*heldEntry
	buf     []byte
}

func (s *flatStream) ensureParents(p string) error {
	for i := 0; i < len(p); i++ {
		if p[i] == '/' {
			if err := s.emitDir(p[:i]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *flatStream) emitDir(p string) error {
	if s.emitted[p] {
		return nil
	}
	var h tar.Header
	if dh := s.plan.dirHdr[p]; dh != nil {
		h = *dh
	} else {
		h = tar.Header{Typeflag: tar.TypeDir, Mode: 0o755}
	}
	h.Name, h.Format = p+"/", tar.FormatUnknown
	s.emitted[p] = true
	return s.tw.WriteHeader(&h)
}

func (s *flatStream) copyLayer(layer int, r io.Reader) error {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		p := normalizeEntryName(hdr.Name)
		if p == "" || strings.HasPrefix(path.Base(p), whiteoutPrefix) {
			continue
		}
		if owner, ok := s.plan.owner[p]; !ok || owner != layer {
			continue
		}
		if s.hold[p] && hdr.Typeflag != tar.TypeDir {
			if hdr.Size > heldFileMaxBytes {
				return fmt.Errorf("%w: %s is %d bytes", errLayerStreamUnsupported, p, hdr.Size)
			}
			data, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			h := *hdr
			s.held[p] = &heldEntry{hdr: &h, data: data}
			continue
		}
		if err := s.ensureParents(p); err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeDir {
			if err := s.emitDir(p); err != nil {
				return err
			}
			continue
		}
		h := *hdr
		// mke2fs writes a hard link whose mode carries S_IFREG as an empty file.
		h.Name, h.Format, h.Mode = p, tar.FormatUnknown, h.Mode&0o7777
		switch h.Typeflag {
		case tar.TypeGNUSparse:
			h.Typeflag = tar.TypeReg
		case tar.TypeLink:
			h.Linkname = normalizeEntryName(h.Linkname)
			if !s.emitted[h.Linkname] {
				return fmt.Errorf("%w: hard link %s -> %s", errLayerStreamUnsupported, p, h.Linkname)
			}
		}
		if err := s.tw.WriteHeader(&h); err != nil {
			return err
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := io.CopyBuffer(s.tw, tr, s.buf); err != nil {
				return err
			}
		}
		s.emitted[p] = true
	}
}

// runHeldThroughHook materializes the held files (and the anchor directories
// the hook looks for) under a scratch directory, runs the post-export hook
// there, and emits the result, keeping the original ownership and mode of
// held files.
func (s *flatStream) runHeldThroughHook(ctx context.Context, scratch string, postExport func(context.Context, string) error) error {
	for _, d := range cube_egress_ca.AnchorDirs() {
		if s.emitted[d] {
			if err := os.MkdirAll(filepath.Join(scratch, d), 0o755); err != nil {
				return err
			}
		}
	}
	for p, e := range s.held {
		full := filepath.Join(scratch, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		switch e.hdr.Typeflag {
		case tar.TypeReg:
			if err := os.WriteFile(full, e.data, 0o644); err != nil {
				return err
			}
		case tar.TypeSymlink:
			// Keep absolute targets inside the scratch directory.
			target := e.hdr.Linkname
			if path.IsAbs(target) {
				rel, err := filepath.Rel(filepath.Dir("/"+p), target)
				if err != nil {
					return err
				}
				target = rel
			}
			if err := os.Symlink(target, full); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%w: %s has type %c", errLayerStreamUnsupported, p, e.hdr.Typeflag)
		}
	}
	if postExport != nil {
		if err := postExport(ctx, scratch); err != nil {
			return err
		}
	}
	return filepath.WalkDir(scratch, func(full string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(scratch, full)
		if err != nil || rel == "." {
			return err
		}
		p := filepath.ToSlash(rel)
		if err := s.ensureParents(p); err != nil {
			return err
		}
		if d.IsDir() {
			return s.emitDir(p)
		}
		info, err := os.Lstat(full)
		if err != nil {
			return err
		}
		held := s.held[p]
		var h tar.Header
		if held != nil {
			h = *held.hdr
		} else {
			h = tar.Header{Mode: int64(info.Mode().Perm())}
		}
		h.Name, h.Format = p, tar.FormatUnknown
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			if held == nil || held.hdr.Typeflag != tar.TypeSymlink {
				if h.Linkname, err = os.Readlink(full); err != nil {
					return err
				}
			}
			h.Typeflag, h.Size = tar.TypeSymlink, 0
			return s.tw.WriteHeader(&h)
		case info.Mode().IsRegular():
			if h.Typeflag == tar.TypeSymlink {
				h.Mode = 0o644
			}
			h.Typeflag, h.Size, h.Linkname = tar.TypeReg, info.Size(), ""
			if err := s.tw.WriteHeader(&h); err != nil {
				return err
			}
			f, err := os.Open(full)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.CopyBuffer(s.tw, f, s.buf)
			return err
		default:
			return fmt.Errorf("%w: hook produced %s with mode %v", errLayerStreamUnsupported, p, info.Mode())
		}
	})
}

func openLayer(name string) (io.ReadCloser, func(), error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, nil, err
	}
	rc, err := compression.DecompressStream(bufio.NewReaderSize(f, nativeCopyBufferSize))
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return rc, func() { rc.Close(); f.Close() }, nil
}

// createExt4FromLayers builds the ext4 straight from the layer blobs without a
// rootfs directory, a loop mount or any privilege: the layers are flattened
// into one tar stream that mke2fs -d - writes into the image.
func createExt4FromLayers(ctx context.Context, source *PreparedSource, workDir, ext4Path string, estimatedSizeBytes int64, postExport func(context.Context, string) error) error {
	img, err := nativeImageForSource(ctx, source)
	if err != nil {
		return err
	}
	layers, err := img.Layers()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return err
	}
	prefetchDir, err := os.MkdirTemp(workDir, "prefetch-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(prefetchDir)

	// Pass 1: scan each layer's headers as soon as it is downloaded.
	eg, egCtx := errgroup.WithContext(ctx)
	fetches := startLayerPrefetch(egCtx, eg, source, layers, prefetchDir)
	scans := make([][]scanEntry, len(layers))
	scanSem := make(chan struct{}, runtime.NumCPU())
	for i := range layers {
		eg.Go(func() error {
			select {
			case <-egCtx.Done():
				return egCtx.Err()
			case <-fetches[i].done:
			}
			if fetches[i].err != nil {
				return fetches[i].err
			}
			scanSem <- struct{}{}
			defer func() { <-scanSem }()
			rc, closeLayer, err := openLayer(fetches[i].path)
			if err != nil {
				return fmt.Errorf("open layer %d: %w", i, err)
			}
			defer closeLayer()
			if scans[i], err = scanLayer(rc); err != nil {
				return fmt.Errorf("scan layer %d: %w", i, err)
			}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return err
	}
	plan := resolveLayers(scans)
	scans = nil
	if plan.unsupported != "" {
		return fmt.Errorf("%w: %s", errLayerStreamUnsupported, plan.unsupported)
	}

	sink, wait, err := startMke2fs(ctx, ext4Path, layerStreamImageSize(estimatedSizeBytes, len(plan.owner)))
	if err != nil {
		return err
	}
	stream := &flatStream{
		tw:      tar.NewWriter(sink),
		plan:    plan,
		emitted: map[string]bool{},
		hold:    holdPaths(),
		held:    map[string]*heldEntry{},
		buf:     make([]byte, nativeCopyBufferSize),
	}
	// Pass 2: emit the survivors bottom-up, then the hook output.
	streamErr := func() error {
		for i := range layers {
			rc, closeLayer, err := openLayer(fetches[i].path)
			if err != nil {
				return fmt.Errorf("open layer %d: %w", i, err)
			}
			err = stream.copyLayer(i, rc)
			closeLayer()
			if err != nil {
				return fmt.Errorf("copy layer %d: %w", i, err)
			}
			_ = os.Remove(fetches[i].path)
		}
		scratch, err := os.MkdirTemp(workDir, "hook-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(scratch)
		if err := stream.runHeldThroughHook(ctx, scratch, postExport); err != nil {
			return err
		}
		return stream.tw.Close()
	}()
	if streamErr != nil {
		sink.CloseWithError(streamErr)
		_ = wait()
		return streamErr
	}
	_ = sink.Close()
	if err := wait(); err != nil {
		return err
	}
	return shrinkAndAlign(ctx, ext4Path)
}

// layerStreamImageSize sizes the sparse image so that mke2fs's default of one
// inode per 16 KiB covers every entry twice over, leaving room for implicit
// parent directories and the hook output. Raising -N instead would lower the
// inode density and keep resize2fs -M from shrinking the image.
func layerStreamImageSize(estimatedSizeBytes int64, entries int) int64 {
	return max(estimatedSizeBytes, int64(entries)*32<<10)
}

// startMke2fs creates the image at sizeBytes and starts mke2fs reading a tar
// stream from the returned pipe; wait returns when mke2fs has finished.
func startMke2fs(ctx context.Context, ext4Path string, sizeBytes int64) (*io.PipeWriter, func() error, error) {
	if err := runCommand(ctx, "", "truncate", "-s", strconv.FormatInt(sizeBytes, 10), ext4Path); err != nil {
		return nil, nil, err
	}
	pr, pw := io.Pipe()
	// Same layout as the loop-mount image: without flex_bg, resize2fs -M can
	// drop the unused tail of the generously sized image.
	cmd := exec.CommandContext(ctx, "mke2fs", "-q", "-t", "ext4", "-F", "-b", "4096", "-O", "^has_journal,^flex_bg", "-d", "-", ext4Path)
	cmd.Stdin = pr
	// libarchive converts names through the locale; under "C" it rejects
	// UTF-8 link targets.
	cmd.Env = append(os.Environ(), "LC_ALL=C.UTF-8")
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		if err != nil {
			err = fmt.Errorf("mke2fs -d -: %w: %s", err, strings.TrimSpace(output.String()))
		}
		pr.CloseWithError(err)
		done <- err
	}()
	return pw, func() error { return <-done }, nil
}
