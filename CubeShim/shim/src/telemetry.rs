// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use std::collections::HashMap;
use std::future::Future;
use std::time::Duration;

use opentelemetry::global::BoxedSpan;
use opentelemetry::propagation::{Extractor, Injector};
use opentelemetry::{
    global,
    trace::{Span, SpanKind, Status, TraceContextExt, Tracer},
    Context, KeyValue,
};
use opentelemetry_otlp::{SpanExporter, WithExportConfig, WithTonicConfig};
use opentelemetry_sdk::{
    propagation::TraceContextPropagator,
    trace::{Sampler, SdkTracerProvider},
    Resource,
};
use tonic::transport::Channel;

const ENV_ENDPOINT: &str = "OTEL_EXPORTER_OTLP_ENDPOINT";
const ENV_TRACES_ENDPOINT: &str = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT";
const ENV_TIMEOUT: &str = "OTEL_EXPORTER_OTLP_TIMEOUT";
const ENV_TRACES_TIMEOUT: &str = "OTEL_EXPORTER_OTLP_TRACES_TIMEOUT";
const ENV_TRACES_SAMPLER: &str = "OTEL_TRACES_SAMPLER";
const ENV_TRACES_SAMPLER_ARG: &str = "OTEL_TRACES_SAMPLER_ARG";

const DEFAULT_EXPORT_TIMEOUT: Duration = Duration::from_secs(10);

// The shim inherits Cubelet's environment, which may name the service "cubelet".
const SERVICE_NAME: &str = "cube-shim";

const SCOPE: &str = "github.com/tencentcloud/CubeSandbox/CubeShim";

const ATTR_SANDBOX_ID: &str = "cube.sandbox_id";

pub const SPAN_PREPARE_RESOURCE: &str = "cube-shim.prepare_resource";
pub const SPAN_PREPARE_SNAPSHOT: &str = "cube-shim.prepare_restore_snapshot";
pub const SPAN_LAUNCH_VMM: &str = "cube-shim.launch_vmm";
pub const SPAN_BOOT_VM: &str = "cube-shim.boot_vm";
pub const SPAN_RESTORE_VM: &str = "cube-shim.restore_vm";
pub const SPAN_AGENT_CONNECT: &str = "cube-shim.agent_connect";
pub const SPAN_GUEST_INIT: &str = "cube-shim.guest_init";
pub const SPAN_CONTAINER_CREATE: &str = "cube-shim.container_create";
pub const SPAN_CONTAINER_START: &str = "cube-shim.container_start";
pub const SPAN_SNAPSHOT_CAPTURE: &str = "cube-shim.snapshot.capture";
pub const SPAN_SNAPSHOT_RESUME: &str = "cube-shim.snapshot.resume";
pub const SPAN_PAUSE_CAPTURE: &str = "cube-shim.pause.capture";
pub const SPAN_ROLLBACK_TEARDOWN: &str = "cube-shim.rollback.teardown";
pub const SPAN_ROLLBACK_RECONNECT: &str = "cube-shim.rollback.reconnect";

// Error text can include credentials, so spans record only a generic status.
const STATUS_ERROR: &str = "error";
const STATUS_CANCELLED: &str = "cancelled";

#[derive(Clone, Default)]
pub struct Guard {
    provider: Option<SdkTracerProvider>,
}

impl Guard {
    pub fn shutdown(&self) {
        if let Some(provider) = self.provider.as_ref() {
            let _ = provider.shutdown();
        }
    }

    /// Containerd runs `start` and `delete` in short-lived processes that never serve a request.
    pub fn for_action(action: &str) -> Guard {
        let generic = std::env::var(ENV_ENDPOINT).unwrap_or_default();
        let traces = std::env::var(ENV_TRACES_ENDPOINT).unwrap_or_default();
        Guard::from_endpoint(
            action,
            select_endpoint(&traces, &generic).unwrap_or_default(),
        )
    }

