// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/hotswap"
)

func TestResolveGlobalEgressPolicyExplicitOnly(t *testing.T) {
	// Nil config produces a disabled empty policy.
	got, err := ResolveGlobalEgressPolicy(nil)
	if err != nil {
		t.Fatalf("ResolveGlobalEgressPolicy(nil): %v", err)
	}
	if got.DenyEnabled || len(got.Spec.DenyOut) != 0 {
		t.Fatalf("unexpected nil policy: %+v", got)
	}

	// Omitted, null, and [] deny_out all resolve to an empty denylist.
	for name, raw := range map[string]string{
		"omitted": "global_egress_policy:\n  deny_enabled: true\n",
		"null":    "global_egress_policy:\n  deny_enabled: true\n  deny_out: null\n",
		"empty":   "global_egress_policy:\n  deny_enabled: true\n  deny_out: []\n",
	} {
		var c CommonConf
		if err := yaml.Unmarshal([]byte(raw), &c); err != nil {
			t.Fatalf("unmarshal %s: %v", name, err)
		}
		got, err = ResolveGlobalEgressPolicy(c.GlobalEgressPolicy)
		if err != nil {
			t.Fatalf("ResolveGlobalEgressPolicy(%s): %v", name, err)
		}
		if !got.DenyEnabled || len(got.Spec.DenyOut) != 0 {
			t.Fatalf("%s: expected deny_enabled=true and empty deny_out, got %+v", name, got)
		}
	}

	// Explicit deny_out is canonicalized, deduplicated, and sorted.
	got, err = ResolveGlobalEgressPolicy(&GlobalEgressPolicyConf{
		DenyEnabled: true,
		DenyOut:     []string{"192.168.0.1/16", "10.0.0.1/8", "10.0.0.0/8"},
	})
	if err != nil {
		t.Fatalf("ResolveGlobalEgressPolicy(custom): %v", err)
	}
	if !slices.Equal(got.Spec.DenyOut, []string{"10.0.0.0/8", "192.168.0.0/16"}) {
		t.Fatalf("unexpected deny_out: %v", got.Spec.DenyOut)
	}

	// Invalid targets fail validation even when deny_enabled is false.
	if _, err := ResolveGlobalEgressPolicy(&GlobalEgressPolicyConf{DenyEnabled: false, DenyOut: []string{"not-a-cidr"}}); err == nil {
		t.Fatal("expected invalid deny_out to fail")
	}

	// Exceeding the 512-entry limit fails validation.
	oversized := make([]string, 513)
	for i := range oversized {
		oversized[i] = fmt.Sprintf("10.0.%d.%d/32", i/256, i%256)
	}
	if _, err := ResolveGlobalEgressPolicy(&GlobalEgressPolicyConf{DenyEnabled: true, DenyOut: oversized}); err == nil {
		t.Fatal("expected oversized deny_out to fail")
	}

	// Only the packaged fresh-install config enables the 14 CIDRs by default.
	data, err := os.ReadFile(filepath.Join("..", "..", "dynamicconf", "conf.yaml"))
	if err != nil {
		t.Fatalf("read packaged conf.yaml: %v", err)
	}
	var packaged Config
	if err := yaml.Unmarshal(data, &packaged); err != nil {
		t.Fatalf("unmarshal packaged conf.yaml: %v", err)
	}
	got, err = ResolveGlobalEgressPolicy(packaged.Common.GlobalEgressPolicy)
	if err != nil {
		t.Fatalf("ResolveGlobalEgressPolicy(packaged): %v", err)
	}
	if !got.DenyEnabled || len(got.Spec.DenyOut) != 14 {
		t.Fatalf("packaged conf.yaml: want deny_enabled=true and 14 CIDRs, got %+v", got)
	}
}

