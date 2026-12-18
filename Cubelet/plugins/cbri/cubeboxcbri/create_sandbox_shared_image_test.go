// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubeboxcbri

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/virtiofs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/controller/runtemplate/templatetypes"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

func sharedImageFlow(annotations map[string]string) *workflow.CreateContext {
	return &workflow.CreateContext{
		ReqInfo: &cubebox.RunCubeSandboxRequest{
			InstanceType: cubebox.InstanceType_cubebox.String(),
			Annotations:  annotations,
			Containers: []*cubebox.ContainerConfig{
				{
					Id:   "ctr-0",
					Name: "main",
					Image: &cubeimages.ImageSpec{
						Image:        "rfs-shared",
						StorageMedia: cubeimages.ImageStorageMediaType_ext4.String(),
						Annotations: map[string]string{
							constants.MasterAnnotationRootfsImageVolume: "img-rfs-shared",
						},
					},
				},
			},
		},
	}
}

func sharedImageBoxCtx(devPath string, size int64) context.Context {
	sb := &cubeboxstore.CubeBox{}
	sb.AddContainer(&cubeboxstore.Container{
		Metadata: cubeboxstore.Metadata{ID: "ctr-0", Name: "main"},
		IsPod:    true,
		CubeRootfsInfo: &virtiofs.CubeRootfsInfo{
			PmemFile: devPath,
			PmemSize: size,
		},
	})
	return cubeboxstore.WithCubeBox(context.Background(), sb)
}

func TestCreateSandboxSharedImageVolumeEmitsPmem(t *testing.T) {
	t.Parallel()

	plugin := newTestCubeboxPlugin(t)
	ctx := sharedImageBoxCtx("/dev/nbd9", 2<<30)
	specOpts, err := plugin.CreateSandbox(ctx, sharedImageFlow(nil))
	require.NoError(t, err)

	spec := applySpecOpts(t, ctx, specOpts)
	require.NotNil(t, spec.Root)
	require.Equal(t, plugin.config.BasePath, spec.Root.Path)
	var pmems []pmem.CubePmem
	require.NoError(t, json.Unmarshal([]byte(spec.Annotations[constants.AnnotationPmem]), &pmems))
	require.Equal(t, []pmem.CubePmem{{
		File:          "/dev/nbd9",
		DiscardWrites: true,
		SourceDir:     "/",
		FsType:        "ext4",
		Size:          2 << 30,
		ID:            constants.AnnotationPmemCubeBoxImageIDPrefix + "-0",
	}}, pmems)
}

func TestCreateSandboxSharedImageVolumeFailsWhenUnattached(t *testing.T) {
	t.Parallel()

	plugin := newTestCubeboxPlugin(t)
	_, err := plugin.CreateSandbox(context.Background(), sharedImageFlow(nil))
	require.Error(t, err)
	require.Contains(t, err.Error(), "not attached")
}

// On PVM hosts cube-kernel-scf/vmlinux points to vmlinux-pvm while the sibling
// cube-kernel-scf/version still holds the BM digest. CreateSandbox must prefer
// the content-addressed inventory kernel whose sibling version matches
// vmlinux-pvm so snapshots created with shared image volumes match on restore.
func TestCreateSandboxSharedImageVolumeResolvesPVMInventoryKernel(t *testing.T) {
	t.Parallel()

	plugin := newTestCubeboxPlugin(t)
	plugin.versionedBaseDir = t.TempDir()

	kernelDir := filepath.Join(plugin.config.BasePath, "cube-kernel-scf")
	require.NoError(t, os.MkdirAll(kernelDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(kernelDir, "vmlinux-bm"), []byte("bm"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(kernelDir, "vmlinux-pvm"), []byte("pvm"), 0o644))
	require.NoError(t, os.RemoveAll(filepath.Join(kernelDir, "vmlinux")))
	require.NoError(t, os.Symlink("vmlinux-pvm", filepath.Join(kernelDir, "vmlinux")))
	require.NoError(t, os.WriteFile(filepath.Join(kernelDir, "version"),
		[]byte("sha256:665d550c5eedb5652259156501032a82f8a7b2d52cfbbfc506cce5dda9f64bdf\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(kernelDir, "version.json"), []byte(`{
  "schema_version": 1,
  "variants": {
    "bm": {"version": "sha256-665d550c5eed", "digest_sha256": "sha256:665d550c5eedb5652259156501032a82f8a7b2d52cfbbfc506cce5dda9f64bdf"},
    "pvm": {"version": "sha256-10c21b61578a", "digest_sha256": "sha256:10c21b61578a0b1c814da7d8b27526c9d81f34f542e55cb93c8274676e16e4a0"}
  }
}`), 0o644))

	invDir := filepath.Join(plugin.versionedBaseDir, string(templatetypes.CubeComponentCubeKernel), "sha256-10c21b61578a")
	require.NoError(t, os.MkdirAll(invDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(invDir, "vmlinux-pvm"), []byte("pvm"), 0o644))
	require.NoError(t, os.Symlink("vmlinux-pvm", filepath.Join(invDir, "vmlinux")))
	require.NoError(t, os.WriteFile(filepath.Join(invDir, "version"),
		[]byte("sha256:10c21b61578a0b1c814da7d8b27526c9d81f34f542e55cb93c8274676e16e4a0\n"), 0o644))

	ctx := sharedImageBoxCtx("/dev/nbd9", 2<<30)
	flowOpts := sharedImageFlow(map[string]string{constants.AnnotationAppSnapshotCreate: "true"})
	specOpts, err := plugin.CreateSandbox(ctx, flowOpts)
	require.NoError(t, err)
	spec := applySpecOpts(t, ctx, specOpts)
	require.Equal(t, filepath.Join(invDir, "vmlinux"), spec.Annotations[constants.AnnotationsVMKernelPath])
}
