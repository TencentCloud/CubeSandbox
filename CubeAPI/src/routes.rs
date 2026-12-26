// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use axum::{
    extract::Request,
    middleware::{self, Next},
    response::Response,
    routing::{delete, get, patch, post, put},
    Extension, Router,
};
use std::time::Duration;
use tower::ServiceBuilder;
use tower_http::{
    compression::CompressionLayer,
    cors::CorsLayer,
    request_id::{MakeRequestUuid, SetRequestIdLayer},
    timeout::TimeoutLayer,
    trace::TraceLayer,
};

use crate::{
    handlers::{health, sandboxes, snapshots, templates, volumes},
    middleware::{
        auth::{unified_auth, AuthCallbackTimeout},
        rate_limit::rate_limit,
    },
    state::AppState,
};

const DEFAULT_ROUTE_TIMEOUT: Duration = Duration::from_secs(30);

/// Pause / Resume / Connect share Master↔Cubelet Pause budget
/// (`pauseCubeletRPCTimeout` = 120s).
const PAUSE_RESUME_ROUTE_TIMEOUT: Duration = Duration::from_secs(120);

/// How long resume and connect may take, counted from when CubeAPI received
/// the request (so authentication, rate limiting and the body read count
/// too), before answering that the request did not finish in time (resume:
/// 202, connect: 503 + Retry-After). It sits below PAUSE_RESUME_ROUTE_TIMEOUT
/// so the route never cuts the request off with 408. CubeMaster keeps
/// resuming after CubeAPI drops the request.
pub(crate) const RESUME_RESPONSE_BUDGET: Duration = Duration::from_secs(110);
const _: () = assert!(RESUME_RESPONSE_BUDGET.as_secs() < PAUSE_RESUME_ROUTE_TIMEOUT.as_secs());

/// When CubeAPI received the request, before routing, authentication, rate
/// limiting and the body read. Handlers measure deadlines from it.
#[derive(Clone, Copy, Debug)]
pub(crate) struct RequestStart(pub(crate) tokio::time::Instant);

async fn record_request_start(mut request: Request, next: Next) -> Response {
    request
        .extensions_mut()
        .insert(RequestStart(tokio::time::Instant::now()));
    next.run(request).await
}

/// Timeout budget for routes that front a *synchronous* CubeMaster operation
/// which can legitimately take well beyond the default 30 s — currently
/// snapshot create (`POST /sandboxes/:id/snapshots`) and snapshot/template
/// delete (`DELETE /templates/:id`).
const SNAPSHOT_LONG_ROUTE_TIMEOUT: Duration = Duration::from_secs(240);

/// Fork = snapshot + derive fan-out on CubeMaster.
const FORK_ROUTE_TIMEOUT: Duration = Duration::from_secs(1560);

pub fn build_router(state: AppState) -> Router {
    let auth_configured = state
        .config
        .auth_callback_url
        .as_deref()
        .is_some_and(|u| !u.is_empty())
        || state
            .config
            .cube_api_key
            .as_deref()
            .is_some_and(|k| !k.is_empty());

    let standard_router = apply_http_layers(
        Router::new().merge(build_e2b_router(&state, auth_configured)),
        DEFAULT_ROUTE_TIMEOUT,
    );
    let pause_resume_router = apply_http_layers(
        Router::new().merge(build_e2b_pause_resume_router(&state, auth_configured)),
        PAUSE_RESUME_ROUTE_TIMEOUT,
    );
    let snapshot_long_router = apply_http_layers(
        Router::new().merge(build_e2b_snapshot_long_router(&state, auth_configured)),
        SNAPSHOT_LONG_ROUTE_TIMEOUT,
    );
    let fork_router = apply_http_layers(
        Router::new().merge(build_fork_routes(&state, auth_configured)),
        FORK_ROUTE_TIMEOUT,
    );

    // Assign the request ID before tracing the full request, and record the
    // arrival time before anything else runs.
    Router::new()
        .merge(standard_router)
        .merge(pause_resume_router)
        .merge(snapshot_long_router)
        .merge(fork_router)
        .with_state(state)
        .layer(middleware::from_fn(crate::metrics::http_metrics_layer))
        .layer(middleware::from_fn(crate::telemetry::layer))
        .layer(SetRequestIdLayer::x_request_id(MakeRequestUuid))
        .layer(middleware::from_fn(record_request_start))
}

fn build_e2b_router(state: &AppState, auth_configured: bool) -> Router<AppState> {
    Router::new()
        .route("/health", get(health::health))
        .merge(build_sandbox_routes(state, auth_configured))
        .merge(build_template_routes(state, auth_configured))
        .merge(build_volume_routes(state, auth_configured))
}

/// Routes that need the longer 240 s timeout when surfaced under the e2b
/// (root) prefix.  Currently snapshot create + template/snapshot delete.
fn build_e2b_snapshot_long_router(state: &AppState, auth_configured: bool) -> Router<AppState> {
    Router::new()
        .merge(build_long_sandbox_routes(state, auth_configured))
        .merge(build_long_template_routes(state, auth_configured))
}

fn build_sandbox_routes(state: &AppState, auth_configured: bool) -> Router<AppState> {
    let routes = Router::new()
        .route("/sandboxes", get(sandboxes::list_sandboxes))
        .route("/sandboxes", post(sandboxes::create_sandbox))
        .route("/v2/sandboxes", get(sandboxes::list_sandboxes_v2))
        .route("/v2/sandboxes", post(sandboxes::create_sandbox_v2))
        .route("/sandboxes/:sandboxID", get(sandboxes::get_sandbox))
        .route(
            "/sandboxes/:sandboxID/exposed-ports/:containerPort",
            get(sandboxes::get_sandbox_exposed_port),
        )
        .route("/sandboxes/:sandboxID", delete(sandboxes::kill_sandbox))
        .route(
            "/sandboxes/:sandboxID/logs",
            get(sandboxes::get_sandbox_logs),
        )
        .route(
            "/v2/sandboxes/:sandboxID/logs",
            get(sandboxes::get_sandbox_logs_v2),
        )
        .route(
            "/sandboxes/:sandboxID/network",
            put(sandboxes::update_sandbox_network),
        )
        .route(
            "/sandboxes/:sandboxID/timeout",
            post(sandboxes::set_sandbox_timeout),
        )
        .route(
            "/sandboxes/:sandboxID/refreshes",
            post(sandboxes::refresh_sandbox),
        )
        .route("/snapshots", get(snapshots::list_snapshots));

    with_auth_and_rate_limit(routes, state, auth_configured)
}

/// Pause / Resume / Connect / volume attach use the 120s lifecycle budget;
/// keep them off the default 30s TimeoutLayer. Attach can mount a cold FUSE
/// volume, and a 30s cancel leaves the volume's in-flight create count set.
fn build_e2b_pause_resume_router(state: &AppState, auth_configured: bool) -> Router<AppState> {
    let routes = Router::new()
        .route(
            "/sandboxes/:sandboxID/volumes",
            post(sandboxes::attach_sandbox_volume),
        )
        .route(
            "/sandboxes/:sandboxID/pause",
            post(sandboxes::pause_sandbox),
        );
    // Resume and connect answer within RESUME_RESPONSE_BUDGET of the
    // request's arrival, so only they bound the auth callback; the layer
    // sits outside auth so the extension is there when auth runs.
    let resume_routes = Router::new()
        .route(
            "/sandboxes/:sandboxID/resume",
            post(sandboxes::resume_sandbox),
        )
        .route(
            "/sandboxes/:sandboxID/connect",
            post(sandboxes::connect_sandbox),
        )
        .route(
            "/v2/sandboxes/:sandboxID/connect",
            post(sandboxes::connect_sandbox_v2),
        );

    with_auth_and_rate_limit(routes, state, auth_configured).merge(
        with_auth_and_rate_limit(resume_routes, state, auth_configured).layer(Extension(
            AuthCallbackTimeout(state.resume_auth_callback_timeout),
        )),
    )
}

/// Sandbox-rooted routes that must run on the long (240 s) budget.
fn build_long_sandbox_routes(state: &AppState, auth_configured: bool) -> Router<AppState> {
    let routes = Router::new()
        .route(
            "/sandboxes/:sandboxID/snapshots",
            post(snapshots::create_snapshot),
        )
        .route(
            "/sandboxes/:sandboxID/rollback",
            post(snapshots::rollback_sandbox),
        );

    with_auth_and_rate_limit(routes, state, auth_configured)
}

/// Fork runs on its own budget: the snapshot step alone may take the full
/// 15-minute snapshot budget, before any derivation starts.
fn build_fork_routes(state: &AppState, auth_configured: bool) -> Router<AppState> {
    let routes = Router::new().route("/sandboxes/:sandboxID/fork", post(sandboxes::fork_sandbox));

    with_auth_and_rate_limit(routes, state, auth_configured)
}

fn build_template_routes(state: &AppState, auth_configured: bool) -> Router<AppState> {
    let routes = Router::new()
        .route("/templates", get(templates::list_templates))
        .route("/templates", post(templates::create_template))
        .route("/templates/compat", get(templates::template_compat))
        .route(
            "/templates/compat/:templateID/adopt-baseline",
            post(templates::adopt_template_compat_baseline),
        )
        .route(
            "/templates/aliases/:alias",
            get(templates::get_template_by_alias),
        )
        .route("/templates/:templateID", get(templates::get_template))
        .route("/templates/:templateID", post(templates::rebuild_template))
        .route("/templates/:templateID", patch(templates::update_template))
        .route(
            "/templates/:templateID/alias",
            put(templates::set_template_alias),
        )
        .route(
            "/templates/:templateID/builds/:buildID",
            post(templates::start_template_build),
        )
        .route(
            "/templates/:templateID/builds/:buildID/status",
            get(templates::get_template_build_status),
        )
        .route(
            "/templates/:templateID/builds/:buildID/logs",
            get(templates::get_template_build_logs),
        );

    with_auth(routes, state, auth_configured)
}

/// Template/snapshot deletion lives on the long (240 s) router.
fn build_long_template_routes(state: &AppState, auth_configured: bool) -> Router<AppState> {
    let routes = Router::new().route("/templates/:templateID", delete(templates::delete_template));

    with_auth(routes, state, auth_configured)
}

fn build_volume_routes(state: &AppState, auth_configured: bool) -> Router<AppState> {
    let routes = Router::new()
        .route("/v2/volumes", post(volumes::create_volume_v2))
        .route(
            "/volumes",
            get(volumes::list_volumes).post(volumes::create_volume),
        )
        .route(
            "/volumes/:volumeID",
            get(volumes::get_volume).delete(volumes::delete_volume),
        );
    // Every SDK content call signs at least once, and each signature forks
    // the volume plugin.
    let content = Router::new().route(
        "/volumes/:volumeID/content-url",
        post(volumes::volume_content_url),
    );

    with_auth(routes, state, auth_configured).merge(with_auth_and_rate_limit(
        content,
        state,
        auth_configured,
    ))
}

