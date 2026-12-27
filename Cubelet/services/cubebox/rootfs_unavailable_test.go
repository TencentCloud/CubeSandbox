// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

func TestReportsPluginVolumeAttach(t *testing.T) {
	require.False(t, reportsPluginVolumeAttach(&cubebox.RunCubeSandboxRequest{}))
	require.True(t, reportsPluginVolumeAttach(&cubebox.RunCubeSandboxRequest{
		Annotations: map[string]string{cubebox.AnnotationPluginVolumeSources: `[{"name":"a"}]`},
	}))
	require.True(t, reportsPluginVolumeAttach(resumeCreateRequest("sb-attach")))
}

func TestEnsureRootfsBeforeVolumeAttachSkipsWithoutReservation(t *testing.T) {
	origFn := ensurePmemRootfsFn
	t.Cleanup(func() { ensurePmemRootfsFn = origFn })
	calls := 0
	ensurePmemRootfsFn = func(context.Context, string, string) error { calls++; return nil }

	req := &cubebox.RunCubeSandboxRequest{
		InstanceType: "cubebox",
		Containers: []*cubebox.ContainerConfig{{
			Name:  "main",
			Image: &cubeimages.ImageSpec{Image: "artifact-1", StorageMedia: cubeimages.ImageStorageMediaType_ext4.String()},
		}},
	}
	require.NoError(t, ensureRootfsBeforeVolumeAttach(context.Background(), req))
	require.Zero(t, calls, "a create with no plugin-volume reservation must not prepare any rootfs up front")
}

func TestEnsureRootfsBeforeVolumeAttachOnlyChecksExt4Containers(t *testing.T) {
	origFn := ensurePmemRootfsFn
	t.Cleanup(func() { ensurePmemRootfsFn = origFn })
	type call struct {
		instanceType, imageRef string
		spec                   *cubeimages.ImageSpec
	}
	var calls []call
	ensurePmemRootfsFn = func(ctx context.Context, instanceType, imageRef string) error {
		calls = append(calls, call{instanceType, imageRef, constants.GetImageSpec(ctx)})
		return nil
	}

	req := &cubebox.RunCubeSandboxRequest{
		InstanceType: "shim-vm",
		Annotations:  map[string]string{cubebox.AnnotationPluginVolumeSources: `[{"name":"shared","driver":"s3"}]`},
		Containers: []*cubebox.ContainerConfig{
			{Name: "docker-sidecar", Image: &cubeimages.ImageSpec{Image: "docker-image", StorageMedia: cubeimages.ImageStorageMediaType_docker.String()}},
			{Name: "main", Image: &cubeimages.ImageSpec{Image: "ext4-artifact", StorageMedia: cubeimages.ImageStorageMediaType_ext4.String()}},
		},
	}
	require.NoError(t, ensureRootfsBeforeVolumeAttach(context.Background(), req))
	require.Len(t, calls, 1, "only the ext4 container should be prepared")
	require.Equal(t, "shim-vm", calls[0].instanceType)
	require.Equal(t, "ext4-artifact", calls[0].imageRef)
	require.NotNil(t, calls[0].spec)
	require.Equal(t, "ext4-artifact", calls[0].spec.GetImage())
}

func TestEnsureRootfsBeforeVolumeAttachChecksEveryExt4Container(t *testing.T) {
	origFn := ensurePmemRootfsFn
	t.Cleanup(func() { ensurePmemRootfsFn = origFn })
	var imageRefs []string
	ensurePmemRootfsFn = func(_ context.Context, _ string, imageRef string) error {
		imageRefs = append(imageRefs, imageRef)
		return nil
	}

	req := resumeCreateRequest("sb-multi")
	req.Containers = []*cubebox.ContainerConfig{
		{Name: "a", Image: &cubeimages.ImageSpec{Image: "artifact-a", StorageMedia: cubeimages.ImageStorageMediaType_ext4.String()}},
		{Name: "b", Image: &cubeimages.ImageSpec{Image: "artifact-b", StorageMedia: cubeimages.ImageStorageMediaType_ext4.String()}},
	}
	require.NoError(t, ensureRootfsBeforeVolumeAttach(context.Background(), req))
	require.Equal(t, []string{"artifact-a", "artifact-b"}, imageRefs)
}

func TestEnsureRootfsBeforeVolumeAttachSkipsSharedImageVolumes(t *testing.T) {
	origFn := ensurePmemRootfsFn
	t.Cleanup(func() { ensurePmemRootfsFn = origFn })
	var imageRefs []string
	ensurePmemRootfsFn = func(_ context.Context, _ string, imageRef string) error {
		imageRefs = append(imageRefs, imageRef)
		return nil
	}

	// A resume of a Cubestor shared-image sandbox: the annotation the packed
	// spec carries routes the rootfs to an attached image volume, so nothing
	// must be prepared here even though the media type is ext4.
	req := resumeCreateRequest("sb-shared-image")
	req.Containers = []*cubebox.ContainerConfig{
		{Name: "sidecar", Image: &cubeimages.ImageSpec{Image: "docker-image", StorageMedia: cubeimages.ImageStorageMediaType_docker.String()}},
		{Name: "shared", Image: &cubeimages.ImageSpec{
			Image:        "artifact-shared",
			StorageMedia: cubeimages.ImageStorageMediaType_ext4.String(),
			Annotations:  map[string]string{constants.MasterAnnotationRootfsImageVolume: "cubestor-artifact-shared"},
		}},
		{Name: "pmem", Image: &cubeimages.ImageSpec{Image: "artifact-pmem", StorageMedia: cubeimages.ImageStorageMediaType_ext4.String()}},
	}
	require.NoError(t, ensureRootfsBeforeVolumeAttach(context.Background(), req))
	require.Equal(t, []string{"artifact-pmem"}, imageRefs,
		"an ext4 rootfs served by a shared image volume must not be prepared as a pmem artifact")
}

func TestEnsureRootfsBeforeVolumeAttachReturnsFirstFailure(t *testing.T) {
	origFn := ensurePmemRootfsFn
	t.Cleanup(func() { ensurePmemRootfsFn = origFn })
	wantErr := errors.New("rootfs unavailable")
	calls := 0
	ensurePmemRootfsFn = func(context.Context, string, string) error {
		calls++
		if calls == 1 {
			return wantErr
		}
		t.Fatal("must stop at the first failing container")
		return nil
	}

	req := resumeCreateRequest("sb-fail")
	req.Containers = []*cubebox.ContainerConfig{
		{Name: "a", Image: &cubeimages.ImageSpec{Image: "artifact-a", StorageMedia: cubeimages.ImageStorageMediaType_ext4.String()}},
		{Name: "b", Image: &cubeimages.ImageSpec{Image: "artifact-b", StorageMedia: cubeimages.ImageStorageMediaType_ext4.String()}},
	}
	err := ensureRootfsBeforeVolumeAttach(context.Background(), req)
	require.ErrorIs(t, err, wantErr)
	require.Equal(t, 1, calls)
}
