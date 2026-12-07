// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package workflow

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/telemetry"
)

func tracesFlow(do string, ctx context.Context) bool {
	return do == flow_create || constants.IsFailoverOperation(ctx)
}

func startFlowStage(do, name string, ctx context.Context, attrs ...attribute.KeyValue) (context.Context, func(error)) {
	if !tracesFlow(do, ctx) {
		return ctx, func(error) {}
	}
	return telemetry.StageIfTraced(ctx, name, trace.WithAttributes(attrs...))
}

func traceWorkflow(ctx context.Context, do, workflowID string) (context.Context, func(error)) {
	return startFlowStage(do, telemetry.SpanWorkflow, ctx,
		attribute.String(telemetry.AttrWorkflow, workflowID))
}

func traceStep(ctx context.Context, do, stepID string) (context.Context, func(error)) {
	return startFlowStage(do, telemetry.SpanStep, ctx,
		attribute.String(telemetry.AttrStep, stepID))
}

func traceAction(ctx context.Context, do, actionID string) (context.Context, func(error)) {
	return startFlowStage(do, telemetry.SpanAction, ctx,
		attribute.String(telemetry.AttrWorkflow, do),
		attribute.String(telemetry.AttrAction, actionID))
}

func detachFlowTrace(base, traceFrom context.Context) context.Context {
	return telemetry.DetachTrace(base, traceFrom)
}
