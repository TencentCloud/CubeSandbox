// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

// resolveRequestStorageBackend maps Master-supplied backend onto a live Store.
// Empty defaults to xfs.
func resolveRequestStorageBackend(raw string) (string, error) {
	return cow.NormalizeBackend(raw)
}

// storageBackendFromAnnotations reads cube.master.storage.backend from a
// Master Update / Create annotation map.
func storageBackendFromAnnotations(ann map[string]string) (string, error) {
	if ann == nil {
		return cow.BackendXFS, nil
	}
	return resolveRequestStorageBackend(ann[constants.MasterAnnotationStorageBackend])
}

// snapshotRootForBackend returns Cubelet's on-disk backend root.
func snapshotRootForBackend(backend string) string {
	return storage.BackendStorageRoot(backend)
}

// snapshotDirForRequest is the kind root for ordinary snapshots.
// requested paths outside the Cubelet work tree are ignored.
func snapshotDirForRequest(backend, requested string) string {
	return snapshotKindDirForRequest(backend, storage.SnapshotKindNormal, requested)
}

func snapshotKindDirForRequest(backend, kind, requested string) string {
	root := storage.SnapshotKindRoot(backend, kind)
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return root
	}
	if _, err := pathutil.ValidatePathUnderBase(root, requested); err != nil {
		return root
	}
	return requested
}

// snapshotWorkLayout is the on-disk package for one Pause/Commit/AppSnapshot:
// stage under <home>.tmp and publish by rename.
type snapshotWorkLayout struct {
	Backend    string
	Kind       string
	SnapshotID string
	Home       string
	TmpHome    string
	MetaDir    string // <home>/metadata
	MetaWork   string // <home>.tmp/metadata: the only directory handed to the shim
}

func prepareSnapshotWorkLayout(backend, kind, snapshotID, requestedDir, specDir string) (snapshotWorkLayout, error) {
	normalized, err := resolveRequestStorageBackend(backend)
	if err != nil {
		return snapshotWorkLayout{}, err
	}
	if err := pathutil.ValidateSafeID(snapshotID); err != nil {
		return snapshotWorkLayout{}, fmt.Errorf("invalid snapshot id: %w", err)
	}
	_ = specDir
	kindRoot := snapshotKindDirForRequest(normalized, kind, requestedDir)
	if normalized == cow.BackendCubestor && strings.HasPrefix(snapshotID, "tpl-") {
		kindRoot = filepath.Dir(storage.SnapshotHome(normalized, kind, snapshotID))
	}
	home := filepath.Join(kindRoot, snapshotID)
	tmpHome := home + ".tmp"
	layout := snapshotWorkLayout{
		Backend:    normalized,
		Kind:       storage.SnapshotKindNormal,
		SnapshotID: snapshotID,
		Home:       home,
		TmpHome:    tmpHome,
		MetaDir:    filepath.Join(home, storage.SnapshotMetadataDir),
		MetaWork:   filepath.Join(tmpHome, storage.SnapshotMetadataDir),
	}
	if kind == storage.SnapshotKindPause {
		layout.Kind = storage.SnapshotKindPause
	}
	for _, p := range []string{layout.Home, layout.TmpHome} {
		if _, err := pathutil.ValidatePathUnderBase(kindRoot, p); err != nil {
			return snapshotWorkLayout{}, err
		}
	}
	return layout, nil
}

func (l snapshotWorkLayout) prepareWork(context.Context) error {
	return storage.EnsureSnapshotPackage(l.Backend, l.TmpHome)
}

func (l snapshotWorkLayout) discardTmpDir() {
	_ = os.RemoveAll(l.TmpHome) // NOCC:Path Traversal()
}

// publish moves the staged package into place.
func (l snapshotWorkLayout) publish() error {
	if err := os.RemoveAll(l.Home); err != nil { // NOCC:Path Traversal()
		return fmt.Errorf("remove existing snapshot home %s: %w", l.Home, err)
	}
	return os.Rename(l.TmpHome, l.Home)
}
