// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"golang.org/x/sys/unix"
)

func openTestHostDirSource(t *testing.T) *os.File {
	t.Helper()
	f, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open test host dir: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func TestBindHostDirRW(t *testing.T) {
	origMount := runHostDirMountWithFD
	origCmd := runHostDirCommand
	t.Cleanup(func() {
		runHostDirMountWithFD = origMount
		runHostDirCommand = origCmd
	})

	var mountCalls [][]string
	var cmdCalls [][]string
	runHostDirMountWithFD = func(ctx context.Context, name string, srcFile *os.File, args ...string) error {
		require.NotNil(t, srcFile)
		row := append([]string{name}, args...)
		mountCalls = append(mountCalls, row)
		return nil
	}
	runHostDirCommand = func(ctx context.Context, name string, args ...string) error {
		row := append([]string{name}, args...)
		cmdCalls = append(cmdCalls, row)
		return nil
	}

	srcFile := openTestHostDirSource(t)
	if err := bindHostDir(context.Background(), srcFile, "/bind/dest", false); err != nil {
		t.Fatalf("bindHostDir returned error: %v", err)
	}

	if len(mountCalls) != 1 {
		t.Fatalf("expected 1 bind mount, got %d", len(mountCalls))
	}
	got := strings.Join(mountCalls[0], " ")
	want := "/usr/bin/mount --no-canonicalize --rbind /proc/self/fd/3 /bind/dest"
	if got != want {
		t.Fatalf("unexpected mount command: got %q want %q", got, want)
	}
	if len(cmdCalls) != 0 {
		t.Fatalf("expected no remount command, got %d", len(cmdCalls))
	}
}

func TestBindHostDirReadOnlyAddsRemount(t *testing.T) {
	origMount := runHostDirMountWithFD
	origCmd := runHostDirCommand
	t.Cleanup(func() {
		runHostDirMountWithFD = origMount
		runHostDirCommand = origCmd
	})

	var mountCalls [][]string
	var cmdCalls [][]string
	runHostDirMountWithFD = func(ctx context.Context, name string, srcFile *os.File, args ...string) error {
		row := append([]string{name}, args...)
		mountCalls = append(mountCalls, row)
		return nil
	}
	runHostDirCommand = func(ctx context.Context, name string, args ...string) error {
		row := append([]string{name}, args...)
		cmdCalls = append(cmdCalls, row)
		return nil
	}

	srcFile := openTestHostDirSource(t)
	if err := bindHostDir(context.Background(), srcFile, "/bind/dest", true); err != nil {
		t.Fatalf("bindHostDir returned error: %v", err)
	}

	if len(mountCalls) != 1 {
		t.Fatalf("expected 1 bind mount, got %d", len(mountCalls))
	}
	gotBind := strings.Join(mountCalls[0], " ")
	wantBind := "/usr/bin/mount --no-canonicalize --rbind /proc/self/fd/3 /bind/dest"
	if gotBind != wantBind {
		t.Fatalf("unexpected bind command: got %q want %q", gotBind, wantBind)
	}

	if len(cmdCalls) != 1 {
		t.Fatalf("expected 1 remount command, got %d", len(cmdCalls))
	}
	gotRemount := strings.Join(cmdCalls[0], " ")
	wantRemount := "/usr/bin/mount -o remount,bind,ro /bind/dest"
	if gotRemount != wantRemount {
		t.Fatalf("unexpected remount command: got %q want %q", gotRemount, wantRemount)
	}
}

func TestBindHostDirTimeout(t *testing.T) {
	origMount := runHostDirMountWithFD
	t.Cleanup(func() {
		runHostDirMountWithFD = origMount
	})

	runHostDirMountWithFD = func(ctx context.Context, name string, srcFile *os.File, args ...string) error {
		return context.DeadlineExceeded
	}

	err := bindHostDir(context.Background(), openTestHostDirSource(t), "/bind/dest", false)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout message, got %v", err)
	}
}

