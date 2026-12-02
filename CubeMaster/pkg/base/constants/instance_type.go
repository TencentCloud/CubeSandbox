// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package constants

import "strings"

const (
	// CubeboxInstanceType is the product instance type the Cubelet binary is
	// built for. It must stay in sync with cubebox.InstanceType_cubebox.
	CubeboxInstanceType = "cubebox"

	// CubeboxKvmInstanceType is a scheduling pool that runs the cubebox product
	// on nodes whose guest kernel variant is vmlinux-kvm. The variant is chosen
	// per node (a vmlinux symlink), so this name is Master-only: it partitions
	// scheduling and pause placement but is not a separate Cubelet product.
	CubeboxKvmInstanceType = "cubebox-kvm"
)

// IsCubeboxProductInstanceType reports whether instanceType belongs to the
// cubebox product family. Pool-only types such as cubebox-kvm share every
// Cubelet code path with cubebox because only the node-local vmlinux symlink
// differs; Master-side product behaviour (envd injection, destroy, proxy map,
// template merge) must therefore accept the whole family. An empty value means
// "unset" and follows the historical cubebox default.
func IsCubeboxProductInstanceType(instanceType string) bool {
	switch strings.TrimSpace(instanceType) {
	case "", CubeboxInstanceType, CubeboxKvmInstanceType:
		return true
	default:
		return false
	}
}

// CubeletProductInstanceType collapses a scheduling pool instance type to the
// product instance type a Cubelet RPC must carry. Cubelet selects the guest
// kernel through the node-local vmlinux symlink and resolves every artifact
// from the cubebox layout (cubebox_os_image, cubebox snapshot catalog entries,
// cgroup/storage branches), so pool-only names must not cross the RPC boundary.
func CubeletProductInstanceType(instanceType string) string {
	if IsCubeboxProductInstanceType(instanceType) {
		return CubeboxInstanceType
	}
	return strings.TrimSpace(instanceType)
}
