// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/controller/runtemplate/components"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/controller/runtemplate/templatetypes"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

func TestEnsureTemplateComponentsWritesLocalPath(t *testing.T) {
	base := t.TempDir()
	ver := "1.0.0"
	shimRel := templatetypes.RelativePathCubeShim
	shimFile := filepath.Join(base, templatetypes.CubeComponentCubeShim, ver, shimRel)
	require.NoError(t, os.MkdirAll(filepath.Dir(shimFile), 0o755))
	require.NoError(t, os.WriteFile(shimFile, []byte("shim"), 0o755))

	imgRel := templatetypes.RelativePathCubeImage
	imgFile := filepath.Join(base, templatetypes.CubeComponentCubeImage, ver, imgRel)
	require.NoError(t, os.MkdirAll(filepath.Dir(imgFile), 0o755))
	require.NoError(t, os.WriteFile(imgFile, []byte("img"), 0o644))

	cm := components.NewComponentManager(&components.ComponentManagerConfig{
		VersionedBaseDir: base,
	})
	SetComponentManagerForTest(cm)

	local := &templatetypes.LocalRunTemplate{
		Componts: map[string]templatetypes.LocalComponent{},
	}
	err := EnsureTemplateComponents(context.Background(), local, map[string]string{
		templatetypes.CubeComponentCubeShim:  ver,
		templatetypes.CubeComponentCubeImage: ver,
	})
	require.NoError(t, err)
	require.Equal(t, shimFile, local.Componts[templatetypes.CubeComponentCubeShim].Component.Path)
	require.Equal(t, ver, local.Componts[templatetypes.CubeComponentCubeShim].Component.Version)
	require.Equal(t, imgFile, local.Componts[templatetypes.CubeComponentCubeImage].Component.Path)
}

func TestEnsureTemplateComponentsMissingVersionErrors(t *testing.T) {
	base := t.TempDir()
	cm := components.NewComponentManager(&components.ComponentManagerConfig{
		VersionedBaseDir: base,
	})
	SetComponentManagerForTest(cm)

	local := &templatetypes.LocalRunTemplate{Componts: map[string]templatetypes.LocalComponent{}}
	err := EnsureTemplateComponents(context.Background(), local, map[string]string{
		templatetypes.CubeComponentCubeAgent: "missing-ver",
	})
	require.Error(t, err)
	require.ErrorIs(t, err, components.ErrComponentVersionMissing)
}

func TestEnsureTemplateComponentsSkipsEmptyVersions(t *testing.T) {
	local := &templatetypes.LocalRunTemplate{Componts: map[string]templatetypes.LocalComponent{}}
	require.NoError(t, EnsureTemplateComponents(context.Background(), local, map[string]string{
		templatetypes.CubeComponentCubeShim: "",
	}))
	require.Empty(t, local.Componts)
}

func TestEnsureTemplateComponentsOnClonesConcurrent(t *testing.T) {
	base := t.TempDir()
	ver := "1.0.0"
	shimFile := filepath.Join(base, templatetypes.CubeComponentCubeShim, ver, templatetypes.RelativePathCubeShim)
	require.NoError(t, os.MkdirAll(filepath.Dir(shimFile), 0o755))
	require.NoError(t, os.WriteFile(shimFile, []byte("shim"), 0o755))
	SetComponentManagerForTest(components.NewComponentManager(&components.ComponentManagerConfig{
		VersionedBaseDir: base,
	}))

	src := &templatetypes.LocalRunTemplate{Componts: map[string]templatetypes.LocalComponent{}}
	versions := map[string]string{templatetypes.CubeComponentCubeShim: ver}
	const n = 16
	var start, done sync.WaitGroup
	start.Add(n)
	done.Add(n)
	for range n {
		go func() {
			defer done.Done()
			start.Done()
			start.Wait()
			local := src.Clone()
			if err := EnsureTemplateComponents(context.Background(), local, versions); err != nil {
				t.Errorf("ensure: %v", err)
			}
		}()
	}
	done.Wait()
	require.Empty(t, src.Componts)
}

