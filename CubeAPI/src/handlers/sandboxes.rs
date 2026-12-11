// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use axum::{
    extract::{Extension, Path, Query, State},
    http::{header::RETRY_AFTER, HeaderMap, HeaderValue, StatusCode},
    response::{IntoResponse, Response},
    Json,
};
use validator::Validate;

use crate::{
    error::{AppError, AppResult},
    logging::{LogEvent, LogLevel},
    models::{
        validate_attach_volume, ApiError, AttachVolumeRequest, ConnectSandbox, ConnectSandboxV2,
        ExposedPortEndpoint, ForkRequest, ForkResult, ListSandboxesQuery, ListSandboxesV2Query,
        NewSandbox, NewSandboxV2, RefreshRequest, ResumedSandbox, Sandbox, SandboxDetail,
        SandboxLogsQuery, SandboxLogsV2Query, SandboxLogsV2Response, SandboxResumeAccepted,
        SetTimeoutRequest, UpdateSandboxNetworkRequest,
    },
    routes::RequestStart,
    state::AppState,
};

// ─── GET /sandboxes/:sandboxID/exposed-ports/:containerPort ──────────────────

#[utoipa::path(
    get,
    path = "/sandboxes/{sandboxID}/exposed-ports/{containerPort}",
    params(
        ("sandboxID" = String, Path, description = "Sandbox ID"),
        ("containerPort" = i32, Path, description = "Container port declared via the template's expose-port list"),
    ),
    responses(
        (status = 200, description = "Exposed port endpoint", body = ExposedPortEndpoint),
        (status = 400, description = "Invalid container port", body = ApiError),
        (status = 403, description = "Host-port endpoint lookup is disabled (CUBE_API_ALLOW_GET_HOST_PORT is not enabled)", body = ApiError),
        (status = 404, description = "Sandbox not found or port not exposed", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError),
    )
)]
pub async fn get_sandbox_exposed_port(
    State(state): State<AppState>,
    Path((sandbox_id, container_port)): Path<(String, i32)>,
) -> AppResult<impl IntoResponse> {
    // The endpoint is always the hostIP:hostPort form. CubeVS hairpin makes it
    // reachable for same-node sandbox callers too, so no caller-IP based
    // same-node detection is needed (and the caller address is not trusted).
    let endpoint = state
        .services
        .sandboxes
        .get_exposed_port_endpoint(&sandbox_id, container_port)
        .await?;
    Ok(Json(endpoint))
}

// ─── GET /sandboxes ───────────────────────────────────────────────────────────

/// List sandboxes in every state, `pausing` and `unknown` included; GET /v2/sandboxes is the E2B view.
#[utoipa::path(
    get,
    path = "/sandboxes",
    params(ListSandboxesQuery),
    responses(
        (status = 200, description = "Sandbox list", body = [crate::models::ListedSandbox]),
        (status = 400, description = "Invalid metadata", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn list_sandboxes(
    State(state): State<AppState>,
    Query(params): Query<ListSandboxesQuery>,
) -> AppResult<impl IntoResponse> {
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Debug, "api.request")
                .field("handler", "list_sandboxes")
                .field("metadata_filter", params.metadata.as_deref().unwrap_or("")),
        )
        .await;

    match state
        .services
        .sandboxes
        .list(params.metadata.as_deref(), None, 200)
        .await
    {
        Ok(list) => {
            state
                .logger
                .log(
                    LogEvent::new(LogLevel::Info, "api.response")
                        .field("handler", "list_sandboxes")
                        .field_value("count", list.len()),
                )
                .await;
            Ok(Json(list))
        }
        Err(error) => {
            let message = error.to_string();
            tracing::error!(error = %message, "list_sandboxes: service error");
            state
                .logger
                .log(
                    LogEvent::new(LogLevel::Error, "api.error")
                        .field("handler", "list_sandboxes")
                        .field("error", &message),
                )
                .await;
            Err(error)
        }
    }
}

