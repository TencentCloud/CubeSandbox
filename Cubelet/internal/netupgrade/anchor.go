package netupgrade

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const anchorPrefix = "netns-"

func lockAnchors(dir string) (*os.File, error) {
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

func cleanupStaleAnchors(dir string) error {
	var current unix.Stat_t
	if err := unix.Stat("/proc/thread-self/ns/net", &current); err != nil {
		return err
	}
	hostNet, err := checkedHostNetNS(current.Ino)
	if err != nil {
		return err
	}
	if err := enterHostMounts(); err != nil {
		return fmt.Errorf("enter host mount namespace: %w", err)
	}
	lock, err := lockAnchors(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	return removeAnchors(dir, hostNet)
}

func removeAnchors(dir string, hostNet uint64) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), anchorPrefix) {
			continue
		}
		if err := detachAnchor(filepath.Join(dir, entry.Name()), hostNet, nil); err != nil {
			return err
		}
	}
	return nil
}

func detachAnchor(path string, hostNet uint64, migrateLinks func(*os.File) error) error {
	anchor, err := os.Open(path)
	if err != nil {
		return err
	}
	defer anchor.Close()
	mounted, err := isNamespace(anchor)
	if err != nil {
		return err
	}
	if mounted {
		ino, err := inode(anchor)
		if err != nil {
			return err
		}
		if ino == hostNet {
			return fmt.Errorf("refusing to detach host network namespace")
		}
		if migrateLinks != nil {
			if err := migrateLinks(anchor); err != nil {
				return err
			}
		}
		if err := unix.Unmount(path, unix.MNT_DETACH); err != nil {
			return err
		}
	}
	return os.Remove(path)
}

func inode(file *os.File) (uint64, error) {
	var stat unix.Stat_t
	err := unix.Fstat(int(file.Fd()), &stat)
	return stat.Ino, err
}

func checkedHostNetNS(current uint64) (uint64, error) {
	var hostNet unix.Stat_t
	if err := unix.Stat("/proc/1/ns/net", &hostNet); err != nil {
		return 0, err
	}
	if os.Getpid() == 1 || current == hostNet.Ino {
		return 0, fmt.Errorf("cube-net-init requires hostPID and a separate Pod network namespace")
	}
	return hostNet.Ino, nil
}

func isNamespace(file *os.File) (bool, error) {
	var stat unix.Statfs_t
	err := unix.Fstatfs(int(file.Fd()), &stat)
	return stat.Type == unix.NSFS_MAGIC, err
}

func enterHostMounts() error {
	host, err := os.Open("/proc/1/ns/mnt")
	if err != nil {
		return err
	}
	defer host.Close()
	root, err := os.Open("/proc/1/root")
	if err != nil {
		return err
	}
	defer root.Close()
	if err := unix.Unshare(unix.CLONE_FS); err != nil {
		return err
	}
	if err := unix.Setns(int(host.Fd()), unix.CLONE_NEWNS); err != nil {
		return err
	}
	if err := unix.Fchdir(int(root.Fd())); err != nil {
		return err
	}
	if err := unix.Chroot("."); err != nil {
		return err
	}
	return unix.Chdir("/")
}
