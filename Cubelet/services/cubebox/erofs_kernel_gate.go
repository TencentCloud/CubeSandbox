// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/pmem"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/controller/runtemplate/templatetypes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/cubelet/versioninfo"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	cubeimages "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

// erofsKernelProbeFn and activeKernelFn are swapped in tests.
var (
	erofsKernelProbeFn = versioninfo.NodeRootfsFormatProbe
	activeKernelFn     = func() (string, string) { return versioninfo.NewCollector("").ActiveKernel() }
)

// requestMapsEROFS reports whether a create maps a layered EROFS template
// rootfs, as CubeMaster marks it on the image spec.
func requestMapsEROFS(req *cubebox.RunCubeSandboxRequest) bool {
	for _, c := range req.GetContainers() {
		img := c.GetImage()
		if img.GetStorageMedia() != cubeimages.ImageStorageMediaType_ext4.String() {
			continue
		}
		format := strings.TrimSpace(img.GetAnnotations()[constants.MasterAnnotationRootfsFormat])
		if strings.EqualFold(format, pmem.FsTypeErofs) {
			return true
		}
	}
	return false
}

// checkEROFSKernel refuses a create that maps a layered EROFS rootfs when
// the guest kernel the sandbox will boot is not verified to mount EROFS with
// DAX. It runs before admission, plugin volume attach and rootfs preparation,
// so a refused node has reserved and attached nothing.
//
// The node may report erofs because some verified kernel is present, while
// a template is bound to another one, so the decision is per sandbox:
//
//   - With a kernel binding (cube.master.components.cube-kernel-scf.version),
//     the bound kernel decides. A binding that carries the full digest
//     (sha256:<64>, or sha256-<12>@sha256:<64>) is matched on it; the usual
//     inventory key sha256-<12> is matched on the first 12 hex digits of the
//     verified digests (versioninfo.RootfsFormatProbe.KernelKeyVerified).
//   - Without one (an older template, or component multiversion off), the
//     sandbox boots the active kernel, matched on the full sha256 of its
//     vmlinux.
//   - A create that builds a template snapshot (IsCreateSnapshot) always
//     boots the current toolbox kernel, which it copies next to the
//     artifact, so the active kernel decides whatever the binding says.
//
// A refusal is RootfsUnavailable so CubeMaster tries another node; its
// message names the kernel.
func checkEROFSKernel(req *cubebox.RunCubeSandboxRequest) error {
	if !requestMapsEROFS(req) {
		return nil
	}
	probe := erofsKernelProbeFn()
	createSnapshot := (&workflow.CreateContext{ReqInfo: req}).IsCreateSnapshot()
	bound := strings.TrimSpace(req.GetAnnotations()[constants.MasterAnnotationComponentCubeKernelVersion])
	if bound != "" && !createSnapshot {
		if digest := boundKernelDigest(bound); digest != "" {
			if probe.KernelDigestVerified(digest) {
				return nil
			}
		} else if probe.KernelKeyVerified(templatetypes.InventoryVersionKey(bound)) {
			return nil
		}
		return ret.Errorf(errorcode.ErrorCode_RootfsUnavailable,
			"layered EROFS rootfs needs a guest kernel verified for EROFS with DAX; the template is bound to kernel %s, which is not", bound)
	}
	variant, digest := activeKernelFn()
	if probe.KernelDigestVerified(digest) {
		return nil
	}
	if digest == "" {
		digest = "that cannot be identified"
	}
	if variant == "" {
		variant = "unknown variant"
	}
	why := "the template is not bound to a kernel"
	if createSnapshot {
		why = "a template snapshot boots the active kernel"
	}
	return ret.Errorf(errorcode.ErrorCode_RootfsUnavailable,
		"layered EROFS rootfs needs a guest kernel verified for EROFS with DAX; %s and the active kernel %s (%s) is not verified",
		why, digest, variant)
}

// boundKernelDigest returns the full sha256:<64 hex> digest a kernel binding
// carries, either alone (sha256:<64>) or after the key (sha256-<12>@sha256:
// <64>), or "" when it carries only a key.
func boundKernelDigest(binding string) string {
	digest := binding
	if _, after, ok := strings.Cut(binding, "@"); ok {
		digest = after
	}
	digest = strings.ToLower(strings.TrimSpace(digest))
	hex, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || len(hex) != 64 {
		return ""
	}
	for _, c := range hex {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ""
		}
	}
	return digest
}
