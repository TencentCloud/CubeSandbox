// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/containerd/plugin"

	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

// A cubeiaa program that stands in for `snap`: it listens on the socket
// it was told to wait on, notes it and the stream it was told to write, and
// waits for the file "$TRACE.served", which the test makes once its hypervisor
// "came". Then it writes a stream and the line snap ends with.
const snapProgram = `#!/bin/sh
all="$*"
sock=""
out=""
while [ $# -gt 1 ]; do
  case "$1" in
    -s) sock="$2" ;;
  esac
  shift
done
out="$1"
echo "$sock" > "$TRACE"
echo "$all"
: > "$sock"
trap 'echo stopped >> "$TRACE"; exit 0' TERM
while [ ! -e "$TRACE.served" ]; do sleep 0.05; done
printf 'CUBEIAC1stream' > "$out"
printf 'snap engine=iaa image_bytes=4096 chunks=1 zero_chunks=0 stored_chunks=1 regions=1 raw_bytes=4096 comp_bytes=100 seconds=0.500\n'
`

// A cubeiaa program that stands in for `serve`: it listens on the socket it was
// told to wait on, says what it was given, and stays until it is asked to
// stop or the file "$TRACE.gone" appears.
const serveProgram = `#!/bin/sh
sock=""
echo "$@"
while [ $# -gt 0 ]; do
  case "$1" in
    --sock) sock="$2" ;;
  esac
  shift
done
echo "$sock" > "$TRACE"
: > "$sock"
trap 'echo stopped >> "$TRACE"; exit 0' TERM
while [ ! -e "$TRACE.gone" ]; do sleep 0.05; done
printf 'serve engine=iaa image_bytes=4096 chunks=1 zero_chunks=0 raw_bytes=4096 comp_bytes=100 written_bytes=4096 regions=1 software_chunks=0 seconds=0.250\n'
`

// A cubeiaa program that stands in for snap and for serve alike: it listens
// on the socket it was told to wait on, whichever way it was named, and stays
// until it is asked to stop or the file "$TRACE.gone" appears.
const listenProgram = `#!/bin/sh
sock=""
while [ $# -gt 0 ]; do
  case "$1" in
    -s|--sock) sock="$2" ;;
  esac
  shift
done
echo "$sock" > "$TRACE"
: > "$sock"
trap 'echo stopped >> "$TRACE"; exit 0' TERM
while [ ! -e "$TRACE.gone" ]; do sleep 0.05; done
`

// useStaging has the streams of a test's snappers written under a directory
// of the test, not under /dev/shm. The directory is one Cubelet may use: it
// has to be open to nobody else.
func useStaging(t *testing.T) string {
	t.Helper()
	staging := t.TempDir()
	require.NoError(t, os.Chmod(staging, 0o700))
	t.Setenv(EnvCubeIAAStagingDir, staging)
	return staging
}

