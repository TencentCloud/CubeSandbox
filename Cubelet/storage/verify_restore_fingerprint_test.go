// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/memfp"
)

func restoreFingerprintScratch(t *testing.T, size int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "restore-memory")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer f.Close()
	buf := make([]byte, 64*1024)
	for off := int64(0); off < size; off += int64(len(buf)) {
		n := int64(len(buf))
		if off+n > size {
			n = size - off
		}
		for i := int64(0); i < n; i++ {
			buf[i] = byte(off + i)
		}
		if _, err := f.WriteAt(buf[:n], off); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return path
}

// A stable, pre-existing volume (xfs direct attach) keeps the strict
// comparison: metadata drift with identical bytes is a mismatch there,
// because an out-of-sample write that only advances ctime is the primary
// tamper signal for a file nobody should have recreated.
func TestVerifyRestoreFingerprintStrictRejectsMetadataDrift(t *testing.T) {
	path := restoreFingerprintScratch(t, 4*64*1024)
	recorded, err := memfp.FingerprintPath(path)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	recreated := filepath.Join(t.TempDir(), "recreated")
	if err := os.WriteFile(recreated, data, 0o600); err != nil {
		t.Fatalf("recreate: %v", err)
	}
	err = verifyRestoreMemoryFingerprint(recreated, recorded, "vol-strict", false)
	if err == nil || !errors.Is(err, ErrMemoryFingerprintMismatch) {
		t.Fatalf("strict attach must reject a re-created volume, got %v", err)
	}
}

// A freshly materialized volume (cubestord device attach, s3 cache build)
// is compared on content: the metadata drift above passes.
func TestVerifyRestoreFingerprintMaterializedAcceptsMetadataDrift(t *testing.T) {
	path := restoreFingerprintScratch(t, 4*64*1024)
	recorded, err := memfp.FingerprintPath(path)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	remat := filepath.Join(t.TempDir(), "rematerialized")
	if err := os.WriteFile(remat, data, 0o600); err != nil {
		t.Fatalf("rematerialize: %v", err)
	}
	if err := verifyRestoreMemoryFingerprint(remat, recorded, "vol-materialized", true); err != nil {
		t.Fatalf("a re-materialized volume with identical bytes must pass: %v", err)
	}
}

// Content-level comparison is still a gate: tampered sampled bytes are
// refused even when the volume was freshly materialized.
func TestVerifyRestoreFingerprintMaterializedRejectsContentChange(t *testing.T) {
	path := restoreFingerprintScratch(t, 4*64*1024)
	recorded, err := memfp.FingerprintPath(path)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if _, err := f.WriteAt([]byte{0xAA}, 0); err != nil { // sampled offset
		t.Fatalf("tamper: %v", err)
	}
	f.Close()
	err = verifyRestoreMemoryFingerprint(path, recorded, "vol-materialized-tampered", true)
	if err == nil || !errors.Is(err, ErrMemoryFingerprintMismatch) {
		t.Fatalf("materialized attach must still refuse tampered bytes, got %v", err)
	}
}
