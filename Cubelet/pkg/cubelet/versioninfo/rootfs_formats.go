// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package versioninfo

import (
	"os"
	"runtime"
	"strconv"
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
// pmem with DAX have been verified. arm64 can be opened by an operator with
// EnvAllowARM64; no other architecture can.
const (
	erofsArch      = "amd64"
	erofsOptInArch = "arm64"
)

// Operator settings, read when the probe is created. They let an operator who
// verified guest EROFS with DAX on a kernel or an arm64 node open it there,
// without a Cubelet release.
const (
	// EnvExtraKernelDigests lists further verified guest kernels as comma
	// separated sha256:<64 hex> digests of their vmlinux. They are accepted
	// in addition to EROFSDAXKernels, never instead of it; malformed entries
	// are ignored with a warning.
	EnvExtraKernelDigests = "CUBELET_EROFS_EXTRA_KERNEL_DIGESTS"
	// EnvAllowARM64, when true ("1", "true"), lets an arm64 node report
	// erofs. Its guest kernel must still be listed.
	EnvAllowARM64 = "CUBELET_EROFS_ALLOW_ARM64"
)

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
//   - the node is amd64, the only verified architecture, or arm64 with
//     AllowARM64;
//   - the active guest kernel (bm or pvm) is in EROFSDAXKernels or in
//     ExtraKernels.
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
	// ExtraKernels are kernels an operator verified (EnvExtraKernelDigests),
	// accepted in addition to Kernels or EROFSDAXKernels.
	ExtraKernels map[string]string
	// AllowARM64 lets an arm64 node report erofs (EnvAllowARM64).
	AllowARM64 bool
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
// reflink check runs at most once a minute, and the operator settings come
// from the environment.
func NewRootfsFormatProbe(templateDir func() string) *RootfsFormatProbe {
	p := &RootfsFormatProbe{TemplateDir: templateDir, ReflinkInterval: time.Minute}
	p.ApplyEnv(os.Getenv)
	return p
}

// ApplyEnv reads EnvExtraKernelDigests and EnvAllowARM64 through getenv.
// Malformed values are reported and ignored, so a typo never opens erofs.
func (p *RootfsFormatProbe) ApplyEnv(getenv func(string) string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	digests, invalid := ParseKernelDigests(getenv(EnvExtraKernelDigests))
	for _, entry := range invalid {
		p.warnf("%s: ignoring %q, want sha256:<64 hex digits> of a vmlinux", EnvExtraKernelDigests, entry)
	}
	p.ExtraKernels = nil
	if len(digests) > 0 {
		p.ExtraKernels = make(map[string]string, len(digests))
		for _, d := range digests {
			p.ExtraKernels[d] = EnvExtraKernelDigests
		}
		p.logf("%s: also accepting guest kernels %s for layered EROFS", EnvExtraKernelDigests, strings.Join(digests, ","))
	}
	p.AllowARM64 = false
	if raw := strings.TrimSpace(getenv(EnvAllowARM64)); raw != "" {
		allow, err := strconv.ParseBool(raw)
		if err != nil {
			p.warnf("%s: ignoring %q, want true or false", EnvAllowARM64, raw)
		} else {
			p.AllowARM64 = allow
		}
	}
}

// ParseKernelDigests splits a comma separated list of vmlinux digests. It
// returns the well formed ones, lowercased and without duplicates, and the
// malformed entries as given. Empty entries are skipped.
func ParseKernelDigests(raw string) (digests, invalid []string) {
	seen := map[string]bool{}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		d := strings.ToLower(entry)
		if !isKernelDigest(d) {
			invalid = append(invalid, entry)
			continue
		}
		if !seen[d] {
			seen[d] = true
			digests = append(digests, d)
		}
	}
	return digests, invalid
}

// isKernelDigest reports whether d is "sha256:" and 64 lowercase hex digits.
func isKernelDigest(d string) bool {
	hex, ok := strings.CutPrefix(d, "sha256:")
	if !ok || len(hex) != 64 {
		return false
	}
	for _, c := range hex {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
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
	switch {
	case arch == erofsArch:
	case arch == erofsOptInArch && p.AllowARM64:
	case arch == erofsOptInArch:
		return "architecture " + arch + " is not verified for EROFS with DAX (set " + EnvAllowARM64 + "=1 once it is)"
	default:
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
	_, listed := kernels[digest]
	if !listed {
		_, listed = p.ExtraKernels[digest]
	}
	if !listed {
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

func (p *RootfsFormatProbe) warnf(format string, args ...any) {
	if p.Logf != nil {
		p.Logf(format, args...)
		return
	}
	log.L.Warnf(format, args...)
}
