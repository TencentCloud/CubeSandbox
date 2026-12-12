// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package versioninfo

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const testKernelDigest = "sha256:665d550c5eedb5652259156501032a82f8a7b2d52cfbbfc506cce5dda9f64bdf"

func newTestProbe(dir string) *RootfsFormatProbe {
	return &RootfsFormatProbe{
		TemplateDir: func() string { return dir },
		Reflink:     func(string) error { return nil },
	}
}

func TestFormatsAllThreeConditionsHold(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "amd64"
	formats, reason := p.Formats("bm", testKernelDigest)
	if formats != RootfsFormatsExt4Erofs || reason != "" {
		t.Fatalf("Formats = %q, %q; want ext4,erofs and no reason", formats, reason)
	}
}

func TestFormatsBlockedByArchitecture(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "arm64"
	formats, reason := p.Formats("bm", testKernelDigest)
	if formats != RootfsFormatsExt4 || reason == "" {
		t.Fatalf("Formats = %q, %q; want ext4 only, with a reason", formats, reason)
	}
}

func TestFormatsBlockedByUnidentifiedKernel(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "amd64"
	formats, reason := p.Formats("bm", "")
	if formats != RootfsFormatsExt4 || reason == "" {
		t.Fatalf("Formats = %q, %q; want ext4 only, with a reason", formats, reason)
	}
}

func TestFormatsBlockedByUnlistedKernel(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "amd64"
	formats, reason := p.Formats("bm", "sha256:notlisted")
	if formats != RootfsFormatsExt4 || reason == "" {
		t.Fatalf("Formats = %q, %q; want ext4 only, with a reason", formats, reason)
	}
}

func TestFormatsBlockedByReflinkError(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "amd64"
	p.Reflink = func(string) error { return errors.New("not supported") }
	formats, reason := p.Formats("bm", testKernelDigest)
	if formats != RootfsFormatsExt4 || reason == "" {
		t.Fatalf("Formats = %q, %q; want ext4 only, with a reason", formats, reason)
	}
}

// Kernels overrides EROFSDAXKernels when set.
func TestFormatsUsesOverriddenKernelList(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "amd64"
	p.Kernels = map[string]string{"sha256:custom": "custom kernel"}
	if formats, reason := p.Formats("bm", "sha256:custom"); formats != RootfsFormatsExt4Erofs || reason != "" {
		t.Fatalf("Formats = %q, %q; want ext4,erofs with the overridden kernel list", formats, reason)
	}
	if formats, reason := p.Formats("bm", testKernelDigest); formats != RootfsFormatsExt4 || reason == "" {
		t.Fatalf("Formats = %q, %q; want ext4 only: the default kernel is not in the overridden list", formats, reason)
	}
}

// A reflink probe result is reused within ReflinkInterval.
func TestFormatsCachesTheReflinkProbeForTheInterval(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "amd64"
	p.ReflinkInterval = time.Hour
	calls := 0
	p.Reflink = func(string) error { calls++; return nil }

	p.Formats("bm", testKernelDigest)
	p.Formats("bm", testKernelDigest)
	p.Formats("bm", testKernelDigest)
	if calls != 1 {
		t.Fatalf("reflink probed %d times, want 1 (cached within the interval)", calls)
	}
}

// A zero ReflinkInterval probes on every call.
func TestFormatsProbesEveryCallWithoutAnInterval(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "amd64"
	calls := 0
	p.Reflink = func(string) error { calls++; return nil }

	p.Formats("bm", testKernelDigest)
	p.Formats("bm", testKernelDigest)
	if calls != 2 {
		t.Fatalf("reflink probed %d times, want 2 (no caching interval)", calls)
	}
}

// A change of template directory invalidates the cached reflink result.
func TestFormatsReprobesWhenTemplateDirChanges(t *testing.T) {
	calls := 0
	dir := t.TempDir()
	p := &RootfsFormatProbe{
		TemplateDir:     func() string { return dir },
		Reflink:         func(string) error { calls++; return nil },
		ReflinkInterval: time.Hour,
		Arch:            "amd64",
	}
	p.Formats("bm", testKernelDigest)
	dir = t.TempDir()
	p.Formats("bm", testKernelDigest)
	if calls != 2 {
		t.Fatalf("reflink probed %d times, want 2 (the template dir changed)", calls)
	}
}

// Logf is called only when the blocked reason changes (including the
// transition to/from unblocked), not on every Formats call.
func TestFormatsLogsOnlyWhenTheReasonChanges(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "amd64"
	var logs []string
	p.Logf = func(format string, args ...any) { logs = append(logs, format) }

	p.Formats("bm", testKernelDigest) // first call: always logs once.
	p.Formats("bm", testKernelDigest) // same (unblocked) reason: no log.
	if len(logs) != 1 {
		t.Fatalf("logged %d times for two identical unblocked calls, want 1", len(logs))
	}

	p.Formats("bm", "sha256:notlisted") // reason changes to blocked: logs.
	if len(logs) != 2 {
		t.Fatalf("logged %d times after the reason changed to blocked, want 2", len(logs))
	}
	p.Formats("bm", "sha256:notlisted") // same blocked reason: no log.
	if len(logs) != 2 {
		t.Fatalf("logged %d times for two identical blocked calls, want 2", len(logs))
	}
	p.Formats("bm", testKernelDigest) // back to unblocked: logs again.
	if len(logs) != 3 {
		t.Fatalf("logged %d times after the reason cleared, want 3", len(logs))
	}
}

