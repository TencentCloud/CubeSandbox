// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofs

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

// InjectSpec describes what CubeTemplateCenter adds to an image rootfs (the
// envd binary, the CubeEgress CA). The inject layer holds exactly the paths
// Apply creates or changes, so it can sit on top of the image layers.
//
// Apply does not run on the whole image but on a partial rootfs: the merged
// content of Paths and their ancestor directories (with the image's
// metadata). Symbolic links in it are rewritten so they resolve inside that
// partial rootfs; a link whose target lies outside Paths therefore dangles
// there while it resolves to real content in the image, and a hard link to a
// file outside Paths has no content there at all. Probe guards against that
// for the paths Apply uses: when resolving one of them through the image
// meets such a link, the build fails instead of producing a rootfs that
// differs from what Apply would have made of the whole image. Capturing link
// targets as well would lift this limit, but it changes what a layer capture
// holds and therefore needs a rootfsmanifest.ProcessingVersion bump; it is
// left for later.
type InjectSpec struct {
	// Paths are the rootfs paths ("etc/ssl", "usr/local/bin/envd", ...) Apply
	// may read or write. Their content in the merged image, including
	// everything below a directory, is materialized for Apply.
	Paths []string
	// Probe lists every path (file or directory, each under one of Paths)
	// Apply reads or writes. Resolving it through the merged image, at every
	// level, must not follow a symbolic link out of Paths nor reach a hard
	// link to a file outside them.
	Probe []string
	// Apply mutates dir, the partial rootfs described above. Nil means
	// nothing is injected.
	Apply func(ctx context.Context, dir string) error
}

// ErrInjectLinkOutside fails a build whose injected paths reach, through a
// symbolic or hard link, content outside the captured paths: the partial
// rootfs the inject layer is computed on does not hold that content, so the
// injection cannot be done safely there.
var ErrInjectLinkOutside = errors.New("layered EROFS cannot inject into this image safely")

// maxProbeLinks bounds the symbolic links followed while resolving one probe
// path, like the kernel's limit, so a link loop cannot hang the build.
const maxProbeLinks = 40

// maxCapturedFileBytes bounds one captured file; trust stores are a few MiB.
const maxCapturedFileBytes = 64 << 20

// injectEntry is one rootfs entry as seen in a layer tar.
type injectEntry struct {
	hdr  tar.Header
	data []byte
	// contentOutside marks a hard link whose target is not under the
	// captured paths: the image has content at this path, but the partial
	// rootfs cannot hold it. Only the merged view sets it.
	contentOutside bool
}

// layerChanges is what one layer does to the paths an InjectSpec cares
// about. Whiteouts only affect lower layers, so they are applied before the
// layer's own entries.
type layerChanges struct {
	whiteouts []string // removed paths (with everything below)
	opaques   []string // directories whose lower content is hidden
	entries   []injectEntry
}

// injectCapture filters layer tars down to what an InjectSpec needs.
type injectCapture struct {
	paths []string
}

func newInjectCapture(spec InjectSpec) *injectCapture {
	c := &injectCapture{}
	for _, p := range spec.Paths {
		if p = cleanRootfsPath(p); p != "" {
			c.paths = append(c.paths, p)
		}
	}
	return c
}

// cleanRootfsPath turns a tar or spec name into a slash-separated path
// relative to the rootfs root; "" is the root itself.
func cleanRootfsPath(name string) string {
	p := path.Clean("/" + strings.ReplaceAll(name, "\\", "/"))
	return strings.TrimPrefix(p, "/")
}

func isUnder(p, dir string) bool {
	return dir == "" || p == dir || strings.HasPrefix(p, dir+"/")
}

// captured reports whether the content of p is needed (p is, or is below,
// a spec path); ancestor reports whether p is above a spec path.
func (c *injectCapture) captured(p string) bool {
	return slices.ContainsFunc(c.paths, func(s string) bool { return isUnder(p, s) })
}

func (c *injectCapture) ancestor(p string) bool {
	return slices.ContainsFunc(c.paths, func(s string) bool { return p != s && isUnder(s, p) })
}

