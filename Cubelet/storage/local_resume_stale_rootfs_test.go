// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

//go:build cgo

package storage

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubecow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
)

// These tests run against the real cubecow reflink engine rather than a fake
// listing: the bug in #1847 lives in how that backend answers for an existing
// snapshot. Most use copy_file_range clones, so any local filesystem works;
// the xfs backend itself always runs the engine in FICLONE mode, which keeps
// names in memory and behaves differently once a file is removed behind its
// back. The test for that needs a FICLONE-capable TMPDIR (xfs with reflink)
// and is skipped elsewhere, which includes CI; run it by hand with TMPDIR on
// such a mount:
//
//	TMPDIR=/mnt/xfs-reflink go test ./storage/ -run RederivesRemovedRootfsOnFiclone -v

var pauseRootfsData = []byte("rootfs saved by pause")

func newReflinkTestEngine(t *testing.T) *cubecow.Engine {
	t.Helper()
	method := cowCloneCFR
	engine, err := initReflinkTestEngine(t, &method)
	require.NoError(t, err)
	return engine
}

// initReflinkTestEngine starts the engine on a temp dir; a nil method is the
// engine's default, FICLONE.
func initReflinkTestEngine(t *testing.T, method *string) (*cubecow.Engine, error) {
	t.Helper()
	root := t.TempDir()
	level := "warn"
	cfg := &Config{}
	cfg.Cow.Log.Level = &level
	payload, err := cfg.buildCowInitJSON(CowBackendConfig{
		Kind:    cowBackendReflink,
		Reflink: CowReflinkBackendConfig{RootDir: &root, CloneMethod: method},
	})
	require.NoError(t, err)
	engine, err := cubecow.InitWithoutLoggingFromJSON(string(payload))
	if err != nil {
		return nil, err
	}
	t.Cleanup(engine.Close)
	return engine, nil
}

// seedFailedResume builds the on-disk state #1847 reports: a READY pause
// snapshot rootfs, plus the sb-<id>-rootfs-gen0 a failed resume derived from
// it and wrote into.
func seedFailedResume(t *testing.T, engine *cubecow.Engine) (pausePath, gen0Path string) {
	t.Helper()
	buildRootfs := "tpl-tpl1847-build-rootfs"
	devPath, err := engine.CreateVolume(buildRootfs, 1<<20)
	require.NoError(t, err)
	writeAt0(t, devPath, pauseRootfsData)
	pausePath, err = engine.CreateSnapshotFromVolume(buildRootfs, cowTemplateRootfsName(staleResumeTemplateID), true)
	require.NoError(t, err)

	gen0, err := newCowVolumeManager(engine).CreateSandboxRootfsFromTemplate(
		context.Background(), staleResumeSandboxID, staleResumeTemplateID, 0, 0)
	require.NoError(t, err)
	writeAt0(t, gen0.FilePath, staleRootfsData)
	return pausePath, gen0.FilePath
}

func writeAt0(t *testing.T, path string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteAt(data, 0)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func requirePrefix(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(got, want), "%s starts with %q, want %q", path, got[:min(len(got), len(want))], want)
}

func TestResumeRetryReplacesStaleRootfsOnReflink(t *testing.T) {
	engine := newReflinkTestEngine(t)
	pausePath, gen0Path := seedFailedResume(t, engine)
	l := &local{cowManager: newCowVolumeManager(engine)}

	volume, err := l.allocateSnapshotRootfs(context.Background(), resumeCreateContext(true),
		staleResumeSandboxID, staleResumeTemplateID, 0, noVolumes())
	require.NoError(t, err)
	require.Equal(t, SandboxRootfsName(staleResumeSandboxID, 0), volume.VolumeName)
	require.Equal(t, gen0Path, volume.FilePath)
	// The resumed rootfs is a fresh copy of the pause snapshot, not the
	// failed attempt's writes, and the pause snapshot itself is intact.
	requirePrefix(t, volume.FilePath, pauseRootfsData)
	requirePrefix(t, pausePath, pauseRootfsData)
}