func TestBindHostDirCanceled(t *testing.T) {
	origMount := runHostDirMountWithFD
	t.Cleanup(func() {
		runHostDirMountWithFD = origMount
	})

	runHostDirMountWithFD = func(ctx context.Context, name string, srcFile *os.File, args ...string) error {
		return context.Canceled
	}

	err := bindHostDir(context.Background(), openTestHostDirSource(t), "/bind/dest", false)
	if err == nil {
		t.Fatal("expected canceled error, got nil")
	}
	if !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("expected canceled message, got %v", err)
	}
	if strings.Contains(err.Error(), "timed out") {
		t.Fatalf("did not expect timeout message, got %v", err)
	}
}

func TestBindHostDirMountError(t *testing.T) {
	origMount := runHostDirMountWithFD
	t.Cleanup(func() {
		runHostDirMountWithFD = origMount
	})

	runHostDirMountWithFD = func(ctx context.Context, name string, srcFile *os.File, args ...string) error {
		return errors.New("mount failed")
	}

	err := bindHostDir(context.Background(), openTestHostDirSource(t), "/bind/dest", false)
	if err == nil {
		t.Fatal("expected mount error, got nil")
	}
	if !strings.Contains(err.Error(), "mount failed") {
		t.Fatalf("expected wrapped mount error, got %v", err)
	}
}

func TestBindHostDirReadOnlyRemountCanceled(t *testing.T) {
	origMount := runHostDirMountWithFD
	origCmd := runHostDirCommand
	t.Cleanup(func() {
		runHostDirMountWithFD = origMount
		runHostDirCommand = origCmd
	})

	runHostDirMountWithFD = func(ctx context.Context, name string, srcFile *os.File, args ...string) error {
		return nil
	}
	runHostDirCommand = func(ctx context.Context, name string, args ...string) error {
		return context.Canceled
	}

	err := bindHostDir(context.Background(), openTestHostDirSource(t), "/bind/dest", true)
	if err == nil {
		t.Fatal("expected canceled remount error, got nil")
	}
	if !strings.Contains(err.Error(), "remount ro /bind/dest canceled") {
		t.Fatalf("expected remount canceled message, got %v", err)
	}
	if strings.Contains(err.Error(), "timed out") {
		t.Fatalf("did not expect timeout message, got %v", err)
	}
}

func TestDefaultRunHostDirCommandTimeoutKillsProcessGroup(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh not available: %v", err)
	}

	pidFile := filepath.Join(t.TempDir(), "sleep.pid")
	script := fmt.Sprintf("sleep 10 & child=$!; printf '%%s' \"$child\" > %q; wait \"$child\"", pidFile)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	err = defaultRunHostDirCommand(ctx, shell, "-c", script)
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context deadline exceeded, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected timeout to return promptly, took %s", elapsed)
	}

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read child pid file: %v", err)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil {
		t.Fatalf("parse child pid %q: %v", strings.TrimSpace(string(rawPID)), err)
	}

	deadline := time.Now().Add(time.Second)
	id := utils.ProcessIdentity{Pid: pid}
	for id.Status() != utils.LivenessGone {
		if time.Now().After(deadline) {
			t.Fatalf("child process %d still alive after timeout", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestOpenHostDirSourceAllowsRealDirectory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "data")
	require.NoError(t, os.MkdirAll(dir, 0755))
	f, err := openHostDirSource(dir, root)
	require.NoError(t, err)
	defer f.Close()

	fi, err := f.Stat()
	require.NoError(t, err)
	require.True(t, fi.IsDir())
}

func TestOpenHostDirSourceAllowsExactAllowedRoot(t *testing.T) {
	root := t.TempDir()
	f, err := openHostDirSource(root, root)
	require.NoError(t, err)
	defer f.Close()

	fi, err := f.Stat()
	require.NoError(t, err)
	require.True(t, fi.IsDir())
}

func TestOpenHostDirSourceAllowsSymlinkedAllowedRoot(t *testing.T) {
	parent := t.TempDir()
	realRoot := filepath.Join(parent, "real")
	require.NoError(t, os.MkdirAll(filepath.Join(realRoot, "sub"), 0755))
	linkRoot := filepath.Join(parent, "data")
	require.NoError(t, os.Symlink(realRoot, linkRoot))

	f, err := openHostDirSource(filepath.Join(linkRoot, "sub"), linkRoot)
	require.NoError(t, err)
	defer f.Close()

	fi, err := f.Stat()
	require.NoError(t, err)
	require.True(t, fi.IsDir())
}

func TestOpenHostDirSourceRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(root, "pwn")
	require.NoError(t, os.Symlink("/", link))

	_, err := openHostDirSource(link, root)
	require.ErrorContains(t, err, "without symlinks")
}

