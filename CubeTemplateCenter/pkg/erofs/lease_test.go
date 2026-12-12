// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// steppingIndex leases one diffID as `first` on its first call and `after`
// on every later call, so tests can simulate a status transition across
// Build's lease-poll loop; every other diff id is reported LeaseMissing.
type steppingIndex struct {
	calls  int
	diffID string
	first  LayerLease
	after  LayerLease
}

func (s *steppingIndex) Lease(_ context.Context, _ string, diffIDs []string) ([]LayerLease, error) {
	s.calls++
	out := make([]LayerLease, len(diffIDs))
	for i, d := range diffIDs {
		switch {
		case d != s.diffID:
			out[i] = LayerLease{DiffID: d, Status: LeaseMissing}
		case s.calls == 1:
			out[i] = s.first
		default:
			out[i] = s.after
		}
	}
	return out, nil
}

func TestBuildLeaseDeletingBecomesMissing(t *testing.T) {
	conv := realConverter(t)
	store := newMemStore()
	layers := testImageLayers(t)
	idx := &steppingIndex{
		diffID: layers[0].diffID,
		first:  LayerLease{DiffID: layers[0].diffID, Status: LeaseDeleting},
		after:  LayerLease{DiffID: layers[0].diffID, Status: LeaseMissing},
	}
	res, err := Build(context.Background(), BuildParams{
		ArtifactID: "rfs-deleting-missing", Converter: conv, Layers: asLayers(layers), Inject: testInject(),
		Store: store, Index: idx, WorkDir: t.TempDir(), Logf: t.Logf,
		DeletingPoll: 10 * time.Millisecond, DeletingWait: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if res.ConvertedLayers != 2 || res.ReusedLayers != 0 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if idx.calls < 2 {
		t.Fatalf("Lease was called %d times, want at least 2 (initial + after the deleting status cleared)", idx.calls)
	}
}

func TestBuildLeaseDeletingTimesOut(t *testing.T) {
	conv := realConverter(t)
	store := newMemStore()
	layers := testImageLayers(t)
	idx := fixedIndex{layers[0].diffID: {DiffID: layers[0].diffID, Status: LeaseDeleting}}
	_, err := Build(context.Background(), BuildParams{
		ArtifactID: "rfs-deleting-timeout", Converter: conv, Layers: asLayers(layers), Inject: testInject(),
		Store: store, Index: idx, WorkDir: t.TempDir(), Logf: t.Logf,
		DeletingPoll: 5 * time.Millisecond, DeletingWait: 40 * time.Millisecond,
	})
	if !errors.Is(err, ErrLayerBlobDeleting) {
		t.Fatalf("Build error = %v, want ErrLayerBlobDeleting", err)
	}
	var be *BuildError
	if !errors.As(err, &be) {
		t.Fatalf("error is not *BuildError: %v", err)
	}
	if len(be.Stored) != 0 {
		t.Fatalf("a build that never got past leasing must not have stored anything, got %+v", be.Stored)
	}
}

func TestBuildLeaseAvailableRevivedObjectGone(t *testing.T) {
	conv := realConverter(t)
	layers := testImageLayers(t)

	// First build populates a manifest with a real blob record for layer 0,
	// but its object is placed in a store the second build never sees.
	first := buildWith(t, conv, newMemStore(), "rfs-revived-seed", layers, nil)
	blob := first.Manifest.Layers[0]

	store := newMemStore() // empty: the leased object does not exist here
	idx := fixedIndex{layers[0].diffID: {DiffID: layers[0].diffID, Status: LeaseAvailable, Revived: true, Blob: blob}}
	opensBefore := layers[0].opens
	res, err := Build(context.Background(), BuildParams{
		ArtifactID: "rfs-revived-gone", Converter: conv, Layers: asLayers(layers), Inject: testInject(),
		Store: store, Index: idx, WorkDir: t.TempDir(), Logf: t.Logf,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if res.ReusedLayers != 0 || res.ConvertedLayers != 2 {
		t.Fatalf("a leased blob whose object is gone must be converted again, got %+v", res)
	}
	if layers[0].opens != opensBefore+1 {
		t.Fatalf("layer 0 was not re-read to convert it again: opens %d -> %d", opensBefore, layers[0].opens)
	}
	if _, _, err := store.Stat(context.Background(), blob.ObjectKey); err != nil {
		t.Fatalf("layer 0 was not re-uploaded: %v", err)
	}
}

func TestBuildLeaseAvailableSizeMismatchFails(t *testing.T) {
	conv := realConverter(t)
	layers := testImageLayers(t)

	store := newMemStore()
	first := buildWith(t, conv, store, "rfs-size-mismatch-seed", layers, nil)
	blob := first.Manifest.Layers[0]
	blob.CompressedSize++ // no longer matches what is actually stored

	idx := fixedIndex{layers[0].diffID: {DiffID: layers[0].diffID, Status: LeaseAvailable, Blob: blob}}
	_, err := Build(context.Background(), BuildParams{
		ArtifactID: "rfs-size-mismatch", Converter: conv, Layers: asLayers(layers), Inject: testInject(),
		Store: store, Index: idx, WorkDir: t.TempDir(), Logf: t.Logf,
	})
	if err == nil {
		t.Fatal("Build must fail when a leased blob record's size does not match the stored object")
	}
}

func TestBuildStoreIfNotExistsIdenticalObjectIsReused(t *testing.T) {
	conv := realConverter(t)
	layers := testImageLayers(t)

	seed := newMemStore()
	first := buildWith(t, conv, seed, "rfs-ifnotexists-identical-seed", layers, nil)
	key := first.Manifest.Layers[0].ObjectKey
	raw := rawStoredBytes(t, seed, key)

	store := newMemStore()
	seedRawObject(t, store, key, raw)

	res, err := Build(context.Background(), BuildParams{
		ArtifactID: "rfs-ifnotexists-identical", Converter: conv, Layers: asLayers(layers), Inject: testInject(),
		Store: store, WorkDir: t.TempDir(), Logf: t.Logf,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if res.Manifest.Layers[0].CompressedSize != int64(len(raw)) {
		t.Fatalf("layer 0 compressed size = %d, want %d (the pre-seeded object's size)", res.Manifest.Layers[0].CompressedSize, len(raw))
	}
}

func TestBuildStoreIfNotExistsOtherFramingOfSameBlobIsReused(t *testing.T) {
	conv := realConverter(t)
	layers := testImageLayers(t)

	seed := newMemStore()
	first := buildWith(t, conv, seed, "rfs-ifnotexists-reframe-seed", layers, nil)
	key := first.Manifest.Layers[0].ObjectKey
	raw := rawStoredBytes(t, seed, key)

	var uncompressed bytes.Buffer
	if _, err := Decompress(&uncompressed, bytes.NewReader(raw)); err != nil {
		t.Fatalf("decompress seeded object: %v", err)
	}
	altCompressed := recompressSingleFrame(t, uncompressed.Bytes())
	if bytes.Equal(altCompressed, raw) {
		t.Fatal("test setup produced the same bytes as the original compression; cannot exercise the differing-framing path")
	}

	store := newMemStore()
	seedRawObject(t, store, key, altCompressed)

	res, err := Build(context.Background(), BuildParams{
		ArtifactID: "rfs-ifnotexists-reframe", Converter: conv, Layers: asLayers(layers), Inject: testInject(),
		Store: store, WorkDir: t.TempDir(), Logf: t.Logf,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if res.Manifest.Layers[0].CompressedSize != int64(len(altCompressed)) {
		t.Fatalf("layer 0 compressed size = %d, want %d (the pre-seeded alternate framing's size)",
			res.Manifest.Layers[0].CompressedSize, len(altCompressed))
	}
}

func TestBuildStoreIfNotExistsDifferentBlobFails(t *testing.T) {
	conv := realConverter(t)
	layers := testImageLayers(t)

	seed := newMemStore()
	first := buildWith(t, conv, seed, "rfs-ifnotexists-conflict-seed", layers, nil)
	key := first.Manifest.Layers[0].ObjectKey

	var otherCompressed bytes.Buffer
	if _, err := Compress(context.Background(), &otherCompressed, bytes.NewReader([]byte("totally different blob content, not layer 0 at all")), 1); err != nil {
		t.Fatalf("compress unrelated content: %v", err)
	}

	store := newMemStore()
	seedRawObject(t, store, key, otherCompressed.Bytes())

	_, err := Build(context.Background(), BuildParams{
		ArtifactID: "rfs-ifnotexists-conflict", Converter: conv, Layers: asLayers(layers), Inject: testInject(),
		Store: store, WorkDir: t.TempDir(), Logf: t.Logf,
	})
	if err == nil {
		t.Fatal("Build must fail when the object key is already held by a different blob")
	}
}

// failingPutStore fails PutIfNotExists for any key containing failSubstr,
// after recording the call like memStore otherwise would.
type failingPutStore struct {
	memStore
	failSubstr string
}

func (s failingPutStore) PutIfNotExists(ctx context.Context, key string, r io.Reader, size int64, sha string) error {
	if containsSubstr(key, s.failSubstr) {
		return errors.New("simulated store failure")
	}
	return s.memStore.PutIfNotExists(ctx, key, r, size, sha)
}

func containsSubstr(s, substr string) bool {
	return len(substr) == 0 || indexOf(s, substr) >= 0
}

func indexOf(s, substr string) int {
	for i := 0; i+len(substr) <= len(s); i++ {
		if s[i:i+len(substr)] == substr {
			return i
		}
	}
	return -1
}

func TestBuildFailingMetaPutReturnsBuildErrorWithoutReusedLayers(t *testing.T) {
	conv := realConverter(t)
	layers := testImageLayers(t)
	seed := newMemStore()
	first := buildWith(t, conv, seed, "rfs-failing-put-seed", layers, nil)

	store := failingPutStore{memStore: newMemStore(), failSubstr: "/" + string(rootfsmanifest.RoleMeta) + "-"}
	idx := fixedIndex{layers[0].diffID: {DiffID: layers[0].diffID, Status: LeaseAvailable, Blob: first.Manifest.Layers[0]}}
	// The leased layer's object must actually be present in this build's
	// store for it to be reused rather than converted again.
	seedRawObject(t, store.memStore, first.Manifest.Layers[0].ObjectKey, rawStoredBytes(t, seed, first.Manifest.Layers[0].ObjectKey))

	_, err := Build(context.Background(), BuildParams{
		ArtifactID: "rfs-failing-put", Converter: conv, Layers: asLayers(layers), Inject: testInject(),
		Store: store, Index: idx, WorkDir: t.TempDir(), Logf: t.Logf,
	})
	var be *BuildError
	if !errors.As(err, &be) {
		t.Fatalf("error is not *BuildError: %v", err)
	}
	for _, o := range be.Stored {
		if o.Blob.DiffID == layers[0].diffID {
			t.Fatalf("reused layer must never appear in BuildError.Stored: %+v", o)
		}
	}
	sawLayer1 := false
	for _, o := range be.Stored {
		if o.Role == rootfsmanifest.RoleLayer && o.Blob.DiffID == layers[1].diffID {
			sawLayer1 = true
		}
	}
	if !sawLayer1 {
		t.Fatalf("BuildError.Stored must list the converted layer that was uploaded before the meta put failed: %+v", be.Stored)
	}
}

func TestBuildReusedLayerMissingCaptureIsReadOnceAndCached(t *testing.T) {
	conv := realConverter(t)
	layers := testImageLayers(t)
	store := newMemStore()
	first := buildWith(t, conv, store, "rfs-missing-capture-seed", layers, nil)
	blob := first.Manifest.Layers[0]

	capKey, ok := LayerCaptureObjectKey(blob.ObjectKey)
	if !ok {
		t.Fatalf("no capture key for %s", blob.ObjectKey)
	}
	if err := store.s.Delete(context.Background(), capKey); err != nil {
		t.Fatalf("remove capture object: %v", err)
	}
	if _, _, err := store.Stat(context.Background(), capKey); err == nil {
		t.Fatal("capture object was not actually removed")
	}

	idx := fixedIndex{layers[0].diffID: {DiffID: layers[0].diffID, Status: LeaseAvailable, Blob: blob}}
	opensBefore := layers[0].opens
	res, err := Build(context.Background(), BuildParams{
		ArtifactID: "rfs-missing-capture", Converter: conv, Layers: asLayers(layers), Inject: testInject(),
		Store: store, Index: idx, WorkDir: t.TempDir(), Logf: t.Logf,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if res.ReusedLayers != 1 {
		t.Fatalf("layer 0 should have been reused via its lease, got %+v", res)
	}
	if layers[0].opens != opensBefore+1 {
		t.Fatalf("layer 0 was opened %d time(s) to recover its missing capture, want exactly 1 more", layers[0].opens-opensBefore)
	}
	if _, _, err := store.Stat(context.Background(), capKey); err != nil {
		t.Fatalf("capture object was not re-stored after being read from the layer tar: %v", err)
	}
}

// rawStoredBytes reads the exact compressed bytes stored under key, without
// decompressing them.
func rawStoredBytes(t *testing.T, store memStore, key string) []byte {
	t.Helper()
	rc, err := store.s.Get(context.Background(), key, blobstore.GetOptions{})
	if err != nil {
		t.Fatalf("get raw object %s: %v", key, err)
	}
	defer rc.Body.Close()
	data, err := io.ReadAll(rc.Body)
	if err != nil {
		t.Fatalf("read raw object %s: %v", key, err)
	}
	return data
}

// seedRawObject places data directly under key, bypassing IfNotExists, so a
// test can simulate an object another build already stored there.
func seedRawObject(t *testing.T, store memStore, key string, data []byte) {
	t.Helper()
	sum := sha256.Sum256(data)
	if _, err := store.s.Put(context.Background(), key, bytes.NewReader(data), blobstore.PutOptions{
		Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:]),
	}); err != nil {
		t.Fatalf("seed object %s: %v", key, err)
	}
}

// recompressSingleFrame re-encodes uncompressed with a different zstd level
// as one plain frame (not the FrameSize-chunked, independent-frame layout
// Compress produces), so the result decompresses to the same bytes but is a
// different byte-for-byte object than Compress would ever produce.
func recompressSingleFrame(t *testing.T, uncompressed []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		t.Fatalf("create zstd encoder: %v", err)
	}
	defer enc.Close()
	return enc.EncodeAll(uncompressed, nil)
}
