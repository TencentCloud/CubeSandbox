// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package cube_egress_ca bakes the CubeEgress root CA into a sandbox
// rootfs directory at template-build time. See
// design/cube-egress-ca-bake.md for the rationale and contract.
//
// What "bake" means here: append the CA to whichever ca-bundle files
// already exist in the rootfs (Debian/Ubuntu, Alpine, RHEL/Fedora,
// etc.) and drop a copy of the CA into the canonical anchor directories
// for whichever distro families have one. We deliberately do NOT exec
// `update-ca-certificates` / `update-ca-trust` inside the rootfs: that
// would require the rootfs's binaries to be runnable on the host
// (matching arch, or qemu-static + binfmt_misc), which is fragile and
// adds runtime deps. Appending to the bundle file is what those tools
// already produce; we do the same writes ourselves and call it done.
//
// Idempotence: bake matches existing bundle entries by decoded DER
// bytes, not raw text. A re-bake of the same rootfs with the same CA
// is a no-op even after intervening whitespace / newline shifts. This
// matters because buildRootfsArtifact's redo path may re-enter the
// bake on the same directory.
//
// Append vs. replace: ALWAYS append. The image bundle already contains
// Mozilla's public CA list; replacing it would break trust for every
// public HTTPS endpoint a workload talks to. PEM bundles are designed
// to be concatenated.
//
// Bundle seeding: an image that ships no ca-bundle file (e.g.
// gcr.io/distroless/static, FROM scratch, or an anchor-only rootfs)
// has no PEM bundle for application runtimes. Rather than fail the build,
// we *seed* the canonical bundle path (seedBundlePath) from scratch with
// just the CubeEgress root. This is safe and sufficient precisely
// because CubeEgress is the egress MITM: it re-signs every outbound TLS
// connection with this root, so the workload only needs to trust this
// one CA — it does not need the public Mozilla set (egress to the wider
// internet is brokered by CubeEgress, not made directly). Seeding only
// kicks in when no usable bundle exists, so it never clobbers a bundle
// containing an image's own roots.
package cube_egress_ca

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Result describes the outcome of a bake. Callers persist these onto
// the RootfsArtifact row for audit / debug.
type Result struct {
	// BundlePath is the absolute in-guest path of a bundle containing the CA.
	// It is also set for an idempotent bake; anchor directories alone are not
	// usable by runtimes that consume a PEM bundle directly.
	BundlePath string

	// Baked is true iff at least one bundle or anchor write (or seed)
	// succeeded this pass. A baked=false result with no error means
	// every target was already up-to-date (idempotent no-op); the caller
	// decides whether that's acceptable based on context.
	Baked bool

	// TargetsWritten counts the bundle and anchor locations that were
	// actually written to this pass (new append, new anchor, or fresh
	// seed). Idempotent skips ("already there") are NOT counted because
	// no write occurred. The exact number is informational; downstream
	// alarms should care about Baked + the err path, not this number.
	TargetsWritten int

	// Fingerprint is hex(sha256(caPEMBlock.Bytes)) — derived from the
	// DER, not the textual PEM, so cosmetic differences (line endings,
	// trailing whitespace) don't change the fingerprint.
	//
	// Used by CubeMaster's reuse-cache logic so that rotating the host
	// CA invalidates artifacts baked with the old one (see
	// buildTemplateSpecFingerprint).
	Fingerprint string

	// SkippedReasons records human-readable reasons each candidate
	// target was skipped (file missing, dir missing, idempotent
	// no-op). Surfaced via the cubemastercli template info command for
	// triage; not load-bearing for any decision.
	SkippedReasons []string

	// Seeded is true iff the bake created a fresh ca-bundle from scratch
	// at seedBundlePath because the image carried no usable PEM bundle,
	// including images with only anchor directories. When Seeded is true,
	// Baked is also true. Surfaced in the bake log line for diagnostics; not persisted
	// separately to the DB because Baked + TargetsWritten + image
	// metadata are sufficient to infer how the trust root landed.
	Seeded bool
}

