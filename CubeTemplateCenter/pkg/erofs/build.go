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
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
	"golang.org/x/sync/errgroup"
)

const (
	// DefaultLayerConcurrency bounds how many layers one build converts,
	// compresses and uploads at once.
	DefaultLayerConcurrency = 8
	// defaultCompressWorkers is the per-object frame compression fan-out.
	defaultCompressWorkers = 4
	// Defaults for waiting out a layer blob the blob GC is deleting.
	defaultDeletingPoll = 10 * time.Second
	defaultDeletingWait = 10 * time.Minute
	// maxLeaseBatch is the most diff ids one lease request may name.
	maxLeaseBatch = 512
)

// ErrLayerBlobDeleting fails a build that waited too long for the blob GC to
// finish deleting a layer blob it needs. The object cannot be reused, and
// uploading the layer again would put it under the very key the GC is
// deleting, so the build fails and has to run again later.
var ErrLayerBlobDeleting = errors.New("a layer blob this build needs is being deleted by the blob GC")

// Layer is one OCI layer of the source image.
type Layer interface {
	// DiffID is the digest ("sha256:<hex>") of the uncompressed layer tar.
	DiffID() string
	// Open returns the uncompressed layer tar.
	Open(ctx context.Context) (io.ReadCloser, error)
}

// ObjectStore holds the compressed objects of every artifact. Keys are
// relative to the artifact store; the store adds its own prefix.
type ObjectStore interface {
	// PutIfNotExists stores r (size bytes whose hex sha256 is sha256Hex)
	// under key unless key already holds an object, in which case it fails
	// with an error blobstore.IsAlreadyExists recognizes.
	PutIfNotExists(ctx context.Context, key string, r io.Reader, size int64, sha256Hex string) error
	// Get opens a stored object.
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	// Stat returns the size of a stored object and its hex sha256 when the
	// store recorded one. A missing object fails with an error
	// blobstore.IsNotExist recognizes.
	Stat(ctx context.Context, key string) (size int64, sha256Hex string, err error)
}

// Lease statuses of a layer blob (see LayerIndex).
const (
	LeaseAvailable = "available"
	LeaseMissing   = "missing"
	LeaseDeleting  = "deleting"
)

// LayerLease is the outcome of leasing one layer blob.
type LayerLease struct {
	DiffID string
	// Status is LeaseAvailable (Blob is stored and held for the build),
	// LeaseMissing (convert and upload the layer) or LeaseDeleting (neither
	// reuse the blob nor upload to its key until the status changes).
	Status string
	// Revived reports that the blob was waiting for deletion; a delete may
	// already have removed the object.
	Revived bool
	Blob    rootfsmanifest.Blob
}

// LayerIndex knows which layer blobs are already stored (CubeMaster's blob
// records) and holds the ones a build reuses until it registers them.
type LayerIndex interface {
	// Lease looks up the layer blobs converterID converted from diffIDs (at
	// most 512) and holds the stored ones; one result per diff id, in order.
	Lease(ctx context.Context, converterID string, diffIDs []string) ([]LayerLease, error)
}

// BuildParams describes one EROFS artifact build.
type BuildParams struct {
	ArtifactID string
	Converter  *Converter
	// Layers are the image layers, bottom first.
	Layers []Layer
	Inject InjectSpec
	Store  ObjectStore
	// Index, when set, lists and holds the layer blobs already stored; those
	// layers are neither converted nor stored again. Nil converts every
	// layer.
	Index LayerIndex
	// Cache, when set, keeps uncompressed layer blobs across builds. A
	// reused blob missing from it is fetched from Store.
	Cache *BlobCache
	// WorkDir holds the uncompressed blobs while the build runs.
	WorkDir string
	// LayerConcurrency defaults to DefaultLayerConcurrency.
	LayerConcurrency int
	// CompressWorkers is the frame compression fan-out per object.
	CompressWorkers int
	// DeletingPoll and DeletingWait control how often and for how long a
	// layer blob the GC is deleting is leased again before the build fails
	// with ErrLayerBlobDeleting. Zero takes the defaults.
	DeletingPoll, DeletingWait time.Duration
	// Logf receives progress and timings. Nil discards them.
	Logf func(format string, args ...any)
}

