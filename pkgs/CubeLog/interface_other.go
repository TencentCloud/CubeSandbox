// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package CubeLog

import "net"

func interfaceForAddrs(name string) (*net.Interface, error) {
	return net.InterfaceByName(name)
}