    fn from_endpoint(action: &str, endpoint: &str) -> Guard {
        if !action.is_empty() || endpoint.is_empty() {
            return Guard::default();
        }

        match build_provider(endpoint) {
            Ok(provider) => {
                global::set_text_map_propagator(TraceContextPropagator::new());
                global::set_tracer_provider(provider.clone());
                Guard {
                    provider: Some(provider),
                }
            }
            Err(err) => {
                log::warn!("telemetry setup failed, tracing disabled: {err}");
                Guard::default()
            }
        }
    }
}

pub(crate) fn configured_endpoint() -> Option<String> {
    let generic = std::env::var(ENV_ENDPOINT).unwrap_or_default();
    let traces = std::env::var(ENV_TRACES_ENDPOINT).unwrap_or_default();
    select_endpoint(&traces, &generic).map(str::to_owned)
}

fn select_endpoint<'a>(traces: &'a str, generic: &'a str) -> Option<&'a str> {
    let traces = traces.trim();
    let generic = generic.trim();
    (!traces.is_empty())
        .then_some(traces)
        .or_else(|| (!generic.is_empty()).then_some(generic))
}

fn parse_sampler(name: &str, arg: &str) -> Sampler {
    let ratio = arg
        .trim()
        .parse::<f64>()
        .ok()
        .filter(|v| (0.0..=1.0).contains(v))
        .unwrap_or(1.0);
    match name.trim().to_ascii_lowercase().as_str() {
        "always_on" => Sampler::AlwaysOn,
        "always_off" => Sampler::AlwaysOff,
        "traceidratio" => Sampler::TraceIdRatioBased(ratio),
        "parentbased_always_off" => Sampler::ParentBased(Box::new(Sampler::AlwaysOff)),
        "parentbased_traceidratio" => {
            Sampler::ParentBased(Box::new(Sampler::TraceIdRatioBased(ratio)))
        }
        "" | "parentbased_always_on" => Sampler::ParentBased(Box::new(Sampler::AlwaysOn)),
        _ => Sampler::ParentBased(Box::new(Sampler::AlwaysOn)),
    }
}

fn sampler_from_env() -> Sampler {
    let name = std::env::var(ENV_TRACES_SAMPLER).unwrap_or_default();
    let arg = std::env::var(ENV_TRACES_SAMPLER_ARG).unwrap_or_default();
    parse_sampler(&name, &arg)
}

fn resolve_timeout(traces: &str, generic: &str) -> Duration {
    let parse = |raw: &str| raw.trim().parse::<u64>().ok().map(Duration::from_secs);
    parse(traces)
        .or_else(|| parse(generic))
        .unwrap_or(DEFAULT_EXPORT_TIMEOUT)
}

fn export_timeout_from_env() -> Duration {
    let traces = std::env::var(ENV_TRACES_TIMEOUT).unwrap_or_default();
    let generic = std::env::var(ENV_TIMEOUT).unwrap_or_default();
    resolve_timeout(&traces, &generic)
}

// Build the tonic channel directly so opentelemetry-otlp 0.28 does not let an
// empty OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="" (persisted by one-click) override
// the resolved endpoint and fail with InvalidUri(Empty).
pub(crate) fn build_exporter(
    endpoint: &str,
    timeout: Option<Duration>,
) -> Result<SpanExporter, Box<dyn std::error::Error + Send + Sync>> {
    let timeout = timeout.unwrap_or_else(export_timeout_from_env);
    let channel = Channel::from_shared(endpoint.to_string())?
        .timeout(timeout)
        .connect_lazy();
    Ok(SpanExporter::builder()
        .with_tonic()
        .with_channel(channel)
        .with_timeout(timeout)
        .build()?)
}

