// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

const cubestorMetadataMarker = ".metadata-published"

// CubestorLocalStorageRoot is outside the flat cubestor image directory.
func CubestorLocalStorageRoot() string {
	return filepath.Join(CubeletStorageWorkPath(), cow.BackendCubestor, "packages")
}

func cubestorCatalogPresent(entry *SnapshotCatalogEntry) bool {
	// Skip stat for shared-root catalogs so shared catalog cache hits never
	// pay a JuiceFS FUSE stat on every lookup; stat non-shared (local)
	// catalogs so an external local-cache eviction falls back to shared.
	if isStrictSubpathOf(entry.MetaDir, CubestorSharedRoot()) {
		return true
	}
	_, err := os.Stat(filepath.Join(entry.MetaDir, snapshotCatalogFileName))
	return err == nil
}

// Catalog paths refer to the copy actually found, not the producing node's
// absolute paths. This also supports version-0 shared-direct template packages
// and legacy shared-only packages.
func rebaseCubestorCatalog(entry *SnapshotCatalogEntry, catalog string) error {
	entry.MetaDir = filepath.Dir(catalog)
	entry.SnapshotPath = filepath.Dir(entry.MetaDir)
	if filepath.Base(entry.SnapshotPath) != entry.SnapshotID {
		return ErrSnapshotCatalogNotFound // never discover .tmp or publisher staging
	}
	if entry.CubestorMetadataVersion > 0 && isStrictSubpathOf(entry.SnapshotPath, CubestorSharedRoot()) {
		body, err := os.ReadFile(filepath.Join(entry.SnapshotPath, cubestorMetadataMarker))
		if err != nil || string(body) != entry.SnapshotID {
			return ErrSnapshotCatalogNotFound
		}
	}
	return nil
}

func syncCubestorPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func cubestorRemoteHome(entry *SnapshotCatalogEntry) string {
	return filepath.Join(CubestorSharedRoot(), normalizeSnapshotKind(entry.Kind), entry.SnapshotID)
}

func cubestorMetadataPublished(ctx context.Context, id string) (bool, error) {
	entry, err := GetLocalSnapshotFor(ctx, cow.BackendCubestor, id)
	if err != nil {
		return false, err
	}
	if entry.CubestorMetadataVersion == 0 {
		return true, nil
	} // version-0 shared-direct template (or legacy shared-only) package
	body, err := os.ReadFile(filepath.Join(cubestorRemoteHome(entry), cubestorMetadataMarker))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil && string(body) == id, err
}

// publishCubestorMetadata runs after all data images have been uploaded. Each
// file is synced on the writeback-disabled shared mount before the whole
// package becomes visible through an atomic directory rename.
func publishCubestorMetadata(ctx context.Context, id string) error {
	entry, err := GetLocalSnapshotFor(ctx, cow.BackendCubestor, id)
	if err != nil {
		return err
	}
	if entry.CubestorMetadataVersion == 0 {
		return nil
	}
	if err := pathutil.ValidateSafeID(id); err != nil {
		return err
	}
	ready, err := cubestorMetadataPublished(ctx, id)
	if err != nil || ready {
		return err
	}
	src, dst := entry.SnapshotPath, cubestorRemoteHome(entry)
	if !isStrictSubpathOf(src, CubestorLocalStorageRoot()) {
		return fmt.Errorf("cubestor package %s has no complete local metadata", id)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dst), "."+id+"-publish-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	// A staging dir left behind by a crash is indistinguishable from an
	// in-flight publish once the process is gone, so name it in the log the
	// first time it appears under this id.
	log.G(ctx).WithFields(map[string]interface{}{
		"snapshot_id": id,
		"staging":     tmp,
		"destination": dst,
	}).Info("cubestor metadata publish started")
	var dirs []string
	err = filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		dest := filepath.Join(tmp, rel)
		if d.IsDir() {
			dirs = append(dirs, dest)
			return os.MkdirAll(dest, 0755)
		}
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if filepath.IsAbs(target) || !isStrictSubpathOf(filepath.Join(filepath.Dir(path), target), src) {
				return fmt.Errorf("cubestor metadata link escapes package: %s", path)
			}
			return os.Symlink(target, dest)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("unsupported cubestor metadata file: %s", path)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err != nil {
			return err
		}
		var reader io.Reader = in
		if rel == filepath.Join(SnapshotMetadataDir, snapshotCatalogFileName) {
			// Older nodes read the persisted paths without rebasing them.
			remote := cloneCatalogEntry(entry)
			remote.SnapshotPath = dst
			remote.MetaDir = filepath.Join(dst, SnapshotMetadataDir)
			body, marshalErr := json.MarshalIndent(remote, "", "  ")
			if marshalErr != nil {
				out.Close()
				return marshalErr
			}
			reader = strings.NewReader(string(body))
		}
		_, copyErr := io.Copy(out, reader)
		if copyErr == nil {
			copyErr = out.Sync()
		}
		return errors.Join(copyErr, out.Close())
	})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmp, cubestorMetadataMarker), []byte(id), 0644); err != nil {
		return err
	}
	if err := syncCubestorPath(filepath.Join(tmp, cubestorMetadataMarker)); err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := syncCubestorPath(dirs[i]); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	log.G(ctx).WithFields(map[string]interface{}{
		"snapshot_id": id,
		"destination": dst,
	}).Info("cubestor metadata publish finished")
	return syncCubestorPath(filepath.Dir(dst))
}

