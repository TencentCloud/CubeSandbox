// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package CubeLog

import (
	"net"
	"strings"

	"golang.org/x/sys/unix"
)

// interfaceForAddrs returns an interface for Addrs, which on Linux only
// needs its index. InterfaceByName dumps every link, including idle TAPs.
func interfaceForAddrs(name string) (*net.Interface, error) {
	return lookupInterfaceForAddrs(name, linkIndex)
}

func lookupInterfaceForAddrs(name string, lookup func(string) (int, error)) (*net.Interface, error) {
	// SIOCGIFINDEX accepts aliases and NUL-terminated names. Preserve the
	// exact name match used by InterfaceByName in those cases.
	if name != "" && !strings.ContainsAny(name, ":\x00") {
		if index, err := lookup(name); err == nil && index > 0 {
			return &net.Interface{Name: name, Index: index}, nil
		}
	}
	return net.InterfaceByName(name)
}

func linkIndex(name string) (int, error) {
	req, err := unix.NewIfreq(name)
	if err != nil {
		return 0, err
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFINDEX, req); err != nil {
		return 0, err
	}
	return int(req.Uint32()), nil
}
