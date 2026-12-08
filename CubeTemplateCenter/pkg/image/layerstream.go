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
	"sync/atomic"

	"github.com/containerd/containerd/archive/compression"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/buildstep"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/tcconfig"
	"golang.org/x/sync/errgroup"
)

const (
	whiteoutPrefix = ".wh."
	opaqueMarker   = ".wh..wh..opq"
	// minLayerStreamImageBytes keeps tiny images above mke2fs's minimum ext4 size;
	// the file is sparse and resize2fs -M shrinks it back down.
	minLayerStreamImageBytes = 64 << 20
	// maxLayerStreamScanEntries and maxLayerStreamScanBytes bound pass-1 memory
	// so a pathological compressed layer with millions of entries falls back
	// instead of OOMing TemplateCenter.
	maxLayerStreamScanEntries = 2_000_000
	maxLayerStreamScanBytes   = 256 << 20
	// mke2fs -d keeps only this extended attribute when it reads a tarball.
	keptXattr = "SCHILY.xattr.security.capability"
)

// errLayerStreamUnsupported marks layer content this path cannot reproduce;
// BuildExt4 falls back to the other build paths.
var errLayerStreamUnsupported = errors.New("unsupported by the layer-stream ext4 build")

func layerStreamEnabled() bool {
	v := strings.TrimSpace(os.Getenv(tcconfig.EnvLayerStreamExt4))
	if v == "" {
		return true
	}
	enabled, err := strconv.ParseBool(v)
	return err == nil && enabled
}

var (
	mke2fsVersion = regexp.MustCompile(`mke2fs (\d+)\.(\d+)(?:\.(\d+))?`)
	// mke2fsReadsTar is a var so tests can stub the probe cleanly.
	mke2fsReadsTar = probeMke2fsReadsTar
)