// ─── GET /v2/sandboxes ────────────────────────────────────────────────────────

#[utoipa::path(
    get,
    path = "/v2/sandboxes",
    params(ListSandboxesV2Query),
    responses(
        (status = 200, description = "Sandbox list", body = [crate::models::ListedSandbox],
            headers(
                ("x-next-token", description = "Continuation cursor for the next page. Omitted on the last page.")
            )
        ),
        (status = 400, description = "Malformed nextToken, invalid state or invalid metadata", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn list_sandboxes_v2(
    State(state): State<AppState>,
    Query(params): Query<ListSandboxesV2Query>,
) -> AppResult<impl IntoResponse> {
    params
        .validate()
        .map_err(|e| AppError::BadRequest(e.to_string()))?;

    state
        .logger
        .log(
            LogEvent::new(LogLevel::Debug, "api.request")
                .field("handler", "list_sandboxes_v2")
                .field("state_filter", params.state.as_deref().unwrap_or(""))
                .field_value("limit", params.limit),
        )
        .await;

    let page = state
        .services
        .sandboxes
        .list_v2(
            params.metadata.as_deref(),
            params.state.as_deref(),
            params.next_token.as_deref(),
            params.limit,
        )
        .await?;

    state
        .logger
        .log(
            LogEvent::new(LogLevel::Info, "api.response")
                .field("handler", "list_sandboxes_v2")
                .field_value("count", page.items.len())
                .field(
                    "has_next_token",
                    if page.next_token.is_some() {
                        "true"
                    } else {
                        "false"
                    },
                ),
        )
        .await;

    // The continuation cursor rides in a header, matching `GET /snapshots`, so
    // the body stays a plain sandbox array. It is omitted on the last page
    // rather than sent empty, which reads as "keep going" to some clients.
    let mut headers = HeaderMap::new();
    if let Some(next_token) = page.next_token {
        if let Ok(value) = HeaderValue::from_str(&next_token) {
            headers.insert("x-next-token", value);
        }
    }

    Ok((StatusCode::OK, headers, Json(page.items)))
}

// ─── GET /sandboxes/:sandboxID ────────────────────────────────────────────────

#[utoipa::path(
    get,
    path = "/sandboxes/{sandboxID}",
    params(
        ("sandboxID" = String, Path, description = "Sandbox identifier")
    ),
    responses(
        (status = 200, description = "Sandbox detail", body = SandboxDetail),
        (status = 404, description = "Sandbox not found", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError),
        (status = 503, description = "Sandbox state cannot be confirmed yet; retry", body = ApiError,
            headers(("Retry-After" = u64, description = "Seconds to wait before retrying"))
        )
    )
)]
pub async fn get_sandbox(
    State(state): State<AppState>,
    Path(sandbox_id): Path<String>,
) -> AppResult<impl IntoResponse> {
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Debug, "api.request")
                .field("handler", "get_sandbox")
                .field("sandbox_id", &sandbox_id),
        )
        .await;

    let detail = state.services.sandboxes.get_sandbox(&sandbox_id).await?;
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Info, "api.response")
                .field("handler", "get_sandbox")
                .field("sandbox_id", &sandbox_id),
        )
        .await;
    Ok(Json(detail))
}

// ─── POST /sandboxes ──────────────────────────────────────────────────────────

