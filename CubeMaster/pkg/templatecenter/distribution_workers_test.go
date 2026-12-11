// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestDistributionWorkerCount(t *testing.T) {
	original := distributionConfig
	t.Cleanup(func() { distributionConfig = original })

	for _, tc := range []struct {
		name string
		cfg  *config.Config
		want int
	}{
		{name: "no config", want: config.DefaultDistributionWorkers},
		{name: "no common config", cfg: &config.Config{}, want: config.DefaultDistributionWorkers},
		{name: "unset", cfg: &config.Config{Common: &config.CommonConf{}}, want: config.DefaultDistributionWorkers},
		{name: "negative", cfg: &config.Config{Common: &config.CommonConf{DistributionWorkers: -1}}, want: config.DefaultDistributionWorkers},
		{name: "configured", cfg: &config.Config{Common: &config.CommonConf{DistributionWorkers: 11}}, want: 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			distributionConfig = func() *config.Config { return tc.cfg }
			if got := distributionWorkerCount(); got != tc.want {
				t.Fatalf("distributionWorkerCount() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestCreateTemplateReplicasFollowsDistributionWorkers(t *testing.T) {
	original := distributionConfig
	t.Cleanup(func() { distributionConfig = original })

	targets := make([]*node.Node, 10)
	for i := range targets {
		targets[i] = &node.Node{InsID: fmt.Sprintf("node-%d", i), IP: fmt.Sprintf("10.0.0.%d", i+1)}
	}

	for _, tc := range []struct {
		name    string
		workers int
		want    int32
	}{
		{name: "default", workers: 0, want: config.DefaultDistributionWorkers},
		{name: "raised", workers: 6, want: 6},
		{name: "lowered", workers: 2, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			distributionConfig = func() *config.Config {
				return &config.Config{Common: &config.CommonConf{DistributionWorkers: tc.workers}}
			}
			var inFlight, peak int32
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patches.ApplyFunc(createReplicaOnNode, func(_ context.Context, target *node.Node, _ string, _ *sandboxtypes.CreateCubeSandboxReq, _ replicaRunOptions) (ReplicaStatus, string) {
				n := atomic.AddInt32(&inFlight, 1)
				for {
					p := atomic.LoadInt32(&peak)
					if n <= p || atomic.CompareAndSwapInt32(&peak, p, n) {
						break
					}
				}
				time.Sleep(30 * time.Millisecond)
				atomic.AddInt32(&inFlight, -1)
				return ReplicaStatus{NodeID: target.ID(), NodeIP: target.HostIP(), Status: ReplicaStatusReady}, ""
			})
			patches.ApplyFunc(UpsertReplica, func(context.Context, string, string, ReplicaStatus) error { return nil })

			replicas, err := createTemplateReplicasOnNodes(context.Background(), "tpl-workers",
				&sandboxtypes.CreateCubeSandboxReq{InstanceType: "cubebox"}, targets, replicaRunOptions{})
			if err != nil {
				t.Fatalf("createTemplateReplicasOnNodes: %v", err)
			}
			if len(replicas) != len(targets) {
				t.Fatalf("got %d replicas, want %d", len(replicas), len(targets))
			}
			if got := atomic.LoadInt32(&peak); got != tc.want {
				t.Fatalf("peak concurrent AppSnapshot calls = %d, want %d", got, tc.want)
			}
		})
	}
}
