// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/containerd/plugin"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

// testMemoryCodec stands in for cubeiaa where a test needs the plumbing and
// not the compressor. It writes the image backwards behind the cubeiaa
// signature, so MemoryImageLooksEncoded treats its output as encoded.
type testMemoryCodec struct {
	encoding  string
	encodeErr error
	decodeErr error
	decodeSrc []string
	decodeDst []string
}

func newTestMemoryCodec() *testMemoryCodec {
	return &testMemoryCodec{encoding: MemoryEncodingCubeIAA}
}

func (c *testMemoryCodec) Encoding() string { return c.encoding }

func (c *testMemoryCodec) Encode(ctx context.Context, path string) (*EncodedMemoryImage, error) {
	if c.encodeErr != nil {
		return nil, c.encodeErr
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// Bytes backwards and zlib-compressed: small, and nothing a hypervisor
	// could mistake for guest RAM.
	var buf bytes.Buffer
	writer := zlib.NewWriter(&buf)
	if _, err := writer.Write(reverseBytes(raw)); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	encoded := append([]byte(cubeIAAMagic), buf.Bytes()...)
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".codec-*")
	if err != nil {
		return nil, err
	}
	_, writeErr := tmp.Write(encoded)
	closeErr := tmp.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(tmp.Name())
		return nil, errors.Join(writeErr, closeErr)
	}
	return &EncodedMemoryImage{Path: tmp.Name(), Raw: uint64(len(raw)), Stored: uint64(len(encoded)), codec: c}, nil
}

func (c *testMemoryCodec) Decode(ctx context.Context, src, dst string) error {
	c.decodeSrc = append(c.decodeSrc, src)
	c.decodeDst = append(c.decodeDst, dst)
	if c.decodeErr != nil {
		return c.decodeErr
	}
	encoded, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if !bytes.HasPrefix(encoded, []byte(cubeIAAMagic)) {
		return errors.New("not an encoded image")
	}
	payload := encoded[len(cubeIAAMagic):]
	if len(payload) == 0 || payload[0] != 0x78 {
		// Not a zlib stream (its first byte is 0x78): plain bytes, which is
		// how a test seeds an encoded package without running the encoder.
		return os.WriteFile(dst, payload, 0o644)
	}
	reader, err := zlib.NewReader(bytes.NewReader(payload))
	if err != nil {
		return err
	}
	defer reader.Close()
	raw, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, reverseBytes(raw), 0o644)
}

func reverseBytes(in []byte) []byte {
	out := make([]byte, len(in))
	for i := range in {
		out[i] = in[len(in)-1-i]
	}
	return out
}

// useTestMemoryCodec answers to the cubeiaa codec name for the rest of the test.
func useTestMemoryCodec(t *testing.T, codec MemoryCodec) {
	t.Helper()
	RegisterMemoryCodec(MemoryEncodingCubeIAA, codec)
	t.Cleanup(func() { RegisterMemoryCodec(MemoryEncodingCubeIAA, NewCubeIAACodec()) })
}

// requireNoStrayFiles checks that dir holds no temporary file of a codec.
func requireNoStrayFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		require.False(t, strings.HasPrefix(entry.Name(), "."), "temporary file %s was left behind", entry.Name())
	}
}

func TestPauseMemoryEncodingFollowsSettingCodecAndBackend(t *testing.T) {
	for _, off := range []string{"", "raw", "none", "  "} {
		t.Setenv(EnvPauseMemoryCodec, off)
		require.Equal(t, MemoryEncodingRaw, PauseMemoryEncoding(cow.BackendXFS), "setting %q", off)
	}

	t.Run("codec selected but the node has no cubeiaa program", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		t.Setenv(EnvCubeIAABin, filepath.Join(t.TempDir(), "missing-cubeiaa"))
		t.Setenv(EnvPauseMemoryCodec, MemoryEncodingCubeIAA)
		require.Equal(t, MemoryEncodingRaw, PauseMemoryEncoding(cow.BackendXFS))
	})

	t.Run("codec selected and present", func(t *testing.T) {
		useTestMemoryCodec(t, newTestMemoryCodec())
		t.Setenv(EnvPauseMemoryCodec, " CubeIAA ")
		require.Equal(t, MemoryEncodingCubeIAA, PauseMemoryEncoding(cow.BackendXFS))
		require.Equal(t, MemoryEncodingCubeIAA, PauseMemoryEncoding("cubecow"))
		require.Equal(t, MemoryEncodingCubeIAA, PauseMemoryEncoding(cow.BackendJFS))
		// cubestor memory images are block devices.
		require.Equal(t, MemoryEncodingRaw, PauseMemoryEncoding(cow.BackendCubestor))
		require.Equal(t, MemoryEncodingRaw, PauseMemoryEncoding("no-such-backend"))
	})

	t.Run("codec nobody registered", func(t *testing.T) {
		t.Setenv(EnvPauseMemoryCodec, "no-such-codec")
		require.Equal(t, MemoryEncodingRaw, PauseMemoryEncoding(cow.BackendXFS))
	})
}