// StoredObject is an object a build stored, or started to store.
type StoredObject struct {
	Role rootfsmanifest.Role
	Blob rootfsmanifest.Blob
}

// BuildResult is a complete artifact: every object it names is stored.
type BuildResult struct {
	Manifest *rootfsmanifest.Manifest
	// Digest identifies the manifest and the composite image built from it.
	Digest string
	// ReusedDiffIDs are the layers taken from stored blobs (sorted, unique).
	// Their blob rows must still exist when the artifact is registered.
	ReusedDiffIDs []string
	// ReusedLayers and ConvertedLayers count the distinct layers taken from
	// stored blobs and converted by this build.
	ReusedLayers, ConvertedLayers int
	// Stored lists the objects this build stored itself: its converted
	// layers and its own inject and meta, never a layer it reused.
	Stored []StoredObject
}

// BuildError is the error of a build that failed once it had started.
// Stored lists the objects the build stored (or started to store) before it
// failed; no manifest names them, so the caller hands them to whatever
// reclaims unreferenced objects.
type BuildError struct {
	Err    error
	Stored []StoredObject
}

func (e *BuildError) Error() string { return e.Err.Error() }
func (e *BuildError) Unwrap() error { return e.Err }

// convertedBlob is one uncompressed blob in the work dir (or the cache).
type convertedBlob struct {
	path string
	blob rootfsmanifest.Blob
	// compressedSHA is the hex sha256 of <path>.zst once compressed.
	compressedSHA string
}

// Build converts every layer with the pinned converter (or reuses its
// stored blob), builds the inject layer and the meta image, stores each new
// object as framed zstd, and returns the manifest. It returns only after
// every object is stored, so a manifest it returns is always complete; it
// never falls back to another format. Once started, it fails with a
// *BuildError.
func Build(ctx context.Context, p BuildParams) (res *BuildResult, err error) {
	if p.Converter == nil || p.Store == nil || len(p.Layers) == 0 || strings.TrimSpace(p.ArtifactID) == "" {
		return nil, errors.New("erofs build needs an artifact id, a converter, a store and at least one layer")
	}
	logf := p.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if err := os.MkdirAll(p.WorkDir, 0o755); err != nil {
		return nil, fmt.Errorf("create erofs work dir: %w", err)
	}
	work, err := os.MkdirTemp(p.WorkDir, "erofs-"+p.ArtifactID+"-")
	if err != nil {
		return nil, fmt.Errorf("create erofs work dir: %w", err)
	}
	defer os.RemoveAll(work)
	b := &builder{p: p, work: work, logf: logf, converterID: p.Converter.ID(), capture: newInjectCapture(p.Inject)}
	defer b.releaseAll()
	defer func() {
		if err != nil {
			b.mu.Lock()
			err = &BuildError{Err: err, Stored: slices.Clone(b.stored)}
			b.mu.Unlock()
		}
	}()
	if b.p.CompressWorkers <= 0 {
		b.p.CompressWorkers = defaultCompressWorkers
	}

	start := time.Now()
	leases, err := b.leaseLayers(ctx)
	if err != nil {
		return nil, err
	}
	layers, changes, err := b.convertLayers(ctx, leases)
	if err != nil {
		return nil, err
	}
	inject, err := b.buildInject(ctx, changes)
	if err != nil {
		return nil, err
	}
	m, meta, err := b.buildMeta(ctx, layers, inject)
	if err != nil {
		return nil, err
	}
	// Meta and inject belong to this artifact only; store them last so the
	// artifact's own objects appear only once everything it names exists.
	if err := b.store(ctx, rootfsmanifest.RoleInject, &inject); err != nil {
		return nil, err
	}
	m.Inject = inject.blob
	if err := b.store(ctx, rootfsmanifest.RoleMeta, &meta); err != nil {
		return nil, err
	}
	m.Meta = meta.blob
	// A conflicting upload may have changed a compressed size; re-validate.
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("assemble rootfs manifest: %w", err)
	}
	digest, err := m.Digest()
	if err != nil {
		return nil, err
	}
	reused, converted := int(b.reused.Load()), int(b.converted.Load())
	logf("erofs artifact %s built: %d layers (%d reused, %d converted), composite %d bytes, manifest %s, %s",
		p.ArtifactID, len(m.Layers), reused, converted, m.CompositeSize, digest, time.Since(start).Round(time.Millisecond))
	b.mu.Lock()
	reusedDiffIDs := slices.Compact(slices.Sorted(slices.Values(b.reusedDiffIDs)))
	stored := slices.Clone(b.stored)
	b.mu.Unlock()
	return &BuildResult{
		Manifest: m, Digest: digest, ReusedDiffIDs: reusedDiffIDs,
		ReusedLayers: reused, ConvertedLayers: converted, Stored: stored,
	}, nil
}