// waitGone returns once path does not exist any more, or fails the test after
// a while.
func waitGone(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is still there", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStreamOfASnapshotGoesToTheStagingDirectoryOfTheNode(t *testing.T) {
	// Unset: memory, when the node has /dev/shm; the setting names another place.
	t.Setenv(EnvCubeIAAStagingDir, "")
	if _, err := os.Stat("/dev/shm"); err == nil {
		require.Equal(t, filepath.Join("/dev/shm", stagingName), stagingRoot())
	} else {
		require.Equal(t, "", stagingRoot())
	}
	t.Setenv(EnvCubeIAAStagingDir, " /fast/disk/streams ")
	require.Equal(t, "/fast/disk/streams", stagingRoot())

	// What a cubelet that was started again finds there belongs to before.
	staging := useStaging(t)
	require.Equal(t, staging, stagingRoot())
	require.NoError(t, os.MkdirAll(filepath.Join(staging, "sb-old"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(staging, "sb-old", snapStream), []byte("a stream nobody will put in place"), 0o644))
	removeWhatTheSnappersLeft()
	require.NoDirExists(t, staging)
}

func TestDirtySnapshotsNeedTheSettingAndACodec(t *testing.T) {
	// Without the setting no snapshot is compressed and nothing is written
	// over the memory of a restored VM before it starts, whatever the node has.
	t.Setenv(EnvCubeIAASnapshot, "")
	require.False(t, DirtySnapshotsOn())
	// A snapshot that already keeps a stream of modified pages is restored by
	// writing its memory before the VM starts, whatever the setting is now.
	require.True(t, PrefetchMemoryImage(MemoryEncodingCubeIAADirty))
	t.Setenv(EnvCubeIAASnapshot, "off")
	require.False(t, DirtySnapshotsOn())

	// With it, the codec has to be on the node.
	t.Setenv(EnvCubeIAASnapshot, "dirty")
	t.Setenv(EnvCubeIAABin, filepath.Join(t.TempDir(), "no-such-cubeiaa"))
	require.False(t, DirtySnapshotsOn(), "the node has no cubeiaa program")
	useTestMemoryCodec(t, newTestMemoryCodec())
	require.True(t, DirtySnapshotsOn())
	// "1", "true", "on" and "yes" are the setting as well as "dirty".
	for _, on := range []string{"1", "true", "on", "yes", " DIRTY "} {
		t.Setenv(EnvCubeIAASnapshot, on)
		require.True(t, DirtySnapshotsOn(), "setting %q", on)
	}

	// Only a snapshot with a stream of modified pages is restored by writing
	// its memory before the VM starts: an encoded pause package is decoded
	// into a file, whatever the setting.
	t.Setenv(EnvCubeIAASnapshot, "dirty")
	require.True(t, PrefetchMemoryImage(" "+MemoryEncodingCubeIAADirty+" "))
	require.False(t, PrefetchMemoryImage(" "+MemoryEncodingCubeIAA+" "), "a pause package is decoded into a file")
	require.False(t, PrefetchMemoryImage(MemoryEncodingRaw))
	require.False(t, PrefetchMemoryImage("some-other-encoding"), "the node cannot decode that")
}

func TestSnapperGivesTheHypervisorASocketAndReportsTheStream(t *testing.T) {
	staging := useStaging(t)
	trace := useProgram(t, snapProgram)
	dir := t.TempDir()
	dst := filepath.Join(t.TempDir(), "metadata", DirtyMemoryStreamFile)
	s, err := startMemorySnapper(context.Background(), dst, dir)
	require.NoError(t, err)
	require.Equal(t, snapSock, filepath.Base(s.Sock), "the socket is in the directory of the sandbox")
	require.FileExists(t, s.Sock, "the hypervisor can come once the snapper has started")
	require.Equal(t, compressURLPrefix+s.Sock, s.URL, "what the snapshot configuration names as its memory volume")
	// The command, then -j with its number, as every command gets it, then the
	// engine and the socket before the stream, which is written to the staging
	// directory of the node, in a directory of the sandbox: the disk of the
	// snapshot is not written while the VM is stopped.
	named, err := os.ReadFile(trace)
	require.NoError(t, err)
	require.Equal(t, s.Sock+"\n", string(named))
	stream := filepath.Join(staging, filepath.Base(dir), snapStream)
	args, err := os.ReadFile(filepath.Join(dir, snapLog))
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(args), "snap -j "), string(args))
	require.True(t, strings.HasSuffix(string(args), " -e iaa --no-sync -s "+s.Sock+" "+stream+"\n"), string(args))
	require.DirExists(t, filepath.Dir(stream), "the stream is staged for the sandbox")
	require.NoDirExists(t, filepath.Dir(dst), "nothing is written into the directory of the snapshot while the VM is stopped")

	// The hypervisor is served: only then is the stream whole and known.
	finished := make(chan SnapOutcome, 1)
	go func() {
		outcome, _ := s.Finish()
		finished <- outcome
	}()
	select {
	case <-finished:
		t.Fatal("the stream was said to be whole before the hypervisor came")
	case <-time.After(300 * time.Millisecond):
	}
	require.NoError(t, os.WriteFile(trace+".served", nil, 0o644))
	var outcome SnapOutcome
	select {
	case outcome = <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("the snapper did not end once it was served")
	}
	// How much the stream holds is measured on it, not taken from the summary.
	require.Equal(t, SnapOutcome{Raw: 4096, DirtyRaw: 4096, Stored: uint64(len("CUBEIAC1stream")), Seconds: 0.5}, outcome)
	content, err := os.ReadFile(stream)
	require.NoError(t, err)
	require.Equal(t, "CUBEIAC1stream", string(content))
	require.NoFileExists(t, dst, "the stream is not in place before the VM runs on")

	// The VM has run on: the stream is put beside the catalog of the snapshot,
	// as long as it is.
	require.NoError(t, s.PutAway())
	content, err = os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, "CUBEIAC1stream", string(content))
	info, err := os.Stat(dst)
	require.NoError(t, err)
	require.Equal(t, int64(len("CUBEIAC1stream")), info.Size(), "a plain stream file keeps its exact stream length")
	require.NoFileExists(t, stream, "the stream is gone once it is in place")
	require.NoDirExists(t, filepath.Dir(stream), "and so is its directory")
	require.NoFileExists(t, s.Sock)
	// After that, Abort and PutAway are nothing.
	s.Abort()
	require.NoError(t, s.PutAway())
}