// capture reads one uncompressed layer tar to its end.
func (c *injectCapture) capture(r io.Reader) (*layerChanges, error) {
	ch := &layerChanges{}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return ch, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read layer tar: %w", err)
		}
		p := cleanRootfsPath(hdr.Name)
		if p == "" {
			continue
		}
		dir, base := path.Split(p)
		dir = strings.TrimSuffix(dir, "/")
		if base == ".wh..wh..opq" {
			ch.opaques = append(ch.opaques, dir)
			continue
		}
		if strings.HasPrefix(base, ".wh.") {
			ch.whiteouts = append(ch.whiteouts, path.Join(dir, strings.TrimPrefix(base, ".wh.")))
			continue
		}
		// Every directory is kept (metadata only) so ancestors of injected
		// paths can be written with their image metadata.
		if hdr.Typeflag != tar.TypeDir && !c.captured(p) && !c.ancestor(p) {
			continue
		}
		e := injectEntry{hdr: *hdr}
		e.hdr.Name = p
		if hdr.Typeflag == tar.TypeLink {
			e.hdr.Linkname = cleanRootfsPath(hdr.Linkname)
		}
		if (hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA) && c.captured(p) {
			if hdr.Size > maxCapturedFileBytes {
				return nil, fmt.Errorf("layer file %s is %d bytes, larger than the %d bytes an injected path may hold",
					p, hdr.Size, maxCapturedFileBytes)
			}
			if e.data, err = io.ReadAll(tr); err != nil {
				return nil, fmt.Errorf("read layer file %s: %w", p, err)
			}
			if e.data == nil {
				e.data = []byte{}
			}
		}
		ch.entries = append(ch.entries, e)
	}
}

// mergedView is the union of layer changes, bottom layer first.
type mergedView map[string]*injectEntry

func (v mergedView) removeTree(p string, keepRoot bool) {
	for k := range v {
		if isUnder(k, p) && (!keepRoot || k != p) {
			delete(v, k)
		}
	}
}

func (v mergedView) apply(ch *layerChanges) {
	for _, p := range ch.whiteouts {
		v.removeTree(p, false)
	}
	for _, p := range ch.opaques {
		v.removeTree(p, true)
	}
	for i := range ch.entries {
		e := ch.entries[i]
		p := e.hdr.Name
		if old, ok := v[p]; ok && old.hdr.Typeflag == tar.TypeDir && e.hdr.Typeflag != tar.TypeDir {
			v.removeTree(p, false)
		}
		if e.hdr.Typeflag == tar.TypeLink {
			// A hard link only matters for its content here. Content the
			// capture does not hold is outside the captured paths: the
			// entry stays, unmaterialized, so a probe can tell it from a
			// path the image does not have.
			target, ok := v[e.hdr.Linkname]
			if !ok || target.data == nil || target.contentOutside {
				e.contentOutside = true
				v[p] = &e
				continue
			}
			e.hdr.Typeflag = tar.TypeReg
			e.hdr.Size = int64(len(target.data))
			e.hdr.Linkname = ""
			e.data = target.data
		}
		v[p] = &e
	}
}

// BuildInjectTar computes the inject layer as an uncompressed tar: it merges
// layers (uncompressed layer tars, bottom first) into a partial rootfs under
// workDir, runs spec.Apply on it, and archives every path Apply created or
// changed plus their ancestor directories. Ancestors keep their image
// metadata; created or rewritten entries are owned by root unless a file was
// rewritten in place, and carry a zero mtime, so the result only depends on
// the image and on what Apply writes.
func BuildInjectTar(ctx context.Context, spec InjectSpec, layers []io.Reader, workDir string) ([]byte, error) {
	c := newInjectCapture(spec)
	changes := make([]*layerChanges, 0, len(layers))
	for i, r := range layers {
		ch, err := c.capture(r)
		if err != nil {
			return nil, fmt.Errorf("layer %d: %w", i, err)
		}
		changes = append(changes, ch)
	}
	return buildInjectTar(ctx, spec, c, changes, workDir)
}

func buildInjectTar(ctx context.Context, spec InjectSpec, c *injectCapture, changes []*layerChanges, workDir string) ([]byte, error) {
	view := mergedView{}
	for _, ch := range changes {
		view.apply(ch)
	}
	if err := view.checkProbes(c, spec.Probe); err != nil {
		return nil, err
	}
	root, err := os.MkdirTemp(workDir, "inject-view-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	if err := view.materialize(root, c); err != nil {
		return nil, fmt.Errorf("materialize inject view: %w", err)
	}
	before, err := snapshotTree(root)
	if err != nil {
		return nil, err
	}
	if spec.Apply != nil {
		if err := spec.Apply(ctx, root); err != nil {
			return nil, fmt.Errorf("apply inject content: %w", err)
		}
	}
	after, err := snapshotTree(root)
	if err != nil {
		return nil, err
	}
	var changed []string
	for p, st := range after {
		if old, ok := before[p]; !ok || !old.sameContent(st) {
			changed = append(changed, p)
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			return nil, fmt.Errorf("inject content removed %s; the inject layer can only add or replace paths", p)
		}
	}
	return writeInjectTar(root, view, before, after, changed)
}