// AnchorFileName is the basename used for the dropped anchor copy,
// regardless of distro. Matches the file name used elsewhere in the
// project for the CubeEgress root.
const AnchorFileName = "cube-egress-root.crt"

// bundleFiles is the closed list of ca-bundle files we append to. Each is
// tried independently; the first usable bundle becomes BundlePath for
// application runtimes. Paths are relative to rootfsDir.
var bundleFiles = []string{
	// Debian/Ubuntu, also Alpine when ca-certificates is installed.
	"etc/ssl/certs/ca-certificates.crt",

	// RHEL/Fedora/CentOS modern ca-trust extracted bundle.
	"etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",

	// RHEL legacy / Amazon Linux 2.
	"etc/pki/tls/certs/ca-bundle.crt",
}

// anchorDirs is the closed list of "drop-in" directories where the
// distro's update-ca-* tools look for new roots to add. Dropping a
// copy here lets a future runtime invocation of update-ca-* (e.g. by
// a workload that runs apt install some-package and triggers a
// post-install hook) pick the CA up too.
var anchorDirs = []string{
	"usr/local/share/ca-certificates",  // Debian/Ubuntu
	"etc/pki/ca-trust/source/anchors",  // RHEL/Fedora/CentOS
	"etc/ca-certificates/trust-source", // Arch
}

// seedBundlePath is the bundle file we *create* from scratch when an
// image has no usable PEM bundle, even if it has anchor directories. It is the
// Debian/Ubuntu canonical path, which is also Go's first-choice probe
// location (crypto/x509) and the value distroless images point
// SSL_CERT_FILE at — so seeding here is picked up by the widest set of
// runtimes. It is intentionally identical to bundleFiles[0]: the append
// pass runs first and, on an image without a bundle, records it "missing"; the
// seed pass then creates it.
const seedBundlePath = "etc/ssl/certs/ca-certificates.crt"

// symlinkHopLimit matches Linux's SYMLOOP_MAX: a symlink chain longer
// than 40 hops cannot be resolved and is rejected, mirroring ELOOP.
const symlinkHopLimit = 40

// errDanglingSymlink reports a symlink whose target does not exist
// inside the rootfs. The target may well exist on the build host — that
// must not matter: the host is never consulted during resolution.
var errDanglingSymlink = errors.New("cube_egress_ca: symlink dangling inside the rootfs")

// containedInRoot reports whether fs is cleanRoot itself or a path under it.
func containedInRoot(cleanRoot, fs string) bool {
	if cleanRoot == string(os.PathSeparator) {
		return true
	}
	return fs == cleanRoot || strings.HasPrefix(fs, cleanRoot+string(os.PathSeparator))
}

