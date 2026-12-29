// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// fakeMemoryCodec answers to the cubeiaa codec name. It "encodes" an image
// by keeping every other byte behind the cubeiaa signature.
type fakeMemoryCodec struct {
	encodeErr error
	encodeNow func()
}

func (c *fakeMemoryCodec) Encoding() string { return storage.MemoryEncodingCubeIAA }

func (c *fakeMemoryCodec) Encode(ctx context.Context, path string) (*storage.EncodedMemoryImage, error) {
	if c.encodeErr != nil {
		return nil, c.encodeErr
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	encoded := make([]byte, 0, len(raw)/2+8)
	encoded = append(encoded, "CUBEIAC1"...)
	for i := 0; i < len(raw); i += 2 {
		encoded = append(encoded, raw[i])
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".fake-*")
	if err != nil {
		return nil, err
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return nil, err
	}
	if c.encodeNow != nil {
		c.encodeNow()
	}
	return &storage.EncodedMemoryImage{Path: tmp.Name(), Raw: uint64(len(raw)), Stored: uint64(len(encoded))}, nil
}

func (c *fakeMemoryCodec) Decode(ctx context.Context, src, dst string) error {
	return errors.New("not needed here")
}

func useFakeMemoryCodec(t *testing.T, codec *fakeMemoryCodec) {
	t.Helper()
	storage.RegisterMemoryCodec(storage.MemoryEncodingCubeIAA, codec)
	t.Cleanup(func() { storage.RegisterMemoryCodec(storage.MemoryEncodingCubeIAA, storage.NewCubeIAACodec()) })
}

func writePauseMemoryImage(t *testing.T, size int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tpl-snap-memory")
	image := make([]byte, size)
	for i := range image {
		image[i] = byte(i)
	}
	require.NoError(t, os.WriteFile(path, image, 0o644))
	return path
}

func TestPauseMemoryEncodeReplacesImage(t *testing.T) {
	useFakeMemoryCodec(t, &fakeMemoryCodec{})
	t.Setenv(storage.EnvPauseMemoryCodec, storage.MemoryEncodingCubeIAA)
	path := writePauseMemoryImage(t, 8192)
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	encode := startPauseMemoryEncode(context.Background(), "cubecow", path)
	defer encode.abort()
	encoding, err := encode.finish(log.G(context.Background()), path)
	require.NoError(t, err)
	require.Equal(t, storage.MemoryEncodingCubeIAA, encoding)

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, int64(len(before)), int64(len(after)), "the logical size is kept")
	require.Equal(t, "CUBEIAC1", string(after[:8]))
	for i := 0; i < 4096; i++ {
		require.Equal(t, before[2*i], after[8+i])
	}
	require.Equal(t, make([]byte, len(after)-8-4096), after[8+4096:], "the rest of the image is a hole")
	requireTempFilesRemoved(t, filepath.Dir(path))

	// finish hands the result out once; a second caller gets nothing to do.
	_, ok := encode.take()
	require.False(t, ok)
}

func TestPauseMemoryEncodeKeepsImageWhenCodecFails(t *testing.T) {
	useFakeMemoryCodec(t, &fakeMemoryCodec{encodeErr: errors.New("accelerator offline")})
	t.Setenv(storage.EnvPauseMemoryCodec, storage.MemoryEncodingCubeIAA)
	path := writePauseMemoryImage(t, 4096)
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	encode := startPauseMemoryEncode(context.Background(), cow.BackendXFS, path)
	defer encode.abort()
	encoding, err := encode.finish(log.G(context.Background()), path)
	require.NoError(t, err, "a failed codec is not a failed pause")
	require.Equal(t, storage.MemoryEncodingRaw, encoding)

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
	requireTempFilesRemoved(t, filepath.Dir(path))
}

func TestPauseMemoryEncodeReplaceFailureIsAnError(t *testing.T) {
	useFakeMemoryCodec(t, &fakeMemoryCodec{})
	t.Setenv(storage.EnvPauseMemoryCodec, storage.MemoryEncodingCubeIAA)
	path := writePauseMemoryImage(t, 4096)
	encode := startPauseMemoryEncode(context.Background(), cow.BackendXFS, path)
	defer encode.abort()
	// The image cannot be rewritten once Encode has read it.
	result, ok := encode.take()
	require.True(t, ok)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Mkdir(path, 0o755))
	encode.result <- result
	encode.consumed = false

	_, err := encode.finish(log.G(context.Background()), path)
	require.Error(t, err, "an image that could not be replaced must fail the pause")
}

