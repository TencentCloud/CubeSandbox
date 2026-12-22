// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"fmt"
	"regexp"
	"strings"
)

// Sandbox name rules mirror the template alias contract documented in
// docs/guide/template-aliases.md ("Rules and behavior"): lowercase
// alphanumeric and hyphens, starting with an alphanumeric character,
// 1-64 characters. The same regex family already guards template aliases
// (CubeMaster/pkg/templatecenter/request_validation.go), so callers meet one
// naming contract across both object kinds.
var sandboxNameValidationRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// sandboxIDRe matches the generated sandbox_id shape (32 lowercase hex
// chars, Cubelet/pkg/utils/uid.go GenerateID). A name must not collide with
// that namespace: CubeProxy routes `<port>-<id-or-name>` through a single
// slot and resolves ids first (sandbox_backend.lua), so a 32-hex name could
// never be reached via routing - it would be treated as an id and 404/502.
// Rejecting the shape at create time removes the ambiguity at its source.
var sandboxIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ValidateSandboxName validates the optional caller-specified sandbox name.
// An empty (or whitespace-only) name means "not specified" and is valid.
func ValidateSandboxName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	if strings.HasPrefix(name, "tpl-") || strings.HasPrefix(name, "snap-") {
		return fmt.Errorf("sandbox name %q must not start with 'tpl-' or 'snap-'", name)
	}
	if sandboxIDRe.MatchString(name) {
		return fmt.Errorf("sandbox name %q must not be a 32-hex sandbox id shape", name)
	}
	if !sandboxNameValidationRe.MatchString(name) {
		return fmt.Errorf("sandbox name %q must match ^[a-z0-9][a-z0-9-]{0,63}$ (lowercase alphanumeric and hyphens, start alphanumeric, max 64)", name)
	}
	return nil
}
