// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moby/sys/mountinfo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestPrepareStateDirLeavesDiskStateInPlace(t *testing.T) {
	if runMountNamespace(t) {
		return
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.MkdirAll(stateDir, 0o711))
	marker := filepath.Join(stateDir, "cubebox")
	require.NoError(t, os.WriteFile(marker, []byte("durable"), 0o600))

	require.NoError(t, prepareStateDir(stateDir, false))

	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "durable", string(data))
	info, err := lookupExactMount(stateDir)
	require.NoError(t, err)
	require.Nil(t, info)
	require.FileExists(t, filepath.Join(stateDir, stateBootIDFileName))
}

func TestPrepareStateDirMigratesTmpfs(t *testing.T) {
	if runMountNamespace(t) {
		return
	}
	parent := t.TempDir()
	stateDir := filepath.Join(parent, "state")
	require.NoError(t, os.MkdirAll(stateDir, 0o711))
	mountTestTmpfs(t, stateDir)

	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "cubebox"), []byte("box-state"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(stateDir, "nested"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "nested", "meta"), []byte("nested-state"), 0o640))
	require.NoError(t, os.Symlink("nested", filepath.Join(stateDir, "link")))
	require.NoError(t, unix.Mkfifo(filepath.Join(stateDir, "logpipe"), 0o600))

	// Sockets cannot be copied; skip them.
	listener, err := net.Listen("unix", filepath.Join(stateDir, "live.sock"))
	require.NoError(t, err)
	require.NoError(t, listener.Close())

	// Leftovers under the underlay and staging must be discarded, not merged.
	writeUnderStateDir(t, parent, "stale", "old")
	require.NoError(t, os.MkdirAll(filepath.Join(parent, stateMigrationStagingDir), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(parent, stateMigrationStagingDir, "junk"), []byte("junk"), 0o600))

	require.NoError(t, prepareStateDir(stateDir, false))

	info, err := lookupExactMount(stateDir)
	require.NoError(t, err)
	require.Nil(t, info)

	data, err := os.ReadFile(filepath.Join(stateDir, "cubebox"))
	require.NoError(t, err)
	require.Equal(t, "box-state", string(data))
	data, err = os.ReadFile(filepath.Join(stateDir, "nested", "meta"))
	require.NoError(t, err)
	require.Equal(t, "nested-state", string(data))

	target, err := os.Readlink(filepath.Join(stateDir, "link"))
	require.NoError(t, err)
	require.Equal(t, "nested", target)

	fifoInfo, err := os.Lstat(filepath.Join(stateDir, "logpipe"))
	require.NoError(t, err)
	require.NotZero(t, fifoInfo.Mode()&os.ModeNamedPipe)

	require.NoFileExists(t, filepath.Join(stateDir, "live.sock"))
	require.NoFileExists(t, filepath.Join(stateDir, "stale"))
	require.NoDirExists(t, filepath.Join(parent, stateMigrationStagingDir))
	require.FileExists(t, filepath.Join(stateDir, stateBootIDFileName))
}

func TestPrepareStateDirKeepsTmpfsWhenSubmountActive(t *testing.T) {
	if runMountNamespace(t) {
		return
	}
	parent := t.TempDir()
	stateDir := filepath.Join(parent, "state")
	require.NoError(t, os.MkdirAll(stateDir, 0o711))
	mountTestTmpfs(t, stateDir)

	child := filepath.Join(stateDir, "child")
	require.NoError(t, os.Mkdir(child, 0o755))
	mountTestTmpfs(t, child)

	marker := filepath.Join(stateDir, "cubebox")
	require.NoError(t, os.WriteFile(marker, []byte("still-tmpfs"), 0o600))

	require.NoError(t, prepareStateDir(stateDir, false))

	info, err := lookupExactMount(stateDir)
	require.NoError(t, err)
	require.NotNil(t, info)
	require.Equal(t, "tmpfs", info.FSType)
	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "still-tmpfs", string(data))
	mounted, err := mountinfo.Mounted(child)
	require.NoError(t, err)
	require.True(t, mounted)
}

func TestPrepareStateDirDetachesBusyTmpfs(t *testing.T) {
	if runMountNamespace(t) {
		return
	}
	parent := t.TempDir()
	stateDir := filepath.Join(parent, "state")
	require.NoError(t, os.MkdirAll(stateDir, 0o711))
	mountTestTmpfs(t, stateDir)
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "cubebox"), []byte("busy-state"), 0o600))

	// A cwd on the tmpfs makes unmount fail EBUSY and exercises MNT_DETACH.
	cmd := exec.Command("sleep", "30")
	cmd.Dir = stateDir
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	require.NoError(t, prepareStateDir(stateDir, false))

	info, err := lookupExactMount(stateDir)
	require.NoError(t, err)
	require.Nil(t, info)
	data, err := os.ReadFile(filepath.Join(stateDir, "cubebox"))
	require.NoError(t, err)
	require.Equal(t, "busy-state", string(data))
}

