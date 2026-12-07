// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type tarEntry struct {
	name     string
	typ      byte
	mode     int64
	uid      int
	body     string
	linkname string
	xattr    map[string]string
}

func buildLayer(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, Uid: e.uid, Size: int64(len(e.body)), Linkname: e.linkname}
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
	layers := [][]byte{
		buildLayer(t,
			tarEntry{name: "usr/bin/tool", typ: tar.TypeReg, mode: 0o755, body: "v1"},
			tarEntry{name: "usr/", typ: tar.TypeDir, mode: 0o700},
			tarEntry{name: "usr/bin/", typ: tar.TypeDir, mode: 0o755},
			tarEntry{name: "gone/a", typ: tar.TypeReg, mode: 0o644, body: "a"},
			tarEntry{name: "opq/old", typ: tar.TypeReg, mode: 0o644, body: "old"},
			tarEntry{name: "dir2file/x", typ: tar.TypeReg, mode: 0o644, body: "x"},
			tarEntry{name: "etc/passwd", typ: tar.TypeReg, mode: 0o644, body: "root:x:0:0::/root:/bin/sh\n"},
		),
		buildLayer(t,
			tarEntry{name: "usr/", typ: tar.TypeDir, mode: 0o755, uid: 7},
			tarEntry{name: "usr/bin/tool", typ: tar.TypeReg, mode: 0o4755, uid: 1234, body: "v2", xattr: map[string]string{"security.capability": "cap"}},
			tarEntry{name: "usr/bin/hard", typ: tar.TypeLink, mode: 0o100755, linkname: "usr/bin/tool"},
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
	s := flattenLayers(t, &out, planFor(t, layers...), layers)
	scratch := t.TempDir()
	hook := func(_ context.Context, dir string) error {
		if _, err := os.Stat(filepath.Join(dir, "etc/passwd")); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "usr/local/bin/envd"), []byte("envd"), 0o755)
	}
	if err := os.MkdirAll(filepath.Join(scratch, "usr/local/bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.runHeldThroughHook(context.Background(), scratch, hook); err != nil {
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
	if h := got["usr/bin/hard"]; h == nil || h.Typeflag != tar.TypeLink || h.Linkname != "usr/bin/tool" || h.Mode != 0o755 {
		t.Errorf("hard link = %+v", h)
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

func planFor(t *testing.T, layers ...[]byte) *layerPlan {
	t.Helper()
	scans := make([][]scanEntry, len(layers))
	for i, l := range layers {
		var err error
		if scans[i], err = scanLayer(bytes.NewReader(l)); err != nil {
			t.Fatal(err)
		}
	}
	return resolveLayers(scans)
}

func flattenLayers(t *testing.T, w io.Writer, plan *layerPlan, layers [][]byte) *flatStream {
	t.Helper()
	s := &flatStream{
		tw: tar.NewWriter(w), plan: plan, emitted: map[string]bool{},
		hold: holdPaths(), held: map[string]*heldEntry{}, buf: make([]byte, 4096),
	}
	for i, l := range layers {
		if err := s.copyLayer(i, bytes.NewReader(l)); err != nil {
			t.Fatalf("layer %d: %v", i, err)
		}
	}
	return s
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
	p := planFor(t, lower, upper)
	for _, hidden := range []string{"old", "d/old"} {
		if _, ok := p.owner[hidden]; ok {
			t.Errorf("%s is below a root opaque marker and must not survive", hidden)
		}
	}
	if p.owner["d/new"] != 1 {
		t.Errorf("d/new must survive: %v", p.owner)
	}
}

// TestLayerStreamMke2fs feeds the flattened stream into a real mke2fs -d -.
func TestLayerStreamMke2fs(t *testing.T) {
	if !mke2fsReadsTar() {
		t.Skip("mke2fs older than 1.47.1 cannot read a tarball")
	}
	requireExt4Tools(t)
	if _, err := exec.LookPath("debugfs"); err != nil {
		t.Skip("debugfs not found in PATH")
	}
	entries := []tarEntry{
		{name: ".wh..wh..opq", typ: tar.TypeReg},
		{name: "bin/tool", typ: tar.TypeReg, mode: 0o100755, body: "tool"},
		{name: "bin/hard", typ: tar.TypeLink, mode: 0o100755, linkname: "bin/tool"},
	}
	// 64 MiB alone would hold about 16k inodes.
	for i := range 40000 {
		entries = append(entries, tarEntry{name: fmt.Sprintf("many/%02d/%05d", i/1000, i), typ: tar.TypeReg, mode: 0o644})
	}
	layers := [][]byte{
		buildLayer(t, tarEntry{name: "lower", typ: tar.TypeReg, mode: 0o644, body: "lower"}),
		buildLayer(t, entries...),
	}
	plan := planFor(t, layers...)
	ctx := context.Background()
	img := filepath.Join(t.TempDir(), "rootfs.ext4")
	sink, wait, err := startMke2fs(ctx, img, layerStreamImageSize(64<<20, len(plan.owner)))
	if err != nil {
		t.Fatal(err)
	}
	s := flattenLayers(t, sink, plan, layers)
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

	debugfs := func(req string) string {
		out, _ := exec.Command("debugfs", "-R", req, img).CombinedOutput()
		return string(out)
	}
	if out := debugfs("stat bin/hard"); !strings.Contains(out, "Links: 2") || !strings.Contains(out, "Size: 4") {
		t.Errorf("bin/hard must be a hard link to bin/tool:\n%s", out)
	}
	if out := debugfs("cat bin/hard"); !strings.Contains(out, "tool") {
		t.Errorf("bin/hard content:\n%s", out)
	}
	if out := debugfs("stat lower"); !strings.Contains(out, "not found") {
		t.Errorf("lower is below a root opaque marker:\n%s", out)
	}
	if out := debugfs("stat many/39/39999"); !strings.Contains(out, "Type: regular") {
		t.Errorf("many/39/39999:\n%s", out)
	}
}

func TestResolveLayersFlagsLossyXattrs(t *testing.T) {
	cap := tarEntry{name: "bin/ping", typ: tar.TypeReg, mode: 0o755, xattr: map[string]string{"security.capability": "c"}}
	selinux := tarEntry{name: "etc/labeled", typ: tar.TypeReg, mode: 0o644, xattr: map[string]string{"security.selinux": "l"}}

	if p := planFor(t, buildLayer(t, cap)); p.unsupported != "" {
		t.Fatalf("security.capability is kept by mke2fs -d: %q", p.unsupported)
	}
	if p := planFor(t, buildLayer(t, cap, selinux)); !strings.Contains(p.unsupported, "etc/labeled") {
		t.Fatalf("a surviving security.selinux label must disable the layer-stream build: %q", p.unsupported)
	}
	removed := buildLayer(t, tarEntry{name: "etc/.wh.labeled", typ: tar.TypeReg})
	if p := planFor(t, buildLayer(t, selinux), removed); p.unsupported != "" {
		t.Fatalf("a whited-out entry does not reach the image: %q", p.unsupported)
	}
}

func TestResolveLayersFlagsCrossLayerHardLink(t *testing.T) {
	lower := buildLayer(t,
		tarEntry{name: "a", typ: tar.TypeReg, mode: 0o644, body: "old"},
		tarEntry{name: "b", typ: tar.TypeLink, linkname: "a"},
	)
	if p := planFor(t, lower); p.unsupported != "" {
		t.Fatalf("same-layer hard link is supported: %q", p.unsupported)
	}
	upper := buildLayer(t, tarEntry{name: "a", typ: tar.TypeReg, mode: 0o644, body: "new"})
	if p := planFor(t, lower, upper); !strings.Contains(p.unsupported, "hard link") {
		t.Fatalf("a link whose target an upper layer replaced must disable the layer-stream build: %q", p.unsupported)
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
