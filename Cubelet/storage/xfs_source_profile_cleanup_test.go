// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubecow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

// Mirror the native reflink deletion contract: snapshot files share the
// origin's directory; a volume unlinks its main file before trying rmdir.
type sourceProfileDeleteEngine struct {
	*fakeCowEngine
	paths map[string]string
	kinds map[string]string
}

func (e *sourceProfileDeleteEngine) deleteFile(name, kind string) error {
	if e.kinds[name] != kind {
		return &cubecow.CowError{Code: cubecow.SemInvalidArgument}
	}
	if err := os.Remove(e.paths[name]); err != nil && !errors.Is(err, os.ErrNotExist) {
		return &cubecow.CowError{Code: cubecow.SemIoError, Message: err.Error()}
	}
	if kind == cowKindVolume {
		for sibling, siblingKind := range e.kinds {
			if sibling != name && siblingKind == cowKindSnapshot && filepath.Dir(e.paths[sibling]) == filepath.Dir(e.paths[name]) {
				delete(e.kinds, name)
				return nil
			}
		}
		if err := os.Remove(filepath.Dir(e.paths[name])); err != nil && !errors.Is(err, os.ErrNotExist) {
			return &cubecow.CowError{Code: cubecow.SemIoError, Message: err.Error()}
		}
	}
	delete(e.kinds, name)
	return nil
}

func (e *sourceProfileDeleteEngine) DeleteVolume(name string) error {
	if err := e.fakeCowEngine.DeleteVolume(name); err != nil {
		return err
	}
	return e.deleteFile(name, cowKindVolume)
}

func (e *sourceProfileDeleteEngine) DeleteSnapshot(name string) error {
	if err := e.fakeCowEngine.DeleteSnapshot(name); err != nil {
		return err
	}
	return e.deleteFile(name, cowKindSnapshot)
}

func sourceProfileFixture(t *testing.T, name, origin, kind string) (*XfsCow, *sourceProfileDeleteEngine, string) {
	t.Helper()
	work := t.TempDir()
	fake := &fakeCowEngine{}
	useTestCowStorage(t, fake)
	localStorage.config.DataPath = work
	path := filepath.Join(work, cow.BackendXFS, SnapshotObjectsDir, reflinkVolumesDirName, origin, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("source-memory"), 0o644))
	require.NoError(t, os.WriteFile(path+".cow-pages.json", []byte(`{"enabled":false}`), 0o600))
	engine := &sourceProfileDeleteEngine{fakeCowEngine: fake, paths: map[string]string{name: path}, kinds: map[string]string{name: kind}}
	store := &XfsCow{engine: engine}
	localStorage.cowManager = store
	return store, engine, path
}

func TestXfsSourceProfileCleanupSnapshotPreservesSiblings(t *testing.T) {
	name := "tpl-snap-owned-memory"
	store, _, memory := sourceProfileFixture(t, name, "tpl-parent-memory", cowKindSnapshot)
	sibling := filepath.Join(filepath.Dir(memory), "tpl-snap-sibling-memory")
	for _, path := range []string{sibling, sibling + ".cow-pages.json", memory + ".cow-pages.json.backup"} {
		require.NoError(t, os.WriteFile(path, []byte("keep"), 0o600))
	}
	require.NoError(t, store.DeleteByKind(context.Background(), name, cowKindSnapshot))
	require.NoFileExists(t, memory)
	require.NoFileExists(t, memory+".cow-pages.json", "training profile must follow the deleted source")
	for _, path := range []string{sibling, sibling + ".cow-pages.json", memory + ".cow-pages.json.backup"} {
		content, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "keep", string(content))
	}
}

func TestXfsSourceProfileCleanupVolumeRecoversNonEmptyDirectory(t *testing.T) {
	name := "tpl-tpl-owned-memory"
	store, engine, memory := sourceProfileFixture(t, name, name, cowKindVolume)
	require.NoError(t, store.DeleteByKind(context.Background(), name, cowKindVolume), "the attached profile must not make native rmdir fail forever")
	require.NoFileExists(t, memory)
	require.NoFileExists(t, memory+".cow-pages.json")
	require.NoDirExists(t, filepath.Dir(memory))
	require.Len(t, engine.deletedVolumes, 2, "retain the native delete retry after unlinking the profile")
}

