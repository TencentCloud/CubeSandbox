// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//
// Volume API handlers — aligned with the E2B openapi.yml `/volumes` spec.
// Each handler delegates to VolumeService which in turn calls CubeMaster.

use axum::{
    extract::{rejection::JsonRejection, Path, State},
    http::{header, StatusCode, Uri},
    response::IntoResponse,
    Json,
};

use crate::{
    error::{AppError, AppResult},
    models::{
        ApiError, NewVolume, NewVolumeV2, Volume, VolumeAndToken, VolumeContentRequest,
        VolumeContentUrls, VolumeDetails, MAX_VOLUME_NAME_LEN, MAX_VOLUME_PRIVATE_DATA_LEN,
    },
    state::AppState,
};

// ── GET /volumes ──────────────────────────────────────────────────────────

/// List all volumes.
///
/// Returns `200 OK` with `[Volume]` on success.
#[utoipa::path(
    get,
    path = "/volumes",
    responses(
        (status = 200, description = "Successfully listed all volumes",  body = [Volume]),
        (status = 401, description = "Authentication error",              body = ApiError),
        (status = 500, description = "Server error",                      body = ApiError),
    ),
    security(("apiKeyAuth" = []))
)]
pub async fn list_volumes(State(state): State<AppState>) -> AppResult<impl IntoResponse> {
    tracing::debug!("list_volumes");
    let items = state.services.volumes.list().await?;
    Ok((StatusCode::OK, Json(items)))
}

// ── POST /volumes ─────────────────────────────────────────────────────────

/// Create a new volume.
///
/// Returns `201 Created` with `VolumeAndToken` on success.
#[utoipa::path(
    post,
    path = "/volumes",
    request_body = NewVolume,
    responses(
        (status = 201, description = "Successfully created a new volume", body = VolumeAndToken),
        (status = 400, description = "Bad request",                        body = ApiError),
        (status = 401, description = "Authentication error",               body = ApiError),
        (status = 500, description = "Server error",                       body = ApiError),
    ),
    security(("apiKeyAuth" = []))
)]
pub async fn create_volume(
    State(state): State<AppState>,
    Json(body): Json<NewVolume>,
) -> AppResult<impl IntoResponse> {
    tracing::debug!(name = %body.name, driver = ?body.driver, "create_volume");
    validate_volume_name(&body)?;
    let vol = state
        .services
        .volumes
        .create(body.name, body.driver)
        .await?;
    tracing::info!(volume_id = %vol.volume_id, "create_volume: success");
    Ok((StatusCode::CREATED, Json(vol)))
}

/// Create a volume with opaque plugin input. Query, delete and mount it through
/// the existing volume APIs using the returned volumeID.
#[utoipa::path(
    post,
    path = "/v2/volumes",
    request_body = NewVolumeV2,
    responses(
        (status = 201, description = "Successfully created a new volume", body = VolumeAndToken),
        (status = 400, description = "Bad request", body = ApiError),
        (status = 401, description = "Authentication error", body = ApiError),
        (status = 500, description = "Server error", body = ApiError),
    ),
    security(("apiKeyAuth" = []))
)]
pub async fn create_volume_v2(
    State(state): State<AppState>,
    body: Result<Json<NewVolumeV2>, JsonRejection>,
) -> AppResult<impl IntoResponse> {
    // Keep malformed private_data values out of parser error responses.
    let Json(body) = match body {
        Ok(body) => body,
        Err(rejection) => {
            let status = match rejection {
                JsonRejection::JsonDataError(_) | JsonRejection::JsonSyntaxError(_) => {
                    StatusCode::BAD_REQUEST
                }
                _ => rejection.status(),
            };
            return Ok((
                status,
                Json(ApiError::new(status.as_u16() as i32, "invalid request")),
            )
                .into_response());
        }
    };
    tracing::debug!(name = %body.base.name, driver = ?body.base.driver, "create_volume_v2");
    validate_volume_name(&body.base)?;

    if let Some(private_data) = &body.private_data {
        if private_data.len() > MAX_VOLUME_PRIVATE_DATA_LEN {
            return Err(AppError::BadRequest(format!(
                "private_data exceeds max length {MAX_VOLUME_PRIVATE_DATA_LEN}"
            )));
        }
        if private_data.contains('\0') {
            return Err(AppError::BadRequest(
                "private_data must not contain NUL".to_string(),
            ));
        }
        if private_data.chars().any(|character| character > '\u{FFFF}') {
            return Err(AppError::BadRequest(
                "private_data must not contain characters outside the BMP".to_string(),
            ));
        }
    }

    let vol = state
        .services
        .volumes
        .create_with_private_data(body.base.name, body.base.driver, body.private_data)
        .await?;

    tracing::info!(volume_id = %vol.volume_id, "create_volume_v2: success");
    Ok((StatusCode::CREATED, Json(vol)).into_response())
}

