// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package image

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
)

func traceStreamExt4(ctx context.Context, artifactID string, exportMode ExportMode) (context.Context, func(error)) {
	return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateImageStreamExt4,
		trace.WithAttributes(
			attribute.String(telemetry.AttrArtifactID, artifactID),
			attribute.String(telemetry.AttrExportMode, exportMode.Name()),
		))
}

func traceExportRootfs(ctx context.Context, exportMode ExportMode) (context.Context, func(error)) {
	return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateImageRootfs,
		trace.WithAttributes(
			attribute.String(telemetry.AttrExportMode, exportMode.Name()),
			attribute.Bool(telemetry.AttrPullDeferred, exportMode != ExportModeDocker),
		))
}

func traceBuildExt4(ctx context.Context, artifactID string, exportMode ExportMode) (context.Context, func(error)) {
	return telemetry.StageIfTraced(ctx, telemetry.SpanTemplateImageExt4,
		trace.WithAttributes(
			attribute.String(telemetry.AttrArtifactID, artifactID),
			attribute.String(telemetry.AttrExportMode, exportMode.Name()),
		))
}
