// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/moby/sys/mountinfo"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

type fakeHostDirMount struct {
	path   string
	layers int // mounts stacked on path; each successful unmount removes one
}

// withFakeHostDirMounts replaces the mountinfo listing and umount2 used by
// detachHostDirMounts. Mountpoints exist only in the fake table, so lstat on
// them is never what drives the unmount, as with a deleted FUSE bind source.
func withFakeHostDirMounts(t *testing.T, mounts []*fakeHostDirMount, unmountErr map[string]error) *[]string {
	t.Helper()
	oldList, oldUnmount := listHostDirMounts, unmountHostDir
	t.Cleanup(func() { listHostDirMounts, unmountHostDir = oldList, oldUnmount })

	var calls []string
	listHostDirMounts = func(filter mountinfo.FilterFunc) ([]*mountinfo.Info, error) {
		var out []*mountinfo.Info
		for _, m := range mounts {
			for i := 0; i < m.layers; i++ {
				info := &mountinfo.Info{Mountpoint: m.path}
				if skip, _ := filter(info); !skip {
					out = append(out, info)
				}
			}
		}
		return out, nil
	}
	unmountHostDir = func(target string, flags int) error {
		require.Equal(t, unix.MNT_DETACH, flags)
		calls = append(calls, target)
		if err, ok := unmountErr[target]; ok {
			return err
		}
		for _, m := range mounts {
			if m.path == target && m.layers > 0 {
				m.layers--
				return nil
			}
		}
		return unix.EINVAL
	}
	return &calls
}

func newHostDirCleanupStorage(t *testing.T) *local {
	t.Helper()
	oldHostDirBasePath := hostDirBasePath
	resolved, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	hostDirBasePath = resolved
	t.Cleanup(func() { hostDirBasePath = oldHostDirBasePath })
	return &local{}
}

func hostDirCleanupInfo(sandboxID string) *StorageInfo {
	return &StorageInfo{
		SandboxID: sandboxID,
		HostDirBackendInfos: map[string]*HostDirBackendInfo{
			"volume/hostdir-0": {VolumeName: "volume"},
		},
	}
}

func TestCleanupHostDirVolumesDetachesMountWhoseMountpointCannotBeStated(t *testing.T) {
	s := newHostDirCleanupStorage(t)
	sandboxDir := filepath.Join(hostDirBasePath, "stale-sb")
	require.NoError(t, os.MkdirAll(filepath.Join(sandboxDir, "rw"), 0o755))
	// The bind target is listed in mountinfo but absent on disk: lstat fails
	// with ENOENT, as it does on a bind whose FUSE source was deleted.
	stale := filepath.Join(sandboxDir, "rw", "hostdir-0")
	calls := withFakeHostDirMounts(t, []*fakeHostDirMount{{path: stale, layers: 1}}, nil)

	require.NoError(t, s.cleanupHostDirVolumes(context.Background(), hostDirCleanupInfo("stale-sb")))
	require.Equal(t, []string{stale, stale}, *calls, "unmount until EINVAL")
	require.NoDirExists(t, sandboxDir)
}

func TestCleanupHostDirVolumesDetachesStackedMountsDeepestFirst(t *testing.T) {
	s := newHostDirCleanupStorage(t)
	sandboxDir := filepath.Join(hostDirBasePath, "stacked-sb")
	rw := filepath.Join(sandboxDir, "rw")
	nested := filepath.Join(rw, "hostdir-0", "sub")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	calls := withFakeHostDirMounts(t, []*fakeHostDirMount{
		{path: rw, layers: 1},
		{path: nested, layers: 2},
		{path: hostDirBasePath + "/stacked-sb-sibling", layers: 1},
	}, nil)

	require.NoError(t, s.cleanupHostDirVolumes(context.Background(), hostDirCleanupInfo("stacked-sb")))
	require.Equal(t, []string{nested, nested, nested, rw, rw}, *calls)
	require.NoDirExists(t, sandboxDir)
}

