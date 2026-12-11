// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

//! Template handlers — thin forwarder to CubeMaster `/cube/template*` endpoints.

use axum::{
    extract::{Path, Query, State},
    http::{HeaderMap, HeaderValue, StatusCode},
    response::IntoResponse,
    Json,
};
use serde::Deserialize;

use crate::{
    error::{AppError, AppResult},
    models::{
        ApiError, CreateTemplateRequest, ListTemplatesQuery, RebuildTemplateRequest,
        SetTemplateAliasRequest, TemplateAliasLookupResponse, TemplateBuildJob,
        TemplateBuildStatus, TemplateCompatAdoptResponseView, TemplateCompatMatrixView,
        TemplateDetail, TemplateSummary,
    },
    state::AppState,
};

// ─── GET /templates ───────────────────────────────────────────────────────────

#[utoipa::path(
    get,
    path = "/templates",
    params(ListTemplatesQuery),
    responses(
        (status = 200, description = "Template list", body = [TemplateSummary]),
        (status = 404, description = "Template endpoint unavailable", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn list_templates(
    State(state): State<AppState>,
    Query(_params): Query<ListTemplatesQuery>,
) -> AppResult<impl IntoResponse> {
    let items = state.services.templates.list_templates().await?;
    Ok((StatusCode::OK, Json(items)))
}

// ─── GET /templates/:templateID ───────────────────────────────────────────────

#[utoipa::path(
    get,
    path = "/templates/{templateID}",
    params(
        ("templateID" = String, Path, description = "Template identifier")
    ),
    responses(
        (status = 200, description = "Template detail", body = TemplateDetail),
        (status = 404, description = "Template not found", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn get_template(
    State(state): State<AppState>,
    Path(template_id): Path<String>,
) -> AppResult<impl IntoResponse> {
    let detail = state.services.templates.get_template(&template_id).await?;
    Ok((StatusCode::OK, Json(detail)))
}

// ─── GET /templates/aliases/:alias ───────────────────────────────────────────

#[utoipa::path(
    get,
    path = "/templates/aliases/{alias}",
    params(
        ("alias" = String, Path, description = "Template alias")
    ),
    responses(
        (status = 200, description = "Template alias lookup", body = TemplateAliasLookupResponse),
        (status = 400, description = "Invalid alias", body = ApiError),
        (status = 404, description = "Template alias not found", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn get_template_by_alias(
    State(state): State<AppState>,
    Path(alias): Path<String>,
) -> AppResult<impl IntoResponse> {
    let out = state
        .services
        .templates
        .get_template_by_alias(&alias)
        .await?;
    Ok((StatusCode::OK, Json(out)))
}

// ─── GET /templates/compat ────────────────────────────────────────────────────

#[utoipa::path(
    get,
    path = "/templates/compat",
    responses(
        (status = 200, description = "Template compatibility matrix", body = TemplateCompatMatrixView),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn template_compat(State(state): State<AppState>) -> AppResult<impl IntoResponse> {
    let matrix = state.services.templates.compat_matrix().await?;
    Ok((StatusCode::OK, Json(matrix)))
}

// ─── POST /templates/compat/:templateID/adopt-baseline ────────────────────────

#[utoipa::path(
    post,
    path = "/templates/compat/{templateID}/adopt-baseline",
    params(
        ("templateID" = String, Path, description = "Template identifier")
    ),
    responses(
        (status = 200, description = "Adopted UNKNOWN replicas to current baseline", body = TemplateCompatAdoptResponseView),
        (status = 404, description = "Template not found", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn adopt_template_compat_baseline(
    State(state): State<AppState>,
    Path(template_id): Path<String>,
) -> AppResult<impl IntoResponse> {
    let updated = state
        .services
        .templates
        .adopt_compat_baseline(template_id)
        .await?;
    Ok((
        StatusCode::OK,
        Json(TemplateCompatAdoptResponseView { updated }),
    ))
}

// ─── POST /templates ──────────────────────────────────────────────────────────

#[utoipa::path(
    post,
    path = "/templates",
    request_body = CreateTemplateRequest,
    responses(
        (status = 202, description = "Template build job accepted", body = TemplateBuildJob),
        (status = 400, description = "Invalid request (bad alias, missing image, etc.)", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn create_template(
    State(state): State<AppState>,
    Json(body): Json<CreateTemplateRequest>,
) -> AppResult<impl IntoResponse> {
    let job = state.services.templates.create_template(body).await?;
    Ok((StatusCode::ACCEPTED, Json(job)))
}

// ─── POST /templates/:templateID (rebuild) ────────────────────────────────────

#[utoipa::path(
    post,
    path = "/templates/{templateID}",
    params(
        ("templateID" = String, Path, description = "Template identifier")
    ),
    request_body = RebuildTemplateRequest,
    responses(
        (status = 202, description = "Rebuild job accepted", body = TemplateBuildJob),
        (status = 404, description = "Template not found", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn rebuild_template(
    State(state): State<AppState>,
    Path(template_id): Path<String>,
    Json(body): Json<RebuildTemplateRequest>,
) -> AppResult<impl IntoResponse> {
    let job = state
        .services
        .templates
        .rebuild_template(template_id, body)
        .await?;
    Ok((StatusCode::ACCEPTED, Json(job)))
}

// ─── PATCH /templates/:templateID ─────────────────────────────────────────────

#[utoipa::path(
    patch,
    path = "/templates/{templateID}",
    params(
        ("templateID" = String, Path, description = "Template identifier")
    ),
    responses(
        (status = 501, description = "Not implemented; use POST /templates/{id} to rebuild", body = ApiError)
    )
)]
pub async fn update_template(
    State(_): State<AppState>,
    Path(_template_id): Path<String>,
    _body: Json<serde_json::Value>,
) -> AppResult<impl IntoResponse> {
    // CubeMaster exposes no dedicated PATCH; clients should use POST
    // /templates/:id (rebuild) or DELETE + re-create.
    Err::<(), _>(AppError::NotImplemented(
        "template metadata update is not supported; use POST /templates/{id} to rebuild"
            .to_string(),
    ))
}

// ─── PUT /templates/:templateID/alias ────────────────────────────────────────

#[utoipa::path(
    put,
    path = "/templates/{templateID}/alias",
    params(
        ("templateID" = String, Path, description = "Template identifier or current alias")
    ),
    request_body = SetTemplateAliasRequest,
    responses(
        (status = 200, description = "Alias updated", body = TemplateDetail),
        (status = 400, description = "Invalid alias, or alias requested on a snapshot (not applicable)", body = ApiError),
        (status = 404, description = "Template not found", body = ApiError),
        (status = 409, description = "Template is not READY, or concurrent alias claim conflict; retry may succeed", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn set_template_alias(
    State(state): State<AppState>,
    Path(template_id): Path<String>,
    Json(body): Json<SetTemplateAliasRequest>,
) -> AppResult<impl IntoResponse> {
    // Forward the raw body; normalization (trim, empty->None) lives in the
    // service layer so it is the single boundary for all callers.
    let detail = state
        .services
        .templates
        .set_template_alias(&template_id, body.alias.as_deref())
        .await?;
    Ok((StatusCode::OK, Json(detail)))
}

// ─── DELETE /templates/:templateID ────────────────────────────────────────────

#[derive(Debug, Deserialize, Default)]
pub struct DeleteTemplateQuery {
    #[serde(default)]
    pub instance_type: Option<String>,
    #[serde(default)]
    pub sync: Option<bool>,
    #[serde(default)]
    pub snapshot_only: Option<bool>,
}

#[utoipa::path(
    delete,
    path = "/templates/{templateID}",
    params(
        ("templateID" = String, Path, description = "Template or snapshot identifier, alias, or snapshot name"),
        ("instance_type" = Option<String>, Query, description = "CubeMaster instance_type filter"),
        ("sync" = Option<bool>, Query, description = "Wait for the delete to finish before returning; nodes unreachable past the 15-minute grace period are still cleaned in the background"),
        ("snapshot_only" = Option<bool>, Query, description = "Only match snapshots by id or name; a miss is 404 and never deletes a template")
    ),
    responses(
        (status = 204, description = "Template or snapshot deleted; data on nodes unreachable past the 15-minute grace period is cleaned in the background once they return"),
        (status = 400, description = "Invalid snapshot deletion request", body = ApiError),
        (status = 404, description = "Template or snapshot not found", body = ApiError),
        (status = 409, description = "A snapshot operation is in progress or the name matches multiple snapshots or both a snapshot and a template alias", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError),
        (status = 503, description = "The control plane is temporarily unavailable for snapshot deletion", body = ApiError,
            headers(("Retry-After" = u64, description = "Seconds to wait before retrying"))
        )
    )
)]
pub async fn delete_template(
    State(state): State<AppState>,
    Path(template_id): Path<String>,
    Query(params): Query<DeleteTemplateQuery>,
) -> AppResult<impl IntoResponse> {
    // Both branches return `204 No Content` so callers see a single, REST-
    // conventional response shape regardless of whether `templateID`
    // resolves to a snapshot or a regular template (Bug 2).  The snapshot
    // branch additionally exposes the operation id via a response header so
    // audit trails / debugging can still correlate the deletion with its
    // CubeMaster job, but no body is returned.
    // Route by snapshot id/name; an alias matching both a template and a snapshot is a 409.
    // With `snapshot_only` the lookup is snapshot-only and never reaches templates.
    let target = if params.snapshot_only.unwrap_or(false) {
        Some(state.services.snapshots.resolve_only(&template_id).await?)
    } else {
        state
            .services
            .resolve_snapshot_delete_target(&template_id)
            .await?
    };
    if let Some(snapshot_id) = target {
        let resp = state.services.snapshots.delete(&snapshot_id).await?;
        let mut headers = HeaderMap::new();
        if let Ok(value) = HeaderValue::from_str(&resp.operation_id) {
            headers.insert("x-operation-id", value);
        }
        return Ok((StatusCode::NO_CONTENT, headers).into_response());
    }
    // Alias resolution happens at the CubeMaster layer (deleteTemplate
    // calls resolveTemplateIdentifierFn). CubeAPI no longer performs
    // AgentHub reverse-sync (removed when this branch was rebased onto
    // master, which includes the #984 refactoring).
    state
        .services
        .templates
        .delete_template(template_id.clone(), params.instance_type, params.sync)
        .await?;
    Ok(StatusCode::NO_CONTENT.into_response())
}

// ─── POST /templates/:templateID/builds/:buildID ──────────────────────────────

#[utoipa::path(
    post,
    path = "/templates/{templateID}/builds/{buildID}",
    params(
        ("templateID" = String, Path, description = "Template identifier"),
        ("buildID" = String, Path, description = "Build identifier")
    ),
    responses(
        (status = 202, description = "Build started", body = TemplateBuildJob),
        (status = 404, description = "Template or build not found", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn start_template_build(
    State(state): State<AppState>,
    Path((template_id, _build_id)): Path<(String, String)>,
) -> AppResult<impl IntoResponse> {
    let job = state
        .services
        .templates
        .start_template_build(template_id)
        .await?;
    Ok((StatusCode::ACCEPTED, Json(job)))
}

// ─── GET /templates/:templateID/builds/:buildID/status ────────────────────────

#[derive(Debug, Deserialize)]
pub struct BuildStatusQuery {
    #[serde(default)]
    #[allow(dead_code)]
    pub logs_offset: i32,
}

#[utoipa::path(
    get,
    path = "/templates/{templateID}/builds/{buildID}/status",
    params(
        ("templateID" = String, Path, description = "Template identifier"),
        ("buildID" = String, Path, description = "Build identifier")
    ),
    responses(
        (status = 200, description = "Build status", body = TemplateBuildStatus),
        (status = 404, description = "Template or build not found", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn get_template_build_status(
    State(state): State<AppState>,
    Path((template_id, build_id)): Path<(String, String)>,
    Query(_params): Query<BuildStatusQuery>,
) -> AppResult<impl IntoResponse> {
    let out = state
        .services
        .templates
        .get_template_build_status(&template_id, &build_id)
        .await?;
    Ok((StatusCode::OK, Json(out)))
}

// ─── GET /templates/:templateID/builds/:buildID/logs ─────────────────────────

#[derive(Debug, Default, Deserialize)]
#[serde(default)]
pub struct BuildLogsQuery {
    pub offset: u32,
    pub limit: Option<u32>,
    pub since: u64,
    pub follow: u8,
    pub level: String,
    pub component: String,
    pub node: String,
}

impl BuildLogsQuery {
    fn params(&self) -> AppResult<Vec<(&'static str, String)>> {
        let limit = self.limit.unwrap_or(100);
        if !(1..=500).contains(&limit)
            || self.offset > 100_000
            || self.since > i64::MAX as u64
            || (self.since != 0 && self.offset != 0)
            || self.follow > 1
        {
            return Err(AppError::BadRequest("invalid build log pagination".into()));
        }
        Ok(vec![
            ("limit", limit.to_string()),
            ("offset", self.offset.to_string()),
            ("since", self.since.to_string()),
            ("component", self.component.clone()),
            ("level", self.level.clone()),
            ("node", self.node.clone()),
        ])
    }
}

#[utoipa::path(
    get,
    path = "/templates/{templateID}/builds/{buildID}/logs",
    params(
        ("templateID" = String, Path, description = "Template identifier"),
        ("buildID" = String, Path, description = "Build identifier"),
        ("since" = Option<u64>, Query, description = "Exclusive event cursor"),
        ("limit" = Option<u32>, Query, description = "Page size, 1 to 500"),
        ("offset" = Option<u32>, Query, description = "Initial offset, mutually exclusive with since"),
        ("component" = Option<String>, Query), ("node" = Option<String>, Query), ("level" = Option<String>, Query),
        ("follow" = Option<u8>, Query, description = "1 streams pages as server-sent events for up to 2 minutes")
    ),
    responses(
        (status = 200, description = "Build logs (JSON or SSE)"),
        (status = 404, description = "Build not found", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn get_template_build_logs(
    State(state): State<AppState>,
    Path((template_id, build_id)): Path<(String, String)>,
    Query(query): Query<BuildLogsQuery>,
) -> AppResult<impl IntoResponse> {
    use axum::response::sse::{Event, KeepAlive, Sse};
    use futures::StreamExt;
    use std::time::Duration;

    const POLL_INTERVAL: Duration = Duration::from_secs(2);
    const MAX_FOLLOW: Duration = Duration::from_secs(120);

    let service = state.services.templates;
    let first = service
        .get_template_build_logs(&template_id, &build_id, &query.params()?)
        .await?;
    if query.follow == 0 {
        return Ok(Json(first).into_response());
    }
    // No detached polling task: dropping the response cancels the next read.
    let pages = futures::stream::unfold(
        Some((service, template_id, build_id, query, Some(first), false)),
        |state| async move {
            let (service, tid, bid, mut q, first, wait) = state?;
            if wait {
                tokio::time::sleep(POLL_INTERVAL).await;
            }
            let page = if let Some(page) = first {
                page
            } else {
                let params = q.params().ok()?;
                match service.get_template_build_logs(&tid, &bid, &params).await {
                    Ok(page) => page,
                    Err(_) => {
                        return Some((
                            Ok::<_, std::convert::Infallible>(
                                Event::default()
                                    .event("error")
                                    .data("build logs unavailable"),
                            ),
                            None,
                        ))
                    }
                }
            };
            let next = page["nextCursor"].as_u64()?;
            let more = page["hasMore"].as_bool().unwrap_or(false);
            if more && next <= q.since {
                return None;
            }
            if next > q.since {
                q.offset = 0;
            }
            q.since = next;
            let done = !more && page["status"] != "building";
            let event = Event::default()
                .event("build")
                .id(next.to_string())
                .data(page.to_string());
            let next_state = (!done).then_some((service, tid, bid, q, None, !more));
            Some((Ok(event), next_state))
        },
    )
    // Bound even a pending Master read. Clients can resume with the last cursor.
    .take_until(tokio::time::sleep(MAX_FOLLOW));
    Ok(Sse::new(pages)
        .keep_alive(KeepAlive::default())
        .into_response())
}

#[cfg(test)]
mod build_logs_tests {
    use super::*;
    use crate::{
        config::ServerConfig,
        logging::{arc, noop::NoopLogger},
        services::test_support::serve,
    };
    use axum::{routing::get, Router};
    use axum_test::TestServer;
    use serde_json::{json, Value};
    use std::collections::HashMap;

    async fn logs(Query(q): Query<HashMap<String, String>>) -> Json<Value> {
        assert_eq!(q["limit"], "1");
        assert_eq!(q["component"], "container");
        assert_eq!(q["level"], "error");
        assert_eq!(q["node"], "192.0.2.1");
        let first = q["since"] == "0";
        let cursor = if first {
            7
        } else {
            assert_eq!(q["since"], "7");
            12
        };
        Json(
            json!({"ret":{"ret_code":200,"ret_msg":"success"},"templateID":"tpl","buildID":"b",
            "status":"error","events":[{"cursor":cursor}],"lines":["diagnostic"],
            "nextCursor":cursor,"hasMore":first,"availability":"available"}),
        )
    }

    async fn server() -> TestServer {
        let master=Router::new().route("/cube/template/build/b/logs",get(logs))
            .route("/cube/template/build/b/status",get(||async { Json(json!({
               "ret":{"ret_code":200,"ret_msg":"success"},"template_id":"tpl","build_id":"b",
               "status":"error","diagnostics":{"hint":"check the shebang"}
            }))}));
        let state = AppState::new(
            ServerConfig {
                cubemaster_url: serve(master).await,
                ..Default::default()
            },
            arc(NoopLogger),
        )
        .await;
        TestServer::new(crate::routes::build_router(state)).unwrap()
    }

    const URL: &str = "/templates/tpl/builds/b/logs";
    const FILTERS: &str = "limit=1&component=container&level=error&node=192.0.2.1";

    #[tokio::test]
    async fn logs_and_status_are_scoped_and_keep_compatibility() {
        let server = server().await;
        let response = server.get(URL).add_raw_query_param(FILTERS).await;
        assert_eq!(
            response.status_code(),
            StatusCode::OK,
            "{}",
            response.text()
        );
        let page = response.json::<Value>();
        assert_eq!(page["lines"][0], "diagnostic");
        assert_eq!(page["events"][0]["cursor"], 7);
        assert!(page.get("ret").is_none());
        let status = server
            .get("/templates/tpl/builds/b/status")
            .await
            .json::<Value>();
        assert_eq!(status["diagnostics"]["hint"], "check the shebang");
        for wrong in [
            URL.replace("/tpl/", "/wrong/"),
            "/templates/wrong/builds/b/status".to_string(),
        ] {
            assert_eq!(
                server
                    .get(&wrong)
                    .add_raw_query_param(FILTERS)
                    .await
                    .status_code(),
                StatusCode::NOT_FOUND
            );
        }
        for invalid in ["since=1&offset=1", "limit=501", "limit=0", "follow=2"] {
            assert_eq!(
                server
                    .get(URL)
                    .add_raw_query_param(invalid)
                    .await
                    .status_code(),
                StatusCode::BAD_REQUEST
            );
        }
    }

    #[tokio::test]
    async fn follow_drains_terminal_pages_once() {
        let server = server().await;
        let response = server
            .get(URL)
            .add_raw_query_param(FILTERS)
            .add_query_param("follow", "1")
            .await;
        assert_eq!(
            response.status_code(),
            StatusCode::OK,
            "{}",
            response.text()
        );
        let body = response.text();
        assert_eq!(body.matches("event: build").count(), 2);
        assert_eq!(body.matches("id: 7").count(), 1);
        assert_eq!(body.matches("id: 12").count(), 1);
    }
}

/// Inspect each replica independently. Allocation includes shared CoW extents,
/// is not exclusive or reclaimable, and must not be summed across templates.
#[utoipa::path(
    get,
    path = "/templates/{templateID}/replicas/storage",
    security(("apiKeyAuth" = []), ("bearerAuth" = [])),
    params(("templateID" = String, Path, description = "Template identifier or alias")),
    responses(
        (status = 200, description = "Per-replica storage, including partial node failures. Unsupported sizes are null.", body = crate::models::TemplateReplicaStorage),
        (status = 401, description = "Authentication required", body = ApiError),
        (status = 404, description = "Template not found", body = ApiError),
        (status = 500, description = "Unexpected backend error", body = ApiError)
    )
)]
pub async fn get_template_replica_storage(
    State(state): State<AppState>,
    Path(template_id): Path<String>,
) -> AppResult<impl IntoResponse> {
    let result = state
        .services
        .templates
        .get_template_replica_storage(&template_id)
        .await?;
    Ok((StatusCode::OK, Json(result)))
}
