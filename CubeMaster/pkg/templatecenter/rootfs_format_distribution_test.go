// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"sync"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/nodemeta"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	imagev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

func capableNode(id, ip string) *node.Node {
	return &node.Node{InsID: id, IP: ip, Versions: []node.ComponentVersion{
		{Component: nodemeta.ComponentCubeletRootfsFormats, Version: "ext4,erofs"},
	}}
}

func incapableNode(id, ip string) *node.Node {
	return &node.Node{InsID: id, IP: ip} // no capability reported: ext4 only
}

// --- filterTargetsForRootfsFormat (pure function) -----------------------

func TestFilterTargetsForRootfsFormatExt4KeepsEveryNode(t *testing.T) {
	targets := []*node.Node{capableNode("n1", "10.0.0.1"), incapableNode("n2", "10.0.0.2"), nil}
	got, err := filterTargetsForRootfsFormat(context.Background(), RootfsFormatExt4, targets)
	require.NoError(t, err)
	require.Equal(t, targets, got, "an ext4 distribution must never filter anything, regardless of node capability")
}

func TestFilterTargetsForRootfsFormatEROFSExcludesUnsupported(t *testing.T) {
	cap1 := capableNode("n1", "10.0.0.1")
	incap := incapableNode("n2", "10.0.0.2")
	got, err := filterTargetsForRootfsFormat(context.Background(), RootfsFormatEROFS, []*node.Node{cap1, incap, nil})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "n1", got[0].ID())
}

func TestFilterTargetsForRootfsFormatNodeBecomesEligibleAfterReporting(t *testing.T) {
	id := incapableNode("n1", "10.0.0.1")
	got, err := filterTargetsForRootfsFormat(context.Background(), RootfsFormatEROFS, []*node.Node{id})
	require.ErrorIs(t, err, ErrNoRootfsFormatNodes, "a scope with no node reporting the format is an error, not an empty target set")
	require.Contains(t, err.Error(), "cubelet-rootfs-formats=erofs")
	require.Empty(t, got)

	nowCapable := capableNode("n1", "10.0.0.1")
	got, err = filterTargetsForRootfsFormat(context.Background(), RootfsFormatEROFS, []*node.Node{nowCapable})
	require.NoError(t, err)
	require.Len(t, got, 1, "the same node, once it reports the capability, becomes a target again")
}

// --- distributeRootfsArtifactToNodesCore excludes incapable nodes -------

func stubEROFSDistributeFanOut(t *testing.T, createImage func(ip string) (*imagev1.CreateImageRequestResponse, error)) *[]*imagev1.ImageSpec {
	t.Helper()
	var mu sync.Mutex
	var specs []*imagev1.ImageSpec
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(verifyArtifactServability, func(context.Context, *models.RootfsArtifact) error { return nil })
	patches.ApplyFunc(cubelet.GetCubeletAddr, func(ip string) string { return ip })
	patches.ApplyFunc(cubelet.CreateImage, func(_ context.Context, ip string, req *imagev1.CreateImageRequest) (*imagev1.CreateImageRequestResponse, error) {
		mu.Lock()
		specs = append(specs, req.Spec)
		mu.Unlock()
		return createImage(ip)
	})
	patches.ApplyFunc(UpsertReplica, func(context.Context, string, string, ReplicaStatus) error { return nil })
	patches.ApplyFunc(upsertArtifactNodePlacement, func(context.Context, string, string, string) error { return nil })
	return &specs
}

func TestDistributeRootfsArtifactToNodesCoreExcludesIncapableNodeForEROFS(t *testing.T) {
	specs := stubEROFSDistributeFanOut(t, func(string) (*imagev1.CreateImageRequestResponse, error) { return okCreateImage() })
	artifact := erofsReadyArtifact(t, "rfs-erofs-dist-filter")

	targets := []*node.Node{capableNode("n1", "10.0.0.1"), incapableNode("n2", "10.0.0.2")}
	_, expected, ready, failed, err := distributeRootfsArtifactToNodesCore(context.Background(),
		&types.CreateTemplateFromImageReq{InstanceType: "cubebox"}, &types.CreateCubeSandboxReq{InstanceType: "cubebox"},
		artifact, "tpl-erofs-filter", "job-erofs-filter", targets, replicaWriteOwner)
	require.NoError(t, err)
	require.EqualValues(t, 1, expected, "the incapable node must not be counted as an expected target")
	require.EqualValues(t, 1, ready)
	require.Zero(t, failed, "an excluded node must never be recorded as a failed replica")
	require.Len(t, *specs, 1, "CreateImage must be called for the capable node only")
}