fn validate_volume_name(body: &NewVolume) -> AppResult<()> {
    if !body.name.is_empty() && !body.name_is_valid() {
        return Err(AppError::BadRequest(format!(
            "volume name must match ^[a-zA-Z0-9_-]+$ and be at most {MAX_VOLUME_NAME_LEN} characters"
        )));
    }
    Ok(())
}

/// Require the raw request path to match the decoded `volume_id` verbatim.
///
/// `unified_auth` forwards `request.uri().path()` without percent-decoding,
/// whereas Axum's `Path` extractor percent-decodes `:volumeID`. Valid volume
/// IDs only use unreserved URI characters (`[A-Za-z0-9_-]`), so any
/// percent-encoded form (for example `/volumes/%76ol-1/content-url`) is
/// non-canonical and is rejected so the auth callback and CubeMaster always
/// see the exact same volume ID.
fn ensure_canonical_volume_path(uri: &Uri, volume_id: &str, suffix: &str) -> AppResult<()> {
    let expected = format!("/volumes/{volume_id}{suffix}");
    if uri.path() != expected {
        return Err(AppError::BadRequest(
            "volumeID must not be percent-encoded".to_string(),
        ));
    }
    Ok(())
}

// ── GET /volumes/{volumeID} ───────────────────────────────────────────────

/// Get info for a single volume (includes auth token).
///
/// Returns `200 OK` with `VolumeDetails` on success.
#[utoipa::path(
    get,
    path = "/volumes/{volumeID}",
    params(
        ("volumeID" = String, Path, description = "Identifier of the volume")
    ),
    responses(
        (status = 200, description = "Successfully retrieved a volume", body = VolumeDetails),
        (status = 400, description = "Bad request",                     body = ApiError),
        (status = 401, description = "Authentication error",            body = ApiError),
        (status = 404, description = "Not found",                       body = ApiError),
        (status = 500, description = "Server error",                    body = ApiError),
    ),
    security(("apiKeyAuth" = []))
)]
pub async fn get_volume(
    State(state): State<AppState>,
    uri: Uri,
    Path(volume_id): Path<String>,
) -> AppResult<impl IntoResponse> {
    ensure_canonical_volume_path(&uri, &volume_id, "")?;
    tracing::debug!(volume_id = %volume_id, "get_volume");
    let vol = state.services.volumes.get(&volume_id).await?;
    Ok((StatusCode::OK, Json(vol)))
}

// ── POST /volumes/{volumeID}/content-url ──────────────────────────────────

/// Presign object-store URLs for reading one volume path.
///
/// The client sends the returned URLs to the object store itself.
#[utoipa::path(
    post,
    path = "/volumes/{volumeID}/content-url",
    params(
        ("volumeID" = String, Path, description = "Identifier of the volume")
    ),
    request_body = VolumeContentRequest,
    responses(
        (status = 200, description = "Presigned URLs", body = VolumeContentUrls),
        (status = 400, description = "Bad request", body = ApiError),
        (status = 401, description = "Authentication error", body = ApiError),
        (status = 404, description = "Not found", body = ApiError),
        (status = 429, description = "Too many requests", body = ApiError),
        (status = 500, description = "Server error", body = ApiError),
        (status = 501, description = "Volume driver does not support content access", body = ApiError),
    ),
    security(("apiKeyAuth" = []))
)]
pub async fn volume_content_url(
    State(state): State<AppState>,
    uri: Uri,
    Path(volume_id): Path<String>,
    Json(body): Json<VolumeContentRequest>,
) -> AppResult<impl IntoResponse> {
    ensure_canonical_volume_path(&uri, &volume_id, "/content-url")?;
    tracing::debug!(volume_id = %volume_id, op = %body.op, "volume_content_url");
    let urls = state
        .services
        .volumes
        .content_url(&volume_id, &body)
        .await?;
    Ok((
        StatusCode::OK,
        [(header::CACHE_CONTROL, "no-store")],
        Json(urls),
    ))
}

// ── DELETE /volumes/{volumeID} ────────────────────────────────────────────

