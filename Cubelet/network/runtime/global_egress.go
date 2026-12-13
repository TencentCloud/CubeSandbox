// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package runtime

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/network/runtime/systemnet"
	cubeletconfig "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
)

const defaultGlobalEgressWatchInterval = 10 * time.Second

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
		canonical, err := globalegress.ValidateDenyTarget(v)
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

// BuildGlobalEgressPolicyOptions translates the authoritative cluster spec plus
// node-local sources into the CubeVS BPF map options.
//
// When spec.Enabled is false, returns empty AllowOut and DenyOut so CubeVS
// empties both global BPF maps (disabling global enforcement cleanly without
// losing stored rules).
func BuildGlobalEgressPolicyOptions(spec globalegress.Spec, common *cubeletconfig.CommonConf, nodeLocalCIDRs []string) (cubevs.GlobalEgressPolicyOptions, error) {
	norm, err := globalegress.NormalizeSpec(spec)
	if err != nil {
		return cubevs.GlobalEgressPolicyOptions{}, err
	}
	if !norm.Enabled {
		return cubevs.GlobalEgressPolicyOptions{
			AllowOut: []string{},
			DenyOut:  []string{},
		}, nil
	}

	denySet := make(map[string]struct{})
	addDeny := func(raw string) error {
		canonical, err := globalegress.ValidateDenyTarget(raw)
		if err != nil {
			return fmt.Errorf("invalid global deny_out entry %q: %w", raw, err)
		}
		denySet[canonical] = struct{}{}
		return nil
	}
	for _, cidr := range norm.DenyOut {
		if err := addDeny(cidr); err != nil {
			return cubevs.GlobalEgressPolicyOptions{}, err
		}
	}
	if norm.AutoDenyNodeLocal {
		for _, cidr := range nodeLocalCIDRs {
			if err := addDeny(cidr); err != nil {
				return cubevs.GlobalEgressPolicyOptions{}, err
			}
		}
	}

	allowSet := make(map[string]struct{})
	addAllow := func(raw string) error {
		canonical, err := globalegress.ValidateAllowTarget(raw)
		if err != nil {
			return fmt.Errorf("invalid global allow_out entry %q: %w", raw, err)
		}
		allowSet[canonical] = struct{}{}
		return nil
	}
	for _, entry := range norm.AllowOut {
		if err := addAllow(entry); err != nil {
			return cubevs.GlobalEgressPolicyOptions{}, err
		}
	}
	if common != nil {
		if norm.AutoAllowDefaultDNS {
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
// the latest config synced through SyncGlobalEgressPolicy and falling back to
// startup cfg.OperatorAllowOut when no sync has run yet.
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

func (s *NetworkController) globalEgressPolicyPath() string {
	if strings.TrimSpace(s.cfg.GlobalEgressPolicyPath) != "" {
		return s.cfg.GlobalEgressPolicyPath
	}
	return cubeletconfig.GetGlobalEgressPolicyPath()
}

// loadGlobalEgressPolicyFile reads dynamicconf/global-egress.json. When the
// file does not exist yet (e.g. fresh node before OpsAgent's first pull), it
// returns the built-in fail-closed RFC 6890 defaults with revision=0.
func (s *NetworkController) loadGlobalEgressPolicyFile() (globalegress.PolicyFile, error) {
	path := s.globalEgressPolicyPath()
	if path == "" {
		return globalegress.PolicyFile{
			Revision: 0,
			Spec:     globalegress.DefaultSpec(),
		}, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return globalegress.PolicyFile{
				Revision: 0,
				Spec:     globalegress.DefaultSpec(),
			}, nil
		}
		return globalegress.PolicyFile{}, fmt.Errorf("read global egress policy file %s: %w", path, err)
	}
	pf, err := globalegress.ParsePolicyFile(raw)
	if err != nil {
		return globalegress.PolicyFile{}, fmt.Errorf("parse global egress policy file %s: %w", path, err)
	}
	return pf, nil
}

func equalGlobalEgressOpts(a, b cubevs.GlobalEgressPolicyOptions) bool {
	return slices.Equal(a.AllowOut, b.AllowOut) && slices.Equal(a.DenyOut, b.DenyOut)
}

// SyncGlobalEgressPolicy loads dynamicconf/global-egress.json (or fail-closed
// defaults when absent), combines it with node-local config (default DNS,
// operator_allow_out, node-local CIDRs), syncs the CubeVS BPF maps, and updates
// the heartbeat status.
func (s *NetworkController) SyncGlobalEgressPolicy(cfg *cubeletconfig.Config) error {
	s.globalEgressSyncMu.Lock()
	defer s.globalEgressSyncMu.Unlock()

	var common *cubeletconfig.CommonConf
	if cfg != nil {
		common = cfg.Common
	}

	recordErr := func(err error) error {
		s.globalEgressLastFailed = true
		cubeletconfig.RecordGlobalEgressError(err)
		return err
	}

	pf, err := s.loadGlobalEgressPolicyFile()
	if err != nil {
		CubeLog.WithContext(context.Background()).Errorf("network runtime load global egress policy failed: err=%v", err)
		return recordErr(err)
	}
	opts, err := BuildGlobalEgressPolicyOptions(pf.Spec, common, s.nodeLocalDenyCIDRs)
	if err != nil {
		CubeLog.WithContext(context.Background()).Errorf("network runtime build global egress policy failed: rev=%d err=%v", pf.Revision, err)
		return recordErr(err)
	}

	// Skip redundant BPF map writes on periodic ticks when nothing changed and
	// the last sync succeeded. If the last sync failed, always re-sync so
	// A -> B (fail) -> A rollback clears LastError and confirms live maps.
	if !s.globalEgressLastFailed && s.globalEgressLastSynced &&
		s.globalEgressLastRevision == pf.Revision &&
		equalGlobalEgressOpts(s.globalEgressLastOpts, opts) {
		if common != nil {
			s.setOperatorAllowOut(common.OperatorAllowOut)
		}
		return nil
	}

	if err := s.cubevsAdapter.SyncGlobalEgressPolicy(opts); err != nil {
		CubeLog.WithContext(context.Background()).Errorf(
			"network runtime sync global egress policy failed: rev=%d enabled=%v deny_count=%d allow_count=%d err=%v",
			pf.Revision, pf.Spec.Enabled, len(opts.DenyOut), len(opts.AllowOut), err,
		)
		return recordErr(err)
	}

	if common != nil {
		s.setOperatorAllowOut(common.OperatorAllowOut)
	}

	s.globalEgressLastSynced = true
	s.globalEgressLastFailed = false
	s.globalEgressLastRevision = pf.Revision
	s.globalEgressLastOpts = opts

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

// startGlobalEgressPolicyWatcher watches the parent directory of
// dynamicconf/global-egress.json for atomic file creation/renames and runs a
// periodic retry ticker so missed inotify events or transient sync failures
// self-heal automatically.
func (s *NetworkController) startGlobalEgressPolicyWatcher(ctx context.Context) {
	path := s.globalEgressPolicyPath()
	if path == "" {
		return
	}
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	interval := s.globalEgressWatchInterval
	if interval <= 0 {
		interval = defaultGlobalEgressWatchInterval
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		CubeLog.WithContext(ctx).Warnf("network runtime global egress fsnotify unavailable (%v); falling back to periodic polling", err)
	} else if addErr := watcher.Add(dir); addErr != nil {
		CubeLog.WithContext(ctx).Warnf("network runtime global egress watch dir %s failed (%v); falling back to periodic polling", dir, addErr)
		_ = watcher.Close()
		watcher = nil
	}

	go func() {
		defer func() {
			if watcher != nil {
				_ = watcher.Close()
			}
		}()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		var events <-chan fsnotify.Event
		var errs <-chan error
		if watcher != nil {
			events = watcher.Events
			errs = watcher.Errors
		}

		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-events:
				if !ok {
					events = nil
					continue
				}
				if filepath.Base(ev.Name) != base {
					continue
				}
				if ev.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename|fsnotify.Remove) != 0 {
					_ = s.SyncGlobalEgressPolicy(cubeletconfig.GetConfig())
				}
			case err, ok := <-errs:
				if !ok {
					errs = nil
					continue
				}
				CubeLog.WithContext(ctx).Warnf("network runtime global egress watcher error: %v", err)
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

func (w *globalEgressConfigWatcher) OnEventResult(cfg *cubeletconfig.Config) bool {
	return w.controller.SyncGlobalEgressPolicy(cfg) == nil
}
