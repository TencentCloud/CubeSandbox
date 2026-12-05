// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"context"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/buildstep"
)

func TestE2fsckPercent(t *testing.T) {
	tests := []struct {
		line string
		want int64
		ok   bool
	}{
		{"1 0 1000 /tmp/a.ext4", 0, true},
		{"1 500 1000 /tmp/a.ext4", 35, true},
		{"2 1 2 /tmp/a.ext4", 80, true},
		{"5 10 10 /tmp/a.ext4", 100, true},
		{"6 1 1 /tmp/a.ext4", 0, false},
		{"1 1 0 /tmp/a.ext4", 0, false},
		{"Pass 1: Checking inodes", 0, false},
	}
	for _, tt := range tests {
		got, ok := e2fsckPercent(tt.line)
		if got != tt.want || ok != tt.ok {
			t.Errorf("e2fsckPercent(%q) = %d, %v; want %d, %v", tt.line, got, ok, tt.want, tt.ok)
		}
	}
}

func TestScanE2fsckProgressReportsChanges(t *testing.T) {
	var got []int64
	ctx := buildstep.WithReporter(context.Background(), func(p buildstep.Progress) {
		if p.Step != StepVerify || p.Unit != buildstep.UnitPercent || p.Total != 100 {
			t.Errorf("unexpected progress %+v", p)
		}
		got = append(got, p.Done)
	})
	scanE2fsckProgress(ctx, StepVerify, strings.NewReader("1 0 10 x\n1 0 10 x\n1 10 10 x\nnoise\n5 1 1 x\n"))
	want := []int64{0, 70, 100}
	if len(got) != len(want) {
		t.Fatalf("reports = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("reports = %v, want %v", got, want)
		}
	}
}