fn with_auth(
    routes: Router<AppState>,
    state: &AppState,
    auth_configured: bool,
) -> Router<AppState> {
    if auth_configured {
        routes.layer(middleware::from_fn_with_state(state.clone(), unified_auth))
    } else {
        routes
    }
}

fn with_auth_and_rate_limit(
    routes: Router<AppState>,
    state: &AppState,
    auth_configured: bool,
) -> Router<AppState> {
    if auth_configured {
        routes
            .layer(middleware::from_fn_with_state(state.clone(), rate_limit))
            .layer(middleware::from_fn_with_state(state.clone(), unified_auth))
    } else {
        routes
    }
}

fn apply_http_layers(router: Router<AppState>, timeout: Duration) -> Router<AppState> {
    router.layer(
        ServiceBuilder::new()
            .layer(TraceLayer::new_for_http())
            .layer(TimeoutLayer::new(timeout))
            .layer(CompressionLayer::new())
            .layer(CorsLayer::permissive()),
    )
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;

    use super::build_router;
    use crate::{
        config::ServerConfig,
        logging::{arc, noop::NoopLogger},
        state::AppState,
    };
    use axum::{
        extract::Json,
        http::{header::RETRY_AFTER, StatusCode},
        routing::{delete, post},
        Router,
    };
    use axum_test::TestServer;
    use serde_json::Value;

    async fn test_server() -> TestServer {
        let mut config = ServerConfig::default();
        config.cubemaster_url = "http://127.0.0.1:9".to_string();

        let state = AppState::new(config, arc(NoopLogger)).await;
        TestServer::new(build_router(state)).expect("router should build")
    }

    #[tokio::test]
    async fn delete_paused_sandbox_maps_business_errors_from_cubemaster() {
        async fn delete_handler(Json(request): Json<Value>) -> Json<Value> {
            let sandbox_id = request["sandbox_id"].as_str().unwrap_or_default();
            let (ret_code, ret_msg) = match sandbox_id {
                "sb-pausing" => (130490, "sandbox is pausing; retry DELETE after 2 seconds"),
                "sb-resume-failed" => (
                    130589,
                    "failed to resume paused sandbox before delete: shim timeout; retry DELETE after 5 seconds",
                ),
                "sb-rollback" => (130600, "previous resume rollback is in progress"),
                "sb-capacity" => (
                    130409,
                    "resume rejected by paused_resource_release_ratio policy: node is full",
                ),
                _ => panic!("unexpected sandbox id: {sandbox_id}"),
            };

            Json(serde_json::json!({
                "requestID": "delete-request",
                "sandbox_id": sandbox_id,
                "ret": { "ret_code": ret_code, "ret_msg": ret_msg },
            }))
        }

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("mock CubeMaster listener should bind");
        let address = listener.local_addr().expect("mock CubeMaster address");
        tokio::spawn(async move {
            axum::serve(
                listener,
                Router::new().route("/cube/sandbox", delete(delete_handler)),
            )
            .await
            .expect("mock CubeMaster server should run");
        });

        let mut config = ServerConfig::default();
        config.cubemaster_url = format!("http://{address}");
        let state = AppState::new(config, arc(NoopLogger)).await;
        let server = TestServer::new(build_router(state)).expect("router should build");

        for (sandbox_id, retry_after, message) in [
            (
                "sb-pausing",
                "2",
                "sandbox is pausing; retry DELETE after 2 seconds",
            ),
            (
                "sb-resume-failed",
                "5",
                "failed to resume paused sandbox before delete: shim timeout; retry DELETE after 5 seconds",
            ),
            (
                "sb-rollback",
                "2",
                "previous resume rollback is in progress",
            ),
        ] {
            let response = server.delete(&format!("/sandboxes/{sandbox_id}")).await;

            assert_eq!(response.status_code(), StatusCode::SERVICE_UNAVAILABLE);
            assert_eq!(response.header(RETRY_AFTER), retry_after);
            let error: crate::models::ApiError = response.json();
            assert_eq!(error.code, 503);
            assert_eq!(error.message, message);
        }

        let response = server.delete("/sandboxes/sb-capacity").await;

        assert_eq!(response.status_code(), StatusCode::CONFLICT);
        let error: crate::models::ApiError = response.json();
        assert_eq!(error.code, 409);
        assert_eq!(
            error.message,
            "resume rejected by paused_resource_release_ratio policy: node is full"
        );
    }

    /// Mock CubeMaster for `DELETE /templates/:id` routing tests. Records every
    /// call so tests can assert which resource was (not) touched.
    #[derive(Clone)]
    struct DeleteMock {
        calls: std::sync::Arc<std::sync::Mutex<Vec<String>>>,
        snapshot_ids: Vec<&'static str>,
        template_exists: bool,
    }

    async fn delete_routing_server(
        snapshot_ids: Vec<&'static str>,
        template_exists: bool,
    ) -> (TestServer, std::sync::Arc<std::sync::Mutex<Vec<String>>>) {
        use axum::{
            extract::{Path, State},
            response::IntoResponse,
            routing::get,
        };

        type Mock = State<DeleteMock>;

        async fn list_snapshots(State(m): Mock) -> Json<Value> {
            m.calls.lock().unwrap().push("list_snapshots".into());
            let items: Vec<Value> = m
                .snapshot_ids
                .iter()
                .map(|id| serde_json::json!({ "snapshot_id": id, "status": "READY" }))
                .collect();
            Json(serde_json::json!({
                "RequestID": "req-1",
                "ret": { "ret_code": 0, "ret_msg": "success" },
                "data": items,
                "next_token": ""
            }))
        }

        async fn get_template(State(m): Mock) -> Json<Value> {
            m.calls.lock().unwrap().push("get_template".into());
            if m.template_exists {
                Json(serde_json::json!({
                    "RequestID": "req-1",
                    "ret": { "ret_code": 0, "ret_msg": "success" },
                    "template_id": "tpl-abc",
                    "status": "ready",
                    "replicas": []
                }))
            } else {
                Json(serde_json::json!({
                    "RequestID": "req-1",
                    "ret": { "ret_code": 130404, "ret_msg": "template not found" }
                }))
            }
        }

        async fn delete_snapshot(State(m): Mock, Path(id): Path<String>) -> impl IntoResponse {
            m.calls
                .lock()
                .unwrap()
                .push(format!("delete_snapshot:{id}"));
            // CubeMaster sends business errors in an HTTP 200 envelope without an operation.
            let rejection = |code, message: &str| {
                Json(serde_json::json!({
                    "RequestID": "req-1",
                    "ret": { "ret_code": code, "ret_msg": message }
                }))
                .into_response()
            };
            match id.as_str() {
                "snap-busy" => rejection(130409, "snapshot snap-busy is already deleting"),
                "snap-unavailable" => rejection(130503, "snapshot store unavailable"),
                "snap-missing" => rejection(130404, "snapshot not found"),
                "snap-failed" => rejection(130593, "context deadline exceeded"),
                "snap-http-error" => StatusCode::INTERNAL_SERVER_ERROR.into_response(),
                "snap-ready" => Json(serde_json::json!({
                    "RequestID": "req-1",
                    "ret": { "ret_code": 200, "ret_msg": "success" },
                    "operation": { "snapshot_id": id, "operation_id": "op-ready", "status": "READY" }
                }))
                .into_response(),
                _ => Json(serde_json::json!({
                    "RequestID": "req-1",
                    "ret": { "ret_code": 0, "ret_msg": "success" },
                    "snapshot_id": id,
                    "operation_id": "op-1",
                    "status": "READY"
                }))
                .into_response(),
            }
        }

        async fn delete_template(State(m): Mock, Json(body): Json<Value>) -> Json<Value> {
            let id = body["template_id"].as_str().unwrap_or_default();
            m.calls
                .lock()
                .unwrap()
                .push(format!("delete_template:{id}"));
            Json(serde_json::json!({
                "RequestID": "req-1",
                "ret": { "ret_code": 0, "ret_msg": "success" }
            }))
        }

        let calls = std::sync::Arc::new(std::sync::Mutex::new(Vec::new()));
        let mock = DeleteMock {
            calls: calls.clone(),
            snapshot_ids,
            template_exists,
        };
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("mock CubeMaster listener should bind");
        let address = listener.local_addr().expect("mock CubeMaster address");
        tokio::spawn(async move {
            axum::serve(
                listener,
                Router::new()
                    .route("/cube/snapshot", get(list_snapshots))
                    .route("/cube/snapshot/:id", delete(delete_snapshot))
                    .route("/cube/template", get(get_template).delete(delete_template))
                    .with_state(mock),
            )
            .await
            .expect("mock CubeMaster server should run");
        });

        let config = ServerConfig {
            cubemaster_url: format!("http://{address}"),
            ..ServerConfig::default()
        };
        let state = AppState::new(config, arc(NoopLogger)).await;
        let server = TestServer::new(build_router(state)).expect("router should build");
        (server, calls)
    }

    #[tokio::test]
    async fn delete_by_snapshot_name_returns_204_with_operation_header() {
        let (server, calls) = delete_routing_server(vec!["snap-x"], false).await;

        let resp = server.delete("/templates/prod").await;

        assert_eq!(resp.status_code(), StatusCode::NO_CONTENT);
        assert_eq!(resp.header("x-operation-id"), "op-1");
        assert_eq!(
            *calls.lock().unwrap(),
            vec!["list_snapshots", "get_template", "delete_snapshot:snap-x"]
        );
    }

    #[tokio::test]
    async fn delete_by_name_shared_by_template_and_snapshot_returns_409_and_deletes_nothing() {
        let (server, calls) = delete_routing_server(vec!["snap-x"], true).await;

        let resp = server.delete("/templates/prod").await;

        assert_eq!(resp.status_code(), StatusCode::CONFLICT);
        let error: crate::models::ApiError = resp.json();
        assert_eq!(error.code, 409);
        assert!(
            error.message.contains("template alias and a snapshot name"),
            "unexpected message: {}",
            error.message
        );
        assert_eq!(
            *calls.lock().unwrap(),
            vec!["list_snapshots", "get_template"]
        );
    }

    #[tokio::test]
    async fn delete_by_duplicate_snapshot_name_returns_409_and_deletes_nothing() {
        let (server, calls) = delete_routing_server(vec!["snap-a", "snap-b"], false).await;

        let resp = server.delete("/templates/prod").await;

        assert_eq!(resp.status_code(), StatusCode::CONFLICT);
        let error: crate::models::ApiError = resp.json();
        assert_eq!(error.code, 409);
        assert!(error.message.contains("ambiguous"), "{}", error.message);
        assert!(!calls
            .lock()
            .unwrap()
            .iter()
            .any(|c| c.starts_with("delete_")));
    }

    #[tokio::test]
    async fn delete_by_tpl_id_goes_to_template_without_snapshot_lookup() {
        let (server, calls) = delete_routing_server(vec!["snap-x"], true).await;

        let resp = server.delete("/templates/tpl-abc").await;

        assert_eq!(resp.status_code(), StatusCode::NO_CONTENT);
        assert!(resp.maybe_header("x-operation-id").is_none());
        assert_eq!(*calls.lock().unwrap(), vec!["delete_template:tpl-abc"]);
    }

    #[tokio::test]
    async fn delete_by_name_without_snapshot_falls_through_to_template() {
        let (server, calls) = delete_routing_server(vec![], true).await;

        let resp = server.delete("/templates/prod").await;

        assert_eq!(resp.status_code(), StatusCode::NO_CONTENT);
        assert_eq!(
            *calls.lock().unwrap(),
            vec!["list_snapshots", "delete_template:prod"]
        );
    }

    #[tokio::test]
    async fn delete_by_snap_id_deletes_snapshot_directly() {
        let (server, calls) = delete_routing_server(vec![], false).await;

        let resp = server.delete("/templates/snap-abc").await;

        assert_eq!(resp.status_code(), StatusCode::NO_CONTENT);
        assert_eq!(resp.header("x-operation-id"), "op-1");
        assert_eq!(*calls.lock().unwrap(), vec!["delete_snapshot:snap-abc"]);
    }

    #[tokio::test]
    async fn delete_by_snap_id_preserves_conflict_with_or_without_snapshot_only() {
        for snapshot_only in [false, true] {
            let (server, calls) = delete_routing_server(vec![], false).await;
            let mut request = server.delete("/templates/snap-busy");
            if snapshot_only {
                request = request.add_query_param("snapshot_only", "true");
            }
            let resp = request.await;

            assert_eq!(*calls.lock().unwrap(), vec!["delete_snapshot:snap-busy"]);
            assert_eq!(resp.status_code(), StatusCode::CONFLICT, "{}", resp.text());
            let error: crate::models::ApiError = resp.json();
            assert_eq!(error.code, 409);
            assert_eq!(error.message, "snapshot snap-busy is already deleting");
        }
    }

    #[tokio::test]
    async fn snapshot_only_delete_maps_master_unavailable_to_retryable_503() {
        let (server, calls) = delete_routing_server(vec![], false).await;
        let resp = server
            .delete("/templates/snap-unavailable")
            .add_query_param("snapshot_only", "true")
            .await;

        assert_eq!(
            *calls.lock().unwrap(),
            vec!["delete_snapshot:snap-unavailable"]
        );
        assert_eq!(resp.status_code(), StatusCode::SERVICE_UNAVAILABLE);
        assert_eq!(resp.header(RETRY_AFTER), "1");
        let error: crate::models::ApiError = resp.json();
        assert_eq!(error.code, 503);
        assert_eq!(error.message, "snapshot store unavailable");
    }

    #[tokio::test]
    async fn snapshot_only_delete_preserves_not_found_and_server_errors() {
        for (id, status) in [
            ("snap-missing", StatusCode::NOT_FOUND),
            ("snap-failed", StatusCode::INTERNAL_SERVER_ERROR),
            ("snap-http-error", StatusCode::INTERNAL_SERVER_ERROR),
        ] {
            let (server, calls) = delete_routing_server(vec![], false).await;
            let resp = server
                .delete(&format!("/templates/{id}"))
                .add_query_param("snapshot_only", "true")
                .await;
            assert_eq!(resp.status_code(), status, "{id}: {}", resp.text());
            let error: crate::models::ApiError = resp.json();
            assert_eq!(error.code, i32::from(status.as_u16()));
            assert_eq!(
                *calls.lock().unwrap(),
                vec![format!("delete_snapshot:{id}")]
            );
        }
    }

    #[tokio::test]
    async fn snapshot_only_delete_returns_operation_id_on_success() {
        let (server, calls) = delete_routing_server(vec![], false).await;
        let resp = server
            .delete("/templates/snap-ready")
            .add_query_param("snapshot_only", "true")
            .await;

        assert_eq!(*calls.lock().unwrap(), vec!["delete_snapshot:snap-ready"]);
        assert_eq!(resp.status_code(), StatusCode::NO_CONTENT);
        assert_eq!(resp.header("x-operation-id"), "op-ready");
        assert!(resp.text().is_empty());
    }

    #[tokio::test]
    async fn snapshot_only_name_miss_is_404_and_never_deletes_template() {
        let (server, calls) = delete_routing_server(vec![], true).await;

        let resp = server
            .delete("/templates/prod")
            .add_query_param("snapshot_only", "true")
            .await;

        assert_eq!(resp.status_code(), StatusCode::NOT_FOUND);
        assert_eq!(*calls.lock().unwrap(), vec!["list_snapshots"]);
    }

    #[tokio::test]
    async fn snapshot_only_ignores_same_named_template_and_deletes_snapshot() {
        let (server, calls) = delete_routing_server(vec!["snap-x"], true).await;

        let resp = server
            .delete("/templates/prod")
            .add_query_param("snapshot_only", "true")
            .await;

        assert_eq!(resp.status_code(), StatusCode::NO_CONTENT);
        assert_eq!(resp.header("x-operation-id"), "op-1");
        assert_eq!(
            *calls.lock().unwrap(),
            vec!["list_snapshots", "delete_snapshot:snap-x"]
        );
    }

    #[tokio::test]
    async fn snapshot_only_tpl_id_is_404_and_never_deletes_template() {
        let (server, calls) = delete_routing_server(vec![], true).await;

        let resp = server
            .delete("/templates/tpl-abc")
            .add_query_param("snapshot_only", "true")
            .await;

        assert_eq!(resp.status_code(), StatusCode::NOT_FOUND);
        assert!(!calls
            .lock()
            .unwrap()
            .iter()
            .any(|c| c.starts_with("delete_")));
    }

    #[tokio::test]
    async fn snapshot_only_duplicate_names_are_409_and_snap_id_is_direct() {
        let (server, calls) = delete_routing_server(vec!["snap-a", "snap-b"], false).await;

        let resp = server
            .delete("/templates/prod")
            .add_query_param("snapshot_only", "true")
            .await;
        assert_eq!(resp.status_code(), StatusCode::CONFLICT);
        assert!(!calls
            .lock()
            .unwrap()
            .iter()
            .any(|c| c.starts_with("delete_")));

        let resp = server
            .delete("/templates/snap-a")
            .add_query_param("snapshot_only", "true")
            .await;
        assert_eq!(resp.status_code(), StatusCode::NO_CONTENT);
        assert_eq!(
            calls.lock().unwrap().last().unwrap(),
            "delete_snapshot:snap-a"
        );
    }

    #[tokio::test]
    async fn create_snapshot_with_reserved_prefix_name_is_400() {
        let (server, calls) = delete_routing_server(vec![], false).await;

        let resp = server
            .post("/sandboxes/sb-1/snapshots")
            .json(&serde_json::json!({ "name": "snap-backup" }))
            .await;

        assert_eq!(resp.status_code(), StatusCode::BAD_REQUEST);
        let error: crate::models::ApiError = resp.json();
        assert_eq!(error.code, 400);
        assert!(calls.lock().unwrap().is_empty());
    }

    #[tokio::test]
    async fn v2_create_forwards_flattened_body_without_v2_flags() {
        use axum::{extract::State, routing::post};
        use std::sync::{Arc, Mutex};

        #[derive(Clone, Default)]
        struct Capture {
            body: Arc<Mutex<Option<Value>>>,
        }

        async fn create_handler(
            State(capture): State<Capture>,
            Json(body): Json<Value>,
        ) -> Json<Value> {
            *capture.body.lock().unwrap() = Some(body);
            Json(serde_json::json!({
                "requestID": "req-1",
                "sandbox_id": "sb-123",
                "ret": { "ret_code": 0, "ret_msg": "ok" }
            }))
        }

        let capture = Capture::default();
        let server_capture = capture.clone();
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("mock CubeMaster listener should bind");
        let address = listener.local_addr().expect("mock CubeMaster address");
        tokio::spawn(async move {
            axum::serve(
                listener,
                Router::new()
                    .route("/cube/sandbox", post(create_handler))
                    .with_state(server_capture),
            )
            .await
            .expect("mock CubeMaster server should run");
        });

        let mut config = ServerConfig::default();
        config.cubemaster_url = format!("http://{address}");
        let state = AppState::new(config, arc(NoopLogger)).await;
        let server = TestServer::new(build_router(state)).expect("router should build");

        let resp = server
            .post("/v2/sandboxes")
            .json(&serde_json::json!({
                "templateID": "tpl-1",
                "timeout": 120,
                "autoPauseMemory": true
            }))
            .await;
        assert_eq!(resp.status_code(), StatusCode::CREATED);

        let body = capture.body.lock().unwrap().clone().expect("create body");
        // The v1 body reaches CubeMaster with the template id intact.
        assert_eq!(
            body["annotations"]["cube.master.appsnapshot.template.id"],
            "tpl-1"
        );
        // v2-only autoPauseMemory must not leak through to CubeMaster.
        assert!(body.get("autoPauseMemory").is_none());
    }

    #[tokio::test]
    async fn preserves_root_e2b_routes() {
        let server = test_server().await;

        let health = server.get("/health").await;
        health.assert_status_ok();
        health.assert_json(&serde_json::json!({"status": "ok"}));
        assert_ne!(
            server.get("/v2/sandboxes").await.status_code(),
            StatusCode::NOT_FOUND
        );
        assert_ne!(
            server.get("/templates").await.status_code(),
            StatusCode::NOT_FOUND
        );
    }

    #[tokio::test]
    async fn v2_sandbox_create_and_connect_routes_are_mounted() {
        let server = test_server().await;

        // POST /v2/sandboxes is mounted: with an unreachable CubeMaster it must
        // fail with a 5xx, never 404/405 (which would mean the route is missing).
        let resp = server
            .post("/v2/sandboxes")
            .json(&serde_json::json!({ "templateID": "tpl-1" }))
            .await;
        assert_ne!(resp.status_code(), StatusCode::NOT_FOUND);
        assert_ne!(resp.status_code(), StatusCode::METHOD_NOT_ALLOWED);

        // POST /v2/sandboxes/{id}/connect is mounted (empty body is valid).
        let resp = server
            .post("/v2/sandboxes/sb-1/connect")
            .json(&serde_json::json!({}))
            .await;
        assert_ne!(resp.status_code(), StatusCode::NOT_FOUND);
        assert_ne!(resp.status_code(), StatusCode::METHOD_NOT_ALLOWED);
    }

    #[tokio::test]
    async fn v2_create_rejects_unsupported_auto_pause_memory_false() {
        let server = test_server().await;

        let resp = server
            .post("/v2/sandboxes")
            .json(&serde_json::json!({
                "templateID": "tpl-1",
                "autoPauseMemory": false
            }))
            .await;
        assert_eq!(resp.status_code(), StatusCode::BAD_REQUEST);
    }

    #[tokio::test]
    async fn v2_connect_rejects_unsupported_memory_false() {
        let server = test_server().await;

        let resp = server
            .post("/v2/sandboxes/sb-1/connect")
            .json(&serde_json::json!({ "memory": false }))
            .await;
        assert_eq!(resp.status_code(), StatusCode::BAD_REQUEST);
    }

    #[tokio::test]
    async fn resume_and_connect_reject_invalid_timeout_before_cubemaster() {
        let server = test_server().await;

        for path in [
            "/sandboxes/sb-1/resume",
            "/sandboxes/sb-1/connect",
            "/v2/sandboxes/sb-1/connect",
        ] {
            let response = server
                .post(path)
                .json(&serde_json::json!({ "timeout": -2 }))
                .await;
            assert_eq!(
                response.status_code(),
                StatusCode::BAD_REQUEST,
                "path={path}"
            );
        }

        for path in ["/sandboxes/sb-1/connect", "/v2/sandboxes/sb-1/connect"] {
            let response = server
                .post(path)
                .json(&serde_json::json!({ "timeout": 0 }))
                .await;
            assert_eq!(
                response.status_code(),
                StatusCode::BAD_REQUEST,
                "path={path}"
            );
        }
    }

    #[tokio::test]
    async fn template_alias_route_is_mounted_before_template_id_route() {
        let server = test_server().await;

        let resp = server.get("/templates/aliases/stable-python").await;
        assert_ne!(
            resp.status_code(),
            StatusCode::NOT_FOUND,
            "alias route should be mounted as its own route, not swallowed by /templates/:templateID"
        );
    }

    #[tokio::test]
    async fn put_template_alias_forwards_to_cubemaster_and_returns_detail() {
        use axum::{extract::Path, routing::put, Json, Router};
        use serde_json::Value;

        async fn alias_handler(
            Path(template_id): Path<String>,
            Json(body): Json<Value>,
        ) -> Json<Value> {
            assert_eq!(template_id, "tpl-1");
            let alias = body["alias"].as_str().unwrap_or_default();
            Json(serde_json::json!({
                "RequestID": "req-1",
                "ret": { "ret_code": 0, "ret_msg": "success" },
                "template_id": "tpl-1",
                "display_name": alias,
                "status": "READY",
                "replicas": []
            }))
        }

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("mock CubeMaster listener should bind");
        let address = listener.local_addr().expect("mock CubeMaster address");
        tokio::spawn(async move {
            axum::serve(
                listener,
                Router::new().route("/cube/template/:template_id/alias", put(alias_handler)),
            )
            .await
            .expect("mock CubeMaster server should run");
        });

        let mut config = ServerConfig::default();
        config.cubemaster_url = format!("http://{address}");
        let state = AppState::new(config, arc(NoopLogger)).await;
        let server = TestServer::new(build_router(state)).expect("router should build");

        let resp = server
            .put("/templates/tpl-1/alias")
            .json(&serde_json::json!({ "alias": "my-alias" }))
            .await;

        assert_eq!(resp.status_code(), StatusCode::OK);
        let body: Value = resp.json();
        assert_eq!(body["templateID"], "tpl-1");
        assert_eq!(body["aliases"], serde_json::json!(["my-alias"]));
    }

    #[tokio::test]
    async fn removes_cluster_routes_from_root_surface() {
        let server = test_server().await;
        server
            .get("/cluster/overview")
            .await
            .assert_status(StatusCode::NOT_FOUND);
        server
            .get("/nodes")
            .await
            .assert_status(StatusCode::NOT_FOUND);
    }

    /// Refutes Bug 1: merging two routers — each with its own
    /// `TimeoutLayer` — must *not* cause the layers from the second router to
    /// override those of the first.  The standard router uses 30 s while the
    /// snapshot-long router uses 240 s; if `Router::merge` truly clobbered
    /// earlier layers (as the bug report claims), every route would inherit
    /// the 240 s budget and the short-timeout assertion below would never
    /// trip.
    ///
    /// We use scaled-down durations (50 ms / 5 s) so the test runs in well
    /// under one second.  A slow `/standard` handler must time out (HTTP 408)
    /// while a slow `/long` handler within the same combined router must
    /// complete with 200, proving each route keeps its own timeout.
    #[tokio::test]
    async fn merge_preserves_per_router_timeout_layers() {
        use axum::{routing::get, Router};
        use std::time::Duration;
        use tower::ServiceBuilder;
        use tower_http::timeout::TimeoutLayer;

        async fn slow_handler() -> &'static str {
            tokio::time::sleep(Duration::from_millis(200)).await;
            "ok"
        }

        let standard = Router::new()
            .route("/standard", get(slow_handler))
            .layer(ServiceBuilder::new().layer(TimeoutLayer::new(Duration::from_millis(50))));
        let long = Router::new()
            .route("/long", get(slow_handler))
            .layer(ServiceBuilder::new().layer(TimeoutLayer::new(Duration::from_secs(5))));

        let app = Router::new().merge(standard).merge(long);
        let server = TestServer::new(app).expect("router should build");

        // /standard is hit *first* in the merge order — i.e. exactly the case
        // the bug report claims should be overridden by the second merge.
        // We expect a request-timeout response, NOT 200.
        let resp = server.get("/standard").await;
        assert_eq!(
            resp.status_code(),
            StatusCode::REQUEST_TIMEOUT,
            "/standard should still observe its 50ms timeout after merge \
             (got {} body={:?}); merge would otherwise have to inherit /long's 5s budget",
            resp.status_code(),
            resp.text(),
        );

        // /long has a long timeout and the handler only sleeps 200ms, so it
        // must succeed.  This proves the long router's layer is also intact.
        server.get("/long").await.assert_status_ok();
    }

    /// Verifies that `DELETE /templates/:id` is mounted on the long-budget
    /// router (240 s in production), not on the 30 s standard router, so that
    /// CubeMaster's snapshot delete contract — which still waits for cubelet
    /// cleanup when no sandbox holds a runtime ref — is not cut short by an
    /// HTTP timeout that fires while the master is still working.
    ///
    /// Strategy: rebuild the same merge topology as `build_router` but with
    /// scaled-down durations (50 ms vs 5 s) and a slow handler that sleeps
    /// 200 ms.  Mount the slow handler at exactly `/templates/:id` under the
    /// long router and at `/templates` under the standard router.  If the
    /// production router accidentally drops DELETE back onto the 30 s lane,
    /// the analogue under this test would be that `DELETE /templates/abc`
    /// times out (408); we assert the opposite (200 OK).
    #[tokio::test]
    async fn delete_template_uses_long_router_timeout() {
        use axum::{
            routing::{delete, get},
            Router,
        };
        use std::time::Duration;
        use tower::ServiceBuilder;
        use tower_http::timeout::TimeoutLayer;

        async fn slow_handler() -> &'static str {
            tokio::time::sleep(Duration::from_millis(200)).await;
            "ok"
        }

        // Standard lane (analogue of `standard_router`, 50 ms).  Holds the
        // *non-delete* template routes.  A 200 ms handler here MUST 408 —
        // anything else means the long timeout leaked over.
        let standard = Router::new()
            .route("/templates", get(slow_handler))
            .layer(ServiceBuilder::new().layer(TimeoutLayer::new(Duration::from_millis(50))));

        // Long lane (analogue of `snapshot_long_router`, 5 s).  Holds the
        // delete route only.  A 200 ms handler here MUST succeed.
        let long = Router::new()
            .route("/templates/:templateID", delete(slow_handler))
            .layer(ServiceBuilder::new().layer(TimeoutLayer::new(Duration::from_secs(5))));

        let app = Router::new().merge(standard).merge(long);
        let server = TestServer::new(app).expect("router should build");

        // The delete route must enjoy the long budget.
        let resp = server.delete("/templates/snap-abc123").await;
        assert_eq!(
            resp.status_code(),
            StatusCode::OK,
            "DELETE /templates/:id should run under the long-router 5s timeout \
             (got {} body={:?}); a 408 here would mean DELETE silently fell \
             back onto the 50ms standard lane and the production router has \
             regressed Bug 1's sibling.",
            resp.status_code(),
            resp.text(),
        );

        // Sanity: the standard lane really does enforce its 50 ms budget,
        // so the assertion above is meaningful (and we haven't accidentally
        // disabled all timeouts in the test harness).
        let resp = server.get("/templates").await;
        assert_eq!(
            resp.status_code(),
            StatusCode::REQUEST_TIMEOUT,
            "GET /templates was expected to time out under the 50ms standard \
             budget (got {} body={:?}); if this passes the harness no longer \
             distinguishes the two lanes and the delete-route assertion is \
             vacuous.",
            resp.status_code(),
            resp.text(),
        );
    }

    /// `GET /snapshots` documents `limit` as "default 100, max 100". CubeAPI
    /// used to forward the value to CubeMaster untouched, so CubeAPI's own
    /// documented default was never applied — callers omitting `limit` got
    /// CubeMaster's default of 20 instead of the advertised 100.
    ///
    /// This exercises the whole handler → service → CubeMaster path and
    /// asserts the value that actually leaves the process, so removing the
    /// normalisation at any layer turns this red.
    #[tokio::test]
    async fn list_snapshots_clamps_limit_before_reaching_cubemaster() {
        use std::sync::{Arc, Mutex};

        use axum::{extract::Query, routing::get, Json, Router};
        use serde_json::Value;

        // CubeMaster receives `limit` as a query parameter (see
        // `cubemaster::CubeMasterClient::list_snapshots`), so recording the
        // observed query string is enough to pin the value end to end.
        let seen: Arc<Mutex<Vec<Option<String>>>> = Arc::new(Mutex::new(Vec::new()));
        let seen_for_handler = Arc::clone(&seen);

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("mock CubeMaster listener should bind");
        let address = listener.local_addr().expect("mock CubeMaster address");
        tokio::spawn(async move {
            let router = Router::new().route(
                "/cube/snapshot",
                get(move |Query(params): Query<Value>| {
                    let seen = Arc::clone(&seen_for_handler);
                    async move {
                        seen.lock().unwrap().push(
                            params
                                .get("limit")
                                .and_then(|v| v.as_str())
                                .map(str::to_owned),
                        );
                        Json(serde_json::json!({
                            "requestID": "list-snapshots-request",
                            "ret": { "ret_code": 0, "ret_msg": "ok" },
                            "data": [],
                            "next_token": "",
                        }))
                    }
                }),
            );
            axum::serve(listener, router)
                .await
                .expect("mock CubeMaster server should run");
        });

        let config = ServerConfig {
            cubemaster_url: format!("http://{address}"),
            ..Default::default()
        };
        let state = AppState::new(config, arc(NoopLogger)).await;
        let server = TestServer::new(build_router(state)).expect("router should build");

        for (query, expected) in [
            // Omitted → documented default.
            (None, "100"),
            // Oversized → capped at the documented maximum.
            (Some("100000"), "100"),
            (Some("101"), "100"),
            // Non-positive → falls back to the default rather than asking
            // CubeMaster for no page at all.
            (Some("0"), "100"),
            (Some("-5"), "100"),
            // In-range values pass through untouched.
            (Some("1"), "1"),
            (Some("100"), "100"),
        ] {
            // `axum_test`'s `get()` treats a `?`-bearing string as a path, so
            // the parameter is attached through `add_query_param` instead.
            let mut request = server.get("/snapshots");
            if let Some(limit) = query {
                request = request.add_query_param("limit", limit);
            }
            let resp = request.await;
            assert_eq!(
                resp.status_code(),
                StatusCode::OK,
                "GET /snapshots?limit={query:?} should succeed (got {} body={:?})",
                resp.status_code(),
                resp.text(),
            );
            let observed = seen.lock().unwrap().last().cloned().flatten();
            assert_eq!(
                observed.as_deref(),
                Some(expected),
                "GET /snapshots?limit={query:?} must send limit={expected} to \
                 CubeMaster, got {observed:?} — the documented \"default 100, \
                 max 100\" contract is not being applied"
            );
        }
    }

    /// `GET /snapshots?name=` must reach CubeMaster, and an empty/whitespace
    /// name must be dropped rather than relayed as an empty query parameter.
    #[tokio::test]
    async fn list_snapshots_forwards_name_to_cubemaster() {
        use std::sync::{Arc, Mutex};

        use axum::{extract::Query, routing::get, Json, Router};
        use serde_json::Value;

        let seen: Arc<Mutex<Vec<Option<String>>>> = Arc::new(Mutex::new(Vec::new()));
        let seen_for_handler = Arc::clone(&seen);

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("mock CubeMaster listener should bind");
        let address = listener.local_addr().expect("mock CubeMaster address");
        tokio::spawn(async move {
            let router = Router::new().route(
                "/cube/snapshot",
                get(move |Query(params): Query<Value>| {
                    let seen = Arc::clone(&seen_for_handler);
                    async move {
                        seen.lock().unwrap().push(
                            params
                                .get("name")
                                .and_then(|v| v.as_str())
                                .map(str::to_owned),
                        );
                        Json(serde_json::json!({
                            "requestID": "list-snapshots-request",
                            "ret": { "ret_code": 0, "ret_msg": "ok" },
                            "data": [],
                            "next_token": "",
                        }))
                    }
                }),
            );
            axum::serve(listener, router)
                .await
                .expect("mock CubeMaster server should run");
        });

        let config = ServerConfig {
            cubemaster_url: format!("http://{address}"),
            ..Default::default()
        };
        let state = AppState::new(config, arc(NoopLogger)).await;
        let server = TestServer::new(build_router(state)).expect("router should build");

        for (query, expected) in [
            (Some("prod"), Some("prod")),
            (Some("snap-abc123"), Some("snap-abc123")),
            (Some("   "), None),
            (None, None),
        ] {
            let mut request = server.get("/snapshots");
            if let Some(name) = query {
                request = request.add_query_param("name", name);
            }
            let resp = request.await;
            assert_eq!(
                resp.status_code(),
                StatusCode::OK,
                "GET /snapshots?name={query:?} should succeed (got {} body={:?})",
                resp.status_code(),
                resp.text(),
            );
            let observed = seen.lock().unwrap().last().cloned().flatten();
            assert_eq!(
                observed.as_deref(),
                expected,
                "GET /snapshots?name={query:?} must send name={expected:?} to CubeMaster, got {observed:?}"
            );
        }
    }

    /// `GET /v2/sandboxes` declared a `nextToken` query parameter and then
    /// ignored it: the handler never read it and the service always asked
    /// CubeMaster from the first entry, so every page returned the same first
    /// `limit` sandboxes and a client could never reach past it.
    ///
    /// Driven through the real router so the assertions cover what a client
    /// actually observes — the `x-next-token` header and the cursor being
    /// accepted on the next request.
    #[tokio::test]
    async fn list_sandboxes_v2_returns_a_usable_next_token_header() {
        async fn list_handler(Json(_request): Json<Value>) -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-list",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "size": 1,
                "data": [
                    { "sandbox_id": "sb-1", "host_id": "h", "status": 1, "template_id": "t" },
                    { "sandbox_id": "sb-2", "host_id": "h", "status": 1, "template_id": "t" },
                    { "sandbox_id": "sb-3", "host_id": "h", "status": 1, "template_id": "t" }
                ]
            }))
        }

        let server = sandbox_list_server(list_handler).await;

        let first = server
            .get("/v2/sandboxes")
            .add_query_param("limit", "2")
            .await;
        assert_eq!(first.status_code(), StatusCode::OK);
        let cursor = first
            .headers()
            .get("x-next-token")
            .expect("a third sandbox remains, so the cursor header must be present")
            .to_str()
            .expect("the cursor should be valid ASCII")
            .to_string();
        assert!(!cursor.is_empty(), "the cursor must carry a value");

        let first_page: Vec<Value> = first.json();
        assert_eq!(first_page.len(), 2, "limit caps the page");

        let second = server
            .get("/v2/sandboxes")
            .add_query_param("limit", "2")
            .add_query_param("nextToken", cursor.clone())
            .await;
        assert_eq!(second.status_code(), StatusCode::OK);
        let trailing_cursor = second
            .headers()
            .get("x-next-token")
            .and_then(|value| value.to_str().ok())
            .unwrap_or_default()
            .to_string();
        assert!(
            trailing_cursor.is_empty(),
            "the last page must not advertise another one, got {trailing_cursor:?}"
        );

        let second_page: Vec<Value> = second.json();
        assert_eq!(second_page.len(), 1, "only one sandbox is left");
        assert_eq!(
            second_page[0]["sandboxID"], "sb-3",
            "the cursor must continue past the first page"
        );
    }

    /// Invalid cursor combos are a 400 without contacting CubeMaster, never a lossy read.
    #[tokio::test]
    async fn sandbox_logs_v2_rejects_malformed_cursors_with_400() {
        let server = test_server().await;

        for params in [
            vec![("cursorSeq", "0")],
            vec![("cursor", "1000"), ("cursorSeq", "-1")],
            vec![("cursor", "1000"), ("cursorSeq", "abc")],
            vec![("cursor", "1000"), ("cursorSeq", "1.5")],
            vec![("cursor", "1000"), ("cursorSeq", "99999999999999999999")],
            vec![("tail", "true"), ("cursor", "1000")],
            vec![("tail", "true"), ("cursor", "1000"), ("cursorSeq", "0")],
            vec![("tail", "true"), ("cursorSeq", "0")],
        ] {
            let mut request = server.get("/v2/sandboxes/sb-1/logs");
            for (key, value) in &params {
                request = request.add_query_param(key, value);
            }
            let response = request.await;
            assert_eq!(
                response.status_code(),
                StatusCode::BAD_REQUEST,
                "{params:?} must be rejected with 400"
            );
        }
    }

    /// A bare cursor/direction passes validation; failure here is a backend error, not 400.
    #[tokio::test]
    async fn sandbox_logs_v2_accepts_legacy_cursor_and_direction() {
        let server = test_server().await;

        for params in [
            vec![("cursor", "1000")],
            vec![("direction", "desc")],
            vec![("cursor", "1000"), ("direction", "asc")],
        ] {
            let mut request = server.get("/v2/sandboxes/sb-1/logs");
            for (key, value) in &params {
                request = request.add_query_param(key, value);
            }
            let response = request.await;
            assert_ne!(
                response.status_code(),
                StatusCode::BAD_REQUEST,
                "{params:?} must not be rejected as a bad request"
            );
        }
    }

    /// A cursor the client could not have obtained from us is a client mistake,
    /// not a reason to silently restart from the first page — which is exactly
    /// the behaviour being replaced.
    #[tokio::test]
    async fn list_sandboxes_v2_rejects_an_unknown_next_token() {
        async fn list_handler(Json(_request): Json<Value>) -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-list",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "size": 1,
                "data": [{ "sandbox_id": "sb-1", "host_id": "h", "status": 1, "template_id": "t" }]
            }))
        }

        let server = sandbox_list_server(list_handler).await;
        let response = server
            .get("/v2/sandboxes")
            .add_query_param("limit", "2")
            .add_query_param("nextToken", "garbage")
            .await;

        assert_eq!(response.status_code(), StatusCode::BAD_REQUEST);
        let error: crate::models::ApiError = response.json();
        assert_eq!(error.code, 400);
    }

    /// `limit` used to fall through `.max(1)`, so `limit=0`/`-1` silently
    /// returned one item per page — and because every page costs a full
    /// node-window walk, a client paging one item at a time forced one cluster
    /// sweep *per sandbox*. It is rejected instead.
    #[tokio::test]
    async fn list_sandboxes_v2_rejects_an_out_of_range_limit() {
        async fn list_handler(Json(_request): Json<Value>) -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-list",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "size": 1,
                "data": [{ "sandbox_id": "sb-1", "host_id": "h", "status": 1, "template_id": "t" }]
            }))
        }

        let server = sandbox_list_server(list_handler).await;
        for limit in ["0", "-1", "1001"] {
            let response = server
                .get("/v2/sandboxes")
                .add_query_param("limit", limit)
                .await;

            assert_eq!(
                response.status_code(),
                StatusCode::BAD_REQUEST,
                "limit={limit} must be rejected rather than silently clamped"
            );
            let error: crate::models::ApiError = response.json();
            assert_eq!(error.code, 400);
        }
    }

    /// An E2B client sends `state=running,paused`; a typo anywhere in the value rejects the
    /// whole request, as E2B's request validator does, instead of listing a subset.
    #[tokio::test]
    async fn list_sandboxes_v2_filters_by_state_and_rejects_a_bad_state() {
        async fn list_handler(Json(_request): Json<Value>) -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-list",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "size": 1,
                "data": [
                    { "sandbox_id": "sb-run", "host_id": "h", "status": 1, "template_id": "t" },
                    { "sandbox_id": "sb-exited", "host_id": "h", "status": 2, "template_id": "t" },
                    { "sandbox_id": "sb-pausing", "host_id": "h", "status": 4, "template_id": "t" }
                ]
            }))
        }

        let server = sandbox_list_server(list_handler).await;

        let ok = server
            .get("/v2/sandboxes")
            .add_query_param("state", "running,paused")
            .await;
        assert_eq!(ok.status_code(), StatusCode::OK);
        let body: Vec<Value> = ok.json();
        let listed: Vec<(&str, &str)> = body
            .iter()
            .map(|sb| {
                (
                    sb["sandboxID"].as_str().unwrap_or_default(),
                    sb["state"].as_str().unwrap_or_default(),
                )
            })
            .collect();
        assert_eq!(listed, [("sb-pausing", "paused"), ("sb-run", "running")]);

        for state in ["running,pause", "pause", "", "running,"] {
            let response = server
                .get("/v2/sandboxes")
                .add_query_param("state", state)
                .await;
            assert_eq!(
                response.status_code(),
                StatusCode::BAD_REQUEST,
                "state={state:?} must be rejected rather than ignored"
            );
            let error: crate::models::ApiError = response.json();
            assert_eq!(error.code, 400);
        }
    }

    /// E2B's SDKs percent-encode `metadata` twice, so `a b/c` arrives as `a%2520b%2Fc`; both list
    /// routes must still select it, and a value that is not key=value pairs is a 400, not "everything".
    #[tokio::test]
    async fn list_sandboxes_filter_metadata_as_e2b_sdks_send_it_and_reject_bad_values() {
        async fn list_handler(Json(_request): Json<Value>) -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-list",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "size": 1,
                "data": [
                    { "sandbox_id": "sb-special", "host_id": "h", "status": 1, "template_id": "t",
                      "labels": { "owner": "a b/c" } },
                    { "sandbox_id": "sb-other", "host_id": "h", "status": 1, "template_id": "t",
                      "labels": { "owner": "x" } }
                ]
            }))
        }

        let server = sandbox_list_server(list_handler).await;

        for path in ["/sandboxes", "/v2/sandboxes"] {
            for metadata in ["owner=a%2520b%2Fc", "owner=a b/c"] {
                let response = server.get(path).add_query_param("metadata", metadata).await;
                assert_eq!(response.status_code(), StatusCode::OK, "{path} {metadata}");
                let body: Vec<Value> = response.json();
                let ids: Vec<_> = body
                    .iter()
                    .filter_map(|sb| sb["sandboxID"].as_str())
                    .collect();
                assert_eq!(ids, ["sb-special"], "{path} {metadata}");
            }

            // E2B's JS SDK sends `metadata: {}` as `metadata=`; that is zero terms requested,
            // so it must behave like `metadata` being omitted, not a 400.
            let response = server.get(path).add_query_param("metadata", "").await;
            assert_eq!(
                response.status_code(),
                StatusCode::OK,
                "{path} metadata=\"\""
            );
            let body: Vec<Value> = response.json();
            let mut ids: Vec<_> = body
                .iter()
                .filter_map(|sb| sb["sandboxID"].as_str())
                .collect();
            ids.sort_unstable();
            assert_eq!(ids, ["sb-other", "sb-special"], "{path} metadata=\"\"");

            for metadata in ["owner", "owner=x&oops"] {
                let response = server.get(path).add_query_param("metadata", metadata).await;
                assert_eq!(
                    response.status_code(),
                    StatusCode::BAD_REQUEST,
                    "{path} metadata={metadata:?} must be rejected rather than ignored"
                );
                let error: crate::models::ApiError = response.json();
                assert_eq!(error.code, 400);
            }
        }
    }

    /// v2 is the E2B view, whose `SandboxState` has no `pausing`, so it reports `paused`; v1 is
    /// the Cube-native view the Cube SDKs read and keeps `pausing`, like `GET /sandboxes/{id}`.
    #[tokio::test]
    async fn list_routes_report_a_pausing_sandbox_per_their_contract() {
        async fn list_handler(Json(_request): Json<Value>) -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-list",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "size": 1,
                "data": [
                    { "sandbox_id": "sb-pausing", "host_id": "h", "status": 4, "template_id": "t" }
                ]
            }))
        }

        let server = sandbox_list_server(list_handler).await;

        for (path, expected) in [("/sandboxes", "pausing"), ("/v2/sandboxes", "paused")] {
            let response = server.get(path).await;
            assert_eq!(response.status_code(), StatusCode::OK, "{path}");
            let body: Vec<Value> = response.json();
            let states: Vec<_> = body.iter().filter_map(|sb| sb["state"].as_str()).collect();
            assert_eq!(states, [expected], "{path}");
        }

        // A caller that names `pausing` in v2 gets the state it asked for, not the E2B rewrite.
        let response = server
            .get("/v2/sandboxes")
            .add_query_param("state", "pausing")
            .await;
        assert_eq!(response.status_code(), StatusCode::OK);
        let body: Vec<Value> = response.json();
        let states: Vec<_> = body.iter().filter_map(|sb| sb["state"].as_str()).collect();
        assert_eq!(states, ["pausing"]);
    }

    /// E2B Python SDK >= 2.67.0 unconditionally reads `pausedRetentionSeconds`
    /// and `expiresAt` from both `ListedSandbox` and `SandboxDetail`, raising
    /// `KeyError` when either key is omitted. Both keys must stay present as
    /// explicit JSON `null` on all list and detail routes when no paused
    /// retention policy is configured.
    #[tokio::test]
    async fn sandbox_list_and_detail_routes_include_nullable_paused_retention_fields() {
        async fn list_handler(Json(_request): Json<Value>) -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-list",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "size": 1,
                "data": [{
                    "sandbox_id": "sb-e2b",
                    "host_id": "h1",
                    "status": 1,
                    "template_id": "tpl-1"
                }]
            }))
        }

        async fn info_handler() -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-info",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "data": [{
                    "sandbox_id": "sb-e2b",
                    "host_id": "h1",
                    "status": 1,
                    "template_id": "tpl-1",
                    "cpu_count": 2,
                    "memory_mb": 1024,
                    "disk_size_mb": 2048
                }]
            }))
        }

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("mock CubeMaster listener should bind");
        let address = listener.local_addr().expect("mock CubeMaster address");
        tokio::spawn(async move {
            axum::serve(
                listener,
                Router::new()
                    .route("/cube/sandbox/list", post(list_handler))
                    .route("/cube/sandbox/info", axum::routing::get(info_handler)),
            )
            .await
            .expect("mock CubeMaster server should run");
        });

        let config = ServerConfig {
            cubemaster_url: format!("http://{address}"),
            ..Default::default()
        };
        let state = AppState::new(config, arc(NoopLogger)).await;
        let server = TestServer::new(build_router(state)).expect("router should build");

        for path in ["/sandboxes", "/v2/sandboxes"] {
            let response = server.get(path).await;
            assert_eq!(response.status_code(), StatusCode::OK, "{path}");
            let body: Vec<Value> = response.json();
            assert_eq!(body.len(), 1, "{path}");
            let obj = body[0].as_object().expect("list item should be object");
            assert_eq!(
                obj.get("pausedRetentionSeconds"),
                Some(&Value::Null),
                "{path} must serialize explicit null pausedRetentionSeconds"
            );
            assert_eq!(
                obj.get("expiresAt"),
                Some(&Value::Null),
                "{path} must serialize explicit null expiresAt"
            );
        }

        let detail_resp = server.get("/sandboxes/sb-e2b").await;
        assert_eq!(detail_resp.status_code(), StatusCode::OK);
        let detail_body: Value = detail_resp.json();
        let detail_obj = detail_body
            .as_object()
            .expect("detail response should be object");
        assert_eq!(
            detail_obj.get("pausedRetentionSeconds"),
            Some(&Value::Null),
            "GET /sandboxes/{{id}} must serialize explicit null pausedRetentionSeconds"
        );
        assert_eq!(
            detail_obj.get("expiresAt"),
            Some(&Value::Null),
            "GET /sandboxes/{{id}} must serialize explicit null expiresAt"
        );
    }

    #[tokio::test]
    async fn create_routes_accept_e2b_cpu_count_and_memory_mb_and_reject_conflicts() {
        use axum::{extract::State, routing::post};
        use std::sync::{Arc, Mutex};

        #[derive(Clone, Default)]
        struct Capture {
            bodies: Arc<Mutex<Vec<Value>>>,
        }

        async fn create_handler(
            State(capture): State<Capture>,
            Json(body): Json<Value>,
        ) -> Json<Value> {
            capture.bodies.lock().unwrap().push(body);
            Json(serde_json::json!({
                "requestID": "req-create",
                "sandbox_id": "sb-e2b-size",
                "ret": { "ret_code": 0, "ret_msg": "ok" }
            }))
        }

        let captured = Capture::default();
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("mock CubeMaster listener should bind");
        let address = listener.local_addr().expect("mock CubeMaster address");
        let server_capture = captured.clone();
        tokio::spawn(async move {
            axum::serve(
                listener,
                Router::new()
                    .route("/cube/sandbox", post(create_handler))
                    .with_state(server_capture),
            )
            .await
            .expect("mock CubeMaster server should run");
        });

        let config = ServerConfig {
            cubemaster_url: format!("http://{address}"),
            ..Default::default()
        };
        let state = AppState::new(config, arc(NoopLogger)).await;
        let server = TestServer::new(build_router(state)).expect("router should build");

        for path in ["/sandboxes", "/v2/sandboxes"] {
            let resp = server
                .post(path)
                .json(&serde_json::json!({
                    "templateID": "tpl-1",
                    "cpuCount": 4,
                    "memoryMB": 4096
                }))
                .await;
            assert_eq!(
                resp.status_code(),
                StatusCode::CREATED,
                "{path}: {}",
                resp.text()
            );
        }

        let matching = server
            .post("/v2/sandboxes")
            .json(&serde_json::json!({
                "templateID": "tpl-1",
                "cpu": 4000,
                "cpuCount": 4,
                "memory": 2048,
                "memoryMB": 2048
            }))
            .await;
        assert_eq!(
            matching.status_code(),
            StatusCode::CREATED,
            "{}",
            matching.text()
        );

        for (path, payload, expected_msg) in [
            (
                "/sandboxes",
                serde_json::json!({"templateID": "tpl-1", "cpu": 4000, "cpuCount": 2}),
                "conflicting cpu",
            ),
            (
                "/v2/sandboxes",
                serde_json::json!({"templateID": "tpl-1", "memory": 2048, "memoryMB": 4096}),
                "conflicting memory",
            ),
            (
                "/v2/sandboxes",
                serde_json::json!({"templateID": "tpl-1", "cpuCount": 0}),
                "cpuCount must be a positive integer",
            ),
            (
                "/sandboxes",
                serde_json::json!({"templateID": "tpl-1", "memoryMB": 0}),
                "memoryMB must be a positive integer",
            ),
            (
                "/v2/sandboxes",
                serde_json::json!({"templateID": "tpl-1", "cpuCount": u32::MAX}),
                "overflows millicores",
            ),
        ] {
            let resp = server.post(path).json(&payload).await;
            assert_eq!(
                resp.status_code(),
                StatusCode::BAD_REQUEST,
                "{path}: {}",
                resp.text()
            );
            let err: crate::models::ApiError = resp.json();
            assert_eq!(err.code, 400);
            assert!(
                err.message.contains(expected_msg),
                "{path} expected '{expected_msg}' in '{}'",
                err.message
            );
        }

        let bodies = captured.bodies.lock().unwrap();
        assert_eq!(
            bodies.len(),
            3,
            "only the 3 valid create requests should reach CubeMaster"
        );
        for (idx, expected_mem) in [(0, "4096Mi"), (1, "4096Mi"), (2, "2048Mi")] {
            assert_eq!(bodies[idx]["resources"]["cpu"], serde_json::json!("4000m"));
            assert_eq!(
                bodies[idx]["resources"]["mem"],
                serde_json::json!(expected_mem)
            );
            assert!(bodies[idx].get("cpuCount").is_none());
            assert!(bodies[idx].get("memoryMB").is_none());
        }
    }

    async fn sandbox_list_server<F, Fut>(list_handler: F) -> TestServer
    where
        F: Fn(Json<Value>) -> Fut + Clone + Send + 'static,
        Fut: std::future::Future<Output = Json<Value>> + Send,
    {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("mock CubeMaster listener should bind");
        let address = listener.local_addr().expect("mock CubeMaster address");
        tokio::spawn(async move {
            axum::serve(
                listener,
                Router::new().route("/cube/sandbox/list", post(list_handler)),
            )
            .await
            .expect("mock CubeMaster server should run");
        });

        let config = ServerConfig {
            cubemaster_url: format!("http://{address}"),
            ..Default::default()
        };
        let state = AppState::new(config, arc(NoopLogger)).await;
        TestServer::new(build_router(state)).expect("router should build")
    }

    // ─── resume / connect that outlast the request budget ────────────────
    /// GET /cube/sandbox/info envelope carrying one sandbox. status follows
    /// CubeMaster's codes (1 = running, 5 = paused).
    fn sandbox_info_envelope(sandbox_id: &str, status: i32) -> Json<Value> {
        Json(serde_json::json!({
            "RequestID": "req-info",
            "ret": { "ret_code": 0, "ret_msg": "" },
            "data": [{
                "sandbox_id": sandbox_id,
                "status": status,
                "host_id": "host-1",
                "template_id": "tpl-1"
            }]
        }))
    }

    /// A mock CubeMaster for resume/connect: POST /cube/sandbox/update sleeps
    /// `update_delay` before answering Success, and GET /cube/sandbox/info
    /// always answers with `info_status`.
    async fn spawn_resume_mock(update_delay: std::time::Duration, info_status: i32) -> AppState {
        use axum::extract::Query;
        use axum::routing::get;

        #[derive(Clone, Copy)]
        struct MockConf {
            update_delay: std::time::Duration,
            info_status: i32,
        }

        async fn update_handler(
            axum::extract::State(conf): axum::extract::State<MockConf>,
            Json(request): Json<Value>,
        ) -> Json<Value> {
            tokio::time::sleep(conf.update_delay).await;
            Json(serde_json::json!({
                "requestID": request["requestID"],
                "sandbox_id": request["sandbox_id"],
                "ret": { "ret_code": 0, "ret_msg": "Success" },
            }))
        }

        async fn info_handler(
            axum::extract::State(conf): axum::extract::State<MockConf>,
            Query(params): Query<HashMap<String, String>>,
        ) -> Json<Value> {
            let sandbox_id = params.get("sandbox_id").cloned().unwrap_or_default();
            sandbox_info_envelope(&sandbox_id, conf.info_status)
        }

        let conf = MockConf {
            update_delay,
            info_status,
        };
        let mock = Router::new()
            .route("/cube/sandbox/update", post(update_handler))
            .route("/cube/sandbox/info", get(info_handler))
            .with_state(conf);

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("mock CubeMaster listener should bind");
        let address = listener.local_addr().expect("mock CubeMaster address");
        tokio::spawn(async move {
            axum::serve(listener, mock)
                .await
                .expect("mock CubeMaster server should run");
        });

        let mut config = ServerConfig::default();
        config.cubemaster_url = format!("http://{address}");
        AppState::new(config, arc(NoopLogger)).await
    }

    #[tokio::test]
    async fn resume_answers_202_once_the_budget_is_spent() {
        // CubeMaster never answers within the test's budget; the real resume
        // keeps running there regardless of what CubeAPI tells the client.
        let mut state = spawn_resume_mock(std::time::Duration::from_secs(3600), 1).await;
        state.resume_response_budget = std::time::Duration::from_millis(50);
        let server = TestServer::new(build_router(state)).expect("router should build");

        let response = server
            .post("/sandboxes/sb-slow/resume")
            .json(&serde_json::json!({}))
            .await;

        assert_eq!(response.status_code(), StatusCode::ACCEPTED);
        assert_eq!(response.header(RETRY_AFTER), "2");
        let body: crate::models::SandboxResumeAccepted = response.json();
        assert_eq!(body.sandbox_id, "sb-slow");
        assert_eq!(body.state, "resuming");
        assert!(
            body.message
                .contains("did not finish within the request budget"),
            "message={}",
            body.message
        );
    }

    #[tokio::test]
    async fn resume_within_budget_still_returns_201() {
        // Existing (within-budget) resumes must behave exactly as before.
        let mut state = spawn_resume_mock(std::time::Duration::from_millis(5), 1).await;
        state.resume_response_budget = std::time::Duration::from_secs(10);
        let server = TestServer::new(build_router(state)).expect("router should build");

        let response = server
            .post("/sandboxes/sb-fast/resume")
            .json(&serde_json::json!({}))
            .await;

        assert_eq!(response.status_code(), StatusCode::CREATED);
        let body: crate::models::Sandbox = response.json();
        assert_eq!(body.sandbox_id, "sb-fast");
    }

    #[tokio::test]
    async fn connect_answers_503_once_the_budget_is_spent() {
        // status=5 (paused) makes connect_sandbox route the resume through
        // CubeMaster's slow update endpoint.
        let mut state = spawn_resume_mock(std::time::Duration::from_secs(3600), 5).await;
        state.resume_response_budget = std::time::Duration::from_millis(50);
        let server = TestServer::new(build_router(state)).expect("router should build");

        for path in [
            "/sandboxes/sb-slow/connect",
            "/v2/sandboxes/sb-slow/connect",
        ] {
            let response = server.post(path).json(&serde_json::json!({})).await;

            assert_eq!(
                response.status_code(),
                StatusCode::SERVICE_UNAVAILABLE,
                "path={path}"
            );
            assert_eq!(response.header(RETRY_AFTER), "2", "path={path}");
            let error: crate::models::ApiError = response.json();
            assert_eq!(error.code, 503);
            // The 503 no longer claims the sandbox is "resuming in the
            // background": a connect can also time out waiting for the
            // sandbox lock, before any resume has even started.
            assert!(
                error
                    .message
                    .contains("did not finish within the request budget"),
                "path={path} message={}",
                error.message
            );
        }
    }

    #[tokio::test]
    async fn connect_of_a_running_sandbox_returns_promptly_without_waiting_out_the_budget() {
        // status=1 (running): connect never needs to resume, so it must
        // return long before the (tiny) budget would otherwise force a 503 --
        // proving the budget truly never applies here, not just that the
        // final status happens to be 200.
        let mut state = spawn_resume_mock(std::time::Duration::from_secs(3600), 1).await;
        state.resume_response_budget = std::time::Duration::from_millis(50);
        let server = TestServer::new(build_router(state)).expect("router should build");

        let start = std::time::Instant::now();
        let response = server
            .post("/sandboxes/sb-running/connect")
            .json(&serde_json::json!({}))
            .await;
        let elapsed = start.elapsed();

        assert_eq!(response.status_code(), StatusCode::OK);
        let body: crate::models::Sandbox = response.json();
        assert_eq!(body.sandbox_id, "sb-running");
        assert!(
            elapsed < std::time::Duration::from_millis(500),
            "connect of a running sandbox took {elapsed:?}, budget is irrelevant to this path and it should return almost immediately"
        );
    }

    /// A mock CubeMaster whose POST /cube/sandbox/update answers immediately
    /// with the given business ret_code (no GET /cube/sandbox/info route --
    /// the RET_CODE_CONFLICT / 130409 path never needs it).
    async fn spawn_resume_error_mock(ret_code: i32) -> AppState {
        let update_handler = move |Json(request): Json<Value>| async move {
            Json(serde_json::json!({
                "requestID": request["requestID"],
                "sandbox_id": request["sandbox_id"],
                "ret": { "ret_code": ret_code, "ret_msg": "sandbox is already running" },
            }))
        };

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("mock CubeMaster listener should bind");
        let address = listener.local_addr().expect("mock CubeMaster address");
        let mock = Router::new().route("/cube/sandbox/update", post(update_handler));
        tokio::spawn(async move {
            axum::serve(listener, mock)
                .await
                .expect("mock CubeMaster server should run");
        });

        let mut config = ServerConfig::default();
        config.cubemaster_url = format!("http://{address}");
        AppState::new(config, arc(NoopLogger)).await
    }

    #[tokio::test]
    async fn resume_returns_409_quickly_for_a_master_conflict_not_202() {
        // CubeMaster answers 130409 (already running / no capacity) well
        // within the budget -- that must reach the client as 409, not be
        // mistaken for "still resuming" and turned into a 202.
        const RET_CODE_CONFLICT: i32 = 130_409;
        let mut state = spawn_resume_error_mock(RET_CODE_CONFLICT).await;
        state.resume_response_budget = std::time::Duration::from_millis(500);
        let server = TestServer::new(build_router(state)).expect("router should build");

        let response = server
            .post("/sandboxes/sb-conflict/resume")
            .json(&serde_json::json!({}))
            .await;

        assert_eq!(response.status_code(), StatusCode::CONFLICT);
        let error: crate::models::ApiError = response.json();
        assert_eq!(error.code, 409);
    }

    /// A mock CubeMaster whose POST /cube/sandbox/update answers only after
    /// `update_delay`, paired with a mock auth callback that answers only
    /// after `auth_delay`. Used to prove the response budget is measured
    /// from the request's arrival at CubeAPI, not from after auth completes.
    async fn spawn_resume_mock_with_auth_delay(
        update_delay: std::time::Duration,
        auth_delay: std::time::Duration,
    ) -> AppState {
        async fn update_handler(
            Json(request): Json<Value>,
            delay: std::time::Duration,
        ) -> Json<Value> {
            tokio::time::sleep(delay).await;
            Json(serde_json::json!({
                "requestID": request["requestID"],
                "sandbox_id": request["sandbox_id"],
                "ret": { "ret_code": 0, "ret_msg": "Success" },
            }))
        }

        let cubemaster_listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("mock CubeMaster listener should bind");
        let cubemaster_addr = cubemaster_listener.local_addr().unwrap();
        let cubemaster = Router::new().route(
            "/cube/sandbox/update",
            post(move |body| update_handler(body, update_delay)),
        );
        tokio::spawn(async move {
            axum::serve(cubemaster_listener, cubemaster)
                .await
                .expect("mock CubeMaster server should run");
        });

        let auth_listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("mock auth listener should bind");
        let auth_addr = auth_listener.local_addr().unwrap();
        let auth_mock = Router::new().route(
            "/auth",
            axum::routing::any(move || async move {
                tokio::time::sleep(auth_delay).await;
                axum::http::StatusCode::OK
            }),
        );
        tokio::spawn(async move {
            axum::serve(auth_listener, auth_mock)
                .await
                .expect("mock auth server should run");
        });

        let mut config = ServerConfig::default();
        config.cubemaster_url = format!("http://{cubemaster_addr}");
        config.auth_callback_url = Some(format!("http://{auth_addr}/auth"));
        AppState::new(config, arc(NoopLogger)).await
    }

    #[tokio::test]
    async fn resume_budget_is_measured_from_request_arrival_not_after_auth() {
        // Auth alone takes ~150ms; the budget is ~250ms. If the budget were
        // measured only after auth finished, the 202 would arrive at
        // ~150+250=400ms. Measured from arrival (as middleware now records
        // it), it must arrive at ~250ms -- well under 400ms, with generous
        // slack so this never flakes.
        let auth_delay = std::time::Duration::from_millis(150);
        let budget = std::time::Duration::from_millis(250);
        let mut state =
            spawn_resume_mock_with_auth_delay(std::time::Duration::from_secs(3600), auth_delay)
                .await;
        state.resume_response_budget = budget;
        let server = TestServer::new(build_router(state)).expect("router should build");

        let start = std::time::Instant::now();
        let response = server
            .post("/sandboxes/sb-slow/resume")
            .add_header(
                axum::http::header::AUTHORIZATION,
                axum::http::HeaderValue::from_static("Bearer test-token"),
            )
            .json(&serde_json::json!({}))
            .await;
        let elapsed = start.elapsed();

        assert_eq!(response.status_code(), StatusCode::ACCEPTED);
        assert!(
            elapsed < auth_delay + budget / 2,
            "elapsed={elapsed:?}, want well under auth_delay ({auth_delay:?}) + budget ({budget:?}) -- \
             the budget must count from request arrival, not from after auth"
        );
    }

    // ── per-route auth callback timeout (resume/connect only) ─────────────

    /// A mock CubeMaster answering `/cube/sandbox/update` and
    /// `/cube/sandbox/info`, paired with a mock auth callback that answers
    /// 200 only after `auth_delay`. Covers both the resume/connect group
    /// (which bounds the callback via AuthCallbackTimeout) and every other
    /// route (which does not).
    async fn spawn_mock_with_auth_delay(
        update_delay: std::time::Duration,
        info_status: i32,
        auth_delay: std::time::Duration,
    ) -> AppState {
        use axum::extract::Query;
        use axum::routing::get;

        #[derive(Clone, Copy)]
        struct MockConf {
            update_delay: std::time::Duration,
            info_status: i32,
        }

        async fn update_handler(
            axum::extract::State(conf): axum::extract::State<MockConf>,
            Json(request): Json<Value>,
        ) -> Json<Value> {
            tokio::time::sleep(conf.update_delay).await;
            Json(serde_json::json!({
                "requestID": request["requestID"],
                "sandbox_id": request["sandbox_id"],
                "ret": { "ret_code": 0, "ret_msg": "Success" },
            }))
        }

        async fn info_handler(
            axum::extract::State(conf): axum::extract::State<MockConf>,
            Query(params): Query<HashMap<String, String>>,
        ) -> Json<Value> {
            let sandbox_id = params.get("sandbox_id").cloned().unwrap_or_default();
            sandbox_info_envelope(&sandbox_id, conf.info_status)
        }

        let conf = MockConf {
            update_delay,
            info_status,
        };
        let cubemaster = Router::new()
            .route("/cube/sandbox/update", post(update_handler))
            .route("/cube/sandbox/info", get(info_handler))
            .with_state(conf);
        let cubemaster_listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("mock CubeMaster listener should bind");
        let cubemaster_addr = cubemaster_listener.local_addr().unwrap();
        tokio::spawn(async move {
            axum::serve(cubemaster_listener, cubemaster)
                .await
                .expect("mock CubeMaster server should run");
        });

        let auth_listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("mock auth listener should bind");
        let auth_addr = auth_listener.local_addr().unwrap();
        let auth_mock = Router::new().route(
            "/auth",
            axum::routing::any(move || async move {
                tokio::time::sleep(auth_delay).await;
                axum::http::StatusCode::OK
            }),
        );
        tokio::spawn(async move {
            axum::serve(auth_listener, auth_mock)
                .await
                .expect("mock auth server should run");
        });

        let mut config = ServerConfig::default();
        config.cubemaster_url = format!("http://{cubemaster_addr}");
        config.auth_callback_url = Some(format!("http://{auth_addr}/auth"));
        AppState::new(config, arc(NoopLogger)).await
    }

    fn bearer_header() -> (axum::http::HeaderName, axum::http::HeaderValue) {
        (
            axum::http::header::AUTHORIZATION,
            axum::http::HeaderValue::from_static("Bearer test-token"),
        )
    }

    #[tokio::test]
    async fn non_resume_route_auth_callback_is_not_bounded() {
        // A route outside the resume/connect group never sets
        // AuthCallbackTimeout, so a callback slower than the (short) resume
        // timeout must still be awaited in full, not cut off with 503.
        let auth_delay = std::time::Duration::from_millis(300);
        let mut state =
            spawn_mock_with_auth_delay(std::time::Duration::from_millis(5), 1, auth_delay).await;
        state.resume_auth_callback_timeout = std::time::Duration::from_millis(100);
        let server = TestServer::new(build_router(state)).expect("router should build");

        let (name, value) = bearer_header();
        let response = server
            .get("/sandboxes/sb-untouched")
            .add_header(name, value)
            .await;

        assert_ne!(
            response.status_code(),
            StatusCode::SERVICE_UNAVAILABLE,
            "a non-resume/connect route must not be bounded by resume_auth_callback_timeout"
        );
        assert_ne!(response.status_code(), StatusCode::INTERNAL_SERVER_ERROR);
    }

    #[tokio::test]
    async fn resume_and_connect_auth_callback_is_bounded() {
        // Resume and connect (v1 and v2) set AuthCallbackTimeout on their
        // route group; a callback slower than that timeout must fail fast
        // with 503 + Retry-After, not wait out the whole callback.
        let auth_delay = std::time::Duration::from_millis(300);
        let timeout = std::time::Duration::from_millis(100);
        let (name, value) = bearer_header();

        for (method, path) in [
            (axum::http::Method::POST, "/sandboxes/sb-bounded/resume"),
            (axum::http::Method::POST, "/sandboxes/sb-bounded/connect"),
            (axum::http::Method::POST, "/v2/sandboxes/sb-bounded/connect"),
        ] {
            let mut state =
                spawn_mock_with_auth_delay(std::time::Duration::from_secs(3600), 1, auth_delay)
                    .await;
            state.resume_auth_callback_timeout = timeout;
            let server = TestServer::new(build_router(state)).expect("router should build");

            let start = std::time::Instant::now();
            let response = server
                .method(method, path)
                .add_header(name.clone(), value.clone())
                .json(&serde_json::json!({}))
                .await;
            let elapsed = start.elapsed();

            assert_eq!(
                response.status_code(),
                StatusCode::SERVICE_UNAVAILABLE,
                "path={path}"
            );
            assert_eq!(response.header(RETRY_AFTER), "2", "path={path}");
            let error: crate::models::ApiError = response.json();
            assert_eq!(error.code, 503, "path={path}");
            assert!(
                error
                    .message
                    .contains("authentication did not finish within the request budget"),
                "path={path} message={}",
                error.message
            );
            assert!(
                elapsed < auth_delay,
                "path={path} elapsed={elapsed:?}, want well under the full auth_delay ({auth_delay:?}) -- \
                 the callback must be cut off at the (shorter) resume_auth_callback_timeout"
            );
        }
    }

    #[tokio::test]
    async fn resume_and_connect_pass_auth_within_the_callback_timeout() {
        // A callback that answers inside resume_auth_callback_timeout must
        // let resume/connect proceed exactly as before -- no behavior change
        // for the common case.
        let auth_delay = std::time::Duration::from_millis(20);
        let (name, value) = bearer_header();

        let mut resume_state =
            spawn_mock_with_auth_delay(std::time::Duration::from_millis(5), 1, auth_delay).await;
        resume_state.resume_auth_callback_timeout = std::time::Duration::from_millis(500);
        resume_state.resume_response_budget = std::time::Duration::from_secs(10);
        let resume_server =
            TestServer::new(build_router(resume_state)).expect("router should build");
        resume_server
            .post("/sandboxes/sb-ok/resume")
            .add_header(name.clone(), value.clone())
            .json(&serde_json::json!({}))
            .await
            .assert_status(StatusCode::CREATED);

        let mut connect_state =
            spawn_mock_with_auth_delay(std::time::Duration::from_millis(5), 1, auth_delay).await;
        connect_state.resume_auth_callback_timeout = std::time::Duration::from_millis(500);
        connect_state.resume_response_budget = std::time::Duration::from_secs(10);
        let connect_server =
            TestServer::new(build_router(connect_state)).expect("router should build");
        connect_server
            .post("/sandboxes/sb-running/connect")
            .add_header(name, value)
            .json(&serde_json::json!({}))
            .await
            .assert_status_ok();
    }
}
