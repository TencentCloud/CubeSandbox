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
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

func nodeWithRootfsCapability(id, versions string) *node.Node {
	n := &node.Node{InsID: id}
	if versions != "" {
		n.Versions = []node.ComponentVersion{{Component: "cubelet-rootfs-formats", Version: versions}}
	}
	return n
}

// The relaxed backoff conditions must not relax the rootfs format
// requirement: a node lacking the capability is excluded regardless of its
// backoff/MVM/disk state, and an ext4 request is unaffected by capability.
func TestBackoffFilterExcludesNodesNotSupportingErofs(t *testing.T) {
	patches := gomonkey.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{Scheduler: &config.WrapperSchedulerConf{
			SchedulerConf: config.SchedulerConf{DiskUsageMaxPercent: 80},
		}}
	})
	defer patches.Reset()
	plain := nodeWithRootfsCapability("node-plain", "")
	capable := nodeWithRootfsCapability("node-erofs", "ext4,erofs")
	patches.ApplyFunc(localcache.GetSchedulableNodesByInstanceType, func(int, string) node.NodeList {
		return node.NodeList{plain, capable}
	})
	patches.ApplyFunc(localcache.RealMaxMvmLimit, func(*node.Node) int64 { return 100 })

	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.Affinity.BackoffNodeSelector = matchAll{}
	ctx.ReqRes = &selctx.RequestResource{RootfsFormat: "erofs"}

	got, err := NewBackoffFilter().Select(ctx)
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if len(got) != 1 || got[0].ID() != capable.ID() {
		t.Fatalf("Select kept %v, want only %s", got.String(), capable.ID())
	}
}

func TestBackoffFilterExt4RequestUnaffectedByCapability(t *testing.T) {
	patches := gomonkey.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{Scheduler: &config.WrapperSchedulerConf{
			SchedulerConf: config.SchedulerConf{DiskUsageMaxPercent: 80},
		}}
	})
	defer patches.Reset()
	plain := nodeWithRootfsCapability("node-plain", "")
	patches.ApplyFunc(localcache.GetSchedulableNodesByInstanceType, func(int, string) node.NodeList {
		return node.NodeList{plain}
	})
	patches.ApplyFunc(localcache.RealMaxMvmLimit, func(*node.Node) int64 { return 100 })

	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.Affinity.BackoffNodeSelector = matchAll{}
	ctx.ReqRes = &selctx.RequestResource{} // ext4

	got, err := NewBackoffFilter().Select(ctx)
	if err != nil {
		t.Fatalf("Select returned error: %v", err)
	}
	if len(got) != 1 || got[0].ID() != plain.ID() {
		t.Fatalf("Select kept %v, want the ext4-only node kept for an ext4 request", got.String())
	}
}