func TestOpenHostDirSourceRejectsSymlinkComponent(t *testing.T) {
	base := t.TempDir()
	target := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(target, "sub"), 0755))
	require.NoError(t, os.Symlink(target, filepath.Join(base, "linkdir")))

	_, err := openHostDirSource(filepath.Join(base, "linkdir", "sub"), base)
	require.ErrorContains(t, err, "without symlinks")
}

func TestOpenHostDirSourceRejectsOutsideAllowedRoot(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(other, "sub"), 0755))

	_, err := openHostDirSource(filepath.Join(other, "sub"), root)
	require.ErrorContains(t, err, "is not under allowed root")
}

func TestOpenHostDirSourceRejectsInvalidAllowedRoot(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "data")
	require.NoError(t, os.MkdirAll(dir, 0755))

	for _, tt := range []struct {
		name        string
		allowedRoot string
		want        string
	}{
		{name: "relative", allowedRoot: "data/shared", want: "absolute path"},
		{name: "filesystem root", allowedRoot: "/", want: "filesystem root"},
		{name: "dot dot", allowedRoot: root + "/../", want: "must not contain"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := openHostDirSource(dir, tt.allowedRoot)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestOpenHostDirSourceRejectsDotDot(t *testing.T) {
	base := t.TempDir()
	_, err := openHostDirSource(base+"/../etc", base)
	require.ErrorContains(t, err, "must not contain")
}

func TestOpenHostDirSourceRejectsInvalidPaths(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "plain-file")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0644))

	tests := []struct {
		name string
		path string
		want string
	}{
		{name: "empty", path: "", want: "absolute path"},
		{name: "relative", path: "data/shared", want: "absolute path"},
		{name: "filesystem root", path: "/", want: "filesystem root"},
		{name: "missing", path: filepath.Join(base, "missing"), want: "no such file or directory"},
		{name: "regular file", path: file, want: "must be a directory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := openHostDirSource(tt.path, base)
			if f != nil {
				_ = f.Close()
			}
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestOpenHostDirSourceEmptyAllowedRootAnchorsAtSlash(t *testing.T) {
	dir := t.TempDir()
	f, err := openHostDirSource(dir, "")
	require.NoError(t, err)
	_ = f.Close()

	link := filepath.Join(dir, "pwn")
	require.NoError(t, os.Symlink("/", link))
	_, err = openHostDirSource(link, "")
	require.ErrorContains(t, err, "without symlinks")
}

func TestOpenHostDirSourceBoundedTimesOutAndClosesLateFile(t *testing.T) {
	origOpen := openHostDirFile
	origTimeout := hostDirOpenTimeout
	t.Cleanup(func() {
		openHostDirFile = origOpen
		hostDirOpenTimeout = origTimeout
	})
	hostDirOpenTimeout = 50 * time.Millisecond

	release := make(chan struct{})
	lateFile := openTestHostDirSource(t)
	openHostDirFile = func(hostPath, allowedRoot string) (*os.File, error) {
		<-release
		return lateFile, nil
	}

	start := time.Now()
	f, err := openHostDirSourceBounded(context.Background(), "/data/shared/hung", "/data/shared")
	require.Nil(t, f)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "timed out")
	require.Less(t, time.Since(start), 2*time.Second)

	close(release)
	require.Eventually(t, func() bool {
		_, statErr := lateFile.Stat()
		return errors.Is(statErr, os.ErrClosed)
	}, 2*time.Second, 10*time.Millisecond, "late fd must be closed")
}

func TestOpenHostDirSourceBoundedCanceled(t *testing.T) {
	origOpen := openHostDirFile
	t.Cleanup(func() { openHostDirFile = origOpen })

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	openHostDirFile = func(hostPath, allowedRoot string) (*os.File, error) {
		<-release
		return nil, errors.New("unreachable")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := openHostDirSourceBounded(ctx, "/data/shared/hung", "/data/shared")
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "canceled")
}

func TestOpenHostDirSourceBoundedReturnsResult(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "data")
	require.NoError(t, os.MkdirAll(dir, 0755))
	f, err := openHostDirSourceBounded(context.Background(), dir, root)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	require.NoError(t, os.Symlink("/", filepath.Join(root, "pwn")))
	_, err = openHostDirSourceBounded(context.Background(), filepath.Join(root, "pwn"), root)
	require.ErrorContains(t, err, "without symlinks")
}

