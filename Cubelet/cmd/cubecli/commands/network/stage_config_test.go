// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/urfave/cli/v2"
	"gopkg.in/yaml.v3"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
)

func TestStageNetworkConfig(t *testing.T) {
	packaged, err := os.ReadFile("../../../../dynamicconf/conf.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var defaults config.Config
	if err := yaml.Unmarshal(packaged, &defaults); err != nil {
		t.Fatal(err)
	}
	const inline = `common:
  default_dns_servers: [10.96.0.10]
  operator_allow_out: [10.1.0.0/16]
  global_egress_policy: {deny_enabled: true, deny_out: [192.0.2.0/24]}
host:
  scheduler_label: old
`
	const block = `common:
  global_egress_policy:
    deny_enabled: true

    # Preserve the original list, including order and host bits.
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
		{"installed without common", "host:\n  scheduler_label: old\n", false},
		{"inline policy", inline, false},
		{"block policy", block, false},
		{"disabled with list", strings.Replace(block, "true", "false", 1), false},
		{"omitted list", "common:\n  global_egress_policy: {deny_enabled: true}", false},
		{"null list", "common:\n  global_egress_policy: {deny_enabled: true, deny_out: null}", false},
		{"empty list", "common:\n  global_egress_policy: {deny_enabled: true, deny_out: []}", false},
		{"null policy", "common: {global_egress_policy: null, operator_allow_out: null}", false},
		{"invalid YAML", "common: [", true},
		{"duplicate policy", block + "  global_egress_policy: {}\n", true},
		{"oversized inherited list", block + strings.Repeat("      - 10.0.0.0/8\n", 512), true},
		{"bad switch", "common:\n  global_egress_policy: {deny_enabled: invalid}", true},
		{"null switch", "common:\n  global_egress_policy: {deny_enabled: null}", true},
		{"empty switch", "common:\n  global_egress_policy:\n    deny_enabled:\n", true},
		{"unknown policy switch typo", "common:\n  global_egress_policy: {deny_enable: true}", true},
		{"unknown policy list typo", "common:\n  global_egress_policy: {deny_enabled: true, denyout: [10.0.0.0/8]}", true},
		{"non-mapping policy", "common:\n  global_egress_policy: true", true},
		{"bad inherited CIDR", "common:\n  global_egress_policy: {deny_out: [bad]}", true},
		{"bad CIDR while disabled", "common:\n  global_egress_policy: {deny_enabled: false, deny_out: [bad]}", true},
		{"bad inherited DNS server", "common:\n  default_dns_servers: [not-an-ip]", true},
		{"bad inherited operator_allow_out", "common:\n  operator_allow_out: [not-a-cidr]", true},
		{"bad inherited dns learn switch", "common:\n  dns_learn_server_ip_check_enabled: invalid", true},
		{"preserved dns learn switch on", "common:\n  dns_learn_server_ip_check_enabled: true", false},
		{"preserved dns learn switch off", "common:\n  dns_learn_server_ip_check_enabled: false", false},
		{"null installed document", "null\n", true},
		{"comment-only installed document", "# empty\n", true},
		{"non-mapping installed document", "- a\n- b\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			staged, old := filepath.Join(dir, "new.yaml"), filepath.Join(dir, "old.yaml")
			const stagedMode os.FileMode = 0640
			if err := os.WriteFile(staged, packaged, stagedMode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(staged, stagedMode); err != nil {
				t.Fatal(err)
			}
			args := []string{"cubecli", "network", "stage-config", "--staged=" + staged}
			if tc.installed != "" {
				if err := os.WriteFile(old, []byte(tc.installed), 0644); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--installed="+old)
			}
			var output bytes.Buffer
			app := &cli.App{Commands: []*cli.Command{Command}, Writer: &output}
			runErr := app.Run(args)
			if tc.installed != "" {
				if data, err := os.ReadFile(old); err != nil || string(data) != tc.installed {
					t.Fatalf("installed file changed: %s, %v", data, err)
				}
			}
			data, err := os.ReadFile(staged)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantErr {
				if runErr == nil || !bytes.Equal(data, packaged) {
					t.Fatalf("expected failure without modifying the staged file; got %v", runErr)
				}
				return
			}
			if runErr != nil {
				t.Fatal(runErr)
			}
			info, err := os.Stat(staged)
			if err != nil {
				t.Fatal(err)
			}
			if gotMode := info.Mode().Perm(); gotMode != stagedMode {
				t.Fatalf("staged file mode = %#o, want %#o", gotMode, stagedMode)
			}
			if output.Len() != 0 {
				t.Fatalf("unexpected stdout: %q", output.String())
			}
			var got config.Config
			if err := yaml.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			// Compare YAML values, not Go zero values: omitted, null and [] must
			// survive as written, not be backfilled or silently normalized.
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
				} else {
					switch key {
					case "global_egress_policy":
						if !reflect.DeepEqual(got.Common.GlobalEgressPolicy, defaults.Common.GlobalEgressPolicy) {
							t.Fatal("lost packaged policy")
						}
					case "default_dns_servers":
						if !reflect.DeepEqual(got.Common.DefaultDNSServers, defaults.Common.DefaultDNSServers) {
							t.Fatal("lost packaged default_dns_servers")
						}
					case "operator_allow_out":
						if !reflect.DeepEqual(got.Common.OperatorAllowOut, defaults.Common.OperatorAllowOut) {
							t.Fatal("lost packaged operator_allow_out")
						}
					case "dns_learn_server_ip_check_enabled":
						if tc.installed == "" {
							if !got.Common.DNSLearnServerIPCheckEnabled {
								t.Fatal("fresh stage lost packaged dns_learn_server_ip_check_enabled")
							}
						} else if got.Common.DNSLearnServerIPCheckEnabled {
							t.Fatal("upgrade without dns_learn_server_ip_check_enabled must keep legacy false")
						}
					}
				}
			}
			// Non-network sibling fields (e.g. host, timeouts) must come from
			// the staged package, not the installed file.
			got.Common.GlobalEgressPolicy = defaults.Common.GlobalEgressPolicy
			got.Common.DefaultDNSServers = defaults.Common.DefaultDNSServers
			got.Common.OperatorAllowOut = defaults.Common.OperatorAllowOut
			got.Common.DNSLearnServerIPCheckEnabled = defaults.Common.DNSLearnServerIPCheckEnabled
			if !reflect.DeepEqual(got, defaults) || !bytes.Contains(data, []byte("# Node-local global egress")) {
				t.Fatal("lost packaged siblings or comments")
			}
		})
	}
}

func TestStageNetworkConfigRejectsEmptyInstalled(t *testing.T) {
	packaged, err := os.ReadFile("../../../../dynamicconf/conf.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"zero_bytes": "",
		"whitespace": "  \n\t\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			staged, old := filepath.Join(dir, "new.yaml"), filepath.Join(dir, "old.yaml")
			if err := os.WriteFile(staged, packaged, 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(old, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			app := &cli.App{Commands: []*cli.Command{Command}, Writer: &output}
			if err := app.Run([]string{"cubecli", "network", "stage-config", "--staged=" + staged, "--installed=" + old}); err == nil {
				t.Fatalf("%s: expected empty --installed file to fail", name)
			}
			data, err := os.ReadFile(staged)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(data, packaged) {
				t.Fatalf("%s: staged file was modified on error", name)
			}
		})
	}
}
