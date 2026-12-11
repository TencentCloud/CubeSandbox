// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

func installAppSnapshotMemoryHooks(
	t *testing.T,
	clone func(context.Context, string, *storage.CowSnapshotObject, string, uint64) (*storage.CowSnapshotObject, error),
	create func(context.Context, string, string, uint64) (*storage.CowSnapshotObject, error),
) {
	t.Helper()
	origClone := commitMemoryFromBaseFor
	origCreate := createMemoryVolumeFor
	t.Cleanup(func() {
		commitMemoryFromBaseFor = origClone
		createMemoryVolumeFor = origCreate
	})
	if clone != nil {
		commitMemoryFromBaseFor = clone
	}
	if create != nil {
		createMemoryVolumeFor = create
	}
}

// AppSnapshot captures a freshly cold-booted sandbox, not a sandbox restored
// from templateID. It must always create an empty memory volume and request a
// full capture rather than cloning from a base image.
func TestPrepareAppSnapshotMemoryAlwaysCreatesFullVolume(t *testing.T) {
	created := ""
	installAppSnapshotMemoryHooks(t,
		func(context.Context, string, *storage.CowSnapshotObject, string, uint64) (*storage.CowSnapshotObject, error) {
			t.Fatal("AppSnapshot must not clone a base memory image")
			return nil, nil
		},
		func(_ context.Context, backend, id string, size uint64) (*storage.CowSnapshotObject, error) {
			require.Equal(t, cow.BackendCubestor, backend)
			require.Equal(t, "tpl-t", id)
			require.Equal(t, uint64(2<<30), size)
			created = "tpl-" + id + "-memory"
			return &storage.CowSnapshotObject{
				Name:    created,
				Kind:    storage.CowKindVolume,
				DevPath: "/dev/nbd2",
			}, nil
		})

	memoryObject, snapshotType, err := prepareAppSnapshotMemoryArtifact(
		context.Background(), log.G(context.Background()), cow.BackendCubestor, "tpl-t", 2<<30,
	)
	require.NoError(t, err)
	require.Equal(t, snapshotTypeFull, snapshotType)
	require.Equal(t, created, memoryObject.Name)
}

func TestPrepareAppSnapshotMemorySurfacesCreateErrors(t *testing.T) {
	for _, want := range []error{
		storage.ErrCowObjectAlreadyExists,
		errors.New("disk full"),
	} {
		t.Run(want.Error(), func(t *testing.T) {
			installAppSnapshotMemoryHooks(t,
				func(context.Context, string, *storage.CowSnapshotObject, string, uint64) (*storage.CowSnapshotObject, error) {
					t.Fatal("AppSnapshot must not clone a base memory image")
					return nil, nil
				},
				func(context.Context, string, string, uint64) (*storage.CowSnapshotObject, error) {
					return nil, want
				})

			_, _, err := prepareAppSnapshotMemoryArtifact(
				context.Background(), log.G(context.Background()), cow.BackendCubestor, "tpl-t", 2<<30,
			)
			require.ErrorIs(t, err, want)
		})
	}
}