func TestCubeIAABinaryComesFromSettingThenExecutableDir(t *testing.T) {
	dir := t.TempDir()
	nextToCubelet := filepath.Join(dir, "cubeiaa")
	require.NoError(t, os.WriteFile(nextToCubelet, []byte("#!/bin/sh\nexit 0\n"), 0o755))

	t.Run("setting wins", func(t *testing.T) {
		chosen := filepath.Join(dir, "chosen")
		require.NoError(t, os.WriteFile(chosen, []byte("#!/bin/sh\nexit 0\n"), 0o755))
		t.Setenv(EnvCubeIAABin, chosen)
		path, err := cubeIAABinary()
		require.NoError(t, err)
		require.Equal(t, chosen, path)
	})

	t.Run("a setting that is not a program is skipped", func(t *testing.T) {
		t.Setenv(EnvCubeIAABin, filepath.Join(dir, "not-there"))
		// Without PATH and without a program next to the test binary this
		// is what a node without cubeiaa looks like.
		t.Setenv("PATH", t.TempDir())
		_, err := cubeIAABinary()
		require.Error(t, err)
		require.Error(t, cubeIAACodec{}.Available())
	})

	t.Run("found in PATH", func(t *testing.T) {
		t.Setenv(EnvCubeIAABin, "")
		t.Setenv("PATH", dir)
		path, err := cubeIAABinary()
		require.NoError(t, err)
		require.Equal(t, nextToCubelet, path)
		require.NoError(t, cubeIAACodec{}.Available())
	})
}

func TestPauseMemoryEncodingRechecksTheProgram(t *testing.T) {
	// LookupMemoryCodec probes the program every time: a unit that worked
	// when Cubelet started and then lost its program must not be selected.
	dir := t.TempDir()
	program := filepath.Join(dir, "cubeiaa")
	require.NoError(t, os.WriteFile(program, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", t.TempDir())
	t.Setenv(EnvCubeIAABin, program)
	t.Setenv(EnvPauseMemoryCodec, MemoryEncodingCubeIAA)
	require.Equal(t, MemoryEncodingCubeIAA, PauseMemoryEncoding(cow.BackendXFS))
	require.NoError(t, os.Remove(program))
	require.Equal(t, MemoryEncodingRaw, PauseMemoryEncoding(cow.BackendXFS))
}

func TestEncodedMemoryImageReplaceKeepsInodeAndSizeAndPutsHoleAfterStream(t *testing.T) {
	const mib = 1 << 20
	raw := make([]byte, 3*mib)
	for i := 0; i < mib; i++ {
		raw[i] = byte(i)
	}
	copy(raw[2*mib:], bytes.Repeat([]byte("guest ram "), mib/10+1)[:mib])
	path := filepath.Join(t.TempDir(), "tpl-snap-memory")
	require.NoError(t, os.WriteFile(path, raw, 0o640))
	before, err := os.Stat(path)
	require.NoError(t, err)
	image, err := newTestMemoryCodec().Encode(context.Background(), path)
	require.NoError(t, err)
	require.Equal(t, uint64(len(raw)), image.Raw)
	require.Less(t, image.Stored, uint64(mib))

	encoded, err := os.ReadFile(image.Path)
	require.NoError(t, err)
	// The raw image is untouched until Replace.
	unchanged, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, raw, unchanged)

	require.NoError(t, image.Replace(path))
	require.NoError(t, image.Close())
	require.NoFileExists(t, image.Path)

	after, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, before.Size(), after.Size(), "the logical size is the image size")
	require.Equal(t, before.Mode(), after.Mode())
	require.True(t, os.SameFile(before, after), "the inode is kept")
	rewritten, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, encoded, rewritten[:len(encoded)])
	require.Equal(t, make([]byte, len(raw)-len(encoded)), rewritten[len(encoded):], "the rest is a hole")
	allocated := int64(after.Sys().(*syscall.Stat_t).Blocks) * 512
	require.Less(t, allocated, int64(len(raw)/2), "only the stream takes space")
	require.True(t, MemoryImageLooksEncoded(path, MemoryEncodingCubeIAA))
	require.NoFileExists(t, image.Path)

	// Replace is what happens after a crash-free Encode, so a second Replace
	// over an already replaced image is the same operation again.
	image2, err := newTestMemoryCodec().Encode(context.Background(), path)
	require.NoError(t, err)
	require.NoError(t, image2.Replace(path))
	require.NoError(t, image2.Close())
}

