// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

//! Request tracing.

use axum::{
    extract::{MatchedPath, Request},
    http::HeaderMap,
    middleware::Next,
    response::Response,
};
use opentelemetry::{
    global,
    trace::{FutureExt, SpanKind, Status, TraceContextExt, Tracer},
    Context, KeyValue,
};
use opentelemetry_http::{HeaderExtractor, HeaderInjector};
use opentelemetry_otlp::{SpanExporter, WithExportConfig};
use opentelemetry_sdk::{
    propagation::TraceContextPropagator,
    trace::{Sampler, SdkTracerProvider},
    Resource,
};

const ENV_ENDPOINT: &str = "OTEL_EXPORTER_OTLP_ENDPOINT";
const ENV_TRACES_ENDPOINT: &str = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT";
const ENV_SERVICE_NAME: &str = "OTEL_SERVICE_NAME";
const ENV_TRACES_SAMPLER: &str = "OTEL_TRACES_SAMPLER";
const ENV_TRACES_SAMPLER_ARG: &str = "OTEL_TRACES_SAMPLER_ARG";

const DEFAULT_SERVICE_NAME: &str = "cube-api";

const SCOPE: &str = "github.com/tencentcloud/CubeSandbox/CubeAPI";

const CREATE_PATH: &str = "/sandboxes";
const CREATE_SPAN: &str = "POST /sandboxes";
const DELETE_PATH: &str = "/sandboxes/:sandboxID";
const DELETE_SPAN: &str = "DELETE /sandboxes/:sandboxID";
const V2_CREATE_PATH: &str = "/v2/sandboxes";
const V2_CREATE_SPAN: &str = "POST /v2/sandboxes";
const TEMPLATE_PATH: &str = "/templates";
const TEMPLATE_SPAN: &str = "POST /templates";
const SNAPSHOT_PATH: &str = "/sandboxes/:sandboxID/snapshots";
const SNAPSHOT_SPAN: &str = "POST /sandboxes/:sandboxID/snapshots";
const ROLLBACK_PATH: &str = "/sandboxes/:sandboxID/rollback";
const ROLLBACK_SPAN: &str = "POST /sandboxes/:sandboxID/rollback";
const PAUSE_PATH: &str = "/sandboxes/:sandboxID/pause";
const PAUSE_SPAN: &str = "POST /sandboxes/:sandboxID/pause";
const RESUME_PATH: &str = "/sandboxes/:sandboxID/resume";
const RESUME_SPAN: &str = "POST /sandboxes/:sandboxID/resume";
const CONNECT_PATH: &str = "/sandboxes/:sandboxID/connect";
const CONNECT_SPAN: &str = "POST /sandboxes/:sandboxID/connect";
const V2_CONNECT_PATH: &str = "/v2/sandboxes/:sandboxID/connect";
const V2_CONNECT_SPAN: &str = "POST /v2/sandboxes/:sandboxID/connect";

const TRACED_ROUTES: [(&str, &str); 9] = [
    (CREATE_PATH, CREATE_SPAN),
    (V2_CREATE_PATH, V2_CREATE_SPAN),
    (TEMPLATE_PATH, TEMPLATE_SPAN),
    (SNAPSHOT_PATH, SNAPSHOT_SPAN),
    (ROLLBACK_PATH, ROLLBACK_SPAN),
    (PAUSE_PATH, PAUSE_SPAN),
    (RESUME_PATH, RESUME_SPAN),
    (CONNECT_PATH, CONNECT_SPAN),
    (V2_CONNECT_PATH, V2_CONNECT_SPAN),
];

const REQUEST_ID_HEADER: &str = "x-request-id";

pub struct Guard {
    provider: Option<SdkTracerProvider>,
}

impl Guard {
    pub fn shutdown(self) {
        if let Some(provider) = self.provider {
            let _ = provider.shutdown();
        }
    }
}

