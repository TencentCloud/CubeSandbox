// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/blobstore"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// layer produces the blob and inject-path capture of one distinct layer:
// from the stored blob when the lease holds one that is still in the store,
// otherwise by converting the layer tar and storing the result.
func (b *builder) layer(ctx context.Context, index int, l Layer, lease LayerLease) (convertedBlob, *layerChanges, error) {
	diffID := l.DiffID()
	if lease.Status == LeaseAvailable {
		present, err := b.storedLayerPresent(ctx, index, diffID, lease)
		if err != nil {
			return convertedBlob{}, nil, err
		}
		if present {
			return b.reuseLayer(ctx, index, l, lease.Blob)
		}
	}
	return b.newLayer(ctx, index, l)
}

// storedLayerPresent checks a leased layer blob against the layer and the
// store. A blob whose object is gone (a delete that was reported as failed
// may still have removed it) is converted and uploaded again: the lease
// keeps the blob GC away from its key until the artifact is registered.
func (b *builder) storedLayerPresent(ctx context.Context, index int, diffID string, lease LayerLease) (bool, error) {
	stored := lease.Blob
	want, err := rootfsmanifest.LayerObjectKey(b.converterID, diffID, stored.SHA256)
	if err != nil || stored.DiffID != diffID || stored.ObjectKey != want || stored.Size <= 0 || stored.CompressedSize <= 0 {
		return false, fmt.Errorf("layer %d (%s): stored blob record %+v does not name this layer", index, diffID, stored)
	}
	size, _, err := b.p.Store.Stat(ctx, stored.ObjectKey)
	switch {
	case blobstore.IsNotExist(err):
		b.logf("erofs layer %d %s: stored blob %s is recorded (revived=%t) but its object is gone; converting the layer again",
			index, diffID, stored.ObjectKey, lease.Revived)
		return false, nil
	case err != nil:
		return false, fmt.Errorf("layer %d (%s): stat stored blob %s: %w", index, diffID, stored.ObjectKey, err)
	case size != stored.CompressedSize:
		return false, fmt.Errorf("layer %d (%s): stored blob %s is %d bytes, its record says %d",
			index, diffID, stored.ObjectKey, size, stored.CompressedSize)
	}
	return true, nil
}

// newLayer converts, compresses and stores a layer and its capture.
func (b *builder) newLayer(ctx context.Context, index int, l Layer) (convertedBlob, *layerChanges, error) {
	blob, changes, err := b.convertLayer(ctx, index, l)
	if err != nil {
		return convertedBlob{}, nil, err
	}
	if err := b.compressBlob(ctx, &blob); err != nil {
		return convertedBlob{}, nil, err
	}
	if err := b.store(ctx, rootfsmanifest.RoleLayer, &blob); err != nil {
		return convertedBlob{}, nil, err
	}
	if err := b.storeCapture(ctx, blob.blob.ObjectKey, l.DiffID(), changes); err != nil {
		return convertedBlob{}, nil, err
	}
	blob.path = b.cacheFile(blobCacheName(blob.blob.SHA256), blob.path)
	b.converted.Add(1)
	return blob, changes, nil
}

// reuseLayer takes a stored layer blob: from the local cache, else from the
// object store. The layer tar is read only when its capture is missing.
func (b *builder) reuseLayer(ctx context.Context, index int, l Layer, stored rootfsmanifest.Blob) (convertedBlob, *layerChanges, error) {
	diffID := l.DiffID()
	start := time.Now()
	path, source, err := b.localBlob(ctx, index, stored)
	if err != nil {
		return convertedBlob{}, nil, fmt.Errorf("layer %d (%s): %w", index, diffID, err)
	}
	changes, err := b.layerCapture(ctx, index, l, stored.ObjectKey)
	if err != nil {
		return convertedBlob{}, nil, err
	}
	b.reused.Add(1)
	b.mu.Lock()
	b.reusedDiffIDs = append(b.reusedDiffIDs, diffID)
	b.mu.Unlock()
	b.logf("erofs layer %d %s reused from %s: %d bytes in %s", index, diffID, source, stored.Size, time.Since(start).Round(time.Millisecond))
	return convertedBlob{path: path, blob: stored}, changes, nil
}

func blobCacheName(sha string) string {
	return strings.TrimPrefix(sha, "sha256:") + ".erofs"
}

func captureCacheName(converterID, diffID string) string {
	return converterID + "-" + strings.TrimPrefix(diffID, "sha256:") + ".capture.json"
}

// cacheFile moves a finished file into the cache, pinned for this build,
// and returns where it now is. Without a cache, or when adding fails, the
// file stays in the work dir.
func (b *builder) cacheFile(name, path string) string {
	if b.p.Cache == nil {
		return path
	}
	cached, release, err := b.p.Cache.Add(name, path)
	if err != nil {
		b.logf("erofs blob cache: %v (build continues uncached)", err)
		return path
	}
	b.hold(release)
	return cached
}

// localBlob returns an uncompressed copy of a stored blob, checked against
// its record, and where it came from.
func (b *builder) localBlob(ctx context.Context, index int, stored rootfsmanifest.Blob) (string, string, error) {
	name := blobCacheName(stored.SHA256)
	if b.p.Cache != nil {
		if path, release, ok := b.p.Cache.Acquire(name); ok {
			b.hold(release)
			return path, "cache", nil
		}
	}
	out := filepath.Join(b.work, fmt.Sprintf("layer-%03d.erofs", index))
	if err := b.fetch(ctx, stored, out); err != nil {
		return "", "", err
	}
	return b.cacheFile(name, out), "store", nil
}

