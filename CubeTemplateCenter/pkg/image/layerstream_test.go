// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/tcconfig"
)

type tarEntry struct {
	name     string
	typ      byte
	mode     int64
	uid      int
	body     string
	linkname string
	xattr    map[string]string
	size     int64 // overrides len(body) in the header
}

func buildLayer(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, Uid: e.uid, Size: int64(len(e.body)), Linkname: e.linkname}
		if e.size != 0 {
			h.Size = e.size
		}
		if e.typ == tar.TypeChar {
			h.Devmajor, h.Devminor = 1, 3
		}
		for k, v := range e.xattr {
			if h.PAXRecords == nil {
				h.PAXRecords = map[string]string{}
			}
			h.PAXRecords["SCHILY.xattr."+k] = v
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestFlattenLayersStream(t *testing.T) {
	heldPaths := []string{"etc/passwd", "usr/local/bin/envd"}
	layers := [][]byte{
		buildLayer(t,
			tarEntry{name: "usr/bin/tool", typ: tar.TypeReg, mode: 0o755, body: "v1"},
			tarEntry{name: "usr/", typ: tar.TypeDir, mode: 0o700},
			tarEntry{name: "usr/bin/", typ: tar.TypeDir, mode: 0o755},
			tarEntry{name: "gone/a", typ: tar.TypeReg, mode: 0o644, body: "a"},
			tarEntry{name: "opq/old", typ: tar.TypeReg, mode: 0o644, body: "old"},
			tarEntry{name: "dir2file/x", typ: tar.TypeReg, mode: 0o644, body: "x"},
			tarEntry{name: "etc/passwd", typ: tar.TypeReg, mode: 0o644, body: "root:x:0:0::/root:/bin/sh\n"},
			tarEntry{name: "lib/base", typ: tar.TypeReg, mode: 0o644, body: "base"},
		),
		buildLayer(t,
			tarEntry{name: "usr/", typ: tar.TypeDir, mode: 0o755, uid: 7},
			tarEntry{name: "usr/bin/tool", typ: tar.TypeReg, mode: 0o4755, uid: 1234, body: "v2", xattr: map[string]string{"security.capability": "cap"}},
			tarEntry{name: "usr/bin/hard", typ: tar.TypeLink, mode: 0o100755, linkname: "usr/bin/tool", size: 5},
			tarEntry{name: "lib/base-hard", typ: tar.TypeLink, mode: 0o100644, linkname: "lib/base"},
			tarEntry{name: "usr/bin/sym", typ: tar.TypeSymlink, linkname: "tool"},
			tarEntry{name: "dev/null2", typ: tar.TypeChar, mode: 0o644},
			tarEntry{name: ".wh.gone", typ: tar.TypeReg},
			tarEntry{name: "opq/.wh..wh..opq", typ: tar.TypeReg},
			tarEntry{name: "opq/new", typ: tar.TypeReg, mode: 0o644, body: "new"},
		),
		buildLayer(t,
			tarEntry{name: "dir2file", typ: tar.TypeReg, mode: 0o600, body: "now a file"},
		),
	}
	var out bytes.Buffer
	plan := planFor(t, heldPaths, nil, layers...)
	if plan.unsupported != "" {
		t.Fatalf("unexpected unsupported plan: %q", plan.unsupported)
	}
	s := flattenLayers(t, &out, plan, heldPaths, nil, layers)
	hook := func(_ context.Context, dir string) error {
		if _, err := os.Stat(filepath.Join(dir, "etc/passwd")); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Join(dir, "usr/local/bin"), 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "usr/local/bin/envd"), []byte("envd"), 0o755)
	}
	if err := s.runHeldThroughHook(context.Background(), hook); err != nil {
		t.Fatal(err)
	}
	if err := s.tw.Close(); err != nil {
		t.Fatal(err)
	}

	got := map[string]*tar.Header{}
	bodies := map[string]string{}
	seen := map[string]bool{}
	tr := tar.NewReader(&out)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		name := strings.TrimSuffix(h.Name, "/")
		if got[name] != nil {
			t.Fatalf("%s emitted twice", name)
		}
		if i := strings.LastIndexByte(name, '/'); i > 0 && !seen[name[:i]] {
			t.Fatalf("%s emitted before its parent", name)
		}
		seen[name] = true
		got[name] = h
		b, _ := io.ReadAll(tr)
		bodies[name] = string(b)
	}

	for _, absent := range []string{"gone", "gone/a", "opq/old", "dir2file/x", "opq/.wh..wh..opq", ".wh.gone"} {
		if got[absent] != nil {
			t.Errorf("%s should not be in the flattened rootfs", absent)
		}
	}
	if h := got["usr"]; h == nil || h.Mode != 0o755 || h.Uid != 7 {
		t.Errorf("usr should carry the top layer's metadata: %+v", h)
	}
	if h := got["usr/bin/tool"]; h == nil || bodies["usr/bin/tool"] != "v2" || h.Mode != 0o4755 || h.Uid != 1234 ||
		h.PAXRecords["SCHILY.xattr.security.capability"] != "cap" {
		t.Errorf("usr/bin/tool = %+v body %q", h, bodies["usr/bin/tool"])
	}
	if h := got["usr/bin/hard"]; h == nil || h.Typeflag != tar.TypeLink || h.Linkname != "usr/bin/tool" || h.Mode != 0o755 || h.Size != 0 {
		t.Errorf("hard link = %+v", h)
	}
	if h := got["lib/base-hard"]; h == nil || h.Typeflag != tar.TypeLink || h.Linkname != "lib/base" || h.Mode != 0o644 {
		t.Errorf("lower-layer hard link = %+v", h)
	}
	if h := got["dev/null2"]; h == nil || h.Typeflag != tar.TypeChar || h.Devmajor != 1 || h.Devminor != 3 {
		t.Errorf("device = %+v", h)
	}
	if h := got["dir2file"]; h == nil || h.Typeflag != tar.TypeReg || bodies["dir2file"] != "now a file" {
		t.Errorf("dir2file = %+v", h)
	}
	if bodies["opq/new"] != "new" || bodies["usr/local/bin/envd"] != "envd" || got["etc/passwd"] == nil {
		t.Errorf("opq/new=%q envd=%q passwd=%v", bodies["opq/new"], bodies["usr/local/bin/envd"], got["etc/passwd"] != nil)
	}
}