func TestCleanupHostDirVolumesKeepsSandboxDirWhenDetachFails(t *testing.T) {
	s := newHostDirCleanupStorage(t)
	sandboxDir := filepath.Join(hostDirBasePath, "busy-sb")
	target := filepath.Join(sandboxDir, "rw", "hostdir-0")
	require.NoError(t, os.MkdirAll(target, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(target, "data"), []byte("keep"), 0o644))
	withFakeHostDirMounts(t, []*fakeHostDirMount{{path: target, layers: 1}},
		map[string]error{target: unix.EPERM})

	err := s.cleanupHostDirVolumes(context.Background(), hostDirCleanupInfo("busy-sb"))
	require.ErrorIs(t, err, unix.EPERM)
	require.FileExists(t, filepath.Join(target, "data"), "cleanup must not remove anything after a failed unmount")
}

func TestCleanupHostDirVolumesUnmountsRealBindAndKeepsSource(t *testing.T) {
	requireRoot(t)
	s := newHostDirCleanupStorage(t)
	source := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "data"), []byte("keep"), 0o644))
	target := filepath.Join(hostDirBasePath, "bind-sb", "rw", "hostdir-0")
	require.NoError(t, os.MkdirAll(target, 0o755))
	require.NoError(t, unix.Mount(source, target, "", unix.MS_BIND, ""))
	t.Cleanup(func() { _ = unix.Unmount(target, unix.MNT_DETACH) })

	require.NoError(t, s.cleanupHostDirVolumes(context.Background(), hostDirCleanupInfo("bind-sb")))
	require.NoDirExists(t, filepath.Join(hostDirBasePath, "bind-sb"))
	require.FileExists(t, filepath.Join(source, "data"))
}

