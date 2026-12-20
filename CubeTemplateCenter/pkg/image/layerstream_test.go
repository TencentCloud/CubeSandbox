// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/cube_egress_ca"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/tcconfig"
)

type tarEntry struct {
	name     string
	typ      byte
	mode     int64
	uid      int
	gid      int
	body     string
	linkname string
	xattr    map[string]string
	pax      map[string]string
	size     int64 // overrides len(body) in the header
}

func buildLayer(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, Uid: e.uid, Gid: e.gid, Size: int64(len(e.body)), Linkname: e.linkname}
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
		for k, v := range e.pax {
			if h.PAXRecords == nil {
				h.PAXRecords = map[string]string{}
			}
			h.PAXRecords[k] = v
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
		hold:     plan.effectiveHold,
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
	// Image size floor, real block-rounded data sizing, inode headroom, and
	// allocated-vs-apparent disk sizing.
	if got := layerStreamImageSize(0, 5); got != minLayerStreamImageBytes {
		t.Fatalf("floor = %d, want %d", got, minLayerStreamImageBytes)
	}
	if got := layerStreamImageSize(0, 40000); got != 40000*32<<10 {
		t.Fatalf("inode sizing = %d, want %d", got, 40000*32<<10)
	}
	// Highly compressible layer (2 GiB uncompressed) sizes above 2 GiB.
	if got := layerStreamImageSize(2<<30, 100); got <= 2<<30 {
		t.Fatalf("uncompressed data sizing = %d, want > 2 GiB", got)
	}
	// Tiny files must round up to 4 KiB ext4 blocks in resolveLayers.
	tinyPlan := planFor(t, nil, nil, buildLayer(t,
		tarEntry{name: "d/", typ: tar.TypeDir, mode: 0o755},
		tarEntry{name: "d/a", typ: tar.TypeReg, mode: 0o644, body: "x"},
		tarEntry{name: "d/b", typ: tar.TypeReg, mode: 0o644, body: "y"},
	))
	if tinyPlan.dataBytes != 3*4096 {
		t.Fatalf("block-rounded dataBytes = %d, want %d", tinyPlan.dataBytes, 3*4096)
	}
	// 1M entries with 1 GiB block-rounded data has a 32 GiB sparse apparent
	// size, while allocated disk check stays near data + inode table.
	if got := layerStreamAllocatedBytes(1<<30, 1_000_000); got < (1<<30) || got >= 3<<30 {
		t.Fatalf("allocated bytes = %d, want in [1 GiB, 3 GiB)", got)
	}
	// Directory PAXRecords other than keptXattr are stripped by slimDirHeader
	// so arbitrary PAX payloads cannot bypass scanBudget.
	bigPAXLayer := buildLayer(t, tarEntry{
		name: "d/",
		typ:  tar.TypeDir,
		mode: 0o755,
		pax:  map[string]string{"VENDOR.big": strings.Repeat("x", 4096)},
	})
	entries, err := scanLayer(bytes.NewReader(bigPAXLayer), newScanBudget(10, 1024))
	if err != nil {
		t.Fatalf("stripped non-xattr PAX record should not blow budget: %v", err)
	}
	if len(entries) != 1 || len(entries[0].hdr.PAXRecords) != 0 {
		t.Fatalf("expected stripped dir PAXRecords, got %#v", entries)
	}
	// Global PAX header must be skipped without error.
	var gxBuf bytes.Buffer
	gxw := tar.NewWriter(&gxBuf)
	if err := gxw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "global"}}); err != nil {
		t.Fatal(err)
	}
	if err := gxw.WriteHeader(&tar.Header{Name: "ok", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2}); err != nil {
		t.Fatal(err)
	}
	_, _ = gxw.Write([]byte("hi"))
	_ = gxw.Close()
	if got, err := scanLayer(bytes.NewReader(gxBuf.Bytes()), nil); err != nil || len(got) != 1 || got[0].path != "ok" {
		t.Fatalf("global PAX header scan = (%#v, %v), want single entry ok", got, err)
	}
}

