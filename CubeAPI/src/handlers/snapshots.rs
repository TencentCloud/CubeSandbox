// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use axum::{
    extract::{Path, Query, State},
    http::{HeaderMap, HeaderValue, StatusCode},
    response::IntoResponse,
    Json,
};

use crate::{
    error::AppError,
    error::AppResult,
    models::{
        normalize_request, ApiError, CreateSnapshotRequest, ListSnapshotsQuery, RollbackRequest,
        SnapshotInfo,
    },
    state::AppState,
};

// ── POST /sandboxes/:sandboxID/snapshots ──────────────────────────────────

#[utoipa::path(
    post,
    path = "/sandboxes/{sandboxID}/snapshots",
    params(
        ("sandboxID" = String, Path, description = "Sandbox identifier")
    ),
    request_body = CreateSnapshotRequest,
    responses(
        (status = 201, description = "Snapshot created", body = SnapshotInfo),
        (status = 400, description = "Snapshot name starts with a reserved tpl-/snap- prefix, or the requested snapshot mode is invalid", body = ApiError),
        (status = 404, description = "Sandbox not found", body = ApiError),
        (status = 409, description = "The control plane refused the capture or recorded a different mode than the one requested", body = ApiError),
        (status = 503, description = "Filesystem-only support could not be verified; retry", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn create_snapshot(
    State(state): State<AppState>,
    Path(sandbox_id): Path<String>,
    Json(body): Json<CreateSnapshotRequest>,
) -> AppResult<impl IntoResponse> {
    tracing::debug!(sandbox_id = %sandbox_id, name = ?body.name, mode = ?body.mode, "create_snapshot");

    let mode = normalize_request(body.mode.as_deref(), body.memory, body.keep_memory)
        .map_err(|e| AppError::BadRequest(e.message()))?;
    let requested_backend = body.backend.clone();
    let info: SnapshotInfo = state
        .services
        .snapshots
        .create(&sandbox_id, body.name, body.backend, mode, body.ttl_seconds)
        .await?;

    tracing::info!(
        sandbox_id = %sandbox_id,
        snapshot_id = %info.snapshot_id,
        "create_snapshot: success"
    );

    let mut headers = HeaderMap::new();
    super::warn_and_attach_s3_deprecation(
        "POST /sandboxes/{id}/snapshots",
        requested_backend.as_deref(),
        &mut headers,
    );

    Ok((StatusCode::CREATED, headers, Json(info)))
}

// ── GET /snapshots ────────────────────────────────────────────────────────

#[utoipa::path(
    get,
    path = "/snapshots",
    params(ListSnapshotsQuery),
    responses(
        (status = 200, description = "List of snapshots", body = [crate::models::SnapshotListItem]),
        (status = 400, description = "Unsupported snapshot backend filter", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn list_snapshots(
    State(state): State<AppState>,
    Query(params): Query<ListSnapshotsQuery>,
) -> AppResult<impl IntoResponse> {
    tracing::debug!(
        sandbox_id = ?params.sandbox_id,
        limit = ?params.limit,
        next_token = ?params.next_token,
        name = ?params.name,
        backend = ?params.backend,
        "list_snapshots"
    );

    let (items, next_token) = state
        .services
        .snapshots
        .list(
            params.sandbox_id.as_deref(),
            params.limit,
            params.next_token.as_deref(),
            params.name.as_deref(),
            params.backend.as_deref(),
        )
        .await?;

    let mut headers = HeaderMap::new();
    if !next_token.is_empty() {
        if let Ok(v) = HeaderValue::from_str(&next_token) {
            headers.insert("x-next-token", v);
        }
    }
    super::warn_and_attach_s3_deprecation(
        "GET /snapshots",
        params.backend.as_deref(),
        &mut headers,
    );

    Ok((StatusCode::OK, headers, Json(items)))
}

// Snapshot deletion is exposed exclusively through `DELETE /templates/{id}`
// (see `handlers::templates::delete_template`).  We intentionally do NOT
// publish a separate `delete_snapshot` handler / route because:
//   * having a second entry point invites divergent response shapes (Bug 5
//     observed exactly that — the dead handler returned `204` while the
//     dispatcher in `delete_template` returned `200` + JSON);
//   * the "is this id a snapshot?" lookup belongs in one place, not two.
// If a dedicated `/snapshots/{id}` DELETE endpoint is ever needed, route it
// to `services::SnapshotService::delete` and return `204 No Content` to stay
// aligned with the template path.

// ── POST /sandboxes/:sandboxID/rollback ───────────────────────────────────

#[utoipa::path(
    post,
    path = "/sandboxes/{sandboxID}/rollback",
    params(
        ("sandboxID" = String, Path, description = "Sandbox identifier")
    ),
    request_body = RollbackRequest,
    responses(
        (status = 200, description = "Sandbox rolled back to snapshot", body = crate::models::RollbackResponse),
        (status = 404, description = "Sandbox or snapshot not found", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn rollback_sandbox(
    State(state): State<AppState>,
    Path(sandbox_id): Path<String>,
    Json(body): Json<RollbackRequest>,
) -> AppResult<impl IntoResponse> {
    tracing::debug!(
        sandbox_id = %sandbox_id,
        snapshot_id = %body.snapshot_id,
        "rollback_sandbox"
    );

    let requested_backend = body.backend.clone();
    let resp = state
        .services
        .snapshots
        .rollback(&sandbox_id, &body.snapshot_id, body.backend)
        .await?;

    tracing::info!(
        sandbox_id = %sandbox_id,
        snapshot_id = %body.snapshot_id,
        operation_id = %resp.operation_id,
        "rollback_sandbox: success"
    );

    let mut headers = HeaderMap::new();
    super::warn_and_attach_s3_deprecation(
        "POST /sandboxes/{id}/rollback",
        requested_backend.as_deref(),
        &mut headers,
    );

    Ok((StatusCode::OK, headers, Json(resp)))
}
