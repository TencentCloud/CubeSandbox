// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package images

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/telemetry"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

func traceImageCreate(ctx context.Context, req *images.CreateImageRequest) (context.Context, func(*images.CreateImageRequestResponse)) {
	ctx = telemetry.ExtractGRPC(ctx)
	ctx, end := telemetry.StageCode(ctx, telemetry.SpanImageCreate,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.String(telemetry.AttrRequestID, req.GetRequestID()),
			attribute.String(telemetry.AttrArtifactID,
				req.GetSpec().GetAnnotations()[constants.MasterAnnotationRootfsArtifactID]),
		))
	return ctx, func(rsp *images.CreateImageRequestResponse) {
		end(int(rsp.GetRet().GetRetCode()))
	}
}