func TestSnapperThatWroteNoStreamFailsTheSnapshot(t *testing.T) {
	trace := useProgram(t, `#!/bin/sh
sock=""
while [ $# -gt 1 ]; do
  case "$1" in
    -s) sock="$2" ;;
  esac
  shift
done
echo "$sock $1" > "$TRACE"
: > "$sock"
while [ ! -e "$TRACE.served" ]; do sleep 0.05; done
echo "cubeiaa: snap: cannot read the memory of the hypervisor: Permission denied" >&2
exit 1
`)
	useStaging(t)
	dst := filepath.Join(t.TempDir(), "metadata", DirtyMemoryStreamFile)
	s, err := startMemorySnapper(context.Background(), dst, t.TempDir())
	require.NoError(t, err)
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = os.WriteFile(trace+".served", nil, 0o644)
	}()
	outcome, err := s.Finish()
	require.ErrorContains(t, err, "Permission denied")
	require.Equal(t, uint64(0), outcome.Stored, "nothing was said to be stored")
	require.NoFileExists(t, dst)

	// A program that ends well but left no stream is not believed.
	require.NoError(t, os.WriteFile(trace, nil, 0o644))
	require.NoError(t, os.Remove(trace+".served"))
	trace = useProgram(t, `#!/bin/sh
sock=""
while [ $# -gt 1 ]; do
  case "$1" in
    -s) sock="$2" ;;
  esac
  shift
done
: > "$sock"
sleep 0.3
printf 'snap engine=iaa raw_bytes=4096 comp_bytes=100 seconds=0.100\n'
`)
	s, err = startMemorySnapper(context.Background(), dst, t.TempDir())
	require.NoError(t, err)
	_, err = s.Finish()
	require.Error(t, err, "the stream is not a cubeiaa one")
}

func TestAbortEndsASnapperThatNoHypervisorCameFor(t *testing.T) {
	staging := useStaging(t)
	trace := useProgram(t, snapProgram)
	s, err := startMemorySnapper(context.Background(), "memory.stream", t.TempDir())
	require.NoError(t, err)
	started := time.Now()
	s.Abort()
	require.Less(t, time.Since(started), cubeiaaStopGrace, "it was not waited for beyond what it needs to stop")
	out, err := os.ReadFile(trace)
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(string(out), "\nstopped\n"), string(out))
	require.NoFileExists(t, s.Sock)
	require.NoDirExists(t, filepath.Join(staging, filepath.Base(filepath.Dir(s.Sock))), "what it staged is gone too")
}

func TestSnapperNeedsTheNodeToStoreSuchImages(t *testing.T) {
	useStaging(t)
	t.Setenv(EnvCubeIAABin, filepath.Join(t.TempDir(), "no-such-cubeiaa"))
	_, err := startMemorySnapper(context.Background(), "memory.stream", t.TempDir())
	require.Error(t, err, "the node has no cubeiaa program")
	useProgram(t, snapProgram)
	_, err = startMemorySnapper(context.Background(), " ", t.TempDir())
	require.Error(t, err, "the stream has to have a file to be written to")
	long := filepath.Join(t.TempDir(), strings.Repeat("long/", 20))
	_, err = startMemorySnapper(context.Background(), "memory.stream", long)
	require.ErrorContains(t, err, "longer than")
}