#[utoipa::path(
    post,
    path = "/sandboxes",
    request_body = NewSandbox,
    responses(
        (status = 201, description = "Sandbox created", body = Sandbox),
        (status = 400, description = "Invalid request", body = ApiError),
        (status = 404, description = "Template or snapshot not found (e.g. deleted/tombstoned)", body = ApiError),
        (status = 409, description = "A referenced resource is in a conflicting state and cannot be used to create a sandbox", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn create_sandbox(
    State(state): State<AppState>,
    Json(body): Json<NewSandbox>,
) -> AppResult<impl IntoResponse> {
    let template_id = body.template_id.clone();
    let timeout = body.timeout;
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Debug, "api.request")
                .field("handler", "create_sandbox")
                .field("template_id", &template_id)
                .field_value("timeout", timeout),
        )
        .await;

    let requested_backend = body.backend.clone();
    let created = state.services.sandboxes.create_sandbox(body).await?;
    let sandbox_id = created.sandbox_id.clone();

    tracing::info!(sandbox_id = %sandbox_id, template_id = %template_id, "create_sandbox: success");
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Info, "sandbox.created")
                .field("sandbox_id", &sandbox_id)
                .field("template_id", &template_id),
        )
        .await;

    let mut headers = HeaderMap::new();
    super::warn_and_attach_s3_deprecation(
        "POST /sandboxes",
        requested_backend.as_deref(),
        &mut headers,
    );

    Ok((StatusCode::CREATED, headers, Json(created)))
}

// ─── POST /v2/sandboxes ────────────────────────────────────────────────────────