func planFor(t *testing.T, heldPaths, heldDirs []string, layers ...[]byte) *layerPlan {
	t.Helper()
	scans := make([][]scanEntry, len(layers))
	for i, l := range layers {
		var err error
		if scans[i], err = scanLayer(bytes.NewReader(l), nil); err != nil {
			t.Fatal(err)
		}
	}
	return resolveLayers(scans, heldPaths, heldDirs)
}

func flattenLayers(t *testing.T, w io.Writer, plan *layerPlan, heldPaths, heldDirs []string, layers [][]byte) *flatStream {
	t.Helper()
	s := &flatStream{
		tw:       tar.NewWriter(w),
		plan:     plan,
		emitted:  map[string]bool{},
		hold:     normalizePathSet(heldPaths),
		holdDirs: normalizeDirList(heldDirs),
		held:     map[string]*tar.Header{},
		scratch:  t.TempDir(),
		buf:      make([]byte, 4096),
	}
	for i, l := range layers {
		if err := s.copyLayer(i, bytes.NewReader(l)); err != nil {
			t.Fatalf("layer %d: %v", i, err)
		}
	}
	return s
}

func requireLayerStreamMke2fs(t *testing.T) {
	t.Helper()
	if !mke2fsReadsTar() {
		if os.Getenv("CUBE_REQUIRE_LAYER_STREAM_TESTS") == "1" {
			t.Fatal("CUBE_REQUIRE_LAYER_STREAM_TESTS=1 but mke2fs older than 1.47.1 cannot read a tarball")
		}
		t.Skip("mke2fs older than 1.47.1 cannot read a tarball")
	}
	requireExt4Tools(t)
	if _, err := exec.LookPath("debugfs"); err != nil {
		if os.Getenv("CUBE_REQUIRE_LAYER_STREAM_TESTS") == "1" {
			t.Fatalf("debugfs not found in PATH: %v", err)
		}
		t.Skip("debugfs not found in PATH")
	}
}

func TestResolveLayersRootOpaque(t *testing.T) {
	lower := buildLayer(t,
		tarEntry{name: "old", typ: tar.TypeReg, mode: 0o644},
		tarEntry{name: "d/old", typ: tar.TypeReg, mode: 0o644},
	)
	upper := buildLayer(t,
		tarEntry{name: ".wh..wh..opq", typ: tar.TypeReg},
		tarEntry{name: "d/new", typ: tar.TypeReg, mode: 0o644},
	)
	p := planFor(t, nil, nil, lower, upper)
	for _, hidden := range []string{"old", "d/old"} {
		if _, ok := p.owner[hidden]; ok {
			t.Errorf("%s is below a root opaque marker and must not survive", hidden)
		}
	}
	if p.owner["d/new"] != 1 {
		t.Errorf("d/new must survive: %v", p.owner)
	}
}