// A stream staged as an image ends at the size of the memory, with a hole
// after the stream. Only the stream is put in place: were the hole copied
// too, the image would be said to hold more than the stream and every zero of
// the memory would be written to the disk.
func TestEncodedMemoryImageReplacePutsOnlyTheStreamOfAStagedOneInPlace(t *testing.T) {
	const mib = 1 << 20
	stream := append([]byte(cubeIAAMagic), bytes.Repeat([]byte("stream"), mib)...)
	staged := filepath.Join(t.TempDir(), snapStream)
	target := filepath.Join(t.TempDir(), "tpl-snap-1-memory")
	require.NoError(t, os.WriteFile(staged, stream, 0o640))
	f, err := os.OpenFile(staged, os.O_RDWR, 0)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(8*mib))
	require.NoError(t, f.Close())
	image := &EncodedMemoryImage{Path: staged, Raw: 8 * mib, Stored: uint64(len(stream)), codec: cubeIAACodec{}}
	require.NoError(t, os.WriteFile(target, nil, 0o644))
	require.NoError(t, image.Replace(target))
	content, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Len(t, content, 8*mib)
	require.Equal(t, stream, content[:len(stream)])
	require.Equal(t, make([]byte, 8*mib-len(stream)), content[len(stream):])
}

func TestEncodedMemoryImageReplaceFailureIsReported(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "memory")
	require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte{7}, 4096), 0o644))
	image, err := newTestMemoryCodec().Encode(context.Background(), path)
	require.NoError(t, err)
	// The stream disappears between Encode and Replace.
	require.NoError(t, os.Truncate(image.Path, 10))
	err = image.Replace(path)
	require.Error(t, err)
	require.NoError(t, image.Close())
}

func TestMemoryImageLooksEncoded(t *testing.T) {
	dir := t.TempDir()
	encoded := filepath.Join(dir, "encoded")
	require.NoError(t, os.WriteFile(encoded, append([]byte(cubeIAAMagic), 1, 2, 3), 0o644))
	raw := filepath.Join(dir, "raw")
	require.NoError(t, os.WriteFile(raw, bytes.Repeat([]byte{0}, 64), 0o644))
	require.True(t, MemoryImageLooksEncoded(encoded, MemoryEncodingCubeIAA))
	require.False(t, MemoryImageLooksEncoded(raw, MemoryEncodingCubeIAA))
	require.False(t, MemoryImageLooksEncoded(encoded, MemoryEncodingRaw), "raw names no signature")
	require.False(t, MemoryImageLooksEncoded(filepath.Join(dir, "missing"), MemoryEncodingCubeIAA))
	short := filepath.Join(dir, "short")
	require.NoError(t, os.WriteFile(short, []byte("CUBE"), 0o644))
	require.False(t, MemoryImageLooksEncoded(short, MemoryEncodingCubeIAA))
}

func TestSnapshotCatalogKeepsMemoryEncoding(t *testing.T) {
	entry := &SnapshotCatalogEntry{
		SnapshotID:     "snap-encoded",
		SnapshotPath:   t.TempDir(),
		RootfsVol:      "tpl-snap-encoded-rootfs",
		RootfsKind:     CowKindSnapshot,
		MemoryVol:      "tpl-snap-encoded-memory",
		MemoryKind:     CowKindVolume,
		MemoryEncoding: MemoryEncodingCubeIAA,
		Kind:           CatalogKindPauseSnapshot,
	}
	require.NoError(t, WriteSnapshotCatalog(entry))
	t.Cleanup(func() { DeleteSnapshotCatalog("snap-encoded") })
	stored, err := GetLocalSnapshot(context.Background(), "snap-encoded")
	require.NoError(t, err)
	require.Equal(t, MemoryEncodingCubeIAA, stored.MemoryEncoding)
	require.True(t, MemoryImageEncoded(stored))

	plain := &SnapshotCatalogEntry{MemoryVol: "tpl-x-memory"}
	require.False(t, MemoryImageEncoded(plain))
	require.False(t, MemoryImageEncoded(nil))
}

