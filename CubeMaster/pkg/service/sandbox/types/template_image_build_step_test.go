// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package types

import (
	"testing"

	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
)

func TestBuildStepText(t *testing.T) {
	const gib = int64(1) << 30
	tests := []struct {
		name string
		job  *TemplateImageJobInfo
		want string
	}{
		{"nil job", nil, ""},
		{"no step", &TemplateImageJobInfo{}, ""},
		{"layers", &TemplateImageJobInfo{BuildStep: basetypes.BuildStepApplyLayers, BuildStepUnit: basetypes.BuildStepUnitLayers, BuildStepDone: 24, BuildStepTotal: 73}, "apply 24/73 layers (32%)"},
		{"bytes", &TemplateImageJobInfo{BuildStep: basetypes.BuildStepUpload, BuildStepUnit: basetypes.BuildStepUnitBytes, BuildStepDone: 3 * gib, BuildStepTotal: 6 * gib}, "upload 3.0GiB/6.0GiB (50%)"},
		{"percent", &TemplateImageJobInfo{BuildStep: basetypes.BuildStepE2fsck, BuildStepUnit: basetypes.BuildStepUnitPercent, BuildStepDone: 63, BuildStepTotal: 100}, "e2fsck 63%"},
		{"no total", &TemplateImageJobInfo{BuildStep: basetypes.BuildStepResize}, "resize2fs"},
		{"done past total is clamped", &TemplateImageJobInfo{BuildStep: basetypes.BuildStepMkfs, BuildStepUnit: basetypes.BuildStepUnitBytes, BuildStepDone: 9 * gib, BuildStepTotal: 8 * gib}, "mkfs 8.0GiB/8.0GiB (100%)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.job.BuildStepText(); got != tt.want {
				t.Fatalf("BuildStepText() = %q, want %q", got, tt.want)
			}
		})
	}
}