fn build_provider(
    endpoint: &str,
) -> Result<SdkTracerProvider, Box<dyn std::error::Error + Send + Sync>> {
    let exporter = build_exporter(endpoint, None)?;

    Ok(SdkTracerProvider::builder()
        .with_sampler(sampler_from_env())
        .with_batch_exporter(exporter)
        .with_resource(resource())
        .build())
}

/// Built without resource detectors, so nothing in the shim's inherited environment
/// can rename the service.
fn resource() -> Resource {
    Resource::builder_empty()
        .with_service_name(SERVICE_NAME.to_string())
        .build()
}

struct MetadataExtractor<'a>(&'a HashMap<String, Vec<String>>);

impl Extractor for MetadataExtractor<'_> {
    fn get(&self, key: &str) -> Option<&str> {
        self.0
            .get(key)
            .and_then(|values| values.first())
            .map(String::as_str)
    }

    fn keys(&self) -> Vec<&str> {
        self.0.keys().map(String::as_str).collect()
    }
}

struct MetadataInjector<'a>(&'a mut HashMap<String, Vec<String>>);

impl Injector for MetadataInjector<'_> {
    fn set(&mut self, key: &str, value: String) {
        self.0.insert(key.to_string(), vec![value]);
    }
}

pub struct Trace {
    parent: Option<Context>,
    sandbox: String,
}

impl Trace {
    /// A caller without a valid traceparent records nothing.
    pub fn extract(metadata: &HashMap<String, Vec<String>>, sandbox: &str) -> Self {
        let parent = global::get_text_map_propagator(|p| p.extract(&MetadataExtractor(metadata)));
        let parent = parent.span().span_context().is_valid().then_some(parent);
        Trace {
            parent,
            sandbox: sandbox.to_string(),
        }
    }

    pub fn start(&self, name: &'static str) -> Stage {
        let span = self.parent.as_ref().map(|parent| {
            let tracer = global::tracer(SCOPE);
            tracer
                .span_builder(name)
                .with_kind(SpanKind::Internal)
                .with_attributes([KeyValue::new(ATTR_SANDBOX_ID, self.sandbox.clone())])
                .start_with_context(&tracer, parent)
        });
        Stage { span, name }
    }
}

pub struct Stage {
    name: &'static str,
    span: Option<BoxedSpan>,
}

impl Stage {
    pub fn inject(&self, metadata: &mut HashMap<String, Vec<String>>) {
        let Some(span) = self.span.as_ref() else {
            return;
        };
        let span_context = span.span_context();
        if !span_context.is_valid() {
            return;
        }
        // A reused RPC context must not send tracestate from a different trace.
        metadata.remove("tracestate");
        metadata.remove("cube-guest-trace");
        let operation = match self.name {
            SPAN_GUEST_INIT => Some("create_sandbox"),
            SPAN_CONTAINER_CREATE => Some("create_container"),
            SPAN_CONTAINER_START => Some("start_container"),
            _ => None,
        };
        if span_context.is_sampled() && crate::guest_trace::enabled() {
            if let Some(operation) = operation {
                if crate::guest_trace::register_parent(span_context, operation) {
                    metadata.insert("cube-guest-trace".into(), vec!["1".into()]);
                }
            }
        }
        let context = Context::new().with_remote_span_context(span_context.clone());
        global::get_text_map_propagator(|propagator| {
            propagator.inject_context(&context, &mut MetadataInjector(metadata));
        });
    }

    pub async fn run<T, E>(mut self, future: impl Future<Output = Result<T, E>>) -> Result<T, E> {
        let out = future.await;
        self.finish(out.is_err().then_some(STATUS_ERROR));
        out
    }

    fn finish(&mut self, status: Option<&'static str>) {
        if let Some(mut span) = self.span.take() {
            if let Some(text) = status {
                span.set_status(Status::error(text));
            }
            span.end();
        }
    }
}

impl Drop for Stage {
    fn drop(&mut self) {
        self.finish(Some(STATUS_CANCELLED));
    }
}

