// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func readPackagedConfig(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("../../dynamicconf/conf.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func decodePackagedConfig(t *testing.T, data []byte) Config {
	t.Helper()
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestStageConfig(t *testing.T) {
	packaged := readPackagedConfig(t)
	defaults := decodePackagedConfig(t, packaged)
	const inline = `common:
  default_dns_servers: [10.96.0.10]
  operator_allow_out: [10.1.0.0/16]
  global_egress_policy: {deny_enabled: true, deny_out: [192.0.2.0/24]}
`
	const block = `common:
  global_egress_policy:
    deny_enabled: true
    deny_out:
      - 192.0.2.17/24
      - 10.0.0.0/8
`
	for _, tc := range []struct {
		name, installed string
		wantErr         bool
	}{
		{"fresh", "", false},
		{"pre-policy", "common: {default_dns_servers: [10.0.0.53]}", false},
		{"installed without common", "meta_server_config:\n  meta_server_endpoint: old\n", false},
		{"null installed host", "host: null\n", false},
		{"inline policy", inline, false},
		{"block policy", block, false},
		{"disabled policy", "common:\n  global_egress_policy: {deny_enabled: false, deny_out: [10.0.0.0/8]}", false},
		{"omitted switch", "common:\n  global_egress_policy: {deny_out: [10.0.0.0/8]}", false},
		{"empty policy", "common:\n  global_egress_policy: {}", false},
		{"omitted list", "common:\n  global_egress_policy: {deny_enabled: true}", false},
		{"null list", "common:\n  global_egress_policy: {deny_enabled: true, deny_out: null}", false},
		{"empty list", "common:\n  global_egress_policy: {deny_enabled: true, deny_out: []}", false},
		{"null policy", "common: {global_egress_policy: null, operator_allow_out: null}", false},
		{"preserved dns learn switch off", "common:\n  dns_learn_server_ip_check_enabled: false", false},
		{"preserved dns learn switch on", "common:\n  dns_learn_server_ip_check_enabled: true", false},
		{"invalid YAML", "common: [", true},
		{"duplicate policy", block + "  global_egress_policy: {}\n", true},
		{"bad policy switch", "common:\n  global_egress_policy: {deny_enabled: invalid}", true},
		{"unknown policy field", "common:\n  global_egress_policy: {deny_enable: true}", true},
		{"bad CIDR", "common:\n  global_egress_policy: {deny_enabled: false, deny_out: [bad]}", true},
		{"bad DNS server", "common:\n  default_dns_servers: [not-an-ip]", true},
		{"bad operator_allow_out", "common:\n  operator_allow_out: [not-a-cidr]", true},
		{"bad dns learn switch", "common:\n  dns_learn_server_ip_check_enabled: invalid", true},
		{"non-mapping common", "common: [a]\n", true},
		{"non-mapping host", "host: [a]\n", true},
		{"bad host mem_limit", "host:\n  quota:\n    mem_limit: not-a-quantity\n", true},
		{"bad host creation_concurrent_num", "host:\n  quota:\n    creation_concurrent_num: -1\n", true},
		{"bad host cpu overcommit", "host:\n  quota:\n    cpu_overcommit_factor: 99\n", true},
		{"bad host mem overcommit", "host:\n  quota:\n    mem_overcommit_factor: 9\n", true},
		{"bad host gc duration", "host:\n  gc:\n    code_expiration_time: forever\n", true},
		{"bad host image gc duration", "host:\n  gc:\n    image_expiration_time: 0s\n", true},
		{"null document", "null\n", true},
		{"comment-only document", "# empty\n", true},
		{"non-mapping document", "- a\n- b\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var installed []byte
			if tc.installed != "" {
				installed = []byte(tc.installed)
			}
			data, runErr := StageBytes(packaged, installed)
			if tc.wantErr {
				if runErr == nil || data != nil {
					t.Fatalf("expected failure without output; got output=%s err=%v", data, runErr)
				}
				return
			}
			if runErr != nil {
				t.Fatal(runErr)
			}
			got := decodePackagedConfig(t, data)
			var before, after struct {
				Common map[string]any `yaml:"common"`
			}
			if err := yaml.Unmarshal([]byte(tc.installed), &before); err != nil {
				t.Fatal(err)
			}
			if err := yaml.Unmarshal(data, &after); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"global_egress_policy", "default_dns_servers", "operator_allow_out", "dns_learn_server_ip_check_enabled"} {
				if want, exists := before.Common[key]; exists {
					if actual, ok := after.Common[key]; !ok || !reflect.DeepEqual(actual, want) {
						t.Fatalf("changed installed %s: got %#v, want %#v", key, actual, want)
					}
				} else if key == "global_egress_policy" {
					if installed == nil {
						p := got.Common.GlobalEgressPolicy
						if p == nil || !p.DenyEnabled || len(p.DenyOut) != 14 {
							t.Fatalf("fresh stage lost packaged global egress defaults: %+v", p)
						}
					} else if _, ok := after.Common[key]; ok {
						t.Fatal("upgrade introduced global_egress_policy")
					}
				} else if key == "dns_learn_server_ip_check_enabled" {
					if tc.installed == "" && !got.Common.DNSLearnServerIPCheckEnabled {
						t.Fatal("fresh stage lost packaged dns_learn_server_ip_check_enabled")
					}
					if tc.installed != "" && got.Common.DNSLearnServerIPCheckEnabled {
						t.Fatal("upgrade without dns_learn_server_ip_check_enabled must keep legacy false")
					}
				}
			}
			// Non-network, non-host sibling fields must come from the staged package.
			got.Common.GlobalEgressPolicy = defaults.Common.GlobalEgressPolicy
			got.Common.DefaultDNSServers = defaults.Common.DefaultDNSServers
			got.Common.OperatorAllowOut = defaults.Common.OperatorAllowOut
			got.Common.DNSLearnServerIPCheckEnabled = defaults.Common.DNSLearnServerIPCheckEnabled
			if !reflect.DeepEqual(got, defaults) || !bytes.Contains(data, []byte("# Node-local allowlist")) {
				t.Fatal("lost packaged siblings or comments")
			}
		})
	}
}