func TestOpenHostDirSourceFallbackWithoutOpenat2(t *testing.T) {
	for _, openErr := range []error{unix.ENOSYS, unix.EPERM} {
		t.Run(openErr.Error(), func(t *testing.T) {
			orig := openat2HostDir
			openat2HostDir = func(dirfd int, path string, how *unix.OpenHow) (int, error) {
				return -1, openErr
			}
			t.Cleanup(func() { openat2HostDir = orig })

			root := t.TempDir()
			realDir := filepath.Join(root, "real", "sub")
			require.NoError(t, os.MkdirAll(realDir, 0755))
			require.NoError(t, os.Symlink("real", filepath.Join(root, "linkdir")))
			require.NoError(t, os.Symlink("/", filepath.Join(root, "pwn")))
			require.NoError(t, os.WriteFile(filepath.Join(root, "plain-file"), nil, 0644))

			f, err := openHostDirSource(realDir, root)
			require.NoError(t, err)
			fi, err := f.Stat()
			require.NoError(t, err)
			require.True(t, fi.IsDir())
			require.NoError(t, f.Close())

			f, err = openHostDirSource(root, root)
			require.NoError(t, err)
			require.NoError(t, f.Close())

			for _, p := range []string{
				filepath.Join(root, "linkdir"),
				filepath.Join(root, "linkdir", "sub"),
				filepath.Join(root, "pwn"),
			} {
				_, err := openHostDirSource(p, root)
				require.ErrorIs(t, err, unix.ELOOP, "path %s", p)
				require.ErrorContains(t, err, "without symlinks", "path %s", p)
			}
			_, err = openHostDirSource(filepath.Join(root, "missing"), root)
			require.ErrorIs(t, err, unix.ENOENT)
			_, err = openHostDirSource(filepath.Join(root, "plain-file"), root)
			require.ErrorIs(t, err, unix.ENOTDIR)
			require.ErrorContains(t, err, "must be a directory")

			parent := t.TempDir()
			realRoot := filepath.Join(parent, "real")
			require.NoError(t, os.MkdirAll(filepath.Join(realRoot, "sub"), 0755))
			linkRoot := filepath.Join(parent, "data")
			require.NoError(t, os.Symlink(realRoot, linkRoot))
			f, err = openHostDirSource(filepath.Join(linkRoot, "sub"), linkRoot)
			require.NoError(t, err)
			require.NoError(t, f.Close())
		})
	}
}

func TestOpenHostDirSourceDoesNotFallbackOnOtherOpenat2Errors(t *testing.T) {
	orig := openat2HostDir
	openat2HostDir = func(dirfd int, path string, how *unix.OpenHow) (int, error) {
		return -1, unix.EACCES
	}
	t.Cleanup(func() { openat2HostDir = orig })

	root := t.TempDir()
	dir := filepath.Join(root, "data")
	require.NoError(t, os.MkdirAll(dir, 0755))
	_, err := openHostDirSource(dir, root)
	require.ErrorIs(t, err, unix.EACCES)
}

