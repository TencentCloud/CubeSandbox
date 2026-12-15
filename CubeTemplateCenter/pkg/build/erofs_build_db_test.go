// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"context"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/s3store"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// newTestDB opens an in-memory, pure-Go (CGO-free) sqlite database and
// migrates the two tables erofsArtifactDataExists and reuseExistingArtifact
// read: pkg/build has no other DB test harness, and these branches are
// otherwise untestable without one.
func newTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.RootfsArtifact{}, &models.RootfsBlob{}, &models.RootfsArtifactBlob{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return db
}

// insertArtifactComposition inserts one RootfsArtifactBlob link and one
// RootfsBlob row for every extent of m, in order, so erofsArtifactDataExists
// (or reuseExistingArtifact, which calls it) sees a consistent composition.
func insertArtifactComposition(t *testing.T, db *gorm.DB, artifactID string, m *rootfsmanifest.Manifest) {
	t.Helper()
	for i, e := range m.Extents() {
		if err := db.Create(&models.RootfsBlob{
			BlobKey: e.Blob.ObjectKey, Role: string(e.Role), ConverterID: m.ConverterID,
			DiffID: e.Blob.DiffID, SHA256: e.Blob.SHA256, SizeBytes: e.Blob.Size,
			CompressedSizeBytes: e.Blob.CompressedSize, ObjectKey: e.Blob.ObjectKey,
			Status: templatecenter.RootfsBlobStatusAvailable,
		}).Error; err != nil {
			t.Fatalf("insert blob row %d: %v", i, err)
		}
		if err := db.Create(&models.RootfsArtifactBlob{
			ArtifactID: artifactID, BlobIndex: i, Role: string(e.Role), BlobKey: e.Blob.ObjectKey,
		}).Error; err != nil {
			t.Fatalf("insert artifact blob link %d: %v", i, err)
		}
	}
}

// statOverrideStore wraps memObjectStore, answering Stat for one key from a
// fixed, possibly non-existent-error, override instead of the underlying
// store; every other key (and every other method) behaves normally.
type statOverrideStore struct {
	memObjectStore
	key  string
	size int64
	sha  string
	err  error
	hit  bool
}

func (s *statOverrideStore) Stat(ctx context.Context, key string) (int64, string, error) {
	if key == s.key {
		s.hit = true
		return s.size, s.sha, s.err
	}
	return s.memObjectStore.Stat(ctx, key)
}

func newArtifactRowForManifest(artifactID string, m *rootfsmanifest.Manifest) *models.RootfsArtifact {
	encoded, _ := m.Marshal()
	digest, _ := m.Digest()
	return &models.RootfsArtifact{
		ArtifactID: artifactID, RootfsFormat: templatecenter.RootfsFormatEROFS,
		RootfsManifest: string(encoded), RootfsManifestDigest: digest,
		Status: templatecenter.ArtifactStatusReady, StorageBackend: "fs",
	}
}

// seedAllManifestObjects puts every extent of m into store with its exact
// recorded compressed size, so Stat succeeds for all of them. Tests that
// exercise a negative check on one particular extent (DELETING, a
// composition mismatch, ...) need every OTHER extent to pass every earlier
// check first, or the loop in erofsArtifactDataExists returns on an
// unrelated extent before ever reaching the one being tested.
func seedAllManifestObjects(t *testing.T, store memObjectStore, m *rootfsmanifest.Manifest) {
	t.Helper()
	for _, e := range m.Extents() {
		if err := store.PutIfNotExists(context.Background(), e.Blob.ObjectKey, &nopReader{data: make([]byte, e.Blob.CompressedSize)}, e.Blob.CompressedSize, ""); err != nil {
			t.Fatalf("seed object %s: %v", e.Blob.ObjectKey, err)
		}
	}
}

func TestErofsArtifactDataExistsSucceeds(t *testing.T) {
	m, err := minimalManifestFixture()
	if err != nil {
		t.Fatalf("minimalManifestFixture: %v", err)
	}
	db := newTestDB(t)
	artifact := newArtifactRowForManifest("rfs-fixture-001", m)
	insertArtifactComposition(t, db, artifact.ArtifactID, m)

	store := newMemObjectStore()
	seedAllManifestObjects(t, store, m)
	reason, ok := erofsArtifactDataExists(context.Background(), db, artifact, store)
	if !ok {
		t.Fatal("erofsArtifactDataExists = false, want true (a fully consistent composition)")
	}
	if !strings.HasPrefix(reason, "erofs manifest ") {
		t.Fatalf("reason = %q, want it to start with %q", reason, "erofs manifest ")
	}
}