func TestCleanupHostDirVolumesRefusesNonDirectoryEntry(t *testing.T) {
	s := newHostDirCleanupStorage(t)
	sandboxDir := filepath.Join(hostDirBasePath, "file-sb")
	userFile := filepath.Join(sandboxDir, "rw", "hostdir-0", "user-data.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(userFile), 0o755))
	require.NoError(t, os.WriteFile(userFile, []byte("precious"), 0o644))

	err := s.cleanupHostDirVolumes(context.Background(), hostDirCleanupInfo("file-sb"))
	require.Error(t, err)
	require.ErrorContains(t, err, "unexpected non-directory entry")
	require.FileExists(t, userFile)
	require.DirExists(t, sandboxDir)
}

func TestCleanupHostDirVolumesRefusesSymlinkInsideStagingTree(t *testing.T) {
	s := newHostDirCleanupStorage(t)
	secret := t.TempDir()
	secretFile := filepath.Join(secret, "keep.txt")
	require.NoError(t, os.WriteFile(secretFile, []byte("keep"), 0o644))

	sandboxDir := filepath.Join(hostDirBasePath, "link-sb")
	link := filepath.Join(sandboxDir, "rw", "escaped")
	require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
	require.NoError(t, os.Symlink(secret, link))

	err := s.cleanupHostDirVolumes(context.Background(), hostDirCleanupInfo("link-sb"))
	require.Error(t, err)
	require.ErrorContains(t, err, "unexpected non-directory entry")
	require.FileExists(t, secretFile)
	_, statErr := os.Lstat(link)
	require.NoError(t, statErr)
}

func TestCleanupHostDirVolumesRefusesWhenMountRemainsAfterDetach(t *testing.T) {
	s := newHostDirCleanupStorage(t)
	sandboxDir := filepath.Join(hostDirBasePath, "remain-sb")
	target := filepath.Join(sandboxDir, "rw", "hostdir-0")
	child := filepath.Join(target, "nested")
	require.NoError(t, os.MkdirAll(child, 0o755))

	oldList, oldUnmount := listHostDirMounts, unmountHostDir
	t.Cleanup(func() { listHostDirMounts, unmountHostDir = oldList, oldUnmount })
	listHostDirMounts = func(filter mountinfo.FilterFunc) ([]*mountinfo.Info, error) {
		info := &mountinfo.Info{Mountpoint: target}
		if skip, _ := filter(info); skip {
			return nil, nil
		}
		return []*mountinfo.Info{info}, nil
	}
	unmountHostDir = func(path string, flags int) error {
		require.Equal(t, unix.MNT_DETACH, flags)
		require.Equal(t, target, path)
		return unix.EINVAL
	}

	err := s.cleanupHostDirVolumes(context.Background(), hostDirCleanupInfo("remain-sb"))
	require.Error(t, err)
	require.ErrorContains(t, err, "mounts remain")
	require.DirExists(t, child)
}

func TestCleanupHostDirVolumesRefusesNonDirectorySandboxLeaf(t *testing.T) {
	s := newHostDirCleanupStorage(t)
	sandboxFile := filepath.Join(hostDirBasePath, "file-leaf-sb")
	require.NoError(t, os.WriteFile(sandboxFile, []byte("keep"), 0o644))

	err := s.cleanupHostDirVolumes(context.Background(), hostDirCleanupInfo("file-leaf-sb"))
	require.Error(t, err)
	require.ErrorContains(t, err, "refusing to remove non-directory")
	require.FileExists(t, sandboxFile)
}

func TestCleanupHostDirVolumesRejectsUnsafeSandboxID(t *testing.T) {
	s := newHostDirCleanupStorage(t)
	sibling := filepath.Join(hostDirBasePath, "sibling-sb")
	require.NoError(t, os.MkdirAll(sibling, 0o755))

	for _, id := range []string{".", "..", "a/b"} {
		err := s.cleanupHostDirVolumes(context.Background(), hostDirCleanupInfo(id))
		require.Error(t, err, id)
		require.ErrorContains(t, err, "invalid id")
	}
	require.DirExists(t, hostDirBasePath)
	require.DirExists(t, sibling)
}

func TestCleanupHostDirVolumesUnmountsStackedBindsAndIsIdempotent(t *testing.T) {
	requireRoot(t)
	s := newHostDirCleanupStorage(t)
	source := t.TempDir()
	srcFile := filepath.Join(source, "data")
	require.NoError(t, os.WriteFile(srcFile, []byte("keep"), 0o644))
	target := filepath.Join(hostDirBasePath, "stack-sb", "rw", "hostdir-0")
	require.NoError(t, os.MkdirAll(target, 0o755))
	require.NoError(t, unix.Mount(source, target, "", unix.MS_BIND, ""))
	require.NoError(t, unix.Mount(source, target, "", unix.MS_BIND, ""))
	t.Cleanup(func() {
		_ = unix.Unmount(target, unix.MNT_DETACH)
		_ = unix.Unmount(target, unix.MNT_DETACH)
	})

	info := hostDirCleanupInfo("stack-sb")
	require.NoError(t, s.cleanupHostDirVolumes(context.Background(), info))
	require.NoDirExists(t, filepath.Join(hostDirBasePath, "stack-sb"))
	require.FileExists(t, srcFile)
	require.NoError(t, s.cleanupHostDirVolumes(context.Background(), info))
}

// TestRemoveEmptyHostDirTreePreservesFilesBehindActiveMount verifies that
// removeEmptyHostDirTree aborts on the first non-directory entry and leaves
// files behind a live bind mount intact. Empty-directory-only mounts are
// prevented upstream by detachHostDirMounts and ensureNoHostDirMounts.
func TestRemoveEmptyHostDirTreePreservesFilesBehindActiveMount(t *testing.T) {
	requireRoot(t)
	source := t.TempDir()
	srcFile := filepath.Join(source, "keep.txt")
	require.NoError(t, os.WriteFile(srcFile, []byte("keep"), 0o644))

	sandboxDir := filepath.Join(t.TempDir(), "sb-active")
	bindDest := filepath.Join(sandboxDir, "rw", "vol")
	require.NoError(t, os.MkdirAll(bindDest, 0o755))
	require.NoError(t, unix.Mount(source, bindDest, "", unix.MS_BIND, ""))
	t.Cleanup(func() { _ = unix.Unmount(bindDest, unix.MNT_DETACH) })

	err := removeEmptyHostDirTree(sandboxDir)
	require.Error(t, err)
	require.ErrorContains(t, err, "unexpected non-directory entry")
	require.FileExists(t, srcFile)
	require.DirExists(t, bindDest)
}