#[utoipa::path(
    post,
    path = "/v2/sandboxes",
    request_body = NewSandboxV2,
    responses(
        (status = 201, description = "Sandbox created", body = Sandbox),
        (status = 400, description = "Invalid request", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn create_sandbox_v2(
    State(state): State<AppState>,
    Json(body): Json<NewSandboxV2>,
) -> AppResult<impl IntoResponse> {
    // E2B 2.51.0 sends this only on explicit keep_memory=false opt-out; omitted otherwise.
    if body.auto_pause_memory == Some(false) {
        return Err(AppError::BadRequest(
            "autoPauseMemory=false is not accepted; CubeSandbox always keeps \
             the full memory snapshot on pause"
                .to_string(),
        ));
    }
    create_sandbox(State(state), Json(body.base)).await
}

// ─── POST /sandboxes/:sandboxID/fork ─────────────────────────────────────────

#[utoipa::path(
    post,
    path = "/sandboxes/{sandboxID}/fork",
    params(
        ("sandboxID" = String, Path, description = "Source sandbox identifier")
    ),
    request_body = ForkRequest,
    responses(
        (status = 201, description = "Fork results (array length == count; per-fork failures are error entries, still 201)", body = Vec<ForkResult>),
        (status = 400, description = "Invalid request", body = ApiError),
        (status = 404, description = "Sandbox not found", body = ApiError),
        (status = 409, description = "Sandbox state does not allow fork", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn fork_sandbox(
    State(state): State<AppState>,
    Path(sandbox_id): Path<String>,
    Json(body): Json<ForkRequest>,
) -> AppResult<impl IntoResponse> {
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Debug, "api.request")
                .field("handler", "fork_sandbox")
                .field("sandbox_id", &sandbox_id)
                .field_value("count", body.count),
        )
        .await;

    let results = state.services.sandboxes.fork(&sandbox_id, body).await?;

    state
        .logger
        .log(
            LogEvent::new(LogLevel::Info, "api.response")
                .field("handler", "fork_sandbox")
                .field("sandbox_id", &sandbox_id)
                .field_value(
                    "forked",
                    results.iter().filter(|r| r.sandbox.is_some()).count(),
                ),
        )
        .await;

    Ok((StatusCode::CREATED, Json(results)))
}

// ─── DELETE /sandboxes/:sandboxID ─────────────────────────────────────────────

#[utoipa::path(
    delete,
    path = "/sandboxes/{sandboxID}",
    params(
        ("sandboxID" = String, Path, description = "Sandbox identifier")
    ),
    responses(
        (status = 204, description = "Sandbox deleted"),
        (status = 404, description = "Sandbox not found", body = ApiError),
        (status = 408, description = "The existing standard API request timeout expired before the synchronous delete completed"),
        (status = 409, description = "Sandbox state conflicts with deletion", body = ApiError),
        (status = 503, description = "Sandbox is pausing, another lifecycle operation is in progress, or the Cubelet RPC has too little remaining time", body = ApiError,
            headers(
                ("Retry-After" = u64, description = "Seconds a client should wait before retrying DELETE")
            )
        ),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn kill_sandbox(
    State(state): State<AppState>,
    Path(sandbox_id): Path<String>,
) -> AppResult<impl IntoResponse> {
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Debug, "api.request")
                .field("handler", "kill_sandbox")
                .field("sandbox_id", &sandbox_id),
        )
        .await;

    state.services.sandboxes.kill_sandbox(&sandbox_id).await?;

    tracing::info!(sandbox_id = %sandbox_id, "kill_sandbox: success");
    state
        .logger
        .log(LogEvent::new(LogLevel::Info, "sandbox.deleted").field("sandbox_id", &sandbox_id))
        .await;
    Ok(StatusCode::NO_CONTENT)
}

// ─── POST /sandboxes/:sandboxID/pause ─────────────────────────────────────────

#[utoipa::path(
    post,
    path = "/sandboxes/{sandboxID}/pause",
    params(
        ("sandboxID" = String, Path, description = "Sandbox identifier")
    ),
    responses(
        (status = 204, description = "Sandbox paused"),
        (status = 404, description = "Sandbox not found", body = ApiError),
        (status = 409, description = "Sandbox cannot be paused", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn pause_sandbox(
    State(state): State<AppState>,
    Path(sandbox_id): Path<String>,
) -> AppResult<impl IntoResponse> {
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Debug, "api.request")
                .field("handler", "pause_sandbox")
                .field("sandbox_id", &sandbox_id),
        )
        .await;
    tracing::info!(sandbox_id = %sandbox_id, "pause sandbox request");
    state.services.sandboxes.pause_sandbox(&sandbox_id).await?;

    tracing::info!(sandbox_id = %sandbox_id, "pause_sandbox: success");
    state
        .logger
        .log(LogEvent::new(LogLevel::Info, "sandbox.paused").field("sandbox_id", &sandbox_id))
        .await;
    Ok(StatusCode::NO_CONTENT)
}

// ─── POST /sandboxes/:sandboxID/resume ────────────────────────────────────────

#[utoipa::path(
    post,
    path = "/sandboxes/{sandboxID}/resume",
    params(
        ("sandboxID" = String, Path, description = "Sandbox identifier")
    ),
    request_body = ResumedSandbox,
    responses(
        (status = 201, description = "Sandbox resumed", body = Sandbox),
        (status = 202, description = "The resume did not finish within the request budget. It may still be running on the server, or may not have started yet (for example while it waits for another lifecycle operation on the sandbox). Call resume or connect again: a resume still running is waited for, not repeated. Success is 201, or 409 while GET /sandboxes/{sandboxID} shows the sandbox running. A paused sandbox after a 202 does not mean the resume failed; call resume again", body = SandboxResumeAccepted,
            headers(
                ("Retry-After" = u64, description = "Seconds a client should wait before calling resume again")
            )
        ),
        (status = 400, description = "Invalid timeout value", body = ApiError),
        (status = 404, description = "Sandbox not found", body = ApiError),
        (status = 409, description = "Sandbox is already running, or node capacity is insufficient to resume it", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError),
        (status = 503, description = "A concurrent lifecycle operation has not settled and the sandbox is not running yet; retry", body = ApiError,
            headers(
                ("Retry-After" = u64, description = "Seconds a client should wait before retrying resume")
            )
        )
    )
)]
pub async fn resume_sandbox(
    State(state): State<AppState>,
    start: Option<Extension<RequestStart>>,
    Path(sandbox_id): Path<String>,
    Json(body): Json<ResumedSandbox>,
) -> AppResult<Response> {
    body.validate()
        .map_err(|e| AppError::BadRequest(e.to_string()))?;

    state
        .logger
        .log(
            LogEvent::new(LogLevel::Debug, "api.request")
                .field("handler", "resume_sandbox")
                .field("sandbox_id", &sandbox_id)
                .field_value("timeout", body.timeout),
        )
        .await;
    tracing::info!(sandbox_id = %sandbox_id, "resume sandbox request");
    let resumed = tokio::time::timeout_at(
        response_deadline(start, state.resume_response_budget),
        state
            .services
            .sandboxes
            .resume_sandbox(&sandbox_id, body.timeout),
    )
    .await;
    let sandbox = match resumed {
        Ok(result) => result?,
        Err(_) => {
            // Dropping the CubeMaster call does not stop a resume already
            // running there.
            tracing::info!(sandbox_id = %sandbox_id, "resume_sandbox: not finished within the budget, answered 202");
            return Ok(resume_accepted_response(&sandbox_id));
        }
    };

    tracing::info!(sandbox_id = %sandbox_id, "resume_sandbox: success");
    state
        .logger
        .log(LogEvent::new(LogLevel::Info, "sandbox.resumed").field("sandbox_id", &sandbox_id))
        .await;

    Ok((StatusCode::CREATED, Json(sandbox)).into_response())
}

