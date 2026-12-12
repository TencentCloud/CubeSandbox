// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

// rootfsImage is a template rootfs pmem image a sandbox maps.
type rootfsImage struct {
	id   string // artifact id, the key restores look images up by
	path string // the <id>.ext4 file
}

// sandboxRootfs is the template rootfs a sandbox maps, captured before a
// snapshot freezes it: whether any image is a layered EROFS composite, and
// the manifest digests of those images by image id. A snapshot's catalog
// records the digests; every restore requires the same images.
//
// It must be captured while the sandbox is whole. AppSnapshot destroys its
// temporary sandbox before it writes the catalog, and destroying removes the
// containers from the very CubeBox it holds, so reading the sandbox again at
// that point finds no image at all. The zero value is not a capture: the
// catalog builders refuse it rather than record an empty rootfs.
type sandboxRootfs struct {
	captured bool
	erofs    bool
	digests  map[string]string
}

// captureSandboxRootfs captures the template rootfs of sb; see
// sandboxRootfsManifestDigests for how the images and digests are found.
func captureSandboxRootfs(sb *cubeboxstore.CubeBox) (sandboxRootfs, error) {
	digests, err := sandboxRootfsManifestDigests(sb)
	if err != nil {
		return sandboxRootfs{}, err
	}
	return sandboxRootfs{captured: true, erofs: len(digests) > 0, digests: digests}, nil
}

// catalogDigests returns the digests a catalog records, or an error for a
// rootfs that was never captured.
func (r sandboxRootfs) catalogDigests() (map[string]string, error) {
	if !r.captured {
		return nil, errors.New("the snapshot's template rootfs was not captured before the snapshot")
	}
	return r.digests, nil
}

// needsCatalog reports whether a snapshot of this rootfs is unusable without
// its catalog: it maps a layered EROFS image, whose digests only the catalog
// keeps, or its rootfs is unknown.
func (r sandboxRootfs) needsCatalog() bool {
	return !r.captured || r.erofs
}

// sandboxRootfsManifestDigests returns, by image id, the manifest digests of
// the layered EROFS template rootfs images the sandbox maps.
//
// The images come from what the sandbox actually maps: the pmem file each
// container recorded at create (CubeRootfsInfo.PmemFile, the file handed to
// the VM) and the image of each ext4-media container spec, so neither a
// missing field nor a path rule hides one. An image is EROFS when its format
// record says so or its superblock carries the EROFS magic; such an image
// without a recorded digest is an error, because a snapshot taken on it could
// never be checked. A sandbox that CubeMaster marked as EROFS
// (cube.master.rootfs.format) yet yields no digest at all is an error too.
// ext4 images are left out. Only small records and one superblock word per
// image are read.
func sandboxRootfsManifestDigests(sb *cubeboxstore.CubeBox) (map[string]string, error) {
	if sb == nil {
		return nil, nil
	}
	instanceType := sb.InstanceType
	var images []rootfsImage
	var configs []*cubebox.ContainerConfig
	containers := sb.AllContainers()
	for _, c := range containers {
		if c == nil {
			continue
		}
		if info := c.CubeRootfsInfo; info != nil && strings.TrimSpace(info.PmemFile) != "" {
			path := filepath.Clean(info.PmemFile)
			images = append(images, rootfsImage{id: filepath.Base(filepath.Dir(path)), path: path})
		}
		if c.Config != nil {
			configs = append(configs, c.Config)
		}
	}
	if sb.Config != nil {
		configs = append(configs, sb.Config)
	}
	fromConfigs := configRootfsImages(instanceType, configs)
	if pmemFiles, specs := imagePaths(images), imagePaths(fromConfigs); !samePaths(pmemFiles, specs) {
		// Both describe the same pmem images; a difference says one source
		// lost something, which the union below covers.
		log.L.Warnf("sandbox %s: template rootfs from recorded pmem files %v differs from image specs %v (%d containers)",
			sb.ID, pmemFiles, specs, len(containers))
	}
	images = append(images, fromConfigs...)
	digests, err := recordedRootfsDigests(images)
	if err != nil {
		return nil, err
	}
	if len(digests) == 0 && sandboxDeclaresEROFS(sb, configs) {
		return nil, fmt.Errorf("sandbox %s is marked as a layered EROFS rootfs but none of its template images %v (%d containers) records a manifest digest",
			sb.ID, imagePaths(images), len(containers))
	}
	return digests, nil
}

