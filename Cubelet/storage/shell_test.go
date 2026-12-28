// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
)

// Keep every test that calls requireRoot matched by cubelet-mount-test's -run
// pattern. Tests such as the reflink probe may still apply their own CI skip.
func requireRoot(t *testing.T) {
	utils.SkipUnlessRootWithSysAdmin(t)
}

func TestNewExt4BaseRaw(t *testing.T) {
	requireRoot(t)
	testDir := t.TempDir()

	filePath := filepath.Join(testDir, "base.raw")
	if err := newExt4BaseRaw(filePath, defaultDiskUUID, 512000); err != nil {
		t.Fatal(err)
	}
}

func TestNewExt4RawByCopy(t *testing.T) {
	requireRoot(t)
	testDir := t.TempDir()

	fmt.Println(testDir)

	baseFile := filepath.Join(testDir, "base.raw")
	if err := newExt4BaseRaw(baseFile, defaultDiskUUID, 512000); err != nil {
		t.Fatal(err)
	}

	var err error

	targetFile := filepath.Join(testDir, "target.raw")
	err = newExt4RawByCopy(baseFile, targetFile, 0)
	assert.NoErrorf(t, err, "copy with size 0")

	targetFile = filepath.Join(testDir, "target2.raw")
	err = newExt4RawByCopy(baseFile, targetFile, 1024000)
	assert.NoErrorf(t, err, "copy with size 1024000")

	targetFile = filepath.Join(testDir, "target3.raw")
	err = newExt4RawByCopy(baseFile, targetFile, 128000)
	assert.NoErrorf(t, err, "copy with size 128000")
}

func TestNewExt4RawByReflinkCopy(t *testing.T) {
	utils.SkipCI(t)
	requireRoot(t)

	testDir := t.TempDir()

	fmt.Println(testDir)

	baseFile := filepath.Join(testDir, "base.raw")
	if err := newExt4BaseRaw(baseFile, defaultDiskUUID, 512000); err != nil {
		t.Fatal(err)
	}

	var err error

	targetFile := filepath.Join(testDir, "target.raw")
	err = newExt4RawByReflinkCopy(baseFile, targetFile, 0)
	if err != nil {

		t.Skipf("reflink copy not supported on this filesystem: %v", err)
		return
	}
	assert.NoErrorf(t, err, "copy with size 0")

	targetFile = filepath.Join(testDir, "target2.raw")
	err = newExt4RawByReflinkCopy(baseFile, targetFile, 1024000)
	assert.NoErrorf(t, err, "copy with size 1024000")

	targetFile = filepath.Join(testDir, "target3.raw")
	err = newExt4RawByReflinkCopy(baseFile, targetFile, 128000)
	// Shrinking via truncate+resize2fs may succeed or fail depending on the
	// filesystem/e2fsprogs; either outcome is acceptable for this probe.
	if err != nil {
		t.Logf("shrink to 128000 failed (ok): %v", err)
	}
}

func TestDescribeFile_Empty(t *testing.T) {
	assert.Equal(t, "<empty>", describeFile(""))
}

func TestDescribeFile_Missing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist.raw")
	assert.Equal(t, "missing", describeFile(missing))
}

func TestDescribeFile_Size(t *testing.T) {
	f := filepath.Join(t.TempDir(), "x.raw")
	if err := os.WriteFile(f, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, "size=5", describeFile(f))
}

func TestDescribeFreeBytes_Invalid(t *testing.T) {
	got := describeFreeBytes(filepath.Join(t.TempDir(), "missing-dir"))
	assert.Truef(t, strings.HasPrefix(got, "statfs err="),
		"expected statfs err= prefix, got %q", got)
}

func TestDescribeFreeBytes_Valid(t *testing.T) {
	got := describeFreeBytes(t.TempDir())
	assert.Regexp(t, `^\d+B$`, got)
}

