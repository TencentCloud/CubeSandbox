// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"errors"
	"fmt"
	"strings"
)

// ReadyVariant describes one READY shared-remote (JFS/Cubestor) template
// variant that exists but does not match a target node's current host facts.
type ReadyVariant struct {
	VariantID     string
	KernelRelease string // origin host kernel the variant was built on; empty when unknown
}

// NoCompatibleVariantError reports that a shared-remote warm template still
// has READY variants, but none matches the target node's current
// restore-compatibility class. The expected trigger is a host booting a
// different kernel (or reporting different CPUID facts) than the one a
// variant was built on: the strict (cpuid_hash, host_kernel_release)
// contract stays in force, and the mismatch is reported specifically instead
// of surfacing as a generic scheduling failure. It unwraps to
// ErrTemplateHasNoReadyReplica so existing sentinel checks, including the
// rootfs-only fallback, keep working.
type NoCompatibleVariantError struct {
	TemplateID       string
	NodeID           string
	TargetKernel     string
	RequestedVariant string
	FactsIncomplete  bool
	ReadyVariants    []ReadyVariant
}

func (e *NoCompatibleVariantError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "template %s has no variant compatible with node %s", e.TemplateID, e.NodeID)
	if e.FactsIncomplete {
		b.WriteString(": node host facts are incomplete (missing cpuid_hash or host_kernel_release)")
	} else if e.TargetKernel != "" {
		fmt.Fprintf(&b, ": node now runs kernel %s", e.TargetKernel)
	}
	if e.RequestedVariant != "" {
		fmt.Fprintf(&b, ", which requires variant %s", e.RequestedVariant)
	}
	if len(e.ReadyVariants) == 0 {
		b.WriteString("; no READY variant is recorded")
	} else {
		b.WriteString("; READY variants on record were built for other host facts:")
		for i := range e.ReadyVariants {
			rv := &e.ReadyVariants[i]
			if rv.KernelRelease != "" {
				fmt.Fprintf(&b, " %s (built for kernel %s)", rv.VariantID, rv.KernelRelease)
			} else {
				fmt.Fprintf(&b, " %s (origin host facts unknown)", rv.VariantID)
			}
			if i < len(e.ReadyVariants)-1 {
				b.WriteByte(',')
			}
		}
	}
	b.WriteString("; rebuild the variant for the current node with template redo")
	return b.String()
}

func (e *NoCompatibleVariantError) Unwrap() error { return ErrTemplateHasNoReadyReplica }

// noCompatibleVariantAs extracts the diagnostic detail from a variant-binding
// failure when the resolver reported a concrete compatibility mismatch.
func noCompatibleVariantAs(err error) (*NoCompatibleVariantError, bool) {
	var noCompat *NoCompatibleVariantError
	if errors.As(err, &noCompat) {
		return noCompat, true
	}
	return nil, false
}