func TestGlobalEgressPolicyHotReload(t *testing.T) {
	prev := cfg.Swap(nil)
	t.Cleanup(func() { cfg.Store(prev) })

	if got := GetGlobalEgressPolicy(); got.DenyEnabled || len(got.Spec.DenyOut) != 0 {
		t.Fatalf("unexpected nil-config policy: %+v", got)
	}

	l := &listener{}
	l.OnEvent(&Config{Common: &CommonConf{
		DefaultDNSServers: []string{"10.0.0.53"},
		OperatorAllowOut:  []string{"10.0.0.2/32:443:TCP"},
		GlobalEgressPolicy: &GlobalEgressPolicyConf{
			DenyEnabled: true,
			DenyOut:     []string{"10.0.0.0/8"},
		},
	}})
	got := GetGlobalEgressPolicy()
	if !got.DenyEnabled || !slices.Equal(got.Spec.DenyOut, []string{"10.0.0.0/8"}) ||
		!slices.Equal(got.DefaultDNSServers, []string{"10.0.0.53"}) ||
		!slices.Equal(got.OperatorAllowOut, []string{"10.0.0.2:443:tcp"}) || !slices.Equal(GetOperatorAllowOut(), got.OperatorAllowOut) {
		t.Fatalf("expected hot-reloaded policy, got %+v", got)
	}

	// Invalid reload must preserve the last valid policy.
	l.OnEvent(&Config{Common: &CommonConf{
		GlobalEgressPolicy: &GlobalEgressPolicyConf{
			DenyEnabled: false,
			DenyOut:     []string{"bad-target"},
		},
	}})
	got = GetGlobalEgressPolicy()
	if !got.DenyEnabled || !slices.Equal(got.Spec.DenyOut, []string{"10.0.0.0/8"}) ||
		len(got.DefaultDNSServers) != 1 || len(got.OperatorAllowOut) != 1 {
		t.Fatalf("invalid reload must preserve last valid policy, got %+v", got)
	}

	l.OnEvent(&Config{Common: &CommonConf{
		GlobalEgressPolicy: &GlobalEgressPolicyConf{DenyEnabled: true, DenyOut: []string{"192.0.2.0/24"}},
	}})
	got = GetGlobalEgressPolicy()
	if !got.DenyEnabled || !slices.Equal(got.Spec.DenyOut, []string{"192.0.2.0/24"}) ||
		len(got.DefaultDNSServers) != 0 || len(got.OperatorAllowOut) != 0 || len(GetOperatorAllowOut()) != 0 {
		t.Fatalf("corrected policy was not applied: %+v", got)
	}

	// Missing top-level common mapping (e.g. truncated reload) must preserve
	// the last valid policy instead of clearing enforcement.
	l.OnEvent(&Config{})
	got = GetGlobalEgressPolicy()
	if !got.DenyEnabled || !slices.Equal(got.Spec.DenyOut, []string{"192.0.2.0/24"}) {
		t.Fatalf("reload missing common section must preserve last valid policy, got %+v", got)
	}

	// Removing global_egress_policy inside common clears deny_enabled and deny_out.
	l.OnEvent(&Config{Common: &CommonConf{}})
	got = GetGlobalEgressPolicy()
	if got.DenyEnabled || len(got.Spec.DenyOut) != 0 {
		t.Fatalf("removing global_egress_policy must clear policy, got %+v", got)
	}
}

func TestGlobalEgressPolicyStrictUnmarshal(t *testing.T) {
	// Misspelled keys, duplicate keys, non-mappings, and wrong types must fail
	// unmarshaling instead of silently defaulting to deny_enabled=false / empty deny_out.
	for name, raw := range map[string]string{
		"typo_deny_enable":     "common:\n  global_egress_policy:\n    deny_enable: true\n",
		"typo_denyout":         "common:\n  global_egress_policy:\n    deny_enabled: true\n    denyout: [10.0.0.0/8]\n",
		"unexpected_allow_out": "common:\n  global_egress_policy:\n    deny_enabled: true\n    allow_out: [10.0.0.0/8]\n",
		"duplicate_key":        "common:\n  global_egress_policy:\n    deny_enabled: true\n    deny_enabled: false\n",
		"non_mapping_bool":     "common:\n  global_egress_policy: true\n",
		"non_mapping_seq":      "common:\n  global_egress_policy: [10.0.0.0/8]\n",
		"string_deny_enabled":  "common:\n  global_egress_policy:\n    deny_enabled: \"true\"\n",
		"null_deny_enabled":    "common:\n  global_egress_policy:\n    deny_enabled: null\n",
		"empty_deny_enabled":   "common:\n  global_egress_policy:\n    deny_enabled:\n",
		"tilde_deny_enabled":   "common:\n  global_egress_policy:\n    deny_enabled: ~\n",
		"scalar_deny_out":      "common:\n  global_egress_policy:\n    deny_out: 10.0.0.0/8\n",
	} {
		var c Config
		err := yaml.Unmarshal([]byte(raw), &c)
		if err == nil {
			t.Fatalf("%s: expected unmarshal error, got %+v", name, c.Common.GlobalEgressPolicy)
		}
		if strings.HasPrefix(name, "typo_") || name == "unexpected_allow_out" {
			if !strings.Contains(err.Error(), "unknown field") {
				t.Fatalf("%s: expected unknown field error, got %v", name, err)
			}
		}
	}

	// YAML alias referencing a valid mapping is accepted.
	aliasYAML := `
_policy: &pol
  deny_enabled: true
  deny_out:
    - 10.0.0.0/8
common:
  global_egress_policy: *pol
`
	var aliased Config
	if err := yaml.Unmarshal([]byte(aliasYAML), &aliased); err != nil {
		t.Fatalf("alias YAML should succeed: %v", err)
	}
	if aliased.Common == nil || aliased.Common.GlobalEgressPolicy == nil ||
		!aliased.Common.GlobalEgressPolicy.DenyEnabled ||
		!slices.Equal(aliased.Common.GlobalEgressPolicy.DenyOut, []string{"10.0.0.0/8"}) {
		t.Fatalf("unexpected aliased policy: %+v", aliased.Common)
	}
}

type funcWatcher func(*Config)

func (f funcWatcher) OnEvent(c *Config) { f(c) }