/// Delete a volume.
///
/// Returns `204 No Content` on success.
#[utoipa::path(
    delete,
    path = "/volumes/{volumeID}",
    params(
        ("volumeID" = String, Path, description = "Identifier of the volume")
    ),
    responses(
        (status = 204, description = "Successfully deleted a volume"),
        (status = 400, description = "Bad request",          body = ApiError),
        (status = 401, description = "Authentication error", body = ApiError),
        (status = 404, description = "Not found",            body = ApiError),
        (status = 500, description = "Server error",         body = ApiError),
    ),
    security(("apiKeyAuth" = []))
)]
pub async fn delete_volume(
    State(state): State<AppState>,
    uri: Uri,
    Path(volume_id): Path<String>,
) -> AppResult<impl IntoResponse> {
    ensure_canonical_volume_path(&uri, &volume_id, "")?;
    tracing::debug!(volume_id = %volume_id, "delete_volume");
    state.services.volumes.delete(&volume_id).await?;
    Ok(StatusCode::NO_CONTENT)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        config::ServerConfig,
        logging::{arc, noop::NoopLogger},
    };
    use axum::{
        routing::{get, post},
        Router,
    };
    use axum_test::TestServer;
    use serde_json::{json, Value};
    use std::sync::{Arc, Mutex};

    type Requests = Arc<Mutex<Vec<Value>>>;

    #[tokio::test]
    async fn legacy_create_ignores_plugin_input() {
        let (server, requests) = volume_server().await;
        for input in [
            json!({"marker": "private-data-sentinel"}),
            json!("x".repeat(1025)),
        ] {
            let response = server
                .post("/volumes")
                .json(&json!({"name": "vol-private-data", "driver": "s3", "private_data": input}))
                .await;
            assert_eq!(response.status_code(), StatusCode::CREATED);
            let request = requests.lock().unwrap().pop().unwrap();
            assert_eq!(request["name"], "vol-private-data");
            assert_eq!(request["driver"], "s3");
            assert!(request.get("private_data").is_none());
        }
    }

    #[test]
    fn volume_openapi_preserves_legacy_schema() {
        let document = serde_json::to_value(crate::openapi::build_openapi()).unwrap();
        let properties = document["components"]["schemas"]["NewVolume"]["properties"]
            .as_object()
            .unwrap();
        assert_eq!(properties.len(), 2);
        assert!(properties.contains_key("name"));
        assert!(properties.contains_key("driver"));
        assert_eq!(
            document["paths"]["/volumes"]["post"]["requestBody"]["content"]["application/json"]
                ["schema"]["$ref"],
            "#/components/schemas/NewVolume"
        );
        assert_eq!(
            document["paths"]["/v2/volumes"]["post"]["requestBody"]["content"]["application/json"]
                ["schema"]["$ref"],
            "#/components/schemas/NewVolumeV2"
        );
        assert_eq!(
            document["paths"]["/volumes"]["post"]["responses"]["201"],
            document["paths"]["/v2/volumes"]["post"]["responses"]["201"]
        );
        assert_eq!(
            document["paths"]["/volumes/{volumeID}"]["get"]["responses"]["200"]["content"]
                ["application/json"]["schema"]["$ref"],
            "#/components/schemas/VolumeDetails"
        );
    }

    #[tokio::test]
    async fn single_volume_get_forwards_master_admission_state() {
        for diagnostic in [false, true] {
            let mut volume = json!({"volumeID": "v1", "name": "v1", "token": "test-token"});
            let mut expected = volume.clone();
            if diagnostic {
                volume["in_flight_creates"] = json!(2);
                volume["deleting"] = json!(false);
                volume["delete_retryable"] = json!(true);
                expected["in_flight_creates"] = json!(2);
                expected["deleting"] = json!(false);
            }
            let (server, _) = volume_server_with_master_response(
                None,
                StatusCode::OK,
                json!({"ret": {"ret_code": 0, "ret_msg": "ok"}, "volume": volume}),
            )
            .await;
            let response = server.get("/volumes/v1").await;
            assert_eq!(response.status_code(), StatusCode::OK);
            assert_eq!(response.json::<Value>(), expected);

            let response = server.post("/volumes").json(&json!({"name": "v1"})).await;
            assert_eq!(response.status_code(), StatusCode::CREATED);
            assert_eq!(
                response.json::<Value>(),
                json!({"volumeID": "v1", "name": "v1", "token": "test-token"})
            );
        }
    }

    #[tokio::test]
    async fn content_url_forwards_the_request_and_maps_refusals() {
        let (server, requests) = volume_server_with_master_response(
            None,
            StatusCode::OK,
            json!({"ret": {"ret_code": 0, "ret_msg": "ok"}, "urls": {"file": "https://s3.example.com/b/k?sig"}, "expires_at": 42}),
        )
        .await;
        let response = server
            .post("/volumes/v1/content-url")
            .json(&json!({"op": "read", "path": "/a.txt"}))
            .await;
        assert_eq!(response.status_code(), StatusCode::OK);
        assert_eq!(response.header("cache-control"), "no-store");
        assert_eq!(
            response.json::<Value>(),
            json!({"urls": {"file": "https://s3.example.com/b/k?sig"}, "expiresAt": 42})
        );
        assert_eq!(
            requests.lock().unwrap().pop().unwrap(),
            json!({"op": "read", "path": "/a.txt"})
        );

        for (ret_code, status) in [
            (130501, StatusCode::NOT_IMPLEMENTED),
            (130429, StatusCode::TOO_MANY_REQUESTS),
        ] {
            let (server, _) = volume_server_with_master_response(
                None,
                StatusCode::OK,
                json!({"ret": {"ret_code": ret_code, "ret_msg": "refused"}}),
            )
            .await;
            let response = server
                .post("/volumes/v1/content-url")
                .json(&json!({"op": "read", "path": "/a.txt"}))
                .await;
            assert_eq!(response.status_code(), status);
        }
    }

    #[tokio::test]
    async fn content_url_is_rate_limited_with_auth() {
        let (server, _) = volume_server_with_config(
            ServerConfig {
                cube_api_key: Some("key".to_string()),
                rate_limit_write_per_sec: Some(1),
                ..ServerConfig::default()
            },
            StatusCode::OK,
            json!({"ret": {"ret_code": 0, "ret_msg": "ok"}, "urls": {"file": "https://s3.example.com/b/k?sig"}, "expires_at": 42}),
        )
        .await;
        let sign = || {
            server
                .post("/volumes/v1/content-url")
                .add_header(
                    axum::http::HeaderName::from_static("x-api-key"),
                    axum::http::HeaderValue::from_static("key"),
                )
                .json(&json!({"op": "read", "path": "/a.txt"}))
        };
        assert_eq!(sign().await.status_code(), StatusCode::OK);
        assert_eq!(sign().await.status_code(), StatusCode::TOO_MANY_REQUESTS);
    }

    #[tokio::test]
    async fn content_url_callback_auth_enforces_per_volume_access() {
        use axum::http::HeaderMap;

        let seen: Arc<Mutex<Vec<(Option<String>, Option<String>, String, String)>>> =
            Arc::new(Mutex::new(Vec::new()));
        let seen_for_cb = seen.clone();
        let cb_listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let cb_addr = cb_listener.local_addr().unwrap();
        let cb_app = Router::new().route(
            "/verify",
            post(move |headers: HeaderMap| {
                let seen = seen_for_cb.clone();
                async move {
                    let bearer = headers
                        .get("authorization")
                        .and_then(|v| v.to_str().ok())
                        .map(str::to_owned);
                    let api_key = headers
                        .get("x-api-key")
                        .and_then(|v| v.to_str().ok())
                        .map(str::to_owned);
                    let path = headers
                        .get("x-request-path")
                        .and_then(|v| v.to_str().ok())
                        .unwrap_or_default()
                        .to_string();
                    let method = headers
                        .get("x-request-method")
                        .and_then(|v| v.to_str().ok())
                        .unwrap_or_default()
                        .to_string();
                    seen.lock().unwrap().push((
                        bearer.clone(),
                        api_key.clone(),
                        method.clone(),
                        path.clone(),
                    ));

                    let caller = bearer
                        .as_deref()
                        .and_then(|v| v.strip_prefix("Bearer "))
                        .or(api_key.as_deref())
                        .unwrap_or_default();
                    let allowed = matches!(
                        (caller, method.as_str(), path.as_str()),
                        ("alice-key", "POST", "/volumes/vol-alice/content-url")
                            | ("bob-key", "POST", "/volumes/vol-bob/content-url")
                    );
                    if allowed {
                        StatusCode::OK
                    } else {
                        StatusCode::FORBIDDEN
                    }
                }
            }),
        );
        tokio::spawn(async move { axum::serve(cb_listener, cb_app).await.unwrap() });

        let (server, requests) = volume_server_with_config(
            ServerConfig {
                auth_callback_url: Some(format!("http://{cb_addr}/verify")),
                ..ServerConfig::default()
            },
            StatusCode::OK,
            json!({"ret": {"ret_code": 0, "ret_msg": "ok"}, "urls": {"file": "https://s3.example.com/b/k?sig"}, "expires_at": 42}),
        )
        .await;

        // Missing credential is rejected before calling either callback or Master.
        let unauth = server
            .post("/volumes/vol-alice/content-url")
            .json(&json!({"op": "read", "path": "/a.txt"}))
            .await;
        assert_eq!(unauth.status_code(), StatusCode::UNAUTHORIZED);
        assert!(seen.lock().unwrap().is_empty());
        assert!(requests.lock().unwrap().is_empty());

        // Alice can read her own volume via X-API-Key.
        let ok = server
            .post("/volumes/vol-alice/content-url")
            .add_header(
                axum::http::HeaderName::from_static("x-api-key"),
                axum::http::HeaderValue::from_static("alice-key"),
            )
            .json(&json!({"op": "read", "path": "/a.txt"}))
            .await;
        assert_eq!(ok.status_code(), StatusCode::OK);
        assert_eq!(requests.lock().unwrap().len(), 1);

        // Alice is denied Bob's volume and Master is never invoked.
        let denied = server
            .post("/volumes/vol-bob/content-url")
            .add_header(
                axum::http::HeaderName::from_static("authorization"),
                axum::http::HeaderValue::from_static("Bearer alice-key"),
            )
            .json(&json!({"op": "read", "path": "/secret.txt"}))
            .await;
        assert_eq!(denied.status_code(), StatusCode::UNAUTHORIZED);
        assert_eq!(requests.lock().unwrap().len(), 1);

        // Verify exact headers forwarded to the callback.
        assert_eq!(
            *seen.lock().unwrap(),
            vec![
                (
                    None,
                    Some("alice-key".to_string()),
                    "POST".to_string(),
                    "/volumes/vol-alice/content-url".to_string(),
                ),
                (
                    Some("Bearer alice-key".to_string()),
                    None,
                    "POST".to_string(),
                    "/volumes/vol-bob/content-url".to_string(),
                ),
            ]
        );
    }

    #[tokio::test]
    async fn volume_routes_reject_percent_encoded_volume_id() {
        let (server, requests) = volume_server_with_master_response(
            None,
            StatusCode::OK,
            json!({"ret": {"ret_code": 0, "ret_msg": "ok"}, "urls": {"file": "https://s3.example.com/b/k?sig"}, "expires_at": 42}),
        )
        .await;

        for path in [
            "/volumes/%76ol-1/content-url",
            "/volumes/vol%2D1/content-url",
            "/volumes/vol%5F1/content-url",
        ] {
            let response = server
                .post(path)
                .json(&json!({"op": "read", "path": "/a.txt"}))
                .await;
            assert_eq!(
                response.status_code(),
                StatusCode::BAD_REQUEST,
                "path={path}"
            );
        }

        for response in [
            server.get("/volumes/%76ol-1").await,
            server.delete("/volumes/%76ol-1").await,
        ] {
            assert_eq!(response.status_code(), StatusCode::BAD_REQUEST);
        }

        assert!(
            requests.lock().unwrap().is_empty(),
            "percent-encoded volume IDs must never reach CubeMaster"
        );
    }

    /// A volume ID outside the allowed alphabet is a client mistake and must
    /// be reported as 400, not 500.
    ///
    /// `validate_volume_id` rejects these on the client side before any HTTP
    /// call is made, returning `CubeMasterError::InvalidPathParameter`. That is
    /// a standalone variant, not an `Api { ret_code }`, so the ret_code guards
    /// in `cm_err_to_app` never match it: without an explicit arm it fell
    /// through to `Internal` and answered 500. A 500 invites the client to
    /// retry a request that can never succeed and charges the server's
    /// success-rate SLI for the client's mistake. `sandboxes.rs` and
    /// `templates.rs` already map this variant to 400.
    #[tokio::test]
    async fn invalid_volume_id_is_a_bad_request_not_a_server_error() {
        let (server, requests) = volume_server().await;

        // Both cases are rejected by validate_volume_id, one on the alphabet
        // and one on the length bound, and neither is percent-encoded so the
        // canonical-path check passes them through to the ID validation.
        let too_long = "v".repeat(129);
        for volume_id in ["vol.1", too_long.as_str()] {
            for (label, response) in [
                ("GET", server.get(&format!("/volumes/{volume_id}")).await),
                (
                    "DELETE",
                    server.delete(&format!("/volumes/{volume_id}")).await,
                ),
                (
                    "POST content-url",
                    server
                        .post(&format!("/volumes/{volume_id}/content-url"))
                        .json(&json!({"op": "read", "path": "/a.txt"}))
                        .await,
                ),
            ] {
                // The status alone does not prove the client gets the standard
                // error shape rather than some other 400 path.
                assert_eq!(
                    response.status_code(),
                    StatusCode::BAD_REQUEST,
                    "{label} /volumes/{volume_id}"
                );
                let error: ApiError = response.json();
                assert_eq!(error.code, 400, "{label} /volumes/{volume_id}");
                assert!(
                    error.message.contains("invalid path parameter"),
                    "{label} /volumes/{volume_id} -> {}",
                    error.message
                );
            }
        }

        assert!(
            requests.lock().unwrap().is_empty(),
            "an invalid volume ID must be rejected before it reaches CubeMaster"
        );
    }

    // Exercise the public route, service, HTTP client and serialized Master
    // request together, without provisioning any external storage.
    async fn volume_server() -> (TestServer, Requests) {
        volume_server_with_key(None).await
    }

    async fn volume_server_with_key(key: Option<String>) -> (TestServer, Requests) {
        volume_server_with_master_response(
            key,
            StatusCode::OK,
            json!({
                "ret": {"ret_code": 0, "ret_msg": "ok"},
                "volume": {
                    "volumeID": "vol-private-data",
                    "name": "vol-private-data",
                    "token": "test-token",
                    "private_data": "plugin-state-B-sentinel"
                }
            }),
        )
        .await
    }

    async fn volume_server_with_master_response(
        key: Option<String>,
        status: StatusCode,
        response: Value,
    ) -> (TestServer, Requests) {
        volume_server_with_config(
            ServerConfig {
                cube_api_key: key,
                ..ServerConfig::default()
            },
            status,
            response,
        )
        .await
    }

    async fn volume_server_with_config(
        config: ServerConfig,
        status: StatusCode,
        response: Value,
    ) -> (TestServer, Requests) {
        async fn create(
            State((requests, status, response)): State<(Requests, StatusCode, Value)>,
            Json(body): Json<Value>,
        ) -> (StatusCode, Json<Value>) {
            requests.lock().unwrap().push(body);
            (status, Json(response))
        }

        let requests = Requests::default();
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let address = listener.local_addr().unwrap();
        let master =
            Router::new()
                .route("/cube/volume", post(create))
                .route("/cube/volume/:id/content-url", post(create))
                .route(
                    "/cube/volume/:id",
                    get(
                        |State((requests, status, response)): State<(
                            Requests,
                            StatusCode,
                            Value,
                        )>| async move {
                            requests.lock().unwrap().push(json!({"op": "get"}));
                            (status, Json(response))
                        },
                    )
                    .delete(
                        |State((requests, status, response)): State<(
                            Requests,
                            StatusCode,
                            Value,
                        )>| async move {
                            requests.lock().unwrap().push(json!({"op": "delete"}));
                            (status, Json(response))
                        },
                    ),
                )
                .with_state((requests.clone(), status, response));
        tokio::spawn(async move { axum::serve(listener, master).await.unwrap() });
        let config = ServerConfig {
            cubemaster_url: format!("http://{address}"),
            ..config
        };
        let state = AppState::new(config, arc(NoopLogger)).await;
        let server = TestServer::new(crate::routes::build_router(state)).unwrap();
        (server, requests)
    }

    #[tokio::test]
    async fn create_volume_preserves_master_private_data_error_for_both_http_statuses() {
        let message = "private_data must not contain characters outside the BMP";
        for master_status in [StatusCode::OK, StatusCode::BAD_REQUEST] {
            let (server, requests) = volume_server_with_master_response(
                None,
                master_status,
                json!({"ret": {"ret_code": 130400, "ret_msg": message}}),
            )
            .await;
            for path in ["/volumes", "/v2/volumes"] {
                // Valid A reaches Master. Its rejection can represent invalid
                // plugin-returned B; the API must preserve the parameter error.
                let response = server
                    .post(path)
                    .json(&json!({"name": "vol-private-data", "private_data": "valid-input-A"}))
                    .await;
                assert_eq!(response.status_code(), StatusCode::BAD_REQUEST);
                let error: ApiError = response.json();
                assert_eq!(error.code, 400);
                assert_eq!(
                    error.message,
                    format!("CubeMaster returned error code 130400: {message}")
                );
                let mut captured = requests.lock().unwrap();
                assert_eq!(captured.len(), 1);
                let request = captured.pop().unwrap();
                if path == "/v2/volumes" {
                    assert_eq!(request["private_data"], "valid-input-A");
                } else {
                    assert!(request.get("private_data").is_none());
                }
            }
        }
    }

    // The plugin kind is interpreted by Master; the public API only consumes
    // its business code and safe message from an HTTP-200 response envelope.
    #[tokio::test]
    async fn v2_create_maps_master_plugin_error_codes() {
        let private_data = r#"{"bucket":"tenant-bucket","prefix":"tenant/"}"#;
        for (ret_code, message, expected_status) in [
            (
                130400,
                "dynamic private_data requires cred_ref",
                StatusCode::BAD_REQUEST,
            ),
            (
                130593,
                "plugin create error: backend unavailable",
                StatusCode::INTERNAL_SERVER_ERROR,
            ),
        ] {
            let (server, requests) = volume_server_with_master_response(
                None,
                StatusCode::OK,
                json!({"ret": {"ret_code": ret_code, "ret_msg": message}}),
            )
            .await;
            let response = server
                .post("/v2/volumes")
                .json(&json!({
                    "name": "vol-plugin-error",
                    "driver": "s3",
                    "private_data": private_data,
                }))
                .await;
            assert_eq!(response.status_code(), expected_status);
            let error: ApiError = response.json();
            assert_eq!(error.code, expected_status.as_u16() as i32);
            assert_eq!(
                error.message,
                format!("CubeMaster returned error code {ret_code}: {message}")
            );
            let captured = requests.lock().unwrap();
            assert_eq!(captured.len(), 1);
            assert_eq!(captured[0]["private_data"], private_data);
        }
    }
    #[tokio::test]
    async fn both_create_routes_use_existing_auth() {
        let (server, requests) = volume_server_with_key(Some("test-key".into())).await;
        for path in ["/volumes", "/v2/volumes"] {
            let body = json!({"name": "vol-private-data", "private_data": "input-A"});
            let response = server.post(path).json(&body).await;
            assert_eq!(response.status_code(), StatusCode::UNAUTHORIZED);
            assert!(requests.lock().unwrap().is_empty());
            let response = server
                .post(path)
                .add_header(
                    axum::http::header::AUTHORIZATION,
                    axum::http::HeaderValue::from_static("Bearer test-key"),
                )
                .json(&body)
                .await;
            assert_eq!(response.status_code(), StatusCode::CREATED);
            let request = requests.lock().unwrap().pop().unwrap();
            assert_eq!(request.get("private_data").is_some(), path == "/v2/volumes");
        }
    }

    #[tokio::test]
    async fn legacy_create_keeps_json_type_rejection_status() {
        let (server, requests) = volume_server().await;
        let response = server.post("/volumes").json(&json!({"name": 123})).await;
        assert_eq!(response.status_code(), StatusCode::UNPROCESSABLE_ENTITY);
        assert!(requests.lock().unwrap().is_empty());
    }

    #[tokio::test]
    async fn create_volume_forwards_private_data_unchanged() {
        let (server, requests) = volume_server().await;
        for input in [
            "  opaque text 桶 '\" \\ $()\n ".to_string(),
            "a".repeat(1024),
            format!("{}a", "界".repeat(341)),
        ] {
            let response = server
                .post("/v2/volumes")
                .json(&json!({"name": "vol-private-data", "driver": "s3", "private_data": input}))
                .await;
            assert_eq!(response.status_code(), StatusCode::CREATED);
            assert_eq!(
                response.json::<Value>(),
                json!({
                    "volumeID": "vol-private-data", "name": "vol-private-data", "token": "test-token"
                })
            );
            let mut captured = requests.lock().unwrap();
            assert_eq!(captured.len(), 1);
            let request = captured.pop().unwrap();
            assert_eq!(request["private_data"], input);
            assert_eq!(request["name"], "vol-private-data");
            assert_eq!(request["driver"], "s3");
            assert!(request["request_id"]
                .as_str()
                .is_some_and(|id| !id.is_empty()));
        }
    }

    #[tokio::test]
    async fn create_volume_preserves_optional_private_data_behavior() {
        let (server, requests) = volume_server().await;
        for input in [None, Some(Value::Null), Some(json!(""))] {
            let mut body = json!({});
            if let Some(value) = input {
                body["private_data"] = value;
            }
            let response = server.post("/v2/volumes").json(&body).await;
            assert_eq!(response.status_code(), StatusCode::CREATED);
            let request = requests.lock().unwrap().pop().unwrap();
            assert_eq!(request["name"], "");
            assert!(request.get("driver").is_none());
            if body["private_data"] == "" {
                assert_eq!(request["private_data"], "");
            } else {
                assert!(request.get("private_data").is_none());
            }
        }
    }

    #[tokio::test]
    async fn create_volume_rejects_invalid_private_data_before_master() {
        let (server, requests) = volume_server().await;
        for input in [
            "a".repeat(1025),
            "界".repeat(342),
            "😀".to_string(),
            "𠀀".to_string(),
            "private-data-sentinel\0tail".to_string(),
        ] {
            let response = server
                .post("/v2/volumes")
                .json(&json!({"name": "vol-private-data", "private_data": input.clone()}))
                .await;
            assert_eq!(response.status_code(), StatusCode::BAD_REQUEST);
            let error: ApiError = response.json();
            assert_eq!(error.code, 400);
            assert!(!error.message.contains(&input));
            assert!(!error.message.contains("private-data-sentinel"));
            assert!(requests.lock().unwrap().is_empty());
        }
    }

    #[tokio::test]
    async fn create_volume_accepts_bmp_private_data_without_rewriting() {
        let (server, requests) = volume_server().await;
        for input in [
            "é".to_string(),
            "中".to_string(),
            "\u{2028}".to_string(),
            "\u{FFFF}".to_string(),
            "\u{FFFD}".to_string(),
            "a".repeat(1024),
            r"literal \ud83d\ude00".to_string(),
        ] {
            let response = server
                .post("/v2/volumes")
                .json(&json!({"name": "vol-private-data", "private_data": input.clone()}))
                .await;
            assert_eq!(response.status_code(), StatusCode::CREATED);
            let request = requests.lock().unwrap().pop().unwrap();
            assert_eq!(request["private_data"], input);
        }
    }

    #[tokio::test]
    async fn create_volume_rejects_escaped_supplementary_private_data_before_master() {
        let (server, requests) = volume_server().await;
        let response = server
            .post("/v2/volumes")
            .text(r#"{"name":"vol-private-data","private_data":"\ud83d\ude00"}"#)
            .content_type("application/json")
            .await;
        assert_eq!(response.status_code(), StatusCode::BAD_REQUEST);
        let error: ApiError = response.json();
        assert_eq!(
            error.message,
            "private_data must not contain characters outside the BMP"
        );
        assert!(requests.lock().unwrap().is_empty());
    }

    #[tokio::test]
    async fn create_volume_rejects_invalid_private_data_type_without_echo() {
        let (server, requests) = volume_server().await;
        for input in [
            json!({"marker": "private-data-sentinel"}),
            json!(["private-data-sentinel"]),
            json!(987654321012345_u64),
        ] {
            let response = server
                .post("/v2/volumes")
                .json(&json!({"private_data": input}))
                .await;
            assert_eq!(response.status_code(), StatusCode::BAD_REQUEST);
            let error: ApiError = response.json();
            assert_eq!(error.message, "invalid request");
            assert!(requests.lock().unwrap().is_empty());
        }
    }

    #[tokio::test]
    async fn create_volume_rejects_malformed_json_without_echo() {
        let (server, requests) = volume_server().await;
        for body in [
            r#"{"private_data":"private-data-sentinel\q"}"#,
            r#"{"private_data":"private-data-sentinel""#,
        ] {
            let response = server
                .post("/v2/volumes")
                .text(body)
                .content_type("application/json")
                .await;
            assert_eq!(response.status_code(), StatusCode::BAD_REQUEST);
            let error: ApiError = response.json();
            assert_eq!(error.message, "invalid request");
            assert!(requests.lock().unwrap().is_empty());
        }
    }

    #[tokio::test]
    async fn create_volume_preserves_transport_rejection_status() {
        let (server, requests) = volume_server().await;
        let response = server.post("/v2/volumes").text("{}").await;
        assert_eq!(response.status_code(), StatusCode::UNSUPPORTED_MEDIA_TYPE);
        let response = server
            .post("/v2/volumes")
            .json(&json!({"private_data": "x".repeat(3 * 1024 * 1024)}))
            .await;
        assert_eq!(response.status_code(), StatusCode::PAYLOAD_TOO_LARGE);
        assert!(requests.lock().unwrap().is_empty());
    }
}