func TestEncodeAndDecodeMemoryImageNeedTheCodec(t *testing.T) {
	codec := newTestMemoryCodec()
	useTestMemoryCodec(t, codec)
	dir := t.TempDir()
	raw := filepath.Join(dir, "memory")
	copyOfRaw := filepath.Join(dir, "copy")
	// Repetitive, so that its encoded form is smaller than the image: that is
	// the only case in which an image is replaced at all.
	image := bytes.Repeat([]byte("guest ram "), 8192)
	require.NoError(t, os.WriteFile(raw, image, 0o644))

	// Raw names no codec: there is nothing to do and no error either.
	idle, err := EncodeMemoryImage(context.Background(), MemoryEncodingRaw, raw)
	require.NoError(t, err)
	require.Nil(t, idle)

	encoded, err := EncodeMemoryImage(context.Background(), MemoryEncodingCubeIAA, raw)
	require.NoError(t, err)
	require.NotNil(t, encoded)
	require.Less(t, encoded.Stored, encoded.Raw)
	require.NoError(t, encoded.Replace(raw))
	require.NoError(t, encoded.Close())
	require.NoError(t, DecodeMemoryImage(context.Background(), MemoryEncodingCubeIAA, raw, copyOfRaw))
	require.Equal(t, image, readFile(t, copyOfRaw))
	require.Equal(t, []string{raw}, codec.decodeSrc)
	require.Equal(t, []string{copyOfRaw}, codec.decodeDst)
	require.Error(t, DecodeMemoryImage(context.Background(), "no-such-codec", raw, copyOfRaw))
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	return content
}

func TestCubeIAACodecRoundTrip(t *testing.T) {
	if _, err := cubeIAABinary(); err != nil {
		t.Skipf("cubeiaa program not found: %v", err)
	}
	// Software compression: the round trip must not need an accelerator.
	t.Setenv(EnvCubeIAAEngine, cubeiaaSoftwareDec)
	const mib = 1 << 20
	image := make([]byte, 12*mib)
	text := []byte("The quick brown fox jumps over the lazy dog. 0123456789.\n")
	for off := 0; off < 4*mib; off += len(text) {
		copy(image[off:], text)
	}
	// The middle 4 MiB stay zero: a hole, as in a sparse memory image.
	if _, err := rand.Read(image[8*mib:]); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "tpl-snap-memory")
	require.NoError(t, os.WriteFile(path, image, 0o644))

	codec := cubeIAACodec{}
	encoded, err := codec.Encode(context.Background(), path)
	require.NoError(t, err)
	require.Equal(t, uint64(len(image)), encoded.Raw)
	require.Less(t, encoded.Stored, uint64(6*mib), "text and zeros compress, the random tail does not")
	require.NoError(t, encoded.Replace(path))
	require.NoError(t, encoded.Close())
	requireNoStrayFiles(t, filepath.Dir(path))
	require.True(t, MemoryImageLooksEncoded(path, MemoryEncodingCubeIAA))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, int64(len(image)), info.Size())

	// A reflink clone starts as a copy of the encoded image.
	clone := filepath.Join(filepath.Dir(path), "sb-memory")
	cloneBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(clone, cloneBytes, 0o644))
	require.NoError(t, codec.Decode(context.Background(), path, clone))
	decoded, err := os.ReadFile(clone)
	require.NoError(t, err)
	require.Equal(t, image, decoded, "the decoded clone is the image before encoding, hole included")
	cloneInfo, err := os.Stat(clone)
	require.NoError(t, err)
	require.Equal(t, int64(len(image)), cloneInfo.Size())

	// A damaged stream is refused rather than decoded into memory.
	require.NoError(t, os.WriteFile(clone, cloneBytes, 0o644))
	// The file is the stream followed by a hole up to the image size. Damage
	// has to land inside the stream, and in its second half, the stored
	// random tail: a chunk that is not compressed is checked as well.
	damage := append([]byte{}, cloneBytes...)
	copy(damage[1<<20:(1<<20)+512], bytes.Repeat([]byte{0xff}, 512))
	require.NoError(t, os.WriteFile(path, damage, 0o644))
	require.Error(t, codec.Decode(context.Background(), path, clone))
}