func TestGlobalEgressPolicyFileHotReloadFailClosed(t *testing.T) {
	prevCfg := cfg.Swap(nil)
	listenerMutex.Lock()
	prevListeners := append([]Watcher(nil), listeners...)
	listeners = nil
	listenerMutex.Unlock()
	t.Cleanup(func() {
		listenerMutex.Lock()
		listeners = prevListeners
		listenerMutex.Unlock()
		cfg.Store(prevCfg)
	})

	dir := t.TempDir()
	path := filepath.Join(dir, "conf.yaml")
	initial := "common:\n  global_egress_policy:\n    deny_enabled: true\n    deny_out:\n      - 10.0.0.0/8\n"
	if err := os.WriteFile(path, []byte(initial), 0644); err != nil {
		t.Fatal(err)
	}

	w, err := hotswap.NewWatcher(path, 60, &Config{})
	if err != nil {
		t.Fatal(err)
	}
	w.AppendWatcher(&listener{})
	data, err := w.Init()
	if err != nil {
		t.Fatalf("watcher.Init: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	initCfg, err := preHandle(data.(*Config))
	if err != nil {
		t.Fatal(err)
	}
	if err := validate(initCfg); err != nil {
		t.Fatal(err)
	}
	cfg.Store(initCfg)

	reloaded := make(chan ResolvedGlobalEgressPolicy, 4)
	AppendConfigWatcher(funcWatcher(func(c *Config) {
		resolved, err := ResolveGlobalEgressPolicy(c.Common.GlobalEgressPolicy)
		if err == nil {
			reloaded <- resolved
		}
	}))

	// Simulate in-place truncation (O_TRUNC), comment-only write, missing
	// common section, and misspelled key under global_egress_policy.
	for name, bad := range map[string]string{
		"truncate_empty": "",
		"comment_only":   "# writing...\n",
		"missing_common": "host:\n  scheduler_label: s1\n",
		"typo_key":       "common:\n  global_egress_policy:\n    deny_enable: true\n    deny_out: [192.0.2.0/24]\n",
	} {
		if err := os.WriteFile(path, []byte(bad), 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		// Give fsnotify a brief window to deliver the write event.
		select {
		case got := <-reloaded:
			t.Fatalf("%s: bad config unexpectedly reloaded: %+v", name, got)
		case <-time.After(150 * time.Millisecond):
		}
		got := GetGlobalEgressPolicy()
		if !got.DenyEnabled || !slices.Equal(got.Spec.DenyOut, []string{"10.0.0.0/8"}) {
			t.Fatalf("%s: active policy was wiped: %+v", name, got)
		}
	}

	// A subsequent valid write must hot-reload cleanly.
	updated := "common:\n  global_egress_policy:\n    deny_enabled: true\n    deny_out:\n      - 192.0.2.0/24\n"
	if err := os.WriteFile(path, []byte(updated), 0644); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-reloaded:
		if !got.DenyEnabled || !slices.Equal(got.Spec.DenyOut, []string{"192.0.2.0/24"}) {
			t.Fatalf("unexpected reloaded policy: %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for valid hot-reload")
	}
}

func TestOperatorAllowlistValidation(t *testing.T) {
	for _, s := range []string{
		"invalid",
		"api.example.com",
		"10.0.0.1",
		"::1/128",
		"::ffff:10.0.0.0/104",
		"10.0.0.0/99",
		"10.20.0.0/24:443:tcp",
		"10.20.0.5:0:tcp",
		"10.20.0.5:080:tcp",
		"10.20.0.5:65536:tcp",
		"10.20.0.5:80:sctp",
	} {
		if _, err := preHandle(&Config{Common: &CommonConf{OperatorAllowOut: []string{s}}}); err == nil {
			t.Errorf("accepted invalid operator_allow_out %q", s)
		}
	}
	c, err := preHandle(&Config{Common: &CommonConf{OperatorAllowOut: []string{
		" 10.204.0.10/32 ",
		"",
		"10.20.0.99/24",
		"10.96.0.10/32:53:UDP",
		"10.96.0.10:53:udp",
		"10.20.0.5:443:TCP",
		"10.20.0.5/32:ICMP",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = validate(c); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"10.204.0.10/32",
		"10.20.0.0/24",
		"10.96.0.10:53:udp",
		"10.20.0.5:443:tcp",
		"10.20.0.5:icmp",
	}
	if !slices.Equal(c.Common.OperatorAllowOut, want) {
		t.Fatalf("normalized operator_allow_out = %v, want %v", c.Common.OperatorAllowOut, want)
	}

	// Empty / nil operator_allow_out is valid; >512 unique entries fails.
	if emptyCfg, err := preHandle(&Config{Common: &CommonConf{OperatorAllowOut: nil}}); err != nil || len(emptyCfg.Common.OperatorAllowOut) != 0 {
		t.Fatalf("nil operator_allow_out: cfg=%v err=%v", emptyCfg, err)
	}
	oversized := make([]string, 513)
	for i := range oversized {
		oversized[i] = fmt.Sprintf("10.0.0.1:%d:tcp", i+1)
	}
	if _, err := preHandle(&Config{Common: &CommonConf{OperatorAllowOut: oversized}}); err == nil {
		t.Fatal("expected >512 operator_allow_out entries to fail")
	}
}