// Bake runs against rootfsDir, applying caPEM to every bundle/anchor
// location it finds. Returns the structured Result plus an error iff
// the bake encountered a *hard* failure: i.e. either some target had a
// chance to be written and the write failed (so the result is
// partially mutated and we don't want to silently leave it that way),
// or the input PEM is itself invalid. Targets that simply don't exist
// in this image are NOT errors — they're recorded in
// Result.SkippedReasons.
//
// Images without a usable PEM bundle, including anchor-only rootfs, are
// not skipped: Bake seeds seedBundlePath with the CA (Result.Seeded set)
// so the trust root still lands. See the package doc for why this is
// safe under the CubeEgress MITM model.
//
// Concurrency: not safe for parallel callers writing to the same
// rootfsDir. The artifact-build pipeline serializes per-rootfs builds
// upstream, so this is fine.
func Bake(rootfsDir string, caPEM []byte) (Result, error) {
	if rootfsDir == "" {
		return Result{}, errors.New("cube_egress_ca: rootfsDir is empty")
	}
	if info, err := os.Stat(rootfsDir); err != nil {
		return Result{}, fmt.Errorf("cube_egress_ca: stat rootfsDir %q: %w", rootfsDir, err)
	} else if !info.IsDir() {
		return Result{}, fmt.Errorf("cube_egress_ca: rootfsDir %q is not a directory", rootfsDir)
	}

	caBlock, fingerprint, err := parseCA(caPEM)
	if err != nil {
		return Result{}, err
	}
	canonical := pem.EncodeToMemory(caBlock)

	res := Result{Fingerprint: fingerprint}
	for _, rel := range bundleFiles {
		full, err := resolveUnderRootfs(rootfsDir, rel)
		if err != nil {
			return res, fmt.Errorf("cube_egress_ca: append %s: %w", rel, err)
		}
		written, reason, err := appendBundle(full, canonical, caBlock.Bytes)
		if err != nil {
			return res, fmt.Errorf("cube_egress_ca: append %s: %w", rel, err)
		}
		if written {
			res.TargetsWritten++
			res.Baked = true
		}
		if (written || reason == "present") && res.BundlePath == "" {
			res.BundlePath = "/" + rel
		}
		if reason != "" {
			res.SkippedReasons = append(res.SkippedReasons, rel+": "+reason)
		}
	}

	for _, rel := range anchorDirs {
		full, err := resolveUnderRootfs(rootfsDir, rel)
		if err != nil {
			return res, fmt.Errorf("cube_egress_ca: drop anchor in %s: %w", rel, err)
		}
		written, reason, err := dropAnchor(full, canonical)
		if err != nil {
			return res, fmt.Errorf("cube_egress_ca: drop anchor in %s: %w", rel, err)
		}
		if written {
			res.TargetsWritten++
			res.Baked = true
		}
		if reason != "" {
			res.SkippedReasons = append(res.SkippedReasons, rel+": "+reason)
		}
	}

	// A rootfs with only anchors still needs a PEM bundle for runtimes.
	// Seed only when no usable bundle was found; never replace existing roots.
	if res.BundlePath == "" {
		full, err := resolveUnderRootfs(rootfsDir, seedBundlePath)
		if err != nil {
			return res, fmt.Errorf("cube_egress_ca: seed %s: %w", seedBundlePath, err)
		}
		written, reason, err := seedBundle(full, canonical)
		if err != nil {
			return res, fmt.Errorf("cube_egress_ca: seed %s: %w", seedBundlePath, err)
		}
		if written {
			res.BundlePath = "/" + seedBundlePath
			res.TargetsWritten++
			res.Baked = true
			res.Seeded = true
			res.SkippedReasons = append(res.SkippedReasons,
				seedBundlePath+": seeded (image shipped no CA bundle)")
		} else if reason == "present" {
			res.BundlePath = "/" + seedBundlePath
		} else if reason != "" {
			res.SkippedReasons = append(res.SkippedReasons, seedBundlePath+": "+reason)
		}
	}

	return res, nil
}