pub fn init() -> Guard {
    let generic = std::env::var(ENV_ENDPOINT).unwrap_or_default();
    let traces = std::env::var(ENV_TRACES_ENDPOINT).unwrap_or_default();
    let Some(endpoint) = select_endpoint(&traces, &generic) else {
        return Guard { provider: None };
    };

    let service = std::env::var(ENV_SERVICE_NAME)
        .ok()
        .filter(|v| !v.trim().is_empty())
        .unwrap_or_else(|| DEFAULT_SERVICE_NAME.to_string());

    match build_provider(endpoint, &service) {
        Ok(provider) => {
            global::set_text_map_propagator(TraceContextPropagator::new());
            global::set_tracer_provider(provider.clone());
            Guard {
                provider: Some(provider),
            }
        }
        Err(err) => {
            tracing::warn!("telemetry setup failed, tracing disabled: {err}");
            Guard { provider: None }
        }
    }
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

fn build_provider(
    endpoint: &str,
    service: &str,
) -> Result<SdkTracerProvider, Box<dyn std::error::Error + Send + Sync>> {
    let exporter = SpanExporter::builder()
        .with_tonic()
        .with_endpoint(endpoint)
        .build()?;

    Ok(SdkTracerProvider::builder()
        .with_sampler(sampler_from_env())
        .with_batch_exporter(exporter)
        .with_resource(
            Resource::builder()
                .with_service_name(service.to_string())
                .build(),
        )
        .build())
}

/// Returns `(trace_id, span_id)` for the active OpenTelemetry span in the
/// current task context, or `None` when no valid span is active.
pub fn current_trace_context() -> Option<(String, String)> {
    let cx = Context::current();
    let span = cx.span();
    let sc = span.span_context();
    sc.is_valid()
        .then(|| (sc.trace_id().to_string(), sc.span_id().to_string()))
}

struct RequestSpanGuard(Context);

impl Drop for RequestSpanGuard {
    fn drop(&mut self) {
        self.0.span().end();
    }
}

pub async fn layer(req: Request, next: Next) -> Response {
    let matched = req
        .extensions()
        .get::<MatchedPath>()
        .map(MatchedPath::as_str)
        .unwrap_or_else(|| req.uri().path());
    let span_name = match req.method().as_str() {
        "POST" => TRACED_ROUTES
            .iter()
            .find(|(path, _)| *path == matched)
            .map(|(_, span)| *span),
        "DELETE" if matched == DELETE_PATH => Some(DELETE_SPAN),
        _ => None,
    };
    let Some(span_name) = span_name else {
        return next.run(req).await;
    };

    let parent = global::get_text_map_propagator(|p| p.extract(&HeaderExtractor(req.headers())));
    let tracer = global::tracer(SCOPE);

    let mut attributes = vec![
        KeyValue::new("http.request.method", req.method().to_string()),
        KeyValue::new("url.path", req.uri().path().to_string()),
    ];
    if let Some(request_id) = req
        .headers()
        .get(REQUEST_ID_HEADER)
        .and_then(|value| value.to_str().ok())
    {
        attributes.push(KeyValue::new(
            "cube.http_request_id",
            request_id.to_string(),
        ));
    }
    let sandbox_suffix = match span_name {
        DELETE_SPAN => Some(""),
        SNAPSHOT_SPAN => Some("/snapshots"),
        ROLLBACK_SPAN => Some("/rollback"),
        PAUSE_SPAN => Some("/pause"),
        RESUME_SPAN => Some("/resume"),
        CONNECT_SPAN | V2_CONNECT_SPAN => Some("/connect"),
        _ => None,
    };
    if let Some(suffix) = sandbox_suffix {
        if let Some(sandbox_id) = req
            .uri()
            .path()
            .strip_prefix("/sandboxes/")
            .or_else(|| req.uri().path().strip_prefix("/v2/sandboxes/"))
            .and_then(|rest| rest.strip_suffix(suffix))
        {
            attributes.push(KeyValue::new("cube.sandbox_id", sandbox_id.to_string()));
        }
    }
    let span = tracer
        .span_builder(span_name)
        .with_kind(SpanKind::Server)
        .with_attributes(attributes)
        .start_with_context(&tracer, &parent);

    let cx = Context::current_with_span(span);
    // Also export the entry span when the request future is dropped.
    let _span_guard = RequestSpanGuard(cx.clone());
    let response = next.run(req).with_context(cx.clone()).await;

    let status = response.status();
    cx.span().set_attribute(KeyValue::new(
        "http.response.status_code",
        i64::from(status.as_u16()),
    ));
    if status.is_server_error() {
        cx.span().set_status(Status::error(status.to_string()));
    }
    response
}

pub fn inject(headers: &mut HeaderMap) {
    global::get_text_map_propagator(|propagator| {
        propagator.inject_context(&Context::current(), &mut HeaderInjector(headers))
    });
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::{
        body::Body,
        http::{HeaderName, HeaderValue, Request as HttpRequest},
        routing::post,
        Router,
    };
    use opentelemetry_sdk::trace::InMemorySpanExporter;
    use tower::ServiceExt;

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

    const TRACEPARENT_HEADER: &str = "traceparent";
    const INBOUND_TRACE_ID: &str = "4bf92f3577b34da6a3ce929d0e0e4736";
    const INBOUND_PARENT_ID: &str = "00f067aa0ba902b7";
    const INBOUND: &str = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01";

    async fn ok() -> &'static str {
        "ok"
    }

    async fn injected_headers() -> (HeaderMap, &'static str) {
        let mut headers = HeaderMap::new();
        inject(&mut headers);
        (headers, "ok")
    }

    fn inbound() -> HeaderMap {
        let mut headers = HeaderMap::new();
        headers.insert(
            HeaderName::from_static(TRACEPARENT_HEADER),
            HeaderValue::from_static(INBOUND),
        );
        headers
    }

    #[tokio::test]
    async fn entry_routes_are_spanned_and_carry_the_trace() {
        let exporter = InMemorySpanExporter::default();
        global::set_text_map_propagator(TraceContextPropagator::new());
        global::set_tracer_provider(
            SdkTracerProvider::builder()
                .with_simple_exporter(exporter.clone())
                .build(),
        );

        let app = Router::new()
            .route("/sandboxes", post(ok).get(ok))
            .route("/v2/sandboxes", post(injected_headers).get(ok))
            .route(DELETE_PATH, axum::routing::delete(injected_headers).get(ok))
            .route("/templates", post(ok).get(ok))
            .route("/templates/:templateID", axum::routing::delete(ok))
            .route("/sandboxes/:sandboxID/snapshots", post(ok).get(ok))
            .route("/sandboxes/:sandboxID/rollback", post(ok).get(ok))
            .route("/sandboxes/:sandboxID/pause", post(ok).get(ok))
            .route("/sandboxes/:sandboxID/resume", post(ok).get(ok))
            .route("/sandboxes/:sandboxID/connect", post(ok).get(ok))
            .route(
                "/v2/sandboxes/:sandboxID/connect",
                post(injected_headers).get(ok),
            )
            .route("/untraced", post(ok).get(ok))
            .layer(axum::middleware::from_fn(layer));

        for (method, uri, request_id) in [
            ("POST", "/sandboxes", "req-1"),
            ("POST", "/v2/sandboxes", "req-v2-create"),
            ("POST", "/templates", "req-2"),
            ("POST", "/sandboxes/sb-1/snapshots", "req-3"),
            ("POST", "/sandboxes/sb-1/rollback", "req-4"),
            ("POST", "/sandboxes/sb-1/pause", "req-5"),
            ("POST", "/sandboxes/sb-1/resume", "req-6"),
            ("POST", "/sandboxes/sb-1/connect", "req-7"),
            ("POST", "/v2/sandboxes/sb-1/connect", "req-v2-connect"),
            ("DELETE", "/sandboxes/sb-1", "req-delete"),
        ] {
            let response = app
                .clone()
                .oneshot(
                    HttpRequest::builder()
                        .method(method)
                        .uri(uri)
                        .header(TRACEPARENT_HEADER, INBOUND)
                        .header(REQUEST_ID_HEADER, request_id)
                        .body(Body::empty())
                        .expect("request"),
                )
                .await
                .expect("infallible");
            assert_eq!(response.status(), 200);
            if uri.starts_with("/v2/") || method == "DELETE" {
                let outbound = response
                    .headers()
                    .get(TRACEPARENT_HEADER)
                    .expect("handler must receive a trace to inject")
                    .to_str()
                    .expect("traceparent is ASCII");
                assert!(outbound.contains(INBOUND_TRACE_ID));
                assert_ne!(
                    outbound, INBOUND,
                    "outbound parent must be the CubeAPI span"
                );
            }
        }

        for (method, uri) in [
            ("GET", "/sandboxes"),
            ("GET", "/sandboxes/sb-1"),
            ("DELETE", "/templates/tpl-1"),
            ("GET", "/v2/sandboxes"),
            ("GET", "/templates"),
            ("GET", "/sandboxes/sb-1/snapshots"),
            ("GET", "/sandboxes/sb-1/rollback"),
            ("GET", "/sandboxes/sb-1/pause"),
            ("GET", "/sandboxes/sb-1/resume"),
            ("GET", "/sandboxes/sb-1/connect"),
            ("GET", "/v2/sandboxes/sb-1/connect"),
            ("POST", "/untraced"),
        ] {
            let response = app
                .clone()
                .oneshot(
                    HttpRequest::builder()
                        .method(method)
                        .uri(uri)
                        .body(Body::empty())
                        .expect("request"),
                )
                .await
                .expect("infallible");
            assert_eq!(response.status(), 200);
        }

        let parent = global::get_text_map_propagator(|p| p.extract(&HeaderExtractor(&inbound())));
        let tracer = global::tracer(SCOPE);
        let child = tracer
            .span_builder("outbound")
            .start_with_context(&tracer, &parent);
        let guard = Context::current_with_span(child).attach();
        let mut injected = HeaderMap::new();
        inject(&mut injected);
        drop(guard);

        let cx = global::get_text_map_propagator(|p| p.extract(&HeaderExtractor(&injected)));
        assert!(
            injected.contains_key(TRACEPARENT_HEADER),
            "inject must write a header"
        );
        assert_eq!(
            cx.span().span_context().trace_id().to_string(),
            INBOUND_TRACE_ID,
            "injected traceparent must round-trip"
        );

        let spans = exporter.get_finished_spans().expect("finished spans");
        let created: Vec<_> = spans.iter().filter(|s| s.name == CREATE_SPAN).collect();
        assert_eq!(created.len(), 1, "the create route must be spanned once");
        let v2_created: Vec<_> = spans.iter().filter(|s| s.name == V2_CREATE_SPAN).collect();
        assert_eq!(
            v2_created.len(),
            1,
            "the v2 create route must be spanned once"
        );
        let templates: Vec<_> = spans.iter().filter(|s| s.name == TEMPLATE_SPAN).collect();
        assert_eq!(
            templates.len(),
            1,
            "the template route must be spanned once"
        );
        let snapshots: Vec<_> = spans.iter().filter(|s| s.name == SNAPSHOT_SPAN).collect();
        assert_eq!(
            snapshots.len(),
            1,
            "the snapshot create route must be spanned once"
        );
        let rollbacks: Vec<_> = spans.iter().filter(|s| s.name == ROLLBACK_SPAN).collect();
        assert_eq!(
            rollbacks.len(),
            1,
            "the rollback route must be spanned once"
        );
        let pauses: Vec<_> = spans.iter().filter(|s| s.name == PAUSE_SPAN).collect();
        assert_eq!(pauses.len(), 1, "the pause route must be spanned once");
        let resumes: Vec<_> = spans.iter().filter(|s| s.name == RESUME_SPAN).collect();
        assert_eq!(resumes.len(), 1, "the resume route must be spanned once");
        let connects: Vec<_> = spans.iter().filter(|s| s.name == CONNECT_SPAN).collect();
        assert_eq!(connects.len(), 1, "the connect route must be spanned once");
        let v2_connects: Vec<_> = spans.iter().filter(|s| s.name == V2_CONNECT_SPAN).collect();
        assert_eq!(
            v2_connects.len(),
            1,
            "the v2 connect route must be spanned once"
        );

        let deletes: Vec<_> = spans.iter().filter(|s| s.name == DELETE_SPAN).collect();
        assert_eq!(
            deletes.len(),
            1,
            "the sandbox delete route must be spanned once"
        );

        for span in [
            deletes[0],
            created[0],
            v2_created[0],
            templates[0],
            snapshots[0],
            rollbacks[0],
            pauses[0],
            resumes[0],
            connects[0],
            v2_connects[0],
        ] {
            assert_eq!(span.span_kind, SpanKind::Server);
            assert_eq!(
                span.span_context.trace_id().to_string(),
                INBOUND_TRACE_ID,
                "the public entry span must continue the caller's trace"
            );
            assert_eq!(
                span.parent_span_id.to_string(),
                INBOUND_PARENT_ID,
                "the public entry span must hang under the inbound parent"
            );
        }
        for span in [
            deletes[0],
            snapshots[0],
            rollbacks[0],
            pauses[0],
            resumes[0],
            connects[0],
            v2_connects[0],
        ] {
            assert!(
                span.attributes
                    .iter()
                    .any(|kv| kv.key.as_str() == "cube.sandbox_id" && kv.value.as_str() == "sb-1"),
                "the {} span must carry the sandbox id from the path",
                span.name
            );
        }
        assert!(
            spans.iter().all(|s| s.name == CREATE_SPAN
                || s.name == DELETE_SPAN
                || s.name == V2_CREATE_SPAN
                || s.name == TEMPLATE_SPAN
                || s.name == SNAPSHOT_SPAN
                || s.name == ROLLBACK_SPAN
                || s.name == PAUSE_SPAN
                || s.name == RESUME_SPAN
                || s.name == CONNECT_SPAN
                || s.name == V2_CONNECT_SPAN
                || &*s.name == "outbound"),
            "only the entry routes may open a span, got {:?}",
            spans.iter().map(|s| &*s.name).collect::<Vec<_>>()
        );

        let started = std::sync::Arc::new(tokio::sync::Notify::new());
        let handler_started = started.clone();
        let cancelled_app = Router::new()
            .route(
                CREATE_PATH,
                post(move || async move {
                    handler_started.notify_one();
                    std::future::pending::<&'static str>().await
                }),
            )
            .layer(axum::middleware::from_fn(layer));
        let request = tokio::spawn(
            cancelled_app.oneshot(
                HttpRequest::builder()
                    .method("POST")
                    .uri(CREATE_PATH)
                    .body(Body::empty())
                    .unwrap(),
            ),
        );
        started.notified().await;
        request.abort();
        assert!(request.await.unwrap_err().is_cancelled());
        let finished = exporter.get_finished_spans().unwrap();
        assert_eq!(
            finished.iter().filter(|s| s.name == CREATE_SPAN).count(),
            created.len() + 1,
            "dropping a pending request must export its entry span"
        );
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
            format!("{:?}", parse_sampler("traceidratio", "0.25")),
            "TraceIdRatioBased(0.25)"
        );
        assert_eq!(
            format!("{:?}", parse_sampler("parentbased_traceidratio", "0.1")),
            "ParentBased(TraceIdRatioBased(0.1))"
        );
        for arg in ["invalid", "NaN", "inf", "-0.1", "1.5"] {
            assert!(matches!(
                parse_sampler("traceidratio", arg),
                Sampler::TraceIdRatioBased(1.0)
            ));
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
            SamplingDecision, SpanContext, SpanId, SpanKind, TraceFlags, TraceId, TraceState,
        };
        use opentelemetry_sdk::trace::ShouldSample;

        let trace_id = TraceId::from_hex("4bf92f3577b34da6a3ce929d0e0e4736").unwrap();
        let parent_span_id = SpanId::from_hex("00f067aa0ba902b7").unwrap();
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
                .should_sample(
                    parent,
                    trace_id,
                    "test.op",
                    &SpanKind::Server,
                    &[],
                    &[],
                )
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

    #[tokio::test]
    async fn log_event_inherits_active_trace_and_span_ids() {
        use crate::logging::{LogEvent, LogLevel};
        use opentelemetry::trace::Span as _;

        let exporter = InMemorySpanExporter::default();
        let provider = SdkTracerProvider::builder()
            .with_simple_exporter(exporter)
            .build();
        let tracer = opentelemetry::trace::TracerProvider::tracer(&provider, "test");

        let untraced = LogEvent::new(LogLevel::Info, "test.untraced");
        assert!(!untraced.fields.contains_key("trace_id"));
        assert!(!untraced.fields.contains_key("span_id"));

        let span = tracer.start("test.op");
        let expected_trace_id = span.span_context().trace_id().to_string();
        let expected_span_id = span.span_context().span_id().to_string();
        let cx = Context::current_with_span(span);

        let traced = async { LogEvent::new(LogLevel::Info, "test.traced") }
            .with_context(cx)
            .await;
        assert_eq!(
            traced.fields.get("trace_id").and_then(|v| v.as_str()),
            Some(expected_trace_id.as_str())
        );
        assert_eq!(
            traced.fields.get("span_id").and_then(|v| v.as_str()),
            Some(expected_span_id.as_str())
        );
    }
}
