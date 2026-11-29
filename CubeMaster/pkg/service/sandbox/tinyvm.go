// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
)

// IsTinyVMSandbox reports whether the sandbox was created with the tinyvm
// runtime, per its persisted create spec. A missing spec reports false, so
// lifecycle gates fall back to the cube behavior for sandboxes they cannot
// read and never turn a lookup failure into a refusal.
func IsTinyVMSandbox(ctx context.Context, sandboxID string) bool {
	spec, err := sandboxspec.Get(ctx, sandboxID)
	if err != nil || spec == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(spec.RuntimeHandler), constants.RuntimeHandlerTinyVM)
}