#[cfg(test)]
pub(crate) mod testutil {
    use super::*;
    use std::sync::{Arc, Mutex, MutexGuard, OnceLock};

    use opentelemetry_sdk::error::OTelSdkResult;
    use opentelemetry_sdk::trace::{SpanData, SpanExporter};

    pub(crate) const INBOUND: &str = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01";
    pub(crate) const INBOUND_TRACE_ID: &str = "4bf92f3577b34da6a3ce929d0e0e4736";
    pub(crate) const INBOUND_PARENT_ID: &str = "00f067aa0ba902b7";
    pub(crate) const SANDBOX_ID: &str = "sb-1";

    pub(crate) fn traced_call(traceparent: &str) -> HashMap<String, Vec<String>> {
        let mut metadata = HashMap::new();
        metadata.insert("traceparent".to_string(), vec![traceparent.to_string()]);
        metadata
    }

    #[derive(Debug, Clone, Default)]
    pub(crate) struct RecordingExporter(Arc<Mutex<Vec<SpanData>>>);

    impl RecordingExporter {
        pub(crate) fn finished(&self) -> Vec<SpanData> {
            self.0.lock().unwrap().clone()
        }
    }

    impl SpanExporter for RecordingExporter {
        fn export(
            &mut self,
            batch: Vec<SpanData>,
        ) -> futures::future::BoxFuture<'static, OTelSdkResult> {
            self.0.lock().unwrap().extend(batch);
            Box::pin(std::future::ready(Ok(())))
        }
    }

    /// The provider and propagator are process-global, so the guard serializes tests that touch them.
    pub(crate) fn install() -> (RecordingExporter, MutexGuard<'static, ()>) {
        static GLOBALS: OnceLock<Mutex<()>> = OnceLock::new();
        let guard = GLOBALS
            .get_or_init(|| Mutex::new(()))
            .lock()
            .unwrap_or_else(|e| e.into_inner());
        let exporter = RecordingExporter::default();
        global::set_text_map_propagator(TraceContextPropagator::new());
        global::set_tracer_provider(
            SdkTracerProvider::builder()
                .with_simple_exporter(exporter.clone())
                .build(),
        );
        (exporter, guard)
    }
}

#[cfg(test)]
mod tests {
    use super::testutil::*;
    use super::*;
    use std::task::Context as TaskContext;

    use opentelemetry::propagation::TextMapPropagator;
    use opentelemetry::trace::noop::NoopTextMapPropagator;

    #[tokio::test]
    async fn guest_rpc_receives_the_shim_stage_as_its_parent() {
        let (exporter, _guard) = install();
        let trace = Trace::extract(&traced_call(INBOUND), SANDBOX_ID);
        let stage = trace.start(SPAN_GUEST_INIT);
        let mut metadata = traced_call(INBOUND);
        metadata.insert("rpc-key".to_string(), vec!["rpc-value".to_string()]);
        stage.inject(&mut metadata);
        stage.run(async { Ok::<_, ()>(()) }).await.unwrap();

        let spans = exporter.finished();
        let parent = TraceContextPropagator::new().extract(&MetadataExtractor(&metadata));
        let parent_span = parent.span();
        let parent_context = parent_span.span_context();
        assert_eq!(spans.len(), 1);
        assert_eq!(parent_context.trace_id().to_string(), INBOUND_TRACE_ID);
        assert_eq!(parent_context.span_id(), spans[0].span_context.span_id());
        assert_eq!(metadata["rpc-key"], vec!["rpc-value".to_string()]);
    }

    #[test]
    fn untraced_stage_does_not_write_rpc_metadata() {
        let (exporter, _guard) = install();
        let mut metadata = HashMap::new();
        let stage = Trace::extract(&metadata, SANDBOX_ID).start(SPAN_GUEST_INIT);
        stage.inject(&mut metadata);
        assert!(metadata.is_empty());
        assert!(exporter.finished().is_empty());
    }

