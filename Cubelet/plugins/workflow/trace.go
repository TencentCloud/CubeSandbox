// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package workflow

import (
	"context"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/telemetry"
)

func startFlowStage(ctx context.Context, do, name string, attrs ...telemetry.Attr) (context.Context, func(error)) {
	if do != flow_create && !constants.IsFailoverOperation(ctx) {
		return ctx, func(error) {}
	}
	return telemetry.StageIfTraced(ctx, name, attrs...)
}
