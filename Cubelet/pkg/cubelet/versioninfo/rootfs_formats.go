// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package versioninfo

import (
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/reflink"
)

// ComponentRootfsFormats is not a component: its version lists the template
// rootfs formats this Cubelet can prepare and boot, comma separated. CubeMaster
// only places and distributes layered EROFS templates on nodes that report
// erofs here; a Cubelet that reports nothing runs ext4 only.
const ComponentRootfsFormats = "cubelet-rootfs-formats"

// SourceProbe labels a version this node measured rather than read.
const SourceProbe = "probe"

// Reported format lists.
const (
	RootfsFormatsExt4      = "ext4"
	RootfsFormatsExt4Erofs = "ext4,erofs"
)

// erofsArch is the only architecture whose guest mounts of a layered EROFS
// pmem with DAX have been verified.
const erofsArch = "amd64"

// EROFSDAXKernels lists the guest kernels, by the sha256 of their vmlinux (the
// digest_sha256 of cube-kernel-scf/version.json), that have been verified to
// mount a layered EROFS pmem with DAX. Only verified kernels belong here: a
// node whose active guest kernel is not listed does not report erofs.
var EROFSDAXKernels = map[string]string{
	// kernel-release-261012-1 vmlinux-amd64: OpenCloudOS 6.6.119-49.6 (bm),
	// built from configs/kernel-oc9.x86_64.config.
	"sha256:665d550c5eedb5652259156501032a82f8a7b2d52cfbbfc506cce5dda9f64bdf": "6.6.119-49.6 bm amd64",
}

// RootfsFormatProbe decides, on every version collection, whether this node
// can run layered EROFS templates. All three must hold:
//
//   - files in the template image directory can share extents (FICLONERANGE),
//     which composing an EROFS image requires;
//   - the node is amd64, the only verified architecture;
//   - the active guest kernel (bm or pvm) is in EROFSDAXKernels.
//
// Otherwise only ext4 is reported, and the reason is logged when it changes.
type RootfsFormatProbe struct {
	// TemplateDir returns the template image directory (the image base path).
	TemplateDir func() string
	// Reflink probes a directory; nil creates it if missing and runs
	// reflink.Probe.
	Reflink func(dir string) error
	// Arch is the node architecture; empty means runtime.GOARCH.
	Arch string
	// Kernels overrides EROFSDAXKernels when non-nil.
	Kernels map[string]string
	// ReflinkInterval is how long a reflink probe result is reused; 0 probes
	// on every collection.
	ReflinkInterval time.Duration
	// Logf receives the reason erofs is not reported; nil writes to the
	// Cubelet log.
	Logf func(format string, args ...any)

	mu            sync.Mutex
	reflinkAt     time.Time
	reflinkErr    error
	reflinkDir    string
	reflinkProbed bool
	lastReason    string
	reported      bool
}

// NewRootfsFormatProbe returns the probe a Cubelet reports with: the
// reflink check runs at most once a minute.
func NewRootfsFormatProbe(templateDir func() string) *RootfsFormatProbe {
	return &RootfsFormatProbe{TemplateDir: templateDir, ReflinkInterval: time.Minute}
}

// Formats returns the format list to report and, when erofs is missing, why.
func (p *RootfsFormatProbe) Formats(kernelVariant, kernelDigest string) (string, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	reason := p.erofsBlockedLocked(kernelVariant, kernelDigest)
	formats := RootfsFormatsExt4Erofs
	if reason != "" {
		formats = RootfsFormatsExt4
	}
	if !p.reported || reason != p.lastReason {
		p.reported = true
		p.lastReason = reason
		if reason != "" {
			p.logf("layered EROFS templates are not supported on this node, reporting %s=%s: %s",
				ComponentRootfsFormats, formats, reason)
		} else {
			p.logf("layered EROFS templates are supported on this node, reporting %s=%s",
				ComponentRootfsFormats, formats)
		}
	}
	return formats, reason
}

func (p *RootfsFormatProbe) erofsBlockedLocked(kernelVariant, kernelDigest string) string {
	arch := p.Arch
	if arch == "" {
		arch = runtime.GOARCH
	}
	if arch != erofsArch {
		return "architecture " + arch + " is not verified for EROFS with DAX (only " + erofsArch + ")"
	}
	kernels := p.Kernels
	if kernels == nil {
		kernels = EROFSDAXKernels
	}
	digest := strings.ToLower(strings.TrimSpace(kernelDigest))
	if digest == "" {
		return "the active guest kernel cannot be identified"
	}
	if _, ok := kernels[digest]; !ok {
		variant := kernelVariant
		if variant == "" {
			variant = "unknown variant"
		}
		return "the active guest kernel " + digest + " (" + variant + ") is not verified for EROFS with DAX"
	}
	dir := ""
	if p.TemplateDir != nil {
		dir = strings.TrimSpace(p.TemplateDir())
	}
	if dir == "" {
		return "the template image directory is unknown"
	}
	if err := p.reflinkLocked(dir); err != nil {
		return "the template image directory does not support reflink: " + err.Error()
	}
	return ""
}

func (p *RootfsFormatProbe) reflinkLocked(dir string) error {
	now := time.Now()
	if p.reflinkProbed && p.reflinkDir == dir && p.ReflinkInterval > 0 && now.Sub(p.reflinkAt) < p.ReflinkInterval {
		return p.reflinkErr
	}
	probe := p.Reflink
	if probe == nil {
		probe = probeTemplateDir
	}
	p.reflinkErr = probe(dir)
	p.reflinkAt = now
	p.reflinkDir = dir
	p.reflinkProbed = true
	return p.reflinkErr
}

// probeTemplateDir creates the template image directory when a node has no
// template yet, as preparing the first artifact would, and probes it: a node
// must be able to report erofs before it has ever stored a rootfs.
func probeTemplateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return reflink.Probe(dir)
}

func (p *RootfsFormatProbe) logf(format string, args ...any) {
	if p.Logf != nil {
		p.Logf(format, args...)
		return
	}
	log.L.Infof(format, args...)
}
