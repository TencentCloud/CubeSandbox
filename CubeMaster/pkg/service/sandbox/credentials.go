// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

var (
	credentialName        = regexp.MustCompile("^[a-zA-Z_][a-zA-Z0-9_]{0,255}$")
	credentialPlaceholder = regexp.MustCompile("^cube_ph_[0-9a-f]{64}$")
	credentialHostLabel   = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")
)

// IsCredentialPlaceholder recognizes the two simple UUIDs issued by CubeAPI,
// including in snapshots that no longer have the original network binding.
func IsCredentialPlaceholder(value string) bool {
	return credentialPlaceholder.MatchString(value)
}

// Keep this list aligned with CubeAPI's FORBIDDEN_ENV_NAMES.
func validCredentialName(name string) bool {
	if !credentialName.MatchString(name) {
		return false
	}
	switch strings.ToUpper(name) {
	case "BASH_ENV", "ENV", "LD_PRELOAD", "LD_AUDIT", "LD_LIBRARY_PATH", "LD_ORIGIN_PATH",
		"DYLD_INSERT_LIBRARIES", "DYLD_LIBRARY_PATH", "GCONV_PATH", "PATH", "PYTHONPATH",
		"NODE_PATH", "JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS", "GEM_PATH", "RUBYOPT", "RUBYLIB",
		"PERL5LIB", "PERLLIB", "CLASSPATH", "IFS":
		return false
	}
	return true
}

// CubeAPI lowercases the wire format. Require the same canonical form as
// CubeEgress, which compares it to lowercase SNI and Host values.
func validCredentialHost(host string) bool {
	if host == "*" {
		return true
	}
	if len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(strings.TrimPrefix(host, "*."), ".") {
		if !credentialHostLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func validateAgentCredentials(cfg *types.CubeNetworkConfig) error {
	if len(cfg.Credentials) > 32 {
		return errors.New("network.credentials exceeds 32 bindings")
	}
	allow := false
	for _, rule := range cfg.Rules {
		if rule == nil || rule.Action == nil {
			continue
		}
		if len(rule.Action.Inject) > 0 {
			return errors.New("network credentials cannot be combined with static injection")
		}
		allow = allow || rule.Action.Allow
	}
	if !allow {
		return errors.New("network credentials require an L7 allow rule")
	}
	names, placeholders := map[string]bool{}, map[string]bool{}
	for i, c := range cfg.Credentials {
		// Reject by index only. The request contains untrusted secret material.
		if c == nil || !validCredentialName(c.Name) || names[c.Name] ||
			len(c.Secret) == 0 || len(c.Secret) > 4096 || !utf8.ValidString(c.Secret) || strings.IndexFunc(c.Secret, unicode.IsControl) >= 0 ||
			(!c.Header && !c.Body) || len(c.AllowedHosts) == 0 || len(c.AllowedHosts) > 64 {
			return fmt.Errorf("invalid network.credentials[%d]", i)
		}
		names[c.Name] = true
		// Rotation can omit placeholders. The authoritative value is
		// recovered by name under the lock, never taken from the caller.
		if c.Placeholder != "" {
			if !IsCredentialPlaceholder(c.Placeholder) || placeholders[c.Placeholder] {
				return fmt.Errorf("invalid network.credentials[%d].placeholder", i)
			}
			placeholders[c.Placeholder] = true
		}
		for _, host := range c.AllowedHosts {
			if !validCredentialHost(host) {
				return fmt.Errorf("invalid network.credentials[%d].allowed_hosts", i)
			}
		}
	}
	return nil
}
