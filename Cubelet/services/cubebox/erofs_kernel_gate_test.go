// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubelet/versioninfo"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

func withErofsKernelGateFns(t *testing.T, probe *versioninfo.RootfsFormatProbe, variant, digest string) {
	t.Helper()
	origProbe, origActive := erofsKernelProbeFn, activeKernelFn
	t.Cleanup(func() { erofsKernelProbeFn, activeKernelFn = origProbe, origActive })
	erofsKernelProbeFn = func() *versioninfo.RootfsFormatProbe { return probe }
	activeKernelFn = func() (string, string) { return variant, digest }
}

func noInventoryKernels() []string { return nil }

func erofsContainer(imageID string, annotations map[string]string) *cubebox.ContainerConfig {
	return &cubebox.ContainerConfig{
		Name:  "main",
		Image: &cubeimages.ImageSpec{Image: imageID, StorageMedia: cubeimages.ImageStorageMediaType_ext4.String(), Annotations: annotations},
	}
}

func erofsFormatAnnotation(v string) map[string]string {
	return map[string]string{constants.MasterAnnotationRootfsFormat: v}
}

// --- requestMapsEROFS ---

func TestRequestMapsEROFS(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  *cubebox.RunCubeSandboxRequest
		want bool
	}{
		{
			name: "ext4 media with erofs format",
			req:  &cubebox.RunCubeSandboxRequest{Containers: []*cubebox.ContainerConfig{erofsContainer("tpl-1", erofsFormatAnnotation("erofs"))}},
			want: true,
		},
		{
			name: "format is case-insensitive",
			req:  &cubebox.RunCubeSandboxRequest{Containers: []*cubebox.ContainerConfig{erofsContainer("tpl-1", erofsFormatAnnotation("ErOfS"))}},
			want: true,
		},
		{
			name: "docker media with erofs format annotation is not a rootfs",
			req: &cubebox.RunCubeSandboxRequest{Containers: []*cubebox.ContainerConfig{{
				Name:  "sidecar",
				Image: &cubeimages.ImageSpec{Image: "img", StorageMedia: cubeimages.ImageStorageMediaType_docker.String(), Annotations: erofsFormatAnnotation("erofs")},
			}}},
			want: false,
		},
		{
			name: "ext4 media without the format annotation",
			req:  &cubebox.RunCubeSandboxRequest{Containers: []*cubebox.ContainerConfig{erofsContainer("tpl-1", nil)}},
			want: false,
		},
		{
			name: "no containers",
			req:  &cubebox.RunCubeSandboxRequest{},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, requestMapsEROFS(tc.req))
		})
	}
}

// --- checkEROFSKernel ---

func erofsRequest(annotations map[string]string) *cubebox.RunCubeSandboxRequest {
	return &cubebox.RunCubeSandboxRequest{
		Containers:  []*cubebox.ContainerConfig{erofsContainer("tpl-1", erofsFormatAnnotation("erofs"))},
		Annotations: annotations,
	}
}

func TestCheckEROFSKernelSkipsNonEROFSRequestsWithoutCallingTheProbe(t *testing.T) {
	calledProbe := false
	origProbe, origActive := erofsKernelProbeFn, activeKernelFn
	t.Cleanup(func() { erofsKernelProbeFn, activeKernelFn = origProbe, origActive })
	erofsKernelProbeFn = func() *versioninfo.RootfsFormatProbe {
		calledProbe = true
		return &versioninfo.RootfsFormatProbe{}
	}
	activeKernelFn = func() (string, string) {
		t.Fatal("must not read the active kernel for a non-EROFS request")
		return "", ""
	}

	req := &cubebox.RunCubeSandboxRequest{Containers: []*cubebox.ContainerConfig{erofsContainer("tpl-1", nil)}}
	require.NoError(t, checkEROFSKernel(req))
	require.False(t, calledProbe, "a non-EROFS request must never consult the kernel probe")
}

func TestCheckEROFSKernelBoundKeyVerified(t *testing.T) {
	digest := "sha256:" + repeatHex("a")
	probe := &versioninfo.RootfsFormatProbe{Kernels: map[string]string{digest: "verified"}, InventoryKernelKeys: noInventoryKernels}
	withErofsKernelGateFns(t, probe, "", "")

	req := erofsRequest(map[string]string{constants.MasterAnnotationComponentCubeKernelVersion: "sha256-" + repeatHex("a")[:12]})
	require.NoError(t, checkEROFSKernel(req))
}

