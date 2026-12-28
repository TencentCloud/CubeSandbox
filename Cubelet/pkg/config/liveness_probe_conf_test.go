// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import "testing"

func TestDefaultLivenessProbeDisabledByDefault(t *testing.T) {
	prev := cfg.Swap(nil)
	t.Cleanup(func() { cfg.Store(prev) })

	if DefaultLivenessProbeEnabled() {
		t.Fatal("default liveness probe must be off when unset")
	}
}

func TestDefaultLivenessProbeExplicitOptIn(t *testing.T) {
	prev := cfg.Swap(nil)
	t.Cleanup(func() { cfg.Store(prev) })

	on := true
	cfg.Store(&Config{Common: &CommonConf{
		DefaultLivenessProbe: &DefaultLivenessProbeConf{Enabled: &on},
	}})
	if !DefaultLivenessProbeEnabled() {
		t.Fatal("explicit opt-in must enable the default probe")
	}
	off := false
	cfg.Store(&Config{Common: &CommonConf{
		DefaultLivenessProbe: &DefaultLivenessProbeConf{Enabled: &off},
	}})
	if DefaultLivenessProbeEnabled() {
		t.Fatal("explicit disable must turn the default probe off")
	}
}