func TestResolveLayersEdgeCases(t *testing.T) {
	// 3-layer dir -> file -> dir must not resurrect lower-layer children.
	p := planFor(t, nil, nil,
		buildLayer(t, tarEntry{name: "d/", typ: tar.TypeDir, mode: 0o755}, tarEntry{name: "d/old", typ: tar.TypeReg, mode: 0o644}),
		buildLayer(t, tarEntry{name: "d", typ: tar.TypeReg, mode: 0o644}),
		buildLayer(t, tarEntry{name: "d/", typ: tar.TypeDir, mode: 0o755}, tarEntry{name: "d/new", typ: tar.TypeReg, mode: 0o644}),
	)
	if _, ok := p.owner["d/old"]; ok || p.owner["d/new"] != 2 || p.owner["d"] != 2 {
		t.Fatalf("dir->file->dir plan = %v", p.owner)
	}
	sameDirTwice := buildLayer(t, tarEntry{name: "d/", typ: tar.TypeDir, mode: 0o755}, tarEntry{name: "d/", typ: tar.TypeDir, mode: 0o755})
	if p := planFor(t, nil, nil, sameDirTwice); p.unsupported != "" {
		t.Fatalf("identical repeated directory must stay supported: %q", p.unsupported)
	}

	heldPaths := []string{"etc/passwd", "etc/ssl/certs/ca-certificates.crt"}
	heldDirs := []string{"usr/local/share/ca-certificates"}
	for _, tc := range []struct {
		name    string
		entries []tarEntry
		want    string
	}{
		{
			name:    "duplicate in layer",
			entries: []tarEntry{{name: "etc/a", typ: tar.TypeReg, mode: 0o644}, {name: "etc/a", typ: tar.TypeReg, mode: 0o644}},
			want:    "duplicate",
		},
		{
			name:    "conflicting duplicate dir",
			entries: []tarEntry{{name: "d/", typ: tar.TypeDir, mode: 0o755}, {name: "d/", typ: tar.TypeDir, mode: 0o700}},
			want:    "duplicate",
		},
		{
			name: "lossy duplicate dir",
			entries: []tarEntry{
				{name: "d/", typ: tar.TypeDir, mode: 0o755},
				{name: "d/", typ: tar.TypeDir, mode: 0o755, xattr: map[string]string{"security.selinux": "l"}},
			},
			want: "duplicate",
		},
		{
			name: "capability duplicate dir",
			entries: []tarEntry{
				{name: "d/", typ: tar.TypeDir, mode: 0o755},
				{name: "d/", typ: tar.TypeDir, mode: 0o755, xattr: map[string]string{"security.capability": "c"}},
			},
			want: "duplicate",
		},
		{
			name:    "held symlink",
			entries: []tarEntry{{name: "etc/passwd", typ: tar.TypeSymlink, linkname: "../usr/lib/passwd"}},
			want:    "etc/passwd",
		},
		{
			name: "held hard link",
			entries: []tarEntry{
				{name: "etc/passwd.real", typ: tar.TypeReg, mode: 0o644},
				{name: "etc/passwd", typ: tar.TypeLink, linkname: "etc/passwd.real"},
			},
			want: "etc/passwd",
		},
		{
			name:    "symlink ancestor of held path",
			entries: []tarEntry{{name: "etc/ssl/certs", typ: tar.TypeSymlink, linkname: "/etc/pki/ca-trust"}},
			want:    "etc/ssl/certs",
		},
		{
			name:    "symlink held dir",
			entries: []tarEntry{{name: "usr/local/share/ca-certificates", typ: tar.TypeSymlink, linkname: "/etc/ca"}},
			want:    "usr/local/share/ca-certificates",
		},
		{
			name: "hard link targeting held path",
			entries: []tarEntry{
				{name: "etc/passwd", typ: tar.TypeReg, mode: 0o644},
				{name: "etc/passwd.bak", typ: tar.TypeLink, linkname: "etc/passwd"},
			},
			want: "etc/passwd.bak",
		},
	} {
		if p := planFor(t, heldPaths, heldDirs, buildLayer(t, tc.entries...)); !strings.Contains(p.unsupported, tc.want) {
			t.Errorf("%s: unsupported=%q, want %q", tc.name, p.unsupported, tc.want)
		}
	}
}

