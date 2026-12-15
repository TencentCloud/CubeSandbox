// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

// buildEvacuationRequest deep-copies the stored create request through JSON
// and only strips a fixed set of per-invocation keys; the rootfs format
// annotation is not one of them, so it must survive into the replayed
// evacuation request and be readable by sandboxspec.RootfsFormat.
func TestBuildEvacuationRequestPreservesRootfsFormatAnnotation(t *testing.T) {
	original := &types.CreateCubeSandboxReq{
		Request:     &types.Request{RequestID: "req-original"},
		Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: "erofs"},
	}
	evacuated, err := buildEvacuationRequest(original, "sb-evac-1", 2, nil)
	if err != nil {
		t.Fatalf("buildEvacuationRequest: %v", err)
	}
	if got := sandboxspec.RootfsFormat(evacuated); got != "erofs" {
		t.Fatalf("sandboxspec.RootfsFormat(evacuated) = %q, want erofs", got)
	}
	if got := evacuated.Annotations[constants.CubeAnnotationRootfsFormat]; got != "erofs" {
		t.Fatalf("evacuated annotation = %q, want erofs", got)
	}
}

// An ext4 original must not gain the annotation out of nowhere.
func TestBuildEvacuationRequestExt4StaysExt4(t *testing.T) {
	original := &types.CreateCubeSandboxReq{
		Request: &types.Request{RequestID: "req-original-ext4"},
	}
	evacuated, err := buildEvacuationRequest(original, "sb-evac-2", 1, nil)
	if err != nil {
		t.Fatalf("buildEvacuationRequest: %v", err)
	}
	if got := sandboxspec.RootfsFormat(evacuated); got != "" {
		t.Fatalf("sandboxspec.RootfsFormat(evacuated) = %q, want empty", got)
	}
}