func TestCheckEROFSKernelBoundKeyNotVerifiedNamesTheBinding(t *testing.T) {
	probe := &versioninfo.RootfsFormatProbe{Kernels: map[string]string{}, InventoryKernelKeys: noInventoryKernels}
	withErofsKernelGateFns(t, probe, "", "")

	binding := "sha256-" + repeatHex("b")[:12]
	req := erofsRequest(map[string]string{constants.MasterAnnotationComponentCubeKernelVersion: binding})
	err := checkEROFSKernel(req)
	require.Error(t, err)
	require.True(t, ret.IsErrorCode(err, errorcode.ErrorCode_RootfsUnavailable))
	require.Contains(t, err.Error(), binding)
}

func TestCheckEROFSKernelBoundFullDigestMatchedOnTheDigest(t *testing.T) {
	digest := "sha256:" + repeatHex("c")
	probe := &versioninfo.RootfsFormatProbe{Kernels: map[string]string{digest: "verified"}, InventoryKernelKeys: noInventoryKernels}
	withErofsKernelGateFns(t, probe, "", "")

	binding := "sha256-" + repeatHex("c")[:12] + "@" + digest
	req := erofsRequest(map[string]string{constants.MasterAnnotationComponentCubeKernelVersion: binding})
	require.NoError(t, checkEROFSKernel(req))
}

// A binding that carries the full digest is checked against that digest, not
// against the inventory key: an unverified digest fails even if its 12 hex
// digit key happens to collide with a key of some other, verified digest.
func TestCheckEROFSKernelBoundFullDigestUnverifiedFailsEvenIfItsKeyMatchesAnotherVerifiedDigest(t *testing.T) {
	verifiedDigest := "sha256:" + repeatHex("d")
	unverifiedDigest := "sha256:" + repeatHex("d")[:12] + repeatHex("e")[12:] // same first 12 hex digits as verifiedDigest.
	require.Equal(t, verifiedDigest[:len("sha256:")+12], unverifiedDigest[:len("sha256:")+12], "test setup: the two digests must share their first 12 hex digits")
	require.NotEqual(t, verifiedDigest, unverifiedDigest)

	probe := &versioninfo.RootfsFormatProbe{Kernels: map[string]string{verifiedDigest: "verified"}, InventoryKernelKeys: noInventoryKernels}
	withErofsKernelGateFns(t, probe, "", "")

	binding := "sha256-" + repeatHex("d")[:12] + "@" + unverifiedDigest
	req := erofsRequest(map[string]string{constants.MasterAnnotationComponentCubeKernelVersion: binding})
	err := checkEROFSKernel(req)
	require.Error(t, err)
	require.True(t, ret.IsErrorCode(err, errorcode.ErrorCode_RootfsUnavailable))
}

func TestCheckEROFSKernelNoBindingActiveKernelVerified(t *testing.T) {
	digest := "sha256:" + repeatHex("f")
	probe := &versioninfo.RootfsFormatProbe{Kernels: map[string]string{digest: "verified"}, InventoryKernelKeys: noInventoryKernels}
	withErofsKernelGateFns(t, probe, "bm", digest)

	require.NoError(t, checkEROFSKernel(erofsRequest(nil)))
}

func TestCheckEROFSKernelNoBindingActiveKernelUnverifiedNamesIt(t *testing.T) {
	probe := &versioninfo.RootfsFormatProbe{Kernels: map[string]string{}, InventoryKernelKeys: noInventoryKernels}
	digest := "sha256:" + repeatHex("1")
	withErofsKernelGateFns(t, probe, "bm", digest)

	err := checkEROFSKernel(erofsRequest(nil))
	require.Error(t, err)
	require.True(t, ret.IsErrorCode(err, errorcode.ErrorCode_RootfsUnavailable))
	require.Contains(t, err.Error(), digest)
}

func TestCheckEROFSKernelNoBindingActiveKernelUnidentified(t *testing.T) {
	probe := &versioninfo.RootfsFormatProbe{Kernels: map[string]string{}, InventoryKernelKeys: noInventoryKernels}
	withErofsKernelGateFns(t, probe, "", "")

	err := checkEROFSKernel(erofsRequest(nil))
	require.Error(t, err)
	require.True(t, ret.IsErrorCode(err, errorcode.ErrorCode_RootfsUnavailable))
	require.Contains(t, err.Error(), "cannot be identified")
}

