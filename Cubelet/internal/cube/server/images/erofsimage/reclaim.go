// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofsimage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/pkgs/rootfsmanifest"
)

// ManifestPath is where the manifest an EROFS composite image was built from
// is kept, next to its format record.
func ManifestPath(imagePath string) string { return imagePath + ".rootfs.manifest.json" }

// writeManifest atomically writes and syncs the manifest kept for imagePath.
func writeManifest(imagePath string, m *rootfsmanifest.Manifest) error {
	data, err := m.Marshal()
	if err != nil {
		return err
	}
	return pmem.WriteFileAtomic(ManifestPath(imagePath), data)
}

func manifestKept(imagePath string) bool {
	st, err := os.Stat(ManifestPath(imagePath))
	return err == nil && st.Mode().IsRegular()
}

// tempPrefixes are the names of the temporary files a compose of imagePath
// leaves behind when it is interrupted: the image, the kept manifest and the
// format record.
func tempPrefixes(imagePath string) []string {
	return []string{
		composeTempPrefix(imagePath),
		"." + filepath.Base(ManifestPath(imagePath)) + ".tmp-",
		"." + filepath.Base(pmem.RootfsRecordPath(imagePath)) + ".tmp-",
	}
}

// removeStaleCompositions deletes what an interrupted compose of imagePath
// left in its directory. The caller holds the image lock, so no compose of
// that image is running.
func removeStaleCompositions(ctx context.Context, imagePath string) {
	dir := filepath.Dir(imagePath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		for _, prefix := range tempPrefixes(imagePath) {
			if strings.HasPrefix(e.Name(), prefix) {
				if err := os.Remove(filepath.Join(dir, e.Name())); err == nil {
					log.G(ctx).Infof("EROFS rootfs: removed leftover %s", filepath.Join(dir, e.Name()))
				}
				break
			}
		}
	}
}

// blobDirLock serializes Reclaim (exclusive) against Prepare (shared) on
// one blob directory within this process.
var (
	blobDirLocksMu sync.Mutex
	blobDirLocks   = map[string]*sync.RWMutex{}
)

const blobDirLockPoll = 10 * time.Millisecond

// lockBlobDir takes the blob directory lock, shared or exclusive, and gives
// up when ctx ends. A waiting Reclaim does not hold back Prepares: Reclaim
// only frees space, and it can run on the next occasion.
func lockBlobDir(ctx context.Context, dir string, exclusive bool) (func(), error) {
	dir = filepath.Clean(dir)
	blobDirLocksMu.Lock()
	l, ok := blobDirLocks[dir]
	if !ok {
		l = &sync.RWMutex{}
		blobDirLocks[dir] = l
	}
	blobDirLocksMu.Unlock()
	try, unlock := l.TryRLock, l.RUnlock
	if exclusive {
		try, unlock = l.TryLock, l.Unlock
	}
	if try() {
		return unlock, nil
	}
	ticker := time.NewTicker(blobDirLockPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for the EROFS blob directory lock: %w", ctx.Err())
		case <-ticker.C:
			if try() {
				return unlock, nil
			}
		}
	}
}