// TestBindHostDirMountsOpenedFdNotCanonicalPath runs the real mount(8) with an
// O_PATH fd from openHostDirSource. After validation the source directory is
// removed and a symlink to a decoy is planted at the path readlink reports for
// the fd ("<src> (deleted)"). A canonicalizing mount(8) follows that symlink
// and mounts the decoy; with --no-canonicalize the kernel resolves the fd
// itself and the mount cannot be redirected.
func TestBindHostDirMountsOpenedFdNotCanonicalPath(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("requires root on Linux to bind mount")
	}
	if _, err := os.Stat(hostDirMountBinary); err != nil {
		t.Skipf("%s not available: %v", hostDirMountBinary, err)
	}

	root := t.TempDir()
	src := filepath.Join(root, "src")
	decoy := filepath.Join(root, "decoy")
	dest := filepath.Join(root, "dest")
	for _, d := range []string{src, decoy, dest} {
		require.NoError(t, os.MkdirAll(d, 0755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(src, "SOURCE"), nil, 0644))
	require.NoError(t, os.WriteFile(filepath.Join(decoy, "DECOY"), nil, 0644))
	t.Cleanup(func() { _ = unix.Unmount(dest, unix.MNT_DETACH) })

	// The real mount invocation binds the validated O_PATH fd.
	f, err := openHostDirSource(src, root)
	require.NoError(t, err)
	require.NoError(t, bindHostDir(context.Background(), f, dest, false))
	require.NoError(t, f.Close())
	require.FileExists(t, filepath.Join(dest, "SOURCE"))
	require.NoError(t, unix.Unmount(dest, unix.MNT_DETACH))

	// Swap after open: the mount must not follow a symlink planted afterwards.
	f, err = openHostDirSource(src, root)
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, os.Remove(filepath.Join(src, "SOURCE")))
	require.NoError(t, os.Remove(src))
	require.NoError(t, os.Symlink(decoy, src+" (deleted)"))

	err = bindHostDir(context.Background(), f, dest, false)
	require.NoFileExists(t, filepath.Join(dest, "DECOY"), "mount followed a symlink planted after validation")
	require.Error(t, err)
}

func TestPrepareHostDirVolumeRejectsSymlinkSource(t *testing.T) {
	oldHostDirBasePath := hostDirBasePath
	hostDirBasePath = t.TempDir()
	t.Cleanup(func() { hostDirBasePath = oldHostDirBasePath })

	origMount := runHostDirMountWithFD
	t.Cleanup(func() { runHostDirMountWithFD = origMount })
	runHostDirMountWithFD = func(ctx context.Context, name string, srcFile *os.File, args ...string) error {
		t.Fatal("bind mount must not be called for a symlinked hostPath")
		return nil
	}

	root := t.TempDir()
	link := filepath.Join(root, "pwn")
	require.NoError(t, os.Symlink("/", link))
	v := &cubebox.Volume{
		Name: "hostdir-0",
		VolumeSource: &cubebox.VolumeSource{
			HostDirVolumes: &cubebox.HostDirVolumeSources{
				VolumeSources: []*cubebox.HostDirSource{{Name: "hostdir-0", HostPath: link, AllowedRoot: root}},
			},
		},
	}
	opts := &workflow.CreateContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: "sb1"},
		ReqInfo:          &cubebox.RunCubeSandboxRequest{},
	}

	err := (&local{}).prepareHostDirVolume(context.Background(), opts, v, &StorageInfo{})
	require.ErrorContains(t, err, "without symlinks")
	require.NoDirExists(t, filepath.Join(hostDirBasePath, "sb1"))
}

func TestValidateHostDirSourceName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		wantErr bool
	}{
		{name: "hostdir-0"},
		{name: "sdk-cold-start-host"},
		{name: "..", wantErr: true},
		{name: ".", wantErr: true},
		{name: "", wantErr: true},
		{name: "team/member", wantErr: true},
		{name: `team\member`, wantErr: true},
		{name: "/abs", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateHostDirSourceName(tt.name)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}