// resolveUnderRootfs joins rel onto rootfsDir and resolves the path,
// verifying every existing component — including the final one — stays
// inside the rootfs.
//
// Resolution semantics:
//
//   - The verified root is the symlink-resolved rootfsDir (cleanRoot),
//     and every returned path is built from it, so a rootfsDir spelled
//     through symlinks compares like with like.
//   - Symlinks are resolved entirely inside the rootfs: absolute targets
//     are clamped at the guest root (leading ".." collapses at "/") and
//     rebased onto cleanRoot; relative targets join the symlink's own
//     directory in guest terms. The build host is never consulted — a
//     crafted image cannot steer resolution to host files, and host paths
//     reused by an image symlink are simply absent from the rootfs.
//   - A missing component ends the walk: the remainder is joined onto
//     the already-verified prefix instead of the raw path. Callers
//     create the remainder fresh (MkdirAll/WriteFile), and a raw join
//     could let MkdirAll traverse an earlier symlink into a location
//     that only partially exists, creating directories elsewhere.
//   - A symlink whose target is missing inside the rootfs (dangling)
//     keeps "missing" semantics: the remainder is joined onto the
//     rebased target, so a later MkdirAll creates the guest-visible
//     location inside the rootfs, mirroring what the guest itself
//     would see through the link.
//   - The final component is resolved too: callers Stat/Read/Write the
//     returned path, and an unresolved leaf symlink would let those
//     reach files outside the verified chain.
//
// The root is made absolute before resolution (so a "." root works), and
// any failure to resolve the root itself is an error — the walk has no
// fallback to the raw join it replaced, so a rootfs that cannot be
// resolved fails the bake instead of silently following image symlinks
// onto the build host.
func resolveUnderRootfs(rootfsDir, rel string) (string, error) {
	// Make the root absolute first: containedInRoot compares strings, so
	// a "." root never matches (Join(".", "etc") is "etc", not "./etc").
	absRoot, err := filepath.Abs(rootfsDir)
	if err != nil {
		return "", fmt.Errorf("cube_egress_ca: resolve rootfs %q: %w", rootfsDir, err)
	}
	cleanRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", fmt.Errorf("cube_egress_ca: resolve rootfs %q: %w", rootfsDir, err)
	}
	relParts := strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/")
	for _, part := range relParts {
		if part == ".." {
			return "", fmt.Errorf("path %q escapes rootfs %q lexically", rel, cleanRoot)
		}
	}
	resolvedFS := cleanRoot
	resolvedGuest := "/"
	hops := 0
	for i, part := range relParts {
		if part == "" || part == "." {
			continue
		}
		fs, guest, err := resolveGuestPath(cleanRoot, path.Join(resolvedGuest, part), &hops)
		if errors.Is(err, errDanglingSymlink) {
			// Dangling inside the rootfs: missing semantics for the
			// symlink itself, remainder created at the guest-visible
			// (rebased) target so callers stay inside the rootfs.
			joined := filepath.Join(append([]string{fs}, relParts[i+1:]...)...)
			if !containedInRoot(cleanRoot, joined) {
				return "", fmt.Errorf("symlink resolution escaped the rootfs: %q", rel)
			}
			return joined, nil
		}
		if err != nil {
			return "", err
		}
		resolvedFS, resolvedGuest = fs, guest
	}
	return resolvedFS, nil
}

// resolveGuestPath resolves guest — an absolute guest-space path — under
// cleanRoot, walking one component at a time. Each component is Lstat'ed
// on a path whose earlier components are already verified symlink-free,
// so the kernel never resolves an intermediate symlink for us; when a
// component is a symlink its target is clamped at the guest root
// (path.Clean collapses leading ".." at "/"), rebased onto cleanRoot,
// and re-walked the same way. Symlink resolutions are counted through
// hops and capped at symlinkHopLimit.
//
// Returns (fsPath, guestPath, nil) when every component exists and is
// symlink-free — fsPath is safe for direct use by the caller. Returns
// (fsPath, guestPath, errDanglingSymlink) when the guest path is missing
// inside the rootfs; fsPath is the full guest-visible location where the
// caller can create the remainder. Any fsPath handed back is asserted to
// stay under cleanRoot.
func resolveGuestPath(cleanRoot, guest string, hops *int) (string, string, error) {
walk:
	for {
		guest = path.Clean(guest)
		if !path.IsAbs(guest) {
			return "", "", errors.New("cube_egress_ca: guest path must be absolute")
		}
		parts := strings.Split(guest, "/")
		fs := cleanRoot
		for i := 1; i < len(parts); i++ {
			fs = filepath.Join(fs, parts[i])
			info, err := os.Lstat(fs)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					// Hand back the full guest-visible location; the
					// caller creates the remainder.
					fs = filepath.Join(cleanRoot, guest)
					if !containedInRoot(cleanRoot, fs) {
						return "", "", fmt.Errorf("symlink resolution escaped the rootfs: %q", guest)
					}
					return fs, guest, errDanglingSymlink
				}
				return "", "", err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				target, err := os.Readlink(fs)
				if err != nil {
					return "", "", err
				}
				*hops++
				if *hops > symlinkHopLimit {
					return "", "", fmt.Errorf("symlink chain too deep at %q (limit %d hops)", guest, symlinkHopLimit)
				}
				t := filepath.ToSlash(target)
				if path.IsAbs(t) {
					// Clamp at the guest root first: path.Clean collapses
					// leading ".." at "/", so the target can never climb
					// out of the guest namespace before it is rebased.
					guest = path.Clean(t)
				} else {
					// Resolve against the symlink's own directory, in
					// guest terms.
					guest = path.Join("/"+strings.Join(parts[1:i], "/"), t)
				}
				// The components that follow the symlink in the current
				// path continue past its target.
				guest = path.Join(guest, strings.Join(parts[i+1:], "/"))
				continue walk
			}
		}
		if !containedInRoot(cleanRoot, fs) {
			return "", "", fmt.Errorf("symlink resolution escaped the rootfs: %q", guest)
		}
		return fs, guest, nil
	}
}