type builder struct {
	p           BuildParams
	work        string
	logf        func(string, ...any)
	converterID string
	capture     *injectCapture

	reused, converted atomic.Int32
	mu                sync.Mutex
	releases          []func()
	reusedDiffIDs     []string
	// stored lists every object this build started to store.
	stored []StoredObject
}

// hold keeps a cache entry pinned until the build ends.
func (b *builder) hold(release func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.releases = append(b.releases, release)
}

func (b *builder) releaseAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.releases {
		r()
	}
	b.releases = nil
}

// distinctDiffIDs returns the diff ids of the layers in first-seen order.
func (b *builder) distinctDiffIDs() ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for i, l := range b.p.Layers {
		id := l.DiffID()
		if !rootfsmanifest.IsDigest(id) {
			return nil, fmt.Errorf("layer %d: malformed diff id %q", i, id)
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}

// leaseLayers leases every distinct layer and waits out the ones the blob GC
// is deleting: they are leased again every DeletingPoll until they are
// stored or missing, for at most DeletingWait.
func (b *builder) leaseLayers(ctx context.Context) (map[string]LayerLease, error) {
	ids, err := b.distinctDiffIDs()
	if err != nil {
		return nil, err
	}
	out := make(map[string]LayerLease, len(ids))
	if b.p.Index == nil {
		for _, id := range ids {
			out[id] = LayerLease{DiffID: id, Status: LeaseMissing}
		}
		return out, nil
	}
	poll, wait := b.p.DeletingPoll, b.p.DeletingWait
	if poll <= 0 {
		poll = defaultDeletingPoll
	}
	if wait <= 0 {
		wait = defaultDeletingWait
	}
	deadline := time.Now().Add(wait)
	pending := ids
	for {
		var deleting []string
		for start := 0; start < len(pending); start += maxLeaseBatch {
			batch := pending[start:min(start+maxLeaseBatch, len(pending))]
			leases, err := b.p.Index.Lease(ctx, b.converterID, batch)
			if err != nil {
				return nil, fmt.Errorf("lease stored layer blobs: %w", err)
			}
			if len(leases) != len(batch) {
				return nil, fmt.Errorf("lease stored layer blobs: %d results for %d layers", len(leases), len(batch))
			}
			for i, l := range leases {
				if l.DiffID != batch[i] {
					return nil, fmt.Errorf("lease stored layer blobs: result %d is for %s, want %s", i, l.DiffID, batch[i])
				}
				switch l.Status {
				case LeaseAvailable, LeaseMissing:
					out[l.DiffID] = l
				case LeaseDeleting:
					deleting = append(deleting, l.DiffID)
				default:
					return nil, fmt.Errorf("lease stored layer blobs: layer %s has unknown status %q", l.DiffID, l.Status)
				}
			}
		}
		if len(deleting) == 0 {
			return out, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w: layers %s are still being deleted after %s; build the template again later",
				ErrLayerBlobDeleting, strings.Join(deleting, ", "), wait)
		}
		b.logf("erofs: the blob GC is deleting %d layer blob(s) this build needs; leasing them again in %s", len(deleting), poll)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(poll):
		}
		pending = deleting
	}
}

