// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"fmt"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
	cubeletconfig "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

type nodeNetworkConfigWatcher struct {
	notifyCh chan<- struct{}
}

func (w nodeNetworkConfigWatcher) OnEvent(_ *cubeletconfig.Config) {
	select {
	case w.notifyCh <- struct{}{}:
	default:
	}
}

func (s *NetworkController) watchNodeNetworkConfig(ctx context.Context, interval time.Duration, notifyCh <-chan struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-notifyCh:
		case <-ticker.C:
		}
		_ = s.syncGlobalEgressPolicy(cubeletconfig.GetGlobalEgressPolicy())
		_ = s.syncDNSLearnServerIPCheck(cubeletconfig.GetDNSLearnServerIPCheckEnabled())
	}
}

func (s *NetworkController) syncInitialGlobalEgressPolicy(policy cubeletconfig.ResolvedGlobalEgressPolicy) error {
	err := s.syncGlobalEgressPolicy(policy)
	// A disabled policy can start after a failed sync, but must keep the old pin.
	s.initialGlobalEgressSynced = err == nil
	if err != nil && policy.DenyEnabled {
		return fmt.Errorf("sync initial global egress policy: %w", err)
	}
	return nil
}

func (s *NetworkController) syncGlobalEgressPolicy(policy cubeletconfig.ResolvedGlobalEgressPolicy) error {
	opts := cubevs.GlobalEgressPolicyOptions{}
	if policy.DenyEnabled {
		opts.DenyOut = policy.Spec.DenyOut
		// Only node defaults are trusted here, never per-sandbox resolvers.
		// Append to the freshly expanded DNS list, not the shared config.
		opts.SkipOut = append(ResolverAllowOutTargets(policy.DefaultDNSServers), policy.OperatorAllowOut...)
	}
	// CubeVS diffs the actual map, so an unchanged config still repairs drift
	// and partial writes without rewriting entries that already match.
	if err := s.cubevsAdapter.SyncGlobalEgressPolicy(opts); err != nil {
		if s.globalEgressLastErr != err.Error() {
			CubeLog.WithContext(context.Background()).Errorf("global egress sync failed, will retry: %v", err)
			s.globalEgressLastErr = err.Error()
		}
		return err
	}
	if s.globalEgressLastErr != "" {
		CubeLog.WithContext(context.Background()).Infof("global egress sync recovered")
		s.globalEgressLastErr = ""
	}
	return nil
}