func TestResumeRetryKeepsExistingRootfsWhenNotProvablyStale(t *testing.T) {
	gen0 := SandboxRootfsName(staleResumeSandboxID, 0)
	cases := []struct {
		name string
		opts *workflow.CreateContext
		// result is the create's volumes so far; nil means none were derived.
		result *StorageInfo
		// noResult passes a nil result instead.
		noResult bool
		// holdOpen keeps gen0 open for the call, as the VM of a failed
		// resume does when it outlives its rollback.
		holdOpen bool
		// wantErr is part of the error that says why gen0 was kept.
		wantErr string
	}{
		{
			name:     "still open by a process",
			opts:     resumeCreateContext(true),
			holdOpen: true,
			wantErr:  "still open or mapped on this node",
		},
		{
			// No local PAUSED row: nothing has proved the old runtime is gone.
			name: "no paused row",
			opts: resumeCreateContext(false),
		},
		{
			// A second Default emptyDir volume of the same create collides with
			// the rootfs this create derived a moment ago.
			name: "derived by this create",
			opts: resumeCreateContext(true),
			result: &StorageInfo{Volumes: map[string]*BackendFileInfo{
				"cube_rootfs_rw": {Name: "cube_rootfs_rw", VolumeName: gen0},
			}},
		},
		{
			// Without the create's volumes it cannot tell whether it derived
			// gen0 itself.
			name:     "no create result",
			opts:     resumeCreateContext(true),
			noResult: true,
		},
		{
			name: "not a pause resume",
			opts: func() *workflow.CreateContext {
				opts := resumeCreateContext(true)
				delete(opts.ReqInfo.Annotations, constants.MasterAnnotationPauseSnapshotID)
				return opts
			}(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine := newReflinkTestEngine(t)
			pausePath, gen0Path := seedFailedResume(t, engine)
			l := &local{cowManager: newCowVolumeManager(engine)}
			if tc.holdOpen {
				f, err := os.Open(gen0Path)
				require.NoError(t, err)
				t.Cleanup(func() { _ = f.Close() })
			}

			result := tc.result
			if result == nil && !tc.noResult {
				result = noVolumes()
			}

			_, err := l.allocateSnapshotRootfs(context.Background(), tc.opts,
				staleResumeSandboxID, staleResumeTemplateID, 0, result)
			require.ErrorIs(t, err, ErrCowObjectAlreadyExists)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			}
			requirePrefix(t, gen0Path, staleRootfsData)
			requirePrefix(t, pausePath, pauseRootfsData)
		})
	}
}

// While the failed attempt's VM still has gen0 open, the retry keeps it with
// its writes; once that VM is gone, the next retry replaces it.
func TestResumeRetryKeepsRootfsWhileOpenOnReflink(t *testing.T) {
	engine := newReflinkTestEngine(t)
	pausePath, gen0Path := seedFailedResume(t, engine)
	l := &local{cowManager: newCowVolumeManager(engine)}
	vm, err := os.OpenFile(gen0Path, os.O_RDWR, 0)
	require.NoError(t, err)

	_, err = l.allocateSnapshotRootfs(context.Background(), resumeCreateContext(true),
		staleResumeSandboxID, staleResumeTemplateID, 0, noVolumes())
	require.ErrorIs(t, err, ErrCowObjectAlreadyExists)
	require.ErrorContains(t, err, "still open or mapped")
	requirePrefix(t, gen0Path, staleRootfsData)
	requirePrefix(t, pausePath, pauseRootfsData)

	require.NoError(t, vm.Close())
	volume, err := l.allocateSnapshotRootfs(context.Background(), resumeCreateContext(true),
		staleResumeSandboxID, staleResumeTemplateID, 0, noVolumes())
	require.NoError(t, err)
	requirePrefix(t, volume.FilePath, pauseRootfsData)
}

// On FICLONE the engine keeps gen0's name in memory after the file is removed
// behind its back (by hand, say), so a derive collides even though
// the file is gone. The retry deletes the name and derives a fresh gen0.
func TestResumeRetryRederivesRemovedRootfsOnFiclone(t *testing.T) {
	engine, err := initReflinkTestEngine(t, nil)
	if err != nil && strings.Contains(err.Error(), "does not support Ficlone clones") {
		t.Skipf("no FICLONE support under TMPDIR (point it at an xfs reflink mount to run this): %v", err)
	}
	require.NoError(t, err)
	pausePath, gen0Path := seedFailedResume(t, engine)
	require.NoError(t, os.Remove(gen0Path))
	l := &local{cowManager: newCowVolumeManager(engine)}

	volume, err := l.allocateSnapshotRootfs(context.Background(), resumeCreateContext(true),
		staleResumeSandboxID, staleResumeTemplateID, 0, noVolumes())
	require.NoError(t, err)
	require.Equal(t, gen0Path, volume.FilePath)
	requirePrefix(t, volume.FilePath, pauseRootfsData)
	requirePrefix(t, pausePath, pauseRootfsData)
}

