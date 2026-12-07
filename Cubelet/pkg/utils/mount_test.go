// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package utils

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestIsMountPoint(t *testing.T) {
	sysLink := filepath.Join(t.TempDir(), "sys-link")
	if err := os.Symlink("/sys", sysLink); err != nil {
		t.Fatalf("symlink /sys: %v", err)
	}
	plain := t.TempDir()
	plainLink := filepath.Join(t.TempDir(), "plain-link")
	if err := os.Symlink(plain, plainLink); err != nil {
		t.Fatalf("symlink temp dir: %v", err)
	}

	type args struct {
		dst string
	}
	tests := []struct {
		name    string
		args    args
		want    bool
		wantErr bool
	}{
		{
			name:    "test1",
			args:    args{"/data/docker/lib/overlay2/a44f8ec9b040f22b763fae4f9ee5732852513beab3c5da48a2d809f32e103ff7/merged"},
			want:    false,
			wantErr: true,
		}, {
			name: "sys",
			args: args{"/sys"},
			want: true,
		},
		{
			name: "proc",
			args: args{"/proc"},
			want: true,
		},
		{
			name: "test3",
			args: args{"/dev"},
			want: true,
		},
		{
			name: "test4",
			args: args{plain},
			want: false,
		},
		{
			name: "root",
			args: args{"/"},
			want: true,
		},
		{
			name: "sys trailing slash",
			args: args{"/sys/"},
			want: true,
		},
		{
			name: "proc trailing slash",
			args: args{"/proc/"},
			want: true,
		},
		{
			name: "symlink to mount",
			args: args{sysLink},
			want: true,
		},
		{
			name: "symlink to plain dir",
			args: args{plainLink},
			want: false,
		},
		{
			name:    "empty path",
			args:    args{""},
			want:    false,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := IsMountPoint(tt.args.dst)
			if (err != nil) != tt.wantErr {
				t.Errorf("IsMountPoint() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("IsMountPoint() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsMountPointBindMountViaSymlinkedAncestorAndTrailingSlash(t *testing.T) {
	SkipUnlessRootWithSysAdmin(t)

	base := t.TempDir()
	src := filepath.Join(base, "src")
	real := filepath.Join(base, "real")
	mnt := filepath.Join(real, "mnt")
	link := filepath.Join(base, "link")
	for _, dir := range []string{src, mnt} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := unix.Mount(src, mnt, "", unix.MS_BIND, ""); err != nil {
		t.Fatalf("bind mount: %v", err)
	}
	t.Cleanup(func() {
		_ = unix.Unmount(mnt, unix.MNT_DETACH)
	})

	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(wd)
	})
	if err := os.Chdir(base); err != nil {
		t.Fatalf("chdir: %v", err)
	}

	mounted := []string{
		mnt,
		mnt + "/",
		filepath.Join(link, "mnt"),
		filepath.Join("real", "mnt"),
	}
	assertMountPoint := func(want bool) {
		t.Helper()
		for _, path := range mounted {
			got, err := IsMountPoint(path)
			if err != nil {
				t.Errorf("IsMountPoint(%q) error = %v", path, err)
				continue
			}
			if got != want {
				t.Errorf("IsMountPoint(%q) = %v, want %v", path, got, want)
			}
		}
	}

	assertMountPoint(true)
	if err := unix.Unmount(mnt, 0); err != nil {
		t.Fatalf("unmount: %v", err)
	}
	assertMountPoint(false)
}