// checkProbes resolves every probe path through the merged image and fails
// with ErrInjectLinkOutside when, at any level, a symbolic link on the way
// leads outside the captured paths, or the path is a hard link to a file
// outside them: there the partial rootfs Apply runs on holds nothing, while
// the image holds real content. Links elsewhere (for example the
// per-certificate links of a Debian trust store) are not followed and do not
// matter.
func (v mergedView) checkProbes(c *injectCapture, probes []string) error {
	for _, probe := range probes {
		p := cleanRootfsPath(probe)
		if p == "" || !c.captured(p) {
			return fmt.Errorf("inject probe %q is not under the inject paths %v", probe, c.paths)
		}
		if err := v.resolveProbe(c, p); err != nil {
			return err
		}
	}
	return nil
}

// injectLinkOutsideHelp is the advice every ErrInjectLinkOutside carries;
// the fix belongs in the image.
const injectLinkOutsideHelp = "the image's trust store or another injected path reaches outside the paths a layered EROFS " +
	"build can inject into safely. Change the image so these paths are regular files and directories, or links that " +
	"stay within them"

// resolveProbe walks p from the root one level at a time and follows every
// symbolic link the image has on the way, the way the guest would.
func (v mergedView) resolveProbe(c *injectCapture, p string) error {
	parts := strings.Split(p, "/")
	cur := ""
	for i, followed := 0, 0; i < len(parts); {
		next := path.Join(cur, parts[i])
		e, ok := v[next]
		if ok && e.contentOutside {
			return fmt.Errorf("%w: /%s is a hard link to /%s, outside the injected paths %v; %s",
				ErrInjectLinkOutside, next, e.hdr.Linkname, c.paths, injectLinkOutsideHelp)
		}
		if !ok || e.hdr.Typeflag != tar.TypeSymlink {
			cur = next
			i++
			continue
		}
		if followed++; followed > maxProbeLinks {
			return fmt.Errorf("%w: resolving /%s follows more than %d symbolic links", ErrInjectLinkOutside, p, maxProbeLinks)
		}
		target := linkTargetPath(next, e.hdr.Linkname)
		if !c.captured(target) {
			return fmt.Errorf("%w: /%s links to %s, outside the injected paths %v; %s",
				ErrInjectLinkOutside, next, e.hdr.Linkname, c.paths, injectLinkOutsideHelp)
		}
		// Continue from the link target, which is resolved from the root
		// again: its own ancestors may be links too.
		parts = append(strings.Split(target, "/"), parts[i+1:]...)
		cur, i = "", 0
	}
	return nil
}

// linkTargetPath returns the rootfs path the symbolic link at p points to:
// absolute targets start at the rootfs root, relative ones at p's directory,
// and ".." never climbs above the root.
//
// ".." is cleaned lexically, before any link on the way is followed. The
// kernel resolves "a/.." by first following "a", so when "a" is itself a
// symbolic link to another directory the two can disagree; such a target is
// then judged by where it points lexically.
func linkTargetPath(p, target string) string {
	if strings.HasPrefix(target, "/") {
		return cleanRootfsPath(target)
	}
	return cleanRootfsPath(path.Dir(p) + "/" + target)
}