// --- bare "sha256:<64 hex>" bindings ---

func TestBoundKernelDigest(t *testing.T) {
	valid := "sha256:" + repeatHex("a")
	for _, tc := range []struct {
		name    string
		binding string
		want    string
	}{
		{name: "bare digest", binding: valid, want: valid},
		{name: "bare digest uppercase", binding: strings.ToUpper(valid), want: valid},
		{name: "key at digest", binding: "sha256-" + repeatHex("a")[:12] + "@" + valid, want: valid},
		{name: "key at digest uppercase", binding: strings.ToUpper("sha256-" + repeatHex("a")[:12] + "@" + valid), want: valid},
		{name: "key only, no digest", binding: "sha256-" + repeatHex("a")[:12], want: ""},
		{name: "empty", binding: "", want: ""},
		{name: "wrong length (63 hex)", binding: "sha256:" + repeatHex("a")[:63], want: ""},
		{name: "wrong length (65 hex)", binding: "sha256:" + repeatHex("a") + "a", want: ""},
		{name: "non-hex character", binding: "sha256:" + repeatHex("a")[:63] + "g", want: ""},
		{name: "wrong prefix", binding: "md5:" + repeatHex("a"), want: ""},
		{name: "at with no digest after it", binding: "sha256-" + repeatHex("a")[:12] + "@", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, boundKernelDigest(tc.binding))
		})
	}
}

func TestCheckEROFSKernelBareDigestBindingVerified(t *testing.T) {
	digest := "sha256:" + repeatHex("2")
	probe := &versioninfo.RootfsFormatProbe{Kernels: map[string]string{digest: "verified"}, InventoryKernelKeys: noInventoryKernels}
	withErofsKernelGateFns(t, probe, "", "")

	req := erofsRequest(map[string]string{constants.MasterAnnotationComponentCubeKernelVersion: digest})
	require.NoError(t, checkEROFSKernel(req))
}

// A bare digest binding is matched on the full digest, not the inventory
// key: an unverified digest fails even if its first 12 hex digits match a
// verified digest.
func TestCheckEROFSKernelBareDigestBindingUnverifiedFailsEvenIfItsKeyMatchesAnotherVerifiedDigest(t *testing.T) {
	verifiedDigest := "sha256:" + repeatHex("3")
	unverifiedDigest := "sha256:" + repeatHex("3")[:12] + repeatHex("4")[12:]
	require.Equal(t, verifiedDigest[:len("sha256:")+12], unverifiedDigest[:len("sha256:")+12], "test setup: the two digests must share their first 12 hex digits")
	require.NotEqual(t, verifiedDigest, unverifiedDigest)

	probe := &versioninfo.RootfsFormatProbe{Kernels: map[string]string{verifiedDigest: "verified"}, InventoryKernelKeys: noInventoryKernels}
	withErofsKernelGateFns(t, probe, "", "")

	req := erofsRequest(map[string]string{constants.MasterAnnotationComponentCubeKernelVersion: unverifiedDigest})
	err := checkEROFSKernel(req)
	require.Error(t, err)
	require.True(t, ret.IsErrorCode(err, errorcode.ErrorCode_RootfsUnavailable))
}

// --- IsCreateSnapshot: a template snapshot create boots the active kernel,
// ignoring the binding ---

// createSnapshotAnnotations marks a request as a create-snapshot the way
// workflow.CreateContext.IsCreateSnapshot checks: appsnapshot.create=true
// plus a snapshot template id (also requires instance type cubebox, set on
// the request directly).
func createSnapshotAnnotations(extra map[string]string) map[string]string {
	ann := map[string]string{
		constants.MasterAnnotationsAppSnapshotCreate:    "true",
		constants.MasterAnnotationAppSnapshotTemplateID: "tpl-snap-1",
	}
	for k, v := range extra {
		ann[k] = v
	}
	return ann
}

func erofsCreateSnapshotRequest(annotations map[string]string) *cubebox.RunCubeSandboxRequest {
	req := erofsRequest(annotations)
	req.InstanceType = cubebox.InstanceType_cubebox.String()
	return req
}

