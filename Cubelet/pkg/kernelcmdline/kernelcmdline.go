// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package kernelcmdline merges guest kernel command line params carried in the
// cube.vm.kernel.cmdline.append annotation.
package kernelcmdline

import (
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	shared "github.com/tencentcloud/CubeSandbox/pkgs/kernelcmdline"
)

// MergeAnnotation stores k into dst, unioning the JSON array for the kernel
// cmdline annotation so independent producers do not overwrite each other.
// Malformed JSON is an error rather than being silently dropped.
//
// The union is content-agnostic: it also carries internally generated video
// params, so the allowlist is enforced by ValidateUserParams at the user
// ingress instead of here.
func MergeAnnotation(dst map[string]string, k, v string) error {
	if k != constants.AnnotationVMKernelCmdlineAppend {
		dst[k] = v
		return nil
	}
	merged, err := shared.Union(dst[k], v)
	if err != nil {
		return err
	}
	dst[k] = merged
	return nil
}

// ValidateUserParams enforces the allowlist, byte cap, and DAMON
// monitor_region pair rules on a user-supplied cmdline annotation value.
//
// This is defense-in-depth: CubeMaster already validates every annotation it
// accepts, but a caller that reaches Cubelet directly through its gRPC
// endpoint (the TCP listener is opt-in via grpc.tcp_address) bypasses that
// check, so Cubelet re-validates before the params reach the shim.
// Internally generated video params are intentionally not passed here.
func ValidateUserParams(raw string) error {
	_, err := shared.Validate(raw)
	return err
}