/// Seconds a client should wait before calling resume or connect again when
/// the request did not finish within its budget.
const RESUMING_RETRY_AFTER_SECS: u64 = 2;

/// When resume or connect stops waiting: the budget counted from the
/// request's arrival, or from now when the arrival was not recorded.
fn response_deadline(
    start: Option<Extension<RequestStart>>,
    budget: std::time::Duration,
) -> tokio::time::Instant {
    let start = start.map_or_else(tokio::time::Instant::now, |Extension(start)| start.0);
    start + budget
}

fn resume_accepted_response(sandbox_id: &str) -> Response {
    let body = SandboxResumeAccepted {
        sandbox_id: sandbox_id.to_string(),
        state: "resuming".to_string(),
        message: format!(
            "the resume of sandbox {sandbox_id} did not finish within the request budget; \
             call resume or connect again after {RESUMING_RETRY_AFTER_SECS} seconds"
        ),
    };
    let mut response = (StatusCode::ACCEPTED, Json(body)).into_response();
    response
        .headers_mut()
        .insert(RETRY_AFTER, HeaderValue::from(RESUMING_RETRY_AFTER_SECS));
    response
}

// ─── POST /sandboxes/:sandboxID/connect ───────────────────────────────────────

#[utoipa::path(
    post,
    path = "/sandboxes/{sandboxID}/connect",
    params(
        ("sandboxID" = String, Path, description = "Sandbox identifier")
    ),
    request_body = ConnectSandbox,
    responses(
        (status = 200, description = "Sandbox connection info", body = Sandbox),
        (status = 400, description = "Invalid timeout or distributionScope value", body = ApiError),
        (status = 404, description = "Sandbox not found", body = ApiError),
        (status = 409, description = "Sandbox is not connectable in its current state, a lifecycle transition conflicts with the request, or requested distributionScope cannot be satisfied", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError),
        (status = 503, description = "The sandbox state or requested minimum idle window could not be confirmed, or the request did not finish within the request budget (a resume of a paused sandbox continues on the server); retry", body = ApiError,
            headers(
                ("Retry-After" = u64, description = "Seconds a client should wait before retrying connect")
            )
        )
    )
)]
pub async fn connect_sandbox(
    State(state): State<AppState>,
    start: Option<Extension<RequestStart>>,
    Path(sandbox_id): Path<String>,
    Json(body): Json<ConnectSandbox>,
) -> AppResult<impl IntoResponse> {
    body.validate()
        .map_err(|e| AppError::BadRequest(e.to_string()))?;

    state
        .logger
        .log(
            LogEvent::new(LogLevel::Debug, "api.request")
                .field("handler", "connect_sandbox")
                .field("sandbox_id", &sandbox_id)
                .field_value("timeout", body.timeout)
                .field_value("distribution_scope", &body.distribution_scope),
        )
        .await;
    tracing::info!("connect request");
    // Resuming a paused sandbox, or waiting for another lifecycle operation
    // (including when a timeout is applied to a running sandbox), can take
    // longer than the route allows.
    let connected = tokio::time::timeout_at(
        response_deadline(start, state.resume_response_budget),
        state.services.sandboxes.connect_sandbox(
            &sandbox_id,
            body.timeout,
            body.distribution_scope,
        ),
    )
    .await;
    let sandbox = match connected {
        Ok(result) => result?,
        Err(_) => {
            // Dropping the CubeMaster call does not stop a resume already
            // running there. A 503 keeps E2B SDKs from taking a non-Sandbox
            // body as a connection.
            tracing::info!(sandbox_id = %sandbox_id, "connect: not finished within the budget, answered 503");
            return Err(AppError::ServiceUnavailable {
                message: format!(
                    "connect to sandbox {sandbox_id} did not finish within the request budget; \
                     retry connect after {RESUMING_RETRY_AFTER_SECS} seconds"
                ),
                retry_after: RESUMING_RETRY_AFTER_SECS,
            });
        }
    };
    Ok((StatusCode::OK, Json(sandbox)))
}

