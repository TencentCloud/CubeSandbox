// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
	cubeletconfig "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/config"
	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
)

func (s *NetworkController) watchGlobalEgressPolicy(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.syncGlobalEgressPolicy(cubeletconfig.GetGlobalEgressDenyEnabled())
		}
	}
}

// The initial load and subsequent polls share the same retry path. Never
// synthesize an empty policy: pinned maps may still serve running sandboxes.
func (s *NetworkController) syncGlobalEgressPolicy(denyEnabled bool) {
	path := s.cfg.GlobalEgressPolicyPath
	if path == "" {
		return
	}
	if err := s.applyGlobalEgressPolicy(path, denyEnabled); err != nil {
		// A partial map update must be reconciled even if the file reverts.
		s.globalEgressAppliedDigest = [32]byte{}
		if cubeletconfig.GetGlobalEgressAppliedStatus().LastError != err.Error() {
			CubeLog.WithContext(context.Background()).Errorf("global egress sync failed, will retry: %v", err)
		}
		cubeletconfig.RecordGlobalEgressError(err)
	}
}

func (s *NetworkController) applyGlobalEgressPolicy(path string, denyEnabled bool) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(raw)
	if digest == s.globalEgressAppliedDigest && denyEnabled == s.globalEgressAppliedDenyEnabled {
		return nil
	}
	pf, err := globalegress.ParsePolicyFile(raw)
	if err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	opts := cubevs.GlobalEgressPolicyOptions{AllowOut: pf.Spec.AllowOut}
	if denyEnabled {
		opts.DenyOut = pf.Spec.DenyOut
	}
	if err := s.cubevsAdapter.SyncGlobalEgressPolicy(opts); err != nil {
		return fmt.Errorf("apply global egress revision %d: %w", pf.Revision, err)
	}
	s.globalEgressAppliedDigest = digest
	s.globalEgressAppliedDenyEnabled = denyEnabled
	cubeletconfig.SetGlobalEgressAppliedStatus(cubeletconfig.GlobalEgressAppliedStatus{
		AppliedRevision: pf.Revision,
		DenyEnabled:     denyEnabled,
		DenyCount:       len(opts.DenyOut),
		AllowCount:      len(opts.AllowOut),
	})
	CubeLog.WithContext(context.Background()).Infof("global egress applied: revision=%d deny_enabled=%v deny=%d allow=%d",
		pf.Revision, denyEnabled, len(opts.DenyOut), len(opts.AllowOut))
	return nil
}