func TestErofsArtifactDataExistsLinkCountMismatch(t *testing.T) {
	m, err := minimalManifestFixture()
	if err != nil {
		t.Fatalf("minimalManifestFixture: %v", err)
	}
	db := newTestDB(t)
	artifact := newArtifactRowForManifest("rfs-fixture-001", m)
	// Only insert the meta link (extent 0), leave the layer and inject links
	// missing: the manifest lists 3 extents, the composition only 1.
	ext := m.Extents()
	if err := db.Create(&models.RootfsArtifactBlob{ArtifactID: artifact.ArtifactID, BlobIndex: 0, Role: string(ext[0].Role), BlobKey: ext[0].Blob.ObjectKey}).Error; err != nil {
		t.Fatalf("insert link: %v", err)
	}
	reason, ok := erofsArtifactDataExists(context.Background(), db, artifact, newMemObjectStore())
	if ok {
		t.Fatal("erofsArtifactDataExists = true, want false (link count does not match manifest extents)")
	}
	if !strings.Contains(reason, "lists 1 blobs, manifest has 3") {
		t.Fatalf("reason = %q, want it to report the link/manifest count mismatch", reason)
	}
}

func TestErofsArtifactDataExistsBlobRowMissing(t *testing.T) {
	m, err := minimalManifestFixture()
	if err != nil {
		t.Fatalf("minimalManifestFixture: %v", err)
	}
	db := newTestDB(t)
	artifact := newArtifactRowForManifest("rfs-fixture-001", m)
	// Insert the links but no RootfsBlob rows at all.
	for i, e := range m.Extents() {
		if err := db.Create(&models.RootfsArtifactBlob{ArtifactID: artifact.ArtifactID, BlobIndex: i, Role: string(e.Role), BlobKey: e.Blob.ObjectKey}).Error; err != nil {
			t.Fatalf("insert link %d: %v", i, err)
		}
	}
	reason, ok := erofsArtifactDataExists(context.Background(), db, artifact, newMemObjectStore())
	if ok {
		t.Fatal("erofsArtifactDataExists = true, want false (no blob row for the composition)")
	}
	if !strings.Contains(reason, "has no record") {
		t.Fatalf("reason = %q, want it to report the missing blob record", reason)
	}
}

func TestErofsArtifactDataExistsBlobDeleting(t *testing.T) {
	m, err := minimalManifestFixture()
	if err != nil {
		t.Fatalf("minimalManifestFixture: %v", err)
	}
	db := newTestDB(t)
	artifact := newArtifactRowForManifest("rfs-fixture-001", m)
	insertArtifactComposition(t, db, artifact.ArtifactID, m)
	// Every extent must be able to pass its own Stat check (including the
	// ones checked before the layer in composition order), or the loop
	// returns on an unrelated extent before ever reaching the DELETING one.
	store := newMemObjectStore()
	seedAllManifestObjects(t, store, m)
	// Flip the layer blob's row to DELETING.
	layerKey := m.Extents()[1].Blob.ObjectKey
	if err := db.Model(&models.RootfsBlob{}).Where("blob_key = ?", layerKey).
		Update("status", templatecenter.RootfsBlobStatusDeleting).Error; err != nil {
		t.Fatalf("flip blob to DELETING: %v", err)
	}
	reason, ok := erofsArtifactDataExists(context.Background(), db, artifact, store)
	if ok {
		t.Fatal("erofsArtifactDataExists = true, want false (a blob is DELETING)")
	}
	if !strings.Contains(reason, "being deleted") {
		t.Fatalf("reason = %q, want it to report the blob as being deleted", reason)
	}
}

func TestErofsArtifactDataExistsCompositionMismatch(t *testing.T) {
	m, err := minimalManifestFixture()
	if err != nil {
		t.Fatalf("minimalManifestFixture: %v", err)
	}
	db := newTestDB(t)
	artifact := newArtifactRowForManifest("rfs-fixture-001", m)
	insertArtifactComposition(t, db, artifact.ArtifactID, m)
	// Same reasoning as TestErofsArtifactDataExistsBlobDeleting: every extent
	// checked before the corrupted one must pass its Stat check first.
	store := newMemObjectStore()
	seedAllManifestObjects(t, store, m)
	// Corrupt the layer link's blob_index so it no longer matches its
	// position among the extents.
	layerKey := m.Extents()[1].Blob.ObjectKey
	if err := db.Model(&models.RootfsArtifactBlob{}).
		Where("artifact_id = ? AND blob_key = ?", artifact.ArtifactID, layerKey).
		Update("blob_index", 7).Error; err != nil {
		t.Fatalf("corrupt blob_index: %v", err)
	}
	reason, ok := erofsArtifactDataExists(context.Background(), db, artifact, store)
	if ok {
		t.Fatal("erofsArtifactDataExists = true, want false (blob_index does not match its position)")
	}
	if !strings.Contains(reason, "does not match the manifest") {
		t.Fatalf("reason = %q, want it to report the composition mismatch", reason)
	}
}