func TestCheckEROFSKernelCreateSnapshotIgnoresAVerifiedBindingWhenActiveIsUnverified(t *testing.T) {
	boundDigest := "sha256:" + repeatHex("5")
	activeDigest := "sha256:" + repeatHex("6")
	probe := &versioninfo.RootfsFormatProbe{Kernels: map[string]string{boundDigest: "verified"}, InventoryKernelKeys: noInventoryKernels}
	withErofsKernelGateFns(t, probe, "bm", activeDigest)

	req := erofsCreateSnapshotRequest(createSnapshotAnnotations(map[string]string{
		constants.MasterAnnotationComponentCubeKernelVersion: boundDigest,
	}))
	err := checkEROFSKernel(req)
	require.Error(t, err)
	require.True(t, ret.IsErrorCode(err, errorcode.ErrorCode_RootfsUnavailable))
	require.Contains(t, err.Error(), "a template snapshot boots the active kernel")
	require.Contains(t, err.Error(), activeDigest)
}

func TestCheckEROFSKernelCreateSnapshotUsesActiveEvenWithAnUnverifiedBinding(t *testing.T) {
	boundDigest := "sha256:" + repeatHex("7")
	activeDigest := "sha256:" + repeatHex("8")
	probe := &versioninfo.RootfsFormatProbe{Kernels: map[string]string{activeDigest: "verified"}, InventoryKernelKeys: noInventoryKernels}
	withErofsKernelGateFns(t, probe, "bm", activeDigest)

	req := erofsCreateSnapshotRequest(createSnapshotAnnotations(map[string]string{
		constants.MasterAnnotationComponentCubeKernelVersion: boundDigest,
	}))
	require.NoError(t, checkEROFSKernel(req))
}

// appsnapshot.create=true alone, without a snapshot template id, is not a
// create-snapshot (IsCreateSnapshot requires both), so the binding still
// decides.
func TestCheckEROFSKernelAppSnapshotCreateWithoutTemplateIDStillUsesTheBinding(t *testing.T) {
	boundDigest := "sha256:" + repeatHex("0")
	probe := &versioninfo.RootfsFormatProbe{Kernels: map[string]string{boundDigest: "verified"}, InventoryKernelKeys: noInventoryKernels}
	// The active kernel is deliberately left unverified/unidentified: if
	// IsCreateSnapshot were (wrongly) true here, this would fail instead.
	withErofsKernelGateFns(t, probe, "", "")

	req := erofsCreateSnapshotRequest(map[string]string{
		constants.MasterAnnotationsAppSnapshotCreate:         "true",
		constants.MasterAnnotationComponentCubeKernelVersion: boundDigest,
	})
	require.NoError(t, checkEROFSKernel(req))
}

func repeatHex(s string) string {
	out := make([]byte, 0, 64)
	for len(out) < 64 {
		out = append(out, s...)
	}
	return string(out[:64])
}

// A real Create request for an EROFS template whose kernel is not verified
// fails before admission or any plugin volume attach: no cubeboxMgr, flow or
// NUMA machinery is ever reached, since checkEROFSKernel runs right after
// parseCommitSnapshotMode and before createInfo is built.
func TestCreateFailsWithRootfsUnavailableForAnUnverifiedEROFSKernel(t *testing.T) {
	probe := &versioninfo.RootfsFormatProbe{Kernels: map[string]string{}, InventoryKernelKeys: noInventoryKernels}
	withErofsKernelGateFns(t, probe, "bm", "sha256:"+repeatHex("9"))

	req := &cubebox.RunCubeSandboxRequest{
		Containers: []*cubebox.ContainerConfig{{
			Name:      "main",
			Resources: &cubebox.Resource{Cpu: "1", Mem: "512Mi"},
			Image:     &cubeimages.ImageSpec{Image: "tpl-1", StorageMedia: cubeimages.ImageStorageMediaType_ext4.String(), Annotations: erofsFormatAnnotation("erofs")},
		}},
		Annotations: map[string]string{cubebox.AnnotationPluginVolumeSources: `[{"name":"shared"}]`},
	}

	s := &service{}
	rsp, err := s.Create(context.Background(), req)

	require.NoError(t, err)
	require.Equal(t, errorcode.ErrorCode_RootfsUnavailable, rsp.Ret.RetCode)
	require.Equal(t, "true", string(rsp.ExtInfo[cubebox.ExtResumeRootfsUnavailable]))
	require.Equal(t, "true", string(rsp.ExtInfo[cubebox.ExtVolumeAttachNotStarted]),
		"a request carrying plugin volume sources must also mark ExtVolumeAttachNotStarted")
}
