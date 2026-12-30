// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"testing"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/oci"
	jsoniter "github.com/json-iterator/go"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/require"

	cubeconfig "github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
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
	origAcquire := storage.AcquireCubestorImageVolume
	defer func() { storage.AcquireCubestorImageVolume = origAcquire }()

	var attachedVol, attachedSandbox string
	storage.AcquireCubestorImageVolume = func(_ context.Context, volName, sandboxID string) (string, uint64, error) {
		attachedVol = volName
		attachedSandbox = sandboxID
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
	sb := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-cubestor-img"}}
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
	require.Equal(t, "sb-cubestor-img", attachedSandbox)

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

func TestReleaseSandboxImagesOnCreateFailureRespectsShimLiveness(t *testing.T) {
	origRelease := storage.ReleaseSandboxCubestorImages
	defer func() { storage.ReleaseSandboxCubestorImages = origRelease }()

	var released []string
	storage.ReleaseSandboxCubestorImages = func(sandboxID string) {
		released = append(released, sandboxID)
	}

	// No error: must not release.
	releaseSandboxImagesOnCreateFailure(nil, &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-ok"}})
	require.Empty(t, released)

	// Error with a spawned shim or recorded pid: must not detach under live shim.
	sbSpawned := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-spawned"}}
	sbSpawned.Endpoint.ShimSpawned = true
	releaseSandboxImagesOnCreateFailure(context.DeadlineExceeded, sbSpawned)
	require.Empty(t, released)

	sbPid := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-pid"}}
	sbPid.Endpoint.Pid = 4242
	releaseSandboxImagesOnCreateFailure(context.DeadlineExceeded, sbPid)
	require.Empty(t, released)

	sbContainerPid := &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-ctr-pid"}}
	sbContainerPid.AddContainer(&cubeboxstore.Container{
		Metadata: cubeboxstore.Metadata{ID: "ctr-0"},
		Status:   cubeboxstore.StoreStatus(cubeboxstore.Status{Pid: 4243}),
	})
	releaseSandboxImagesOnCreateFailure(context.DeadlineExceeded, sbContainerPid)
	require.Empty(t, released)

	// Error before shim spawn (or after withdrawShimIntent cleared Endpoint):
	// must release even when Failover is false (e.g. Restart).
	releaseSandboxImagesOnCreateFailure(context.DeadlineExceeded, &cubeboxstore.CubeBox{Metadata: cubeboxstore.Metadata{ID: "sb-failed"}})
	require.Equal(t, []string{"sb-failed"}, released)
}

func (*stubSharedImageCbriManager) CreateSandbox(context.Context, *workflow.CreateContext) ([]oci.SpecOpts, error) {
	return nil, nil
}

type intentSaveContainer struct{ fakeContainerdContainer }

func (intentSaveContainer) Info(context.Context, ...containerd.InfoOpts) (containers.Container, error) {
	return containers.Container{}, context.Canceled
}

func TestCreateContainersReleasesSharedImageOnIntentSaveFailure(t *testing.T) {
	if config.GetConfig() == nil {
		_, err := config.Init("", true)
		require.NoError(t, err)
	}
	const id = "sb-restart"
	origAcquire, origRelease := storage.AcquireCubestorImageVolume, storage.ReleaseSandboxCubestorImages
	t.Cleanup(func() {
		storage.AcquireCubestorImageVolume, storage.ReleaseSandboxCubestorImages = origAcquire, origRelease
	})
	var acquired, released []string
	storage.AcquireCubestorImageVolume = func(_ context.Context, name, owner string) (string, uint64, error) {
		acquired = append(acquired, owner)
		return "/dev/nbd9", 2 << 30, nil
	}
	storage.ReleaseSandboxCubestorImages = func(owner string) { released = append(released, owner) }
	req := &cubebox.RunCubeSandboxRequest{
		InstanceType: "cubebox",
		Containers: []*cubebox.ContainerConfig{{
			Name:            "pod",
			SecurityContext: &cubebox.ContainerSecurityContext{ReadonlyRootfs: true},
			Image: &cubeimages.ImageSpec{
				Image: "rfs", StorageMedia: cubeimages.ImageStorageMediaType_ext4.String(),
				Annotations: map[string]string{constants.MasterAnnotationRootfsImageVolume: "img-rfs"},
			},
		}},
	}
	const runtimeType = "io.containerd.cube.v2.task"
	mgr := &fakeCubeboxAPI{}
	l := &local{
		config:        &CubeConfig{DefaultRuntimeName: "cube", Runtimes: map[string]cubeconfig.Runtime{"cube": {Type: runtimeType}}},
		cbriManager:   &stubSharedImageCbriManager{},
		cubeboxManger: mgr,
		newContainerFn: func(context.Context, string, ...containerd.NewContainerOpts) (containerd.Container, error) {
			// The initial create row succeeded. Fail the next Save, before NewTask.
			mgr.saveErr = context.DeadlineExceeded
			return intentSaveContainer{fakeContainerdContainer{onNewTask: func() { t.Fatal("unexpected NewTask") }}}, nil
		},
	}
	opts := &workflow.CreateContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: id},
		ReqInfo:          req, IsRestart: true, Failover: false,
	}
	ctx := constants.WithRuntimeType(namespaces.WithNamespace(context.Background(), namespaces.Default), runtimeType)
	err := l.createContainers(ctx, opts)
	require.ErrorContains(t, err, "record shim intent")
	require.Equal(t, []string{id}, acquired)
	require.Equal(t, []string{id}, released)
}
