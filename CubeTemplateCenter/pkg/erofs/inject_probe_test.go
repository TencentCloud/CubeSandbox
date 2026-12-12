// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofs

import (
	"archive/tar"
	"errors"
	"strings"
	"testing"
)

func symlinkEntry(target string) *injectEntry {
	return &injectEntry{hdr: tar.Header{Typeflag: tar.TypeSymlink, Linkname: target}}
}

// hardLinkEntry is a tar hard link (TypeLink) entry pointing at linkname.
func hardLinkEntry(linkname string) *injectEntry {
	return &injectEntry{hdr: tar.Header{Typeflag: tar.TypeLink, Linkname: linkname}}
}

// regularEntry is a captured regular file with data, as mergedView.apply
// would store it after a hard link to it was resolved against capture.
func regularEntry(data string) *injectEntry {
	return &injectEntry{hdr: tar.Header{Typeflag: tar.TypeReg}, data: []byte(data)}
}

// assertInjectLinkOutsideAdvice checks that err carries the advice
// (injectLinkOutsideHelp), which is about the image and names no rootfs
// format.
func assertInjectLinkOutsideAdvice(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrInjectLinkOutside) {
		t.Fatalf("error = %v, want ErrInjectLinkOutside", err)
	}
	if !strings.Contains(err.Error(), injectLinkOutsideHelp) {
		t.Fatalf("error %q does not carry the current advice %q", err, injectLinkOutsideHelp)
	}
	if strings.Contains(err.Error(), "ext4") {
		t.Fatalf("error %q mentions ext4; the advice is about the image", err)
	}
}

// TestResolveProbeAbsoluteLinkOutsidePaths mirrors a Nix-style image: the
// bundle directory is a symlink into /nix/store, outside every inject path.
func TestResolveProbeAbsoluteLinkOutsidePaths(t *testing.T) {
	c := newInjectCapture(InjectSpec{Paths: []string{"etc/ssl", "etc/pki"}})
	v := mergedView{
		"etc/ssl/certs": symlinkEntry("/nix/store/abc123-nss-cacert/etc/ssl/certs"),
	}
	err := v.checkProbes(c, []string{"etc/ssl/certs/ca-certificates.crt"})
	assertInjectLinkOutsideAdvice(t, err)
}

// TestResolveProbeRelativeLinkOutsidePaths mirrors an openSUSE/SLES style
// image: the bundle directory is a relative symlink that climbs out of Paths.
func TestResolveProbeRelativeLinkOutsidePaths(t *testing.T) {
	c := newInjectCapture(InjectSpec{Paths: []string{"etc/ssl", "etc/pki"}})
	v := mergedView{
		"etc/ssl/certs": symlinkEntry("../../var/lib/ca-certificates/pem"),
	}
	err := v.checkProbes(c, []string{"etc/ssl/certs/ca-certificates.crt"})
	assertInjectLinkOutsideAdvice(t, err)
}

// TestResolveProbeLinkOnIntermediateLevelInsidePaths mirrors a Fedora style
// image: the bundle directory is a symlink, but its target stays under
// another inject path (etc/pki), so the probe resolves cleanly.
func TestResolveProbeLinkOnIntermediateLevelInsidePaths(t *testing.T) {
	c := newInjectCapture(InjectSpec{Paths: []string{"etc/ssl", "etc/pki"}})
	v := mergedView{
		"etc/ssl/certs": symlinkEntry("/etc/pki/tls/certs"),
	}
	if err := v.checkProbes(c, []string{"etc/ssl/certs/ca-certificates.crt"}); err != nil {
		t.Fatalf("checkProbes: %v, want nil (link target stays inside Paths)", err)
	}
}

// TestResolveProbeChainLeavesOnSecondHop checks a link chain whose first hop
// stays inside Paths but whose second hop leaves it; the failure must still
// be caught.
func TestResolveProbeChainLeavesOnSecondHop(t *testing.T) {
	c := newInjectCapture(InjectSpec{Paths: []string{"a", "x"}})
	v := mergedView{
		"a":   symlinkEntry("/x"),
		"x/b": symlinkEntry("/outside/b"),
	}
	err := v.checkProbes(c, []string{"a/b/c"})
	if !errors.Is(err, ErrInjectLinkOutside) {
		t.Fatalf("checkProbes error = %v, want ErrInjectLinkOutside (second hop leaves Paths)", err)
	}
}

// TestResolveProbeChainStaysInsidePaths is the positive counterpart: every
// hop of a multi-level link chain stays inside Paths, so the probe passes.
func TestResolveProbeChainStaysInsidePaths(t *testing.T) {
	c := newInjectCapture(InjectSpec{Paths: []string{"a", "x", "y"}})
	v := mergedView{
		"a":   symlinkEntry("/x"),
		"x/b": symlinkEntry("/y/b"),
	}
	if err := v.checkProbes(c, []string{"a/b/c"}); err != nil {
		t.Fatalf("checkProbes: %v, want nil (every hop stays inside Paths)", err)
	}
}

// TestResolveProbeLinkLoopFails checks that a symbolic link loop fails
// instead of hanging the build, mirroring the kernel's own link limit.
func TestResolveProbeLinkLoopFails(t *testing.T) {
	c := newInjectCapture(InjectSpec{Paths: []string{"a", "b"}})
	v := mergedView{
		"a": symlinkEntry("/b"),
		"b": symlinkEntry("/a"),
	}
	err := v.checkProbes(c, []string{"a"})
	if !errors.Is(err, ErrInjectLinkOutside) {
		t.Fatalf("checkProbes error = %v, want ErrInjectLinkOutside (link loop)", err)
	}
}