func TestDistributeRootfsArtifactToNodesCoreExt4UnaffectedByFiltering(t *testing.T) {
	specs := stubEROFSDistributeFanOut(t, func(string) (*imagev1.CreateImageRequestResponse, error) { return okCreateImage() })
	artifact := readyDistributeArtifact("rfs-ext4-dist-nofilter")

	targets := []*node.Node{capableNode("n1", "10.0.0.1"), incapableNode("n2", "10.0.0.2")}
	_, expected, ready, failed, err := distributeRootfsArtifactToNodesCore(context.Background(),
		&types.CreateTemplateFromImageReq{InstanceType: "cubebox"}, &types.CreateCubeSandboxReq{InstanceType: "cubebox"},
		artifact, "tpl-ext4-nofilter", "job-ext4-nofilter", targets, replicaWriteOwner)
	require.NoError(t, err)
	require.EqualValues(t, 2, expected, "an ext4 distribution (CUBE_ROOTFS_FORMAT unset) must not filter any node")
	require.EqualValues(t, 2, ready)
	require.Zero(t, failed)
	require.Len(t, *specs, 2)
}

// --- distribution annotations --------------------------------------------

func TestDistributeEROFSAnnotationsNoSHA256OrDirectURL(t *testing.T) {
	specs := stubEROFSDistributeFanOut(t, func(string) (*imagev1.CreateImageRequestResponse, error) { return okCreateImage() })
	artifact := erofsReadyArtifact(t, "rfs-erofs-dist-ann")

	_, _, ready, _, err := distributeRootfsArtifactToNodesCore(context.Background(),
		&types.CreateTemplateFromImageReq{InstanceType: "cubebox"}, &types.CreateCubeSandboxReq{InstanceType: "cubebox"},
		artifact, "tpl-erofs-ann", "job-erofs-ann", []*node.Node{capableNode("n1", "10.0.0.1")}, replicaWriteOwner)
	require.NoError(t, err)
	require.EqualValues(t, 1, ready)
	require.Len(t, *specs, 1)
	ann := (*specs)[0].Annotations
	_, hasSHA := ann[constants.CubeAnnotationRootfsArtifactSHA256]
	require.False(t, hasSHA, "an erofs distribution must not send the ext4 sha256 annotation (it would be a layout digest compared as a file hash)")
	_, hasDirect := ann[constants.CubeAnnotationRootfsArtifactDirectURL]
	require.False(t, hasDirect, "an erofs artifact has no ext4 file for a direct download fast path")
	require.Equal(t, RootfsFormatEROFS, ann[constants.CubeAnnotationRootfsFormat])
	require.NotEmpty(t, ann[constants.CubeAnnotationRootfsManifestURL])
	require.Equal(t, artifact.RootfsManifestDigest, ann[constants.CubeAnnotationRootfsManifestDigest])
}

func TestDistributeExt4AnnotationsUnchanged(t *testing.T) {
	specs := stubEROFSDistributeFanOut(t, func(string) (*imagev1.CreateImageRequestResponse, error) { return okCreateImage() })
	artifact := readyDistributeArtifact("rfs-ext4-dist-ann")

	_, _, ready, _, err := distributeRootfsArtifactToNodesCore(context.Background(),
		&types.CreateTemplateFromImageReq{InstanceType: "cubebox"}, &types.CreateCubeSandboxReq{InstanceType: "cubebox"},
		artifact, "tpl-ext4-ann", "job-ext4-ann", []*node.Node{capableNode("n1", "10.0.0.1")}, replicaWriteOwner)
	require.NoError(t, err)
	require.EqualValues(t, 1, ready)
	require.Len(t, *specs, 1)
	ann := (*specs)[0].Annotations
	require.Equal(t, artifact.Ext4SHA256, ann[constants.CubeAnnotationRootfsArtifactSHA256], "ext4 distribution must keep sending the real sha256 annotation")
	_, hasFormat := ann[constants.CubeAnnotationRootfsFormat]
	require.False(t, hasFormat, "an ext4 distribution must not gain the format/manifest annotations")
}