func TestPrefetcherRunsServeDirtyAndCleansUpAfterItself(t *testing.T) {
	trace := useProgram(t, serveProgram)
	dir := filepath.Join(t.TempDir(), "sb-1")
	f, err := startMemoryPrefetcher(context.Background(), "sb-1", "memory.stream", dir)
	require.NoError(t, err)
	require.Equal(t, prefetchSock, filepath.Base(f.Sock))
	require.FileExists(t, f.Sock)
	named, err := os.ReadFile(trace)
	require.NoError(t, err)
	require.Equal(t, f.Sock+"\n", string(named), "it waits where it was told to")
	// What it says about the pages it wrote is in the log until it has left.
	tail, err := os.ReadFile(filepath.Join(dir, prefetchLog))
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(tail), "serve -e auto --wait "+prefetchWait+" --sock "), string(tail))

	// The hypervisor came and went: the process ends and takes its directory.
	require.NoError(t, os.WriteFile(trace+".gone", nil, 0o644))
	waitGone(t, dir)
}

func TestPrefetcherIsStoppedWhenNoHypervisorWillCome(t *testing.T) {
	trace := useProgram(t, serveProgram)
	dir := filepath.Join(t.TempDir(), "sb-1")
	f, err := startMemoryPrefetcher(context.Background(), "sb-1", "memory.stream", dir)
	require.NoError(t, err)
	started := time.Now()
	f.Stop()
	require.Less(t, time.Since(started), cubeiaaStopGrace)
	out, err := os.ReadFile(trace)
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(string(out), "\nstopped\n"), string(out))
	waitGone(t, dir)
	// The nil prefetcher of a raw snapshot is nothing to stop.
	var none *MemoryPrefetcher
	none.Stop()
}

// seedDirtySnapshot writes a catalog entry whose memory is a raw base image
// with a stream of modified pages, and the stream. It returns the path of the
// base image.
func seedDirtySnapshot(t *testing.T, backend, snapshotID string) string {
	t.Helper()
	dir := t.TempDir()
	memoryVol := "tpl-" + snapshotID + "-memory"
	base := filepath.Join(dir, memoryVol)
	require.NoError(t, os.WriteFile(base, []byte("guest ram of the base image"), 0o644))
	metaDir := filepath.Join(dir, "snap-"+snapshotID)
	require.NoError(t, os.MkdirAll(metaDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(metaDir, DirtyMemoryStreamFile), append([]byte(cubeIAAMagic), "stream"...), 0o644))
	entry := &SnapshotCatalogEntry{
		SnapshotID:     snapshotID,
		InstanceType:   "cubebox",
		SpecDir:        "1C1M",
		SnapshotPath:   metaDir,
		MetaDir:        metaDir,
		RootfsVol:      "tpl-" + snapshotID + "-rootfs",
		RootfsKind:     CowKindSnapshot,
		MemoryVol:      memoryVol,
		MemoryKind:     CowKindSnapshot,
		MemoryEncoding: MemoryEncodingCubeIAADirty,
		MemoryStream:   DirtyMemoryStreamFile,
		Kind:           CatalogKindPauseSnapshot,
		Backend:        backend,
	}
	require.NoError(t, WriteSnapshotCatalogFor(backend, entry))
	t.Cleanup(func() { DeleteSnapshotCatalogFor(backend, snapshotID) })
	return base
}

