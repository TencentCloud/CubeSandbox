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
	"sync/atomic"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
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
	// maxLayerStreamScanEntries and maxLayerStreamScanBytes cap entry count and a
	// rough metadata estimate so pathological layers fall back instead of OOMing.
	maxLayerStreamScanEntries = 2_000_000
	maxLayerStreamScanBytes   = 256 << 20
	// We rely on mke2fs -d - preserving only security.capability;
	// TestLayerStreamMke2fsParity pins this assumption.
	keptXattr = "SCHILY.xattr.security.capability"
)

// errLayerStreamUnsupported marks layer content this path cannot reproduce;
// BuildExt4 falls back to the other build paths.
var errLayerStreamUnsupported = errors.New("unsupported by the layer-stream ext4 build")

// errLayerStreamDiskSpace marks genuine disk-space exhaustion detected after
// pass-1 sizing; BuildExt4 aborts instead of falling back to a path that needs
// even more disk space.
var errLayerStreamDiskSpace = errors.New("insufficient disk space for layer-stream ext4 build")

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
	mke2fsReadsTar     = probeMke2fsReadsTar
	mke2fsReadsTarOnce sync.Once
	mke2fsReadsTarOK   bool
)

// probeMke2fsReadsTar reports whether mke2fs accepts a tarball for -d (requires
// e2fsprogs >= 1.47.1 built with libarchive). The result is cached for the
// lifetime of the process after a real smoke test with a minimal empty tar.
func probeMke2fsReadsTar() bool {
	mke2fsReadsTarOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		out, _ := exec.CommandContext(ctx, "mke2fs", "-V").CombinedOutput()
		if !mke2fsVersionReadsTar(string(out)) {
			return
		}
		mke2fsReadsTarOK = smokeTestMke2fsReadsTar(ctx)
		if !mke2fsReadsTarOK {
			log.G(ctx).Warnf("mke2fs reports >= 1.47.1 but failed -d - tar smoke test; layer-stream ext4 build disabled")
		}
	})
	return mke2fsReadsTarOK
}