// ─── POST /v2/sandboxes/:sandboxID/connect ─────────────────────────────────────

#[utoipa::path(
    post,
    path = "/v2/sandboxes/{sandboxID}/connect",
    params(
        ("sandboxID" = String, Path, description = "Sandbox identifier")
    ),
    request_body = ConnectSandboxV2,
    responses(
        (status = 200, description = "Sandbox connection info", body = Sandbox),
        (status = 400, description = "Invalid timeout, memory, or distributionScope value", body = ApiError),
        (status = 404, description = "Sandbox not found", body = ApiError),
        (status = 409, description = "Paused sandbox cannot be resumed during a conflicting lifecycle transition or requested distributionScope cannot be satisfied", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError),
        (status = 503, description = "The sandbox state or requested minimum idle window could not be confirmed, or the request did not finish within the request budget (a resume of a paused sandbox continues on the server); retry", body = ApiError,
            headers(
                ("Retry-After" = u64, description = "Seconds a client should wait before retrying connect")
            )
        )
    )
)]
pub async fn connect_sandbox_v2(
    State(state): State<AppState>,
    start: Option<Extension<RequestStart>>,
    Path(sandbox_id): Path<String>,
    Json(body): Json<ConnectSandboxV2>,
) -> AppResult<impl IntoResponse> {
    // E2B 2.51.0 sends this only on explicit opt-out; omitted otherwise.
    if body.memory == Some(false) {
        return Err(AppError::BadRequest(
            "memory=false is not accepted; CubeSandbox always resumes from \
             the memory snapshot"
                .to_string(),
        ));
    }
    connect_sandbox(State(state), start, Path(sandbox_id), Json(body.base)).await
}

// ─── GET /sandboxes/:sandboxID/logs ───────────────────────────────────────────

#[utoipa::path(
    get,
    path = "/sandboxes/{sandboxID}/logs",
    params(
        ("sandboxID" = String, Path, description = "Sandbox identifier"),
        SandboxLogsQuery
    ),
    responses(
        (status = 200, description = "Sandbox logs (legacy shape)", body = crate::models::SandboxLogs),
        (status = 404, description = "Sandbox not found", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn get_sandbox_logs(
    State(state): State<AppState>,
    Path(sandbox_id): Path<String>,
    Query(params): Query<SandboxLogsQuery>,
) -> AppResult<impl IntoResponse> {
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Debug, "api.request")
                .field("handler", "get_sandbox_logs")
                .field("sandbox_id", &sandbox_id)
                .field_value("limit", params.limit),
        )
        .await;

    let logs = state
        .services
        .sandboxes
        .get_logs(&sandbox_id, params.start, params.limit)
        .await?;
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Info, "api.response")
                .field("handler", "get_sandbox_logs")
                .field("sandbox_id", &sandbox_id)
                .field_value("count", logs.logs.len()),
        )
        .await;
    Ok(Json(logs))
}

