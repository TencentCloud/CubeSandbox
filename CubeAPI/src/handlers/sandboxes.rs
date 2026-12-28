// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use axum::{
    extract::{Path, Query, State},
    http::{HeaderMap, HeaderValue, StatusCode},
    response::IntoResponse,
    Extension, Json,
};
use validator::Validate;

use crate::{
    cubemaster::CreateIdempotency,
    error::{AppError, AppResult, CreateIdempotencyError},
    logging::{LogEvent, LogLevel},
    middleware::auth::CreateCallerScope,
    models::{
        validate_attach_volume, ApiError, AttachVolumeRequest, ConnectSandbox, ConnectSandboxV2,
        ExposedPortEndpoint, ForkRequest, ForkResult, ListSandboxesQuery, ListSandboxesV2Query,
        NewSandbox, NewSandboxV2, RefreshRequest, ResumedSandbox, Sandbox, SandboxDetail,
        SandboxLogsQuery, SandboxLogsV2Query, SandboxLogsV2Response, SetTimeoutRequest,
        UpdateSandboxNetworkRequest,
    },
    services::sandboxes::ListSandboxesV2Options,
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
                ("x-next-token", description = "Continuation cursor for the next page. Omitted on the last page. Replay with the same order and filter query parameters.")
            )
        ),
        (status = 400, description = "Malformed nextToken, invalid state, metadata, order, or startedAfter", body = ApiError),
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
                .field("order", params.order.as_deref().unwrap_or(""))
                .field(
                    "started_after",
                    params.started_after.as_deref().unwrap_or(""),
                )
                .field("template", params.template.as_deref().unwrap_or(""))
                .field_value("limit", params.limit),
        )
        .await;

    let page = state
        .services
        .sandboxes
        .list_v2(ListSandboxesV2Options {
            metadata: params.metadata.as_deref(),
            state: params.state.as_deref(),
            order: params.order.as_deref(),
            started_after: params.started_after.as_deref(),
            template: params.template.as_deref(),
            next_token: params.next_token.as_deref(),
            limit: params.limit,
        })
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
    params(("Idempotency-Key" = Option<String>, Header, min_length = 1, max_length = 255, pattern = "^[a-z0-9-]+$", description = "Caller-scoped create retry key. Successful results can be replayed for 24 hours.")),
    responses(
        (status = 201, description = "Sandbox created", body = Sandbox),
        (status = 400, description = "Invalid request, including keyed create with mcp or secure=false", body = ApiError),
        (status = 404, description = "Template or snapshot not found (e.g. deleted/tombstoned)", body = ApiError),
        (status = 409, description = "Resource conflict, idempotency_request_mismatch, or idempotency_in_progress", body = ApiError, headers(("Should-Retry" = bool))),
        (status = 422, description = "idempotency_outcome_unknown", body = ApiError, headers(("Should-Retry" = bool))),
        (status = 503, description = "idempotency_unavailable or idempotency_replay_route_missing", body = ApiError, headers(("Should-Retry" = bool))),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn create_sandbox(
    State(state): State<AppState>,
    scope: Option<Extension<CreateCallerScope>>,
    headers: HeaderMap,
    Json(body): Json<NewSandbox>,
) -> AppResult<impl IntoResponse> {
    let idempotency = create_idempotency(&state, scope, &headers, "/sandboxes")?;
    create_sandbox_response(state, body, idempotency.as_ref()).await
}

async fn create_sandbox_response(
    state: AppState,
    body: NewSandbox,
    idempotency: Option<&CreateIdempotency>,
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

    let created = state
        .services
        .sandboxes
        .create_sandbox_with_key(body, idempotency)
        .await?;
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

    Ok((StatusCode::CREATED, Json(created)))
}

fn create_idempotency(
    state: &AppState,
    caller: Option<Extension<CreateCallerScope>>,
    headers: &HeaderMap,
    path: &'static str,
) -> AppResult<Option<CreateIdempotency>> {
    let mut values = headers.get_all("idempotency-key").iter();
    let Some(value) = values.next() else {
        return Ok(None);
    };
    let valid_key = value.to_str().ok().filter(|key| {
        (1..=255).contains(&key.len())
            && key
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
    });
    let Some(key) = valid_key.filter(|_| values.next().is_none()) else {
        return Err(AppError::BadRequest(
            "Supply a single Idempotency-Key of 1 to 255 lowercase ASCII letters, digits or hyphens".into()
        ));
    };
    let scope = match caller {
        Some(Extension(caller)) => caller.0,
        None if [&state.config.cube_api_key, &state.config.auth_callback_url]
            .into_iter()
            .flatten()
            .all(|value| value.is_empty()) =>
        {
            "anonymous".to_owned()
        }
        None => {
            return Err(AppError::CreateIdempotency(
                CreateIdempotencyError::Unsupported,
            ))
        }
    };
    Ok(Some(CreateIdempotency {
        key: key.to_owned(),
        scope,
        path,
    }))
}

// ─── POST /v2/sandboxes ────────────────────────────────────────────────────────

#[utoipa::path(
    post,
    path = "/v2/sandboxes",
    request_body = NewSandboxV2,
    params(("Idempotency-Key" = Option<String>, Header, min_length = 1, max_length = 255, pattern = "^[a-z0-9-]+$", description = "Caller-scoped create retry key. Reusing a v1 key on this path conflicts while its record is retained.")),
    responses(
        (status = 201, description = "Sandbox created", body = Sandbox),
        (status = 400, description = "Invalid request, including keyed create with mcp or secure=false", body = ApiError),
        (status = 404, description = "Template or snapshot not found", body = ApiError),
        (status = 409, description = "Resource conflict, idempotency_request_mismatch, or idempotency_in_progress", body = ApiError, headers(("Should-Retry" = bool))),
        (status = 422, description = "idempotency_outcome_unknown", body = ApiError, headers(("Should-Retry" = bool))),
        (status = 503, description = "idempotency_unavailable or idempotency_replay_route_missing", body = ApiError, headers(("Should-Retry" = bool))),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn create_sandbox_v2(
    State(state): State<AppState>,
    scope: Option<Extension<CreateCallerScope>>,
    headers: HeaderMap,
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
    let idempotency = create_idempotency(&state, scope, &headers, "/v2/sandboxes")?;
    create_sandbox_response(state, body.base, idempotency.as_ref()).await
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
    Path(sandbox_id): Path<String>,
    Json(body): Json<ResumedSandbox>,
) -> AppResult<impl IntoResponse> {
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
    let sandbox = state
        .services
        .sandboxes
        .resume_sandbox(&sandbox_id, body.timeout)
        .await?;

    tracing::info!(sandbox_id = %sandbox_id, "resume_sandbox: success");
    state
        .logger
        .log(LogEvent::new(LogLevel::Info, "sandbox.resumed").field("sandbox_id", &sandbox_id))
        .await;

    Ok((StatusCode::CREATED, Json(sandbox)))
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
        (status = 503, description = "The sandbox state or requested minimum idle window could not be confirmed; retry", body = ApiError,
            headers(
                ("Retry-After" = u64, description = "Seconds a client should wait before retrying connect")
            )
        )
    )
)]
pub async fn connect_sandbox(
    State(state): State<AppState>,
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
    let sandbox = state
        .services
        .sandboxes
        .connect_sandbox(&sandbox_id, body.timeout, body.distribution_scope)
        .await?;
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
        (status = 503, description = "The sandbox state or requested minimum idle window could not be confirmed; retry", body = ApiError,
            headers(
                ("Retry-After" = u64, description = "Seconds a client should wait before retrying connect")
            )
        )
    )
)]
pub async fn connect_sandbox_v2(
    State(state): State<AppState>,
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
    connect_sandbox(State(state), Path(sandbox_id), Json(body.base)).await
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
    body.validate()
        .map_err(|e| AppError::BadRequest(e.to_string()))?;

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

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        config::ServerConfig,
        logging::{arc, noop::NoopLogger},
        models::ApiError,
    };
    use axum::{routing::post, Router};
    use axum_test::TestServer;
    use serde_json::Value;
    use std::sync::{Arc, Mutex};

    type Requests = Arc<Mutex<Vec<Value>>>;

    // The refresh handler must reject a body that fails validation before the
    // service layer runs, so the CubeMaster mock records every request it gets
    // and the tests assert on whether it was reached at all.
    async fn refresh_server() -> (TestServer, Requests) {
        let requests = Requests::default();
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let address = listener.local_addr().unwrap();
        let master = Router::new()
            .route(
                "/cube/sandbox/refresh",
                post(
                    |State(requests): State<Requests>, Json(body): Json<Value>| async move {
                        requests.lock().unwrap().push(body.clone());
                        // CubeMaster rejects a non-positive duration with
                        // MasterParamsError (sandbox_timeout.go), which CubeAPI
                        // maps to 400. Mirror that so the test does not assert
                        // behaviour the real backend does not have.
                        let duration = body.get("duration").and_then(Value::as_i64).unwrap_or(0);
                        let ret = if duration <= 0 {
                            let msg = "duration must be positive (seconds)";
                            serde_json::json!({"ret_code": 130400, "ret_msg": msg})
                        } else {
                            serde_json::json!({"ret_code": 0, "ret_msg": "ok"})
                        };
                        Json(serde_json::json!({"RequestID": "req-1", "ret": ret}))
                    },
                ),
            )
            .with_state(requests.clone());
        tokio::spawn(async move { axum::serve(listener, master).await.unwrap() });

        // Clear the credentials explicitly: ServerConfig::default() reads
        // CUBE_API_KEY from the environment, and a key set on the machine
        // running the tests would turn on authentication and fail them.
        let config = ServerConfig {
            cubemaster_url: format!("http://{address}"),
            cube_api_key: None,
            auth_callback_url: None,
            ..ServerConfig::default()
        };
        let state = AppState::new(config, arc(NoopLogger)).await;
        let server = TestServer::new(crate::routes::build_router(state)).unwrap();
        (server, requests)
    }

    #[tokio::test]
    async fn refresh_rejects_a_non_positive_duration() {
        let (server, requests) = refresh_server().await;

        // Refresh extends the idle window, so the value must be positive.
        // CubeMaster rejects anything <= 0, so these were always going to
        // fail; rejecting them here saves the round trip.
        for duration in [-1, 0, i32::MIN] {
            let response = server
                .post("/sandboxes/sb-1/refreshes")
                .json(&serde_json::json!({"duration": duration}))
                .await;

            assert_eq!(
                response.status_code(),
                StatusCode::BAD_REQUEST,
                "duration {duration} must be rejected"
            );
            let error: ApiError = response.json();
            assert_eq!(error.code, 400, "duration {duration}");
        }

        assert!(
            requests.lock().unwrap().is_empty(),
            "a non-positive duration must be rejected before it reaches CubeMaster"
        );
    }

    #[tokio::test]
    async fn refresh_accepts_a_positive_duration() {
        let (server, requests) = refresh_server().await;

        let response = server
            .post("/sandboxes/sb-1/refreshes")
            .json(&serde_json::json!({"duration": 3600}))
            .await;

        assert_eq!(response.status_code(), StatusCode::NO_CONTENT);
        assert_eq!(requests.lock().unwrap().len(), 1);
    }

    #[tokio::test]
    async fn refresh_does_not_cap_the_duration() {
        let (server, requests) = refresh_server().await;

        // Pins the contract this handler deliberately keeps: CubeMaster accepts
        // any positive duration, and SetTimeout - which CubeMaster documents as
        // semantically identical - has no upper bound. Adding one here would
        // start rejecting durations that succeed today, so this test fails if
        // an upper bound is ever introduced without that decision being made.
        let response = server
            .post("/sandboxes/sb-1/refreshes")
            .json(&serde_json::json!({"duration": 86400}))
            .await;

        assert_eq!(response.status_code(), StatusCode::NO_CONTENT);
        assert_eq!(
            requests.lock().unwrap().len(),
            1,
            "a duration above 3600 must still reach CubeMaster"
        );
    }

    #[tokio::test]
    async fn refresh_still_fails_an_omitted_duration_at_cubemaster() {
        let (server, requests) = refresh_server().await;

        // `custom` validators are wrapped in `if let Some(..)`, so an omitted
        // duration is never shown to validate_refresh_duration. The handler
        // then turns it into 0 and CubeMaster rejects that, so the caller still
        // gets a 400 - one round trip later than an explicit 0. Pinning this
        // keeps the asymmetry visible rather than implying the edge covers it.
        let response = server
            .post("/sandboxes/sb-1/refreshes")
            .json(&serde_json::json!({}))
            .await;

        assert_eq!(response.status_code(), StatusCode::BAD_REQUEST);
        let error: ApiError = response.json();
        assert_eq!(error.code, 400);
        assert_eq!(
            requests.lock().unwrap().len(),
            1,
            "an omitted duration is not caught at the edge: it reaches CubeMaster as 0"
        );
    }
}