func smokeTestMke2fsReadsTar(ctx context.Context) bool {
	f, err := os.CreateTemp("", "mke2fs-tar-probe-*.ext4")
	if err != nil {
		return false
	}
	probePath := f.Name()
	defer os.Remove(probePath)
	if err := f.Truncate(2 << 20); err != nil {
		_ = f.Close()
		return false
	}
	_ = f.Close()
	cmd := exec.CommandContext(ctx, "mke2fs", "-q", "-t", "ext4", "-F", "-b", "4096", "-O", "^has_journal,^flex_bg", "-d", "-", probePath)
	// Two 512-byte zero blocks form a valid empty tar archive.
	cmd.Stdin = bytes.NewReader(make([]byte, 1024))
	return cmd.Run() == nil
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
	hdr    *tar.Header // directories only: slimmed metadata to emit
	target string      // hard links (normalized) and symlinks (raw linkname)
	size   int64       // regular files only: uncompressed byte size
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
	owner         map[string]int
	dirHdr        map[string]*tar.Header
	effectiveHold map[string]bool
	dataBytes     int64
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

// slimDirHeader copies only the directory metadata fields that mke2fs -d -
// uses, dropping arbitrary PAXRecords so pathological layers cannot bypass
// scanBudget with oversized extended headers.
func slimDirHeader(hdr *tar.Header) (*tar.Header, int64) {
	h := &tar.Header{
		Typeflag:   tar.TypeDir,
		Mode:       hdr.Mode,
		Uid:        hdr.Uid,
		Gid:        hdr.Gid,
		Uname:      hdr.Uname,
		Gname:      hdr.Gname,
		ModTime:    hdr.ModTime,
		AccessTime: hdr.AccessTime,
		ChangeTime: hdr.ChangeTime,
	}
	extra := int64(256 + len(hdr.Uname) + len(hdr.Gname))
	if capVal, ok := hdr.PAXRecords[keptXattr]; ok {
		h.PAXRecords = map[string]string{keptXattr: capVal}
		extra += int64(len(keptXattr) + len(capVal) + 64)
	}
	return h, extra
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
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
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
			h, extra := slimDirHeader(hdr)
			e.kind, e.hdr = kindDir, h
			approxBytes += extra
		case isRegularTypeflag(hdr.Typeflag):
			e.kind = kindReg
			if hdr.Size > 0 {
				e.size = hdr.Size
			}
		case hdr.Typeflag == tar.TypeSymlink:
			e.kind, e.target = kindSymlink, hdr.Linkname
			approxBytes += int64(len(e.target))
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

// resolveInImage resolves p inside the image root by following symlinks in
// symlinks (up to 16 hops). It reports the canonical root-relative path,
// whether any symlink component was traversed, and whether resolution succeeded
// without hitting a symlink loop.
func resolveInImage(p string, symlinks map[string]string) (resolved string, traversed bool, ok bool) {
	const maxSymlinkHops = 16
	parts := strings.Split(p, "/")
	var cur []string
	hops := 0
	for len(parts) > 0 {
		comp := parts[0]
		parts = parts[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if len(cur) > 0 {
				cur = cur[:len(cur)-1]
			}
			continue
		}
		cur = append(cur, comp)
		joined := strings.Join(cur, "/")
		target, isSym := symlinks[joined]
		if !isSym {
			continue
		}
		traversed = true
		hops++
		if hops > maxSymlinkHops {
			return "", true, false
		}
		var next string
		if strings.HasPrefix(target, "/") {
			next = normalizeEntryName(target)
		} else {
			parent := ""
			if len(cur) > 1 {
				parent = strings.Join(cur[:len(cur)-1], "/")
			}
			next = normalizeEntryName(path.Join(parent, target))
		}
		cur = nil
		if next != "" {
			parts = append(strings.Split(next, "/"), parts...)
		}
	}
	return strings.Join(cur, "/"), traversed, true
}

// resolveLayers walks the layers top-down and assigns each visible path to the
// topmost layer that provides it, honoring whiteouts, opaque directories and
// directories replaced by non-directories.
func resolveLayers(scans [][]scanEntry, heldPaths, heldDirs []string) *layerPlan {
	plan := &layerPlan{
		owner:         map[string]int{},
		dirHdr:        map[string]*tar.Header{},
		effectiveHold: map[string]bool{},
	}
	hold := normalizePathSet(heldPaths)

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
	survivingKind := map[string]entryKind{}
	symlinks := map[string]string{}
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
			survivingKind[e.path] = e.kind
			switch e.kind {
			case kindDir:
				plan.dirHdr[e.path] = e.hdr
				plan.dataBytes += 4096
			case kindReg:
				// Round up to ext4 4 KiB blocks so file-dense layers with tiny
				// files do not underestimate real disk allocation.
				if e.size > 0 {
					plan.dataBytes += ((e.size + 4095) / 4096) * 4096
				}
			case kindSymlink:
				symlinks[e.path] = e.target
			case kindLink:
				links = append(links, e)
				linkLayer[e.path] = layer
			}
			if plan.unsupported == "" && e.lossy {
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
			case kindReg, kindSymlink, kindLink, kindOther:
				if _, ok := nondirAt[e.path]; !ok {
					nondirAt[e.path] = layer
				}
			}
		}
	}

	// Reject any surviving entry whose ancestor is a surviving non-directory
	// (e.g. usrmerge symlink `bin -> usr/bin` paired with `bin/foo` in another
	// layer, or same-layer child + symlink). mke2fs -d - either fails or
	// silently drops the child instead of following symlinks like archive.Apply.
	if plan.unsupported == "" {
		for p := range plan.owner {
			for i := strings.LastIndexByte(p, '/'); i > 0; i = strings.LastIndexByte(p[:i], '/') {
				a := p[:i]
				if k, ok := survivingKind[a]; ok && k != kindDir {
					plan.unsupported = a + ": ancestor is not a directory"
					break
				}
			}
			if plan.unsupported != "" {
				break
			}
		}
	}

	// Validate held paths and held dirs against the resolved image tree.
	// A held path that traverses a symlink (e.g. RHEL/TencentOS CA bundle
	// symlinks `/etc/pki/tls/certs/ca-bundle.crt` and `/etc/ssl/certs/...`
	// pointing to `/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem`) is
	// supported when its canonical target is itself a surviving held regular
	// file: the symlink streams normally while the hook updates the target.
	if plan.unsupported == "" {
		checkAncestorsDir := func(p string) {
			for i := strings.LastIndexByte(p, '/'); i > 0; i = strings.LastIndexByte(p[:i], '/') {
				a := p[:i]
				if k, ok := survivingKind[a]; ok && k != kindDir {
					plan.unsupported = a + ": ancestor of held path is not a directory"
					return
				}
			}
		}
		for p := range hold {
			resolved, traversed, ok := resolveInImage(p, symlinks)
			if traversed {
				if ok && hold[resolved] && survivingKind[resolved] == kindReg {
					continue
				}
				plan.unsupported = p + ": held path resolves through symlink"
				break
			}
			if k, exists := survivingKind[p]; exists && k != kindReg {
				plan.unsupported = p + ": held path is not a regular file"
				break
			}
			checkAncestorsDir(p)
			if plan.unsupported != "" {
				break
			}
			plan.effectiveHold[p] = true
		}
		for _, d := range normalizeDirList(heldDirs) {
			if plan.unsupported != "" {
				break
			}
			if k, exists := survivingKind[d]; exists && k != kindDir {
				plan.unsupported = d + ": held directory is not a directory"
				break
			}
			checkAncestorsDir(d)
		}
	}

	// Pass 2 emits layers bottom-up, so a hard link whose target survives in
	// the same or a lower layer is already emitted when the link is written.
	// Reject only links whose target disappeared, was replaced by an upper
	// layer, or is held back for the post-export hook.
	for _, l := range links {
		owner, ok := plan.owner[l.target]
		if (!ok || owner > linkLayer[l.path] || plan.effectiveHold[l.target]) && plan.unsupported == "" {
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
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		p := normalizeEntryName(hdr.Name)
		if p == "" || strings.HasPrefix(path.Base(p), whiteoutPrefix) {
			continue
		}
		if owner, ok := s.plan.owner[p]; !ok || owner != layer {
			continue
		}
		if s.hold[p] {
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
		if s.emitted[p] && s.held[p] == nil {
			return fmt.Errorf("%w: hook output %s conflicts with streamed entry", errLayerStreamUnsupported, p)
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
		// Symlink and default branches are defensive for future hooks.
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
	storeDir := filepath.Dir(ext4Path)
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		return err
	}
	// Keep prefetched blobs under storeDir (covered by checkDiskSpace and
	// MarkArtifactBuildInProgress) and attach to source so a pass-1 fallback
	// to StreamRegistryToDir reuses them without re-downloading.
	prefetchDir := source.prefetchedDir
	if prefetchDir == "" {
		prefetchDir, err = os.MkdirTemp(storeDir, "layerstream-prefetch-*")
		if err != nil {
			return err
		}
		source.prefetchedDir = prefetchDir
	}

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
			rc, _, closeLayer, err := openLayerWithBuf(fetches[i].path, nil)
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

	allocatedBytes := layerStreamAllocatedBytes(plan.dataBytes, len(plan.owner))
	if allocatedBytes > estimatedSizeBytes {
		if err := checkDiskSpace(ctx, storeDir, allocatedBytes); err != nil {
			return fmt.Errorf("%w: %w", errLayerStreamDiskSpace, err)
		}
	}
	imageSize := layerStreamImageSize(plan.dataBytes, len(plan.owner))
	scratch, err := os.MkdirTemp(workDir, "hook-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	buildstep.Report(ctx, StepMkfs, "", 0, 0)
	sink, wait, err := startMke2fs(ctx, ext4Path, imageSize)
	if err != nil {
		return err
	}
	stream := &flatStream{
		tw:       tar.NewWriter(sink),
		plan:     plan,
		emitted:  map[string]bool{},
		hold:     plan.effectiveHold,
		holdDirs: normalizeDirList(heldDirs),
		held:     map[string]*tar.Header{},
		scratch:  scratch,
		buf:      make([]byte, nativeCopyBufferSize),
	}
	// Pass 2: emit the survivors bottom-up, then the hook output.
	streamErr := func() error {
		buildstep.Report(ctx, StepApplyLayers, buildstep.UnitLayers, 0, int64(len(layers)))
		var br *bufio.Reader
		for i := range layers {
			var rc io.ReadCloser
			var closeLayer func()
			rc, br, closeLayer, err = openLayerWithBuf(fetches[i].path, br)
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
	_ = os.RemoveAll(prefetchDir)
	source.prefetchedDir = ""
	return shrinkAndAlign(ctx, ext4Path)
}

// layerStreamAllocatedBytes estimates actual on-disk bytes needed by the ext4
// image (surviving regular file data + inode/metadata overhead), separate from
// the sparse apparent size passed to truncate.
func layerStreamAllocatedBytes(dataBytes int64, entries int) int64 {
	overhead := dataBytes/10 + int64(entries)*512 + (64 << 20)
	return dataBytes + overhead
}

// layerStreamImageSize sizes the sparse image from pass-1 block-rounded data
// bytes (with a 64 MiB floor for tiny images) and entries*32KiB so the default
// 16 KiB/inode ratio leaves two inodes per entry while still letting
// resize2fs -M reclaim the tail (-N would block shrinking).
func layerStreamImageSize(dataBytes int64, entries int) int64 {
	dataSized := dataBytes + dataBytes/5 + minLayerStreamImageBytes
	return max(dataSized, int64(entries)*32<<10)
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
