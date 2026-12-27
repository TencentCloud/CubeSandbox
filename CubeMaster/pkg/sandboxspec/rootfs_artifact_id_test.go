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

func TestRootfsArtifactID(t *testing.T) {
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
			name: "top-level annotation wins over container image annotation",
			spec: &sandboxtypes.CreateCubeSandboxReq{
				Annotations: map[string]string{constants.CubeAnnotationRootfsArtifactID: " rfs-top "},
				Containers: []*sandboxtypes.Container{{
					Image: &sandboxtypes.ImageSpec{
						Annotations: map[string]string{constants.CubeAnnotationRootfsArtifactID: "rfs-image"},
					},
				}},
			},
			want: "rfs-top",
		},
		{
			name: "whitespace-only top-level annotation falls back to container image",
			spec: &sandboxtypes.CreateCubeSandboxReq{
				Annotations: map[string]string{constants.CubeAnnotationRootfsArtifactID: "   "},
				Containers: []*sandboxtypes.Container{{
					Image: &sandboxtypes.ImageSpec{
						Annotations: map[string]string{constants.CubeAnnotationRootfsArtifactID: " rfs-image "},
					},
				}},
			},
			want: "rfs-image",
		},
		{
			name: "no top-level annotation uses first non-empty container image annotation",
			spec: &sandboxtypes.CreateCubeSandboxReq{
				Containers: []*sandboxtypes.Container{
					nil,
					{Image: nil},
					{Image: &sandboxtypes.ImageSpec{Annotations: map[string]string{constants.CubeAnnotationRootfsArtifactID: "  "}}},
					{Image: &sandboxtypes.ImageSpec{Annotations: map[string]string{constants.CubeAnnotationRootfsArtifactID: " rfs-second "}}},
					{Image: &sandboxtypes.ImageSpec{Annotations: map[string]string{constants.CubeAnnotationRootfsArtifactID: "rfs-third"}}},
				},
			},
			want: "rfs-second",
		},
		{
			name: "nil container and nil image are skipped without panicking",
			spec: &sandboxtypes.CreateCubeSandboxReq{
				Containers: []*sandboxtypes.Container{nil, {Image: nil}},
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
				Annotations: map[string]string{"other": "rfs-unrelated"},
				Containers: []*sandboxtypes.Container{{
					Image: &sandboxtypes.ImageSpec{Annotations: map[string]string{"other": "rfs-unrelated-2"}},
				}},
			},
			want: "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, RootfsArtifactID(c.spec))
		})
	}
}
