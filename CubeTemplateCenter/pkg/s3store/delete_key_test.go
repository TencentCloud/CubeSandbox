// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package s3store

import (
	"context"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore"
)

func TestDeleteKeyRemovesStoredObject(t *testing.T) {
	root := t.TempDir()
	client, err := NewClient(Config{Driver: "fs", FSRoot: root})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	const key = "erofs/layers/conv-1/deadbeef-cafebabe.erofs.zst"
	if err := putViaClient(t, client, key, "fake erofs blob bytes"); err != nil {
		t.Fatalf("seed object: %v", err)
	}
	if ok, err := statKey(t, client, key); err != nil || !ok {
		t.Fatalf("seeded object not visible before delete: ok=%v err=%v", ok, err)
	}

	if err := client.DeleteKey(context.Background(), key); err != nil {
		t.Fatalf("DeleteKey: %v", err)
	}
	if ok, err := statKey(t, client, key); err != nil || ok {
		t.Fatalf("object still present after DeleteKey: ok=%v err=%v", ok, err)
	}
}

func TestDeleteKeyOnMissingObjectSucceeds(t *testing.T) {
	root := t.TempDir()
	client, err := NewClient(Config{Driver: "fs", FSRoot: root})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := client.DeleteKey(context.Background(), "erofs/layers/conv-1/never-existed.erofs.zst"); err != nil {
		t.Fatalf("DeleteKey on a missing object must succeed, got: %v", err)
	}
}

func TestDeleteKeyRejectsMalformedKey(t *testing.T) {
	root := t.TempDir()
	client, err := NewClient(Config{Driver: "fs", FSRoot: root})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := client.DeleteKey(context.Background(), "../escape"); err == nil {
		t.Fatal("DeleteKey must reject a path-traversal key")
	}
}

// putViaClient and statKey reach the same fs store a Client wraps, using its
// own config, to place/inspect an object under an exact key independent of
// the artifact-id-keyed Upload/Stat helpers Client exposes.
func putViaClient(t *testing.T, client *Client, key, content string) error {
	t.Helper()
	st, err := openConfiguredStore(client.cfg)
	if err != nil {
		return err
	}
	_, err = st.Put(context.Background(), key, strings.NewReader(content), blobstore.PutOptions{})
	return err
}

func statKey(t *testing.T, client *Client, key string) (bool, error) {
	t.Helper()
	st, err := openConfiguredStore(client.cfg)
	if err != nil {
		return false, err
	}
	if _, err := st.Stat(context.Background(), key); err != nil {
		if blobstore.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
