// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"testing"

	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/virtiofs"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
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

func TestGenContainerAnnotationReqStripsShimRPCTimeout(t *testing.T) {
	key := constants.AnnotationsShimRPCTimeout
	c := &cubebox.ContainerConfig{Annotations: map[string]string{
		key: "600000",
		"x": "y",
	}}
	ci := &cubeboxstore.Container{Metadata: cubeboxstore.Metadata{SandboxID: "sb"}}

	spec := &oci.Spec{}
	require.NoError(t, genContainerAnnotationReq(context.Background(), c, ci)(
		context.Background(), nil, &containers.Container{}, spec))
	require.NotContains(t, spec.Annotations, key)
	require.Equal(t, "y", spec.Annotations["x"])
}

func TestWithCubeFsAnnotationStripsShimRPCTimeout(t *testing.T) {
	key := constants.AnnotationsShimRPCTimeout
	box := &cubeboxstore.CubeBox{}
	box.AddContainer(&cubeboxstore.Container{
		Metadata: cubeboxstore.Metadata{
			ID:        "sb",
			SandboxID: "sb",
			Annotations: map[string]string{
				key: "600000",
				"x": "y",
			},
		},
		IsPod:          true,
		CubeRootfsInfo: &virtiofs.CubeRootfsInfo{},
	})

	opts, err := WithCubeFsAnnotation(context.Background(), &cubebox.RunCubeSandboxRequest{}, box)
	require.NoError(t, err)
	spec := &oci.Spec{}
	for _, opt := range opts {
		require.NoError(t, opt(context.Background(), nil, &containers.Container{}, spec))
	}
	require.NotContains(t, spec.Annotations, key)
	require.Equal(t, "y", spec.Annotations["x"])
}
