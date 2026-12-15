// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandboxspec

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestRootfsFormat(t *testing.T) {
	cases := []struct {
		name string
		spec *sandboxtypes.CreateCubeSandboxReq
		want string
	}{
		{
			name: "nil spec",
			spec: nil,
			want: "",
		},
		{
			name: "top-level annotation erofs",
			spec: &sandboxtypes.CreateCubeSandboxReq{
				Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: " erofs "},
			},
			want: "erofs",
		},
		{
			name: "top-level annotation is case-insensitive",
			spec: &sandboxtypes.CreateCubeSandboxReq{
				Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: "EROFS"},
			},
			want: "erofs",
		},
		{
			name: "no top-level annotation falls back to container image annotation",
			spec: &sandboxtypes.CreateCubeSandboxReq{
				Containers: []*sandboxtypes.Container{{
					Image: &sandboxtypes.ImageSpec{
						Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: "erofs"},
					},
				}},
			},
			want: "erofs",
		},
		{
			name: "whitespace-only top-level annotation falls back to container",
			spec: &sandboxtypes.CreateCubeSandboxReq{
				Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: "   "},
				Containers: []*sandboxtypes.Container{{
					Image: &sandboxtypes.ImageSpec{
						Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: "erofs"},
					},
				}},
			},
			want: "erofs",
		},
		{
			name: "nil container and nil image are skipped without panicking",
			spec: &sandboxtypes.CreateCubeSandboxReq{
				Containers: []*sandboxtypes.Container{nil, {Image: nil}},
			},
			want: "",
		},
		{
			name: "top-level ext4 does not hide an erofs container image",
			spec: &sandboxtypes.CreateCubeSandboxReq{
				Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: "ext4"},
				Containers: []*sandboxtypes.Container{
					{Image: &sandboxtypes.ImageSpec{Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: "ext4"}}},
					{Image: &sandboxtypes.ImageSpec{Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: "erofs"}}},
				},
			},
			want: "erofs",
		},
		{
			name: "explicit ext4 resolves to empty",
			spec: &sandboxtypes.CreateCubeSandboxReq{
				Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: "ext4"},
			},
			want: "",
		},
		{
			name: "unrecognized value resolves to empty",
			spec: &sandboxtypes.CreateCubeSandboxReq{
				Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: "btrfs"},
			},
			want: "",
		},
		{
			name: "no annotations anywhere returns empty",
			spec: &sandboxtypes.CreateCubeSandboxReq{},
			want: "",
		},
		{
			name: "unrelated annotation keys are ignored",
			spec: &sandboxtypes.CreateCubeSandboxReq{
				Annotations: map[string]string{"other": "erofs"},
			},
			want: "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, RootfsFormat(c.spec))
		})
	}
}
