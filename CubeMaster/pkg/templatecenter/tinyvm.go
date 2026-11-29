// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

// ErrTinyVMTemplateInvalid is a malformed tinyvm template registration.
var ErrTinyVMTemplateInvalid = errors.New("tinyvm template is invalid")

// isTinyVMRequest reports whether a persisted create request names the tinyvm
// runtime.
func isTinyVMRequest(req *sandboxtypes.CreateCubeSandboxReq) bool {
	return req != nil && strings.EqualFold(strings.TrimSpace(req.RuntimeHandler), constants.RuntimeHandlerTinyVM)
}

// rejectTinyVMSnapshot refuses a snapshot-shaped operation on a tinyvm
// sandbox. Its persistent state is a SandFS on the node, not a guest memory
// image, so there is nothing to capture (snapshot, fork) or restore
// (rollback). The error carries snapshotmode.ErrTinyVMSnapshotUnsupported so
// the HTTP layer answers 400 rather than 500.
func rejectTinyVMSnapshot(ctx context.Context, sandboxID, operation string) error {
	spec, err := sandboxspec.Get(ctx, sandboxID)
	if err != nil || !isTinyVMRequest(spec) {
		return nil
	}
	return fmt.Errorf("%s: tinyvm sandboxes do not support %s",
		snapshotmode.ErrTinyVMSnapshotUnsupported, operation)
}