func TestPrepareStateDirUnmountsStackedTmpfs(t *testing.T) {
	if runMountNamespace(t) {
		return
	}
	parent := t.TempDir()
	stateDir := filepath.Join(parent, "state")
	require.NoError(t, os.MkdirAll(stateDir, 0o711))
	mountTestTmpfs(t, stateDir)
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "cubebox"), []byte("lower"), 0o600))
	mountTestTmpfs(t, stateDir)
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "cubebox"), []byte("visible"), 0o600))

	require.NoError(t, prepareStateDir(stateDir, false))

	info, err := lookupExactMount(stateDir)
	require.NoError(t, err)
	require.Nil(t, info)
	// The visible layer is authoritative; anything below it was hidden state.
	data, err := os.ReadFile(filepath.Join(stateDir, "cubebox"))
	require.NoError(t, err)
	require.Equal(t, "visible", string(data))
}

func TestSyncStateBootIDClearsRebootBundlesOnly(t *testing.T) {
	dir := t.TempDir()
	bootIDFile := filepath.Join(t.TempDir(), "boot_id")
	oldBootIDPath := systemBootIDPath
	systemBootIDPath = bootIDFile
	t.Cleanup(func() { systemBootIDPath = oldBootIDPath })

	taskRoot := filepath.Join(dir, containerdTaskParentDirs[0], "default")
	require.NoError(t, os.MkdirAll(filepath.Join(taskRoot, "sandbox-a"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(taskRoot, "sandbox-b"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(taskRoot, "sandbox-a", "bootstrap.json"), []byte("{}"), 0o600))
	secondRoot := filepath.Join(dir, containerdTaskParentDirs[1], "default", "task-a")
	require.NoError(t, os.MkdirAll(secondRoot, 0o755))

	require.NoError(t, os.WriteFile(bootIDFile, []byte("boot-1\n"), 0o600))
	require.NoError(t, syncStateBootID(dir))
	require.DirExists(t, filepath.Join(taskRoot, "sandbox-a"))
	require.FileExists(t, filepath.Join(dir, stateBootIDFileName))

	// Same boot (cubelet process restart): live shims must survive.
	require.NoError(t, syncStateBootID(dir))
	require.DirExists(t, filepath.Join(taskRoot, "sandbox-a"))
	require.DirExists(t, secondRoot)

	// A new boot means every shim is gone; only the task roots remain.
	require.NoError(t, os.WriteFile(bootIDFile, []byte("boot-2\n"), 0o600))
	require.NoError(t, syncStateBootID(dir))
	assert.NoDirExists(t, filepath.Join(taskRoot, "sandbox-a"))
	assert.NoDirExists(t, filepath.Join(taskRoot, "sandbox-b"))
	assert.NoDirExists(t, secondRoot)
	assert.DirExists(t, filepath.Join(dir, containerdTaskParentDirs[0]))
	assert.DirExists(t, filepath.Join(dir, containerdTaskParentDirs[1]))

	data, err := os.ReadFile(filepath.Join(dir, stateBootIDFileName))
	require.NoError(t, err)
	require.Equal(t, "boot-2\n", string(data))
}

func TestSyncStateBootIDKeepsMountedBundles(t *testing.T) {
	if runMountNamespace(t) {
		return
	}
	dir := t.TempDir()
	bootIDFile := filepath.Join(t.TempDir(), "boot_id")
	oldBootIDPath := systemBootIDPath
	systemBootIDPath = bootIDFile
	t.Cleanup(func() { systemBootIDPath = oldBootIDPath })

	bundle := filepath.Join(dir, containerdTaskParentDirs[0], "default", "sandbox-a")
	require.NoError(t, os.MkdirAll(bundle, 0o755))
	mountTestTmpfs(t, bundle)
	require.NoError(t, os.WriteFile(bootIDFile, []byte("boot-1\n"), 0o600))
	require.NoError(t, syncStateBootID(dir))
	require.NoError(t, os.WriteFile(bootIDFile, []byte("boot-2\n"), 0o600))
	require.NoError(t, syncStateBootID(dir))

	require.DirExists(t, bundle)
	mounted, err := mountinfo.Mounted(bundle)
	require.NoError(t, err)
	require.True(t, mounted)
}

func TestLookupExactMountResolvesSymlinkParent(t *testing.T) {
	dir := t.TempDir()
	alias := filepath.Join(dir, "root-alias")
	require.NoError(t, os.Symlink("/", alias))
	// /proc is an existing Linux mount, so this needs no mount privileges.
	want, err := lookupExactMount("/proc")
	require.NoError(t, err)
	require.NotNil(t, want)
	got, err := lookupExactMount(filepath.Join(alias, "proc"))
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, want.ID, got.ID)
	require.Equal(t, "/proc", got.Mountpoint)
	t.Chdir(dir)
	relative, err := lookupExactMount("root-alias/proc")
	require.NoError(t, err)
	require.Equal(t, want.ID, relative.ID)
}

func TestLookupExactMountRejectsBrokenSymlink(t *testing.T) {
	dir := t.TempDir()
	alias := filepath.Join(dir, "broken")
	require.NoError(t, os.Symlink(filepath.Join(dir, "missing"), alias))
	_, err := lookupExactMount(alias)
	require.Error(t, err)
}

func TestPathFDMountIDMatchesVisibleRoot(t *testing.T) {
	id, err := mountIDFromPathFD("/")
	require.NoError(t, err)
	info, err := lookupExactMount("/")
	require.NoError(t, err)
	require.NotNil(t, info)
	require.Equal(t, uint64(info.ID), id)
}

func TestVisibleMountIDReportsBothLookupFailures(t *testing.T) {
	_, err := visibleMountID(filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "statx")
	require.Contains(t, err.Error(), "fdinfo")
	require.ErrorIs(t, err, unix.ENOENT)
}

func kernelMountID(t *testing.T, path string) uint64 {
	t.Helper()
	var st unix.Statx_t
	require.NoError(t, unix.Statx(unix.AT_FDCWD, path, 0, unix.STATX_MNT_ID, &st))
	require.NotZero(t, st.Mask&unix.STATX_MNT_ID)
	return st.Mnt_id
}

// coveredMountPath hides old child mounts behind an overmounted ancestor.
func coveredMountPath(t *testing.T, layers int, shared bool) string {
	t.Helper()
	parent := t.TempDir()
	require.NoError(t, unix.Mount("none", parent, "tmpfs", 0, "size=64m"))
	t.Cleanup(func() { _ = unix.Unmount(parent, unix.MNT_DETACH) })
	child := filepath.Join(parent, "state")
	require.NoError(t, os.Mkdir(child, 0o700))
	for i := 0; i < layers; i++ {
		require.NoError(t, unix.Mount("none", child, "tmpfs", 0, "size=16m"))
	}
	if shared {
		require.NoError(t, unix.Mount("", child, "", unix.MS_SHARED, ""))
	}
	require.NoError(t, unix.Mount("none", parent, "tmpfs", 0, "size=64m"))
	t.Cleanup(func() { _ = unix.Unmount(parent, unix.MNT_DETACH) })
	require.NoError(t, os.Mkdir(child, 0o700))
	entries, err := mountinfo.GetMounts(func(info *mountinfo.Info) (bool, bool) { return info.Mountpoint != child, false })
	require.NoError(t, err)
	require.Len(t, entries, layers)
	for _, entry := range entries {
		require.NotEqual(t, uint64(entry.ID), kernelMountID(t, child))
	}
	return child
}

func mountTestTmpfs(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, unix.Mount("none", path, "tmpfs", 0, "size=64m"))
	t.Cleanup(func() { _ = unix.Unmount(path, unix.MNT_DETACH) })
}

