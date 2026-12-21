// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package telemetry provides tracing for sandbox lifecycle operations.
package telemetry

import (
	"context"
	"net/http"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
	shared "github.com/tencentcloud/CubeSandbox/pkgs/telemetry"
)

const Scope = "github.com/tencentcloud/CubeSandbox/Cubelet"

const (
	EnvEndpoint         = shared.EnvEndpoint
	EnvTracesEndpoint   = shared.EnvTracesEndpoint
	EnvServiceName      = shared.EnvServiceName
	EnvTracesSampler    = shared.EnvTracesSampler
	EnvTracesSamplerArg = shared.EnvTracesSamplerArg

	defaultServiceName = "cubelet"
)

const SuccessCode = int(errorcode.ErrorCode_Success)

const statusError = "error"

const (
	SpanIdleReport       = "cubelet.idle.report"
	SpanDelete           = "cubelet.sandbox.delete"
	SpanCreate           = "cubelet.create"
	SpanCreateLock       = "cubelet.create.lifecycle_lock"
	SpanWorkflow         = "cubelet.workflow"
	SpanStep             = "cubelet.workflow.step"
	SpanAction           = "cubelet.workflow.action"
	SpanProbe            = "cubelet.probe"
	SpanRuntimeContainer = "cubelet.runtime.container"
	SpanRuntimeTask      = "cubelet.runtime.task"
	SpanRuntimeStart     = "cubelet.runtime.start"
	SpanImageCreate      = "cubelet.image.create"
	SpanImageAppSnapshot = "cubelet.image.app_snapshot"

	SpanTemplateCommit        = "cubelet.template.commit"
	SpanTemplateCommitLock    = "cubelet.template.commit.lifecycle_lock"
	SpanTemplateCommitPrepare = "cubelet.template.commit.prepare"
	SpanTemplateCommitCapture = "cubelet.template.commit.capture"
	SpanTemplateCommitRootfs  = "cubelet.template.commit.rootfs"
	SpanTemplateCommitResume  = "cubelet.template.commit.resume"
	SpanTemplateCommitPublish = "cubelet.template.commit.publish"

	SpanRollback         = "cubelet.snapshot.rollback"
	SpanRollbackLock     = "cubelet.snapshot.rollback.lifecycle_lock"
	SpanRollbackPrepare  = "cubelet.snapshot.rollback.prepare"
	SpanRollbackRestore  = "cubelet.snapshot.rollback.restore"
	SpanRollbackFinalize = "cubelet.snapshot.rollback.finalize"

	SpanPause         = "cubelet.sandbox.pause"
	SpanPauseLock     = "cubelet.sandbox.pause.lifecycle_lock"
	SpanPausePrepare  = "cubelet.sandbox.pause.prepare"
	SpanPauseCapture  = "cubelet.sandbox.pause.capture"
	SpanPausePublish  = "cubelet.sandbox.pause.publish"
	SpanPauseTeardown = "cubelet.sandbox.pause.teardown"
)

const (
	AttrRequestID    = "cube.request_id"
	AttrNodeID       = "cube.node_id"
	AttrSandboxID    = "cube.sandbox_id"
	AttrSnapshotID   = "cube.snapshot_id"
	AttrTemplateID   = "cube.template_id"
	AttrArtifactID   = "cube.artifact_id"
	AttrInstanceType = "cube.instance_type"
	AttrRetCode      = shared.AttrRetCode
	AttrWorkflow     = "cube.workflow"
	AttrStep         = "cube.step"
	AttrAction       = "cube.action"
	AttrSnapshotType = "cube.snapshot.type"
	AttrBackend      = "cube.backend"
)

func init() {
	registerLogCorrelation()
}

func registerLogCorrelation() {
	CubeLog.SetContextFieldExtractor(func(ctx context.Context) CubeLog.Fields {
		return CubeLog.Fields(shared.LogContextFields(ctx))
	})
}

type Shutdown = shared.Shutdown

func Setup(ctx context.Context, service string) (Shutdown, error) {
	registerLogCorrelation()
	return shared.Setup(ctx, shared.Config{
		Service:        service,
		DefaultService: defaultServiceName,
	})
}

func SetupWithExporter(exp sdktrace.SpanExporter, service string) (Shutdown, error) {
	registerLogCorrelation()
	return shared.SetupWithExporter(exp, shared.Config{
		Service:        service,
		DefaultService: defaultServiceName,
	})
}

func Tracer() trace.Tracer { return shared.Tracer(Scope) }

// Start starts a span; nil contexts use Background.
func Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	return shared.Start(ctx, Scope, name, opts...)
}

// StartIfTraced starts a span only inside an existing trace.
func StartIfTraced(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	return shared.StartIfTraced(ctx, Scope, name, opts...)
}

// DetachTrace carries only the trace parent from traceFrom into base.
func DetachTrace(base, traceFrom context.Context) context.Context {
	return shared.DetachTrace(base, traceFrom)
}

func End(span trace.Span, err error) {
	shared.End(span, err)
}

func EndWithCode(span trace.Span, code int) {
	shared.EndWithCode(span, code, SuccessCode)
}

// Attr is an OpenTelemetry span attribute so callers do not import otel/attribute directly.
type Attr = shared.Attr

func Str(k, v string) Attr         { return shared.Str(k, v) }
func Int(k string, v int) Attr     { return shared.Int(k, v) }
func Int64(k string, v int64) Attr { return shared.Int64(k, v) }
func Bool(k string, v bool) Attr   { return shared.Bool(k, v) }

// SetAttrs records attributes on the active span in ctx.
func SetAttrs(ctx context.Context, attrs ...Attr) {
	shared.SetAttrs(ctx, attrs...)
}

// RecordRetCode records a business return code on the active span in ctx without ending it.
func RecordRetCode(ctx context.Context, code int) {
	shared.RecordRetCode(ctx, code, SuccessCode)
}

// Span wraps an active trace.Span without exposing go.opentelemetry.io/otel types to callers.
type Span = shared.Span

func StartSpan(ctx context.Context, name string, attrs ...Attr) (context.Context, Span) {
	return shared.StartSpan(ctx, Scope, name, SuccessCode, attrs...)
}

func StartSpanIfTraced(ctx context.Context, name string, attrs ...Attr) (context.Context, Span) {
	return shared.StartSpanIfTraced(ctx, Scope, name, SuccessCode, attrs...)
}

func StartGRPC(ctx context.Context, name string, attrs ...Attr) (context.Context, Span) {
	ctx = ExtractGRPC(ctx)
	return shared.StartServerSpan(ctx, Scope, name, SuccessCode, attrs...)
}

func StartGRPCIfTraced(ctx context.Context, name string, attrs ...Attr) (context.Context, Span) {
	ctx = ExtractGRPC(ctx)
	return shared.StartServerSpanIfTraced(ctx, Scope, name, SuccessCode, attrs...)
}

// Stage starts a span and returns a finish function that ends it with err.
func Stage(ctx context.Context, name string, attrs ...Attr) (context.Context, func(error)) {
	return shared.Stage(ctx, Scope, name, attrs...)
}

// StageIfTraced starts a span only inside an existing trace and returns a finish function.
func StageIfTraced(ctx context.Context, name string, attrs ...Attr) (context.Context, func(error)) {
	return shared.StageIfTraced(ctx, Scope, name, attrs...)
}

func ExtractGRPC(ctx context.Context) context.Context {
	return shared.ExtractGRPC(ctx)
}

func InjectHTTP(ctx context.Context, header http.Header) {
	shared.InjectHTTP(ctx, header)
}