func TestResumeOfADirtySnapshot(t *testing.T) {
	useStaging(t)
	useTestMemoryCodec(t, newTestMemoryCodec())
	useProgram(t, listenProgram)
	base := seedDirtySnapshot(t, cow.BackendXFS, "snap-dirty-s")
	cfg := makeTestConfig(t)
	cfg.StorageBackend = "cubecow"
	// The sandbox gets no volume of its own: its VM maps the base image, and
	// nothing is decoded onto the disk.
	store := &fakeCowMemoryCloner{fakeCowVolumeManager: fakeCowVolumeManager{resolvePaths: map[string]string{
		"tpl-snap-dirty-s-memory": base,
	}}}
	l := &local{config: cfg, cowManager: store}
	require.NoError(t, l.init(&plugin.InitContext{Context: context.Background()}))
	prev := localStorage
	localStorage = l
	t.Cleanup(func() {
		stopPrefetchOf("sb-1")
		localStorage = prev
	})

	url, _, imported, err := l.prefetchRestoreMemoryVolURL(context.Background(),
		pauseResumeCreateContext("sb-1", pauseResumeAnnotations("snap-dirty-s")))
	require.NoError(t, err)
	require.Equal(t, "file://"+base, url, "the hypervisor is given the base image to map")
	require.Equal(t, "", imported, "no volume was made for the sandbox")
	f := prefetcherFor("sb-1")
	require.NotNil(t, f, "the modified pages of the snapshot are written over the memory of the VM before it starts")
	require.FileExists(t, f.Sock)
	require.DirExists(t, fillDirectory(cfg.DataPath, "sb-1"))
	require.Empty(t, store.cloneMemoryCalls, "the base is mapped as it is, not cloned and decoded")

	// A snapshot of the sandbox is taken from its memory: the process that
	// compresses it listens beside the prefetcher's socket, which does not
	// clash with it.
	s, err := StartDirtySnapshotSnapper(context.Background(), "sb-1", filepath.Join(t.TempDir(), DirtyMemoryStreamFile))
	require.NoError(t, err)
	require.Equal(t, filepath.Dir(f.Sock), filepath.Dir(s.Sock))
	s.Abort()

	// Once the VM has started the prefetcher has left, and so has its directory.
	stopPrefetchOf("sb-1")
	require.Nil(t, prefetcherFor("sb-1"))
	select {
	case <-f.p.done:
	default:
		t.Fatal("the prefetcher was left running")
	}
	waitGone(t, fillDirectory(cfg.DataPath, "sb-1"))
}

func TestResumeDecodesAnEncodedPausePackageOntoTheDisk(t *testing.T) {
	useStaging(t)
	useTestMemoryCodec(t, newTestMemoryCodec())
	encoded := seedEncodedPausePackage(t, cow.BackendXFS, "snap-pause-s", []byte("guest ram"))
	cfg := makeTestConfig(t)
	cfg.StorageBackend = "cubecow"
	clone := filepath.Join(t.TempDir(), "sb-sb-1-memory")
	store := &fakeCowMemoryCloner{fakeCowVolumeManager: fakeCowVolumeManager{resolvePaths: map[string]string{
		"tpl-snap-pause-s-memory": encoded,
		SandboxMemoryName("sb-1"): clone,
	}}}
	l := &local{config: cfg, cowManager: store}
	require.NoError(t, l.init(&plugin.InitContext{Context: context.Background()}))
	_, _, imported, err := l.prefetchRestoreMemoryVolURL(context.Background(),
		pauseResumeCreateContext("sb-1", pauseResumeAnnotations("snap-pause-s")))
	require.NoError(t, err)
	require.Equal(t, SandboxMemoryName("sb-1"), imported, "the image was decoded into a volume of the sandbox")
	require.Nil(t, prefetcherFor("sb-1"))
	require.NoDirExists(t, fillDirectory(cfg.DataPath, "sb-1"))
}

