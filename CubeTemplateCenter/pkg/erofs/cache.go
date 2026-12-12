// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package erofs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// DefaultBlobCacheMaxDiskRatio is the default limit on how full the disk
	// of the layer blob cache may be, as a fraction of the whole disk.
	DefaultBlobCacheMaxDiskRatio = 0.8

	// DefaultBlobCacheReclaimInterval is how often a started cache re-checks
	// the disk on its own, so it also gives space back while no build runs.
	DefaultBlobCacheReclaimInterval = 5 * time.Minute
)

// blobCacheTmpPrefix marks files still being written into the cache.
const blobCacheTmpPrefix = ".tmp-"

// ErrBlobCacheDiskFull is returned by Add when the disk is above the cache's
// limit even with every other unused entry evicted. The file is left where it
// was; the build goes on without caching it.
var ErrBlobCacheDiskFull = errors.New("the disk is above its limit")

// DiskUsageFunc reports the total and the available bytes of the file system
// that holds dir. Available is what an unprivileged writer can still use.
type DiskUsageFunc func(dir string) (total, avail uint64, err error)

// diskUsage is the statfs-backed DiskUsageFunc.
func diskUsage(dir string) (total, avail uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	bsize := uint64(st.Bsize)
	return uint64(st.Blocks) * bsize, uint64(st.Bavail) * bsize, nil
}

// BlobCache keeps uncompressed layer blobs (and their inject-path captures)
// on local disk across builds, so a build that reuses a stored layer does
// not have to fetch it again to generate its meta.
//
// Its one limit is about the disk, not about itself: the whole file system
// the cache directory is on, used by everyone (the cache included), may be
// at most maxDiskRatio full. Above that the cache evicts least recently used
// entries until the disk is back under the limit or only entries in use are
// left, and it refuses new entries while the disk stays above it. Entries a
// build is using are never evicted.
//
// One CubeTemplateCenter process owns a cache directory.
type BlobCache struct {
	dir   string
	ratio float64
	disk  DiskUsageFunc

	mu   sync.Mutex
	pins map[string]int
}

// NewBlobCache opens (creating it if needed) the cache in dir, which may be
// as full as maxDiskRatio of its disk, a fraction in (0, 1]. Half-written
// files left by a previous process are removed.
func NewBlobCache(dir string, maxDiskRatio float64) (*BlobCache, error) {
	return NewBlobCacheWithDisk(dir, maxDiskRatio, nil)
}

// NewBlobCacheWithDisk is NewBlobCache with a custom way to read the disk;
// nil reads the real one.
func NewBlobCacheWithDisk(dir string, maxDiskRatio float64, disk DiskUsageFunc) (*BlobCache, error) {
	if !(maxDiskRatio > 0 && maxDiskRatio <= 1) {
		return nil, fmt.Errorf("erofs blob cache max disk ratio must be in (0, 1], got %v", maxDiskRatio)
	}
	if disk == nil {
		disk = diskUsage
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create erofs blob cache %s: %w", dir, err)
	}
	if total, _, err := disk(dir); err != nil {
		return nil, fmt.Errorf("stat the disk of erofs blob cache %s: %w", dir, err)
	} else if total == 0 {
		return nil, fmt.Errorf("the disk of erofs blob cache %s reports no capacity", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read erofs blob cache %s: %w", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), blobCacheTmpPrefix) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	return &BlobCache{dir: dir, ratio: maxDiskRatio, disk: disk, pins: map[string]int{}}, nil
}

// Dir returns the cache directory.
func (c *BlobCache) Dir() string { return c.dir }

// StartReclaim re-checks the disk every interval until ctx is cancelled, so
// the cache gives space back to other users of the disk even while no build
// adds or releases an entry.
func (c *BlobCache) StartReclaim(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.Reclaim()
			}
		}
	}()
}

// Reclaim evicts until the disk is within the limit (see BlobCache).
func (c *BlobCache) Reclaim() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reclaimLocked()
}

// Acquire returns the cached file name, pinned until release is called, and
// marks it most recently used. ok is false when it is not cached.
func (c *BlobCache) Acquire(name string) (path string, release func(), ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	path = filepath.Join(c.dir, name)
	if _, err := os.Stat(path); err != nil {
		return "", nil, false
	}
	now := time.Now()
	_ = os.Chtimes(path, now, now)
	return path, c.pinLocked(name), true
}

