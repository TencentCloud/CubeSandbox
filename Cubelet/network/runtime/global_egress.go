// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package runtime

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/network/runtime/systemnet"
	cubeletconfig "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// collectNodeLocalGlobalDenyCIDRs gathers the host/node-local IPv4 addresses
// and CIDRs that should be auto-appended to global_deny_out when
// auto_deny_node_local is enabled.
func collectNodeLocalGlobalDenyCIDRs(cfg Config, device *systemnet.HostDevice, cubeRouter *systemnet.CubeRouter) []string {
	var raw []string
	if device != nil && device.IP != nil && device.IP.To4() != nil {
		raw = append(raw, device.IP.To4().String()+"/32")
	}
	if cubeRouter != nil && cubeRouter.NATIP != nil && cubeRouter.NATIP.To4() != nil {
		raw = append(raw, cubeRouter.NATIP.To4().String()+"/32")
	}
	if strings.TrimSpace(cfg.CIDR) != "" {
		raw = append(raw, strings.TrimSpace(cfg.CIDR))
	}
	if strings.TrimSpace(cfg.CubeRouterCIDR) != "" {
		raw = append(raw, strings.TrimSpace(cfg.CubeRouterCIDR))
	}
	return dedupeCanonicalCIDRs(raw)
}

func dedupeCanonicalCIDRs(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		canonical, err := cubevs.ValidateGlobalDenyTarget(v)
		if err != nil {
			CubeLog.WithContext(context.Background()).Warnf(
				"network runtime ignoring invalid node-local global deny CIDR %q: %v", v, err,
			)
			continue
		}
		if _, exists := seen[canonical]; exists {
			continue
		}
		seen[canonical] = struct{}{}
		out = append(out, canonical)
	}
	sort.Strings(out)
	return out
}

// BuildGlobalEgressPolicyOptions aggregates the 3 allowlist sources
// (global_egress_policy.allow_out, platform default_dns_servers:53/udp+tcp,
// operator_allow_out) and 2 denylist sources (global_egress_policy.deny_out
// defaulting to DefaultGlobalDenyOutCIDRs, plus nodeLocalCIDRs).
func BuildGlobalEgressPolicyOptions(common *cubeletconfig.CommonConf, nodeLocalCIDRs []string) (cubevs.GlobalEgressPolicyOptions, error) {
	var policy *cubeletconfig.GlobalEgressPolicyConf
	if common != nil {
		policy = common.GlobalEgressPolicy
	}

	denySet := make(map[string]struct{})
	addDeny := func(raw string) error {
		canonical, err := cubevs.ValidateGlobalDenyTarget(raw)
		if err != nil {
			return fmt.Errorf("invalid global deny_out entry %q: %w", raw, err)
		}
		denySet[canonical] = struct{}{}
		return nil
	}
	for _, cidr := range policy.EffectiveDenyOut() {
		if err := addDeny(cidr); err != nil {
			return cubevs.GlobalEgressPolicyOptions{}, err
		}
	}
	if policy.EffectiveAutoDenyNodeLocal() {
		for _, cidr := range nodeLocalCIDRs {
			if err := addDeny(cidr); err != nil {
				return cubevs.GlobalEgressPolicyOptions{}, err
			}
		}
	}

	allowSet := make(map[string]struct{})
	addAllow := func(raw string) error {
		canonical, err := cubevs.ValidateGlobalAllowTarget(raw)
		if err != nil {
			return fmt.Errorf("invalid global allow_out entry %q: %w", raw, err)
		}
		allowSet[canonical] = struct{}{}
		return nil
	}
	for _, entry := range policy.EffectiveAllowOut() {
		if err := addAllow(entry); err != nil {
			return cubevs.GlobalEgressPolicyOptions{}, err
		}
	}
	if common != nil {
		if policy.EffectiveAutoAllowDefaultDNS() {
			for _, dns := range common.DefaultDNSServers {
				ip := net.ParseIP(strings.TrimSpace(dns))
				if ip == nil || ip.To4() == nil {
					continue
				}
				ip4 := ip.To4().String()
				_ = addAllow(ip4 + ":53:udp")
				_ = addAllow(ip4 + ":53:tcp")
			}
		}
		for _, op := range common.OperatorAllowOut {
			if err := addAllow(op); err != nil {
				return cubevs.GlobalEgressPolicyOptions{}, err
			}
		}
	}

	denyOut := make([]string, 0, len(denySet))
	for k := range denySet {
		denyOut = append(denyOut, k)
	}
	sort.Strings(denyOut)

	allowOut := make([]string, 0, len(allowSet))
	for k := range allowSet {
		allowOut = append(allowOut, k)
	}
	sort.Strings(allowOut)

	return cubevs.GlobalEgressPolicyOptions{
		AllowOut: allowOut,
		DenyOut:  denyOut,
	}, nil
}

