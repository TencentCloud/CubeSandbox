// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

func TestNormalizeSnapshotTypeKeepsCompressedDirty(t *testing.T) {
	if got := normalizeSnapshotType(" " + snapshotTypeCompressedDirty + " "); got != snapshotTypeCompressedDirty {
		t.Fatalf("normalizeSnapshotType(%q) = %q, want it kept: a snapshot whose modified pages are compressed must not turn into a full one silently", snapshotTypeCompressedDirty, got)
	}
	for raw, want := range map[string]string{
		"":                 snapshotTypeFull,
		"full":             snapshotTypeFull,
		"soft-dirty":       snapshotTypeSoftDirty,
		"incremental":      snapshotTypeIncremental,
		"compressed-dirty": snapshotTypeCompressedDirty,
		"compressed":       snapshotTypeFull,
		"compressed-x":     snapshotTypeFull,
	} {
		if got := normalizeSnapshotType(raw); got != want {
			t.Errorf("normalizeSnapshotType(%q) = %q, want %q", raw, got, want)
		}
	}
}

// A snapshot whose modified pages are compressed names, where another names
// its memory volume, the socket of the process that compresses them. The shim
// passes both on to the hypervisor untouched.
func TestCompressedSnapshotNamesTheSocketOfItsSnapper(t *testing.T) {
	const socket = "compress:///data/cubelet/cubeiaa-fill/sb-1/snap.sock"

	raw, err := buildFrozenSnapshotConfig("snap-1", "/snapshots/snap-1", socket, snapshotTypeCompressedDirty, "", snapshotmode.Full)
	require.NoError(t, err)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(raw, &payload))
	require.Equal(t, socket, payload["memory_vol_url"])
	require.Equal(t, snapshotTypeCompressedDirty, payload["snapshot_type"])
	require.NotContains(t, payload, "snapshot_mode", "a snapshot with memory keeps the historical payload shape")

	pause := newPauseSnapshotConfig("/data/snap/pause-1", socket, snapshotTypeCompressedDirty)
	require.Equal(t, snapshotTypeCompressedDirty, pause.SnapshotType)
	require.NotNil(t, pause.MemoryVolURL)
	require.Equal(t, socket, *pause.MemoryVolURL)
}

func TestRollbackRestoreConfigNamesThePrefetcher(t *testing.T) {
	// A raw snapshot has no prefetcher, and older shims need not know the field.
	body, err := json.Marshal(rollbackRestoreConfig{SourceURL: "file:///s", MemoryVolURL: "/dev/vdb"})
	require.NoError(t, err)
	require.NotContains(t, string(body), "memory_prefetch_sock")

	// A snapshot whose modified pages are compressed names the socket of the
	// process that writes them over the mapped base image.
	body, err = json.Marshal(rollbackRestoreConfig{
		SourceURL:          "file:///snapshots/snap-2/snapshot",
		MemoryVolURL:       "/data/cubelet/storage/xfs/objects/volumes/tpl-snap-2-memory",
		MemoryPrefetchSock: "/data/cubelet/cubeiaa-fill/sb-1/prefetch.sock",
	})
	require.NoError(t, err)
	require.Contains(t, string(body), `"memory_prefetch_sock":"/data/cubelet/cubeiaa-fill/sb-1/prefetch.sock"`)
}

// The stream of a snapshot stored compressed is put in place after the VM ran
// on: the commit waits for that before it records the snapshot.
func TestSnapshotStoredCompressedIsSyncedBeforeItIsRecorded(t *testing.T) {
	require.NoError(t, waitSnapshotSynced("snap-none"), "nothing is waited for when nothing was stored")

	done := make(chan error, 1)
	snapshotSyncs.Store("snap-1", done)
	done <- nil
	require.NoError(t, waitSnapshotSynced("snap-1"))
	require.NoError(t, waitSnapshotSynced("snap-1"), "it is waited for once; then there is nothing to wait for")

	failed := make(chan error, 1)
	snapshotSyncs.Store("snap-2", failed)
	failed <- fmt.Errorf("disk gone")
	require.ErrorContains(t, waitSnapshotSynced("snap-2"), "disk gone")

	snapshotSyncs.Store("snap-3", make(chan error, 1))
	forgetSnapshotSync("snap-3")
	require.NoError(t, waitSnapshotSynced("snap-3"), "a snapshot that failed is not waited for")
}

// A snapshot with its modified pages compressed needs the sandbox: a request
// that reaches the shim without it would have the hypervisor wait for a
// process that is not there.
func TestCompressedSnapshotNeedsTheSandbox(t *testing.T) {
	svc := &service{}
	err := svc.captureSnapshotWithShim(context.Background(), nil, "snap-1", "/snapshots/snap-1", "/dev/cube-memory",
		snapshotTypeCompressedDirty, "/dev/cube-rootfs", snapshotmode.Full)
	require.Error(t, err)
	require.Contains(t, err.Error(), "needs the sandbox")
}