func TestLayerStreamGuards(t *testing.T) {
	// Env toggle.
	for val, want := range map[string]bool{"": true, "true": true, "false": false, "0": false, "invalid": false} {
		t.Setenv(tcconfig.EnvLayerStreamExt4, val)
		if got := layerStreamEnabled(); got != want {
			t.Errorf("layerStreamEnabled(%q) = %v, want %v", val, got, want)
		}
	}
	// Pass-1 scan budget.
	layer := buildLayer(t,
		tarEntry{name: "a", typ: tar.TypeReg, mode: 0o644},
		tarEntry{name: "b", typ: tar.TypeReg, mode: 0o644},
		tarEntry{name: "c", typ: tar.TypeReg, mode: 0o644},
	)
	if _, err := scanLayer(bytes.NewReader(layer), newScanBudget(2, 1<<20)); !errors.Is(err, errLayerStreamUnsupported) {
		t.Fatalf("entry cap err = %v, want errLayerStreamUnsupported", err)
	}
	if _, err := scanLayer(bytes.NewReader(layer), newScanBudget(100, 100)); !errors.Is(err, errLayerStreamUnsupported) {
		t.Fatalf("byte cap err = %v, want errLayerStreamUnsupported", err)
	}
	// Image size floor & inode headroom.
	if got := layerStreamImageSize(1024, 5); got != minLayerStreamImageBytes {
		t.Fatalf("floor = %d, want %d", got, minLayerStreamImageBytes)
	}
	if got := layerStreamImageSize(64<<20, 40000); got != 40000*32<<10 {
		t.Fatalf("inode sizing = %d, want %d", got, 40000*32<<10)
	}
}

