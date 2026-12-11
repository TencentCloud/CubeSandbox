// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"testing"

	"github.com/containerd/containerd/v2/core/containers"
	jsoniter "github.com/json-iterator/go"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/disk"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

type stubSharedImageCbriManager struct {
	*fakeDestroyCbriManager
}

func (*stubSharedImageCbriManager) GetPassthroughMounts(context.Context, *workflow.CreateContext) ([]specs.Mount, error) {
	return nil, nil
}

func TestPrepareContainerFilesCubestorSharedImageAttachesPmem(t *testing.T) {
	origAttach := storage.AttachCubestorImageVolume
	defer func() { storage.AttachCubestorImageVolume = origAttach }()

	var attachedVol string
	storage.AttachCubestorImageVolume = func(_ context.Context, volName string) (string, uint64, error) {
		attachedVol = volName
		return "/dev/nbd9", 2 << 30, nil
	}

	l := &local{cbriManager: &stubSharedImageCbriManager{}}
	req := &cubebox.RunCubeSandboxRequest{
		InstanceType: "cubebox",
	}
	containerReq := &cubebox.ContainerConfig{
		Id:   "ctr-0",
		Name: "cubebox-name-0",
		Image: &cubeimages.ImageSpec{
			Image:        "rfs-shared",
			StorageMedia: cubeimages.ImageStorageMediaType_ext4.String(),
			Annotations: map[string]string{
				constants.MasterAnnotationRootfsImageVolume: "img-rfs-shared",
			},
		},
	}
	sb := &cubeboxstore.CubeBox{}
	sb.AddContainer(&cubeboxstore.Container{
		Metadata:        cubeboxstore.Metadata{ID: "ctr-0", Name: "cubebox-name-0"},
		IsPod:           true,
		RequestIndex:    0,
		RequestIndexSet: true,
	})
	flowOpts := &workflow.CreateContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: "sb-cubestor-img"},
		ReqInfo:          req,
		StorageInfo: &storage.StorageInfo{
			Volumes: map[string]*storage.BackendFileInfo{
				"cube_rootfs_rw": {
					Name:       "cube_rootfs_rw",
					FilePath:   "/dev/nbd1",
					Type:       "ext4",
					SourcePath: "disk",
					SizeLimit:  4 << 30,
				},
			},
		},
	}

	require.NoError(t, l.prepareContainerFiles(context.Background(), sb, containerReq, flowOpts, 0))
	require.Equal(t, "img-rfs-shared", attachedVol)

	ci, err := sb.Get("ctr-0")
	require.NoError(t, err)
	require.Equal(t, "/dev/nbd9", ci.CubeRootfsInfo.PmemFile)
	require.Equal(t, int64(2<<30), ci.CubeRootfsInfo.PmemSize)
	require.Nil(t, ci.CubeRootfsInfo.ErofsImage)

	// Verify cube.rootfs.info JSON carries pmem_file and omits PmemSize (json:"-").
	rootfsJSON, err := jsoniter.MarshalToString(ci.CubeRootfsInfo)
	require.NoError(t, err)
	require.Contains(t, rootfsJSON, `"/dev/nbd9"`)
	require.NotContains(t, rootfsJSON, "PmemSize")

	// Verify cube.disk only contains the writable rootfs disk (vda), no readonly vdb.
	specOpts, err := l.genStorageMediumDefaultAnnotationOpt(context.Background(), flowOpts, sb)
	require.NoError(t, err)
	spec := &specs.Spec{}
	for _, opt := range specOpts {
		require.NoError(t, opt(context.Background(), nil, &containers.Container{}, spec))
	}
	var disks []disk.CubeDiskConfig
	require.NoError(t, jsoniter.UnmarshalFromString(spec.Annotations[constants.AnnotationsMountListKey], &disks))
	require.Len(t, disks, 1)
	require.Equal(t, "/dev/nbd1", disks[0].HostPath)
}

func TestEnsureCubestorSharedImageVolumesDeduplicatesAndCallsEnsure(t *testing.T) {
	origEnsure := storage.EnsureCubestorImageVolume
	defer func() { storage.EnsureCubestorImageVolume = origEnsure }()

	var called []string
	storage.EnsureCubestorImageVolume = func(_ context.Context, volName string, fetch func(context.Context, string) error) error {
		require.NotNil(t, fetch)
		called = append(called, volName)
		return nil
	}

	imgAnn := map[string]string{constants.MasterAnnotationRootfsImageVolume: "img-rfs-1"}
	req := &cubebox.RunCubeSandboxRequest{
		Containers: []*cubebox.ContainerConfig{
			{Image: &cubeimages.ImageSpec{Image: "rfs-1", StorageMedia: cubeimages.ImageStorageMediaType_ext4.String(), Annotations: imgAnn}},
			{Image: &cubeimages.ImageSpec{Image: "rfs-1", StorageMedia: cubeimages.ImageStorageMediaType_ext4.String(), Annotations: imgAnn}},
		},
	}
	require.NoError(t, ensureCubestorSharedImageVolumes(context.Background(), req))
	require.Equal(t, []string{"img-rfs-1"}, called)
}
