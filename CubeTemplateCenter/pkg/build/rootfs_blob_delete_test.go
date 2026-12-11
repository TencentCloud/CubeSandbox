// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/s3store"
	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore"
	fsdriver "github.com/tencentcloud/CubeSandbox/pkgs/blobstore/driver/fs"
)

func TestDeleteRootfsBlobObjectRejectsNonErofsKey(t *testing.T) {
	d := NewArtifactDeleter(nil, nil)
	for _, key := range []string{"", "ext4/art-1.ext4", "../escape/erofs/x.erofs.zst", "erofs/layers/conv/x.tar"} {
		if err := d.DeleteRootfsBlobObject(context.Background(), key); !errors.Is(err, ErrInvalidRootfsBlobObjectKey) {
			t.Errorf("DeleteRootfsBlobObject(%q) = %v, want ErrInvalidRootfsBlobObjectKey", key, err)
		}
	}
}

func TestDeleteRootfsBlobObjectRequiresObjectStore(t *testing.T) {
	d := NewArtifactDeleter(nil, nil)
	const key = "erofs/layers/conv-1/deadbeef-cafebabe.erofs.zst"
	if err := d.DeleteRootfsBlobObject(context.Background(), key); !errors.Is(err, ErrArtifactObjectStoreNotConfigured) {
		t.Fatalf("DeleteRootfsBlobObject = %v, want ErrArtifactObjectStoreNotConfigured", err)
	}
}

func TestDeleteRootfsBlobObjectFSDriver(t *testing.T) {
	root := t.TempDir()
	client, err := s3store.NewClient(s3store.Config{Driver: "fs", FSRoot: root})
	if err != nil {
		t.Fatalf("s3store.NewClient: %v", err)
	}
	d := NewArtifactDeleter(nil, client)
	const key = "erofs/layers/conv-1/deadbeef-cafebabe.erofs.zst"

	// Put the object directly through the same fs store configuration (no
	// prefix, matching s3store.Config{} above) so the delete targets a real
	// stored object.
	store, err := blobstore.Open(context.Background(), fsdriver.Options{
		Root: root, Sync: fsdriver.SyncAlways,
	}.Config(root, ""))
	if err != nil {
		t.Fatalf("blobstore.Open: %v", err)
	}
	if _, err := store.Put(context.Background(), key, strings.NewReader("fake erofs blob bytes"), blobstore.PutOptions{}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, err := store.Stat(context.Background(), key); err != nil {
		t.Fatalf("Stat before delete: %v", err)
	}

	if err := d.DeleteRootfsBlobObject(context.Background(), key); err != nil {
		t.Fatalf("DeleteRootfsBlobObject (existing object): %v", err)
	}
	if _, err := store.Stat(context.Background(), key); err == nil {
		t.Fatal("object still exists after DeleteRootfsBlobObject")
	}

	// Deleting an object that does not exist (already gone, or never
	// uploaded because the build failed before it got there) must succeed.
	if err := d.DeleteRootfsBlobObject(context.Background(), key); err != nil {
		t.Fatalf("DeleteRootfsBlobObject (already gone): %v", err)
	}
}