func buildStreamExt4(t *testing.T, img string, est int64, heldPaths []string, hook func(context.Context, string) error, layers ...[]byte) {
	t.Helper()
	ctx := context.Background()
	plan := planFor(t, heldPaths, nil, layers...)
	if plan.unsupported != "" {
		t.Fatalf("unexpected unsupported plan: %q", plan.unsupported)
	}
	sink, wait, err := startMke2fs(ctx, img, layerStreamImageSize(est, len(plan.owner)))
	if err != nil {
		t.Fatal(err)
	}
	s := flattenLayers(t, sink, plan, heldPaths, nil, layers)
	if hook != nil {
		if err := s.runHeldThroughHook(ctx, hook); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.tw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = sink.Close()
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	if err := shrinkAndAlign(ctx, img); err != nil {
		t.Fatal(err)
	}
}

func debugfsOut(img, req string) string {
	out, _ := exec.Command("debugfs", "-R", req, img).CombinedOutput()
	return string(out)
}

// TestLayerStreamMke2fs feeds the flattened stream into a real mke2fs -d -.
func TestLayerStreamMke2fs(t *testing.T) {
	requireLayerStreamMke2fs(t)
	entries := []tarEntry{
		{name: ".wh..wh..opq", typ: tar.TypeReg},
		{name: "bin/tool", typ: tar.TypeReg, mode: 0o100755, body: "tool"},
		{name: "bin/hard", typ: tar.TypeLink, mode: 0o100755, linkname: "bin/tool"},
	}
	// 64 MiB alone would hold about 16k inodes.
	for i := range 40000 {
		entries = append(entries, tarEntry{name: fmt.Sprintf("many/%02d/%05d", i/1000, i), typ: tar.TypeReg, mode: 0o644})
	}
	img := filepath.Join(t.TempDir(), "rootfs.ext4")
	buildStreamExt4(t, img, 64<<20, nil, nil,
		buildLayer(t, tarEntry{name: "lower", typ: tar.TypeReg, mode: 0o644, body: "lower"}),
		buildLayer(t, entries...),
	)
	if out := debugfsOut(img, "stat bin/hard"); !strings.Contains(out, "Links: 2") || !strings.Contains(out, "Size: 4") {
		t.Errorf("bin/hard must be a hard link to bin/tool:\n%s", out)
	}
	if out := debugfsOut(img, "cat bin/hard"); !strings.Contains(out, "tool") {
		t.Errorf("bin/hard content:\n%s", out)
	}
	if out := debugfsOut(img, "stat lower"); !strings.Contains(out, "not found") {
		t.Errorf("lower is below a root opaque marker:\n%s", out)
	}
	if out := debugfsOut(img, "stat many/39/39999"); !strings.Contains(out, "Type: regular") {
		t.Errorf("many/39/39999:\n%s", out)
	}
}

// TestLayerStreamMke2fsParity compares layer-stream ext4 output against
// createExt4Image (mkfs.ext4 -d) and asserts security.capability preservation.
func TestLayerStreamMke2fsParity(t *testing.T) {
	requireLayerStreamMke2fs(t)
	capNetRaw := "\x01\x00\x00\x02\x00\x20\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"
	heldPaths := []string{"etc/passwd", "usr/local/bin/envd"}
	hook := func(_ context.Context, dir string) error {
		if err := os.MkdirAll(filepath.Join(dir, "usr/local/bin"), 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "usr/local/bin/envd"), []byte("envd-bin"), 0o755)
	}
	tmp := t.TempDir()
	streamImg := filepath.Join(tmp, "stream.ext4")
	buildStreamExt4(t, streamImg, 1024, heldPaths, hook,
		buildLayer(t,
			tarEntry{name: "etc/passwd", typ: tar.TypeReg, mode: 0o644, body: "root:x:0:0::/root:/bin/sh\n"},
			tarEntry{name: "lib/shared", typ: tar.TypeReg, mode: 0o644, body: "shared-bytes"},
			tarEntry{name: "gone/old", typ: tar.TypeReg, mode: 0o644, body: "old"},
		),
		buildLayer(t,
			tarEntry{name: "bin/ping", typ: tar.TypeReg, mode: 0o755, body: "ping-bin", xattr: map[string]string{"security.capability": capNetRaw}},
			tarEntry{name: "bin/ping-link", typ: tar.TypeLink, mode: 0o100755, linkname: "bin/ping"},
			tarEntry{name: "lib/shared-link", typ: tar.TypeLink, mode: 0o100644, linkname: "lib/shared"},
			tarEntry{name: "bin/ping-sym", typ: tar.TypeSymlink, mode: 0o777, linkname: "ping"},
			tarEntry{name: ".wh.gone", typ: tar.TypeReg},
		),
	)

	// Reference rootfs directory built with createExt4Image (mkfs.ext4 -d).
	rootfs := filepath.Join(tmp, "rootfs")
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []struct {
		rel, body string
		mode      os.FileMode
	}{
		{"etc/passwd", "root:x:0:0::/root:/bin/sh\n", 0o644},
		{"lib/shared", "shared-bytes", 0o644},
		{"bin/ping", "ping-bin", 0o755},
	} {
		full := filepath.Join(rootfs, f.rel)
		must(os.MkdirAll(filepath.Dir(full), 0o755))
		must(os.WriteFile(full, []byte(f.body), f.mode))
	}
	must(os.Link(filepath.Join(rootfs, "lib/shared"), filepath.Join(rootfs, "lib/shared-link")))
	must(os.Link(filepath.Join(rootfs, "bin/ping"), filepath.Join(rootfs, "bin/ping-link")))
	must(os.Symlink("ping", filepath.Join(rootfs, "bin/ping-sym")))
	must(hook(context.Background(), rootfs))
	dirImg := filepath.Join(tmp, "dir.ext4")
	must(createExt4Image(context.Background(), rootfs, dirImg))

	statField := func(statOut, key string) string {
		for _, line := range strings.Split(statOut, "\n") {
			if idx := strings.Index(line, key); idx >= 0 {
				if fields := strings.Fields(line[idx+len(key):]); len(fields) > 0 {
					return fields[0]
				}
			}
		}
		return ""
	}
	for _, p := range []string{"etc/passwd", "lib/shared", "lib/shared-link", "bin/ping", "bin/ping-link", "usr/local/bin/envd"} {
		stStream, stDir := debugfsOut(streamImg, "stat "+p), debugfsOut(dirImg, "stat "+p)
		for _, key := range []string{"Type:", "Mode:", "Links:", "Size:"} {
			if got, want := statField(stStream, key), statField(stDir, key); got == "" || got != want {
				t.Errorf("path %s %s mismatch: stream=%q dir=%q", p, key, got, want)
			}
		}
		if got, want := debugfsOut(streamImg, "cat "+p), debugfsOut(dirImg, "cat "+p); got != want {
			t.Errorf("path %s content mismatch: stream=%q dir=%q", p, got, want)
		}
	}
	if out := debugfsOut(streamImg, "stat bin/ping-sym"); !strings.Contains(out, "Type: symlink") || !strings.Contains(out, `Fast link dest: "ping"`) {
		t.Errorf("bin/ping-sym stat:\n%s", out)
	}
	if out := debugfsOut(streamImg, "stat gone"); !strings.Contains(out, "not found") {
		t.Errorf("whited-out path gone must not exist:\n%s", out)
	}
	if out := debugfsOut(streamImg, "ea_list bin/ping"); !strings.Contains(out, "security.capability") {
		t.Errorf("bin/ping must preserve security.capability xattr:\n%s", out)
	}
}

