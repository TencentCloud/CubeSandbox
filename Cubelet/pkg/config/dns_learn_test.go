// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestDNSLearnServerIPCheckMissingKeyIsFalse(t *testing.T) {
	var c Config
	if err := yaml.Unmarshal([]byte("common:\n  default_dns_servers: [1.1.1.1]\n"), &c); err != nil {
		t.Fatal(err)
	}
	if c.Common == nil || c.Common.DNSLearnServerIPCheckEnabled {
		t.Fatalf("missing key must stay false, got %+v", c.Common)
	}
}

func TestDNSLearnServerIPCheckHotReload(t *testing.T) {
	prev := cfg.Swap(nil)
	t.Cleanup(func() { cfg.Store(prev) })

	if GetDNSLearnServerIPCheckEnabled() {
		t.Fatal("nil config must report the switch as false")
	}

	l := &listener{}
	l.OnEvent(&Config{Common: &CommonConf{DNSLearnServerIPCheckEnabled: true}})
	if !GetDNSLearnServerIPCheckEnabled() {
		t.Fatal("expected hot-reloaded switch to be true")
	}

	l.OnEvent(&Config{Common: &CommonConf{DNSLearnServerIPCheckEnabled: false}})
	if GetDNSLearnServerIPCheckEnabled() {
		t.Fatal("expected hot-reloaded switch to be false")
	}
}
