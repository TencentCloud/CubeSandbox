// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Create and Destroy run on CubeMaster and must not depend on the node-side
// CUBE_NFS_VERSION: a bad value there cannot break registration through the
// binary entry either.
func TestCreateIgnoresVersionEnv(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CUBE_NFS_CONTROL_ROOT", root)
	t.Setenv("CUBE_NFS_VERSION", "5")
	const id = "volume-1"
	// The documented provisioning contract: <volume-id>/data must exist.
	if err := os.MkdirAll(filepath.Join(root, id, "data"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t.Context(), options{op: "create", id: id}); err != nil {
		t.Fatalf("create must not consult CUBE_NFS_VERSION: %v", err)
	}
}

// The binary adapter parses the Attach metadata JSON before it reaches the
// driver; malformed metadata fails the hook without touching mounts.
func TestDetachRejectsMalformedMetadata(t *testing.T) {
	_, err := run(t.Context(), options{op: "detach", id: "volume-1", metadata: "invalid"})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid NFS attachment metadata") {
		t.Fatalf("malformed attach metadata = %v", err)
	}
}
