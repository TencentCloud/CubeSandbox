// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofsimage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
)

// Deleting an artifact leaves the blobs only it used; reclaiming deletes
// them, keeps every blob another composite image uses, and leaves that image
// and its record untouched.
func TestReclaimDeletesBlobsNoImageUses(t *testing.T) {
	e := newEnv(t)
	f1 := newFixture(t)
	f2 := sharingFixture(t, f1)
	image1 := e.prepareAt(t, "rfs-1", f1)
	e.prepareAt(t, "rfs-2", f2)
	requireSameStrings(t, e.blobNames(t), blobNamesOf(f1, f2))
	before, err := os.ReadFile(image1)
	if err != nil {
		t.Fatal(err)
	}
	recordBefore, err := os.ReadFile(pmem.RootfsRecordPath(image1))
	if err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(filepath.Join(e.base(), "rfs-2")); err != nil {
		t.Fatal(err)
	}
	removed, err := e.preparer().Reclaim(context.Background(), e.base())
	if err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	if len(removed) != 2 {
		t.Fatalf("removed %v, want the top and inject layers of rfs-2", removed)
	}
	requireSameStrings(t, e.blobNames(t), blobNamesOf(f1))

	after, err := os.ReadFile(image1)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the image in use changed (err=%v)", err)
	}
	recordAfter, err := os.ReadFile(pmem.RootfsRecordPath(image1))
	if err != nil || !bytes.Equal(recordBefore, recordAfter) {
		t.Fatalf("reclaim rewrote the rootfs record (err=%v)", err)
	}

	if err := os.RemoveAll(filepath.Join(e.base(), "rfs-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.preparer().Reclaim(context.Background(), e.base()); err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	requireSameStrings(t, e.blobNames(t), nil)
}

// A download a crash interrupted leaves a temporary file in blobs/; the next
// reclaim removes it along with unused blobs, and leaves unknown files.
func TestReclaimRemovesInterruptedDownloads(t *testing.T) {
	e := newEnv(t)
	f := newFixture(t)
	e.prepareAt(t, "rfs-1", f)
	for _, name := range []string{".download-123", "operator-notes"} {
		if err := os.WriteFile(filepath.Join(e.blobDir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.preparer().Reclaim(context.Background(), e.base()); err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	requireSameStrings(t, e.blobNames(t), append(blobNamesOf(f), "operator-notes"))
}

// When an EROFS image's blobs cannot be told (its manifest is missing or
// disagrees with its record), Reclaim warns and skips that image instead of
// giving up on the whole pass, so the other images' blobs are still
// reclaimed. The composite image shares extents with its blobs and does not
// itself depend on the blob files, so the damaged image and its record are
// left untouched.
func TestReclaimWarnsAboutAnImageWhoseBlobsAreUnknownAndGoesOn(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, imagePath string){
		"no manifest": func(t *testing.T, imagePath string) {
			if err := os.Remove(ManifestPath(imagePath)); err != nil {
				t.Fatal(err)
			}
		},
		"manifest of another artifact": func(t *testing.T, imagePath string) {
			other := sharingFixture(t, newFixture(t))
			if err := os.WriteFile(ManifestPath(imagePath), other.encoded, 0o644); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			f1 := newFixture(t)
			f2 := sharingFixture(t, f1)
			f3 := sharingFixture(t, f1)
			image1 := e.prepareAt(t, "rfs-1", f1)
			e.prepareAt(t, "rfs-2", f2)
			e.prepareAt(t, "rfs-3", f3)
			damage(t, image1)
			imageBefore, _ := os.ReadFile(image1)
			recordBefore, err := os.ReadFile(pmem.RootfsRecordPath(image1))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(filepath.Join(e.base(), "rfs-2")); err != nil {
				t.Fatal(err)
			}

			var warnings []string
			p := e.preparer()
			p.Warnf = func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
			if _, err := p.Reclaim(context.Background(), e.base()); err != nil {
				t.Fatalf("Reclaim: %v", err)
			}
			if len(warnings) != 1 || !strings.Contains(warnings[0], "rfs-1") {
				t.Fatalf("warnings = %q, want one naming rfs-1", warnings)
			}
			requireSameStrings(t, e.blobNames(t), blobNamesOf(f3))
			imageAfter, _ := os.ReadFile(image1)
			recordAfter, err := os.ReadFile(pmem.RootfsRecordPath(image1))
			if err != nil || !bytes.Equal(recordBefore, recordAfter) || !bytes.Equal(imageBefore, imageAfter) {
				t.Fatalf("reclaim changed the damaged image or its record (err=%v)", err)
			}
		})
	}
}

// The temporary files a crash during compose leaves behind
// (.<id>.ext4.compose-*, manifest .tmp-*) are removed by Reclaim; the image
// and every other file are left alone.
func TestReclaimRemovesInterruptedCompositions(t *testing.T) {
	e := newEnv(t)
	f := newFixture(t)
	image := e.prepareAt(t, "rfs-1", f)
	dir := filepath.Dir(image)
	stale := []string{".rfs-1.ext4.compose-123", ".rfs-1.ext4.rootfs.manifest.json.tmp-456"}
	for _, name := range append(append([]string{}, stale...), "operator-notes") {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.preparer().Reclaim(context.Background(), e.base()); err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	for _, name := range stale {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s was not removed (err=%v)", name, err)
		}
	}
	for _, name := range []string{"operator-notes", "rfs-1.ext4"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s was removed: %v", name, err)
		}
	}
}

// Reclaim ignores hidden directories (such as the blob directory itself)
// when scanning for artifact directories under imageRoot.
func TestReclaimIgnoresHiddenDirectories(t *testing.T) {
	e := newEnv(t)
	f := newFixture(t)
	e.prepareAt(t, "rfs-1", f)
	hidden := filepath.Join(e.base(), ".some-hidden-dir")
	if err := os.MkdirAll(hidden, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hidden, "junk"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.preparer().Reclaim(context.Background(), e.base()); err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	if _, err := os.Stat(filepath.Join(hidden, "junk")); err != nil {
		t.Fatalf("Reclaim touched a hidden directory: %v", err)
	}
	requireSameStrings(t, e.blobNames(t), blobNamesOf(f))
}

// Preparing an image that already exists but has no manifest next to it
// (an image whose kept manifest is missing) fetches and keeps the manifest, so
// its blobs become known.
// An image recorded for the manifest ExpectedDigest names is used as is
// even when its kept manifest copy is gone: the record alone proves it is
// the right image, so Prepare returns without asking CubeMaster at all
// (even a closed server must not be reached), and the manifest stays
// missing -- Reclaim merely cannot tell this image's blobs until something
// else restores it.
func TestPrepareUsesAnExistingImageAsIsWhenItsManifestIsGone(t *testing.T) {
	e := newEnv(t)
	f := newFixture(t)
	image := e.prepareAt(t, "rfs-1", f)
	if err := os.Remove(ManifestPath(image)); err != nil {
		t.Fatal(err)
	}
	imageBefore, _ := os.ReadFile(image)

	m := newFakeMaster(t, f)
	m.Close() // no request may reach CubeMaster at all.
	req := Request{ManifestURL: m.manifestURL(), Token: testToken, ExpectedDigest: f.digest, ImagePath: image}
	if err := e.preparer().Prepare(context.Background(), req); err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	imageAfter, _ := os.ReadFile(image)
	if !bytes.Equal(imageBefore, imageAfter) {
		t.Fatal("the existing image was rebuilt")
	}
	if _, err := os.Stat(ManifestPath(image)); !os.IsNotExist(err) {
		t.Fatalf("the manifest must stay missing when ExpectedDigest already matches the record (stat err=%v)", err)
	}
}

// Without ExpectedDigest, Prepare has nothing to short-circuit the image
// check on and must fetch the manifest to learn the actual digest; an
// existing image that matches it then gets its manifest copy restored.
func TestPrepareWithoutExpectedDigestFetchesAndRestoresTheManifest(t *testing.T) {
	e := newEnv(t)
	f := newFixture(t)
	image := e.prepareAt(t, "rfs-1", f)
	kept, err := os.ReadFile(ManifestPath(image))
	if err != nil || !bytes.Equal(kept, f.encoded) {
		t.Fatalf("manifest not kept next to the image (err=%v)", err)
	}
	if err := os.Remove(ManifestPath(image)); err != nil {
		t.Fatal(err)
	}
	imageBefore, _ := os.ReadFile(image)

	m := newFakeMaster(t, f)
	req := Request{ManifestURL: m.manifestURL(), Token: testToken, ImagePath: image} // no ExpectedDigest.
	if err := e.preparer().Prepare(context.Background(), req); err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	kept, err = os.ReadFile(ManifestPath(image))
	if err != nil || !bytes.Equal(kept, f.encoded) {
		t.Fatalf("manifest not restored next to the existing image (err=%v)", err)
	}
	imageAfter, _ := os.ReadFile(image)
	if !bytes.Equal(imageBefore, imageAfter) {
		t.Fatal("the existing image was rebuilt")
	}
	if _, err := e.preparer().Reclaim(context.Background(), e.base()); err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	requireSameStrings(t, e.blobNames(t), blobNamesOf(f))
}

// A Prepare holding the shared blob-directory lock blocks a concurrent
// Reclaim from starting until it finishes, so a blob a running Prepare still
// needs is never deleted out from under it.
func TestPrepareBlocksReclaimUntilItFinishes(t *testing.T) {
	e := newEnv(t)
	f1 := newFixture(t)
	e.prepareAt(t, "rfs-1", f1)

	unlock, err := lockBlobDir(context.Background(), e.blobDir, false)
	if err != nil {
		t.Fatal(err)
	}

	reclaimDone := make(chan error, 1)
	go func() {
		_, err := e.preparer().Reclaim(context.Background(), e.base())
		reclaimDone <- err
	}()

	select {
	case <-reclaimDone:
		t.Fatal("Reclaim proceeded while a Prepare held the shared lock")
	case <-time.After(50 * time.Millisecond):
	}

	unlock()
	select {
	case err := <-reclaimDone:
		if err != nil {
			t.Fatalf("Reclaim: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Reclaim never ran after the Prepare lock was released")
	}
}

// A Reclaim holding the exclusive lock blocks a new Prepare until it is
// done, or until the Prepare's context ends first.
func TestReclaimBlocksPrepareUntilItFinishes(t *testing.T) {
	e := newEnv(t)
	f := newFixture(t)
	e.prepareAt(t, "rfs-1", f)

	unlock, err := lockBlobDir(context.Background(), e.blobDir, true)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	m2 := newFakeMaster(t, f)
	req := Request{ManifestURL: m2.manifestURL(), Token: testToken, ExpectedDigest: f.digest,
		ImagePath: filepath.Join(e.base(), "rfs-2", "rfs-2.ext4")}
	if err := os.MkdirAll(filepath.Dir(req.ImagePath), 0o755); err != nil {
		t.Fatal(err)
	}
	err = e.preparer().Prepare(ctx, req)
	unlock()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Prepare = %v, want context.DeadlineExceeded: it must have been waiting on the lock, not failed for some other reason", err)
	}
}

// ReserveDisk accounts concurrent reservations against the same directory
// and releases them so later reservations see the space again.
func TestReserveDiskAccountsConcurrentReservations(t *testing.T) {
	dir := t.TempDir()
	orig := availableBytes
	defer func() { availableBytes = orig }()
	availableBytes = func(d string) (int64, error) { return 1000, nil }

	release1, err := ReserveDisk(dir, 600)
	if err != nil {
		t.Fatalf("first reservation: %v", err)
	}
	if _, err := ReserveDisk(dir, 500); err == nil {
		t.Fatal("a second reservation that would overcommit the free space must fail")
	}
	release1()
	release2, err := ReserveDisk(dir, 500)
	if err != nil {
		t.Fatalf("reservation after release: %v", err)
	}
	release2()
	// Releasing is idempotent.
	release2()
}

// A non-positive reservation always succeeds and releases trivially.
func TestReserveDiskNoopForNonPositiveBytes(t *testing.T) {
	release, err := ReserveDisk(t.TempDir(), 0)
	if err != nil {
		t.Fatalf("ReserveDisk(0): %v", err)
	}
	release()
}
