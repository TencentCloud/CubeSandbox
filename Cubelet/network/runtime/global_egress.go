// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package runtime

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/network/runtime/systemnet"
	cubeletconfig "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
)

const defaultGlobalEgressWatchInterval = 5 * time.Second

// collectNodeLocalGlobalDenyCIDRs gathers the host/node-local IPv4 addresses
// and CIDRs auto-appended to global_deny_out when auto_deny_node_local is true.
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
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		canonical, err := globalegress.ValidateDenyTarget(v)
		if err != nil {
			CubeLog.WithContext(context.Background()).Warnf("network runtime ignoring invalid node-local global deny CIDR %q: %v", v, err)
			continue
		}
		if _, dup := seen[canonical]; !dup {
			seen[canonical] = struct{}{}
			out = append(out, canonical)
		}
	}
	sort.Strings(out)
	return out
}

// BuildGlobalEgressPolicyOptions validates and translates a cluster spec plus
// node-local sources into CubeVS BPF map options.
// When spec.Enabled is false, both AllowOut and DenyOut are empty so CubeVS
// empties both global BPF maps.
func BuildGlobalEgressPolicyOptions(spec globalegress.Spec, common *cubeletconfig.CommonConf, nodeLocalCIDRs []string) (cubevs.GlobalEgressPolicyOptions, error) {
	norm, err := globalegress.NormalizeSpec(spec)
	if err != nil {
		return cubevs.GlobalEgressPolicyOptions{}, err
	}
	return buildNormalizedGlobalEgressPolicyOptions(norm, common, nodeLocalCIDRs)
}

func buildNormalizedGlobalEgressPolicyOptions(norm globalegress.Spec, common *cubeletconfig.CommonConf, nodeLocalCIDRs []string) (cubevs.GlobalEgressPolicyOptions, error) {
	if !norm.Enabled {
		return cubevs.GlobalEgressPolicyOptions{AllowOut: []string{}, DenyOut: []string{}}, nil
	}

	denySet := make(map[string]struct{}, len(norm.DenyOut)+len(nodeLocalCIDRs))
	for _, cidr := range norm.DenyOut {
		denySet[cidr] = struct{}{}
	}
	if norm.AutoDenyNodeLocal {
		for _, cidr := range nodeLocalCIDRs {
			canonical, err := globalegress.ValidateDenyTarget(cidr)
			if err != nil {
				return cubevs.GlobalEgressPolicyOptions{}, fmt.Errorf("invalid global deny_out entry %q: %w", cidr, err)
			}
			denySet[canonical] = struct{}{}
		}
	}

	allowSet := make(map[string]struct{}, len(norm.AllowOut))
	for _, entry := range norm.AllowOut {
		allowSet[entry] = struct{}{}
	}
	if common != nil {
		if norm.AutoAllowDefaultDNS {
			for _, dns := range common.DefaultDNSServers {
				ip := net.ParseIP(strings.TrimSpace(dns))
				if ip == nil || ip.To4() == nil {
					continue
				}
				ip4 := ip.To4().String()
				allowSet[ip4+":53:udp"] = struct{}{}
				allowSet[ip4+":53:tcp"] = struct{}{}
			}
		}
		for _, op := range common.OperatorAllowOut {
			canonical, err := globalegress.ValidateAllowTarget(op)
			if err != nil {
				return cubevs.GlobalEgressPolicyOptions{}, fmt.Errorf("invalid common.operator_allow_out entry %q: %w", op, err)
			}
			allowSet[canonical] = struct{}{}
		}
	}

	if len(denySet) > globalegress.MaxKernelEntries {
		return cubevs.GlobalEgressPolicyOptions{}, fmt.Errorf("expanded global deny_out (%d) exceeds kernel map capacity (%d)", len(denySet), globalegress.MaxKernelEntries)
	}
	if len(allowSet) > globalegress.MaxKernelEntries {
		return cubevs.GlobalEgressPolicyOptions{}, fmt.Errorf("expanded global allow_out (%d) exceeds kernel map capacity (%d)", len(allowSet), globalegress.MaxKernelEntries)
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

	return cubevs.GlobalEgressPolicyOptions{AllowOut: allowOut, DenyOut: denyOut}, nil
}

// getOperatorAllowOut reads the live operator_allow_out list from Cubelet's
// dynamic config, falling back to startup cfg.OperatorAllowOut when unset.
func (s *NetworkController) getOperatorAllowOut() []string {
	if cfg := cubeletconfig.GetConfig(); cfg != nil && cfg.Common != nil {
		return cfg.Common.OperatorAllowOut
	}
	return s.cfg.OperatorAllowOut
}

func (s *NetworkController) globalEgressPolicyPath() string {
	if strings.TrimSpace(s.cfg.GlobalEgressPolicyPath) != "" {
		return s.cfg.GlobalEgressPolicyPath
	}
	return cubeletconfig.GetGlobalEgressPolicyPath()
}

// loadGlobalEgressPolicyFile reads dynamicconf/global-egress.json. On cold start
// (before any real cluster policy file has been applied), a missing file returns
// DefaultSpec() (enabled=false) with revision=0. Once a cluster policy has been
// applied, a missing file at runtime is treated as an error so the last good
// BPF maps are preserved and an error is reported in heartbeats until OpsAgent
// restores the file.
func (s *NetworkController) loadGlobalEgressPolicyFile() (globalegress.PolicyFile, error) {
	path := s.globalEgressPolicyPath()
	if path == "" {
		return globalegress.PolicyFile{Revision: 0, Spec: globalegress.DefaultSpec()}, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			if s.globalEgressAppliedRevision > 0 {
				return globalegress.PolicyFile{}, fmt.Errorf(
					"global egress policy file %s missing after revision %d was applied: %w",
					path, s.globalEgressAppliedRevision, err,
				)
			}
			return globalegress.PolicyFile{Revision: 0, Spec: globalegress.DefaultSpec()}, nil
		}
		return globalegress.PolicyFile{}, fmt.Errorf("read global egress policy file %s: %w", path, err)
	}
	pf, err := globalegress.ParsePolicyFile(raw)
	if err != nil {
		return globalegress.PolicyFile{}, fmt.Errorf("parse global egress policy file %s: %w", path, err)
	}
	return pf, nil
}