// recordingCubeboxAPI is the fake of the store that also says which sandboxes
// were asked for.
type recordingCubeboxAPI struct {
	fakeCubeboxAPI
	asked []string
}

func (f *recordingCubeboxAPI) Get(ctx context.Context, id string) (*cubeboxstore.CubeBox, error) {
	f.asked = append(f.asked, id)
	return f.fakeCubeboxAPI.Get(ctx, id)
}

// specStore is the fake of containerd's container store: one container, the
// sandbox's, whose spec names the disk a rollback replaces.
type specStore struct{ containers.Store }

func (specStore) Get(_ context.Context, id string) (containers.Container, error) {
	if id != "sb-1" {
		return containers.Container{}, errdefs.ErrNotFound
	}
	disk, err := json.Marshal([]snapshotDiskSpec{{Path: "/dev/rootfs-1", VolumeSourceName: "rootfs-1"}})
	if err != nil {
		return containers.Container{}, err
	}
	spec, err := typeurl.MarshalAny(&specs.Spec{Annotations: map[string]string{
		constants.AnnotationsMountListKey: string(disk),
	}})
	if err != nil {
		return containers.Container{}, err
	}
	return containers.Container{ID: id, Spec: spec}, nil
}

// A rollback restores a snapshot into the sandbox that asks for it. The
// restore configuration is built from the spec of that sandbox, which is read
// under the id of the sandbox and never under the id of the snapshot, and the
// rootfs in it is the generation derived for the rollback.
func TestRollbackRestoreConfigIsBuiltForTheSandbox(t *testing.T) {
	cb := newCubeboxWithStatusForTest("sb-1", cubeboxstore.Status{})
	store := &recordingCubeboxAPI{fakeCubeboxAPI: fakeCubeboxAPI{cb: cb}}
	client, err := containerd.New("", containerd.WithServices(containerd.WithContainerStore(specStore{})))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	svc := &service{cubeboxMgr: &local{cubeboxManger: store, client: client}}
	currentRootfs := &storage.CowSnapshotObject{Name: "rootfs-1", MountName: "rootfs-1", DevPath: "/dev/rootfs-1"}
	newRootfs := &storage.CowSnapshotObject{DevPath: "/dev/rootfs-2"}
	memory := &storage.CowSnapshotObject{DevPath: "/dev/memory"}

	t.Run("raw snapshot", func(t *testing.T) {
		body, prefetcher, err := svc.buildRollbackRestoreConfig(context.Background(), cb, "/snapshots/snap-2",
			currentRootfs, newRootfs, memory, storage.MemoryEncodingRaw, "")
		require.NoError(t, err)
		require.Nil(t, prefetcher, "a raw snapshot is mapped as it is")
		require.Equal(t, []string{"sb-1"}, store.asked, "the spec is the sandbox's")
		var cfg rollbackRestoreConfig
		require.NoError(t, json.Unmarshal([]byte(body), &cfg))
		require.Equal(t, "/dev/memory", cfg.MemoryVolURL)
		require.Len(t, cfg.Disks, 1)
		require.Equal(t, "/dev/rootfs-2", cfg.Disks[0].Path, "the rootfs is the generation derived for the rollback")
		require.Empty(t, cfg.MemoryPrefetchSock)
	})

	t.Run("snapshot whose stream is missing", func(t *testing.T) {
		useFakeMemoryCodec(t, &fakeMemoryCodec{})
		_, prefetcher, err := svc.buildRollbackRestoreConfig(context.Background(), cb, "/snapshots/snap-2",
			currentRootfs, newRootfs, memory, storage.MemoryEncodingCubeIAADirty, "")
		require.ErrorContains(t, err, "missing or not a cubeiaa stream")
		require.Nil(t, prefetcher)
	})
}

// Without the sandbox there is nothing to build the configuration from.
func TestRollbackRestoreConfigNeedsTheSandbox(t *testing.T) {
	svc := &service{}
	_, prefetcher, err := svc.buildRollbackRestoreConfig(context.Background(), nil, "/snapshots/snap-2",
		&storage.CowSnapshotObject{DevPath: "/dev/rootfs-1"}, &storage.CowSnapshotObject{DevPath: "/dev/rootfs-2"},
		&storage.CowSnapshotObject{DevPath: "/dev/memory"}, storage.MemoryEncodingRaw, "")
	require.ErrorContains(t, err, "the sandbox being rolled back is required")
	require.Nil(t, prefetcher)
}
