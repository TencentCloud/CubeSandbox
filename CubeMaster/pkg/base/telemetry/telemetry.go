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
	shared "github.com/tencentcloud/CubeSandbox/pkgs/telemetry"
)

const Scope = "github.com/tencentcloud/CubeSandbox/CubeMaster"

const (
	EnvEndpoint         = shared.EnvEndpoint
	EnvTracesEndpoint   = shared.EnvTracesEndpoint
	EnvServiceName      = shared.EnvServiceName
	EnvTracesSampler    = shared.EnvTracesSampler
	EnvTracesSamplerArg = shared.EnvTracesSamplerArg

	defaultServiceName = "cubemaster"
)

const SuccessCode = 200

const (
	SpanCreate           = "cubemaster.create"
	SpanCreateTemplate   = "cubemaster.create.template"
	SpanTemplateRequest  = "cubemaster.create.template.request"
	SpanTemplateCache    = "cubemaster.create.template.cache"
	SpanTemplateWait     = "cubemaster.create.template.wait"
	SpanTemplateDB       = "cubemaster.create.template.db"
	SpanTemplateLocality = "cubemaster.create.template.locality"
	SpanTemplateKind     = "cubemaster.create.template.kind"
	SpanTemplateBind     = "cubemaster.create.template.bind"
	SpanCreateQueue      = "cubemaster.create.queue"
	SpanCreateSchedule   = "cubemaster.create.schedule"
	SpanCreateCubelet    = "cubemaster.create.cubelet"
	SpanCreateBackoff    = "cubemaster.create.backoff"
	SpanCreateRedis      = "cubemaster.create.post_redis"
	SpanCreateSpec       = "cubemaster.create.post_spec"
	SpanRegisterRef      = "cubemaster.create.register_ref"
)

const (
	SpanTemplateImageSubmit        = "cubemaster.template.image.submit"
	SpanTemplateImageDispatch      = "cubemaster.template.image.dispatch"
	SpanTemplateSubmitAttempt      = "cubemaster.template.image.dispatch.attempt"
	SpanTemplateDispatchBackoff    = "cubemaster.template.image.dispatch.backoff"
	SpanTemplateImageCallback      = "cubemaster.template.image.callback"
	SpanTemplateImageRegister      = "cubemaster.template.image.register"
	SpanTemplateImageComplete      = "cubemaster.template.image.complete"
	SpanTemplateDistribute         = "cubemaster.template.image.distribute"
	SpanTemplateReplicate          = "cubemaster.template.image.replicate"
	SpanTemplateNodeSlot           = "cubemaster.template.image.node.slot"
	SpanTemplateNodeImage          = "cubemaster.template.image.node.create_image"
	SpanTemplateNodeSnapshot       = "cubemaster.template.image.node.appsnapshot"
	SpanTemplateRegistry           = "cubemaster.template.image.registry"
	SpanTemplateFinalize           = "cubemaster.template.image.finalize"
	SpanTemplateImageReconcile     = "cubemaster.template.image.reconcile"
	SpanTemplateImageCleanupMaster = "cubemaster.template.image.artifact.cleanup"

	SpanTemplateCommitSubmit   = "cubemaster.template.commit.submit"
	SpanTemplateCommitRun      = "cubemaster.template.commit.run"
	SpanTemplateCommitSnapshot = "cubemaster.template.commit.snapshot"
	SpanTemplateCommitRegister = "cubemaster.template.commit.register"
	SpanTemplateCommitCleanup  = "cubemaster.template.commit.cleanup"

	SpanSnapshotCreatePrepare  = "cubemaster.snapshot.create.prepare"
	SpanSnapshotCreateCapture  = "cubemaster.snapshot.create.capture"
	SpanSnapshotCreateRegister = "cubemaster.snapshot.create.register"
	SpanSnapshotCreateCleanup  = "cubemaster.snapshot.create.cleanup"

	SpanSnapshotRollbackPrepare  = "cubemaster.snapshot.rollback.prepare"
	SpanSnapshotRollbackRestore  = "cubemaster.snapshot.rollback.restore"
	SpanSnapshotRollbackRegister = "cubemaster.snapshot.rollback.register"

	SpanSandboxPausePrepare   = "cubemaster.sandbox.pause.prepare"
	SpanSandboxPauseRuntime   = "cubemaster.sandbox.pause.runtime"
	SpanSandboxPauseFinalize  = "cubemaster.sandbox.pause.finalize"
	SpanSandboxResumePrepare  = "cubemaster.sandbox.resume.prepare"
	SpanSandboxResumeRuntime  = "cubemaster.sandbox.resume.runtime"
	SpanSandboxResumeFinalize = "cubemaster.sandbox.resume.finalize"

	SpanIdleEvaluate = "cubemaster.idle.evaluate"
	SpanIdlePause    = "cubemaster.idle.pause"
	SpanIdleKill     = "cubemaster.idle.kill"

	SpanTemplateImageBuild            = "cubetemplatecenter.template.image.build"
	SpanTemplateImagePrepareSource    = "cubetemplatecenter.template.image.prepare_source"
	SpanTemplateImageBuildLockWait    = "cubetemplatecenter.template.image.build_lock.wait"
	SpanTemplateImageRootfs           = "cubetemplatecenter.template.image.rootfs"
	SpanTemplateImageExt4             = "cubetemplatecenter.template.image.ext4"
	SpanTemplateImageStreamExt4       = "cubetemplatecenter.template.image.stream_ext4"
	SpanTemplateArtifactPublish       = "cubetemplatecenter.template.image.artifact.publish"
	SpanTemplateArtifactCallback      = "cubetemplatecenter.template.image.artifact.callback"
	SpanTemplateArtifactCleanup       = "cubetemplatecenter.template.image.artifact.cleanup"
	SpanTemplateArtifactReportAttempt = "cubetemplatecenter.template.image.artifact.report.attempt"
	SpanTemplateArtifactReportBackoff = "cubetemplatecenter.template.image.artifact.report.backoff"
)

