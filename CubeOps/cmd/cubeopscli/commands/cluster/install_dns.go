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
	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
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

var configureDenyCommand = cli.Command{
	Name:   "configure-deny",
	Hidden: true,
	Usage:  "set global_egress_deny_enabled in the one-click installer's staged Cubelet config offline",
	Flags: []cli.Flag{
		cli.StringFlag{Name: "defaults", Required: true},
		cli.StringFlag{Name: "legacy"},
		cli.StringFlag{Name: "enabled"},
	},
	Action: func(c *cli.Context) error {
		var override *bool
		if c.IsSet("enabled") {
			raw := strings.TrimSpace(c.String("enabled"))
			v := strings.EqualFold(raw, "true")
			if !v && !strings.EqualFold(raw, "false") {
				return fmt.Errorf("invalid CUBELET_GLOBAL_EGRESS_DENY_ENABLED %q (expected true or false)", raw)
			}
			override = &v
		}
		enabled, err := configureDeny(c.String("defaults"), c.String("legacy"), override)
		if err != nil {
			return err
		}
		fmt.Println(enabled)
		return nil
	},
}

var configureOperatorAllowOutCommand = cli.Command{
	Name:   "configure-operator-allow-out",
	Hidden: true,
	Usage:  "preserve legacy operator_allow_out in the one-click installer's staged Cubelet config offline",
	Flags: []cli.Flag{
		cli.StringFlag{Name: "defaults", Required: true},
		cli.StringFlag{Name: "legacy"},
	},
	Action: func(c *cli.Context) error {
		cidrs, err := configureOperatorAllowOut(c.String("defaults"), c.String("legacy"))
		if err != nil {
			return err
		}
		fmt.Println(strings.Join(cidrs, ","))
		return nil
	},
}

type cubeletPolicy struct {
	Common struct {
		Operator                []string `yaml:"operator_allow_out"`
		DNS                     []string `yaml:"default_dns_servers"`
		GlobalEgressDenyEnabled *bool    `yaml:"global_egress_deny_enabled"`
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

// Read live settings rather than the last install's environment on upgrade.
func readLegacyPolicy(path string) (cubeletPolicy, error) {
	old, err := readCubeletPolicy(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return cubeletPolicy{}, fmt.Errorf("read legacy Cubelet config %s: %w", path, err)
	}
	return old, nil
}

func configureDNS(defaults, legacy string, override []string) ([]string, error) {
	pkg, err := readCubeletPolicy(defaults)
	if err != nil {
		return nil, fmt.Errorf("read staged Cubelet config %s: %w", defaults, err)
	}
	selected := override
	if selected == nil && legacy != "" {
		old, err := readLegacyPolicy(legacy)
		if err != nil {
			return nil, err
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

	return servers, replaceStagedCommon(defaults, "default_dns_servers", servers, false)
}

func configureDeny(defaults, legacy string, override *bool) (bool, error) {
	pkg, err := readCubeletPolicy(defaults)
	if err != nil {
		return false, fmt.Errorf("read staged Cubelet config %s: %w", defaults, err)
	}
	selected := override
	if selected == nil && legacy != "" {
		old, err := readLegacyPolicy(legacy)
		if err != nil {
			return false, err
		}
		selected = old.Common.GlobalEgressDenyEnabled
	}
	if selected == nil {
		selected = pkg.Common.GlobalEgressDenyEnabled
	}
	val := selected != nil && *selected
	if pkg.Common.GlobalEgressDenyEnabled != nil && *pkg.Common.GlobalEgressDenyEnabled == val {
		return val, nil
	}

	return val, replaceStagedCommon(defaults, "global_egress_deny_enabled", val, false)
}

func configureOperatorAllowOut(defaults, legacy string) ([]string, error) {
	if legacy == "" {
		return nil, nil
	}
	old, err := readLegacyPolicy(legacy)
	if err != nil {
		return nil, err
	}
	cidrs := make([]string, 0, len(old.Common.Operator))
	for _, raw := range old.Common.Operator {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		canonical, err := globalegress.ValidateDenyTarget(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid legacy common.operator_allow_out %q: %w", raw, err)
		}
		if !slices.Contains(cidrs, canonical) {
			cidrs = append(cidrs, canonical)
		}
	}
	if len(cidrs) == 0 {
		return nil, nil
	}

	return cidrs, replaceStagedCommon(defaults, "operator_allow_out", cidrs, true)
}

// Only the staged package is writable. Preserve unrelated settings and comments.
func replaceStagedCommon(defaults, key string, value any, createIfMissing bool) error {
	doc, err := parser.ParseFile(defaults, parser.ParseComments)
	if err != nil {
		return err
	}
	path := new(yaml.PathBuilder).Root().Child("common").Child(key).Build()
	if _, err := path.FilterFile(doc); err == nil {
		raw, err := yaml.Marshal(value)
		if err != nil {
			return err
		}
		if err := path.ReplaceWithReader(doc, bytes.NewReader(raw)); err != nil {
			return err
		}
	} else if !createIfMissing {
		return fmt.Errorf("locate staged common.%s: %w", key, err)
	} else {
		commonPath := new(yaml.PathBuilder).Root().Child("common").Build()
		if _, err := commonPath.FilterFile(doc); err != nil {
			return fmt.Errorf("locate staged common: %w", err)
		}
		raw, err := yaml.Marshal(map[string]any{key: value})
		if err != nil {
			return err
		}
		if err := commonPath.MergeFromReader(doc, bytes.NewReader(raw)); err != nil {
			return err
		}
	}
	return os.WriteFile(defaults, []byte(doc.String()), 0600)
}
