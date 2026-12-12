// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package s3store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore"
)

func TestPutKeyIfNotExistsStoresOnce(t *testing.T) {
	root := t.TempDir()
	client, err := NewClient(Config{Driver: "fs", FSRoot: root})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	const key = "erofs/layers/conv-1/deadbeef-cafebabe.erofs.zst"
	const content = "fake erofs layer blob bytes"
	sum := sha256.Sum256([]byte(content))
	sha := hex.EncodeToString(sum[:])

	if _, err := client.PutKeyIfNotExists(context.Background(), key, strings.NewReader(content), int64(len(content)), sha); err != nil {
		t.Fatalf("PutKeyIfNotExists (first): %v", err)
	}
	if ok, err := statKey(t, client, key); err != nil || !ok {
		t.Fatalf("object not visible after put: ok=%v err=%v", ok, err)
	}
}

func TestPutKeyIfNotExistsConflictsOnSecondPut(t *testing.T) {
	root := t.TempDir()
	client, err := NewClient(Config{Driver: "fs", FSRoot: root})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	const key = "erofs/layers/conv-1/deadbeef-cafebabe.erofs.zst"
	if _, err := client.PutKeyIfNotExists(context.Background(), key, strings.NewReader("first"), 5, ""); err != nil {
		t.Fatalf("PutKeyIfNotExists (first): %v", err)
	}
	_, err = client.PutKeyIfNotExists(context.Background(), key, strings.NewReader("second"), 6, "")
	if err == nil {
		t.Fatal("PutKeyIfNotExists (second) succeeded, want a conflict")
	}
	if !blobstore.IsAlreadyExists(err) {
		t.Fatalf("PutKeyIfNotExists (second) err = %v, want blobstore.IsAlreadyExists", err)
	}
}

func TestPutKeyIfNotExistsRejectsMalformedKey(t *testing.T) {
	root := t.TempDir()
	client, err := NewClient(Config{Driver: "fs", FSRoot: root})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := client.PutKeyIfNotExists(context.Background(), "../escape", strings.NewReader("x"), 1, ""); err == nil {
		t.Fatal("PutKeyIfNotExists must reject a path-traversal key")
	}
}

func TestGetKeyReadsBackStoredObject(t *testing.T) {
	root := t.TempDir()
	client, err := NewClient(Config{Driver: "fs", FSRoot: root})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	const key = "erofs/layers/conv-1/deadbeef-cafebabe.erofs.zst"
	const content = "fake erofs layer blob bytes"
	if err := putViaClient(t, client, key, content); err != nil {
		t.Fatalf("seed object: %v", err)
	}

	obj, err := client.GetKey(context.Background(), key)
	if err != nil {
		t.Fatalf("GetKey: %v", err)
	}
	defer obj.Body.Close()
	got, err := io.ReadAll(obj.Body)
	if err != nil {
		t.Fatalf("read object body: %v", err)
	}
	if string(got) != content {
		t.Fatalf("GetKey body = %q, want %q", got, content)
	}
}

func TestGetKeyMissingObject(t *testing.T) {
	root := t.TempDir()
	client, err := NewClient(Config{Driver: "fs", FSRoot: root})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = client.GetKey(context.Background(), "erofs/layers/conv-1/never-existed.erofs.zst")
	if !blobstore.IsNotExist(err) {
		t.Fatalf("GetKey (missing) err = %v, want blobstore.IsNotExist", err)
	}
}

func TestStatKeyReturnsSizeAndSHA(t *testing.T) {
	root := t.TempDir()
	client, err := NewClient(Config{Driver: "fs", FSRoot: root})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	const key = "erofs/layers/conv-1/deadbeef-cafebabe.erofs.zst"
	const content = "fake erofs layer blob bytes"
	sum := sha256.Sum256([]byte(content))
	wantSHA := hex.EncodeToString(sum[:])
	if err := putViaClient(t, client, key, content); err != nil {
		t.Fatalf("seed object: %v", err)
	}

	info, err := client.StatKey(context.Background(), key)
	if err != nil {
		t.Fatalf("StatKey: %v", err)
	}
	if info.Size != int64(len(content)) {
		t.Fatalf("StatKey size = %d, want %d", info.Size, len(content))
	}
	if info.SHA256 != "" && info.SHA256 != wantSHA {
		t.Fatalf("StatKey sha256 = %q, want %q (or empty if the fs driver does not record it)", info.SHA256, wantSHA)
	}
}

func TestStatKeyMissingObject(t *testing.T) {
	root := t.TempDir()
	client, err := NewClient(Config{Driver: "fs", FSRoot: root})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = client.StatKey(context.Background(), "erofs/layers/conv-1/never-existed.erofs.zst")
	if !blobstore.IsNotExist(err) {
		t.Fatalf("StatKey (missing) err = %v, want blobstore.IsNotExist", err)
	}
}