func TestResolveLayersRHELSymlinkCAAndNonDirAncestors(t *testing.T) {
	// Real TencentOS 4 / RHEL 9 CA trust layout:
	//   /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem  (regular)
	//   /etc/pki/tls/certs/ca-bundle.crt                   -> /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem
	//   /etc/ssl/certs                                     -> /etc/pki/ca-trust/extracted/pem/directory-hash
	//   /etc/pki/ca-trust/extracted/pem/directory-hash/ca-certificates.crt -> ../tls-ca-bundle.pem
	rhelLayer := buildLayer(t,
		tarEntry{name: "etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem", typ: tar.TypeReg, mode: 0o444, body: "public-roots\n"},
		tarEntry{name: "etc/pki/ca-trust/extracted/pem/directory-hash/", typ: tar.TypeDir, mode: 0o755},
		tarEntry{name: "etc/pki/ca-trust/extracted/pem/directory-hash/ca-certificates.crt", typ: tar.TypeSymlink, linkname: "../tls-ca-bundle.pem"},
		tarEntry{name: "etc/pki/tls/certs/ca-bundle.crt", typ: tar.TypeSymlink, linkname: "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem"},
		tarEntry{name: "etc/ssl/certs", typ: tar.TypeSymlink, linkname: "/etc/pki/ca-trust/extracted/pem/directory-hash"},
		tarEntry{name: "etc/pki/ca-trust/source/anchors/", typ: tar.TypeDir, mode: 0o755},
	)
	heldPaths := cube_egress_ca.BundleFiles()
	heldDirs := cube_egress_ca.AnchorDirs()
	for _, d := range heldDirs {
		heldPaths = append(heldPaths, filepath.ToSlash(filepath.Join(d, cube_egress_ca.AnchorFileName)))
	}
	plan := planFor(t, heldPaths, heldDirs, rhelLayer)
	if plan.unsupported != "" {
		t.Fatalf("RHEL/TencentOS CA symlink layout must be supported, got unsupported=%q", plan.unsupported)
	}
	if !plan.effectiveHold["etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem"] {
		t.Fatalf("real CA bundle must stay held: %v", plan.effectiveHold)
	}
	for _, alias := range []string{"etc/pki/tls/certs/ca-bundle.crt", "etc/ssl/certs/ca-certificates.crt"} {
		if plan.effectiveHold[alias] {
			t.Fatalf("symlink alias %s must not be held (should stream as symlink)", alias)
		}
	}

	// Non-directory ancestors must be rejected for ALL entries, not just held paths.
	usrmergeLower := buildLayer(t, tarEntry{name: "bin", typ: tar.TypeSymlink, linkname: "usr/bin"})
	usrmergeUpper := buildLayer(t, tarEntry{name: "bin/foo", typ: tar.TypeReg, mode: 0o755, body: "x"})
	if p := planFor(t, nil, nil, usrmergeLower, usrmergeUpper); !strings.Contains(p.unsupported, "bin") {
		t.Fatalf("cross-layer symlink ancestor must be rejected, got %q", p.unsupported)
	}
	sameLayerSym := buildLayer(t,
		tarEntry{name: "bin/foo", typ: tar.TypeReg, mode: 0o755, body: "x"},
		tarEntry{name: "bin", typ: tar.TypeSymlink, linkname: "usr/bin"},
	)
	if p := planFor(t, nil, nil, sameLayerSym); !strings.Contains(p.unsupported, "bin") {
		t.Fatalf("same-layer child + symlink must be rejected, got %q", p.unsupported)
	}
	regAncestor := buildLayer(t,
		tarEntry{name: "a", typ: tar.TypeReg, mode: 0o644, body: "file"},
		tarEntry{name: "a/b", typ: tar.TypeReg, mode: 0o644, body: "child"},
	)
	if p := planFor(t, nil, nil, regAncestor); !strings.Contains(p.unsupported, "a") {
		t.Fatalf("regular-file ancestor must be rejected, got %q", p.unsupported)
	}
}