func TestDirtyStreamIsPutAwayAsItIsAndTheSnapperWaitsWhenAsked(t *testing.T) {
	// ResolveMemoryStreamPath joins relative stream names with MetaDir.
	e := &SnapshotCatalogEntry{MetaDir: "/snapshots/s1/metadata", MemoryStream: DirtyMemoryStreamFile}
	require.Equal(t, "/snapshots/s1/metadata/memory.stream", e.ResolveMemoryStreamPath())
	eAbs := &SnapshotCatalogEntry{MetaDir: "/snapshots/s1/metadata", MemoryStream: "/abs/m.stream"}
	require.Equal(t, "/abs/m.stream", eAbs.ResolveMemoryStreamPath())

	// The stream is staged, and PutAway writes an exact-sized plain stream
	// file (not truncated to image_bytes).
	staging := useStaging(t)
	trace := useProgram(t, snapProgram)
	dir := t.TempDir()
	dst := filepath.Join(t.TempDir(), "metadata", DirtyMemoryStreamFile)
	s, err := startMemorySnapper(context.Background(), dst, dir)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(staging, filepath.Base(dir), snapStream), s.stream)
	argv, err := os.ReadFile(filepath.Join(dir, snapLog))
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(argv), "snap -j "), string(argv))
	require.NoError(t, os.WriteFile(trace+".served", nil, 0o644))
	outcome, err := s.Finish()
	require.NoError(t, err)
	require.Equal(t, uint64(4096), outcome.DirtyRaw)
	require.NoError(t, s.PutAway())
	info, err := os.Stat(dst)
	require.NoError(t, err)
	require.Equal(t, int64(outcome.Stored), info.Size(), "plain dirty stream must keep its exact stream length")
	require.True(t, MemoryImageLooksEncoded(dst, MemoryEncodingCubeIAADirty))

	// A snapper waits for the disk until LeaveToWriteback is called for a
	// backend whose snapshots are left to the kernel: XFS, unless
	// EnvCubeIAASnapshotSync=1 asks for the wait. Never another backend.
	t.Setenv(EnvCubeIAASnapshotSync, "")
	require.True(t, SnapshotLeftToWriteback("xfs"))
	require.True(t, SnapshotLeftToWriteback(""), "empty is XFS")
	require.False(t, SnapshotLeftToWriteback(cow.BackendCubestor))
	require.False(t, SnapshotLeftToWriteback("jfs"))
	require.False(t, SnapshotLeftToWriteback("no-such-backend"))
	t.Setenv(EnvCubeIAASnapshotSync, "1")
	require.False(t, SnapshotLeftToWriteback("xfs"))
	require.NoError(t, os.Remove(trace+".served"))
	s2, err := startMemorySnapper(context.Background(), dst+".sync", t.TempDir())
	require.NoError(t, err)
	require.True(t, s2.syncOnDisk, "it waits until it is told otherwise")
	s2.LeaveToWriteback(cow.BackendCubestor)
	require.True(t, s2.syncOnDisk)
	s2.LeaveToWriteback("xfs")
	require.True(t, s2.syncOnDisk, "the setting asks for the wait")
	t.Setenv(EnvCubeIAASnapshotSync, "")
	s2.LeaveToWriteback("xfs")
	require.False(t, s2.syncOnDisk)
	s2.LeaveToWriteback(cow.BackendCubestor)
	require.False(t, s2.syncOnDisk, "another backend does not undo it")
	s2.Abort()
}
func TestStagingStreamIsAMadeFileInADirectoryOfTheSandbox(t *testing.T) {
	// The root is made where none is, as the one under /dev/shm is.
	root := filepath.Join(t.TempDir(), "staging")
	stream, err := stagingStream(root, "sb-1", snapStream)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "sb-1", snapStream), stream)
	info, err := os.Lstat(stream)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular(), "a file, whatever was there before")
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	info, err = os.Stat(root)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm(), "the staging root is open to nobody else")
	info, err = os.Stat(filepath.Dir(stream))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm(), "and so is the directory of the sandbox in it")
	// One that is there and is Cubelet's own is used as it is.
	root = t.TempDir()
	require.NoError(t, os.Chmod(root, 0o700))
	_, err = stagingStream(root, "sb-1", snapStream)
	require.NoError(t, err)

	// A link planted where the stream goes is not written through, and what
	// it points to is left alone.
	other := filepath.Join(t.TempDir(), "other")
	require.NoError(t, os.WriteFile(other, []byte("not a stream"), 0o600))
	require.NoError(t, os.Remove(stream))
	require.NoError(t, os.Symlink(other, stream))
	stream, err = stagingStream(root, "sb-1", snapStream)
	require.NoError(t, err)
	info, err = os.Lstat(stream)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular())
	require.Equal(t, int64(0), info.Size(), "an empty file, made anew")
	kept, err := os.ReadFile(other)
	require.NoError(t, err)
	require.Equal(t, "not a stream", string(kept))
}

