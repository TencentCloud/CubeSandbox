// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
)

func TestShimRPCTimeoutAnnotationValue(t *testing.T) {
	if v, ok := shimRPCTimeoutAnnotationValue(nil); ok || v != "" {
		t.Fatalf("nil config must keep shim defaults, got %q ok=%v", v, ok)
	}
	if v, ok := shimRPCTimeoutAnnotationValue(&config.Config{}); ok || v != "" {
		t.Fatalf("nil Common must keep shim defaults, got %q ok=%v", v, ok)
	}
	if v, ok := shimRPCTimeoutAnnotationValue(&config.Config{Common: &config.CommonConf{}}); ok || v != "" {
		t.Fatalf("disabled knob must keep shim defaults, got %q ok=%v", v, ok)
	}
	v, ok := shimRPCTimeoutAnnotationValue(&config.Config{
		Common: &config.CommonConf{ShimRPCTimeoutMs: 30000},
	})
	if !ok || v != "30000" {
		t.Fatalf("got %q ok=%v, want \"30000\" true", v, ok)
	}
}