const (
	AttrRequestID       = "cube.request_id"
	AttrSandboxID       = "cube.sandbox_id"
	AttrSnapshotID      = "cube.snapshot_id"
	AttrTemplateID      = "cube.template_id"
	AttrNodeID          = "cube.node_id"
	AttrNodeIP          = "cube.node_ip"
	AttrInstanceType    = "cube.instance_type"
	AttrRetCode         = shared.AttrRetCode
	AttrAttempt         = "cube.attempt"
	AttrWaitMS          = "cube.wait_ms"
	AttrCacheHit        = "cube.template.cache_hit"
	AttrLocalitySkipped = "cube.template.locality_skipped"
	AttrTable           = "db.table"
	AttrOperation       = "db.operation"
	AttrJobID           = "cube.job_id"
	AttrArtifactID      = "cube.artifact_id"
	AttrReused          = "cube.reused"
	AttrExportMode      = "cube.template.export_mode"
	AttrPullDeferred    = "cube.template.pull_deferred"
	AttrDuplicate       = "cube.dispatch.duplicate"
	AttrStorageBackend  = "cube.artifact.storage_backend"
	AttrBackend         = "cube.backend"
	AttrFallback        = "cube.artifact.fallback"
	AttrAction          = "cube.action"
	AttrCrossNode       = "cube.cross_node"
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

func StartClientSpan(ctx context.Context, name string, attrs ...Attr) (context.Context, Span) {
	return shared.StartClientSpan(ctx, Scope, name, SuccessCode, attrs...)
}

func StartClientSpanIfTraced(ctx context.Context, name string, attrs ...Attr) (context.Context, Span) {
	return shared.StartClientSpanIfTraced(ctx, Scope, name, SuccessCode, attrs...)
}

// Stage starts a span and returns a finish function that ends it with err.
func Stage(ctx context.Context, name string, attrs ...Attr) (context.Context, func(error)) {
	return shared.Stage(ctx, Scope, name, attrs...)
}

// StageIfTraced starts a span only inside an existing trace and returns a finish function.
func StageIfTraced(ctx context.Context, name string, attrs ...Attr) (context.Context, func(error)) {
	return shared.StageIfTraced(ctx, Scope, name, attrs...)
}

// InjectGRPC copies outgoing metadata before adding trace context.
func InjectGRPC(ctx context.Context) context.Context {
	return shared.InjectGRPC(ctx)
}

func ExtractGRPC(ctx context.Context) context.Context {
	return shared.ExtractGRPC(ctx)
}

func ExtractHTTP(ctx context.Context, header http.Header) context.Context {
	return shared.ExtractHTTP(ctx, header)
}

func InjectHTTP(ctx context.Context, header http.Header) {
	shared.InjectHTTP(ctx, header)
}

// DetachTrace copies the trace parent while retaining base cancellation.
func DetachTrace(base, traceFrom context.Context) context.Context {
	return shared.DetachTrace(base, traceFrom)
}
