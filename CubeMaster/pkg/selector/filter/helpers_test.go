// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package filter

import (
	"context"
	"testing"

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
	return ctx
}