// Regression: cubecow's reflink engine rejects ResizeVolume on snapshots.
// When a sandbox requests a larger rootfs than the template snapshot, XfsCow
// must derive a writable volume, resize it, allow snapshotting it, survive
// parent deletion, and support secondary scale-up from that snapshot.
func TestCreateSandboxRootfsFromTemplateResizesOnReflink(t *testing.T) {
	ctx := context.Background()
	engine := newReflinkTestEngine(t)
	mgr := newCowVolumeManager(engine)

	buildRootfs := "tpl-resize1-build-rootfs"
	buildPath, err := engine.CreateVolume(buildRootfs, 1<<20)
	require.NoError(t, err)
	writeAt0(t, buildPath, pauseRootfsData)
	_, err = mgr.CommitTemplateRootfs(ctx, buildRootfs, "resize1")
	require.NoError(t, err)

	// Grow 1 MiB template snapshot -> 2 MiB sandbox rootfs.
	vol, err := mgr.CreateSandboxRootfsFromTemplate(ctx, "sb-grow-1", "resize1", 0, 2<<20)
	require.NoError(t, err)
	require.Equal(t, cowKindVolume, vol.Kind)
	stat, err := os.Stat(vol.FilePath)
	require.NoError(t, err)
	require.Equal(t, int64(2<<20), stat.Size())
	requirePrefix(t, vol.FilePath, pauseRootfsData)

	// Retrying the same resized create is idempotent and reuses the existing volume.
	volRetry, err := mgr.CreateSandboxRootfsFromTemplate(ctx, "sb-grow-1", "resize1", 0, 2<<20)
	require.NoError(t, err)
	require.Equal(t, vol.VolumeName, volRetry.VolumeName)
	require.Equal(t, vol.FilePath, volRetry.FilePath)
	require.Equal(t, cowKindVolume, volRetry.Kind)
	require.True(t, volRetry.Resized)
	statRetry, err := os.Stat(volRetry.FilePath)
	require.NoError(t, err)
	require.Equal(t, int64(2<<20), statRetry.Size())
	requirePrefix(t, volRetry.FilePath, pauseRootfsData)

	// Snapshot the resized sandbox, then delete the sandbox volume while the
	// snapshot remains live.
	snap, err := mgr.CommitTemplateRootfs(ctx, vol.VolumeName, "snap-2m")
	require.NoError(t, err)
	snapStat, err := os.Stat(snap.FilePath)
	require.NoError(t, err)
	require.Equal(t, int64(2<<20), snapStat.Size())
	require.NoError(t, mgr.DeleteByKind(ctx, vol.VolumeName, vol.Kind))

	// Secondary scale-up: 2 MiB snapshot -> 4 MiB child sandbox rootfs.
	vol2, err := mgr.CreateSandboxRootfsFromTemplate(ctx, "sb-grow-2", "snap-2m", 0, 4<<20)
	require.NoError(t, err)
	require.Equal(t, cowKindVolume, vol2.Kind)
	stat2, err := os.Stat(vol2.FilePath)
	require.NoError(t, err)
	require.Equal(t, int64(4<<20), stat2.Size())
	requirePrefix(t, vol2.FilePath, pauseRootfsData)

	// Same-size derive from the 2 MiB snapshot still works.
	volSame, err := mgr.CreateSandboxRootfsFromTemplate(ctx, "sb-same-2m", "snap-2m", 0, 2<<20)
	require.NoError(t, err)
	statSame, err := os.Stat(volSame.FilePath)
	require.NoError(t, err)
	require.Equal(t, int64(2<<20), statSame.Size())
	requirePrefix(t, volSame.FilePath, pauseRootfsData)
}
