// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"fmt"

	CubeLog "github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

func (s *NetworkController) syncInitialDNSLearnServerIPCheck(enabled bool) error {
	if err := s.syncDNSLearnServerIPCheck(enabled); err != nil {
		return fmt.Errorf("sync initial dns learn server ip check: %w", err)
	}
	return nil
}

func (s *NetworkController) syncDNSLearnServerIPCheck(enabled bool) error {
	if err := s.cubevsAdapter.SyncDNSLearnServerIPCheck(enabled); err != nil {
		if s.dnsLearnCheckLastErr != err.Error() {
			CubeLog.WithContext(context.Background()).Errorf("dns learn server ip check sync failed, will retry: %v", err)
			s.dnsLearnCheckLastErr = err.Error()
		}
		return err
	}
	if s.dnsLearnCheckLastErr != "" {
		CubeLog.WithContext(context.Background()).Infof("dns learn server ip check sync recovered")
		s.dnsLearnCheckLastErr = ""
	}
	return nil
}
