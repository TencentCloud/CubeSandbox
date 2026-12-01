// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package backofffilter

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/affinity"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

type matchAll struct{}

func (matchAll) Match(affinity.NodeLabels) bool { return true }

func TestBackoffFilterChecksDataAndStorageButNotSystemDisk(t *testing.T) {
	patches := gomonkey.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{Scheduler: &config.WrapperSchedulerConf{
			SchedulerConf: config.SchedulerConf{DiskUsageMaxPercent: 80},
		}}
	})
	defer patches.Reset()
	patches.ApplyFunc(localcache.GetSchedulableNodesByInstanceType, func(int, string) node.NodeList {
		return node.NodeList{
			{InsID: "sys-full", SysDiskUsagePer: 95, DataDiskUsagePer: 20, StorageDiskUsagePer: 20},
			{InsID: "data-full", SysDiskUsagePer: 20, DataDiskUsagePer: 80, StorageDiskUsagePer: 20},
			{InsID: "storage-full", SysDiskUsagePer: 20, DataDiskUsagePer: 20, StorageDiskUsagePer: 90},
		}
	})
	patches.ApplyFunc(localcache.RealMaxMvmLimit, func(*node.Node) int64 { return 100 })

	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.Affinity.BackoffNodeSelector = matchAll{}

	got, err := NewBackoffFilter().Select(ctx)
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if len(got) != 1 || got[0].ID() != "sys-full" {
		t.Fatalf("Select kept %v, want only sys-full", got.String())
	}
}
