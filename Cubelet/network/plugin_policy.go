// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package network

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	networkruntime "github.com/tencentcloud/CubeSandbox/Cubelet/network/runtime"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/netfile"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func buildNetworkRuntimeCubeNetworkConfig(request *cubebox.RunCubeSandboxRequest) *networkruntime.CubeNetworkConfig {
	if request == nil {
		return nil
	}
	return mapRunRequestCubeNetworkConfig(request.GetCubeNetworkConfig())
}

func mapRunRequestCubeNetworkConfig(in *cubebox.CubeNetworkConfig) *networkruntime.CubeNetworkConfig {
	if in == nil {
		return nil
	}
	out := &networkruntime.CubeNetworkConfig{
		AllowOut: append([]string(nil), in.GetAllowOut()...),
		DenyOut:  append([]string(nil), in.GetDenyOut()...),
		Rules:    mapRunRequestEgressRules(in.GetRules()),
	}
	if in.AllowInternetAccess != nil {
		allowInternetAccess := in.GetAllowInternetAccess()
		out.AllowInternetAccess = &allowInternetAccess
	}
	return out
}

func mapRunRequestEgressRules(in []*cubebox.EgressRule) []*networkruntime.EgressRule {
	if len(in) == 0 {
		return nil
	}
	out := make([]*networkruntime.EgressRule, 0, len(in))
	for _, r := range in {
		if r == nil {
			continue
		}
		out = append(out, &networkruntime.EgressRule{
			Name:   r.GetName(),
			Match:  mapRunRequestEgressRuleMatch(r.GetMatch()),
			Action: mapRunRequestEgressRuleAction(r.GetAction()),
		})
	}
	return out
}

func mapRunRequestEgressRuleMatch(in *cubebox.EgressRuleMatch) *networkruntime.EgressRuleMatch {
	if in == nil {
		return nil
	}
	out := &networkruntime.EgressRuleMatch{
		SNI:    in.Sni,
		Host:   in.Host,
		Method: append([]string(nil), in.GetMethod()...),
		Path:   in.Path,
		Scheme: in.Scheme,
	}
	if in.Port != nil {
		p := int(*in.Port)
		out.Port = &p
	}
	return out
}

func mapRunRequestEgressRuleAction(in *cubebox.EgressRuleAction) *networkruntime.EgressRuleAction {
	if in == nil {
		return nil
	}
	out := &networkruntime.EgressRuleAction{
		Allow: in.GetAllow(),
		Audit: in.Audit,
	}
	if len(in.GetInject()) > 0 {
		out.Inject = make([]*networkruntime.EgressRuleInject, 0, len(in.GetInject()))
		for _, inj := range in.GetInject() {
			if inj == nil {
				continue
			}
			out.Inject = append(out.Inject, &networkruntime.EgressRuleInject{
				Header: inj.GetHeader(),
				Secret: inj.GetSecret(),
				Format: inj.Format,
			})
		}
	}
	return out
}

func formatCubeNetworkAllowInternetAccess(cfg *networkruntime.CubeNetworkConfig) string {
	if cfg == nil || cfg.AllowInternetAccess == nil {
		return "default(true)"
	}
	if *cfg.AllowInternetAccess {
		return "true"
	}
	return "false"
}

func lenCubeNetworkList(cfg *networkruntime.CubeNetworkConfig, allow bool) int {
	if cfg == nil {
		return 0
	}
	if allow {
		return len(cfg.AllowOut)
	}
	return len(cfg.DenyOut)
}

func formatNetworkRuntimeCubeNetworkConfig(cfg *networkruntime.CubeNetworkConfig) string {
	if cfg == nil {
		return "allow_internet_access=default(true) allow_out=[] deny_out=[] rules=0"
	}
	return fmt.Sprintf(
		"allow_internet_access=%s allow_out=%v deny_out=%v rules=%d",
		formatCubeNetworkAllowInternetAccess(cfg),
		cfg.AllowOut,
		cfg.DenyOut,
		len(cfg.Rules),
	)
}

