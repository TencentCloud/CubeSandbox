// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package scheduler

import (
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

func TestRecordRescheduleRootfsUnavailable(t *testing.T) {
	errorcode.InitCubeCodeRetryMap(&config.Config{CubeletConf: &config.CubeletConf{}})

	before := counterValue(t, schedulerReschedules, DefaultProfile, rescheduleReasonRootfsUnavailable)
	RecordReschedule(DefaultProfile, errorcode.MasterCode(cubeleterrorcode.ErrorCode_RootfsUnavailable))
	if got := counterValue(t, schedulerReschedules, DefaultProfile, rescheduleReasonRootfsUnavailable); got != before+1 {
		t.Fatalf("rootfs_unavailable delta = %v, want 1", got-before)
	}
}