func TestResolveLayersFlagsLossyXattrs(t *testing.T) {
	cap := tarEntry{name: "bin/ping", typ: tar.TypeReg, mode: 0o755, xattr: map[string]string{"security.capability": "c"}}
	selinux := tarEntry{name: "etc/labeled", typ: tar.TypeReg, mode: 0o644, xattr: map[string]string{"security.selinux": "l"}}

	if p := planFor(t, nil, nil, buildLayer(t, cap)); p.unsupported != "" {
		t.Fatalf("security.capability is kept by mke2fs -d: %q", p.unsupported)
	}
	if p := planFor(t, nil, nil, buildLayer(t, cap, selinux)); !strings.Contains(p.unsupported, "etc/labeled") {
		t.Fatalf("a surviving security.selinux label must disable the layer-stream build: %q", p.unsupported)
	}
	removed := buildLayer(t, tarEntry{name: "etc/.wh.labeled", typ: tar.TypeReg})
	if p := planFor(t, nil, nil, buildLayer(t, selinux), removed); p.unsupported != "" {
		t.Fatalf("a whited-out entry does not reach the image: %q", p.unsupported)
	}
}

func TestResolveLayersCrossLayerHardLinks(t *testing.T) {
	lower := buildLayer(t,
		tarEntry{name: "a", typ: tar.TypeReg, mode: 0o644, body: "old"},
		tarEntry{name: "b", typ: tar.TypeLink, linkname: "a"},
	)
	if p := planFor(t, nil, nil, lower); p.unsupported != "" {
		t.Fatalf("same-layer hard link is supported: %q", p.unsupported)
	}

	// Hard link in upper layer pointing to an unmodified lower-layer target is
	// supportable because pass 2 emits layers bottom-up.
	upperLinkToLower := buildLayer(t, tarEntry{name: "c", typ: tar.TypeLink, linkname: "a"})
	if p := planFor(t, nil, nil, lower, upperLinkToLower); p.unsupported != "" {
		t.Fatalf("hard link to unmodified lower-layer target should be supported: %q", p.unsupported)
	}

	// Hard link whose target an upper layer replaced must be rejected.
	upperReplace := buildLayer(t, tarEntry{name: "a", typ: tar.TypeReg, mode: 0o644, body: "new"})
	if p := planFor(t, nil, nil, lower, upperReplace); !strings.Contains(p.unsupported, "hard link") {
		t.Fatalf("a link whose target an upper layer replaced must disable the layer-stream build: %q", p.unsupported)
	}

	// Hard link whose target was removed by a whiteout must be rejected.
	upperRemove := buildLayer(t, tarEntry{name: ".wh.a", typ: tar.TypeReg})
	if p := planFor(t, nil, nil, lower, upperRemove); !strings.Contains(p.unsupported, "hard link") {
		t.Fatalf("a link whose target was whited out must disable the layer-stream build: %q", p.unsupported)
	}
}

func TestMke2fsVersionReadsTar(t *testing.T) {
	for out, want := range map[string]bool{
		"mke2fs 1.47.0 (5-Feb-2023)\n\tUsing EXT2FS Library version 1.47.0": false,
		"mke2fs 1.47.1 (20-May-2024)":                                       true,
		"mke2fs 1.47.2 (1-Jan-2025)":                                        true,
		"mke2fs 1.48 (1-Jan-2027)":                                          true,
		"mke2fs 1.45.5 (07-Jan-2020)":                                       false,
		"":                                                                  false,
	} {
		if got := mke2fsVersionReadsTar(out); got != want {
			t.Errorf("mke2fsVersionReadsTar(%q) = %v, want %v", out, got, want)
		}
	}
}