func TestStageConfigPreservesHostSettings(t *testing.T) {
	packaged := readPackagedConfig(t)
	defaults := decodePackagedConfig(t, packaged)

	t.Run("full host override", func(t *testing.T) {
		installed := `common:
  global_egress_policy:
    deny_enabled: true
    deny_out: [192.0.2.0/24]
host:
  scheduler_label: memory-pool
  quota:
    mcpu_limit: 8000
    mem_limit: "9445Mi"
    mvm_limit: 18
    creation_concurrent_num: 3
    cpu_overcommit_factor: 1.5
    mem_overcommit_factor: 1.25
    paused_resource_release_ratio: 0.8
  gc:
    code_expiration_time: "48h"
    image_expiration_time: "12h"
`
		data, err := StageBytes(packaged, []byte(installed))
		if err != nil {
			t.Fatal(err)
		}
		got := decodePackagedConfig(t, data)
		q := got.HostConf.Quota
		if got.HostConf.SchedulerLabel != "memory-pool" ||
			q.Cpu != 8000 || q.Mem != "9445Mi" || q.MvmLimit != 18 || q.CreationConcurrentNum != 3 ||
			q.CpuOvercommitFactor != 1.5 || q.MemOvercommitFactor != 1.25 || q.PausedResourceReleaseRatio != 0.8 ||
			got.HostConf.GC.CodeExpirationTime != "48h" || got.HostConf.GC.ImageExpirationTime != "12h" {
			t.Fatalf("host settings not preserved: %+v", got.HostConf)
		}
		if !got.Common.GlobalEgressPolicy.DenyEnabled || !bytes.Contains(data, []byte("# Node-local global egress")) {
			t.Fatal("lost common policy or package comments")
		}
	})

	t.Run("explicit zeros win and missing subfields keep package defaults", func(t *testing.T) {
		stagedText := string(packaged)
		for _, r := range [][2]string{
			{"    mcpu_limit: 0\n", "    mcpu_limit: 5000\n"},
			{"    mem_limit: \"\"\n", "    mem_limit: \"2Gi\"\n"},
			{"    mvm_limit: 0\n", "    mvm_limit: 7\n"},
			{"    paused_resource_release_ratio: 0.0\n", "    paused_resource_release_ratio: 0.5\n"},
		} {
			stagedText = strings.Replace(stagedText, r[0], r[1], 1)
		}
		installed := `host:
  scheduler_label: edge-pool
  quota:
    mcpu_limit: 0
    mem_limit: ""
    paused_resource_release_ratio: 0.0
`
		data, err := StageBytes([]byte(stagedText), []byte(installed))
		if err != nil {
			t.Fatal(err)
		}
		got := decodePackagedConfig(t, data)
		if got.HostConf.SchedulerLabel != "edge-pool" || got.HostConf.Quota.Cpu != 0 ||
			got.HostConf.Quota.Mem != "" || got.HostConf.Quota.PausedResourceReleaseRatio != 0.0 {
			t.Fatalf("explicit zero/empty values not preserved: %+v", got.HostConf)
		}
		if got.HostConf.Quota.MvmLimit != 7 || got.HostConf.GC != defaults.HostConf.GC {
			t.Fatalf("missing subfields did not keep package defaults: %+v", got.HostConf)
		}
	})

	t.Run("null nested mappings fall back to package defaults", func(t *testing.T) {
		installed := "host:\n  scheduler_label: edge-pool\n  quota: null\n  gc: null\n"
		data, err := StageBytes(packaged, []byte(installed))
		if err != nil {
			t.Fatal(err)
		}
		got := decodePackagedConfig(t, data)
		if got.HostConf.SchedulerLabel != "edge-pool" || got.HostConf.GC != defaults.HostConf.GC {
			t.Fatalf("null nested mappings broke defaults: %+v", got.HostConf)
		}
	})

	t.Run("expands installed aliases", func(t *testing.T) {
		installed := "pool: &p edge-pool\nhost:\n  scheduler_label: *p\n"
		data, err := StageBytes(packaged, []byte(installed))
		if err != nil {
			t.Fatal(err)
		}
		got := decodePackagedConfig(t, data)
		if got.HostConf.SchedulerLabel != "edge-pool" || bytes.Contains(data, []byte("*p")) {
			t.Fatalf("alias not expanded cleanly: label=%q", got.HostConf.SchedulerLabel)
		}
	})

	t.Run("missing staged host mapping is rejected", func(t *testing.T) {
		_, err := StageBytes([]byte("common:\n  enable_pf_mode: false\n"), []byte("host:\n  quota:\n    mcpu_limit: 4000\n"))
		if err == nil || !strings.Contains(err.Error(), "missing host mapping") {
			t.Fatalf("expected missing staged host mapping error, got %v", err)
		}
	})
}

