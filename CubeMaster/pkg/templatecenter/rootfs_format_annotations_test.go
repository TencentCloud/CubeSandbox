// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestGenerateTemplateCreateRequestEROFSAnnotations(t *testing.T) {
	req := &types.CreateTemplateFromImageReq{
		Request:           &types.Request{RequestID: "req-erofs-gen"},
		SourceImageRef:    "docker.io/library/nginx:latest",
		TemplateID:        "template-erofs-gen",
		WritableLayerSize: "20Gi",
		InstanceType:      "cubebox",
		NetworkType:       "tap",
	}
	artifact := erofsReadyArtifact(t, "rfs-erofs-gen")

	got, err := generateTemplateCreateRequest(context.Background(), req, artifact, DockerImageConfig{}, "http://master.example")
	require.NoError(t, err)

	imgAnn := got.Containers[0].Image.Annotations
	_, hasSHA := imgAnn[constants.CubeAnnotationRootfsArtifactSHA256]
	require.False(t, hasSHA, "an erofs image spec must not carry the ext4 sha256 annotation")
	_, hasDirect := imgAnn[constants.CubeAnnotationRootfsArtifactDirectURL]
	require.False(t, hasDirect)
	require.Equal(t, RootfsFormatEROFS, imgAnn[constants.CubeAnnotationRootfsFormat])
	require.NotEmpty(t, imgAnn[constants.CubeAnnotationRootfsManifestURL])
	require.Equal(t, artifact.RootfsManifestDigest, imgAnn[constants.CubeAnnotationRootfsManifestDigest])

	require.Equal(t, RootfsFormatEROFS, got.Annotations[constants.CubeAnnotationRootfsFormat],
		"the format must also be set on the top-level request annotations, so scheduling can read it there")
}

func TestGenerateTemplateCreateRequestExt4AnnotationsUnchanged(t *testing.T) {
	req := &types.CreateTemplateFromImageReq{
		Request:           &types.Request{RequestID: "req-ext4-gen"},
		SourceImageRef:    "docker.io/library/nginx:latest",
		TemplateID:        "template-ext4-gen",
		WritableLayerSize: "20Gi",
		InstanceType:      "cubebox",
		NetworkType:       "tap",
	}
	artifact := readyDistributeArtifact("rfs-ext4-gen")

	got, err := generateTemplateCreateRequest(context.Background(), req, artifact, DockerImageConfig{}, "http://master.example")
	require.NoError(t, err)

	imgAnn := got.Containers[0].Image.Annotations
	require.Equal(t, artifact.Ext4SHA256, imgAnn[constants.CubeAnnotationRootfsArtifactSHA256],
		"an ext4 image spec must keep its sha256 annotation")
	_, hasFormat := imgAnn[constants.CubeAnnotationRootfsFormat]
	require.False(t, hasFormat, "an ext4 artifact must not gain the erofs format/manifest annotations")
	_, hasTopFormat := got.Annotations[constants.CubeAnnotationRootfsFormat]
	require.False(t, hasTopFormat)
}