// Add moves src into the cache as name (copying it when a rename is not
// possible) and pins it until release is called. When name is already
// cached (entries are named by content, so it holds the same bytes), the
// cached entry is pinned and src is removed instead: replacing a file
// another build has pinned would swap it under that build. When the disk is
// above its limit even with every other unused entry evicted, the file is
// not kept: Add returns ErrBlobCacheDiskFull and src stays where it was.
func (c *BlobCache) Add(name, src string) (path string, release func(), err error) {
	path = filepath.Join(c.dir, name)

	// Pinned before it is moved, so a concurrent reclaim cannot evict it
	// between the move and the check below.
	c.mu.Lock()
	release = c.pinLocked(name)
	if _, statErr := os.Lstat(path); statErr == nil {
		c.mu.Unlock()
		_ = os.Remove(src)
		now := time.Now()
		_ = os.Chtimes(path, now, now)
		return path, release, nil
	}
	c.mu.Unlock()

	renamed := true
	if err := os.Rename(src, path); err != nil {
		renamed = false
		if err := copyInto(c.dir, src, path); err != nil {
			release()
			return "", nil, fmt.Errorf("add %s to erofs blob cache: %w", name, err)
		}
	}
	now := time.Now()
	_ = os.Chtimes(path, now, now)

	// The disk is measured with the entry in place, so the check is the
	// same whether the file was renamed (same disk) or copied (another disk).
	c.mu.Lock()
	ok := c.reclaimLocked()
	c.mu.Unlock()
	if !ok {
		if renamed {
			if err := os.Rename(path, src); err != nil {
				release()
				return "", nil, fmt.Errorf("add %s to erofs blob cache: %w; and it could not be moved back: %v", name, ErrBlobCacheDiskFull, err)
			}
		} else {
			_ = os.Remove(path)
		}
		release()
		return "", nil, ErrBlobCacheDiskFull
	}
	return path, release, nil
}

// Size returns the bytes the cache holds.
func (c *BlobCache) Size() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	total, _ := c.scanLocked()
	return total
}

// Usage returns how full the disk is, the most it may be (both counting
// everything on it), and the disk's total size.
func (c *BlobCache) Usage() (used, limit, total int64, err error) {
	t, avail, err := c.disk(c.dir)
	if err != nil {
		return 0, 0, 0, err
	}
	return int64(t - min(avail, t)), int64(c.ratio * float64(t)), int64(t), nil
}

// pinLocked pins name until the returned release is called. Releasing also
// re-checks the disk: entries a build held through a full disk go then.
func (c *BlobCache) pinLocked(name string) func() {
	c.pins[name]++
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.pins[name]--; c.pins[name] <= 0 {
				delete(c.pins, name)
			}
			c.reclaimLocked()
		})
	}
}

type cacheEntry struct {
	name  string
	size  int64
	mtime time.Time
}

func (c *BlobCache) scanLocked() (int64, []cacheEntry) {
	dirents, err := os.ReadDir(c.dir)
	if err != nil {
		return 0, nil
	}
	var total int64
	entries := make([]cacheEntry, 0, len(dirents))
	for _, d := range dirents {
		if !d.Type().IsRegular() || strings.HasPrefix(d.Name(), blobCacheTmpPrefix) {
			continue
		}
		info, err := d.Info()
		if err != nil {
			continue
		}
		total += info.Size()
		entries = append(entries, cacheEntry{name: d.Name(), size: info.Size(), mtime: info.ModTime()})
	}
	return total, entries
}

// reclaimLocked evicts unpinned entries, least recently used first, until
// the disk is no fuller than the limit, and reports whether it is. A disk
// that cannot be read evicts nothing and counts as within the limit: the next
// check tries again, and guessing would either empty the cache or leave it
// unchecked.
func (c *BlobCache) reclaimLocked() bool {
	total, avail, err := c.disk(c.dir)
	if err != nil || total == 0 {
		return true
	}
	limit := int64(c.ratio * float64(total))
	used := int64(total - min(avail, total))
	if used <= limit {
		return true
	}
	_, entries := c.scanLocked()
	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].mtime.Equal(entries[j].mtime) {
			return entries[i].mtime.Before(entries[j].mtime)
		}
		return entries[i].name < entries[j].name
	})
	for _, e := range entries {
		if used <= limit {
			return true
		}
		if c.pins[e.name] > 0 {
			continue
		}
		if err := os.Remove(filepath.Join(c.dir, e.name)); err == nil || errors.Is(err, fs.ErrNotExist) {
			used -= e.size
		}
	}
	return used <= limit
}

// copyInto copies src to dst through a temporary file in dir.
func copyInto(dir, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(dir, blobCacheTmpPrefix)
	if err != nil {
		return err
	}
	_, err = io.Copy(tmp, in)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), dst)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}
