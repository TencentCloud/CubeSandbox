// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package kernelcmdline merges the guest kernel cmdline annotation.
package kernelcmdline

import (
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	shared "github.com/tencentcloud/CubeSandbox/pkgs/kernelcmdline"
)

// MergeAnnotation unions the kernel-cmdline JSON array; malformed JSON is an
// error. User input is validated by ValidateUserParams at the ingress, not here.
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

// ValidateUserParams enforces the shared policy on user-supplied values.
// Cubelet re-validates as defense-in-depth for direct gRPC callers.
func ValidateUserParams(raw string) error {
	_, err := shared.Validate(raw)
	return err
}