func TestSeedAndEnsureColdBootFromSnapshotDropsKernelPin(t *testing.T) {
	base := t.TempDir()
	imgFile := filepath.Join(base, templatetypes.CubeComponentCubeImage, "img-1", templatetypes.RelativePathCubeImage)
	require.NoError(t, os.MkdirAll(filepath.Dir(imgFile), 0o755))
	require.NoError(t, os.WriteFile(imgFile, []byte("img"), 0o644))

	agentFile := filepath.Join(base, templatetypes.CubeComponentCubeAgent, "agent-1", templatetypes.RelativePathCubeAgent)
	require.NoError(t, os.MkdirAll(filepath.Dir(agentFile), 0o755))
	require.NoError(t, os.WriteFile(agentFile, []byte("agent"), 0o644))

	SetComponentManagerForTest(components.NewComponentManager(&components.ComponentManagerConfig{
		VersionedBaseDir: base,
	}))

	newBox := func() *cubeboxstore.CubeBox {
		return &cubeboxstore.CubeBox{
			LocalRunTemplate: &templatetypes.LocalRunTemplate{
				Componts: map[string]templatetypes.LocalComponent{
					templatetypes.CubeComponentCubeKernel: {Component: templatetypes.MachineComponent{Name: templatetypes.CubeComponentCubeKernel, Version: "missing-bm-kernel"}},
					templatetypes.CubeComponentCubeImage:  {Component: templatetypes.MachineComponent{Name: templatetypes.CubeComponentCubeImage, Version: "img-1"}},
					templatetypes.CubeComponentCubeAgent:  {Component: templatetypes.MachineComponent{Name: templatetypes.CubeComponentCubeAgent, Version: "agent-1"}},
				},
			},
		}
	}

	for _, tc := range []struct {
		name     string
		flowOpts *workflow.CreateContext
	}{
		{
			name: "fs-only",
			flowOpts: &workflow.CreateContext{
				SnapshotMode: snapshotmode.FsOnly,
				ReqInfo: &cubeboxv1.RunCubeSandboxRequest{
					InstanceType: cubeboxv1.InstanceType_cubebox.String(),
					Annotations: map[string]string{
						constants.MasterAnnotationRuntimeSnapshotID:          "snap-fs-1",
						constants.MasterAnnotationComponentCubeKernelVersion: "missing-bm-kernel",
					},
				},
			},
		},
		{
			name: "rootfs-only",
			flowOpts: &workflow.CreateContext{
				SnapshotMode: snapshotmode.Full,
				ReqInfo: &cubeboxv1.RunCubeSandboxRequest{
					InstanceType: cubeboxv1.InstanceType_cubebox.String(),
					Annotations: map[string]string{
						constants.MasterAnnotationRuntimeSnapshotID:          "snap-full-1",
						constants.MasterAnnotationRestoreRootfsOnly:          "true",
						constants.MasterAnnotationComponentCubeKernelVersion: "missing-bm-kernel",
					},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cb := newBox()
			require.NoError(t, seedCubeBoxComponentVersionsFromRequest(cb, tc.flowOpts))
			require.NotContains(t, cb.ComponentVersions, templatetypes.CubeComponentCubeKernel)
			require.NotContains(t, cb.LocalRunTemplate.Componts, templatetypes.CubeComponentCubeKernel)
			require.Equal(t, "img-1", cb.ComponentVersions[templatetypes.CubeComponentCubeImage])
			require.Equal(t, "agent-1", cb.ComponentVersions[templatetypes.CubeComponentCubeAgent])

			require.NoError(t, EnsureCubeBoxComponents(context.Background(), cb))
			require.Equal(t, imgFile, cb.LocalRunTemplate.Componts[templatetypes.CubeComponentCubeImage].Component.Path)
			require.Equal(t, agentFile, cb.LocalRunTemplate.Componts[templatetypes.CubeComponentCubeAgent].Component.Path)
			require.NotContains(t, cb.LocalRunTemplate.Componts, templatetypes.CubeComponentCubeKernel)

			// CaptureForCubeBox then fills the target host's live active kernel.
			toolbox := t.TempDir()
			kernelDir := filepath.Join(toolbox, templatetypes.CubeComponentCubeKernel)
			require.NoError(t, os.MkdirAll(kernelDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(kernelDir, "vmlinux-pvm"), []byte("pvm"), 0o644))
			require.NoError(t, os.Symlink("vmlinux-pvm", filepath.Join(kernelDir, "vmlinux")))
			require.NoError(t, os.WriteFile(filepath.Join(kernelDir, "version.json"), []byte(`{
  "schema_version": 1,
  "variants": {
    "pvm": {"version": "sha256-10c21b61578a", "digest_sha256": "sha256:10c21b61578a0b1c814da7d8b27526c9d81f34f542e55cb93c8274676e16e4a0"}
  }
}`), 0o644))
			captureForCubeBox(cb, toolbox)
			require.Equal(t, "sha256-10c21b61578a", cb.ComponentVersions[templatetypes.CubeComponentCubeKernel])
		})
	}

	t.Run("full_memory_restore_keeps_kernel_pin", func(t *testing.T) {
		cb := newBox()
		flowOpts := &workflow.CreateContext{
			SnapshotMode: snapshotmode.Full,
			ReqInfo: &cubeboxv1.RunCubeSandboxRequest{
				InstanceType: cubeboxv1.InstanceType_cubebox.String(),
				Annotations: map[string]string{
					constants.MasterAnnotationRuntimeSnapshotID: "snap-full-1",
				},
			},
		}
		require.NoError(t, seedCubeBoxComponentVersionsFromRequest(cb, flowOpts))
		require.Equal(t, "missing-bm-kernel", cb.ComponentVersions[templatetypes.CubeComponentCubeKernel])
		err := EnsureCubeBoxComponents(context.Background(), cb)
		require.ErrorIs(t, err, components.ErrComponentVersionMissing)
	})
}