// writeUnderStateDir writes to the directory hidden under the tmpfs.
func writeUnderStateDir(t *testing.T, parent, name, content string) {
	t.Helper()
	bindDir := t.TempDir()
	require.NoError(t, unix.Mount(parent, bindDir, "", unix.MS_BIND, ""))
	t.Cleanup(func() { _ = unix.Unmount(bindDir, unix.MNT_DETACH) })
	require.NoError(t, os.WriteFile(filepath.Join(bindDir, "state", name), []byte(content), 0o600))
}

// Keep all mount changes in a child namespace with one-way propagation.
func runMountNamespace(t *testing.T) bool {
	t.Helper()
	if os.Getenv("CUBELET_TEST_MOUNT_CHILD") == "1" {
		return false
	}
	if os.Getenv("CUBELET_REQUIRE_MOUNT_TESTS") != "1" {
		t.Skip("set CUBELET_REQUIRE_MOUNT_TESTS=1 for isolated Linux mount regression")
	}
	cmd := exec.Command("unshare", "--mount", "--propagation", "slave", os.Args[0], "-test.run=^"+strings.Split(t.Name(), "/")[0]+"$", "-test.v")
	cmd.Env = append(os.Environ(), "CUBELET_TEST_MOUNT_CHILD=1")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	t.Logf("%s", output)
	return true
}