// Reclaim deletes the blobs in BlobDir that no EROFS composite image under
// imageRoot (<imageRoot>/<id>/<id>.ext4) was built from, the temporary files
// of interrupted downloads, and the temporary files of interrupted
// compositions, and returns what it deleted. Each image's blobs come from the
// manifest kept next to it, checked against its format record. Images are
// never touched: a composite image shares its blobs' extents and does not
// need the blob files, so an image whose blobs cannot be told only costs a
// warning. Unknown files are left alone.
func (p *Preparer) Reclaim(ctx context.Context, imageRoot string) ([]string, error) {
	unlock, err := lockBlobDir(ctx, p.BlobDir, true)
	if err != nil {
		return nil, err
	}
	defer unlock()

	// With the exclusive lock no Prepare is composing, so every compose
	// temporary file is a leftover.
	removed, err := removeInterruptedCompositions(imageRoot)
	if err != nil {
		return removed, err
	}
	entries, err := os.ReadDir(p.BlobDir)
	if errors.Is(err, os.ErrNotExist) {
		return removed, nil
	}
	if err != nil {
		return removed, fmt.Errorf("list EROFS blobs: %w", err)
	}
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasPrefix(e.Name(), downloadTempPrefix) {
			if err := os.Remove(filepath.Join(p.BlobDir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return removed, err
			}
			removed = append(removed, filepath.Join(BlobDirName, e.Name()))
		}
	}
	used, unknown, err := blobsInUse(imageRoot)
	if err != nil {
		return removed, fmt.Errorf("list EROFS images: %w", err)
	}
	for _, u := range unknown {
		p.warnf(ctx, "EROFS blob reclaim: the blobs of %s cannot be told and are not kept: %v", u.imagePath, u.err)
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		name := e.Name()
		if !e.Type().IsRegular() || !isBlobName(name) || used[name] {
			continue
		}
		if err := os.Remove(filepath.Join(p.BlobDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		removed = append(removed, filepath.Join(BlobDirName, name))
	}
	return removed, nil
}

func (p *Preparer) warnf(ctx context.Context, format string, args ...any) {
	if p.Warnf != nil {
		p.Warnf(format, args...)
		return
	}
	log.G(ctx).Warnf(format, args...)
}

// artifactDirs lists the artifact directories under imageRoot; hidden
// directories, such as the blob directory, are not artifacts.
func artifactDirs(imageRoot string) ([]string, error) {
	entries, err := os.ReadDir(imageRoot)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			dirs = append(dirs, e.Name())
		}
	}
	return dirs, nil
}

// removeInterruptedCompositions deletes the temporary files interrupted
// compositions left in the artifact directories.
func removeInterruptedCompositions(imageRoot string) ([]string, error) {
	dirs, err := artifactDirs(imageRoot)
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, id := range dirs {
		imagePath := filepath.Join(imageRoot, id, id+".ext4")
		entries, err := os.ReadDir(filepath.Join(imageRoot, id))
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.Type().IsRegular() {
				continue
			}
			for _, prefix := range tempPrefixes(imagePath) {
				if !strings.HasPrefix(e.Name(), prefix) {
					continue
				}
				if err := os.Remove(filepath.Join(imageRoot, id, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
					return removed, err
				}
				removed = append(removed, filepath.Join(id, e.Name()))
				break
			}
		}
	}
	return removed, nil
}

// unknownImage is an EROFS image whose blobs cannot be told.
type unknownImage struct {
	imagePath string
	err       error
}

// blobsInUse returns the blob names (sha256 hex) the EROFS composite images
// under imageRoot were built from, and the images whose blobs cannot be told.
func blobsInUse(imageRoot string) (map[string]bool, []unknownImage, error) {
	dirs, err := artifactDirs(imageRoot)
	if err != nil {
		return nil, nil, err
	}
	used := map[string]bool{}
	var unknown []unknownImage
	for _, id := range dirs {
		imagePath := filepath.Join(imageRoot, id, id+".ext4")
		blobs, err := imageBlobs(imagePath)
		if err != nil {
			unknown = append(unknown, unknownImage{imagePath: imagePath, err: err})
			continue
		}
		for _, b := range blobs {
			used[b] = true
		}
	}
	return used, unknown, nil
}

// imageBlobs returns the blob names an EROFS image was built from; nil for
// an ext4 image or none.
func imageBlobs(imagePath string) ([]string, error) {
	rec, ok, err := pmem.ReadRootfsRecord(imagePath)
	if err != nil {
		return nil, err
	}
	if !ok || rec.Format != pmem.FsTypeErofs {
		return nil, nil
	}
	data, err := os.ReadFile(ManifestPath(imagePath)) // NOCC:Path Traversal()
	if err != nil {
		return nil, err
	}
	m, err := rootfsmanifest.Parse(data)
	if err != nil {
		return nil, err
	}
	digest, err := m.Digest()
	if err != nil {
		return nil, err
	}
	if digest != rec.ManifestDigest {
		return nil, fmt.Errorf("kept manifest is %s, the record says %s", digest, rec.ManifestDigest)
	}
	var names []string
	for _, e := range m.Extents() {
		names = append(names, strings.TrimPrefix(e.Blob.SHA256, "sha256:"))
	}
	return names, nil
}

// isBlobName reports whether name is a stored blob: a sha256 in lowercase hex.
func isBlobName(name string) bool {
	if len(name) != 64 {
		return false
	}
	for _, c := range name {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
