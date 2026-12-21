// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/containerd/continuity"
	"github.com/urfave/cli/v2"
	"gopkg.in/yaml.v3"

	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs/globalegress"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
)

// Installers run the new package's cubecli before replacing the live tree.
// Only the staged file is writable; no running service is needed.
var stageConfig = &cli.Command{
	Name:   "stage-config",
	Hidden: true,
	Flags: []cli.Flag{
		&cli.StringFlag{Name: "staged", Required: true},
		&cli.StringFlag{Name: "installed"},
	},
	Action: stageNetworkConfig,
}

func stageNetworkConfig(c *cli.Context) error {
	path := c.String("staged")
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("%s: expected a YAML mapping", path)
	}
	common := mappingValue(doc.Content[0], "common")
	if common.Kind != yaml.MappingNode {
		return fmt.Errorf("%s: missing common mapping", path)
	}

	if old := c.String("installed"); old != "" {
		raw, err := os.ReadFile(old)
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			return fmt.Errorf("%s: config file is empty", old)
		}
		var installedDoc yaml.Node
		if err := yaml.Unmarshal(raw, &installedDoc); err != nil {
			return fmt.Errorf("%s: %w", old, err)
		}
		if len(installedDoc.Content) == 0 || installedDoc.Content[0].Kind != yaml.MappingNode {
			return fmt.Errorf("%s: expected a YAML mapping", old)
		}
		var installed struct {
			Common map[string]yaml.Node `yaml:"common"`
		}
		if err := installedDoc.Decode(&installed); err != nil {
			return fmt.Errorf("%s: %w", old, err)
		}
		// Preserve node-local network settings verbatim. Never merge subfields
		// with package defaults, even when deny_out is omitted or explicitly null.
		for _, key := range []string{"global_egress_policy", "default_dns_servers", "operator_allow_out", "dns_learn_server_ip_check_enabled"} {
			if node, ok := installed.Common[key]; ok {
				*mappingValue(common, key) = node
			}
		}
		// Older releases had no DNS server IP check. A missing key must keep
		// that legacy behaviour instead of picking up the new package default.
		if _, ok := installed.Common["dns_learn_server_ip_check_enabled"]; !ok {
			*mappingValue(common, "dns_learn_server_ip_check_enabled") = yaml.Node{
				Kind:  yaml.ScalarNode,
				Tag:   "!!bool",
				Value: "false",
			}
		}
	}

	// Keep the package's sibling fields, ordering and comments. Decode with
	// Cubelet's Config type and validate common.global_egress_policy,
	// common.default_dns_servers, common.operator_allow_out, and
	// common.dns_learn_server_ip_check_enabled before replacing the staged file.
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return err
	}
	var staged config.Config
	if err := yaml.Unmarshal(buf.Bytes(), &staged); err != nil {
		return fmt.Errorf("invalid staged Cubelet config: %w", err)
	}
	if _, err := config.ResolveGlobalEgressPolicy(staged.Common.GlobalEgressPolicy); err != nil {
		return err
	}
	for _, dns := range staged.Common.DefaultDNSServers {
		trimmed := strings.TrimSpace(dns)
		if trimmed == "" {
			continue
		}
		if net.ParseIP(trimmed) == nil {
			return fmt.Errorf("invalid common.default_dns_servers entry: %q", trimmed)
		}
	}
	opAllow := make([]string, 0, len(staged.Common.OperatorAllowOut))
	for _, item := range staged.Common.OperatorAllowOut {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			opAllow = append(opAllow, trimmed)
		}
	}
	if _, err := globalegress.NormalizeOperatorAllowOut(opAllow); err != nil {
		return fmt.Errorf("invalid common.operator_allow_out: %w", err)
	}
	mode := info.Mode().Perm()
	if mode == 0 {
		mode = 0644
	}
	return continuity.AtomicWriteFile(path, buf.Bytes(), mode)
}

func mappingValue(mapping *yaml.Node, key string) *yaml.Node {
	for i := 0; i < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	value := &yaml.Node{}
	mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, value)
	return value
}
