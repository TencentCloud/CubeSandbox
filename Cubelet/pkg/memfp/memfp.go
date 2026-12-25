// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package memfp computes lightweight integrity fingerprints for memory
// snapshot base volumes.
//
// Overlay-based capture and restore (incremental pause, resume mmap of the
// restore base) are only correct while the base volume's content matches
// what the VM was restored from. A fingerprint binds the inode metadata the
// kernel advances on every VFS-level write — ctime cannot be rewound, even
// by root, so any write through the filesystem is detected — to a small
// deterministic content sample that also catches writes which bypass the
// filesystem. One verification costs a stat plus at most 256 KiB of reads,
// never a full O(RAM) pass: that cold read is exactly what the base-overlay
// optimizations exist to avoid.
//
// Known blind spots, accepted by design: a raw block-device rewrite below
// the filesystem is only caught when it lands inside a sampled chunk, and
// extent-moving operations such as xfs_fsr change the metadata (and trip the
// guard) while leaving the bytes intact.
//
// st_blocks is deliberately NOT part of the fingerprint. On XFS it is an
// allocation-accounting counter, not a content bound: after a burst of
// buffered writes (exactly what pause publish does), delayed-allocation
// conversion and speculative preallocation settle asynchronously and
// st_blocks drifts with mtime/ctime and the sampled bytes unchanged. Caught
// live on 98.17: a pause volume left paused for ~16 minutes resumed with
// blocks 588800 -> 588808 and every other field identical, tripping the
// resume guard on an untouched volume. Size covers truncation, ctime covers
// every VFS write, and the samples cover the rest — blocks added only
// instability.
package memfp

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	// fingerprintVersion prefixes every fingerprint so the scheme can evolve.
	// v2 drops st_blocks: XFS allocation accounting drifts after writeback
	// without any content change (see the package comment).
	fingerprintVersion = "memfp-v2"

	// sampleChunkBytes is the size of one content sample.
	sampleChunkBytes = 64 * 1024

	// sampleCount is the number of content samples per fingerprint.
	sampleCount = 4
)

// FingerprintPath fingerprints the file at path.
//
// For regular files the samples sit at fixed fractions of the file size
// (0, 25%, 50%, 75%), so a truncation or re-creation at another size never
// samples the same layout. Block devices report st_size == 0 and fall back to
// fixed offsets near the start of the device, where VM firmware tables and
// the first RAM pages make tampering most damaging.
//
// A missing path, an unreadable file, or a failing sample read is an error:
// callers decide whether an unverifiable base means "skip the fast tier"
// (capture) or "refuse to restore" (attach), never "proceed silently".
func FingerprintPath(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("memfp: empty path")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("memfp: open %s: %w", path, err)
	}
	defer f.Close()

	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return "", fmt.Errorf("memfp: fstat %s: %w", path, err)
	}

	size := int64(st.Size)
	if st.Mode&unix.S_IFMT == unix.S_IFBLK {
		// Block devices have no size in stat; sample the device head.
		size = 0
	}

	h := sha256.New()
	buf := make([]byte, sampleChunkBytes)
	for _, off := range sampleOffsets(size) {
		n, err := f.ReadAt(buf, off)
		if err != nil && err != io.EOF {
			return "", fmt.Errorf("memfp: sample %s at %d: %w", path, off, err)
		}
		// A short read at EOF is fine: the size is part of the metadata
		// section, so a same-fingerprint comparison implies same size.
		// Length-prefix each sample so a shifted layout cannot alias.
		fmt.Fprintf(h, "%d:", n)
		h.Write(buf[:n])
	}

	return fmt.Sprintf("%s:%d:%d:%d:%d:%d:%d:%s",
		fingerprintVersion,
		uint64(st.Dev), st.Ino, uint64(st.Size),
		st.Mtim.Sec*1_000_000_000+st.Mtim.Nsec,
		st.Ctim.Sec*1_000_000_000+st.Ctim.Nsec,
		st.Mode&unix.S_IFMT, hex.EncodeToString(h.Sum(nil)),
	), nil
}

// fingerprintFieldCount is the number of fields in a fingerprint string:
// version, dev, ino, size, mtime_ns, ctime_ns, ifmt, sha256.
const fingerprintFieldCount = 8

// contentFieldIndices bind the bytes and shape of the volume: any difference
// there means the content changed. The remaining fields — dev, ino, mtime,
// ctime — record which on-disk instance carries that content.
var contentFieldIndices = []int{0, 3, 6, 7}

// parseFingerprint splits a fingerprint into its fields without interpreting
// them; comparison semantics live in EquivalentContent.
func parseFingerprint(s string) ([]string, error) {
	parts := strings.Split(s, ":")
	if len(parts) != fingerprintFieldCount || parts[0] != fingerprintVersion {
		return nil, fmt.Errorf("malformed fingerprint %q", s)
	}
	return parts, nil
}

// EquivalentContent reports whether two fingerprints bind the same bytes and
// shape: same version, size, file type, and sampled content hash. Metadata
// fields — device and inode identity, timestamps — may differ.
//
// Dynamic backends re-materialize a volume on every attach: cubestord
// assigns a fresh device node, and an s3 restore builds a fresh local cache
// file, so those fields legitimately drift between the publish that recorded
// the fingerprint and the attach that verifies it. A caller verifying a
// freshly materialized volume compares content only; a caller verifying a
// stable, pre-existing volume must not, because there an out-of-sample write
// that only advances ctime is the primary tamper signal.
func EquivalentContent(recorded, current string) (bool, error) {
	rec, err := parseFingerprint(recorded)
	if err != nil {
		return false, fmt.Errorf("recorded: %w", err)
	}
	cur, err := parseFingerprint(current)
	if err != nil {
		return false, fmt.Errorf("current: %w", err)
	}
	for _, i := range contentFieldIndices {
		if rec[i] != cur[i] {
			return false, nil
		}
	}
	return true, nil
}

// sampleOffsets returns sampleCount read offsets for a file of the given
// size. size <= 0 yields fixed head offsets (block devices, empty files).
func sampleOffsets(size int64) []int64 {
	if size <= 0 {
		offsets := make([]int64, sampleCount)
		for i := range offsets {
			offsets[i] = int64(i) * sampleChunkBytes
		}
		return offsets
	}
	offsets := make([]int64, sampleCount)
	for i := range offsets {
		// 0, 25%, 50%, 75% clamped so every offset is readable.
		offsets[i] = int64(i) * (size - 1) / int64(sampleCount)
		if offsets[i] < 0 {
			offsets[i] = 0
		}
	}
	return offsets
}