func TestStageFile(t *testing.T) {
	packaged := readPackagedConfig(t)
	dir := t.TempDir()
	stagedPath := filepath.Join(dir, "conf.yaml")
	installedPath := filepath.Join(dir, "installed.yaml")
	const installed = "host:\n  scheduler_label: pool-a\n  quota:\n    mcpu_limit: 8000\n"

	if err := os.WriteFile(stagedPath, packaged, 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installedPath, []byte(installed), 0600); err != nil {
		t.Fatal(err)
	}
	if err := StageFile(stagedPath, installedPath); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(stagedPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0640 {
		t.Fatalf("staged mode = %#o, want 0640", info.Mode().Perm())
	}
	data, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := decodePackagedConfig(t, data); got.HostConf.SchedulerLabel != "pool-a" || got.HostConf.Quota.Cpu != 8000 {
		t.Fatalf("merged file lost host settings: %+v", got.HostConf)
	}

	// Error must leave staged file untouched.
	badInstalled := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(badInstalled, []byte("host:\n  quota:\n    mem_limit: not-a-quantity\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := StageFile(stagedPath, badInstalled); err == nil {
		t.Fatal("expected validation error")
	}
	after, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, data) {
		t.Fatal("staged file changed on validation error")
	}
}

func TestStageConfigPreservesDefaultLivenessProbe(t *testing.T) {
	packaged := readPackagedConfig(t)

	installed := "common:\n  default_liveness_probe:\n    enabled: true\n"
	data, err := StageBytes(packaged, []byte(installed))
	if err != nil {
		t.Fatal(err)
	}
	got := decodePackagedConfig(t, data)
	if got.Common.DefaultLivenessProbe == nil || got.Common.DefaultLivenessProbe.Enabled == nil ||
		!*got.Common.DefaultLivenessProbe.Enabled {
		t.Fatalf("default_liveness_probe not preserved: %+v", got.Common.DefaultLivenessProbe)
	}
	prev := cfg.Swap(&got)
	t.Cleanup(func() { cfg.Store(prev) })
	if !DefaultLivenessProbeEnabled() {
		t.Fatal("preserved default_liveness_probe did not enable the switch")
	}

	fresh, err := StageBytes(packaged, []byte("common: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := decodePackagedConfig(t, fresh); got.Common.DefaultLivenessProbe != nil {
		t.Fatalf("default_liveness_probe injected without installed key: %+v", got.Common.DefaultLivenessProbe)
	}
}
