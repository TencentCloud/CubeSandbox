// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package types

import "testing"

func TestBuildStepText(t *testing.T) {
	const gib = int64(1) << 30
	tests := []struct {
		name string
		job  *TemplateImageJobInfo
		want string
	}{
		{"nil job", nil, ""},
		{"no step", &TemplateImageJobInfo{}, ""},
		{"layers", &TemplateImageJobInfo{BuildStep: "apply", BuildStepUnit: "layers", BuildStepDone: 24, BuildStepTotal: 73}, "apply 24/73 layers (32%)"},
		{"bytes", &TemplateImageJobInfo{BuildStep: "upload", BuildStepUnit: "bytes", BuildStepDone: 3 * gib, BuildStepTotal: 6 * gib}, "upload 3.0GiB/6.0GiB (50%)"},
		{"percent", &TemplateImageJobInfo{BuildStep: "e2fsck", BuildStepUnit: "percent", BuildStepDone: 63, BuildStepTotal: 100}, "e2fsck 63%"},
		{"no total", &TemplateImageJobInfo{BuildStep: "resize2fs"}, "resize2fs"},
		{"done past total is clamped", &TemplateImageJobInfo{BuildStep: "mkfs", BuildStepUnit: "bytes", BuildStepDone: 9 * gib, BuildStepTotal: 8 * gib}, "mkfs 8.0GiB/8.0GiB (100%)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.job.BuildStepText(); got != tt.want {
				t.Fatalf("BuildStepText() = %q, want %q", got, tt.want)
			}
		})
	}
}
