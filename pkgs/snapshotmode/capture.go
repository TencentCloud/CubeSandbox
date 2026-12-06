// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package snapshotmode

import (
	"fmt"
	"strings"
)

// Capture records how a snapshot's rootfs was committed. Empty means unknown
// and must stay distinguishable from a quiesced capture: a rootfs captured
// while the guest was writing may be torn on backends that copy live files.
type Capture string

const (
	// CaptureFsFrozen is a filesystem-only capture: the guest froze its own
	// filesystem before the rootfs was committed.
	CaptureFsFrozen Capture = "fs_frozen"
	// CaptureVMPaused is a coordinated full capture: the VM was paused (or its
	// filesystem frozen) so the rootfs is crash-consistent.
	CaptureVMPaused Capture = "vm_paused"
	// CaptureLive is a legacy full capture: the rootfs was committed while the
	// guest kept running.
	CaptureLive Capture = "live"
)

// ParseCapture accepts the canonical values written by the capture paths. An
// empty string is not a capture: callers that must tolerate pre-existing
// packages use NormalizeCapture instead.
func ParseCapture(raw string) (Capture, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(CaptureFsFrozen):
		return CaptureFsFrozen, nil
	case string(CaptureVMPaused):
		return CaptureVMPaused, nil
	case string(CaptureLive):
		return CaptureLive, nil
	case "":
		return "", fmt.Errorf("rootfs capture is empty")
	default:
		return "", fmt.Errorf("invalid rootfs capture %q", raw)
	}
}

// NormalizeCapture maps a stored or packaged value to a canonical capture.
// Anything this build does not recognise becomes "" (unknown) rather than a
// safe-looking default: an unknown rootfs must not be treated as quiesced.
func NormalizeCapture(raw string) Capture {
	capture, err := ParseCapture(raw)
	if err != nil {
		return ""
	}
	return capture
}

// String returns the wire value. The zero value returns the empty string,
// which stays the encoding of "unknown".
func (c Capture) String() string { return string(c) }

// Known reports whether c is a value this build understands.
func (c Capture) Known() bool {
	return c == CaptureFsFrozen || c == CaptureVMPaused || c == CaptureLive
}

// Quiesced reports whether the rootfs was committed while the guest was
// stopped, so the image is crash-consistent rather than possibly torn.
func (c Capture) Quiesced() bool {
	return c == CaptureFsFrozen || c == CaptureVMPaused
}

// ColdBootSafeOn reports whether a rootfs captured this way may be cold booted
// on the given backend. S3 freezes the volume, so every capture is safe; JFS
// and Cubestor clone live files, so only a recorded quiesced capture is safe.
func (c Capture) ColdBootSafeOn(backend string) bool {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "s3":
		return true
	case "jfs", "cubestor":
		return c.Quiesced()
	default:
		return false
	}
}

// CaptureForMode is the capture a coordinated commit produced for mode. The
// coordinated path either freezes the guest filesystem (fs-only) or pauses the
// VM around the commit (full).
func CaptureForMode(mode Mode) Capture {
	if mode.IsFsOnly() {
		return CaptureFsFrozen
	}
	return CaptureVMPaused
}