// setOperatorAllowOut updates the controller's live operator_allow_out list so
// per-sandbox TAP registration and global_allow_out always share one source of
// truth across startup and hotswap reloads.
func (s *NetworkController) setOperatorAllowOut(entries []string) {
	copied := append([]string(nil), entries...)
	s.operatorAllowMu.Lock()
	s.operatorAllowOut = copied
	s.operatorAllowSynced = true
	s.operatorAllowMu.Unlock()
}

// getOperatorAllowOut returns the current operator_allow_out list, preferring
// the latest config synced through SyncGlobalEgressPolicyFromConfig and falling
// back to startup cfg.OperatorAllowOut when no sync has run yet.
func (s *NetworkController) getOperatorAllowOut() []string {
	s.operatorAllowMu.RLock()
	if s.operatorAllowSynced {
		out := append([]string(nil), s.operatorAllowOut...)
		s.operatorAllowMu.RUnlock()
		return out
	}
	s.operatorAllowMu.RUnlock()
	return s.cfg.OperatorAllowOut
}

// SyncGlobalEgressPolicyFromConfig builds and applies the node-wide global
// egress policy into CubeVS and updates the applied status reported in
// Cubelet heartbeats.
func (s *NetworkController) SyncGlobalEgressPolicyFromConfig(cfg *cubeletconfig.Config) error {
	s.globalEgressSyncMu.Lock()
	defer s.globalEgressSyncMu.Unlock()

	var common *cubeletconfig.CommonConf
	if cfg != nil {
		common = cfg.Common
	}
	var policy *cubeletconfig.GlobalEgressPolicyConf
	if common != nil {
		policy = common.GlobalEgressPolicy
	}

	recordErr := func(err error) error {
		cubeletconfig.RecordGlobalEgressError(err)
		return err
	}

	opts, err := BuildGlobalEgressPolicyOptions(common, s.nodeLocalDenyCIDRs)
	if err != nil {
		CubeLog.WithContext(context.Background()).Errorf("network runtime build global egress policy failed: err=%v", err)
		return recordErr(err)
	}
	specHash, err := cubeletconfig.ComputeGlobalEgressSpecHash(policy)
	if err != nil {
		CubeLog.WithContext(context.Background()).Errorf("network runtime hash global egress policy failed: err=%v", err)
		return recordErr(err)
	}

	if err := s.cubevsAdapter.SyncGlobalEgressPolicy(opts); err != nil {
		CubeLog.WithContext(context.Background()).Errorf(
			"network runtime sync global egress policy failed: spec_hash=%s deny_count=%d allow_count=%d err=%v",
			specHash, len(opts.DenyOut), len(opts.AllowOut), err,
		)
		return recordErr(err)
	}

	if common != nil {
		s.setOperatorAllowOut(common.OperatorAllowOut)
	}

	cubeletconfig.SetGlobalEgressAppliedStatus(cubeletconfig.GlobalEgressAppliedStatus{
		SpecHash:   specHash,
		DenyCount:  len(opts.DenyOut),
		AllowCount: len(opts.AllowOut),
	})
	CubeLog.WithContext(context.Background()).Infof(
		"network runtime synced global egress policy: spec_hash=%s deny_count=%d allow_count=%d",
		specHash, len(opts.DenyOut), len(opts.AllowOut),
	)
	return nil
}

type globalEgressConfigWatcher struct {
	controller *NetworkController
}

func (w *globalEgressConfigWatcher) OnEvent(cfg *cubeletconfig.Config) {
	_ = w.controller.SyncGlobalEgressPolicyFromConfig(cfg)
}

func (w *globalEgressConfigWatcher) OnEventResult(cfg *cubeletconfig.Config) bool {
	return w.controller.SyncGlobalEgressPolicyFromConfig(cfg) == nil
}
