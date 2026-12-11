// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package snapshotmode

import "testing"

func TestParseCapture(t *testing.T) {
	cases := []struct {
		raw  string
		want Capture
		ok   bool
	}{
		{"fs_frozen", CaptureFsFrozen, true},
		{" VM_PAUSED ", CaptureVMPaused, true},
		{"live", CaptureLive, true},
		{"", "", false},
		{"unknown", "", false},
	}
	for _, tc := range cases {
		got, err := ParseCapture(tc.raw)
		if (err == nil) != tc.ok {
			t.Fatalf("ParseCapture(%q) error = %v, want ok=%v", tc.raw, err, tc.ok)
		}
		if got != tc.want {
			t.Fatalf("ParseCapture(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

// An unrecognised value must not become a safe-looking default: a rootfs whose
// provenance we cannot read is not a rootfs we may cold boot elsewhere.
func TestNormalizeCaptureKeepsUnknownEmpty(t *testing.T) {
	for _, raw := range []string{"", "  ", "nope", "null"} {
		if got := NormalizeCapture(raw); got != "" {
			t.Fatalf("NormalizeCapture(%q) = %q, want empty", raw, got)
		}
		if got := NormalizeCapture(raw); got.Known() {
			t.Fatalf("NormalizeCapture(%q) reported known", raw)
		}
	}
}

func TestCaptureColdBootSafeOn(t *testing.T) {
	cases := []struct {
		capture Capture
		backend string
		want    bool
	}{
		{CaptureFsFrozen, "jfs", true},
		{CaptureVMPaused, "jfs", true},
		{CaptureLive, "jfs", false},
		{"", "jfs", false},
		{CaptureFsFrozen, "cubestor", true},
		{CaptureVMPaused, "cubestor", true},
		{CaptureLive, "cubestor", false},
		{"", "cubestor", false},
		{CaptureFsFrozen, "s3", true},
		{CaptureVMPaused, "s3", true},
		{CaptureLive, "s3", true},
		{"", "s3", true},
		{CaptureVMPaused, "xfs", false},
		{CaptureVMPaused, "", false},
	}
	for _, tc := range cases {
		if got := tc.capture.ColdBootSafeOn(tc.backend); got != tc.want {
			t.Fatalf("%q.ColdBootSafeOn(%q) = %v, want %v", tc.capture, tc.backend, got, tc.want)
		}
	}
}

func TestCaptureForMode(t *testing.T) {
	if got := CaptureForMode(FsOnly); got != CaptureFsFrozen {
		t.Fatalf("fs-only capture = %q", got)
	}
	if got := CaptureForMode(Full); got != CaptureVMPaused {
		t.Fatalf("full capture = %q", got)
	}
}