// writeFileNotThroughSymlink writes data to path, refusing when path itself
// is a symlink: an image could ship <target>.cube-egress-tmp as a symlink
// to a build-host file, and os.WriteFile would follow it out of the rootfs.
func writeFileNotThroughSymlink(path string, data []byte, perm os.FileMode) error {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("cube_egress_ca: refusing to write through symlink %q", path)
	}
	return os.WriteFile(path, data, perm)
}

// parseCA validates that caPEM contains exactly one CERTIFICATE PEM
// block parseable as a real x509 cert, and returns it normalised. We
// reject empty / multi-cert / non-cert PEM up front because the
// invariant "the bake plants one root" is what the rest of the system
// assumes.
//
// fingerprint is hex(sha256(DER)) — using DER not the raw PEM means
// whitespace differences don't perturb it. This is the value plumbed
// into buildTemplateSpecFingerprint so a real CA rotation (different
// DER) invalidates the artifact cache while a cosmetic re-encoding of
// the same cert does not.
func parseCA(caPEM []byte) (*pem.Block, string, error) {
	if len(bytes.TrimSpace(caPEM)) == 0 {
		return nil, "", errors.New("cube_egress_ca: caPEM is empty")
	}
	block, rest := pem.Decode(caPEM)
	if block == nil {
		return nil, "", errors.New("cube_egress_ca: caPEM is not PEM-encoded")
	}
	if block.Type != "CERTIFICATE" {
		return nil, "", fmt.Errorf("cube_egress_ca: caPEM block type is %q, want CERTIFICATE", block.Type)
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return nil, "", fmt.Errorf("cube_egress_ca: parse caPEM as x509: %w", err)
	}
	if extra := bytes.TrimSpace(rest); len(extra) > 0 {
		// Reject multi-cert bundles. If we ever need to bake an
		// intermediate chain, that's a separate decision and we'd
		// want it called out explicitly.
		if next, _ := pem.Decode(rest); next != nil {
			return nil, "", errors.New("cube_egress_ca: caPEM contains more than one PEM block; expected single CERTIFICATE")
		}
	}
	sum := sha256.Sum256(block.Bytes)
	return block, hex.EncodeToString(sum[:]), nil
}

// appendBundle appends `canonical` (PEM bytes) to the file at `full` if
// the file exists AND doesn't already contain a PEM block whose DER
// matches `derNeedle`. Returns:
//
//	written=true, reason=""           file was modified
//	written=false, reason="missing"   file does not exist; not our problem
//	written=false, reason="present"   CA already in this bundle (idempotent)
//	written=false, reason!=""         a recoverable skip with explanation
//	written=false, err!=nil           write attempt failed mid-flight
func appendBundle(full string, canonical, derNeedle []byte) (bool, string, error) {
	existing, err := os.ReadFile(full) // #nosec G304 — paths come from a closed list
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, "missing", nil
		}
		return false, "", err
	}
	if bundleContainsDER(existing, derNeedle) {
		return false, "present", nil
	}
	// Write atomically: temp file + rename. Important because
	// buildRootfsArtifact may abort partway and leave us holding the
	// rootfs directory; a half-appended bundle would silently corrupt
	// downstream TLS in subtle ways.
	tmp := full + ".cube-egress-tmp"
	separator := []byte{}
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		separator = []byte{'\n'}
	}
	merged := make([]byte, 0, len(existing)+len(separator)+len(canonical))
	merged = append(merged, existing...)
	merged = append(merged, separator...)
	merged = append(merged, canonical...)
	if err := writeFileNotThroughSymlink(tmp, merged, 0o644); err != nil {
		return false, "", err
	}
	if err := os.Rename(tmp, full); err != nil {
		_ = os.Remove(tmp)
		return false, "", err
	}
	return true, "", nil
}