func buildStreamExt4(t *testing.T, img string, est int64, heldPaths, heldDirs []string, hook func(context.Context, string) error, layers ...[]byte) {
	t.Helper()
	ctx := context.Background()
	plan := planFor(t, heldPaths, heldDirs, layers...)
	if plan.unsupported != "" {
		t.Fatalf("unexpected unsupported plan: %q", plan.unsupported)
	}
	sink, wait, err := startMke2fs(ctx, img, layerStreamImageSize(plan.dataBytes, len(plan.owner)))
	if err != nil {
		t.Fatal(err)
	}
	s := flattenLayers(t, sink, plan, heldPaths, heldDirs, layers)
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

func generateTestCAPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "layerstream-test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// TestLayerStreamMke2fs feeds the flattened stream into a real mke2fs -d -.
func TestLayerStreamMke2fs(t *testing.T) {
	requireLayerStreamMke2fs(t)
	entries := []tarEntry{
		{name: ".wh..wh..opq", typ: tar.TypeReg},
		{name: "bin/tool", typ: tar.TypeReg, mode: 0o100755, body: "tool"},
		{name: "bin/hard", typ: tar.TypeLink, mode: 0o100755, linkname: "bin/tool"},
		{name: "bin/sym-utf8", typ: tar.TypeSymlink, mode: 0o777, linkname: "café/文件"},
	}
	include40k := !testing.Short() || os.Getenv("CUBE_REQUIRE_LAYER_STREAM_TESTS") == "1"
	if include40k {
		// 64 MiB alone would hold about 16k inodes.
		for i := range 40000 {
			entries = append(entries, tarEntry{name: fmt.Sprintf("many/%02d/%05d", i/1000, i), typ: tar.TypeReg, mode: 0o644})
		}
	}
	img := filepath.Join(t.TempDir(), "rootfs.ext4")
	buildStreamExt4(t, img, 64<<20, nil, nil, nil,
		buildLayer(t, tarEntry{name: "lower", typ: tar.TypeReg, mode: 0o644, body: "lower"}),
		buildLayer(t, entries...),
	)
	if out := debugfsOut(img, "stat bin/hard"); !strings.Contains(out, "Links: 2") || !strings.Contains(out, "Size: 4") {
		t.Errorf("bin/hard must be a hard link to bin/tool:\n%s", out)
	}
	if out := debugfsOut(img, "cat bin/hard"); !strings.Contains(out, "tool") {
		t.Errorf("bin/hard content:\n%s", out)
	}
	if out := debugfsOut(img, "stat bin/sym-utf8"); !strings.Contains(out, "Type: symlink") || !strings.Contains(out, "café/文件") {
		t.Errorf("bin/sym-utf8 must preserve UTF-8 target:\n%s", out)
	}
	if out := debugfsOut(img, "stat lower"); !strings.Contains(out, "not found") {
		t.Errorf("lower is below a root opaque marker:\n%s", out)
	}
	if include40k {
		if out := debugfsOut(img, "stat many/39/39999"); !strings.Contains(out, "Type: regular") {
			t.Errorf("many/39/39999:\n%s", out)
		}
	}
}

// TestLayerStreamMke2fsParity compares layer-stream ext4 output against
// createExt4Image (mkfs.ext4 -d) and asserts non-root uid/gid preservation,
// security.capability xattr value, RHEL CA symlink baking, and 2 MiB shrink.
func TestLayerStreamMke2fsParity(t *testing.T) {
	requireLayerStreamMke2fs(t)
	capNetRaw := "\x01\x00\x00\x02\x00\x20\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"
	caPEM := generateTestCAPEM(t)
	heldPaths := append([]string{"etc/passwd", "usr/local/bin/envd"}, cube_egress_ca.BundleFiles()...)
	heldDirs := cube_egress_ca.AnchorDirs()
	for _, d := range heldDirs {
		heldPaths = append(heldPaths, filepath.ToSlash(filepath.Join(d, cube_egress_ca.AnchorFileName)))
	}
	hook := func(_ context.Context, dir string) error {
		if err := os.MkdirAll(filepath.Join(dir, "usr/local/bin"), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "usr/local/bin/envd"), []byte("envd-bin"), 0o755); err != nil {
			return err
		}
		_, err := cube_egress_ca.Bake(dir, caPEM)
		return err
	}
	tmp := t.TempDir()
	streamImg := filepath.Join(tmp, "stream.ext4")
	buildStreamExt4(t, streamImg, 1024, heldPaths, heldDirs, hook,
		buildLayer(t,
			tarEntry{name: "etc/passwd", typ: tar.TypeReg, mode: 0o644, body: "root:x:0:0::/root:/bin/sh\n"},
			tarEntry{name: "lib/shared", typ: tar.TypeReg, mode: 0o644, body: "shared-bytes"},
			tarEntry{name: "gone/old", typ: tar.TypeReg, mode: 0o644, body: "old"},
			tarEntry{name: "home/", typ: tar.TypeDir, mode: 0o755, uid: 1000, gid: 1000},
			tarEntry{name: "home/u", typ: tar.TypeReg, mode: 0o600, uid: 1234, gid: 5678, body: "owned"},
			// RHEL/TencentOS CA bundle + symlink aliases + anchor dir
			tarEntry{name: "etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem", typ: tar.TypeReg, mode: 0o644, body: "# existing-root\n"},
			tarEntry{name: "etc/pki/ca-trust/extracted/pem/directory-hash/", typ: tar.TypeDir, mode: 0o755},
			tarEntry{name: "etc/pki/ca-trust/extracted/pem/directory-hash/ca-certificates.crt", typ: tar.TypeSymlink, mode: 0o777, linkname: "../tls-ca-bundle.pem"},
			tarEntry{name: "etc/pki/tls/certs/ca-bundle.crt", typ: tar.TypeSymlink, mode: 0o777, linkname: "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem"},
			tarEntry{name: "etc/ssl/certs", typ: tar.TypeSymlink, mode: 0o777, linkname: "/etc/pki/ca-trust/extracted/pem/directory-hash"},
			tarEntry{name: "etc/pki/ca-trust/source/anchors/", typ: tar.TypeDir, mode: 0o755},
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
		{"etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem", "# existing-root\n", 0o644},
	} {
		full := filepath.Join(rootfs, f.rel)
		must(os.MkdirAll(filepath.Dir(full), 0o755))
		must(os.WriteFile(full, []byte(f.body), f.mode))
	}
	must(os.MkdirAll(filepath.Join(rootfs, "etc/pki/ca-trust/source/anchors"), 0o755))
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
	for _, p := range []string{
		"etc/passwd", "lib/shared", "lib/shared-link", "bin/ping", "bin/ping-link",
		"usr/local/bin/envd", "etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
		"etc/pki/ca-trust/source/anchors/" + cube_egress_ca.AnchorFileName,
	} {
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
	// Unprivileged uid/gid preservation (the core promise of layer-stream).
	stOwned := debugfsOut(streamImg, "stat home/u")
	if statField(stOwned, "User:") != "1234" || statField(stOwned, "Group:") != "5678" {
		t.Errorf("home/u uid/gid not preserved unprivileged:\n%s", stOwned)
	}
	// CA bundle must keep existing roots and append the CubeEgress CA, while
	// RHEL symlink aliases remain intact symlinks.
	bundleBody := debugfsOut(streamImg, "cat etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem")
	if !strings.Contains(bundleBody, "# existing-root") || !strings.Contains(bundleBody, "BEGIN CERTIFICATE") {
		t.Errorf("CA bundle missing existing or baked cert:\n%s", bundleBody)
	}
	if out := debugfsOut(streamImg, "stat etc/pki/tls/certs/ca-bundle.crt"); !strings.Contains(out, "Type: symlink") {
		t.Errorf("RHEL ca-bundle.crt must remain symlink:\n%s", out)
	}
	if out := debugfsOut(streamImg, "stat etc/ssl/certs"); !strings.Contains(out, "Type: symlink") {
		t.Errorf("RHEL etc/ssl/certs must remain symlink:\n%s", out)
	}
	// Image size must be shrunk well below the 64 MiB floor and 2 MiB aligned.
	fi, err := os.Stat(streamImg)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() >= minLayerStreamImageBytes || fi.Size()%(2<<20) != 0 {
		t.Errorf("shrunk streamImg size = %d, want < %d and 2 MiB aligned", fi.Size(), minLayerStreamImageBytes)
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
	if out := debugfsOut(streamImg, "ea_get bin/ping security.capability"); !strings.Contains(out, "01 00 00 02") {
		t.Errorf("bin/ping security.capability value mismatch:\n%s", out)
	}
}

type countingLayer struct {
	v1.Layer
	compressedCalls *atomic.Int32
}

func (c *countingLayer) Compressed() (io.ReadCloser, error) {
	c.compressedCalls.Add(1)
	return c.Layer.Compressed()
}

func makeTestOCIImage(t *testing.T, rawLayers ...[]byte) (v1.Image, []*atomic.Int32) {
	t.Helper()
	img := empty.Image
	var counts []*atomic.Int32
	for _, raw := range rawLayers {
		var gz bytes.Buffer
		gw := gzip.NewWriter(&gz)
		if _, err := gw.Write(raw); err != nil {
			t.Fatal(err)
		}
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
		gzBytes := gz.Bytes()
		base, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(gzBytes)), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		cnt := &atomic.Int32{}
		counts = append(counts, cnt)
		img, err = mutate.AppendLayers(img, &countingLayer{Layer: base, compressedCalls: cnt})
		if err != nil {
			t.Fatal(err)
		}
	}
	return img, counts
}

// TestLayerStreamMke2fsCreateExt4FromLayers exercises the real createExt4FromLayers
// orchestration (prefetch -> decompress -> scan -> resolve -> mke2fs -> shrink)
// and verifies that unsupported fallback reuses prefetched blobs without
// re-downloading from the registry.
func TestLayerStreamMke2fsCreateExt4FromLayers(t *testing.T) {
	requireLayerStreamMke2fs(t)
	ctx := context.Background()

	// Case 1: full end-to-end orchestration through createExt4FromLayers.
	img, _ := makeTestOCIImage(t,
		buildLayer(t,
			tarEntry{name: "etc/passwd", typ: tar.TypeReg, mode: 0o644, body: "root:x:0:0::/root:/bin/sh\n"},
			tarEntry{name: "old/drop", typ: tar.TypeReg, mode: 0o644, body: "drop"},
		),
		buildLayer(t,
			tarEntry{name: ".wh.old", typ: tar.TypeReg},
			tarEntry{name: "app/hello", typ: tar.TypeReg, mode: 0o644, uid: 1001, gid: 1001, body: "hello-e2e"},
		),
	)
	workDir := filepath.Join(t.TempDir(), "work")
	storeDir := filepath.Join(t.TempDir(), "store")
	ext4Path := filepath.Join(storeDir, "e2e.ext4")
	src := &PreparedSource{LocalRef: "test/e2e:latest", ExportMode: ExportModeNative, nativeImage: img}
	hook := func(_ context.Context, dir string) error {
		if err := os.MkdirAll(filepath.Join(dir, "usr/local/bin"), 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "usr/local/bin/envd"), []byte("envd-e2e"), 0o755)
	}
	if err := createExt4FromLayers(ctx, src, workDir, ext4Path, 64<<20, []string{"etc/passwd", "usr/local/bin/envd"}, nil, hook); err != nil {
		t.Fatalf("createExt4FromLayers failed: %v", err)
	}
	if src.prefetchedDir != "" {
		t.Errorf("prefetchedDir should be cleared after success, got %q", src.prefetchedDir)
	}
	if out := debugfsOut(ext4Path, "cat app/hello"); !strings.Contains(out, "hello-e2e") {
		t.Errorf("app/hello content:\n%s", out)
	}
	if out := debugfsOut(ext4Path, "cat usr/local/bin/envd"); !strings.Contains(out, "envd-e2e") {
		t.Errorf("envd content:\n%s", out)
	}
	if out := debugfsOut(ext4Path, "stat old/drop"); !strings.Contains(out, "not found") {
		t.Errorf("whited-out old/drop should not exist:\n%s", out)
	}

	// Case 2: unsupported image keeps prefetched blobs under storeDir and
	// StreamRegistryToDir reuses them (each layer downloaded exactly once).
	// Use a duplicate entry owned by the current uid/gid so the fallback
	// archive.Apply succeeds even inside the unprivileged CI container.
	unsupImg, counts := makeTestOCIImage(t,
		buildLayer(t,
			tarEntry{name: "dup", typ: tar.TypeReg, mode: 0o644, uid: os.Getuid(), gid: os.Getgid(), body: "v1"},
			tarEntry{name: "dup", typ: tar.TypeReg, mode: 0o644, uid: os.Getuid(), gid: os.Getgid(), body: "v2"},
		),
	)
	workDir2 := filepath.Join(t.TempDir(), "work2")
	storeDir2 := filepath.Join(t.TempDir(), "store2")
	ext4Path2 := filepath.Join(storeDir2, "unsup.ext4")
	src2 := &PreparedSource{LocalRef: "test/unsup:latest", ExportMode: ExportModeNative, nativeImage: unsupImg}
	err := createExt4FromLayers(ctx, src2, workDir2, ext4Path2, 64<<20, nil, nil, nil)
	if !errors.Is(err, errLayerStreamUnsupported) {
		t.Fatalf("expected errLayerStreamUnsupported, got %v", err)
	}
	if src2.prefetchedDir == "" || !strings.HasPrefix(src2.prefetchedDir, storeDir2) {
		t.Fatalf("prefetchedDir = %q, want under storeDir %q", src2.prefetchedDir, storeDir2)
	}
	defer os.RemoveAll(src2.prefetchedDir)
	rootfsDir := filepath.Join(storeDir2, "rootfs")
	if err := os.MkdirAll(rootfsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := StreamRegistryToDir(ctx, src2, rootfsDir); err != nil {
		t.Fatalf("fallback StreamRegistryToDir failed: %v", err)
	}
	if got := counts[0].Load(); got != 1 {
		t.Fatalf("layer Compressed() called %d times across layer-stream + fallback, want 1", got)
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