    #[test]
    fn parse_sampler_handles_standard_and_invalid_values() {
        assert_eq!(
            format!("{:?}", parse_sampler("", "")),
            "ParentBased(AlwaysOn)"
        );
        assert_eq!(format!("{:?}", parse_sampler("always_on", "")), "AlwaysOn");
        assert_eq!(
            format!("{:?}", parse_sampler("always_off", "")),
            "AlwaysOff"
        );
        assert_eq!(
            format!("{:?}", parse_sampler("parentbased_always_off", "")),
            "ParentBased(AlwaysOff)"
        );
        assert_eq!(
            format!("{:?}", parse_sampler("traceidratio", "0.1")),
            "TraceIdRatioBased(0.1)"
        );
        assert_eq!(
            format!("{:?}", parse_sampler("parentbased_traceidratio", "0.1")),
            "ParentBased(TraceIdRatioBased(0.1))"
        );
        for arg in ["NaN", "inf", "-0.1", "1.5", "invalid"] {
            assert!(
                matches!(parse_sampler("traceidratio", arg), Sampler::TraceIdRatioBased(r) if r == 1.0)
            );
            assert_eq!(
                format!("{:?}", parse_sampler("parentbased_traceidratio", arg)),
                "ParentBased(TraceIdRatioBased(1.0))"
            );
        }
        assert_eq!(
            format!("{:?}", parse_sampler("unknown", "0.5")),
            "ParentBased(AlwaysOn)"
        );
    }

    #[test]
    fn parse_sampler_decisions_follow_parent_and_fallback_rules() {
        use opentelemetry::trace::{
            SamplingDecision, SpanContext, SpanId, TraceFlags, TraceId, TraceState,
        };
        use opentelemetry_sdk::trace::ShouldSample;

        let trace_id = TraceId::from_hex(INBOUND_TRACE_ID).unwrap();
        let parent_span_id = SpanId::from_hex(INBOUND_PARENT_ID).unwrap();
        let sampled_parent = Context::new().with_remote_span_context(SpanContext::new(
            trace_id,
            parent_span_id,
            TraceFlags::SAMPLED,
            true,
            TraceState::default(),
        ));
        let unsampled_parent = Context::new().with_remote_span_context(SpanContext::new(
            trace_id,
            parent_span_id,
            TraceFlags::default(),
            true,
            TraceState::default(),
        ));

        let decide = |sampler: &Sampler, parent: Option<&Context>| {
            sampler
                .should_sample(parent, trace_id, "test.op", &SpanKind::Internal, &[], &[])
                .decision
        };

        let pb_zero = parse_sampler("parentbased_traceidratio", "0.0");
        assert_eq!(decide(&pb_zero, None), SamplingDecision::Drop);
        assert_eq!(
            decide(&pb_zero, Some(&sampled_parent)),
            SamplingDecision::RecordAndSample
        );
        assert_eq!(
            decide(&pb_zero, Some(&unsampled_parent)),
            SamplingDecision::Drop
        );

        let pb_invalid = parse_sampler("parentbased_traceidratio", "NaN");
        assert_eq!(decide(&pb_invalid, None), SamplingDecision::RecordAndSample);
        assert_eq!(
            decide(&pb_invalid, Some(&unsampled_parent)),
            SamplingDecision::Drop
        );

        let always_off = parse_sampler("always_off", "");
        assert_eq!(
            decide(&always_off, Some(&sampled_parent)),
            SamplingDecision::Drop
        );
    }

    #[test]
    fn traces_endpoint_takes_precedence_and_generic_is_a_fallback() {
        assert_eq!(select_endpoint("", ""), None);
        assert_eq!(
            select_endpoint("", " http://generic:4317 "),
            Some("http://generic:4317")
        );
        assert_eq!(
            select_endpoint(" http://traces:4317 ", ""),
            Some("http://traces:4317")
        );
        assert_eq!(
            select_endpoint("http://traces:4317", "http://generic:4317"),
            Some("http://traces:4317")
        );
    }