func TestCubeIAACodecKeepsImageWhenEncodingDoesNotHelp(t *testing.T) {
	if _, err := cubeIAABinary(); err != nil {
		t.Skipf("cubeiaa program not found: %v", err)
	}
	t.Setenv(EnvCubeIAAEngine, cubeiaaSoftwareDec)
	random := make([]byte, 8<<20)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "memory")
	require.NoError(t, os.WriteFile(path, random, 0o644))

	_, err := cubeIAACodec{}.Encode(context.Background(), path)
	require.ErrorIs(t, err, ErrMemoryEncodingNoGain)
	after, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	require.Equal(t, random, after, "the image is left as it was")
	requireNoStrayFiles(t, filepath.Dir(path))
}

func TestCubeIAAThreadsReadTheSetting(t *testing.T) {
	t.Setenv(EnvCubeIAAJobs, "3")
	require.Equal(t, []string{"-j", "3"}, cubeIAAThreads())
	t.Setenv(EnvCubeIAAJobs, "0")
	require.Equal(t, []string{"-j", "8"}, cubeIAAThreads())
	t.Setenv(EnvCubeIAAJobs, "many")
	require.Equal(t, []string{"-j", "8"}, cubeIAAThreads())
}

// pauseResumeAnnotations is a Resume of a pause package.
func pauseResumeAnnotations(snapshotID string) map[string]string {
	return map[string]string{
		constants.MasterAnnotationPauseSnapshotID:   snapshotID,
		constants.MasterAnnotationRuntimeSnapshotID: snapshotID,
	}
}

// fakeCowMemoryCloner is the fake of a Store that, like the reflink ones,
// copies a memory object into the memory volume of a sandbox. The plain
// fakeCowVolumeManager cannot, like the block device backend.
type fakeCowMemoryCloner struct {
	fakeCowVolumeManager
	cloneMemoryCalls []fakeCowCloneMemoryCall
}

type fakeCowCloneMemoryCall struct {
	sourceSnapshot string
	volumeName     string
}

func (m *fakeCowMemoryCloner) createOrResolveVolumeFromSnapshot(ctx context.Context, sourceSnapshot, volumeName string) (string, error) {
	m.cloneMemoryCalls = append(m.cloneMemoryCalls, fakeCowCloneMemoryCall{sourceSnapshot: sourceSnapshot, volumeName: volumeName})
	return m.ResolveDevPath(ctx, volumeName, cowKindVolume)
}

// seedEncodedPausePackage writes a catalog entry whose memory image is
// encoded and the encoded image itself. It returns the path of the image.
func seedEncodedPausePackage(t *testing.T, backend, snapshotID string, payload []byte) string {
	t.Helper()
	dir := t.TempDir()
	memoryVol := "tpl-" + snapshotID + "-memory"
	encoded := filepath.Join(dir, memoryVol)
	require.NoError(t, os.WriteFile(encoded, append([]byte(cubeIAAMagic), payload...), 0o644))
	entry := &SnapshotCatalogEntry{
		SnapshotID:     snapshotID,
		InstanceType:   "cubebox",
		SpecDir:        "1C1M",
		SnapshotPath:   filepath.Join(dir, "snap-"+snapshotID),
		MetaDir:        filepath.Join(dir, "snap-"+snapshotID),
		RootfsVol:      "tpl-" + snapshotID + "-rootfs",
		RootfsKind:     CowKindSnapshot,
		MemoryVol:      memoryVol,
		MemoryKind:     CowKindSnapshot,
		MemoryEncoding: MemoryEncodingCubeIAA,
		Kind:           CatalogKindPauseSnapshot,
		Backend:        backend,
	}
	require.NoError(t, WriteSnapshotCatalogFor(backend, entry))
	t.Cleanup(func() { DeleteSnapshotCatalogFor(backend, snapshotID) })
	return encoded
}