// probeMke2fsReadsTar reports whether mke2fs accepts a tarball for -d, which
// e2fsprogs supports since 1.47.1.
func probeMke2fsReadsTar() bool {
	out, _ := exec.Command("mke2fs", "-V").CombinedOutput()
	return mke2fsVersionReadsTar(string(out))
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
	kindOther entryKind = iota // device, fifo, etc.
	kindReg
	kindDir
	kindSymlink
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

type scanBudget struct {
	maxEntries int64
	maxBytes   int64
	entries    atomic.Int64
	bytes      atomic.Int64
}

func newScanBudget(maxEntries, maxBytes int64) *scanBudget {
	return &scanBudget{maxEntries: maxEntries, maxBytes: maxBytes}
}

func (b *scanBudget) consume(approxBytes int64) error {
	if b == nil {
		return nil
	}
	if b.entries.Add(1) > b.maxEntries || b.bytes.Add(approxBytes) > b.maxBytes {
		return fmt.Errorf("%w: layer metadata exceeds scan budget", errLayerStreamUnsupported)
	}
	return nil
}

// layerPlan is the flattened view of all layers: which layer provides each
// surviving path.
type layerPlan struct {
	owner  map[string]int
	dirHdr map[string]*tar.Header
	// unsupported names the first surviving entry this path cannot reproduce.
	unsupported string
}

func normalizeEntryName(name string) string {
	return strings.TrimPrefix(path.Clean("/"+name), "/")
}

func normalizePathSet(paths []string) map[string]bool {
	set := make(map[string]bool, len(paths))
	for _, p := range paths {
		if n := normalizeEntryName(p); n != "" {
			set[n] = true
		}
	}
	return set
}

func normalizeDirList(dirs []string) []string {
	out := make([]string, 0, len(dirs))
	seen := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		if n := normalizeEntryName(d); n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

func isRegularTypeflag(tf byte) bool {
	return tf == tar.TypeReg || tf == tar.TypeRegA || tf == tar.TypeGNUSparse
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

func scanLayer(r io.Reader, budget *scanBudget) ([]scanEntry, error) {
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
		approxBytes := int64(len(p) + 64)
		switch {
		case base == opaqueMarker:
			e = scanEntry{path: dir, kind: kindOpaque}
		case strings.HasPrefix(base, whiteoutPrefix):
			e = scanEntry{path: path.Join(dir, base[len(whiteoutPrefix):]), kind: kindWhiteout}
		case hdr.Typeflag == tar.TypeDir:
			h := *hdr
			e.kind, e.hdr = kindDir, &h
			approxBytes += 256
		case isRegularTypeflag(hdr.Typeflag):
			e.kind = kindReg
		case hdr.Typeflag == tar.TypeSymlink:
			e.kind = kindSymlink
		case hdr.Typeflag == tar.TypeLink:
			e.kind, e.target = kindLink, normalizeEntryName(hdr.Linkname)
			approxBytes += int64(len(e.target))
		}
		if err := budget.consume(approxBytes); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
}

// resolveLayers walks the layers top-down and assigns each visible path to the
// topmost layer that provides it, honoring whiteouts, opaque directories and
// directories replaced by non-directories.
func resolveLayers(scans [][]scanEntry, heldPaths, heldDirs []string) *layerPlan {
	plan := &layerPlan{owner: map[string]int{}, dirHdr: map[string]*tar.Header{}}
	hold := normalizePathSet(heldPaths)
	mustBeDir := map[string]bool{}
	addAncestors := func(p string) {
		for i := strings.LastIndexByte(p, '/'); i > 0; i = strings.LastIndexByte(p[:i], '/') {
			mustBeDir[p[:i]] = true
		}
	}
	for p := range hold {
		addAncestors(p)
	}
	for _, d := range normalizeDirList(heldDirs) {
		mustBeDir[d] = true
		addAncestors(d)
	}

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
			if owner, claimed := plan.owner[e.path]; claimed {
				if owner == layer && plan.unsupported == "" && !sameDir(plan.dirHdr[e.path], e) {
					plan.unsupported = e.path + ": conflicting duplicate entry in layer"
				}
				continue
			}
			if hidden(e.path, layer) {
				continue
			}
			plan.owner[e.path] = layer
			switch e.kind {
			case kindDir:
				plan.dirHdr[e.path] = e.hdr
			case kindLink:
				links = append(links, e)
				linkLayer[e.path] = layer
			}
			if plan.unsupported == "" {
				switch {
				case e.lossy:
					plan.unsupported = e.path + ": extended attributes other than security.capability"
				case hold[e.path] && e.kind != kindReg:
					// A symlink or hard link on a held path cannot be resolved reliably
					// inside the scratch rootfs without materializing its target tree.
					plan.unsupported = e.path + ": held path is not a regular file"
				case mustBeDir[e.path] && e.kind != kindDir:
					plan.unsupported = e.path + ": ancestor of held path is not a directory"
				}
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
			case kindReg, kindSymlink, kindLink, kindOther:
				if _, ok := nondirAt[e.path]; !ok {
					nondirAt[e.path] = layer
				}
			}
		}
	}
	// Pass 2 emits layers bottom-up, so a hard link whose target survives in
	// the same or a lower layer is already emitted when the link is written.
	// Reject only links whose target disappeared, was replaced by an upper
	// layer, or is held back for the post-export hook.
	for _, l := range links {
		owner, ok := plan.owner[l.target]
		if (!ok || owner > linkLayer[l.path] || hold[l.target]) && plan.unsupported == "" {
			plan.unsupported = l.path + ": hard link to " + l.target + " cannot be resolved in stream"
		}
	}
	return plan
}

// sameDir reports whether e repeats, with the same metadata, the directory
// already recorded as prev; pass 2 emits each directory once.
func sameDir(prev *tar.Header, e scanEntry) bool {
	return prev != nil && e.kind == kindDir && !e.lossy &&
		prev.Mode == e.hdr.Mode && prev.Uid == e.hdr.Uid && prev.Gid == e.hdr.Gid &&
		prev.ModTime.Equal(e.hdr.ModTime) && prev.PAXRecords[keptXattr] == e.hdr.PAXRecords[keptXattr]
}

// flatStream writes the flattened rootfs as one tar stream: every directory is
// emitted before its children, with its final metadata. Held files are written
// to scratch instead, for the post-export hook.
type flatStream struct {
	tw       *tar.Writer
	plan     *layerPlan
	emitted  map[string]bool
	hold     map[string]bool
	holdDirs []string
	held     map[string]*tar.Header
	scratch  string
	buf      []byte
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
		if s.hold[p] {
			if !isRegularTypeflag(hdr.Typeflag) {
				return fmt.Errorf("%w: held path %s has type %c", errLayerStreamUnsupported, p, hdr.Typeflag)
			}
			if err := s.writeHeld(p, tr); err != nil {
				return err
			}
			h := *hdr
			s.held[p] = &h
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
		case tar.TypeGNUSparse, tar.TypeRegA:
			h.Typeflag = tar.TypeReg
		case tar.TypeLink:
			h.Linkname = normalizeEntryName(h.Linkname)
			if !s.emitted[h.Linkname] {
				return fmt.Errorf("%w: hard link %s -> %s", errLayerStreamUnsupported, p, h.Linkname)
			}
			// libarchive honors a non-zero size on header-only entries.
			h.Size = 0
		case tar.TypeSymlink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			h.Size = 0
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

func (s *flatStream) writeHeld(p string, r io.Reader) error {
	full := filepath.Join(s.scratch, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(full, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// runHeldThroughHook adds the held directories the hook looks for to scratch,
// runs the post-export hook there, and emits the result, keeping the original
// ownership and mode of held files.
func (s *flatStream) runHeldThroughHook(ctx context.Context, postExport func(context.Context, string) error) error {
	scratch := s.scratch
	for _, d := range s.holdDirs {
		if s.emitted[d] {
			if err := os.MkdirAll(filepath.Join(scratch, d), 0o755); err != nil {
				return err
			}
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
		var h tar.Header
		if held := s.held[p]; held != nil {
			h = *held
		} else {
			h = tar.Header{Mode: int64(info.Mode().Perm())}
		}
		h.Name, h.Format, h.Mode = p, tar.FormatUnknown, h.Mode&0o7777
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			if h.Linkname, err = os.Readlink(full); err != nil {
				return err
			}
			h.Typeflag, h.Size = tar.TypeSymlink, 0
			return s.tw.WriteHeader(&h)
		case info.Mode().IsRegular():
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
func createExt4FromLayers(ctx context.Context, source *PreparedSource, workDir, ext4Path string, estimatedSizeBytes int64, heldPaths, heldDirs []string, postExport func(context.Context, string) error) error {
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
	budget := newScanBudget(maxLayerStreamScanEntries, maxLayerStreamScanBytes)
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
			select {
			case scanSem <- struct{}{}:
			case <-egCtx.Done():
				return egCtx.Err()
			}
			defer func() { <-scanSem }()
			rc, closeLayer, err := openLayer(fetches[i].path)
			if err != nil {
				return fmt.Errorf("open layer %d: %w", i, err)
			}
			defer closeLayer()
			if scans[i], err = scanLayer(rc, budget); err != nil {
				return fmt.Errorf("scan layer %d: %w", i, err)
			}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return err
	}
	plan := resolveLayers(scans, heldPaths, heldDirs)
	scans = nil
	if plan.unsupported != "" {
		return fmt.Errorf("%w: %s", errLayerStreamUnsupported, plan.unsupported)
	}

	imageSize := layerStreamImageSize(estimatedSizeBytes, len(plan.owner))
	if imageSize > estimatedSizeBytes {
		if err := checkDiskSpace(ctx, filepath.Dir(ext4Path), imageSize); err != nil {
			return fmt.Errorf("%w: %w", errLayerStreamUnsupported, err)
		}
	}
	scratch, err := os.MkdirTemp(workDir, "hook-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	sink, wait, err := startMke2fs(ctx, ext4Path, imageSize)
	if err != nil {
		return err
	}
	stream := &flatStream{
		tw:       tar.NewWriter(sink),
		plan:     plan,
		emitted:  map[string]bool{},
		hold:     normalizePathSet(heldPaths),
		holdDirs: normalizeDirList(heldDirs),
		held:     map[string]*tar.Header{},
		scratch:  scratch,
		buf:      make([]byte, nativeCopyBufferSize),
	}
	// Pass 2: emit the survivors bottom-up, then the hook output.
	streamErr := func() error {
		buildstep.Report(ctx, StepApplyLayers, buildstep.UnitLayers, 0, int64(len(layers)))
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
			buildstep.Report(ctx, StepApplyLayers, buildstep.UnitLayers, int64(i+1), int64(len(layers)))
		}
		if err := stream.runHeldThroughHook(ctx, postExport); err != nil {
			return err
		}
		return stream.tw.Close()
	}()
	if streamErr != nil {
		sink.CloseWithError(streamErr)
		// mke2fs's own error (with its output) usually names the real cause.
		if werr := wait(); werr != nil && !errors.Is(streamErr, werr) {
			streamErr = errors.Join(streamErr, werr)
		}
		return streamErr
	}
	_ = sink.Close()
	if err := wait(); err != nil {
		return err
	}
	return shrinkAndAlign(ctx, ext4Path)
}

// layerStreamImageSize sizes the sparse image with a floor for tiny images and
// enough room so mke2fs's default of one inode per 16 KiB covers every entry
// twice over (leaving headroom for implicit parent directories and hook
// output). Raising -N instead would lower the inode density and keep
// resize2fs -M from shrinking the image.
func layerStreamImageSize(estimatedSizeBytes int64, entries int) int64 {
	return max(minLayerStreamImageBytes, estimatedSizeBytes, int64(entries)*32<<10)
}

// startMke2fs creates the image at sizeBytes and starts mke2fs reading a tar
// stream from the returned pipe; wait returns when mke2fs has finished.
func startMke2fs(ctx context.Context, ext4Path string, sizeBytes int64) (*io.PipeWriter, func() error, error) {
	if err := runCommand(ctx, "", "truncate", "-s", strconv.FormatInt(sizeBytes, 10), ext4Path); err != nil {
		return nil, nil, err
	}
	pr, pw := io.Pipe()
	// Unlike the loop-mount image (-O ^has_journal only), disable flex_bg here
	// so resize2fs -M can drop the unused tail of the generously sized image.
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