    const ENDPOINT: &str = "http://127.0.0.1:4317";

    fn task_context() -> TaskContext<'static> {
        TaskContext::from_waker(futures::task::noop_waker_ref())
    }

    #[test]
    fn traceparent_is_read_from_request_metadata() {
        let propagator = TraceContextPropagator::new();

        let cx = propagator.extract(&MetadataExtractor(&traced_call(INBOUND)));
        assert_eq!(
            cx.span().span_context().trace_id().to_string(),
            INBOUND_TRACE_ID
        );
        assert_eq!(
            cx.span().span_context().span_id().to_string(),
            INBOUND_PARENT_ID
        );

        // An untraced caller records nothing, whether it sends no traceparent or a malformed one.
        for metadata in [HashMap::new(), traced_call("garbage")] {
            let cx = propagator.extract(&MetadataExtractor(&metadata));
            assert!(
                !cx.span().span_context().is_valid(),
                "a caller without a valid traceparent is not traced"
            );
        }
    }

    #[test]
    fn resolve_timeout_prefers_traces_and_ignores_empty_or_invalid() {
        assert_eq!(resolve_timeout("", ""), DEFAULT_EXPORT_TIMEOUT);
        assert_eq!(resolve_timeout("  ", "invalid"), DEFAULT_EXPORT_TIMEOUT);
        assert_eq!(resolve_timeout("", "15"), Duration::from_secs(15));
        assert_eq!(resolve_timeout("5", "15"), Duration::from_secs(5));
        assert_eq!(resolve_timeout("bad", "20"), Duration::from_secs(20));
    }

    #[tokio::test]
    async fn empty_traces_endpoint_env_does_not_break_generic_endpoint() {
        struct EnvRestore {
            generic: Option<String>,
            traces: Option<String>,
        }
        impl Drop for EnvRestore {
            fn drop(&mut self) {
                match &self.generic {
                    Some(v) => std::env::set_var(ENV_ENDPOINT, v),
                    None => std::env::remove_var(ENV_ENDPOINT),
                }
                match &self.traces {
                    Some(v) => std::env::set_var(ENV_TRACES_ENDPOINT, v),
                    None => std::env::remove_var(ENV_TRACES_ENDPOINT),
                }
            }
        }

        static ENV_LOCK: std::sync::Mutex<()> = std::sync::Mutex::new(());
        let _lock = ENV_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let _restore = EnvRestore {
            generic: std::env::var(ENV_ENDPOINT).ok(),
            traces: std::env::var(ENV_TRACES_ENDPOINT).ok(),
        };
        std::env::set_var(ENV_ENDPOINT, ENDPOINT);
        std::env::set_var(ENV_TRACES_ENDPOINT, "");

        assert!(
            build_exporter(ENDPOINT, None).is_ok(),
            "empty OTEL_EXPORTER_OTLP_TRACES_ENDPOINT must not override resolved endpoint"
        );
        assert!(
            Guard::for_action("").provider.is_some(),
            "Guard::for_action must enable tracing when generic endpoint is set and traces endpoint is empty"
        );
    }

    #[tokio::test]
    async fn tracing_is_off_without_an_endpoint_or_outside_the_serving_process() {
        assert!(
            build_provider(ENDPOINT).is_ok(),
            "an OTLP endpoint yields an exporter"
        );
        assert!(
            Guard::from_endpoint("", "").provider.is_none(),
            "a shim without an endpoint must not export"
        );
        assert!(
            Guard::from_endpoint("start", ENDPOINT).provider.is_none(),
            "an action process must not start an exporter"
        );
    }

    #[test]
    fn the_shim_reports_its_own_service_name() {
        assert!(
            resource()
                .iter()
                .any(|(k, v)| k.as_str() == "service.name" && v.to_string() == SERVICE_NAME),
            "the shim must export as {SERVICE_NAME}"
        );
    }

    #[tokio::test(flavor = "current_thread")]
    async fn stages_report_their_outcome_under_the_caller_span() {
        let (exporter, _guard) = install();

        let trace = Trace::extract(&traced_call(INBOUND), SANDBOX_ID);

        trace
            .start(SPAN_LAUNCH_VMM)
            .run(async { Ok::<(), String>(()) })
            .await
            .expect("a stage that succeeds must end ok");
        let failed = trace
            .start(SPAN_BOOT_VM)
            .run(async { Err::<(), String>("boom".to_string()) })
            .await;
        assert_eq!(failed, Err("boom".to_string()));

        // A polled stage dropped mid-flight was cancelled, not completed.
        let pending = std::future::pending::<Result<(), String>>();
        let mut cancelled = Box::pin(trace.start(SPAN_PREPARE_SNAPSHOT).run(pending));
        assert!(cancelled.as_mut().poll(&mut task_context()).is_pending());
        drop(cancelled);

        // An untraced caller records nothing, whether it sends no traceparent or a malformed one.
        for metadata in [HashMap::new(), traced_call("garbage")] {
            Trace::extract(&metadata, SANDBOX_ID)
                .start(SPAN_RESTORE_VM)
                .run(async { Ok::<(), String>(()) })
                .await
                .expect("a stage that succeeds must end ok");
        }

        // Two stages in flight on one thread must not nest under each other.
        let (connect, create) = tokio::join!(
            trace.start(SPAN_AGENT_CONNECT).run(async {
                tokio::task::yield_now().await;
                Ok::<(), String>(())
            }),
            trace.start(SPAN_CONTAINER_CREATE).run(async {
                tokio::task::yield_now().await;
                Ok::<(), String>(())
            }),
        );
        connect.expect("a stage that succeeds must end ok");
        create.expect("a stage that succeeds must end ok");

        let spans = exporter.finished();
        let names: Vec<&str> = spans.iter().map(|s| s.name.as_ref()).collect();
        assert_eq!(spans.len(), 5, "unexpected spans: {names:?}");
        assert_eq!(
            names.iter().filter(|n| **n == SPAN_RESTORE_VM).count(),
            0,
            "an untraced caller must not record stages"
        );

        for span in &spans {
            assert_eq!(span.span_kind, SpanKind::Internal);
            assert_eq!(
                span.span_context.trace_id().to_string(),
                INBOUND_TRACE_ID,
                "span {} lost the caller trace",
                span.name
            );
            assert_eq!(
                span.parent_span_id.to_string(),
                INBOUND_PARENT_ID,
                "span {} must hang off the caller span",
                span.name
            );
            assert!(span
                .attributes
                .contains(&KeyValue::new(ATTR_SANDBOX_ID, SANDBOX_ID)));
        }

        let status = |name: &str| {
            spans
                .iter()
                .find(|s| s.name.as_ref() == name)
                .unwrap_or_else(|| panic!("no {name} span"))
                .status
                .clone()
        };
        assert_eq!(status(SPAN_LAUNCH_VMM), Status::Unset);
        assert_eq!(status(SPAN_BOOT_VM), Status::error(STATUS_ERROR));
        assert_eq!(
            status(SPAN_PREPARE_SNAPSHOT),
            Status::error(STATUS_CANCELLED)
        );

        // A shim started without an endpoint keeps the no-op propagator: even a traced
        // call must record nothing.
        global::set_text_map_propagator(NoopTextMapPropagator::new());
        let untraced = Trace::extract(&traced_call(INBOUND), SANDBOX_ID);
        untraced
            .start(SPAN_CONTAINER_START)
            .run(async { Ok::<(), String>(()) })
            .await
            .expect("a stage that succeeds must end ok");
        assert_eq!(
            exporter.finished().len(),
            spans.len(),
            "a shim without a propagator must not record stages"
        );
    }
}