func TestPrefetchRestoreMemoryVolURLDecodesEncodedPausePackage(t *testing.T) {
	useTestMemoryCodec(t, newTestMemoryCodec())
	encoded := seedEncodedPausePackage(t, cow.BackendXFS, "snap-pause-encoded", []byte("encoded guest ram"))
	cfg := makeTestConfig(t)
	cfg.StorageBackend = "cubecow"
	dir := t.TempDir()
	clone := filepath.Join(dir, "sb-sb-1-memory")
	fake := &fakeCowMemoryCloner{fakeCowVolumeManager: fakeCowVolumeManager{resolvePaths: map[string]string{
		"tpl-snap-pause-encoded-memory": encoded,
		SandboxMemoryName("sb-1"):       clone,
	}}}
	l := &local{config: cfg, cowManager: fake}
	require.NoError(t, l.init(&plugin.InitContext{Context: context.Background()}))

	url, _, imported, err := l.prefetchRestoreMemoryVolURL(context.Background(),
		pauseResumeCreateContext("sb-1", pauseResumeAnnotations("snap-pause-encoded")))
	require.NoError(t, err)
	require.Equal(t, "file://"+clone, url, "the hypervisor maps the sandbox's own decoded copy")
	require.Equal(t, SandboxMemoryName("sb-1"), imported, "destroy removes the copy through ImportedMemoryVol")
	require.Equal(t, []fakeCowCloneMemoryCall{{sourceSnapshot: "tpl-snap-pause-encoded-memory", volumeName: SandboxMemoryName("sb-1")}}, fake.cloneMemoryCalls)
	decoded, err := os.ReadFile(clone)
	require.NoError(t, err)
	require.Equal(t, []byte("encoded guest ram"), decoded)
}

func TestPrefetchRestoreMemoryVolURLMapsImageRecordedAsEncodedButRaw(t *testing.T) {
	// The catalog is written after the image is replaced, so this cannot
	// happen in a pause that returned. It can in one that was cut short, and
	// then the image on disk is still guest RAM.
	useTestMemoryCodec(t, newTestMemoryCodec())
	cfg := makeTestConfig(t)
	cfg.StorageBackend = "cubecow"
	raw := filepath.Join(t.TempDir(), "tpl-snap-pause-raw-memory")
	require.NoError(t, os.WriteFile(raw, bytes.Repeat([]byte{1}, 4096), 0o644))
	fake := &fakeCowMemoryCloner{fakeCowVolumeManager: fakeCowVolumeManager{
		resolvePaths: map[string]string{"tpl-snap-pause-raw-memory": raw},
	}}
	l := &local{config: cfg, cowManager: fake}
	require.NoError(t, l.init(&plugin.InitContext{Context: context.Background()}))
	entry := &SnapshotCatalogEntry{
		SnapshotID:     "snap-pause-raw",
		SnapshotPath:   t.TempDir(),
		RootfsVol:      "tpl-snap-pause-raw-rootfs",
		RootfsKind:     CowKindSnapshot,
		MemoryVol:      "tpl-snap-pause-raw-memory",
		MemoryKind:     CowKindSnapshot,
		MemoryEncoding: MemoryEncodingCubeIAA,
		Kind:           CatalogKindPauseSnapshot,
	}
	require.NoError(t, WriteSnapshotCatalog(entry))
	t.Cleanup(func() { DeleteSnapshotCatalog("snap-pause-raw") })

	url, _, imported, err := l.prefetchRestoreMemoryVolURL(context.Background(),
		pauseResumeCreateContext("sb-1", pauseResumeAnnotations("snap-pause-raw")))
	require.NoError(t, err)
	require.Equal(t, "file://"+raw, url)
	require.Empty(t, imported)
	require.Empty(t, fake.cloneMemoryCalls)
}

func TestPrefetchRestoreMemoryVolURLDecodeFailureRemovesTheClone(t *testing.T) {
	codec := newTestMemoryCodec()
	codec.decodeErr = errors.New("accelerator offline")
	useTestMemoryCodec(t, codec)
	encoded := seedEncodedPausePackage(t, cow.BackendXFS, "snap-pause-broken", []byte("x"))
	cfg := makeTestConfig(t)
	cfg.StorageBackend = "cubecow"
	clone := filepath.Join(t.TempDir(), "sb-sb-1-memory")
	fake := &fakeCowMemoryCloner{fakeCowVolumeManager: fakeCowVolumeManager{resolvePaths: map[string]string{
		"tpl-snap-pause-broken-memory": encoded,
		SandboxMemoryName("sb-1"):      clone,
	}}}
	l := &local{config: cfg, cowManager: fake}
	require.NoError(t, l.init(&plugin.InitContext{Context: context.Background()}))

	url, _, imported, err := l.prefetchRestoreMemoryVolURL(context.Background(),
		pauseResumeCreateContext("sb-1", pauseResumeAnnotations("snap-pause-broken")))
	require.Error(t, err)
	require.Contains(t, err.Error(), "decode memory volume tpl-snap-pause-broken-memory")
	require.Empty(t, url)
	require.Empty(t, imported)
	require.Contains(t, fake.deleteCalls, fakeCowDeleteCall{name: SandboxMemoryName("sb-1"), kind: CowKindVolume})
}

