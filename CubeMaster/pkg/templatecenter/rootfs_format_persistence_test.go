// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

// applyTemplateRequest merges a template's annotations into the caller's
// request whenever the caller has not already set the key. The rootfs
// format annotation is merged like any other: a create request that did not
// name a format inherits the template's erofs format, and sandboxspec can
// read it back from the merged result.
func TestApplyTemplateRequestMergesRootfsFormatAnnotation(t *testing.T) {
	templateReq := &types.CreateCubeSandboxReq{
		Request:     &types.Request{},
		Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: "erofs"},
	}
	reqInOut := &types.CreateCubeSandboxReq{
		Request: &types.Request{},
	}
	require.NoError(t, applyTemplateRequest(templateReq, reqInOut))
	require.Equal(t, "erofs", sandboxspec.RootfsFormat(reqInOut))
	require.Equal(t, "erofs", reqInOut.Annotations[constants.CubeAnnotationRootfsFormat])
}

// A caller's own top-level format annotation is kept (merge only fills in
// keys the caller did not set), but it cannot hide the template's EROFS
// image: the format read back for scheduling is still erofs.
func TestApplyTemplateRequestCallerFormatCannotHideEROFSImage(t *testing.T) {
	templateReq := &types.CreateCubeSandboxReq{
		Request:     &types.Request{},
		Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: "erofs"},
		Containers: []*types.Container{{
			Image: &types.ImageSpec{Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: "erofs"}},
		}},
	}
	reqInOut := &types.CreateCubeSandboxReq{
		Request:     &types.Request{},
		Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: "ext4"},
	}
	require.NoError(t, applyTemplateRequest(templateReq, reqInOut))
	require.Equal(t, "ext4", reqInOut.Annotations[constants.CubeAnnotationRootfsFormat])
	require.Equal(t, "erofs", sandboxspec.RootfsFormat(reqInOut))
}

// An ext4 template must not introduce the annotation.
func TestApplyTemplateRequestExt4TemplateStaysExt4(t *testing.T) {
	templateReq := &types.CreateCubeSandboxReq{Request: &types.Request{}}
	reqInOut := &types.CreateCubeSandboxReq{Request: &types.Request{}}
	require.NoError(t, applyTemplateRequest(templateReq, reqInOut))
	require.Equal(t, "", sandboxspec.RootfsFormat(reqInOut))
}
