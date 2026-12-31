// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubeboxcbri

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/controller/runtemplate/templatetypes"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

const (
	testBMKernelKey     = "sha256-665d550c5eed"
	testBMKernelDigest  = "sha256:665d550c5eedb5652259156501032a82f8a7b2d52cfbbfc506cce5dda9f64bdf"
	testPVMKernelKey    = "sha256-10c21b61578a"
	testPVMKernelDigest = "sha256:10c21b61578a0b1c814da7d8b27526c9d81f34f542e55cb93c8274676e16e4a0"
)

// newInventoryArtifact writes <root>/<component>/<version>/<file> plus the
// version file the shim uses to identify an artifact.
func newInventoryArtifact(t *testing.T, root, component, version, file string) string {
	t.Helper()
	dir := filepath.Join(root, component, version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, file)
	if err := os.WriteFile(path, []byte("artifact"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "version"), []byte(version+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func newKernelVariantInventory(t *testing.T, root, key, digest, variant string) string {
	t.Helper()
	dir := filepath.Join(root, templatetypes.CubeComponentCubeKernel, key)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := "vmlinux-" + variant
	if err := os.WriteFile(filepath.Join(dir, target), []byte(variant), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, templatetypes.RelativePathCubeKernel)
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "version"), []byte(digest+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return link
}

func setupToolboxKernelVariants(t *testing.T, toolboxRoot, activeVariant string) string {
	t.Helper()
	kernelDir := filepath.Join(toolboxRoot, templatetypes.CubeComponentCubeKernel)
	if err := os.MkdirAll(kernelDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kernelDir, "vmlinux-bm"), []byte("bm"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kernelDir, "vmlinux-pvm"), []byte("pvm"), 0o644); err != nil {
		t.Fatal(err)
	}
	activeLink := filepath.Join(kernelDir, templatetypes.RelativePathCubeKernel)
	_ = os.Remove(activeLink)
	if err := os.Symlink("vmlinux-"+activeVariant, activeLink); err != nil {
		t.Fatal(err)
	}
	versionJSON := `{
  "schema_version": 1,
  "variants": {
    "bm": {"version": "` + testBMKernelKey + `", "digest_sha256": "` + testBMKernelDigest + `"},
    "pvm": {"version": "` + testPVMKernelKey + `", "digest_sha256": "` + testPVMKernelDigest + `"}
  }
}`
	if err := os.WriteFile(filepath.Join(kernelDir, "version.json"), []byte(versionJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	return activeLink
}

func TestResolveColdBootGuestArtifactsUsesLocalInventory(t *testing.T) {
	root := t.TempDir()
	toolbox := filepath.Join(root, "toolbox")
	sharedKernel := setupToolboxKernelVariants(t, toolbox, "bm")
	kernel := newKernelVariantInventory(t, root, testBMKernelKey, testBMKernelDigest, "bm")
	image := newInventoryArtifact(t, root, templatetypes.CubeComponentCubeImage, "i1", templatetypes.RelativePathCubeImage)
	agent := newInventoryArtifact(t, root, templatetypes.CubeComponentCubeAgent, "a1", templatetypes.RelativePathCubeAgent)

	plugin := &cubeboxInstancePlugin{
		artifactPaths:    pmem.Paths{SharedKernelPath: sharedKernel},
		config:           &cubeboxInstancePluginConfig{BasePath: toolbox},
		versionedBaseDir: root,
	}
	template := &templatetypes.LocalRunTemplate{
		Componts: map[string]templatetypes.LocalComponent{
			templatetypes.CubeComponentCubeKernel: {Component: templatetypes.MachineComponent{Version: "k-old"}},
			templatetypes.CubeComponentCubeImage:  {Component: templatetypes.MachineComponent{Version: "i1"}},
			templatetypes.CubeComponentCubeAgent:  {Component: templatetypes.MachineComponent{Version: "a1"}},
		},
	}

	gotKernel, gotImage, gotAgent, err := plugin.resolveColdBootGuestArtifacts(template, t.TempDir())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if gotKernel != kernel || gotImage != image || gotAgent != agent {
		t.Fatalf("paths = %q %q %q, want %q %q %q", gotKernel, gotImage, gotAgent, kernel, image, agent)
	}
}

func TestResolveColdBootGuestArtifactsRejectsVersionMismatch(t *testing.T) {
	root := t.TempDir()
	toolbox := filepath.Join(root, "toolbox")
	sharedKernel := setupToolboxKernelVariants(t, toolbox, "bm")
	newKernelVariantInventory(t, root, testBMKernelKey, testBMKernelDigest, "bm")
	newInventoryArtifact(t, root, templatetypes.CubeComponentCubeImage, "i1", templatetypes.RelativePathCubeImage)
	newInventoryArtifact(t, root, templatetypes.CubeComponentCubeAgent, "a1", templatetypes.RelativePathCubeAgent)

	plugin := &cubeboxInstancePlugin{
		artifactPaths:    pmem.Paths{SharedKernelPath: sharedKernel},
		config:           &cubeboxInstancePluginConfig{BasePath: toolbox},
		versionedBaseDir: root,
	}
	template := &templatetypes.LocalRunTemplate{
		Componts: map[string]templatetypes.LocalComponent{
			// The inventory holds i1; the snapshot was taken from i2. Booting
			// overlay upper against a different lower image would corrupt rootfs.
			templatetypes.CubeComponentCubeImage: {Component: templatetypes.MachineComponent{Version: "i2"}},
			templatetypes.CubeComponentCubeAgent: {Component: templatetypes.MachineComponent{Version: "a1"}},
		},
	}

	_, _, _, err := plugin.resolveColdBootGuestArtifacts(template, t.TempDir())
	if err == nil {
		t.Fatal("expected image version mismatch error")
	}
	if !strings.Contains(err.Error(), snapshotmode.ErrFilesystemOnlyGuestRuntime) {
		t.Fatalf("error %q must carry the stable identifier", err)
	}
}

func TestResolveColdBootGuestArtifactsFallsBackToSnapshotMetadata(t *testing.T) {
	root := t.TempDir()
	toolbox := filepath.Join(root, "toolbox")
	sharedKernel := setupToolboxKernelVariants(t, toolbox, "pvm")
	kernel := newKernelVariantInventory(t, root, testPVMKernelKey, testPVMKernelDigest, "pvm")
	image := newInventoryArtifact(t, root, templatetypes.CubeComponentCubeImage, "i1", templatetypes.RelativePathCubeImage)
	agent := newInventoryArtifact(t, root, templatetypes.CubeComponentCubeAgent, "a1", templatetypes.RelativePathCubeAgent)

	specDir := t.TempDir()
	metadata := `{"kernel_version":"` + testBMKernelDigest + `","image_version":"i1","agent_version":"a1","ch_version":"x"}`
	if err := os.WriteFile(filepath.Join(specDir, "metadata.json"), []byte(metadata), 0o644); err != nil {
		t.Fatal(err)
	}

	plugin := &cubeboxInstancePlugin{
		artifactPaths:    pmem.Paths{SharedKernelPath: sharedKernel},
		config:           &cubeboxInstancePluginConfig{BasePath: toolbox},
		versionedBaseDir: root,
	}
	// The recovered run template carries no component versions; the package
	// metadata provides image/agent while the host selects its active kernel.
	gotKernel, gotImage, gotAgent, err := plugin.resolveColdBootGuestArtifacts(&templatetypes.LocalRunTemplate{}, specDir)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if gotKernel != kernel || gotImage != image || gotAgent != agent {
		t.Fatalf("paths = %q %q %q, want %q %q %q", gotKernel, gotImage, gotAgent, kernel, image, agent)
	}
}

// TestResolveColdBootGuestArtifactsMatchesDigestInventoryKey covers the shape
// real installs have: the inventory directory is named after the short key
// ("sha256-10c21b61578a") while the version file next to the artifact keeps the
// raw digest ("sha256:10c21b..."). Run templates record the key, so comparing
// the two literally would reject every digest-versioned artifact and no
// filesystem-only snapshot could ever cold boot.
func TestResolveColdBootGuestArtifactsMatchesDigestInventoryKey(t *testing.T) {
	const (
		key = "sha256-10c21b61578a"
		raw = "sha256:10c21b61578a0b1c814da7d8b27526c9d81f34f542e55cb93c8274676e16e4a0"
	)
	root := t.TempDir()
	toolbox := filepath.Join(root, "toolbox")
	sharedKernel := setupToolboxKernelVariants(t, toolbox, "pvm")
	kernel := newKernelVariantInventory(t, root, testPVMKernelKey, testPVMKernelDigest, "pvm")
	write := func(component, file string) string {
		t.Helper()
		// Directory named by key, version file holding the raw digest.
		dir := filepath.Join(root, component, key)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, file)
		if err := os.WriteFile(path, []byte("artifact"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "version"), []byte(raw+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	image := write(templatetypes.CubeComponentCubeImage, templatetypes.RelativePathCubeImage)
	agent := write(templatetypes.CubeComponentCubeAgent, templatetypes.RelativePathCubeAgent)

	plugin := &cubeboxInstancePlugin{
		artifactPaths:    pmem.Paths{SharedKernelPath: sharedKernel},
		config:           &cubeboxInstancePluginConfig{BasePath: toolbox},
		versionedBaseDir: root,
	}
	template := &templatetypes.LocalRunTemplate{
		Componts: map[string]templatetypes.LocalComponent{
			templatetypes.CubeComponentCubeImage: {Component: templatetypes.MachineComponent{Version: key}},
			templatetypes.CubeComponentCubeAgent: {Component: templatetypes.MachineComponent{Version: key}},
		},
	}

	gotKernel, gotImage, gotAgent, err := plugin.resolveColdBootGuestArtifacts(template, t.TempDir())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if gotKernel != kernel || gotImage != image || gotAgent != agent {
		t.Fatalf("paths = %q %q %q, want %q %q %q", gotKernel, gotImage, gotAgent, kernel, image, agent)
	}
}

func TestResolveColdBootGuestArtifactsUsesTargetActiveKernelAcrossVariants(t *testing.T) {
	t.Run("bm_snapshot_on_pvm_host_with_both_variants_installed", func(t *testing.T) {
		root := t.TempDir()
		toolbox := filepath.Join(root, "toolbox")
		sharedKernel := setupToolboxKernelVariants(t, toolbox, "pvm")
		bmKernel := newKernelVariantInventory(t, root, testBMKernelKey, testBMKernelDigest, "bm")
		pvmKernel := newKernelVariantInventory(t, root, testPVMKernelKey, testPVMKernelDigest, "pvm")
		image := newInventoryArtifact(t, root, templatetypes.CubeComponentCubeImage, "i1", templatetypes.RelativePathCubeImage)
		agent := newInventoryArtifact(t, root, templatetypes.CubeComponentCubeAgent, "a1", templatetypes.RelativePathCubeAgent)

		specDir := writeSnapshotMetadata(t, `{"kernel_version":"`+testBMKernelDigest+`","image_version":"i1","agent_version":"a1"}`)
		template := &templatetypes.LocalRunTemplate{
			Componts: map[string]templatetypes.LocalComponent{
				templatetypes.CubeComponentCubeKernel: {Component: templatetypes.MachineComponent{Version: testBMKernelKey, Path: bmKernel}},
				templatetypes.CubeComponentCubeImage:  {Component: templatetypes.MachineComponent{Version: "i1"}},
				templatetypes.CubeComponentCubeAgent:  {Component: templatetypes.MachineComponent{Version: "a1"}},
			},
		}
		plugin := &cubeboxInstancePlugin{
			artifactPaths:    pmem.Paths{SharedKernelPath: sharedKernel},
			config:           &cubeboxInstancePluginConfig{BasePath: toolbox},
			versionedBaseDir: root,
		}
		gotKernel, gotImage, gotAgent, err := plugin.resolveColdBootGuestArtifacts(template, specDir)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if gotKernel != pvmKernel || gotImage != image || gotAgent != agent {
			t.Fatalf("paths = %q %q %q, want pvm kernel %q", gotKernel, gotImage, gotAgent, pvmKernel)
		}
	})

	t.Run("pvm_snapshot_on_bm_host_with_both_variants_installed", func(t *testing.T) {
		root := t.TempDir()
		toolbox := filepath.Join(root, "toolbox")
		sharedKernel := setupToolboxKernelVariants(t, toolbox, "bm")
		bmKernel := newKernelVariantInventory(t, root, testBMKernelKey, testBMKernelDigest, "bm")
		pvmKernel := newKernelVariantInventory(t, root, testPVMKernelKey, testPVMKernelDigest, "pvm")
		image := newInventoryArtifact(t, root, templatetypes.CubeComponentCubeImage, "i1", templatetypes.RelativePathCubeImage)
		agent := newInventoryArtifact(t, root, templatetypes.CubeComponentCubeAgent, "a1", templatetypes.RelativePathCubeAgent)

		specDir := writeSnapshotMetadata(t, `{"kernel_version":"`+testPVMKernelDigest+`","image_version":"i1","agent_version":"a1"}`)
		template := &templatetypes.LocalRunTemplate{
			Componts: map[string]templatetypes.LocalComponent{
				templatetypes.CubeComponentCubeKernel: {Component: templatetypes.MachineComponent{Version: testPVMKernelKey, Path: pvmKernel}},
				templatetypes.CubeComponentCubeImage:  {Component: templatetypes.MachineComponent{Version: "i1"}},
				templatetypes.CubeComponentCubeAgent:  {Component: templatetypes.MachineComponent{Version: "a1"}},
			},
		}
		plugin := &cubeboxInstancePlugin{
			artifactPaths:    pmem.Paths{SharedKernelPath: sharedKernel},
			config:           &cubeboxInstancePluginConfig{BasePath: toolbox},
			versionedBaseDir: root,
		}
		gotKernel, gotImage, gotAgent, err := plugin.resolveColdBootGuestArtifacts(template, specDir)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if gotKernel != bmKernel || gotImage != image || gotAgent != agent {
			t.Fatalf("paths = %q %q %q, want bm kernel %q", gotKernel, gotImage, gotAgent, bmKernel)
		}
	})

	t.Run("toolbox_only_fallback_without_kernel_inventory", func(t *testing.T) {
		root := t.TempDir()
		toolbox := filepath.Join(root, "toolbox")
		sharedKernel := setupToolboxKernelVariants(t, toolbox, "pvm")
		image := newInventoryArtifact(t, root, templatetypes.CubeComponentCubeImage, "i1", templatetypes.RelativePathCubeImage)
		agent := newInventoryArtifact(t, root, templatetypes.CubeComponentCubeAgent, "a1", templatetypes.RelativePathCubeAgent)

		specDir := writeSnapshotMetadata(t, `{"kernel_version":"sha256:0000000000000000000000000000000000000000000000000000000000000000","image_version":"i1","agent_version":"a1"}`)
		plugin := &cubeboxInstancePlugin{
			artifactPaths:    pmem.Paths{SharedKernelPath: sharedKernel},
			config:           &cubeboxInstancePluginConfig{BasePath: toolbox},
			versionedBaseDir: root,
		}
		gotKernel, gotImage, gotAgent, err := plugin.resolveColdBootGuestArtifacts(&templatetypes.LocalRunTemplate{}, specDir)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if gotKernel != sharedKernel || gotImage != image || gotAgent != agent {
			t.Fatalf("paths = %q %q %q, want shared kernel %q", gotKernel, gotImage, gotAgent, sharedKernel)
		}
	})
}

func TestResolveColdBootGuestArtifactsRejectsMissingActiveKernel(t *testing.T) {
	root := t.TempDir()
	toolbox := filepath.Join(root, "toolbox")
	newInventoryArtifact(t, root, templatetypes.CubeComponentCubeImage, "i1", templatetypes.RelativePathCubeImage)
	newInventoryArtifact(t, root, templatetypes.CubeComponentCubeAgent, "a1", templatetypes.RelativePathCubeAgent)

	plugin := &cubeboxInstancePlugin{
		artifactPaths:    pmem.Paths{SharedKernelPath: filepath.Join(toolbox, "cube-kernel-scf", "vmlinux")},
		config:           &cubeboxInstancePluginConfig{BasePath: toolbox},
		versionedBaseDir: root,
	}
	template := &templatetypes.LocalRunTemplate{
		Componts: map[string]templatetypes.LocalComponent{
			templatetypes.CubeComponentCubeImage: {Component: templatetypes.MachineComponent{Version: "i1"}},
			templatetypes.CubeComponentCubeAgent: {Component: templatetypes.MachineComponent{Version: "a1"}},
		},
	}

	_, _, _, err := plugin.resolveColdBootGuestArtifacts(template, t.TempDir())
	if err == nil {
		t.Fatal("expected error when target host active kernel is missing")
	}
	if !strings.Contains(err.Error(), snapshotmode.ErrFilesystemOnlyGuestRuntime) {
		t.Fatalf("error %q must carry the stable identifier", err)
	}
}

func TestColdBootWritableLayerPrefersTheRecordedLayer(t *testing.T) {
	specDir := t.TempDir()
	// A sandbox that was itself cold-booted captures the layer of the sandbox
	// that created it while its own guest id differs. Only the recorded layer
	// points at the directory that holds the files.
	metadata := `{"rootfs_writable_layer":"disk/tpl-1e0d677b60a0499c80f49e55_0",` +
		`"app_snapshot_container_id":"sandbox-that-cold-booted"}`
	if err := os.WriteFile(filepath.Join(specDir, "metadata.json"), []byte(metadata), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := coldBootWritableLayer(specDir)
	if err != nil {
		t.Fatalf("coldBootWritableLayer: %v", err)
	}
	if got != "disk/tpl-1e0d677b60a0499c80f49e55_0" {
		t.Fatalf("layer = %q, want the recorded layer", got)
	}
}

func TestColdBootWritableLayerFallsBackToTheContainerID(t *testing.T) {
	// Packages written before the layer name was recorded only carry the
	// captured container id, which is the layer for a first-generation sandbox.
	specDir := t.TempDir()
	metadata := `{"app_snapshot_container_id":"tpl-1e0d677b60a0499c80f49e55_0"}`
	if err := os.WriteFile(filepath.Join(specDir, "metadata.json"), []byte(metadata), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := coldBootWritableLayer(specDir)
	if err != nil {
		t.Fatalf("coldBootWritableLayer: %v", err)
	}
	if got != "disk/tpl-1e0d677b60a0499c80f49e55_0" {
		t.Fatalf("layer = %q, want the captured container id built into a layer", got)
	}
}

func TestColdBootWritableLayerRejectsAPathOutsideTheDiskDirectory(t *testing.T) {
	for name, layer := range map[string]string{
		"parent":     "disk/..",
		"nested":     "disk/a/b",
		"absolute":   "/data/cubelet/disk/x",
		"no_prefix":  "tpl-1_0",
		"empty_name": "disk/",
		"backslash":  `disk/a\b`,
		"dot":        "disk/.",
	} {
		t.Run(name, func(t *testing.T) {
			specDir := t.TempDir()
			metadata := `{"rootfs_writable_layer":"` + strings.ReplaceAll(layer, `\`, `\\`) + `"}`
			if err := os.WriteFile(filepath.Join(specDir, "metadata.json"), []byte(metadata), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := coldBootWritableLayer(specDir)
			if err == nil || !strings.Contains(err.Error(), snapshotmode.ErrFilesystemOnlyGuestRuntime) {
				t.Fatalf("layer %q: err = %v, want the stable identifier", layer, err)
			}
		})
	}
}

// The fallback derives the layer from the package's container id, so it is the
// same untrusted input the recorded layer is validated as.
func TestColdBootContainerIDRejectsAPathOutsideTheDiskDirectory(t *testing.T) {
	for name, containerID := range map[string]string{
		"parent":    "../other/disk",
		"nested":    "a/b",
		"absolute":  "/data/cubelet/disk/x",
		"dot":       ".",
		"backslash": `a\b`,
	} {
		t.Run(name, func(t *testing.T) {
			specDir := t.TempDir()
			metadata := `{"app_snapshot_container_id":"` + strings.ReplaceAll(containerID, `\`, `\\`) + `"}`
			if err := os.WriteFile(filepath.Join(specDir, "metadata.json"), []byte(metadata), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := coldBootWritableLayer(specDir)
			if err == nil || !strings.Contains(err.Error(), snapshotmode.ErrFilesystemOnlyGuestRuntime) {
				t.Fatalf("container id %q: err = %v, want the stable identifier", containerID, err)
			}
		})
	}
}

func TestColdBootContainerIDRejectsAnUnrecordedLayout(t *testing.T) {
	for name, body := range map[string]string{
		"missing_field": `{"kernel_version":"k1"}`,
		"blank_field":   `{"app_snapshot_container_id":"  "}`,
		"malformed":     `{not-json`,
	} {
		t.Run(name, func(t *testing.T) {
			specDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(specDir, "metadata.json"), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := coldBootWritableLayer(specDir)
			if err == nil {
				t.Fatal("expected an error: booting without the writable layer would drop captured files")
			}
			if !strings.Contains(err.Error(), snapshotmode.ErrFilesystemOnlyGuestRuntime) {
				t.Fatalf("error %q must carry the stable identifier", err)
			}
		})
	}
}

func TestSnapshotRestoreWritableLayerPrefersTheRecordedDirectory(t *testing.T) {
	specDir := writeSnapshotMetadata(t, `{
		"rootfs_writable_layer":"disk/tpl-recorded_0",
		"app_snapshot_container_id":"guest-id"
	}`)
	got := snapshotRestoreWritableLayer("tpl-fallback", specDir, "disk/prior_0", nil)
	if got != "disk/tpl-recorded_0" {
		t.Fatalf("layer = %q", got)
	}
}

func TestSnapshotRestoreWritableLayerUsesThePausedRowBeforeTheGuestID(t *testing.T) {
	specDir := writeSnapshotMetadata(t, `{"app_snapshot_container_id":"tpl-guest_0"}`)
	got := snapshotRestoreWritableLayer("tpl-fallback", specDir, "disk/prior_0", nil)
	if got != "disk/prior_0" {
		t.Fatalf("layer = %q, want the paused row", got)
	}
}

func TestSnapshotRestoreWritableLayerFallsBackToTheGuestID(t *testing.T) {
	specDir := writeSnapshotMetadata(t, `{
		"rootfs_writable_layer":"disk/../../etc",
		"app_snapshot_container_id":"tpl-guest_0"
	}`)
	got := snapshotRestoreWritableLayer("tpl-fallback", specDir, "not-a-layer", nil)
	if got != "disk/tpl-guest_0" {
		t.Fatalf("layer = %q", got)
	}
}

func TestSnapshotRestoreWritableLayerUsesTheVariantBeforeTheTemplate(t *testing.T) {
	req := &cubeboxv1.RunCubeSandboxRequest{Annotations: map[string]string{
		constants.MasterAnnotationJFSTemplateVariantID:  "variant-1",
		constants.MasterAnnotationAppSnapshotTemplateID: "tpl-plain",
	}}
	got := snapshotRestoreWritableLayer("tpl-plain", t.TempDir(), "", req)
	if got != "disk/variant-1_0" {
		t.Fatalf("layer = %q", got)
	}
}

func writeSnapshotMetadata(t *testing.T, body string) string {
	t.Helper()
	specDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(specDir, "metadata.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return specDir
}