// rootfsManifestDigests is sandboxRootfsManifestDigests for the image specs
// of a list of container configs.
func rootfsManifestDigests(instanceType string, containers []*cubebox.ContainerConfig) (map[string]string, error) {
	return recordedRootfsDigests(configRootfsImages(instanceType, containers))
}

// configRootfsImages lists the template rootfs images of the ext4-media
// containers among configs.
func configRootfsImages(instanceType string, configs []*cubebox.ContainerConfig) []rootfsImage {
	if instanceType == "" {
		instanceType = cubebox.InstanceType_cubebox.String()
	}
	var images []rootfsImage
	for _, c := range configs {
		if c == nil || !isImageStorageMediaType(c, cubeimages.ImageStorageMediaType_ext4) {
			continue
		}
		id := c.GetImage().GetImage()
		if id == "" || pathutil.ValidateSafeID(id) != nil {
			continue
		}
		images = append(images, rootfsImage{id: id, path: filepath.Clean(pmem.GetRawImageFilePath(instanceType, id))})
	}
	return images
}

// recordedRootfsDigests maps the id of each EROFS image among images to the
// manifest digest its format record carries. Duplicates are read once.
func recordedRootfsDigests(images []rootfsImage) (map[string]string, error) {
	sort.Slice(images, func(i, j int) bool { return images[i].path < images[j].path })
	var digests map[string]string
	seen := map[string]bool{}
	for _, img := range images {
		if seen[img.path] || img.id == "" {
			continue
		}
		seen[img.path] = true
		digest, erofs, err := imageManifestDigest(img.path)
		if err != nil {
			return nil, fmt.Errorf("template rootfs %s: %w", img.id, err)
		}
		if !erofs {
			continue
		}
		if prev, ok := digests[img.id]; ok && prev != digest {
			return nil, fmt.Errorf("template rootfs %s maps images with manifests %s and %s", img.id, prev, digest)
		}
		if digests == nil {
			digests = map[string]string{}
		}
		digests[img.id] = digest
	}
	return digests, nil
}

// imageManifestDigest reports whether the image at path is a layered EROFS
// composite, by its format record or its superblock, and returns the
// manifest digest it records. An EROFS image without one is an error.
func imageManifestDigest(path string) (digest string, erofs bool, err error) {
	rec, recorded, err := pmem.ReadRootfsRecord(path)
	if err != nil {
		return "", false, err
	}
	recordedErofs := recorded && rec.Format == pmem.FsTypeErofs
	magic := false
	if f, openErr := os.Open(path); openErr == nil { // NOCC:Path Traversal()
		magic = pmem.HasErofsMagic(f)
		f.Close()
	} else if !errors.Is(openErr, os.ErrNotExist) {
		return "", false, openErr
	}
	if !recordedErofs && !magic {
		return "", false, nil
	}
	if !recordedErofs || rec.ManifestDigest == "" {
		return "", true, fmt.Errorf("%s is a layered EROFS image without a recorded manifest digest", path)
	}
	return rec.ManifestDigest, true, nil
}

// sandboxDeclaresEROFS reports whether CubeMaster marked the sandbox, or one
// of its container image specs, as using a layered EROFS rootfs.
func sandboxDeclaresEROFS(sb *cubeboxstore.CubeBox, configs []*cubebox.ContainerConfig) bool {
	if isEROFSFormat(sb.Annotations[constants.MasterAnnotationRootfsFormat]) {
		return true
	}
	for _, c := range configs {
		if isEROFSFormat(c.GetImage().GetAnnotations()[constants.MasterAnnotationRootfsFormat]) {
			return true
		}
	}
	return false
}

func isEROFSFormat(v string) bool {
	return strings.EqualFold(strings.TrimSpace(v), pmem.FsTypeErofs)
}

// imagePaths returns the distinct paths of images, sorted.
func imagePaths(images []rootfsImage) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(images))
	for _, img := range images {
		if !seen[img.path] {
			seen[img.path] = true
			out = append(out, img.path)
		}
	}
	sort.Strings(out)
	return out
}

func samePaths(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