// A missing template directory blocks erofs with its own reason.
func TestFormatsBlockedByUnknownTemplateDir(t *testing.T) {
	p := &RootfsFormatProbe{
		TemplateDir: func() string { return "" },
		Arch:        "amd64",
	}
	formats, reason := p.Formats("bm", testKernelDigest)
	if formats != RootfsFormatsExt4 || reason == "" {
		t.Fatalf("Formats = %q, %q; want ext4 only, with a reason", formats, reason)
	}
}

// probeTemplateDir creates the directory first (a node with no template yet
// must still be able to report erofs) and then probes it.
func TestProbeTemplateDirCreatesTheDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "does", "not", "exist", "yet")
	p := &RootfsFormatProbe{TemplateDir: func() string { return dir }, Arch: "amd64"}
	// No Reflink override: exercises probeTemplateDir itself.
	formats, _ := p.Formats("bm", testKernelDigest)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("probeTemplateDir did not create %s: %v", dir, err)
	}
	// On a typical test filesystem (tmpfs/overlay without reflink) this may
	// or may not succeed; just confirm it did not panic and returned some
	// list from RootfsFormatsExt4 or RootfsFormatsExt4Erofs.
	if formats != RootfsFormatsExt4 && formats != RootfsFormatsExt4Erofs {
		t.Fatalf("unexpected formats %q", formats)
	}
}

// --- collector integration ---

func TestCollectorWithoutProbeReportsNoRootfsFormats(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir)
	c := NewCollector(dir)
	got := c.Collect()
	if _, ok := versionOf(t, got, ComponentRootfsFormats); ok {
		t.Fatal("a collector without WithRootfsFormatProbe must not report cubelet-rootfs-formats")
	}
}

func TestCollectorWithProbeReportsRootfsFormats(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir)
	mkKernelLayout(t, dir, "vmlinux-bm")

	probe := &RootfsFormatProbe{
		TemplateDir: func() string { return dir },
		Reflink:     func(string) error { return nil },
		Arch:        "amd64",
		Kernels:     map[string]string{"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": "test bm"},
	}
	c := NewCollector(dir).WithRootfsFormatProbe(probe)
	got := c.Collect()
	v, ok := versionOf(t, got, ComponentRootfsFormats)
	if !ok {
		t.Fatal("a collector with WithRootfsFormatProbe must report cubelet-rootfs-formats")
	}
	if v.Version != RootfsFormatsExt4Erofs || v.Source != SourceProbe {
		t.Fatalf("cubelet-rootfs-formats = %+v, want ext4,erofs from source probe", v)
	}
}

// The kernel digest used to decide the format comes from
// cube-kernel-scf/version.json's active variant when it is present.
func TestActiveKernelDigestFromVersionJSON(t *testing.T) {
	dir := t.TempDir()
	mkKernelLayout(t, dir, "vmlinux-bm")
	kernelJSON := `{
  "schema_version": 1,
  "variants": {
    "bm": {"version": "1.0", "digest_sha256": "sha256:fromjson000000000000000000000000000000000000000000000000000000"}
  }
}`
	if err := os.WriteFile(filepath.Join(dir, "cube-kernel-scf", "version.json"), []byte(kernelJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	c := NewCollector(dir)
	variant, digest := c.activeKernelDigestLocked()
	if variant != "bm" || digest != "sha256:fromjson000000000000000000000000000000000000000000000000000000" {
		t.Fatalf("activeKernelDigestLocked = %q, %q; want bm, the json digest", variant, digest)
	}
}

// Without a kernel version.json, the digest falls back to the release
// manifest's vmlinux_digest_sha256 (bm) or vmlinux_pvm_digest_sha256 (pvm).
func TestActiveKernelDigestFallsBackToManifest(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir)
	mkKernelLayout(t, dir, "vmlinux-pvm")
	c := NewCollector(dir)
	variant, digest := c.activeKernelDigestLocked()
	if variant != "pvm" || digest != "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" {
		t.Fatalf("activeKernelDigestLocked = %q, %q; want pvm, the manifest pvm digest", variant, digest)
	}
}

// An unresolved active variant still reports bm from the manifest digest
// (matching kernelVersionLocked's own fallback), not an empty pair.
func TestActiveKernelDigestUnresolvedVariantFallsBackToBM(t *testing.T) {
	dir := t.TempDir()
	writeManifest(t, dir)
	c := NewCollector(dir)
	variant, digest := c.activeKernelDigestLocked()
	if variant != "bm" || digest != "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("activeKernelDigestLocked = %q, %q; want bm with the manifest's bm digest (unresolved variant defaults to bm)", variant, digest)
	}
}

// With no manifest and no kernel version.json, the digest cannot be told at
// all.
func TestActiveKernelDigestNothingAvailable(t *testing.T) {
	dir := t.TempDir()
	c := NewCollector(dir)
	variant, digest := c.activeKernelDigestLocked()
	if variant != "" || digest != "" {
		t.Fatalf("activeKernelDigestLocked = %q, %q; want both empty with nothing to read", variant, digest)
	}
}