func TestPrefetchRestoreMemoryVolURLRefusesEncodedPackageOnDeviceBackend(t *testing.T) {
	useTestMemoryCodec(t, newTestMemoryCodec())
	encoded := seedEncodedPausePackage(t, cow.BackendCubestor, "snap-pause-cubestor", []byte("x"))
	cfg := makeTestConfig(t)
	cfg.StorageBackend = "cubecow"
	// Like the block device backend, the plain fake has no way to copy a
	// memory image into the memory volume of a sandbox.
	cubestor := &fakeCowVolumeManager{resolvePaths: map[string]string{"tpl-snap-pause-cubestor-memory": encoded}}
	l := &local{config: cfg, cowManager: &fakeCowVolumeManager{}, cubestorManager: cubestor}
	require.NoError(t, l.init(&plugin.InitContext{Context: context.Background()}))
	annotations := pauseResumeAnnotations("snap-pause-cubestor")
	annotations[constants.MasterAnnotationStorageBackend] = cow.BackendCubestor

	url, _, imported, err := l.prefetchRestoreMemoryVolURL(context.Background(), pauseResumeCreateContext("sb-1", annotations))
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot copy a memory image into a sandbox volume")
	require.Empty(t, url)
	require.Empty(t, imported)
	// Only the encoded image was resolved: a clone would have resolved the
	// memory volume of the sandbox as well.
	require.Equal(t, []fakeCowResolveCall{{name: "tpl-snap-pause-cubestor-memory", kind: CowKindSnapshot}}, cubestor.resolveCalls)
}

func TestPrefetchRestoreMemoryVolURLDecodedPackageNeedsASandboxID(t *testing.T) {
	useTestMemoryCodec(t, newTestMemoryCodec())
	seedEncodedPausePackage(t, cow.BackendXFS, "snap-pause-noowner", []byte("x"))
	cfg := makeTestConfig(t)
	cfg.StorageBackend = "cubecow"
	fake := &fakeCowMemoryCloner{}
	l := &local{config: cfg, cowManager: fake}
	require.NoError(t, l.init(&plugin.InitContext{Context: context.Background()}))

	// A Resume names its sandbox: the pause id doubles as it.
	_, _, _, err := l.prefetchRestoreMemoryVolURL(context.Background(),
		pauseResumeCreateContext("", map[string]string{
			constants.MasterAnnotationRuntimeSnapshotID: "snap-pause-noowner",
		}))
	require.Error(t, err)
	require.Contains(t, err.Error(), "needs the id of the sandbox")
	require.Empty(t, fake.cloneMemoryCalls)

	// The id of the create context is the one: the prefetcher of the sandbox is
	// found by it again, so an annotation does not stand in for it.
	_, _, _, err = l.prefetchRestoreMemoryVolURL(context.Background(),
		pauseResumeCreateContext("", map[string]string{
			constants.MasterAnnotationRuntimeSnapshotID: "snap-pause-noowner",
			constants.MasterAnnotationDesiredSandboxID:  "sb-wanted",
		}))
	require.ErrorContains(t, err, "needs the id of the sandbox")
	require.Empty(t, fake.cloneMemoryCalls)
}

func TestCubeIAASlotsFollowTheSetting(t *testing.T) {
	t.Setenv(EnvCubeIAAProcs, "")
	require.Equal(t, defaultCubeIAAProcs, cap(newCubeIASlots()), "the default")
	for _, raw := range []string{"1", " 3 "} {
		t.Setenv(EnvCubeIAAProcs, raw)
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		require.NoError(t, err)
		require.Equal(t, n, cap(newCubeIASlots()), "%q", raw)
	}
	for _, raw := range []string{"0", "-4", "many"} {
		t.Setenv(EnvCubeIAAProcs, raw)
		require.Equal(t, defaultCubeIAAProcs, cap(newCubeIASlots()), "%q is not a number of processes", raw)
	}
}
