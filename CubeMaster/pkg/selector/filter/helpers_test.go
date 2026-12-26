// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package filter

import (
	"context"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/scheduler/selctx"
)

func patchSchedulerConf(t *testing.T, conf config.SchedulerConf) {
	t.Helper()
	patches := gomonkey.ApplyFunc(config.GetConfig, func() *config.Config {
		return &config.Config{Scheduler: &config.WrapperSchedulerConf{SchedulerConf: conf}}
	})
	t.Cleanup(patches.Reset)
}

func filterCtx(reqCpu, reqMem string, nodes node.NodeList) *selctx.SelectorCtx {
	ctx := selctx.New("random")
	ctx.Ctx = context.Background()
	ctx.SetNodes(nodes)
	ctx.ReqRes = &selctx.RequestResource{
		Cpu: resource.MustParse(reqCpu),
		Mem: resource.MustParse(reqMem),
	}
	// Issue #1939: the mem/cpu filters fail closed on nodes without a fresh
	// physical-load reading. Legacy boundary tests describe quota semantics,
	// not load reporting, so nodes that do not opt into a specific load
	// state (LoadMetricUpdate unset) get a fresh reading injected here.
	for _, n := range nodes {
		if !n.HasLoadMetrics && n.LoadMetricUpdate.IsZero() {
			n.HasLoadMetrics = true
			n.LoadMetricUpdate = time.Now()
		}
	}
	return ctx
}
