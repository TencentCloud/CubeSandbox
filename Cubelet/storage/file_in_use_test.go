// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func diskFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "disk")
	require.NoError(t, os.WriteFile(path, make([]byte, 4096), 0o600))
	return path
}

func requireInUse(t *testing.T, path string, want bool) {
	t.Helper()
	inUse, err := fileInUse(path)
	require.NoError(t, err)
	require.Equal(t, want, inUse)
}

// requireMappedInUse checks that a mapping keeps path in use until unmapped.
func requireMappedInUse(t *testing.T, flag, prot, mapFlag int) {
	t.Helper()
	path := diskFile(t)
	var fs unix.Statfs_t
	require.NoError(t, unix.Statfs(path, &fs))
	if fs.Type == unix.OVERLAYFS_SUPER_MAGIC {
		t.Skip("overlayfs maps the file underneath, which the lease does not see")
	}
	f, err := os.OpenFile(path, flag, 0)
	require.NoError(t, err)
	mem, err := unix.Mmap(int(f.Fd()), 0, 4096, prot, mapFlag)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	requireInUse(t, path, true)
	require.NoError(t, unix.Munmap(mem))
	requireInUse(t, path, false)
}

func TestFileInUse(t *testing.T) {
	t.Run("nobody has it open", func(t *testing.T) {
		requireInUse(t, diskFile(t), false)
	})
	for name, flag := range map[string]int{"open read-only": os.O_RDONLY, "open read-write": os.O_RDWR} {
		t.Run(name, func(t *testing.T) {
			path := diskFile(t)
			f, err := os.OpenFile(path, flag, 0)
			require.NoError(t, err)
			requireInUse(t, path, true)
			require.NoError(t, f.Close())
			requireInUse(t, path, false)
		})
	}
	t.Run("mapped shared writable, descriptor closed", func(t *testing.T) {
		requireMappedInUse(t, os.O_RDWR, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	})
	t.Run("mapped private writable, descriptor closed", func(t *testing.T) {
		requireMappedInUse(t, os.O_RDWR, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE)
	})
	t.Run("mapped read-only, descriptor closed", func(t *testing.T) {
		requireMappedInUse(t, os.O_RDONLY, unix.PROT_READ, unix.MAP_SHARED)
	})
	t.Run("open by another process", func(t *testing.T) {
		path := diskFile(t)
		f, err := os.Open(path)
		require.NoError(t, err)
		cmd := exec.Command("sleep", "60")
		cmd.Stdin = f
		require.NoError(t, cmd.Start())
		require.NoError(t, f.Close())
		requireInUse(t, path, true)
		require.NoError(t, cmd.Process.Kill())
		_ = cmd.Wait()
		requireInUse(t, path, false)
	})
}

// A file that cannot be checked is an error, not "free", and a missing one
// can be told apart from that.
func TestFileInUseErrors(t *testing.T) {
	_, err := fileInUse(t.TempDir()) // a directory takes no lease
	require.ErrorIs(t, err, syscall.EINVAL)

	_, err = fileInUse(filepath.Join(t.TempDir(), "missing"))
	require.ErrorIs(t, err, os.ErrNotExist)
}