func TestErofsArtifactDataExistsObjectMissing(t *testing.T) {
	m, err := minimalManifestFixture()
	if err != nil {
		t.Fatalf("minimalManifestFixture: %v", err)
	}
	db := newTestDB(t)
	artifact := newArtifactRowForManifest("rfs-fixture-001", m)
	insertArtifactComposition(t, db, artifact.ArtifactID, m)
	// Never put any object into the store.
	reason, ok := erofsArtifactDataExists(context.Background(), db, artifact, newMemObjectStore())
	if ok {
		t.Fatal("erofsArtifactDataExists = true, want false (every object is missing from the store)")
	}
	if !strings.Contains(reason, "missing") {
		t.Fatalf("reason = %q, want it to report the object as missing", reason)
	}
}

func TestErofsArtifactDataExistsStatError(t *testing.T) {
	m, err := minimalManifestFixture()
	if err != nil {
		t.Fatalf("minimalManifestFixture: %v", err)
	}
	db := newTestDB(t)
	artifact := newArtifactRowForManifest("rfs-fixture-001", m)
	insertArtifactComposition(t, db, artifact.ArtifactID, m)

	metaKey := m.Extents()[0].Blob.ObjectKey
	store := &statOverrideStore{memObjectStore: newMemObjectStore(), key: metaKey, err: context.DeadlineExceeded}
	reason, ok := erofsArtifactDataExists(context.Background(), db, artifact, store)
	if ok {
		t.Fatal("erofsArtifactDataExists = true, want false (Stat returned a non-missing error)")
	}
	if !store.hit {
		t.Fatal("the overridden key was never Stat'd")
	}
	if !strings.Contains(reason, "stat object") {
		t.Fatalf("reason = %q, want it to report the Stat error", reason)
	}
}

func TestErofsArtifactDataExistsSizeMismatch(t *testing.T) {
	m, err := minimalManifestFixture()
	if err != nil {
		t.Fatalf("minimalManifestFixture: %v", err)
	}
	db := newTestDB(t)
	artifact := newArtifactRowForManifest("rfs-fixture-001", m)
	insertArtifactComposition(t, db, artifact.ArtifactID, m)

	metaKey := m.Extents()[0].Blob.ObjectKey
	metaSize := m.Extents()[0].Blob.CompressedSize
	store := &statOverrideStore{memObjectStore: newMemObjectStore(), key: metaKey, size: metaSize + 1, sha: "sha256:" + hexFill('0')}
	reason, ok := erofsArtifactDataExists(context.Background(), db, artifact, store)
	if ok {
		t.Fatal("erofsArtifactDataExists = true, want false (stored size does not match the recorded size)")
	}
	if !store.hit {
		t.Fatal("the overridden key was never Stat'd")
	}
	if !strings.Contains(reason, "bytes, its record says") {
		t.Fatalf("reason = %q, want it to report the size mismatch", reason)
	}
}

// newTestS3Client returns a *s3store.Client over the fs driver rooted at a
// fresh temp dir, for tests that need the real client reuseExistingArtifact
// and ArtifactDeleter.Delete are wired to (not just the erofs.ObjectStore
// seam erofsArtifactDataExists takes directly).
func newTestS3Client(t *testing.T) *s3store.Client {
	t.Helper()
	client, err := s3store.NewClient(s3store.Config{Driver: "fs", FSRoot: t.TempDir()})
	if err != nil {
		t.Fatalf("s3store.NewClient: %v", err)
	}
	return client
}

func putManifestObjects(t *testing.T, client *s3store.Client, m *rootfsmanifest.Manifest) {
	t.Helper()
	for _, e := range m.Extents() {
		data := make([]byte, e.Blob.CompressedSize)
		if _, err := client.PutKeyIfNotExists(context.Background(), e.Blob.ObjectKey, &nopReader{data: data}, e.Blob.CompressedSize, ""); err != nil {
			t.Fatalf("seed object %s: %v", e.Blob.ObjectKey, err)
		}
	}
}

func TestReuseExistingArtifactEROFSBranchReused(t *testing.T) {
	m, err := minimalManifestFixture()
	if err != nil {
		t.Fatalf("minimalManifestFixture: %v", err)
	}
	db := newTestDB(t)
	artifact := newArtifactRowForManifest("rfs-fixture-001", m)
	fingerprint := "fp-reuse-1-" + hexFill('1')
	artifact.TemplateSpecFingerprint = fingerprint
	if err := db.Create(artifact).Error; err != nil {
		t.Fatalf("insert artifact row: %v", err)
	}
	insertArtifactComposition(t, db, artifact.ArtifactID, m)

	client := newTestS3Client(t)
	putManifestObjects(t, client, m)

	got, ok := reuseExistingArtifact(context.Background(), db, fingerprint, true, client)
	if !ok {
		t.Fatal("reuseExistingArtifact = false, want true (a READY EROFS artifact with a fully present composition)")
	}
	if got.ArtifactID != artifact.ArtifactID {
		t.Fatalf("reuseExistingArtifact returned artifact %s, want %s", got.ArtifactID, artifact.ArtifactID)
	}
}

