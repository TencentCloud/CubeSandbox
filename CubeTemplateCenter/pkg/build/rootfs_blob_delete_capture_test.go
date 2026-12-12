// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/erofs"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/s3store"
	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore"
	fsdriver "github.com/tencentcloud/CubeSandbox/pkgs/blobstore/driver/fs"
)

// TestDeleteRootfsBlobObjectAlsoDeletesCapture checks that deleting a layer
// blob object also deletes its inject-path capture object stored next to
// it, and that both are gone afterward.
func TestDeleteRootfsBlobObjectAlsoDeletesCapture(t *testing.T) {
	root := t.TempDir()
	client, err := s3store.NewClient(s3store.Config{Driver: "fs", FSRoot: root})
	if err != nil {
		t.Fatalf("s3store.NewClient: %v", err)
	}
	const layerKey = "erofs/layers/conv-1/deadbeef-cafebabe.erofs.zst"
	captureKey, ok := erofs.LayerCaptureObjectKey(layerKey)
	if !ok {
		t.Fatalf("LayerCaptureObjectKey(%q) = not ok", layerKey)
	}

	store, err := blobstore.Open(context.Background(), openFSConfigForTest(root))
	if err != nil {
		t.Fatalf("blobstore.Open: %v", err)
	}
	for _, key := range []string{layerKey, captureKey} {
		if _, err := store.Put(context.Background(), key, strings.NewReader("fake "+key), blobstore.PutOptions{}); err != nil {
			t.Fatalf("seed %s: %v", key, err)
		}
	}

	d := NewArtifactDeleter(nil, client)
	if err := d.DeleteRootfsBlobObject(context.Background(), layerKey); err != nil {
		t.Fatalf("DeleteRootfsBlobObject: %v", err)
	}
	for _, key := range []string{layerKey, captureKey} {
		if _, err := store.Stat(context.Background(), key); err == nil {
			t.Fatalf("object %s still exists after DeleteRootfsBlobObject", key)
		} else if !blobstore.IsNotExist(err) {
			t.Fatalf("stat %s: unexpected error %v", key, err)
		}
	}
}

// TestDeleteRootfsBlobObjectLeavesBlobWhenCaptureDeleteFails checks that the
// capture is deleted FIRST: when deleting the capture object fails, the
// layer blob itself must be left in place so the delete can be retried
// (otherwise the capture would leak with no key left pointing at it).
func TestDeleteRootfsBlobObjectLeavesBlobWhenCaptureDeleteFails(t *testing.T) {
	root := t.TempDir()
	client, err := s3store.NewClient(s3store.Config{Driver: "fs", FSRoot: root})
	if err != nil {
		t.Fatalf("s3store.NewClient: %v", err)
	}
	const layerKey = "erofs/layers/conv-1/deadbeef-cafebabe.erofs.zst"
	captureKey, ok := erofs.LayerCaptureObjectKey(layerKey)
	if !ok {
		t.Fatalf("LayerCaptureObjectKey(%q) = not ok", layerKey)
	}

	store, err := blobstore.Open(context.Background(), openFSConfigForTest(root))
	if err != nil {
		t.Fatalf("blobstore.Open: %v", err)
	}
	for _, key := range []string{layerKey, captureKey} {
		if _, err := store.Put(context.Background(), key, strings.NewReader("fake "+key), blobstore.PutOptions{}); err != nil {
			t.Fatalf("seed %s: %v", key, err)
		}
	}

	// Make the capture object's actual on-disk parent directory unwritable
	// so deleting the file inside it fails with a permission error, without
	// touching the layer blob's own directory. The fs driver's on-disk
	// layout is an implementation detail, so the real path is located by
	// walking root for the file the capture key was written to.
	captureFile := findStoredFile(t, root, captureKey)
	captureDir := filepath.Dir(captureFile)
	if err := os.Chmod(captureDir, 0o555); err != nil {
		t.Skipf("cannot restrict directory permissions in this environment: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(captureDir, 0o755) })

	d := NewArtifactDeleter(nil, client)
	err = d.DeleteRootfsBlobObject(context.Background(), layerKey)
	if err == nil {
		// Restore permissions before asserting further so t.Cleanup / later
		// stats are not themselves blocked.
		_ = os.Chmod(captureDir, 0o755)
		t.Fatal("DeleteRootfsBlobObject = nil, want an error when the capture object cannot be deleted")
	}
	_ = os.Chmod(captureDir, 0o755)

	if _, err := store.Stat(context.Background(), layerKey); err != nil {
		t.Fatalf("layer blob %s must survive a failed capture delete, stat error: %v", layerKey, err)
	}
}

// openFSConfigForTest builds the same blobstore.Config an
// s3store.Client{Driver: "fs", FSRoot: root} opens internally (no prefix),
// so this test can seed and inspect objects through the identical store
// configuration the deleter uses.
func openFSConfigForTest(root string) blobstore.Config {
	return fsdriver.Options{Root: root, Sync: fsdriver.SyncAlways}.Config(root, "")
}

// findStoredFile walks root for the on-disk file the fs blobstore driver
// wrote key to (its layout is an internal detail, so this matches on the
// last path segment of key, which the driver preserves).
func findStoredFile(t *testing.T, root, key string) string {
	t.Helper()
	leaf := filepath.Base(key)
	var found string
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if filepath.Base(p) == leaf {
			found = p
		}
		return nil
	})
	if err != nil || found == "" {
		t.Fatalf("could not locate stored file for key %s under %s: %v", key, root, err)
	}
	return found
}