// convertLayers converts or reuses every distinct layer. The returned
// slices are in layer order; repeated layers share one blob.
func (b *builder) convertLayers(ctx context.Context, leases map[string]LayerLease) ([]convertedBlob, []*layerChanges, error) {
	type result struct {
		blob    convertedBlob
		changes *layerChanges
	}
	byDiffID := map[string]*result{}
	firstIndex := map[string]int{}
	for i, l := range b.p.Layers {
		id := l.DiffID()
		if _, ok := byDiffID[id]; !ok {
			byDiffID[id] = &result{}
			firstIndex[id] = i
		}
	}
	g, gctx := errgroup.WithContext(ctx)
	limit := b.p.LayerConcurrency
	if limit <= 0 {
		limit = DefaultLayerConcurrency
	}
	g.SetLimit(limit)
	for id, r := range byDiffID {
		index := firstIndex[id]
		l := b.p.Layers[index]
		lease := leases[id]
		g.Go(func() error {
			blob, changes, err := b.layer(gctx, index, l, lease)
			if err != nil {
				return err
			}
			r.blob, r.changes = blob, changes
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, nil, err
	}
	blobs := make([]convertedBlob, len(b.p.Layers))
	changes := make([]*layerChanges, len(b.p.Layers))
	for i, l := range b.p.Layers {
		r := byDiffID[l.DiffID()]
		blobs[i], changes[i] = r.blob, r.changes
	}
	return blobs, changes, nil
}

// convertLayer streams one layer tar into mkfs.erofs while hashing it (to
// check the diffID) and capturing the paths the inject layer needs.
func (b *builder) convertLayer(ctx context.Context, index int, l Layer) (convertedBlob, *layerChanges, error) {
	diffID := l.DiffID()
	start := time.Now()
	rc, err := l.Open(ctx)
	if err != nil {
		return convertedBlob{}, nil, fmt.Errorf("layer %d (%s): open: %w", index, diffID, err)
	}
	defer rc.Close()

	digest := sha256.New()
	pr, pw := io.Pipe()
	type captured struct {
		changes *layerChanges
		err     error
	}
	capDone := make(chan captured, 1)
	go func() {
		ch, err := b.capture.capture(pr)
		_, _ = io.Copy(io.Discard, pr) // drain the tar's trailing padding
		pr.CloseWithError(err)
		capDone <- captured{ch, err}
	}()
	src := io.TeeReader(rc, io.MultiWriter(digest, pw))

	out := filepath.Join(b.work, fmt.Sprintf("layer-%03d.erofs", index))
	convErr := b.p.Converter.ConvertTar(ctx, src, "layer:"+diffID, out)
	if convErr == nil {
		// mkfs.erofs may stop before the end-of-archive padding.
		_, convErr = io.Copy(io.Discard, src)
	}
	pw.CloseWithError(convErr)
	cap := <-capDone
	if convErr != nil {
		return convertedBlob{}, nil, fmt.Errorf("layer %d (%s): convert: %w", index, diffID, convErr)
	}
	if got := "sha256:" + hex.EncodeToString(digest.Sum(nil)); got != diffID {
		return convertedBlob{}, nil, fmt.Errorf("layer %d: content digest %s does not match diff id %s", index, got, diffID)
	}
	if cap.err != nil {
		return convertedBlob{}, nil, fmt.Errorf("layer %d (%s): %w", index, diffID, cap.err)
	}
	blob, err := describeBlob(out, diffID)
	if err != nil {
		return convertedBlob{}, nil, err
	}
	if blob.blob.ObjectKey, err = rootfsmanifest.LayerObjectKey(b.converterID, diffID, blob.blob.SHA256); err != nil {
		return convertedBlob{}, nil, err
	}
	b.logf("erofs layer %d %s converted: %d bytes in %s", index, diffID, blob.blob.Size, time.Since(start).Round(time.Millisecond))
	return blob, cap.changes, nil
}

func (b *builder) buildInject(ctx context.Context, changes []*layerChanges) (convertedBlob, error) {
	start := time.Now()
	tarData, err := buildInjectTar(ctx, b.p.Inject, b.capture, changes, b.work)
	if err != nil {
		return convertedBlob{}, err
	}
	sum := sha256.Sum256(tarData)
	out := filepath.Join(b.work, "inject.erofs")
	if err := b.p.Converter.ConvertTar(ctx, bytes.NewReader(tarData), "inject:"+hex.EncodeToString(sum[:]), out); err != nil {
		return convertedBlob{}, fmt.Errorf("convert inject layer: %w", err)
	}
	blob, err := describeBlob(out, "")
	if err != nil {
		return convertedBlob{}, err
	}
	if blob.blob.ObjectKey, err = rootfsmanifest.ArtifactObjectKey(b.p.ArtifactID, rootfsmanifest.RoleInject, blob.blob.SHA256); err != nil {
		return convertedBlob{}, err
	}
	if err := b.compressBlob(ctx, &blob); err != nil {
		return convertedBlob{}, err
	}
	b.logf("erofs inject layer built: %d bytes in %s", blob.blob.Size, time.Since(start).Round(time.Millisecond))
	return blob, nil
}

// buildMeta merges the blobs with rebuild mode, restores the root directory
// mode, and checks the result against the manifest layout before anything
// refers to it.
func (b *builder) buildMeta(ctx context.Context, layers []convertedBlob, inject convertedBlob) (*rootfsmanifest.Manifest, convertedBlob, error) {
	start := time.Now()
	paths := make([]string, 0, len(layers)+1)
	shas := make([]string, 0, len(layers)+1)
	for _, l := range layers {
		paths, shas = append(paths, l.path), append(shas, l.blob.SHA256)
	}
	paths, shas = append(paths, inject.path), append(shas, inject.blob.SHA256)
	out := filepath.Join(b.work, "meta.erofs")
	if err := b.p.Converter.BuildMeta(ctx, "meta:"+strings.Join(shas, ","), out, paths); err != nil {
		return nil, convertedBlob{}, fmt.Errorf("build meta: %w", err)
	}
	if err := SetRootMode(out, rootfsmanifest.MetaRootMode); err != nil {
		return nil, convertedBlob{}, fmt.Errorf("build meta: set root mode: %w", err)
	}
	meta, err := describeBlob(out, "")
	if err != nil {
		return nil, convertedBlob{}, err
	}
	if meta.blob.ObjectKey, err = rootfsmanifest.ArtifactObjectKey(b.p.ArtifactID, rootfsmanifest.RoleMeta, meta.blob.SHA256); err != nil {
		return nil, convertedBlob{}, err
	}
	if err := b.compressBlob(ctx, &meta); err != nil {
		return nil, convertedBlob{}, err
	}
	layerBlobs := make([]rootfsmanifest.Blob, len(layers))
	for i, l := range layers {
		layerBlobs[i] = l.blob
	}
	m, err := rootfsmanifest.New(b.converterID, meta.blob, layerBlobs, inject.blob)
	if err != nil {
		return nil, convertedBlob{}, fmt.Errorf("assemble rootfs manifest: %w", err)
	}
	f, err := os.Open(out)
	if err != nil {
		return nil, convertedBlob{}, err
	}
	defer f.Close()
	if err := m.VerifyMeta(f); err != nil {
		return nil, convertedBlob{}, fmt.Errorf("meta built by mkfs.erofs does not match the manifest: %w", err)
	}
	b.logf("erofs meta built: %d bytes in %s", meta.blob.Size, time.Since(start).Round(time.Millisecond))
	return m, meta, nil
}

// describeBlob hashes an uncompressed blob.
func describeBlob(path, diffID string) (convertedBlob, error) {
	sum, size, err := fileDigest(path, sha256.New())
	if err != nil {
		return convertedBlob{}, err
	}
	return convertedBlob{path: path, blob: rootfsmanifest.Blob{
		DiffID: diffID, SHA256: "sha256:" + sum, Size: size,
	}}, nil
}

func fileDigest(path string, h hash.Hash) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, fmt.Errorf("hash %s: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// compressBlob writes <path>.zst into the work dir and records its size and
// sha256.
func (b *builder) compressBlob(ctx context.Context, c *convertedBlob) error {
	start := time.Now()
	src, err := os.Open(c.path)
	if err != nil {
		return err
	}
	defer src.Close()
	zst := b.zstPath(c)
	dst, err := os.Create(zst)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := Compress(ctx, io.MultiWriter(dst, h), src, b.p.CompressWorkers)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("compress %s: %w", filepath.Base(c.path), err)
	}
	c.blob.CompressedSize = n
	c.compressedSHA = hex.EncodeToString(h.Sum(nil))
	b.logf("erofs object %s compressed: %d -> %d bytes in %s", c.blob.ObjectKey, c.blob.Size, n, time.Since(start).Round(time.Millisecond))
	return nil
}

// zstPath is where the compressed form of a blob is written: next to it in
// the work dir, never in the cache.
func (b *builder) zstPath(c *convertedBlob) string {
	return filepath.Join(b.work, filepath.Base(c.path)+".zst")
}

// store uploads the compressed form of one blob under its object key, only
// if the key holds no object yet. The blob is listed as stored before the
// upload starts: a failed upload may still leave the object behind. When the
// key already holds an object (another build stored the same layer), it is
// used only if it holds this blob; its compressed size then replaces ours.
func (b *builder) store(ctx context.Context, role rootfsmanifest.Role, c *convertedBlob) error {
	start := time.Now()
	b.mu.Lock()
	idx := len(b.stored)
	b.stored = append(b.stored, StoredObject{Role: role, Blob: c.blob})
	b.mu.Unlock()
	zst := b.zstPath(c)
	f, err := os.Open(zst)
	if err != nil {
		return err
	}
	defer func() {
		f.Close()
		_ = os.Remove(zst)
	}()
	storedSize, shared, err := b.putShared(ctx, c.blob, f, c.compressedSHA)
	if err != nil {
		return fmt.Errorf("store %s: %w", c.blob.ObjectKey, err)
	}
	if shared {
		c.blob.CompressedSize = storedSize
		b.mu.Lock()
		b.stored[idx].Blob.CompressedSize = storedSize
		b.mu.Unlock()
		b.logf("erofs object %s already stored by another build; it holds the same blob, reusing it (%d bytes stored)",
			c.blob.ObjectKey, storedSize)
		return nil
	}
	b.logf("erofs object %s stored: %d -> %d bytes in %s", c.blob.ObjectKey, c.blob.Size, c.blob.CompressedSize, time.Since(start).Round(time.Millisecond))
	return nil
}

// putShared stores an object with IfNotExists. Layer keys are shared by every
// build of the same layer, so builds of different images can store the same
// key at the same time, and a put that loses the race fails (normally with
// ErrAlreadyExists, sometimes with another error from a store that rejects
// the overwrite late). The object already stored is used only when it holds
// exactly this blob; shared reports that case and storedSize is the size of
// the stored object. Otherwise the put's own error is returned.
func (b *builder) putShared(ctx context.Context, blob rootfsmanifest.Blob, r io.Reader, compressedSHA string) (storedSize int64, shared bool, err error) {
	putErr := b.p.Store.PutIfNotExists(ctx, blob.ObjectKey, r, blob.CompressedSize, compressedSHA)
	if putErr == nil {
		return blob.CompressedSize, false, nil
	}
	if ctx.Err() != nil {
		return 0, false, putErr
	}
	size, ok, err := b.matchStored(ctx, blob, compressedSHA)
	if err != nil {
		if blobstore.IsAlreadyExists(putErr) {
			return 0, false, fmt.Errorf("%w; check the object stored first: %v", putErr, err)
		}
		// Nothing readable is stored under the key: the put really failed.
		return 0, false, putErr
	}
	if !ok {
		return 0, false, fmt.Errorf("%w; the object stored first is not this blob (%s, %d bytes)", putErr, blob.SHA256, blob.Size)
	}
	if !blobstore.IsAlreadyExists(putErr) {
		b.logf("erofs object %s: upload failed (%v), but another build stored the same blob", blob.ObjectKey, putErr)
	}
	return size, true, nil
}

// matchStored reports whether the object stored under blob.ObjectKey holds
// blob: the very bytes this build compressed (same size and sha256), or
// other compressed bytes of the same uncompressed blob (same uncompressed
// size and sha256, checked by reading the object). size is the size of the
// stored object.
func (b *builder) matchStored(ctx context.Context, blob rootfsmanifest.Blob, compressedSHA string) (size int64, ok bool, err error) {
	statSize, statSHA, err := b.p.Store.Stat(ctx, blob.ObjectKey)
	if err != nil {
		return 0, false, err
	}
	if statSize == blob.CompressedSize && statSHA != "" && strings.EqualFold(statSHA, compressedSHA) {
		return statSize, true, nil
	}
	rc, err := b.p.Store.Get(ctx, blob.ObjectKey)
	if err != nil {
		return 0, false, err
	}
	defer rc.Close()
	counted := &countingReader{r: rc}
	h := sha256.New()
	n, err := Decompress(h, counted)
	if err != nil {
		// Not a framed zstd object: certainly not this blob.
		return 0, false, nil
	}
	if "sha256:"+hex.EncodeToString(h.Sum(nil)) != blob.SHA256 || n != blob.Size {
		return 0, false, nil
	}
	return counted.n, true, nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
