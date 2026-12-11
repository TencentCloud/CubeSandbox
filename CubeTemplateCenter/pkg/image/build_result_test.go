// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestNewBuildResult(t *testing.T) {
	data := []byte("ext4 image bytes")
	path := filepath.Join(t.TempDir(), "a.ext4")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)

	got, err := newBuildResult(t.Context(), path, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.SHA256 != hex.EncodeToString(sum[:]) || got.SizeBytes != int64(len(data)) {
		t.Fatalf("hashed result = %+v", got)
	}

	got, err = newBuildResult(t.Context(), path, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.SHA256 != "" || got.SizeBytes != int64(len(data)) || got.Ext4Path != path {
		t.Fatalf("skipped result = %+v", got)
	}
}