// Record IPv4 resolvers even when the current policy does not require DNS.
func dnsServersToAllowOutCIDRs(ctx context.Context, dnsServers []string) []string {
	if ctx == nil {
		ctx = context.Background()
	}
	cidrs := make([]string, 0, len(dnsServers))
	for _, dnsServer := range dnsServers {
		cidr, ok := dnsServerToCIDR(dnsServer)
		if !ok {
			if isIPv6DNSServer(dnsServer) {
				log.G(ctx).Warnf("skip IPv6 DNS server when appending DNS allow-out CIDR: dns_server=%s", strings.TrimSpace(dnsServer))
			}
			continue
		}
		cidrs = append(cidrs, cidr)
	}
	return cidrs
}

func dnsServerToCIDR(ip string) (string, bool) {
	parsedIP := net.ParseIP(strings.TrimSpace(ip))
	if parsedIP == nil {
		return "", false
	}
	if ipv4 := parsedIP.To4(); ipv4 != nil {
		return ipv4.String() + "/32", true
	}
	return "", false
}

func isIPv6DNSServer(ip string) bool {
	parsedIP := net.ParseIP(strings.TrimSpace(ip))
	return parsedIP != nil && parsedIP.To4() == nil
}

// ErrSandboxNetworkNotActive reports that the sandbox has no active network, so
// its policy cannot be updated. Callers map it to a client-visible conflict
// rather than an internal failure.
var ErrSandboxNetworkNotActive = networkruntime.ErrNetworkNotActive

// UpdateSandboxNetworkPolicy replaces a running sandbox's egress policy.
//
// cfg is the complete desired state as authored by the user; the runtime folds
// the sandbox's DNS resolver CIDRs back in, so callers pass exactly what the
// API received.
func UpdateSandboxNetworkPolicy(ctx context.Context, sandboxID string, cfg *cubebox.CubeNetworkConfig) error {
	if dnm == nil || dnm.tapPlugin == nil || dnm.tapPlugin.networkRuntime == nil {
		return fmt.Errorf("network runtime is not initialized")
	}
	if sandboxID == "" {
		return fmt.Errorf("sandbox id is empty")
	}
	return dnm.tapPlugin.networkRuntime.UpdateNetworkPolicy(ctx, &networkruntime.UpdateNetworkPolicyRequest{
		SandboxID:         sandboxID,
		CubeNetworkConfig: mapRunRequestCubeNetworkConfig(cfg),
		DNSAllowOutCIDRs:  hostDNSAllowOutCIDRs(ctx),
	})
}

// hostDNSAllowOutCIDRs resolves the node's default DNS servers as allow-out
// CIDRs. The runtime only needs this for sandboxes created before it started
// recording its own resolver list; those it recorded win. Per-container DNS
// overrides are not recoverable here, so such a legacy sandbox falls back to
// the node defaults — still better than losing DNS outright.
func hostDNSAllowOutCIDRs(ctx context.Context) []string {
	dns, err := netfile.ResolveEffectiveDNSConfig(nil)
	if err != nil {
		log.G(ctx).Warnf("update network policy: resolve host dns servers failed: %v", err)
		return nil
	}
	return dnsServersToAllowOutCIDRs(ctx, dns.Servers)
}

// ReadSandboxActivity returns the active TAP ifindex and kernel monotonic
// timestamp. Unsupported runtimes opt out rather than guessing from traffic.
func ReadSandboxActivity(id string) (uint32, uint64, error) {
	if dnm != nil && dnm.tapPlugin != nil {
		if r, ok := dnm.tapPlugin.networkRuntime.(interface {
			ReadSandboxActivity(string) (uint32, uint64, error)
		}); ok {
			return r.ReadSandboxActivity(id)
		}
	}
	return 0, 0, ErrSandboxNetworkNotActive
}

// IsSandboxNetworkNotActive reports whether err means the sandbox has no active
// network, which is a caller mistake (wrong or stopped sandbox) rather than a
// node-side failure.
func IsSandboxNetworkNotActive(err error) bool {
	return errors.Is(err, ErrSandboxNetworkNotActive)
}