func TestPauseMemoryEncodeOffWithoutSettingOrOnDeviceBackend(t *testing.T) {
	useFakeMemoryCodec(t, &fakeMemoryCodec{})
	path := writePauseMemoryImage(t, 4096)

	t.Run("no setting", func(t *testing.T) {
		t.Setenv(storage.EnvPauseMemoryCodec, "")
		require.Nil(t, startPauseMemoryEncode(context.Background(), cow.BackendXFS, path))
	})

	t.Run("cubestor package", func(t *testing.T) {
		t.Setenv(storage.EnvPauseMemoryCodec, storage.MemoryEncodingCubeIAA)
		require.Nil(t, startPauseMemoryEncode(context.Background(), cow.BackendCubestor, path))
	})

	t.Run("nil encode finishes as raw", func(t *testing.T) {
		var encode *pauseMemoryEncode
		encode.abort()
		encoding, err := encode.finish(log.G(context.Background()), path)
		require.NoError(t, err)
		require.Equal(t, storage.MemoryEncodingRaw, encoding)
	})

	t.Run("file-backed backend", func(t *testing.T) {
		t.Setenv(storage.EnvPauseMemoryCodec, storage.MemoryEncodingCubeIAA)
		encode := startPauseMemoryEncode(context.Background(), "cubecow", path)
		defer encode.abort()
		require.NotNil(t, encode)
	})
}

func TestPauseMemoryEncodeAbortReleasesWorkerAndTempFile(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	useFakeMemoryCodec(t, &fakeMemoryCodec{encodeNow: func() {
		started <- struct{}{}
		<-release
	}})
	t.Setenv(storage.EnvPauseMemoryCodec, storage.MemoryEncodingCubeIAA)
	path := writePauseMemoryImage(t, 4096)

	// The pause returns while the codec is still running.
	encode := startPauseMemoryEncode(context.Background(), cow.BackendXFS, path)
	<-started
	encode.abort()
	select {
	case <-release:
		t.Fatal("abort waited for the worker")
	default:
	}

	// Once the codec is done its temporary file is removed.
	close(release)
	deadline := time.Now().Add(10 * time.Second)
	for len(tempFilesIn(filepath.Dir(path))) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("temporary file left behind: %v", tempFilesIn(filepath.Dir(path)))
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The image was never replaced.
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Len(t, content, 4096)
	require.NotEqual(t, "CUBEIAC1", string(content[:8]))
}

func TestResolveMemoryObjectFromSnapshotIDRefusesEncodedBase(t *testing.T) {
	snapshotID := "snap-encoded-base"
	require.NoError(t, storage.WriteSnapshotCatalog(&storage.SnapshotCatalogEntry{
		SnapshotID:     snapshotID,
		SnapshotPath:   t.TempDir(),
		RootfsVol:      "tpl-" + snapshotID + "-rootfs",
		RootfsKind:     storage.CowKindSnapshot,
		MemoryVol:      "tpl-" + snapshotID + "-memory",
		MemoryKind:     storage.CowKindSnapshot,
		MemoryEncoding: storage.MemoryEncodingCubeIAA,
		Kind:           storage.CatalogKindPauseSnapshot,
	}))
	t.Cleanup(func() { storage.DeleteSnapshotCatalog(snapshotID) })

	_, err := resolveMemoryObjectFromSnapshotID(context.Background(), cow.BackendXFS, snapshotID)
	require.ErrorIs(t, err, ErrNoBaseMemoryForIncremental)
	require.Contains(t, err.Error(), "cubeiaa-encoded")
}

func TestResolveRollbackTargetsRefusesEncodedMemory(t *testing.T) {
	snapshotID := "snap-encoded-rollback"
	require.NoError(t, storage.WriteSnapshotCatalog(&storage.SnapshotCatalogEntry{
		SnapshotID:     snapshotID,
		SnapshotPath:   t.TempDir(),
		MemoryVol:      "tpl-" + snapshotID + "-memory",
		MemoryKind:     storage.CowKindSnapshot,
		MemoryEncoding: storage.MemoryEncodingCubeIAA,
		Kind:           storage.CatalogKindPauseSnapshot,
	}))
	t.Cleanup(func() { storage.DeleteSnapshotCatalog(snapshotID) })

	_, _, _, _, err := resolveRollbackTargets(context.Background(), cow.BackendXFS, &cubebox.RollbackSandboxRequest{
		SnapshotID: snapshotID,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cubeiaa-encoded")
}

func tempFilesIn(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		if len(entry.Name()) > 0 && entry.Name()[0] == '.' {
			names = append(names, entry.Name())
		}
	}
	return names
}

func requireTempFilesRemoved(t *testing.T, dir string) {
	t.Helper()
	require.Empty(t, tempFilesIn(dir), "a codec left a temporary file behind")
}