// ─── GET /v2/sandboxes/:sandboxID/logs ────────────────────────────────────────

#[utoipa::path(
    get,
    path = "/v2/sandboxes/{sandboxID}/logs",
    params(
        ("sandboxID" = String, Path, description = "Sandbox identifier"),
        SandboxLogsV2Query
    ),
    responses(
        (status = 200, description = "Structured sandbox logs", body = SandboxLogsV2Response),
        (status = 400, description = "Invalid cursor, cursorSeq or tail combination", body = ApiError),
        (status = 404, description = "Sandbox not found", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn get_sandbox_logs_v2(
    State(state): State<AppState>,
    Path(sandbox_id): Path<String>,
    Query(params): Query<SandboxLogsV2Query>,
) -> AppResult<impl IntoResponse> {
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Debug, "api.request")
                .field("handler", "get_sandbox_logs_v2")
                .field("sandbox_id", &sandbox_id)
                .field_value("limit", params.limit),
        )
        .await;

    let logs = state
        .services
        .sandboxes
        .get_logs_v2(
            &sandbox_id,
            params.cursor,
            params.cursor_seq,
            params.tail,
            params.limit,
        )
        .await?;
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Info, "api.response")
                .field("handler", "get_sandbox_logs_v2")
                .field("sandbox_id", &sandbox_id)
                .field_value("count", logs.logs.len()),
        )
        .await;
    Ok(Json(logs))
}

// ─── POST /sandboxes/:sandboxID/volumes ───────────────────────────────────────

#[utoipa::path(
    post,
    path = "/sandboxes/{sandboxID}/volumes",
    params(
        ("sandboxID" = String, Path, description = "Sandbox identifier")
    ),
    request_body = AttachVolumeRequest,
    responses(
        (status = 204, description = "Volume attached"),
        (status = 400, description = "Invalid volume id or path", body = ApiError),
        (status = 404, description = "Sandbox or volume not found", body = ApiError),
        (status = 409, description = "Sandbox cannot accept the volume", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn attach_sandbox_volume(
    State(state): State<AppState>,
    Path(sandbox_id): Path<String>,
    Json(body): Json<AttachVolumeRequest>,
) -> AppResult<impl IntoResponse> {
    validate_attach_volume(&body).map_err(AppError::BadRequest)?;

    state
        .logger
        .log(
            LogEvent::new(LogLevel::Debug, "api.request")
                .field("handler", "attach_sandbox_volume")
                .field("sandbox_id", &sandbox_id)
                .field("volume_id", &body.volume_id)
                .field("path", &body.path),
        )
        .await;

    state
        .services
        .sandboxes
        .attach_volume(
            &sandbox_id,
            body.volume_id.trim(),
            body.path.trim(),
            body.read_only,
        )
        .await?;

    tracing::info!(
        sandbox_id = %sandbox_id,
        volume_id = %body.volume_id,
        path = %body.path,
        "attach_sandbox_volume: success"
    );
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Info, "sandbox.volume.attached")
                .field("sandbox_id", &sandbox_id)
                .field("volume_id", &body.volume_id)
                .field("path", &body.path),
        )
        .await;
    Ok(StatusCode::NO_CONTENT)
}

// ─── POST /sandboxes/:sandboxID/timeout ───────────────────────────────────────