func TestReuseExistingArtifactEROFSBranchMissingObjectNotReused(t *testing.T) {
	m, err := minimalManifestFixture()
	if err != nil {
		t.Fatalf("minimalManifestFixture: %v", err)
	}
	db := newTestDB(t)
	artifact := newArtifactRowForManifest("rfs-fixture-001", m)
	fingerprint := "fp-reuse-2-" + hexFill('2')
	artifact.TemplateSpecFingerprint = fingerprint
	if err := db.Create(artifact).Error; err != nil {
		t.Fatalf("insert artifact row: %v", err)
	}
	insertArtifactComposition(t, db, artifact.ArtifactID, m)

	client := newTestS3Client(t)
	// Deliberately do not put any object: the composition is recorded but
	// the data is gone.
	if _, ok := reuseExistingArtifact(context.Background(), db, fingerprint, true, client); ok {
		t.Fatal("reuseExistingArtifact = true, want false (every composition object is missing from the store)")
	}
}

// TestReuseExistingArtifactShortFingerprintNoPanic proves that a READY row
// whose fingerprint is shorter than the 16-byte log prefix no longer panics
// on the unguarded fingerprint[:16] slice removed in favor of
// fingerprintPrefix.
func TestReuseExistingArtifactShortFingerprintNoPanic(t *testing.T) {
	m, err := minimalManifestFixture()
	if err != nil {
		t.Fatalf("minimalManifestFixture: %v", err)
	}
	db := newTestDB(t)
	artifact := newArtifactRowForManifest("rfs-fixture-001", m)
	fingerprint := "short"
	artifact.TemplateSpecFingerprint = fingerprint
	if err := db.Create(artifact).Error; err != nil {
		t.Fatalf("insert artifact row: %v", err)
	}
	insertArtifactComposition(t, db, artifact.ArtifactID, m)

	client := newTestS3Client(t)
	putManifestObjects(t, client, m)

	got, ok := reuseExistingArtifact(context.Background(), db, fingerprint, true, client)
	if !ok {
		t.Fatal("reuseExistingArtifact = false, want true (a READY EROFS artifact with a fully present composition)")
	}
	if got.ArtifactID != artifact.ArtifactID {
		t.Fatalf("reuseExistingArtifact returned artifact %s, want %s", got.ArtifactID, artifact.ArtifactID)
	}
}

// TestArtifactDeleterDeleteEROFSRowSkipsExt4Delete checks that deleting an
// EROFS artifact row never attempts the ext4 object delete: a layered EROFS
// artifact's blobs are shared and owned by CubeMaster's blob GC, not by this
// row's own <artifact_id>.ext4 key.
func TestArtifactDeleterDeleteEROFSRowSkipsExt4Delete(t *testing.T) {
	m, err := minimalManifestFixture()
	if err != nil {
		t.Fatalf("minimalManifestFixture: %v", err)
	}
	db := newTestDB(t)
	artifact := newArtifactRowForManifest("rfs-fixture-001", m)
	artifact.Status = "CLEANUP_PENDING"
	if err := db.Create(artifact).Error; err != nil {
		t.Fatalf("insert artifact row: %v", err)
	}

	client := newTestS3Client(t)
	// Seed a sentinel object under the key the ext4 delete path would use,
	// so we can tell whether it was (wrongly) deleted.
	sentinelKey := client.ObjectKey(artifact.ArtifactID)
	if _, err := client.PutKeyIfNotExists(context.Background(), sentinelKey, &nopReader{data: []byte("sentinel")}, 8, ""); err != nil {
		t.Fatalf("seed sentinel object: %v", err)
	}

	deleter := NewArtifactDeleter(db, client)
	if err := deleter.Delete(context.Background(), artifact.ArtifactID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	if exists, err := client.Stat(context.Background(), artifact.ArtifactID); err != nil {
		t.Fatalf("stat sentinel object after delete: %v", err)
	} else if !exists {
		t.Fatal("Delete removed the <artifact_id>.ext4 object of an EROFS artifact row; it must never be touched")
	}
	var remaining models.RootfsArtifact
	err = db.Unscoped().Where("artifact_id = ?", artifact.ArtifactID).First(&remaining).Error
	if err == nil {
		t.Fatalf("artifact row still present after Delete: %+v", remaining)
	}
}