func globalEgressSyncDigest(rev int64, opts cubevs.GlobalEgressPolicyOptions) [32]byte {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "rev=%d\nallow=%s\ndeny=%s\n", rev, strings.Join(opts.AllowOut, ","), strings.Join(opts.DenyOut, ","))
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// SyncGlobalEgressPolicy loads dynamicconf/global-egress.json, combines it with
// node-local config (default DNS, operator_allow_out, node-local CIDRs), syncs
// the CubeVS BPF maps, and updates the heartbeat status.
func (s *NetworkController) SyncGlobalEgressPolicy(cfg *cubeletconfig.Config) error {
	s.globalEgressSyncMu.Lock()
	defer s.globalEgressSyncMu.Unlock()

	var common *cubeletconfig.CommonConf
	if cfg != nil {
		common = cfg.Common
	}

	recordErr := func(err error) error {
		s.globalEgressHasApplied = false
		cubeletconfig.RecordGlobalEgressError(err)
		return err
	}

	pf, err := s.loadGlobalEgressPolicyFile()
	if err != nil {
		CubeLog.WithContext(context.Background()).Errorf("network runtime load global egress policy failed: err=%v", err)
		return recordErr(err)
	}
	opts, err := buildNormalizedGlobalEgressPolicyOptions(pf.Spec, common, s.nodeLocalDenyCIDRs)
	if err != nil {
		CubeLog.WithContext(context.Background()).Errorf("network runtime build global egress policy failed: rev=%d err=%v", pf.Revision, err)
		return recordErr(err)
	}

	digest := globalEgressSyncDigest(pf.Revision, opts)
	if s.globalEgressHasApplied && s.globalEgressAppliedDigest == digest {
		return nil
	}

	if err := s.cubevsAdapter.SyncGlobalEgressPolicy(opts); err != nil {
		CubeLog.WithContext(context.Background()).Errorf(
			"network runtime sync global egress policy failed: rev=%d enabled=%v deny_count=%d allow_count=%d err=%v",
			pf.Revision, pf.Spec.Enabled, len(opts.DenyOut), len(opts.AllowOut), err,
		)
		return recordErr(err)
	}

	s.globalEgressAppliedDigest = digest
	s.globalEgressHasApplied = true
	if pf.Revision > 0 {
		s.globalEgressAppliedRevision = pf.Revision
	}

	cubeletconfig.SetGlobalEgressAppliedStatus(cubeletconfig.GlobalEgressAppliedStatus{
		AppliedRevision: pf.Revision,
		DenyCount:       len(opts.DenyOut),
		AllowCount:      len(opts.AllowOut),
	})
	CubeLog.WithContext(context.Background()).Infof(
		"network runtime synced global egress policy: rev=%d enabled=%v deny_count=%d allow_count=%d",
		pf.Revision, pf.Spec.Enabled, len(opts.DenyOut), len(opts.AllowOut),
	)
	return nil
}

// startGlobalEgressPolicyWatcher periodically reconciles dynamicconf/global-egress.json
// into CubeVS BPF maps. Because global egress updates are low-frequency and
// OpsAgent already pulls on a 10s interval, a simple 5s ticker provides prompt
// eventual consistency and automatic retry without fsnotify complexity.
func (s *NetworkController) startGlobalEgressPolicyWatcher(ctx context.Context) {
	if s.globalEgressPolicyPath() == "" {
		return
	}
	interval := s.globalEgressWatchInterval
	if interval <= 0 {
		interval = defaultGlobalEgressWatchInterval
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = s.SyncGlobalEgressPolicy(cubeletconfig.GetConfig())
			}
		}
	}()
}

type globalEgressConfigWatcher struct {
	controller *NetworkController
}

func (w *globalEgressConfigWatcher) OnEvent(cfg *cubeletconfig.Config) {
	_ = w.controller.SyncGlobalEgressPolicy(cfg)
}
