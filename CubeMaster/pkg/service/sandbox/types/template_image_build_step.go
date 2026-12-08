// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package types

import (
	"fmt"

	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/utils"
)

// BuildStepText renders the running build step for humans, e.g.
// "apply 24/73 layers (32%)", "mkfs 4.1GiB/7.8GiB (52%)" or "e2fsck 63%".
// It returns "" when no step is being reported.
func (j *TemplateImageJobInfo) BuildStepText() string {
	if j == nil || j.BuildStep == "" {
		return ""
	}
	done, total := j.BuildStepDone, j.BuildStepTotal
	if total <= 0 {
		return j.BuildStep
	}
	done = min(max(done, 0), total)
	pct := done * 100 / total
	switch j.BuildStepUnit {
	case basetypes.BuildStepUnitPercent:
		return fmt.Sprintf("%s %d%%", j.BuildStep, pct)
	case basetypes.BuildStepUnitBytes:
		return fmt.Sprintf("%s %s/%s (%d%%)", j.BuildStep, utils.HumanBytes(done), utils.HumanBytes(total), pct)
	case "":
		return fmt.Sprintf("%s %d/%d (%d%%)", j.BuildStep, done, total, pct)
	default:
		return fmt.Sprintf("%s %d/%d %s (%d%%)", j.BuildStep, done, total, j.BuildStepUnit, pct)
	}
}