func TestXfsSourceProfileCleanupBusySourceAndRetry(t *testing.T) {
	name := "tpl-snap-owned-memory"
	store, engine, memory := sourceProfileFixture(t, name, "tpl-parent-memory", cowKindSnapshot)
	busy := &cubecow.CowError{Code: cubecow.SemPreconditionFailed, Message: "source is referenced/busy"}
	engine.deleteSnapshotErr = busy
	require.ErrorIs(t, store.DeleteByKind(context.Background(), name, cowKindSnapshot), busy)
	require.FileExists(t, memory)
	require.FileExists(t, memory+".cow-pages.json")
	engine.deleteSnapshotErr = nil
	require.NoError(t, store.DeleteByKind(context.Background(), name, cowKindSnapshot))
	require.NoFileExists(t, memory+".cow-pages.json")
}

func TestXfsSourceProfileCleanupRootfsFailurePreservesMemory(t *testing.T) {
	name := "tpl-snap-owned-memory"
	_, engine, memory := sourceProfileFixture(t, name, "tpl-parent-memory", cowKindSnapshot)
	busy := &cubecow.CowError{Code: cubecow.SemPreconditionFailed, Message: "rootfs is referenced"}
	engine.deleteErrByName = map[string]error{"tpl-snap-owned-rootfs": busy}
	err := CleanupObjectsFor(context.Background(), cow.BackendXFS, []CowObjectRef{
		{Name: name, Kind: cowKindSnapshot, Role: "memory"},
		{Name: "tpl-snap-owned-rootfs", Kind: cowKindSnapshot, Role: "rootfs"},
	})
	require.Error(t, err)
	require.Equal(t, []string{"tpl-snap-owned-rootfs"}, engine.deletedSnapshots)
	require.FileExists(t, memory)
	require.FileExists(t, memory+".cow-pages.json")
}

func TestXfsSourceProfileCleanupKindFallback(t *testing.T) {
	name := "tpl-snap-owned-memory"
	store, _, memory := sourceProfileFixture(t, name, "tpl-parent-memory", cowKindSnapshot)
	require.NoError(t, store.DeleteByKind(context.Background(), name, cowKindVolume))
	require.NoFileExists(t, memory+".cow-pages.json")
}

func TestXfsSourceProfileCleanupAlreadyDeletedSource(t *testing.T) {
	name := "tpl-snap-owned-memory"
	store, engine, memory := sourceProfileFixture(t, name, "tpl-parent-memory", cowKindSnapshot)
	require.NoError(t, os.Remove(memory))
	engine.deleteSnapshotErr = &cubecow.CowError{Code: cubecow.SemNotFound}
	require.NoError(t, store.DeleteByKind(context.Background(), name, cowKindSnapshot))
	require.NoFileExists(t, memory+".cow-pages.json")
	require.NoError(t, store.DeleteByKind(context.Background(), name, cowKindSnapshot))
}

func TestXfsSourceProfileCleanupDoesNotTouchExistingSource(t *testing.T) {
	name := "tpl-snap-owned-memory"
	_, _, memory := sourceProfileFixture(t, name, "tpl-parent-memory", cowKindSnapshot)
	store := &XfsCow{engine: &fakeCowEngine{deleteSnapshotErr: &cubecow.CowError{Code: cubecow.SemNotFound}}}
	require.NoError(t, store.DeleteByKind(context.Background(), name, cowKindSnapshot))
	require.FileExists(t, memory)
	require.FileExists(t, memory+".cow-pages.json")
}

func TestXfsSourceProfileCleanupS3DoesNotTouchXfs(t *testing.T) {
	name := "tpl-snap-owned-memory"
	_, _, memory := sourceProfileFixture(t, name, "tpl-parent-memory", cowKindSnapshot)
	store := &S3Cow{engine: &fakeCowEngine{}}
	require.NoError(t, store.DeleteByKind(context.Background(), name, cowKindSnapshot))
	require.FileExists(t, memory)
	require.FileExists(t, memory+".cow-pages.json")
}