func TestDescribeStorageFailure_Format(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.raw")
	base := filepath.Join(dir, "base.raw")
	if err := os.WriteFile(target, []byte("xx"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(base, []byte("yyyyy"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmds := [][]string{
		{"cp", "--reflink=always", base, target},
		{"truncate", "-s", "1073741824", target},
		{"e2fsck", "-fy", target},
		{"resize2fs", target},
	}
	started := time.Now().Add(-500 * time.Millisecond)

	got := describeStorageFailure(cmds, 2, target, base, started)

	assert.Truef(t, strings.HasPrefix(got, " [step=3/4 "),
		"prefix: %q", got)
	assert.Contains(t, got, `cmd="e2fsck -fy `)
	assert.Contains(t, got, "target=size=2")
	assert.Contains(t, got, "base=size=5")
	assert.Contains(t, got, "elapsed=")
	assert.Contains(t, got, " free=")
	assert.Truef(t, strings.HasSuffix(got, "B]"),
		"suffix: %q", got)
}

func stubExecStorageCmd(t *testing.T, fn func(context.Context, []string) (string, string, error)) {
	t.Helper()
	prev := execStorageCmd
	execStorageCmd = fn
	t.Cleanup(func() { execStorageCmd = prev })
}

func TestDefaultCmdTimeoutIs30Seconds(t *testing.T) {
	assert.Equal(t, 30*time.Second, defaultCmdTimeout)
	assert.Equal(t, defaultCmdTimeout, cmdTimeout)
}

func TestInitExt4BlockDevice_UsesExt4MountType(t *testing.T) {
	var cmds [][]string
	stubExecStorageCmd(t, func(ctx context.Context, argv []string) (string, string, error) {
		_, hasDeadline := ctx.Deadline()
		assert.True(t, hasDeadline, "command %v must run with a deadline", argv)
		cmds = append(cmds, append([]string(nil), argv...))
		return "", "", nil
	})

	err := initExt4BlockDevice(context.Background(), "/dev/ublkb0")
	require.NoError(t, err)
	require.Len(t, cmds, 5)
	assert.Equal(t, []string{"mkfs.ext4", "-F", "-O", "^has_journal", "/dev/ublkb0"}, cmds[0])
	assert.Equal(t, "mount", cmds[1][0])
	assert.Equal(t, []string{"-t", "ext4", "/dev/ublkb0"}, cmds[1][1:4])
	assert.Equal(t, "mkdir", cmds[2][0])
	assert.Equal(t, "mkdir", cmds[3][0])
	assert.Equal(t, "umount", cmds[4][0])
}

func TestInitExt4BlockDevice_PreservesExecErrOnEmptyStderr(t *testing.T) {
	sentinel := errors.New("signal: killed")
	stubExecStorageCmd(t, func(_ context.Context, argv []string) (string, string, error) {
		if argv[0] == "mkfs.ext4" {
			return "", "", sentinel
		}
		return "", "", nil
	})

	err := initExt4BlockDevice(context.Background(), "/dev/ublkb1")
	require.Error(t, err)
	assert.ErrorIs(t, err, sentinel)
	assert.Contains(t, err.Error(), "initExt4BlockDevice failed:")
	assert.Contains(t, err.Error(), `cmd="mkfs.ext4 -F -O ^has_journal /dev/ublkb1"`)
	assert.Contains(t, err.Error(), "elapsed=")
	assert.Contains(t, err.Error(), "timeout="+cmdTimeout.String())
}

func TestInitExt4BlockDevice_LazyUmountFallbackOnUmountFailure(t *testing.T) {
	sentinel := errors.New("signal: killed")
	var umountCalls [][]string
	stubExecStorageCmd(t, func(ctx context.Context, argv []string) (string, string, error) {
		if argv[0] == "umount" {
			assert.NoError(t, ctx.Err(), "cleanup umount must use a live context")
			umountCalls = append(umountCalls, append([]string(nil), argv...))
			if len(argv) == 2 {
				return "", "", sentinel
			}
		}
		return "", "", nil
	})

	err := initExt4BlockDevice(context.Background(), "/dev/ublkb2")
	require.Error(t, err)
	assert.ErrorIs(t, err, sentinel)
	require.Len(t, umountCalls, 2)
	assert.Equal(t, "umount", umountCalls[0][0])
	assert.Len(t, umountCalls[0], 2)
	assert.Equal(t, "umount", umountCalls[1][0])
	assert.Equal(t, "-l", umountCalls[1][1])
}

func TestInitExt4BlockDevice_CleanupUsesDetachedContextOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var cleanupCalls [][]string
	stubExecStorageCmd(t, func(callCtx context.Context, argv []string) (string, string, error) {
		switch argv[0] {
		case "mkdir":
			cancel()
			return "", "", callCtx.Err()
		case "umount":
			assert.NoError(t, callCtx.Err(), "cleanup umount must not inherit canceled caller ctx")
			_, hasDeadline := callCtx.Deadline()
			assert.True(t, hasDeadline, "cleanup umount must have its own deadline")
			cleanupCalls = append(cleanupCalls, append([]string(nil), argv...))
			if len(argv) == 2 {
				return "", "target is busy", errors.New("exit status 32")
			}
			return "", "", nil
		default:
			return "", "", nil
		}
	})

	err := initExt4BlockDevice(ctx, "/dev/ublkb3")
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	require.Len(t, cleanupCalls, 2)
	assert.Len(t, cleanupCalls[0], 2)
	assert.Equal(t, "-l", cleanupCalls[1][1])
}

func TestRunStorageCmd_IncludesStderrAndStdout(t *testing.T) {
	sentinel := errors.New("exit status 4")
	stubExecStorageCmd(t, func(_ context.Context, _ []string) (string, string, error) {
		return "fsck stdout details\n", "fsck stderr details\n", sentinel
	})

	_, err := runStorageCmd(context.Background(), 5*time.Second, "newExt4RawByCopy", []string{"e2fsck", "-fy", "/tmp/a.raw"})
	require.Error(t, err)
	assert.ErrorIs(t, err, sentinel)
	assert.Contains(t, err.Error(), "stderr=fsck stderr details")
	assert.Contains(t, err.Error(), "stdout=fsck stdout details")
}