// materialize writes the entries Apply needs: captured paths, ancestors of
// spec paths, and the directories on the way to them. Symlinks are rewritten
// to resolve inside root.
func (v mergedView) materialize(root string, c *injectCapture) error {
	paths := make([]string, 0, len(v))
	for p, e := range v {
		if c.captured(p) || c.ancestor(p) || (e.hdr.Typeflag == tar.TypeDir && slices.ContainsFunc(c.paths, func(s string) bool { return isUnder(s, p) })) {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	for _, p := range paths {
		e := v[p]
		dst := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		switch e.hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if e.data == nil {
				continue
			}
			if err := os.WriteFile(dst, e.data, fs.FileMode(e.hdr.Mode).Perm()|0o200); err != nil {
				return err
			}
			if err := os.Chmod(dst, fs.FileMode(e.hdr.Mode).Perm()); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := os.Symlink(containedLinkTarget(p, e.hdr.Linkname), dst); err != nil {
				return err
			}
		}
	}
	return nil
}

// containedLinkTarget rewrites the target of the symlink at p so that it
// resolves the way it would inside the guest: absolute targets are relative
// to the rootfs root, and ".." never climbs above it.
func containedLinkTarget(p, target string) string {
	parent := path.Dir(p)
	if parent == "." {
		parent = ""
	}
	var resolved string
	if strings.HasPrefix(target, "/") {
		resolved = cleanRootfsPath(target)
	} else {
		resolved = cleanRootfsPath(parent + "/" + target)
	}
	from := "/" + parent
	rel, err := filepath.Rel(from, "/"+resolved)
	if err != nil {
		return resolved
	}
	return filepath.ToSlash(rel)
}

type treeEntry struct {
	mode  fs.FileMode
	link  string
	sha   [32]byte
	inode uint64
}

func (a treeEntry) sameContent(b treeEntry) bool {
	return a.mode.Type() == b.mode.Type() && a.mode.Perm() == b.mode.Perm() && a.link == b.link && a.sha == b.sha
}

func snapshotTree(root string) (map[string]treeEntry, error) {
	out := map[string]treeEntry{}
	err := filepath.WalkDir(root, func(full string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, full)
		if err != nil || rel == "." {
			return err
		}
		info, err := os.Lstat(full)
		if err != nil {
			return err
		}
		e := treeEntry{mode: info.Mode()}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			e.inode = uint64(st.Ino)
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			if e.link, err = os.Readlink(full); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			data, err := os.ReadFile(full)
			if err != nil {
				return err
			}
			e.sha = sha256.Sum256(data)
		}
		out[filepath.ToSlash(rel)] = e
		return nil
	})
	return out, err
}

func writeInjectTar(root string, view mergedView, before, after map[string]treeEntry, changed []string) ([]byte, error) {
	emit := map[string]bool{}
	for _, p := range changed {
		emit[p] = true
		for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
			emit[dir] = true
		}
	}
	paths := make([]string, 0, len(emit))
	for p := range emit {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	isChanged := map[string]bool{}
	for _, p := range changed {
		isChanged[p] = true
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, p := range paths {
		st := after[p]
		hdr := &tar.Header{Name: p, Format: tar.FormatPAX, ModTime: time.Unix(0, 0)}
		image, inImage := view[p]
		switch {
		case !isChanged[p] && inImage && image.hdr.Typeflag == tar.TypeDir:
			// Unchanged ancestor: keep the image's directory metadata.
			hdr.Typeflag = tar.TypeDir
			hdr.Mode = image.hdr.Mode
			hdr.Uid, hdr.Gid = image.hdr.Uid, image.hdr.Gid
			hdr.Uname, hdr.Gname = image.hdr.Uname, image.hdr.Gname
			hdr.ModTime = image.hdr.ModTime.Truncate(time.Second)
			hdr.PAXRecords = xattrRecords(image.hdr.PAXRecords)
		case st.mode.IsDir():
			hdr.Typeflag = tar.TypeDir
			hdr.Mode = int64(st.mode.Perm())
		case st.mode&fs.ModeSymlink != 0:
			hdr.Typeflag = tar.TypeSymlink
			hdr.Linkname = st.link
		case st.mode.IsRegular():
			data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(p)))
			if err != nil {
				return nil, err
			}
			hdr.Typeflag = tar.TypeReg
			hdr.Mode = int64(st.mode.Perm())
			hdr.Size = int64(len(data))
			if old, ok := before[p]; ok && old.inode == st.inode && inImage {
				// Rewritten in place: the file keeps its owner.
				hdr.Uid, hdr.Gid = image.hdr.Uid, image.hdr.Gid
				hdr.Uname, hdr.Gname = image.hdr.Uname, image.hdr.Gname
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return nil, err
			}
			if _, err := tw.Write(data); err != nil {
				return nil, err
			}
			continue
		default:
			return nil, fmt.Errorf("inject content created %s with unsupported type %s", p, st.mode.Type())
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// xattrRecords keeps only the extended attributes of a PAX header.
func xattrRecords(records map[string]string) map[string]string {
	var out map[string]string
	for k, v := range records {
		if strings.HasPrefix(k, "SCHILY.xattr.") {
			if out == nil {
				out = map[string]string{}
			}
			out[k] = v
		}
	}
	return out
}
