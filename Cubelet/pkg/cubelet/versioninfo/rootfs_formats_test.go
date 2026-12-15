// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package versioninfo

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

const testKernelDigest = "sha256:665d550c5eedb5652259156501032a82f8a7b2d52cfbbfc506cce5dda9f64bdf"

func newTestProbe(dir string) *RootfsFormatProbe {
	return &RootfsFormatProbe{
		TemplateDir: func() string { return dir },
		Reflink:     func(string) error { return nil },
		// Every test stubs the inventory scan: without this, Formats would
		// scan templatetypes.DefaultVersionedBaseDir (/data/cubelet/root/...)
		// on the test host, which is not there and not meant to be.
		InventoryKernelKeys: func() []string { return nil },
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
		TemplateDir:         func() string { return dir },
		Reflink:             func(string) error { calls++; return nil },
		ReflinkInterval:     time.Hour,
		Arch:                "amd64",
		InventoryKernelKeys: func() []string { return nil },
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
		TemplateDir:         func() string { return "" },
		Arch:                "amd64",
		InventoryKernelKeys: func() []string { return nil },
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
	p := &RootfsFormatProbe{TemplateDir: func() string { return dir }, Arch: "amd64", InventoryKernelKeys: func() []string { return nil }}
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
		TemplateDir:         func() string { return dir },
		Reflink:             func(string) error { return nil },
		Arch:                "amd64",
		Kernels:             map[string]string{"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": "test bm"},
		InventoryKernelKeys: func() []string { return nil },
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

// --- ParseKernelDigests ---

func TestParseKernelDigests(t *testing.T) {
	d1 := "sha256:" + strings.Repeat("1", 64)
	d2 := "sha256:" + strings.Repeat("2", 64)
	for _, tc := range []struct {
		name        string
		raw         string
		wantDigests []string
		wantInvalid []string
	}{
		{name: "empty string", raw: "", wantDigests: nil, wantInvalid: nil},
		{name: "one valid", raw: d1, wantDigests: []string{d1}, wantInvalid: nil},
		{
			name:        "several with spaces and empty entries",
			raw:         " " + d1 + " , ,  " + d2 + ",",
			wantDigests: []string{d1, d2},
			wantInvalid: nil,
		},
		{
			name:        "uppercase hex and SHA256 prefix normalized to lowercase",
			raw:         strings.ToUpper(d1),
			wantDigests: []string{d1},
			wantInvalid: nil,
		},
		{
			name:        "duplicates removed",
			raw:         d1 + "," + d1,
			wantDigests: []string{d1},
			wantInvalid: nil,
		},
		{
			name:        "duplicates removed after lowercasing",
			raw:         d1 + "," + strings.ToUpper(d1),
			wantDigests: []string{d1},
			wantInvalid: nil,
		},
		{
			name: "malformed entries kept verbatim, valid ones kept too",
			raw: "no-prefix," + d1 + ",md5:" + strings.Repeat("a", 32) + "," +
				"sha256:" + strings.Repeat("a", 63) + "," + "sha256:" + strings.Repeat("a", 65) + "," +
				"sha256:" + strings.Repeat("g", 64),
			wantDigests: []string{d1},
			wantInvalid: []string{
				"no-prefix", "md5:" + strings.Repeat("a", 32),
				"sha256:" + strings.Repeat("a", 63), "sha256:" + strings.Repeat("a", 65),
				"sha256:" + strings.Repeat("g", 64),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			digests, invalid := ParseKernelDigests(tc.raw)
			if !equalStrings(digests, tc.wantDigests) {
				t.Errorf("digests = %v, want %v", digests, tc.wantDigests)
			}
			if !equalStrings(invalid, tc.wantInvalid) {
				t.Errorf("invalid = %v, want %v", invalid, tc.wantInvalid)
			}
		})
	}
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	g := append([]string(nil), got...)
	w := append([]string(nil), want...)
	sort.Strings(g)
	sort.Strings(w)
	for i := range g {
		if g[i] != w[i] {
			return false
		}
	}
	return true
}

// --- ApplyEnv ---

func fakeGetenv(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestApplyEnvSetsExtraKernels(t *testing.T) {
	p := &RootfsFormatProbe{}
	digest := "sha256:" + strings.Repeat("a", 64)
	p.ApplyEnv(fakeGetenv(map[string]string{EnvExtraKernelDigests: digest}))
	if _, ok := p.ExtraKernels[digest]; !ok || len(p.ExtraKernels) != 1 {
		t.Fatalf("ExtraKernels = %v, want exactly {%s: ...}", p.ExtraKernels, digest)
	}
}

func TestApplyEnvLogsAndIgnoresMalformedDigests(t *testing.T) {
	p := &RootfsFormatProbe{}
	var logs []string
	p.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	p.ApplyEnv(fakeGetenv(map[string]string{EnvExtraKernelDigests: "not-a-digest"}))
	if len(p.ExtraKernels) != 0 {
		t.Fatalf("ExtraKernels = %v, want empty: the only entry was malformed", p.ExtraKernels)
	}
	found := false
	for _, l := range logs {
		if strings.Contains(l, EnvExtraKernelDigests) {
			found = true
		}
	}
	if !found {
		t.Fatalf("logs = %v, want one naming %s", logs, EnvExtraKernelDigests)
	}
}

func TestApplyEnvCalledAgainWithEmptyValueClearsExtraKernels(t *testing.T) {
	p := &RootfsFormatProbe{}
	digest := "sha256:" + strings.Repeat("a", 64)
	p.ApplyEnv(fakeGetenv(map[string]string{EnvExtraKernelDigests: digest}))
	if len(p.ExtraKernels) != 1 {
		t.Fatalf("ExtraKernels = %v, want one entry before clearing", p.ExtraKernels)
	}
	p.ApplyEnv(fakeGetenv(nil))
	if p.ExtraKernels != nil {
		t.Fatalf("ExtraKernels = %v, want nil after re-applying with no value", p.ExtraKernels)
	}
}

func TestApplyEnvAllowARM64Parsing(t *testing.T) {
	for _, tc := range []struct {
		raw        string
		wantAllow  bool
		wantLogged bool
	}{
		{raw: "1", wantAllow: true},
		{raw: "true", wantAllow: true},
		{raw: "0", wantAllow: false},
		{raw: "false", wantAllow: false},
		{raw: "", wantAllow: false},
		{raw: "yes-please", wantAllow: false, wantLogged: true},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			p := &RootfsFormatProbe{}
			var logs []string
			p.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
			p.ApplyEnv(fakeGetenv(map[string]string{EnvAllowARM64: tc.raw}))
			if p.AllowARM64 != tc.wantAllow {
				t.Fatalf("AllowARM64 = %v, want %v for raw %q", p.AllowARM64, tc.wantAllow, tc.raw)
			}
			logged := false
			for _, l := range logs {
				if strings.Contains(l, EnvAllowARM64) {
					logged = true
				}
			}
			if logged != tc.wantLogged {
				t.Fatalf("logged a line naming %s = %v, want %v (raw %q)", EnvAllowARM64, logged, tc.wantLogged, tc.raw)
			}
		})
	}
}

// --- Formats: ExtraKernels and AllowARM64 ---

func TestFormatsExtraKernelOnlyPassesOnAmd64(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "amd64"
	extra := "sha256:" + strings.Repeat("e", 64)
	p.ExtraKernels = map[string]string{extra: "test"}
	if formats, reason := p.Formats("bm", extra); formats != RootfsFormatsExt4Erofs || reason != "" {
		t.Fatalf("Formats = %q, %q; want ext4,erofs for a kernel only in ExtraKernels", formats, reason)
	}
}

func TestFormatsBuiltinKernelStillPassesWithExtraKernelsSet(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "amd64"
	p.ExtraKernels = map[string]string{"sha256:" + strings.Repeat("e", 64): "test"}
	if formats, reason := p.Formats("bm", testKernelDigest); formats != RootfsFormatsExt4Erofs || reason != "" {
		t.Fatalf("Formats = %q, %q; want the built-in kernel to still pass (ExtraKernels appends, not replaces)", formats, reason)
	}
}

func TestFormatsARM64BlockedWithoutAllowARM64(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "arm64"
	extra := "sha256:" + strings.Repeat("e", 64)
	p.ExtraKernels = map[string]string{extra: "test"}
	formats, reason := p.Formats("bm", extra)
	if formats != RootfsFormatsExt4 || reason == "" {
		t.Fatalf("Formats = %q, %q; want ext4 only, with a reason", formats, reason)
	}
	if !strings.Contains(reason, EnvAllowARM64) {
		t.Fatalf("reason %q must name %s", reason, EnvAllowARM64)
	}
}

func TestFormatsARM64WithAllowARM64AndListedKernel(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "arm64"
	p.AllowARM64 = true
	extra := "sha256:" + strings.Repeat("e", 64)
	p.ExtraKernels = map[string]string{extra: "test"}
	if formats, reason := p.Formats("bm", extra); formats != RootfsFormatsExt4Erofs || reason != "" {
		t.Fatalf("Formats = %q, %q; want ext4,erofs for arm64 with AllowARM64 and a listed kernel", formats, reason)
	}
}

func TestFormatsARM64WithAllowARM64AndUnlistedKernelIsBlockedByKernelGate(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "arm64"
	p.AllowARM64 = true
	formats, reason := p.Formats("bm", "sha256:"+strings.Repeat("f", 64))
	if formats != RootfsFormatsExt4 || reason == "" {
		t.Fatalf("Formats = %q, %q; want ext4 only, blocked by the kernel gate", formats, reason)
	}
	if strings.Contains(reason, EnvAllowARM64) {
		t.Fatalf("reason %q names %s, but the architecture gate already passed; this must be the kernel gate", reason, EnvAllowARM64)
	}
}

func TestFormatsOtherArchWithAllowARM64IsStillBlocked(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "riscv64"
	p.AllowARM64 = true
	extra := "sha256:" + strings.Repeat("e", 64)
	p.ExtraKernels = map[string]string{extra: "test"}
	formats, reason := p.Formats("bm", extra)
	if formats != RootfsFormatsExt4 || reason == "" {
		t.Fatalf("Formats = %q, %q; want ext4 only: AllowARM64 must not open any other architecture", formats, reason)
	}
}

// --- NewRootfsFormatProbe reads the real environment ---

func TestNewRootfsFormatProbeReadsRealEnvironment(t *testing.T) {
	digest := "sha256:" + strings.Repeat("e", 64)
	t.Setenv(EnvExtraKernelDigests, digest)
	t.Setenv(EnvAllowARM64, "true")

	p := NewRootfsFormatProbe(func() string { return "" })
	if _, ok := p.ExtraKernels[digest]; !ok {
		t.Fatalf("ExtraKernels = %v, want it to carry %s from the environment", p.ExtraKernels, digest)
	}
	if !p.AllowARM64 {
		t.Fatal("AllowARM64 = false, want true from the environment")
	}
}

// --- InventoryKernelKeys ---

func TestInventoryKernelKeys(t *testing.T) {
	base := t.TempDir()
	kernelDir := filepath.Join(base, "cube-kernel-scf")

	mkEntry := func(name string, makeVmlinux bool) {
		dir := filepath.Join(kernelDir, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if makeVmlinux {
			if err := os.WriteFile(filepath.Join(dir, "vmlinux"), []byte("k"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	mkEntry("sha256-aaaaaaaaaaaa", true)
	mkEntry("sha256-bbbbbbbbbbbb", false) // no vmlinux: must be skipped.
	mkEntry(".hidden-dir", true)          // hidden: must be skipped.

	// A vmlinux that is a symlink to a regular file elsewhere still counts.
	target := filepath.Join(base, "real-vmlinux")
	if err := os.WriteFile(target, []byte("k"), 0o644); err != nil {
		t.Fatal(err)
	}
	mkEntry("sha256-cccccccccccc", false)
	if err := os.Symlink(target, filepath.Join(kernelDir, "sha256-cccccccccccc", "vmlinux")); err != nil {
		t.Fatal(err)
	}

	// A regular file next to the entry directories (not a directory itself)
	// must be skipped.
	if err := os.WriteFile(filepath.Join(kernelDir, "not-a-dir"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := InventoryKernelKeys(base)
	sort.Strings(got)
	want := []string{"sha256-aaaaaaaaaaaa", "sha256-cccccccccccc"}
	if !equalStrings(got, want) {
		t.Fatalf("InventoryKernelKeys = %v, want %v", got, want)
	}
}

func TestInventoryKernelKeysMissingDir(t *testing.T) {
	if got := InventoryKernelKeys(filepath.Join(t.TempDir(), "does-not-exist")); got != nil {
		t.Fatalf("InventoryKernelKeys = %v, want nil for a missing inventory directory", got)
	}
}

// --- KernelDigestVerified / KernelKeyVerified ---

func TestKernelDigestVerified(t *testing.T) {
	builtin := "sha256:" + strings.Repeat("1", 64)
	extra := "sha256:" + strings.Repeat("2", 64)
	p := &RootfsFormatProbe{Kernels: map[string]string{builtin: "builtin"}, ExtraKernels: map[string]string{extra: "extra"}}

	if !p.KernelDigestVerified(builtin) {
		t.Error("a built-in (Kernels) digest must be verified")
	}
	if !p.KernelDigestVerified(strings.ToUpper(builtin)) {
		t.Error("KernelDigestVerified must be case-insensitive")
	}
	if !p.KernelDigestVerified(extra) {
		t.Error("an ExtraKernels digest must be verified")
	}
	if p.KernelDigestVerified("sha256:" + strings.Repeat("9", 64)) {
		t.Error("an unlisted digest must not be verified")
	}
	if p.KernelDigestVerified("") {
		t.Error("an empty digest must not be verified")
	}
}

func TestKernelKeyVerified(t *testing.T) {
	builtin := "sha256:" + strings.Repeat("1", 64)
	extra := "sha256:" + strings.Repeat("2", 64)
	p := &RootfsFormatProbe{Kernels: map[string]string{builtin: "builtin"}, ExtraKernels: map[string]string{extra: "extra"}}

	if !p.KernelKeyVerified("sha256-" + strings.Repeat("1", 12)) {
		t.Error("the inventory key of a built-in digest must be verified")
	}
	if !p.KernelKeyVerified("sha256-" + strings.Repeat("2", 12)) {
		t.Error("the inventory key of an ExtraKernels digest must be verified")
	}
	if p.KernelKeyVerified("sha256-" + strings.Repeat("9", 12)) {
		t.Error("a key matching no verified digest must not be verified")
	}
	if p.KernelKeyVerified("") {
		t.Error("an empty key must not be verified")
	}
}

// --- Formats with the component inventory ---

func TestFormatsActiveUnverifiedButInventoryHasAVerifiedKey(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "amd64"
	verified := "sha256:" + strings.Repeat("3", 64)
	p.Kernels = map[string]string{verified: "verified"}
	p.InventoryKernelKeys = func() []string { return []string{"sha256-" + strings.Repeat("3", 12)} }

	formats, reason := p.Formats("bm", "sha256:"+strings.Repeat("9", 64)) // active kernel is not verified.
	if formats != RootfsFormatsExt4Erofs || reason != "" {
		t.Fatalf("Formats = %q, %q; want ext4,erofs: the inventory holds a verified kernel", formats, reason)
	}
}

func TestFormatsActiveVerifiedAndInventoryEmpty(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "amd64"
	p.InventoryKernelKeys = func() []string { return nil }
	if formats, reason := p.Formats("bm", testKernelDigest); formats != RootfsFormatsExt4Erofs || reason != "" {
		t.Fatalf("Formats = %q, %q; want ext4,erofs: the active kernel alone is enough", formats, reason)
	}
}

func TestFormatsNeitherActiveNorInventoryVerifiedMentionsTheInventory(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "amd64"
	p.InventoryKernelKeys = func() []string { return []string{"sha256-" + strings.Repeat("9", 12)} }

	formats, reason := p.Formats("bm", "sha256:"+strings.Repeat("8", 64))
	if formats != RootfsFormatsExt4 || reason == "" {
		t.Fatalf("Formats = %q, %q; want ext4 only, with a reason", formats, reason)
	}
	if !strings.Contains(reason, "inventory") {
		t.Fatalf("reason %q must mention the component inventory", reason)
	}
}

func TestFormatsInventoryKeyOfAnUnverifiedKernelDoesNotOpenErofs(t *testing.T) {
	p := newTestProbe(t.TempDir())
	p.Arch = "amd64"
	// The inventory lists a kernel, but it is not in the verified set.
	p.InventoryKernelKeys = func() []string { return []string{"sha256-" + strings.Repeat("7", 12)} }

	formats, reason := p.Formats("bm", "sha256:"+strings.Repeat("6", 64))
	if formats != RootfsFormatsExt4 || reason == "" {
		t.Fatalf("Formats = %q, %q; want ext4 only: the inventory kernel is not verified", formats, reason)
	}
}

// --- NodeRootfsFormatProbe ---

func TestNodeRootfsFormatProbeReturnsTheSamePointerTwice(t *testing.T) {
	p1 := NodeRootfsFormatProbe()
	p2 := NodeRootfsFormatProbe()
	if p1 != p2 {
		t.Fatalf("NodeRootfsFormatProbe returned different pointers: %p != %p", p1, p2)
	}
}

// --- Collector.ActiveKernel ---

func TestCollectorActiveKernelMatchesTheInternalComputation(t *testing.T) {
	dir := t.TempDir()
	mkKernelLayout(t, dir, "vmlinux-pvm")
	kernelJSON := `{
  "schema_version": 1,
  "variants": {
    "pvm": {"version": "1.0", "digest_sha256": "sha256:fromjson111111111111111111111111111111111111111111111111111111"}
  }
}`
	if err := os.WriteFile(filepath.Join(dir, "cube-kernel-scf", "version.json"), []byte(kernelJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	c := NewCollector(dir)
	wantVariant, wantDigest := c.activeKernelDigestLocked()
	gotVariant, gotDigest := c.ActiveKernel()
	if gotVariant != wantVariant || gotDigest != wantDigest {
		t.Fatalf("ActiveKernel = %q, %q; want %q, %q (activeKernelDigestLocked)", gotVariant, gotDigest, wantVariant, wantDigest)
	}
	if wantVariant != "pvm" || wantDigest != "sha256:fromjson111111111111111111111111111111111111111111111111111111" {
		t.Fatalf("test setup sanity check failed: got %q, %q", wantVariant, wantDigest)
	}
}