// dropAnchor copies the canonical PEM into <dir>/<AnchorFileName> if
// the directory exists. Skips quietly if the dir is missing — most
// images carry only one of the candidate anchor dirs.
//
// Idempotent: if the file already exists with identical content, we
// don't bump its mtime (the result is the same as a re-write but it's
// nicer for diff/debug to leave it alone).
func dropAnchor(dir string, canonical []byte) (bool, string, error) {
	info, err := os.Stat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, "dir missing", nil
		}
		return false, "", err
	}
	if !info.IsDir() {
		return false, "not a directory", nil
	}
	full := filepath.Join(dir, AnchorFileName)
	// Refuse to read or write through a leaf symlink: the anchor
	// directory was resolved inside the rootfs, but the anchor file
	// itself could still be a symlink to a build-host file. The skip
	// (not an error) is deliberate: when this is the only target, the
	// bake falls back to seeding inside the rootfs, which is the safe
	// outcome. Resolving the leaf instead would require guest-side
	// symlink semantics for the <hash>.<n> slot walk; that is future
	// work if an image ever ships a legitimate symlinked anchor.
	if info, err := os.Lstat(full); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return false, "anchor file is a symlink", nil
	}
	existing, err := os.ReadFile(full) // #nosec G304 — fixed basename
	if err == nil && bytes.Equal(existing, canonical) {
		return false, "present", nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, "", err
	}
	tmp := full + ".cube-egress-tmp"
	if err := writeFileNotThroughSymlink(tmp, canonical, 0o644); err != nil {
		return false, "", err
	}
	if err := os.Rename(tmp, full); err != nil {
		_ = os.Remove(tmp)
		return false, "", err
	}
	return true, "", nil
}

// seedBundle creates a fresh ca-bundle at `full` containing only the
// canonical CA, for distroless / scratch images that ship no trust
// store of their own. It mkdir -p's the parent directory first and
// writes atomically (temp + rename) for the same crash-safety reason as
// appendBundle.
//
// Callers only reach this when no existing bundle/anchor matched, so the
// file normally does not exist. We still guard the rare "already there"
// case (identical content) to keep redo paths a no-op.
//
//	written=true,  reason=""        bundle was created
//	written=false, reason="present" identical bundle already exists
//	written=false, err!=nil         mkdir / write attempt failed
func seedBundle(full string, canonical []byte) (bool, string, error) {
	if existing, err := os.ReadFile(full); err == nil { // #nosec G304 — fixed path from a closed list
		if bytes.Equal(existing, canonical) {
			return false, "present", nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, "", err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return false, "", err
	}
	tmp := full + ".cube-egress-tmp"
	if err := writeFileNotThroughSymlink(tmp, canonical, 0o644); err != nil {
		return false, "", err
	}
	if err := os.Rename(tmp, full); err != nil {
		_ = os.Remove(tmp)
		return false, "", err
	}
	return true, "", nil
}

// bundleContainsDER walks all PEM CERTIFICATE blocks in `bundle` and
// returns true iff any block's DER matches `needle`. We compare DER
// rather than text to be tolerant of whitespace, line-ending, and
// re-encoding differences.
func bundleContainsDER(bundle, needle []byte) bool {
	for {
		block, rest := pem.Decode(bundle)
		if block == nil {
			return false
		}
		if block.Type == "CERTIFICATE" && bytes.Equal(block.Bytes, needle) {
			return true
		}
		bundle = rest
	}
}

// FingerprintOf is a small helper for callers that need the
// fingerprint without running a full bake (e.g. computing the
// template spec fingerprint at request validation time before any
// rootfs is on disk).
func FingerprintOf(caPEM []byte) (string, error) {
	_, fp, err := parseCA(caPEM)
	return fp, err
}