#[utoipa::path(
    post,
    path = "/sandboxes/{sandboxID}/timeout",
    params(
        ("sandboxID" = String, Path, description = "Sandbox identifier")
    ),
    request_body = SetTimeoutRequest,
    responses(
        (status = 204, description = "Timeout updated"),
        (status = 400, description = "Invalid timeout value", body = ApiError),
        (status = 404, description = "Sandbox not found", body = ApiError),
        (status = 409, description = "Another lifecycle operation prevents changing the timeout", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn set_sandbox_timeout(
    State(state): State<AppState>,
    Path(sandbox_id): Path<String>,
    Json(body): Json<SetTimeoutRequest>,
) -> AppResult<impl IntoResponse> {
    body.validate()
        .map_err(|e| AppError::BadRequest(e.to_string()))?;

    state
        .logger
        .log(
            LogEvent::new(LogLevel::Debug, "api.request")
                .field("handler", "set_sandbox_timeout")
                .field("sandbox_id", &sandbox_id)
                .field_value("timeout", body.timeout),
        )
        .await;

    state
        .services
        .sandboxes
        .set_timeout(&sandbox_id, body.timeout)
        .await?;

    tracing::info!(sandbox_id = %sandbox_id, timeout = body.timeout, "set_sandbox_timeout: success");
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Info, "sandbox.timeout.updated")
                .field("sandbox_id", &sandbox_id)
                .field_value("timeout", body.timeout),
        )
        .await;
    Ok(StatusCode::NO_CONTENT)
}

// ─── PUT /sandboxes/:sandboxID/network ────────────────────────────────────────

#[utoipa::path(
    put,
    path = "/sandboxes/{sandboxID}/network",
    params(
        ("sandboxID" = String, Path, description = "Sandbox identifier")
    ),
    request_body = UpdateSandboxNetworkRequest,
    responses(
        (status = 204, description = "Network policy updated"),
        (status = 400, description = "Invalid network policy", body = ApiError),
        (status = 404, description = "Sandbox not found", body = ApiError),
        (status = 409, description = "Sandbox is not running", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn update_sandbox_network(
    State(state): State<AppState>,
    Path(sandbox_id): Path<String>,
    Json(body): Json<UpdateSandboxNetworkRequest>,
) -> AppResult<impl IntoResponse> {
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Debug, "api.request")
                .field("handler", "update_sandbox_network")
                .field("sandbox_id", &sandbox_id),
        )
        .await;

    let (allow_internet_access, network) = body.into_parts().map_err(AppError::BadRequest)?;

    state
        .services
        .sandboxes
        .update_network(&sandbox_id, allow_internet_access, network.as_ref())
        .await?;

    tracing::info!(sandbox_id = %sandbox_id, "update_sandbox_network: success");
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Info, "sandbox.network.updated")
                .field("sandbox_id", &sandbox_id),
        )
        .await;
    Ok(StatusCode::NO_CONTENT)
}

// ─── POST /sandboxes/:sandboxID/refreshes ─────────────────────────────────────

#[utoipa::path(
    post,
    path = "/sandboxes/{sandboxID}/refreshes",
    params(
        ("sandboxID" = String, Path, description = "Sandbox identifier")
    ),
    request_body = RefreshRequest,
    responses(
        (status = 204, description = "Sandbox refreshed"),
        (status = 400, description = "Invalid duration value", body = ApiError),
        (status = 404, description = "Sandbox not found", body = ApiError),
        (status = 409, description = "Another lifecycle operation prevents changing the timeout", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn refresh_sandbox(
    State(state): State<AppState>,
    Path(sandbox_id): Path<String>,
    Json(body): Json<RefreshRequest>,
) -> AppResult<impl IntoResponse> {
    let duration = body.duration.unwrap_or(0);
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Debug, "api.request")
                .field("handler", "refresh_sandbox")
                .field("sandbox_id", &sandbox_id)
                .field_value("duration", duration),
        )
        .await;

    state
        .services
        .sandboxes
        .refresh(&sandbox_id, duration)
        .await?;

    tracing::info!(sandbox_id = %sandbox_id, duration = duration, "refresh_sandbox: success");
    state
        .logger
        .log(
            LogEvent::new(LogLevel::Info, "sandbox.refreshed")
                .field("sandbox_id", &sandbox_id)
                .field_value("duration", duration),
        )
        .await;
    Ok(StatusCode::NO_CONTENT)
}
