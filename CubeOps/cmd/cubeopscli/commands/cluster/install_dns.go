// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/parser"
	"github.com/urfave/cli"
)

var configureDNSCommand = cli.Command{
	Name:   "configure-dns",
	Hidden: true,
	Usage:  "set DNS in the one-click installer's staged Cubelet config offline",
	Flags: []cli.Flag{
		cli.StringFlag{Name: "defaults", Required: true},
		cli.StringFlag{Name: "legacy"},
		cli.StringFlag{Name: "servers"},
	},
	Action: func(c *cli.Context) error {
		var override []string
		if c.IsSet("servers") {
			override = strings.Split(c.String("servers"), ",")
		}
		servers, err := configureDNS(c.String("defaults"), c.String("legacy"), override)
		if err != nil {
			return err
		}
		fmt.Println(strings.Join(servers, ","))
		return nil
	},
}

type cubeletPolicy struct {
	Common struct {
		Operator []string `yaml:"operator_allow_out"`
		DNS      []string `yaml:"default_dns_servers"`
	} `yaml:"common"`
}

func readCubeletPolicy(path string) (cubeletPolicy, error) {
	var cfg cubeletPolicy
	data, err := os.ReadFile(path)
	if err == nil {
		err = yaml.Unmarshal(data, &cfg)
	}
	return cfg, err
}

// Only the staged package is writable. Read the installed YAML, not the last
// install's environment, so manual DNS changes survive an upgrade.
func configureDNS(defaults, legacy string, override []string) ([]string, error) {
	pkg, err := readCubeletPolicy(defaults)
	if err != nil {
		return nil, fmt.Errorf("read staged Cubelet config %s: %w", defaults, err)
	}
	selected := override
	if selected == nil && legacy != "" {
		old, err := readCubeletPolicy(legacy)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read legacy Cubelet config %s: %w", legacy, err)
		}
		selected = old.Common.DNS
	}
	// An explicitly empty installed list must not enable the package resolver.
	if selected == nil {
		selected = pkg.Common.DNS
	}

	servers := make([]string, 0, len(selected))
	hasIPv4 := false
	for _, raw := range selected {
		raw = strings.TrimSpace(raw)
		if raw == "" && override == nil {
			continue // Cubelet ignores blank YAML entries; explicit CSV is strict.
		}
		ip, err := netip.ParseAddr(raw)
		if err != nil || ip.Zone() != "" {
			return nil, fmt.Errorf("invalid CUBE_SANDBOX_DNS_SERVERS / common.default_dns_servers entry %q", raw)
		}
		ip = ip.Unmap()
		hasIPv4 = hasIPv4 || ip.Is4()
		if !slices.Contains(servers, ip.String()) {
			servers = append(servers, ip.String())
		}
	}
	if !hasIPv4 {
		fmt.Fprintln(os.Stderr, "WARNING: no IPv4 DNS servers; global egress grants only support IPv4")
	}
	if slices.Equal(pkg.Common.DNS, servers) {
		return servers, nil
	}

	// Replace just the list, preserving unrelated settings and YAML comments.
	doc, err := parser.ParseFile(defaults, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	path := new(yaml.PathBuilder).Root().Child("common").Child("default_dns_servers").Build()
	if _, err := path.FilterFile(doc); err != nil {
		return nil, fmt.Errorf("locate staged common.default_dns_servers: %w", err)
	}
	list, err := yaml.Marshal(servers)
	if err != nil {
		return nil, err
	}
	if err := path.ReplaceWithReader(doc, bytes.NewReader(list)); err != nil {
		return nil, err
	}
	if err := os.WriteFile(defaults, []byte(doc.String()), 0600); err != nil {
		return nil, err
	}
	return servers, nil
}