func TestStagingStreamRefusesARootOthersMayUse(t *testing.T) {
	// One that is a file, or a link to a directory, is not a staging root:
	// behind a link there is no telling whose directory it is.
	file := filepath.Join(t.TempDir(), "staging")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	_, err := stagingStream(file, "sb-1", snapStream)
	require.ErrorContains(t, err, "not a directory")
	link := filepath.Join(t.TempDir(), "staging")
	require.NoError(t, os.Symlink(t.TempDir(), link))
	_, err = stagingStream(link, "sb-1", snapStream)
	require.ErrorContains(t, err, "not a directory")

	// One that other users may read or write is refused: under /dev/shm,
	// where the default lies, everybody may make a directory.
	for _, mode := range []os.FileMode{0o755, 0o770, 0o777} {
		open := filepath.Join(t.TempDir(), "staging")
		require.NoError(t, os.Mkdir(open, 0o700))
		require.NoError(t, os.Chmod(open, mode))
		_, err := stagingStream(open, "sb-1", snapStream)
		require.ErrorContains(t, err, "other users", "mode %o", mode)
		require.NoDirExists(t, filepath.Join(open, "sb-1"))
	}

	// So is one that belongs to another user.
	if os.Getuid() == 0 {
		theirs := filepath.Join(t.TempDir(), "staging")
		require.NoError(t, os.Mkdir(theirs, 0o700))
		require.NoError(t, os.Chown(theirs, 1, 1))
		t.Cleanup(func() { _ = os.Chown(theirs, 0, 0) })
		_, err := stagingStream(theirs, "sb-1", snapStream)
		require.ErrorContains(t, err, "another user")
		require.NoDirExists(t, filepath.Join(theirs, "sb-1"))
	}
}

func TestAPrefetcherThatHasLeftIsNotGivenToALaterRestore(t *testing.T) {
	useTestMemoryCodec(t, newTestMemoryCodec())
	stream := filepath.Join(t.TempDir(), DirtyMemoryStreamFile)
	t.Cleanup(func() { stopPrefetchOf("sb-1") })
	left := func(f *MemoryPrefetcher) {
		t.Helper()
		select {
		case <-f.p.done:
		case <-time.After(10 * time.Second):
			t.Fatal("the prefetcher did not leave")
		}
	}
	forgotten := func() {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			if _, ok := prefetches.Load("sb-1"); !ok {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the prefetcher that left is still registered")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// Two programs for the sandbox, so that one can leave while the other
	// stays.
	trace1 := useProgram(t, listenProgram)
	f1, err := startMemoryPrefetcher(context.Background(), "sb-1", stream, t.TempDir())
	require.NoError(t, err)
	prefetches.Store("sb-1", f1)
	require.Same(t, f1, prefetcherFor("sb-1"), "it waits for the VM: the restore is sent to it")

	// The restore of the sandbox is tried again: the prefetcher started since
	// is the one registered.
	dir := filepath.Dir(trace1)
	trace2 := filepath.Join(dir, "trace2")
	second := []byte(strings.ReplaceAll(listenProgram, "$TRACE", trace2))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cubeiaa-again"), second, 0o755))
	t.Setenv(EnvCubeIAABin, filepath.Join(dir, "cubeiaa-again"))
	f2, err := startMemoryPrefetcher(context.Background(), "sb-1", stream, t.TempDir())
	require.NoError(t, err)
	prefetches.Store("sb-1", f2)

	// The first leaves: the second stays.
	require.NoError(t, os.WriteFile(trace1+".gone", nil, 0o644))
	left(f1)
	require.Same(t, f2, prefetcherFor("sb-1"), "the prefetcher started for the sandbox since then is not dropped with it")

	// The second leaves by itself, as one that has served its VM does:
	// nothing is left to send a later restore of the sandbox to.
	require.NoError(t, os.WriteFile(trace2+".gone", nil, 0o644))
	left(f2)
	forgotten()
	require.Nil(t, prefetcherFor("sb-1"))

	// Registered only after it left, it is not handed out either.
	prefetches.Store("sb-1", f2)
	require.Nil(t, prefetcherFor("sb-1"))
	_, ok := prefetches.Load("sb-1")
	require.False(t, ok, "and it is forgotten")
}