// TestCheckProbesRejectsProbeNotUnderPaths checks the guard on the probe
// list itself: every probe must be under one of Paths.
func TestCheckProbesRejectsProbeNotUnderPaths(t *testing.T) {
	c := newInjectCapture(InjectSpec{Paths: []string{"etc/ssl"}})
	v := mergedView{}
	err := v.checkProbes(c, []string{"usr/bin/foo"})
	if err == nil {
		t.Fatal("checkProbes = nil, want an error (probe not under Paths)")
	}
}

// TestResolveProbeDotDotCannotClimbAboveRoot checks that a relative link
// target with more ".." segments than its depth cannot escape the rootfs
// root; the resolved path is then (correctly) outside Paths and rejected.
func TestResolveProbeDotDotCannotClimbAboveRoot(t *testing.T) {
	c := newInjectCapture(InjectSpec{Paths: []string{"etc/ssl"}})
	v := mergedView{
		"etc/ssl/certs": symlinkEntry("../../../../../etc/other"),
	}
	err := v.checkProbes(c, []string{"etc/ssl/certs/ca-certificates.crt"})
	if !errors.Is(err, ErrInjectLinkOutside) {
		t.Fatalf("checkProbes error = %v, want ErrInjectLinkOutside", err)
	}
}

func TestLinkTargetPath(t *testing.T) {
	tests := []struct {
		name, p, target, want string
	}{
		{"absolute", "etc/ssl/certs", "/nix/store/x/etc/ssl/certs", "nix/store/x/etc/ssl/certs"},
		{"relative sibling", "etc/ssl/certs", "../pki/certs", "etc/pki/certs"},
		{"relative dotdot above root clamps", "etc/ssl/certs", "../../../../outside", "outside"},
		{"relative same dir", "etc/ssl/certs", "certs2", "etc/ssl/certs2"},
		// Pins that ".." is resolved lexically against the link's own
		// directory, not against where an intermediate symlink on the way
		// there would have led the kernel: the link sits at a/b/c (directory
		// a/b), and "../x" from there is a/x regardless of what a/b
		// resolves to if it were itself a link.
		{"dotdot resolved lexically against the link's directory", "a/b/c", "../x", "a/x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := linkTargetPath(tt.p, tt.target); got != tt.want {
				t.Errorf("linkTargetPath(%q, %q) = %q, want %q", tt.p, tt.target, got, tt.want)
			}
		})
	}
}

// TestResolveProbeHardLinkToCapturedFileIsFine checks that a probe reaching
// a hard link whose target is a captured (regular) file resolves without
// error: mergedView.apply already rewrote such a link into a plain regular
// entry carrying the target's data, so there is nothing left to flag.
func TestResolveProbeHardLinkToCapturedFileIsFine(t *testing.T) {
	c := newInjectCapture(InjectSpec{Paths: []string{"etc/ssl"}})
	v := mergedView{
		// What apply() would have produced: the hard link already resolved
		// into a regular entry carrying the target's content.
		"etc/ssl/certs/ca-certificates.crt": regularEntry("captured bundle content"),
	}
	if err := v.checkProbes(c, []string{"etc/ssl/certs/ca-certificates.crt"}); err != nil {
		t.Fatalf("checkProbes: %v, want nil (hard link resolved to captured content)", err)
	}
}

// TestResolveProbeHardLinkToUncapturedFileFails mirrors apply()'s own
// contentOutside marking: a hard link whose target is not a captured file
// stays as an unmaterialized entry with contentOutside set, and the probe
// must fail on it with the hard-link-specific message.
func TestResolveProbeHardLinkToUncapturedFileFails(t *testing.T) {
	c := newInjectCapture(InjectSpec{Paths: []string{"etc/ssl"}})
	v := mergedView{
		"etc/ssl/certs/ca-certificates.crt": {
			hdr:            tar.Header{Typeflag: tar.TypeLink, Linkname: "usr/share/ca-certificates/bundle.crt"},
			contentOutside: true,
		},
	}
	err := v.checkProbes(c, []string{"etc/ssl/certs/ca-certificates.crt"})
	assertInjectLinkOutsideAdvice(t, err)
	if !strings.Contains(err.Error(), "is a hard link to") {
		t.Fatalf("error %q does not identify the problem as a hard link", err)
	}
}

// TestResolveProbeHardLinkOffProbePathDoesNotMatter checks that a hard link
// whose content is outside Paths does not fail the build when it is not on
// any probe path: checkProbes only resolves the paths Apply actually reads
// or writes, not every entry the merged view happens to hold.
func TestResolveProbeHardLinkOffProbePathDoesNotMatter(t *testing.T) {
	c := newInjectCapture(InjectSpec{Paths: []string{"etc/ssl"}})
	v := mergedView{
		"etc/ssl/certs/ca-certificates.crt": regularEntry("captured bundle content"),
		"etc/ssl/unrelated.crt": {
			hdr:            tar.Header{Typeflag: tar.TypeLink, Linkname: "usr/share/ca-certificates/other.crt"},
			contentOutside: true,
		},
	}
	if err := v.checkProbes(c, []string{"etc/ssl/certs/ca-certificates.crt"}); err != nil {
		t.Fatalf("checkProbes: %v, want nil (the outside hard link is not on the probe path)", err)
	}
}