// Wait for an in-flight publication before deleting its source objects. Normal
// Master cleanup arrives after remote ready, but failed commits and pause GC
// can arrive earlier. Do not let a late publisher resurrect a deleted package.
func WaitCubestorSnapshotPublish(ctx context.Context, id string) error {
	p := activeCubestorPublisher()
	if p == nil {
		return nil
	}
	p.mu.Lock()
	state := p.states[id]
	p.mu.Unlock()
	if state == nil {
		return nil
	}
	select {
	case <-state.done:
		return nil // failure also permits cleanup
	case <-ctx.Done():
		return ctx.Err()
	}
}

func RemoveCubestorSnapshotMetadata(id string) error {
	if err := pathutil.ValidateSafeID(id); err != nil {
		return err
	}
	// Both kinds are checked because retries may have lost the local catalog.
	for _, root := range catalogKindRoots(cow.BackendCubestor) {
		dir := filepath.Join(root, id)
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("%w: %s", err, dir)
		}
	}
	DeleteSnapshotCatalogFor(cow.BackendCubestor, id)
	forgetCubestorSnapshotPublish(id)
	return nil
}

// RemoveCubestorLocalPauseMetadata removes only the local pause-snapshot
// metadata package on the producing node without touching the shared copy.
// Used when a cross-node Resume drops the origin's PAUSED tombstone: the target
// node owns shared package cleanup on the next Pause or Destroy, while the
// origin would otherwise leak <work>/cubestor/packages/pause-snapshots/<id>.
func RemoveCubestorLocalPauseMetadata(ctx context.Context, id string) error {
	if err := pathutil.ValidateSafeID(id); err != nil {
		return err
	}
	localDir := SnapshotHome(cow.BackendCubestor, SnapshotKindPause, id)
	if !isStrictSubpathOf(localDir, CubestorLocalStorageRoot()) {
		return nil
	}
	if _, err := os.Stat(localDir); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("%w: %s", err, localDir)
	}
	if err := WaitCubestorSnapshotPublish(ctx, id); err != nil {
		return err
	}
	if err := os.RemoveAll(localDir); err != nil {
		return fmt.Errorf("%w: %s", err, localDir)
	}
	DeleteSnapshotCatalogFor(cow.BackendCubestor, id)
	forgetCubestorSnapshotPublish(id)
	return nil
}

// Persist the small local metadata files, including shim-written metadata.json,
// before acknowledging a locally recoverable package. Symlinks are not followed.
func syncCubestorMetadataTree(home string) error {
	var dirs []string
	err := filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		if d.Type().IsRegular() {
			return syncCubestorPath(path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := syncCubestorPath(dirs[i]); err != nil {
			return err
		}
	}
	return syncCubestorPath(filepath.Dir(home))
}