// fetch downloads and decompresses a stored blob to out, checking its
// stored size, uncompressed size and sha256 against the record.
func (b *builder) fetch(ctx context.Context, stored rootfsmanifest.Blob, out string) error {
	rc, err := b.p.Store.Get(ctx, stored.ObjectKey)
	if err != nil {
		return fmt.Errorf("fetch %s: %w", stored.ObjectKey, err)
	}
	defer rc.Close()
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	counted := &countingReader{r: rc}
	digest := sha256.New()
	n, err := Decompress(io.MultiWriter(f, digest), counted)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(out)
		return fmt.Errorf("fetch %s: %w", stored.ObjectKey, err)
	}
	got := "sha256:" + hex.EncodeToString(digest.Sum(nil))
	if got != stored.SHA256 || n != stored.Size || counted.n != stored.CompressedSize {
		_ = os.Remove(out)
		return fmt.Errorf("fetched %s is %s (%d bytes, %d stored), its record says %s (%d bytes, %d stored)",
			stored.ObjectKey, got, n, counted.n, stored.SHA256, stored.Size, stored.CompressedSize)
	}
	return nil
}

// layerCapture returns the inject-path capture of a reused layer: from the
// cache, else the object store, else by reading the layer tar once (which
// also stores the capture for later builds).
func (b *builder) layerCapture(ctx context.Context, index int, l Layer, layerObjectKey string) (*layerChanges, error) {
	diffID := l.DiffID()
	name := captureCacheName(b.converterID, diffID)
	if b.p.Cache != nil {
		if path, release, ok := b.p.Cache.Acquire(name); ok {
			data, err := os.ReadFile(path)
			release()
			if err == nil {
				if ch, err := b.capture.decodeCapture(data); err == nil {
					return ch, nil
				}
			}
		}
	}
	key, _ := LayerCaptureObjectKey(layerObjectKey)
	data, err := b.getObject(ctx, key)
	if err == nil {
		ch, derr := b.capture.decodeCapture(data)
		if derr == nil {
			b.cacheBytes(name, data)
			return ch, nil
		}
		err = derr
	}
	b.logf("erofs layer %d %s: capture %s unusable (%v), reading the layer for its inject paths", index, diffID, key, err)
	ch, err := b.captureOnly(ctx, index, l)
	if err != nil {
		return nil, err
	}
	if err := b.storeCapture(ctx, layerObjectKey, diffID, ch); err != nil {
		return nil, err
	}
	return ch, nil
}

// captureOnly reads a layer tar, checking it against its diffID, and keeps
// only what the inject paths need.
func (b *builder) captureOnly(ctx context.Context, index int, l Layer) (*layerChanges, error) {
	diffID := l.DiffID()
	rc, err := l.Open(ctx)
	if err != nil {
		return nil, fmt.Errorf("layer %d (%s): open: %w", index, diffID, err)
	}
	defer rc.Close()
	digest := sha256.New()
	src := io.TeeReader(rc, digest)
	ch, err := b.capture.capture(src)
	if err != nil {
		return nil, fmt.Errorf("layer %d (%s): %w", index, diffID, err)
	}
	if _, err := io.Copy(io.Discard, src); err != nil {
		return nil, fmt.Errorf("layer %d (%s): read: %w", index, diffID, err)
	}
	if got := "sha256:" + hex.EncodeToString(digest.Sum(nil)); got != diffID {
		return nil, fmt.Errorf("layer %d: content digest %s does not match diff id %s", index, got, diffID)
	}
	return ch, nil
}

// storeCapture stores the capture of a layer next to its blob. A capture
// another build already stored under the key is kept: captures are a
// function of the layer, and one that does not decode is simply ignored by
// readers.
func (b *builder) storeCapture(ctx context.Context, layerObjectKey, diffID string, ch *layerChanges) error {
	data, err := b.capture.encodeCapture(ch)
	if err != nil {
		return err
	}
	key, ok := LayerCaptureObjectKey(layerObjectKey)
	if !ok {
		return fmt.Errorf("store layer capture: %q is not a layer blob object key", layerObjectKey)
	}
	var compressed bytes.Buffer
	n, err := Compress(ctx, &compressed, bytes.NewReader(data), b.p.CompressWorkers)
	if err != nil {
		return fmt.Errorf("compress layer capture: %w", err)
	}
	sum := sha256.Sum256(compressed.Bytes())
	if err := b.p.Store.PutIfNotExists(ctx, key, &compressed, n, hex.EncodeToString(sum[:])); err != nil && !blobstore.IsAlreadyExists(err) {
		return fmt.Errorf("store %s: %w", key, err)
	}
	b.cacheBytes(captureCacheName(b.converterID, diffID), data)
	return nil
}

// cacheBytes adds a small file to the cache; failures only cost a fetch.
func (b *builder) cacheBytes(name string, data []byte) {
	if b.p.Cache == nil {
		return
	}
	f, err := os.CreateTemp(b.work, "cache-")
	if err != nil {
		return
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return
	}
	if _, release, err := b.p.Cache.Add(name, f.Name()); err == nil {
		release()
	} else {
		_ = os.Remove(f.Name())
	}
}

// getObject reads a whole (small) stored object, decompressed.
func (b *builder) getObject(ctx context.Context, key string) ([]byte, error) {
	rc, err := b.p.Store.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	var buf bytes.Buffer
	if _, err := Decompress(&buf, rc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
