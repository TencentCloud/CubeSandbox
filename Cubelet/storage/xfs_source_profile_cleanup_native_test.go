// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

//go:build linux && cgo

package storage

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubecow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

func nativeSourceProfileStore(t *testing.T) (*XfsCow, *cubecow.Engine) {
	t.Helper()
	base := os.Getenv("CUBECOW_NATIVE_TEST_ROOT")
	if base == "" {
		t.Skip("set CUBECOW_NATIVE_TEST_ROOT to an isolated FICLONE-capable test directory")
	}
	work, err := os.MkdirTemp(base, "source-profile-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(work)) })
	pool := filepath.Join(work, cow.BackendXFS, SnapshotObjectsDir)
	config, err := json.Marshal(map[string]any{
		"log":     map[string]any{},
		"backend": map[string]any{"kind": "reflink", "reflink": map[string]any{"root_dir": pool}},
	})
	require.NoError(t, err)
	engine, err := cubecow.InitWithoutLoggingFromJSON(string(config))
	require.NoError(t, err, "the explicitly supplied test root must support reflink")
	t.Cleanup(engine.Close)
	store := &XfsCow{engine: engine}
	previous := localStorage
	localStorage = &local{config: &Config{StorageBackend: "cubecow", DataPath: work}, cowManager: store}
	t.Cleanup(func() { localStorage = previous })
	return store, engine
}

func TestNativeXfsSourceProfileCleanupVolume(t *testing.T) {
	store, engine := nativeSourceProfileStore(t)
	name := "tpl-tpl-native-memory"
	memory, err := engine.CreateVolume(name, 1<<20)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(memory+".cow-pages.json", []byte(`{"enabled":false}`), 0o600))
	require.NoError(t, store.DeleteByKind(context.Background(), name, cowKindVolume))
	require.NoFileExists(t, memory)
	require.NoFileExists(t, memory+".cow-pages.json")
	require.NoDirExists(t, filepath.Dir(memory))
}

func TestNativeXfsSourceProfileCleanupClonePreservesSibling(t *testing.T) {
	store, engine := nativeSourceProfileStore(t)
	origin, err := engine.CreateVolume("tpl-parent-memory", 1<<20)
	require.NoError(t, err)
	name, sibling := "tpl-snap-native-memory", "tpl-snap-sibling-memory"
	_, err = engine.CreateSnapshotFromVolume("tpl-parent-memory", name, false)
	require.NoError(t, err)
	_, err = engine.CreateSnapshotFromVolume("tpl-parent-memory", sibling, false)
	require.NoError(t, err)
	memory := filepath.Join(filepath.Dir(origin), name)
	siblingMemory := filepath.Join(filepath.Dir(origin), sibling)
	for _, path := range []string{memory + ".cow-pages.json", siblingMemory + ".cow-pages.json"} {
		require.NoError(t, os.WriteFile(path, []byte(`{"enabled":false}`), 0o600))
	}
	require.NoError(t, store.DeleteByKind(context.Background(), name, cowKindSnapshot))
	require.NoFileExists(t, memory)
	require.NoFileExists(t, memory+".cow-pages.json", "deleting the real native clone must delete only its profile")
	require.FileExists(t, origin)
	require.FileExists(t, siblingMemory)
	require.FileExists(t, siblingMemory+".cow-pages.json")
	// A retry must also clean an orphan from a previously deleted clone.
	require.NoError(t, os.WriteFile(memory+".cow-pages.json", []byte(`{"enabled":false}`), 0o600))
	require.NoError(t, store.DeleteByKind(context.Background(), name, cowKindSnapshot))
	require.NoFileExists(t, memory+".cow-pages.json")
}

func TestNativeXfsSourceProfileCleanupOriginWithLiveClone(t *testing.T) {
	store, engine := nativeSourceProfileStore(t)
	name, sibling := "tpl-tpl-native-memory", "tpl-snap-sibling-memory"
	origin, err := engine.CreateVolume(name, 1<<20)
	require.NoError(t, err)
	_, err = engine.CreateSnapshotFromVolume(name, sibling, false)
	require.NoError(t, err)
	siblingMemory := filepath.Join(filepath.Dir(origin), sibling)
	for _, path := range []string{origin + ".cow-pages.json", siblingMemory + ".cow-pages.json"} {
		require.NoError(t, os.WriteFile(path, []byte(`{"enabled":false}`), 0o600))
	}
	require.NoError(t, store.DeleteByKind(context.Background(), name, cowKindVolume))
	require.NoFileExists(t, origin)
	require.NoFileExists(t, origin+".cow-pages.json")
	require.FileExists(t, siblingMemory)
	require.FileExists(t, siblingMemory+".cow-pages.json")
	require.NoError(t, store.DeleteByKind(context.Background(), sibling, cowKindSnapshot))
	require.NoDirExists(t, filepath.Dir(origin), "only remove the shared directory when it is empty")
}
