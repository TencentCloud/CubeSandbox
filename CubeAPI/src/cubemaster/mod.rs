// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

/// cubemaster — thin HTTP client wrapping CubeMaster REST API.
///
/// Existing APIs (✅ implemented on CubeMaster):
///   - POST   /cube/sandbox          create sandbox
///   - DELETE /cube/sandbox          delete sandbox
///   - POST   /cube/sandbox/list     list sandboxes
///
/// Implemented on CubeMaster (see pkg/service/sandbox/types):
///   - GET    /cube/sandbox/info       get single sandbox detail (query: sandbox_id, instance_type)
///   - POST   /cube/sandbox/update     update sandbox (action: "pause" | "resume")
/// Implemented on CubeMaster (snapshot APIs):
///   - POST   /cube/snapshot                          create runtime snapshot (synchronous terminal result)
///   - GET    /cube/snapshot                          list snapshots (paginated)
///   - DELETE /cube/snapshot/{snapshot_id}            delete snapshot (synchronous terminal result)
///   - POST   /cube/sandbox/{sandbox_id}/rollback     rollback sandbox to snapshot (synchronous terminal result)
///   - POST   /cube/sandbox/{sandbox_id}/fork         fork sandbox into N copies (server-side, one snapshot)
///   - GET    /cube/operation/{operation_id}          query operation/audit record (not required for snapshot completion)
///
/// Implemented on CubeMaster (sandbox TTL / commit, template build + CRUD):
///   - POST   /cube/sandbox/timeout              set absolute TTL
///   - POST   /cube/sandbox/refresh              extend TTL by delta
///   - POST   /cube/sandbox/commit               commit sandbox → template image
///   - GET    /cube/template/build/{id}/status   build status poll
///   - DELETE /cube/template                     delete template
///   - GET    /cube/template                     list templates (paginated)
///   - GET    /cube/template?template_id={id}    get single template
///
/// The authoritative route table is
/// `CubeMaster/pkg/service/httpservice/cube/routes.go`; keep this list in sync
/// with it rather than tracking implementation status here.
use chrono::{DateTime, Utc};
use serde::de::Deserializer;
use serde::{Deserialize, Serialize};
use std::collections::HashMap;
use std::sync::{Arc, RwLock};
use std::time::{Duration, Instant};

const TEMPLATE_ID_LABEL_KEY: &str = "cube.master.appsnapshot.template.id";
const AUTH_RELOAD_TTL: Duration = Duration::from_secs(30);

// ─── Client ────────────────────────────────────────────────────────────────

#[derive(Default)]
struct AuthTokenCache {
    header: Option<reqwest::header::HeaderValue>,
    file_ok: bool,
    at: Option<Instant>,
}

/// Wraps `reqwest::Client` to attach hot-reloaded `CUBE_CONTROL_PLANE_TOKEN`.
#[derive(Clone)]
struct AuthedClient {
    client: reqwest::Client,
    cache: Arc<RwLock<AuthTokenCache>>,
}

impl AuthedClient {
    fn new(client: reqwest::Client) -> Self {
        Self {
            client,
            cache: Arc::new(RwLock::new(AuthTokenCache::default())),
        }
    }

    fn get<U: reqwest::IntoUrl>(&self, url: U) -> reqwest::RequestBuilder {
        self.with_auth(self.client.get(url))
    }
    fn post<U: reqwest::IntoUrl>(&self, url: U) -> reqwest::RequestBuilder {
        self.with_auth(self.client.post(url))
    }
    fn put<U: reqwest::IntoUrl>(&self, url: U) -> reqwest::RequestBuilder {
        self.with_auth(self.client.put(url))
    }
    fn delete<U: reqwest::IntoUrl>(&self, url: U) -> reqwest::RequestBuilder {
        self.with_auth(self.client.delete(url))
    }

    fn with_auth(&self, req: reqwest::RequestBuilder) -> reqwest::RequestBuilder {
        match self.bearer_header(AUTH_RELOAD_TTL) {
            Some(val) => req.header(reqwest::header::AUTHORIZATION, val),
            None => req,
        }
    }

    fn bearer_header(&self, ttl: Duration) -> Option<reqwest::header::HeaderValue> {
        let path = std::env::var("CUBE_CONTROL_PLANE_TOKEN_FILE").unwrap_or_default();
        let env_raw = std::env::var("CUBE_CONTROL_PLANE_TOKEN").unwrap_or_default();
        self.bearer_header_from(ttl, path.trim(), &env_raw)
    }

    fn bearer_header_from(
        &self,
        ttl: Duration,
        path: &str,
        env_raw: &str,
    ) -> Option<reqwest::header::HeaderValue> {
        if !ttl.is_zero() {
            let guard = self.cache.read().unwrap();
            if guard.at.is_some_and(|t| t.elapsed() < ttl) {
                return guard.header.clone();
            }
        }
        let mut guard = self.cache.write().unwrap();
        if !ttl.is_zero() && guard.at.is_some_and(|t| t.elapsed() < ttl) {
            return guard.header.clone();
        }
        let now = Instant::now();
        if !path.is_empty() {
            match std::fs::read_to_string(path) {
                Ok(raw) => {
                    guard.header = parse_bearer_header(&raw);
                    guard.file_ok = true;
                    guard.at = Some(now);
                    return guard.header.clone();
                }
                Err(_) if guard.file_ok => {
                    // Keep last-known header on transient read error.
                    guard.at = Some(now);
                    return guard.header.clone();
                }
                Err(_) => {}
            }
        }
        guard.header = parse_bearer_header(env_raw);
        guard.at = Some(now);
        guard.header.clone()
    }
}

fn parse_bearer_header(raw: &str) -> Option<reqwest::header::HeaderValue> {
    let tok = raw.split(',').map(str::trim).find(|s| !s.is_empty())?;
    let mut val = reqwest::header::HeaderValue::from_str(&format!("Bearer {tok}")).ok()?;
    val.set_sensitive(true);
    Some(val)
}

/// Lightweight wrapper around a shared `reqwest::Client`.
/// Clone is O(1) — the inner client holds an `Arc` to the connection pool.
#[derive(Clone)]
pub struct CubeMasterClient {
    inner: AuthedClient,
    base_url: String,
}

impl CubeMasterClient {
    /// Create a client pointing at `base_url` (e.g. `"http://10.0.0.1:8080"`).
    pub fn new(base_url: impl Into<String>, http_client: reqwest::Client) -> Self {
        Self {
            inner: AuthedClient::new(http_client),
            base_url: base_url.into().trim_end_matches('/').to_string(),
        }
    }

    // ── Sandbox: existing APIs ─────────────────────────────────────────────

    /// POST /cube/sandbox — create a new sandbox.
    pub async fn create_sandbox(
        &self,
        req: &CreateSandboxRequest,
    ) -> Result<CreateSandboxResponse, CubeMasterError> {
        let url = format!("{}/cube/sandbox", self.base_url);
        let mut headers = reqwest::header::HeaderMap::new();
        crate::telemetry::inject(&mut headers);
        let resp = self
            .inner
            .post(&url)
            .headers(headers)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// DELETE /cube/sandbox — destroy a sandbox.
    pub async fn delete_sandbox(
        &self,
        req: &DeleteSandboxRequest,
    ) -> Result<DeleteSandboxResponse, CubeMasterError> {
        let url = format!("{}/cube/sandbox", self.base_url);
        let mut headers = reqwest::header::HeaderMap::new();
        crate::telemetry::inject(&mut headers);
        let resp = self
            .inner
            .delete(&url)
            .headers(headers)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// POST /cube/sandbox/list — list sandboxes (paginated by host).
    pub async fn list_sandboxes(
        &self,
        req: &ListSandboxRequest,
    ) -> Result<ListSandboxResponse, CubeMasterError> {
        let url = format!("{}/cube/sandbox/list", self.base_url);
        let resp = self
            .inner
            .post(&url)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    // ── Sandbox: new APIs (require CubeMaster implementation) ─────────────
    // These APIs are not yet available on CubeMaster; structs are pre-defined for future integration.

    /// GET /cube/sandbox/info — fetch a single sandbox's real-time status.
    /// Query: sandbox_id, instance_type. See CubeMaster pkg/service/sandbox/types.
    pub async fn get_sandbox(
        &self,
        sandbox_id: &str,
        instance_type: &str,
    ) -> Result<GetSandboxResponse, CubeMasterError> {
        let url = format!("{}/cube/sandbox/info", self.base_url);
        let resp = self
            .inner
            .get(&url)
            .query(&[("sandbox_id", sandbox_id), ("instance_type", instance_type)])
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// GET /cube/sandbox/info with container_port — resolve the exposed-port
    /// endpoint in host_port form (hostIP:hostPort). CubeMaster otherwise falls
    /// back to the connection's RemoteAddr when no caller header is present,
    /// which could select tap_ip for a same-node CubeAPI. Send an unspecified
    /// sentinel (not a user-supplied address) to make the host_port choice
    /// explicit and independent of deployment topology. CubeVS hairpin makes
    /// that form reachable for same-node sandbox callers as well.
    pub async fn get_sandbox_exposed_port(
        &self,
        sandbox_id: &str,
        container_port: i32,
    ) -> Result<GetSandboxResponse, CubeMasterError> {
        let url = format!("{}/cube/sandbox/info", self.base_url);
        let port = container_port.to_string();
        let resp = self
            .inner
            .get(&url)
            .query(&[("sandbox_id", sandbox_id), ("container_port", &port)])
            .header("X-Cube-Caller-Host-IP", "0.0.0.0")
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// POST /cube/sandbox/update — pause or resume a sandbox (action: "pause" | "resume").
    pub async fn update_sandbox(
        &self,
        req: &SandboxUpdateRequest,
    ) -> Result<SandboxUpdateResponse, CubeMasterError> {
        let url = format!("{}/cube/sandbox/update", self.base_url);
        let mut headers = reqwest::header::HeaderMap::new();
        crate::telemetry::inject(&mut headers);
        let resp = self
            .inner
            .post(&url)
            .headers(headers)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// POST /cube/sandbox/volume/attach — mount one plugin volume into a running sandbox.
    pub async fn attach_sandbox_volume(
        &self,
        req: &SandboxAttachVolumeRequest,
    ) -> Result<SandboxAttachVolumeResponse, CubeMasterError> {
        let url = format!("{}/cube/sandbox/volume/attach", self.base_url);
        let mut headers = reqwest::header::HeaderMap::new();
        crate::telemetry::inject(&mut headers);
        let resp = self
            .inner
            .post(&url)
            .headers(headers)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// POST /cube/sandbox/timeout — set absolute TTL for a sandbox.
    pub async fn set_sandbox_timeout(
        &self,
        req: &SandboxTimeoutRequest,
    ) -> Result<SandboxTimeoutResponse, CubeMasterError> {
        let url = format!("{}/cube/sandbox/timeout", self.base_url);
        let resp = self
            .inner
            .post(&url)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// POST /cube/sandbox/network — replace a running sandbox's egress policy.
    pub async fn update_sandbox_network(
        &self,
        req: &SandboxNetworkRequest,
    ) -> Result<SandboxNetworkResponse, CubeMasterError> {
        let url = format!("{}/cube/sandbox/network", self.base_url);
        let resp = self
            .inner
            .post(&url)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// POST /cube/sandbox/refresh — extend TTL by a delta (seconds).
    pub async fn refresh_sandbox(
        &self,
        req: &SandboxRefreshRequest,
    ) -> Result<SandboxRefreshResponse, CubeMasterError> {
        let url = format!("{}/cube/sandbox/refresh", self.base_url);
        let resp = self
            .inner
            .post(&url)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// POST /cube/sandbox/logs — fetch sandbox event logs.
    /// ✅ Implemented on CubeMaster (proxied to the owning Cubelet).
    pub async fn get_sandbox_logs(
        &self,
        req: &SandboxLogsRequest,
    ) -> Result<SandboxLogsResponse, CubeMasterError> {
        let url = format!("{}/cube/sandbox/logs", self.base_url);
        let resp = self
            .inner
            .post(&url)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    // ── Snapshot APIs ───────────────────────────────────────────────────────

    /// POST /cube/snapshot — create a runtime snapshot.
    pub async fn create_snapshot(
        &self,
        req: &CreateSnapshotRequest,
    ) -> Result<CreateSnapshotResponse, CubeMasterError> {
        let url = format!("{}/cube/snapshot", self.base_url);
        let mut headers = reqwest::header::HeaderMap::new();
        crate::telemetry::inject(&mut headers);
        let resp = self
            .inner
            .post(&url)
            .headers(headers)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// GET /cube/snapshot — list snapshots (paginated).
    pub async fn list_snapshots(
        &self,
        req: &ListSnapshotsRequest,
    ) -> Result<ListSnapshotsResponse, CubeMasterError> {
        let url = format!("{}/cube/snapshot", self.base_url);
        let mut builder = self
            .inner
            .get(&url)
            .query(&[("request_id", &req.request_id)])
            .query(&[("instance_type", &req.instance_type)]);
        if let Some(sid) = &req.sandbox_id {
            builder = builder.query(&[("sandbox_id", sid)]);
        }
        if let Some(name) = &req.name {
            builder = builder.query(&[("name", name)]);
        }
        if let Some(status) = &req.status {
            builder = builder.query(&[("status", status)]);
        }
        if let Some(limit) = req.limit {
            builder = builder.query(&[("limit", limit.to_string())]);
        }
        // Only forward `next_token` when it carries a real cursor.  An empty
        // string is treated by some CubeMaster builds as "start over from
        // page 0" instead of "omit the parameter", which silently breaks
        // pagination (Bug 3).  Defensively normalise it here.
        if let Some(token) = req
            .next_token
            .as_deref()
            .map(str::trim)
            .filter(|t| !t.is_empty())
        {
            builder = builder.query(&[("next_token", token)]);
        }
        let resp = builder.send().await.map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// DELETE /cube/snapshot/{snapshot_id} — delete a snapshot.
    pub async fn delete_snapshot(
        &self,
        snapshot_id: &str,
        req: &DeleteSnapshotRequest,
    ) -> Result<DeleteSnapshotResponse, CubeMasterError> {
        validate_path_segment("snapshot_id", snapshot_id)?;
        let url = format!("{}/cube/snapshot/{}", self.base_url, snapshot_id);
        let resp = self
            .inner
            .delete(&url)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// POST /cube/sandbox/{sandbox_id}/rollback — rollback sandbox to a snapshot.
    pub async fn rollback_sandbox(
        &self,
        sandbox_id: &str,
        req: &RollbackRequest,
    ) -> Result<RollbackResponse, CubeMasterError> {
        validate_path_segment("sandbox_id", sandbox_id)?;
        let url = format!("{}/cube/sandbox/{}/rollback", self.base_url, sandbox_id);
        let mut headers = reqwest::header::HeaderMap::new();
        crate::telemetry::inject(&mut headers);
        let resp = self
            .inner
            .post(&url)
            .headers(headers)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// POST /cube/sandbox/{sandbox_id}/fork — fork a running sandbox into N
    /// copies from a single snapshot. CubeMaster performs the fork server-side
    /// (one snapshot, N bounded-concurrency derives) and returns one result per
    /// requested fork.
    pub async fn fork_sandbox(
        &self,
        sandbox_id: &str,
        req: &ForkSandboxRequest,
    ) -> Result<ForkSandboxResponse, CubeMasterError> {
        validate_path_segment("sandbox_id", sandbox_id)?;
        let url = format!("{}/cube/sandbox/{}/fork", self.base_url, sandbox_id);
        let resp = self
            .inner
            .post(&url)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    // NOTE: there used to be a `CubeMasterClient::get_operation()` wrapper
    // around `GET /cube/operation/{id}`.  It was removed in the synchronous
    // delete contract cleanup: snapshot create/rollback/delete now return
    // the terminal operation in their primary response, so CubeAPI no longer
    // needs to poll.  CubeMaster still serves `/cube/operation/{id}` for
    // human audit / out-of-band diagnostics — the snapshot API is
    // synchronous (CubeAPI waits for a terminal state and does not
    // expose a polling interface to callers).  Add a new wrapper
    // back here only if a programmatic CubeAPI consumer of audit data
    // emerges.

    // ── Template APIs ─────────────────────────────────────────────────────
    // Maps to CubeMaster `/cube/template` (see
    // CubeMaster/pkg/service/httpservice/cube/template.go).

    /// GET /cube/template — list templates, or fetch a single one when
    /// `template_id` is supplied. Pass `include_request=true` to also receive
    /// the original create payload.
    pub async fn list_templates(
        &self,
        template_id: Option<&str>,
        include_request: bool,
    ) -> Result<TemplateListResponse, CubeMasterError> {
        let url = format!("{}/cube/template", self.base_url);
        let mut req = self.inner.get(&url);
        if let Some(tid) = template_id {
            req = req.query(&[("template_id", tid)]);
        }
        if include_request {
            req = req.query(&[("include_request", "true")]);
        }
        let resp = req.send().await.map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// GET /cube/template?template_id=…&include_request=true — detail.
    pub async fn get_template(
        &self,
        template_id: &str,
    ) -> Result<TemplateResponse, CubeMasterError> {
        let url = format!("{}/cube/template", self.base_url);
        let resp = self
            .inner
            .get(&url)
            .query(&[("template_id", template_id), ("include_request", "true")])
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// DELETE /cube/template — delete by id.
    pub async fn delete_template(
        &self,
        req: &TemplateDeleteRequest,
    ) -> Result<RetEnvelope, CubeMasterError> {
        let url = format!("{}/cube/template", self.base_url);
        let resp = self
            .inner
            .delete(&url)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// POST /cube/template/from-image — create a template from an image.
    pub async fn create_template_from_image(
        &self,
        req: &CreateTemplateFromImageReq,
    ) -> Result<TemplateJobResponse, CubeMasterError> {
        let url = format!("{}/cube/template/from-image", self.base_url);
        let mut headers = reqwest::header::HeaderMap::new();
        crate::telemetry::inject(&mut headers);
        let resp = self
            .inner
            .post(&url)
            .headers(headers)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// POST /cube/template/redo — rebuild an existing template.
    pub async fn redo_template(
        &self,
        req: &RedoTemplateReq,
    ) -> Result<TemplateJobResponse, CubeMasterError> {
        let url = format!("{}/cube/template/redo", self.base_url);
        let resp = self
            .inner
            .post(&url)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// PUT /cube/template/{template_id}/alias — set, modify, or clear the
    /// alias of an existing template. Pass `None` to clear. Returns the
    /// updated template detail (same shape as `get_template`).
    pub async fn set_template_alias(
        &self,
        template_id: &str,
        alias: Option<&str>,
    ) -> Result<TemplateResponse, CubeMasterError> {
        validate_path_segment("template_id", template_id)?;
        let url = format!("{}/cube/template/{}/alias", self.base_url, template_id);
        let body = serde_json::json!({ "alias": alias.unwrap_or("") });
        let resp = self
            .inner
            .put(&url)
            .json(&body)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// GET /cube/template/build/{build_id}/status — build status.
    pub async fn get_template_build_status(
        &self,
        build_id: &str,
    ) -> Result<TemplateBuildStatusResponse, CubeMasterError> {
        validate_path_segment("build_id", build_id)?;
        let url = format!("{}/cube/template/build/{}/status", self.base_url, build_id);
        let resp = self
            .inner
            .get(&url)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// GET /cube/template/compat — template compatibility matrix.
    pub async fn get_template_compat(&self) -> Result<TemplateCompatResponse, CubeMasterError> {
        let url = format!("{}/cube/template/compat", self.base_url);
        let resp = self
            .inner
            .get(&url)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// POST /cube/template/compat action=adopt_baseline.
    pub async fn adopt_template_compat_baseline(
        &self,
        req: &TemplateCompatAdoptRequest,
    ) -> Result<TemplateCompatAdoptResponse, CubeMasterError> {
        let url = format!("{}/cube/template/compat", self.base_url);
        let resp = self
            .inner
            .post(&url)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    // ── Node / Cluster APIs ──────────────────────────────────────────────

    /// GET /cube/volume — list all volumes.
    pub async fn list_volumes(
        &self,
        req: &ListVolumesRequest,
    ) -> Result<ListVolumesResponse, CubeMasterError> {
        let url = format!("{}/cube/volume", self.base_url);
        let resp = self
            .inner
            .get(&url)
            .query(&[("request_id", &req.request_id)])
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// POST /cube/volume — create a new volume.
    pub async fn create_volume(
        &self,
        req: &CreateVolumeRequest,
    ) -> Result<CreateVolumeResponse, CubeMasterError> {
        let url = format!("{}/cube/volume", self.base_url);
        let resp = self
            .inner
            .post(&url)
            .json(req)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// GET /cube/volume/{volume_id} — get a single volume (with token).
    pub async fn get_volume(&self, volume_id: &str) -> Result<GetVolumeResponse, CubeMasterError> {
        validate_volume_id(volume_id)?;
        let url = format!("{}/cube/volume/{}", self.base_url, volume_id);
        let resp = self
            .inner
            .get(&url)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// POST /cube/volume/{volume_id}/content-url — presign object-store URLs.
    pub async fn volume_content_url(
        &self,
        volume_id: &str,
        body: &impl Serialize,
    ) -> Result<VolumeContentUrlResponse, CubeMasterError> {
        validate_volume_id(volume_id)?;
        let url = format!("{}/cube/volume/{}/content-url", self.base_url, volume_id);
        let resp = self
            .inner
            .post(&url)
            .json(body)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// GET /cube/capabilities — the snapshot modes this Master accepts;
    /// empty means filesystem-only is unsupported.
    pub async fn get_capabilities(&self) -> Result<CapabilitiesResponse, CubeMasterError> {
        let url = format!("{}/cube/capabilities", self.base_url);
        let resp = self
            .inner
            .get(&url)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }

    /// DELETE /cube/volume/{volume_id} — delete a volume.
    pub async fn delete_volume(
        &self,
        volume_id: &str,
    ) -> Result<DeleteVolumeResponse, CubeMasterError> {
        validate_volume_id(volume_id)?;
        let url = format!("{}/cube/volume/{}", self.base_url, volume_id);
        let resp = self
            .inner
            .delete(&url)
            .send()
            .await
            .map_err(CubeMasterError::Http)?;
        parse_response(resp).await
    }
}

// ─── Error ─────────────────────────────────────────────────────────────────

#[derive(Debug, thiserror::Error)]
pub enum CubeMasterError {
    #[error("HTTP transport error: {0}")]
    Http(#[from] reqwest::Error),

    #[error("CubeMaster returned error code {ret_code}: {ret_msg}")]
    Api { ret_code: i32, ret_msg: String },

    #[error("invalid path parameter {name}: {value}")]
    InvalidPathParameter { name: &'static str, value: String },

    #[error("failed to deserialise CubeMaster response: {0}")]
    Deserialize(String),
}

impl CubeMasterError {
    /// True when CubeMaster returned 404 / 130404 (not found).
    pub fn is_not_found(&self) -> bool {
        matches!(
            self,
            Self::Api {
                ret_code: 130404,
                ..
            }
        )
    }

    /// True when CubeMaster returned 130409 (conflict / wrong state).
    pub fn is_conflict(&self) -> bool {
        matches!(
            self,
            Self::Api {
                ret_code: 130409,
                ..
            }
        )
    }

    pub fn is_invalid_path_parameter(&self) -> bool {
        matches!(self, Self::InvalidPathParameter { .. })
    }

    /// True when CubeMaster doesn't have the endpoint yet (HTTP 404 on the path).
    pub fn is_endpoint_missing(&self) -> bool {
        match self {
            Self::Api { ret_code, .. } => *ret_code == 404,
            Self::Http(e) => e.status().map_or(false, |s| s == 404),
            _ => false,
        }
    }

    /// True when CubeMaster returned 130400 (params error — invalid client input).
    /// These are user-facing validation failures (bad alias, missing field, etc.)
    /// and should surface as HTTP 400, not 500.
    pub fn is_params_error(&self) -> bool {
        matches!(
            self,
            Self::Api {
                ret_code: 130400,
                ..
            }
        )
    }
}

/// Restrict path segments to characters that CubeMaster's resource identifiers
/// are guaranteed to use (`tpl-…`, `snap-…`, `sb-…`, `op-…`, `node-…`,
/// `job-…`, `req-…`).  We deliberately reject `_`, `.`, and `:` even though
/// they are syntactically legal in URI path segments, because:
///
/// * none of CubeMaster's generated IDs ever produce them, so any value that
///   contains one is almost certainly malformed or attacker-supplied;
/// * `:` carries scheme / port semantics in some URL parsers and was reported
///   as a potential source of routing ambiguity;
/// * `.` and `..` are reserved for relative path resolution and easily slip
///   through naive equality checks.
pub(crate) fn validate_path_segment(
    name: &'static str,
    value: &str,
) -> Result<(), CubeMasterError> {
    let is_valid = !value.is_empty()
        && value
            .bytes()
            .all(|b| b == b'-' || b.is_ascii_alphanumeric());

    if is_valid {
        Ok(())
    } else {
        Err(CubeMasterError::InvalidPathParameter {
            name,
            value: value.to_string(),
        })
    }
}

/// Volume IDs may include `_` (same alphabet as `NewVolume::name_is_valid` /
/// CubeMaster `isValidVolumeName`). Unlike generic CubeMaster resource IDs,
/// customer-supplied volume names are allowed to use underscores.
pub(crate) fn validate_volume_id(value: &str) -> Result<(), CubeMasterError> {
    let is_valid = !value.is_empty()
        && value.len() <= 128
        && value
            .bytes()
            .all(|b| b == b'-' || b == b'_' || b.is_ascii_alphanumeric());

    if is_valid {
        Ok(())
    } else {
        Err(CubeMasterError::InvalidPathParameter {
            name: "volume_id",
            value: value.to_string(),
        })
    }
}

// ─── Common response envelope ──────────────────────────────────────────────

#[derive(Debug, Deserialize)]
pub struct RetCode {
    pub ret_code: i32,
    pub ret_msg: String,
}

impl RetCode {
    pub fn as_result(&self) -> Result<(), CubeMasterError> {
        if self.ret_code == 0 || self.ret_code == 200 {
            Ok(())
        } else {
            Err(CubeMasterError::Api {
                ret_code: self.ret_code,
                ret_msg: self.ret_msg.clone(),
            })
        }
    }

    pub fn into_result(self) -> Result<(), CubeMasterError> {
        self.as_result()
    }
}

// ─── Sandbox status enum ───────────────────────────────────────────────────

#[derive(Debug, Deserialize, Clone, PartialEq, Eq)]
#[serde(rename_all = "lowercase")]
pub enum SandboxStatus {
    Running,
    Paused,
    Pausing,
    Stopped,
    /// No backend status currently maps here: `into_first_sandbox` produces
    /// only `Running`, `Paused`, `Pausing`, `Stopped`, and `Unknown` from
    /// CubeMaster's container codes, and nothing deserializes this enum from a
    /// string. Kept so a future backend status can be classified as a failure
    /// without changing the public state vocabulary.
    Error,
    #[serde(other)]
    Unknown,
}

// ─── Create sandbox ────────────────────────────────────────────────────────

#[derive(Debug, Serialize, Clone)]
pub struct CreateSandboxRequest {
    #[serde(rename = "RequestID", alias = "requestID")]
    pub request_id: String,

    pub instance_type: String,

    #[serde(skip_serializing_if = "Option::is_none")]
    pub timeout: Option<i32>,

    pub containers: Vec<ContainerSpec>,
    pub annotations: HashMap<String, String>,

    #[serde(skip_serializing_if = "Option::is_none")]
    pub labels: Option<HashMap<String, String>>,

    #[serde(
        rename = "create_time_env_vars",
        skip_serializing_if = "Option::is_none"
    )]
    /// Sandbox-level env vars requested at create time. CubeMaster forwards
    /// them to cubelet via an internal annotation, and cubelet uses them to
    /// initialize envd after sandbox startup.
    pub create_time_env_vars: Option<HashMap<String, String>>,

    #[serde(rename = "distribution_scope", skip_serializing_if = "Option::is_none")]
    pub distribution_scope: Option<Vec<String>>,

    #[serde(skip_serializing_if = "Option::is_none")]
    pub volumes: Option<Vec<VolumeSpec>>,

    /// Port numbers to expose from the sandbox (e.g. [8888, 49999]).
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub exposed_ports: Vec<u16>,

    /// Network mode: "tap" | "bridge" | ""
    #[serde(skip_serializing_if = "Option::is_none")]
    pub network_type: Option<String>,

    /// Network egress policy.
    #[serde(
        rename = "cube_network_config",
        skip_serializing_if = "Option::is_none"
    )]
    pub cube_network_config: Option<CubeNetworkConfig>,

    /// When the node observes that the idle timeout has elapsed, it reports
    /// a candidate to CubeMaster. If the current policy enables auto-pause,
    /// CubeMaster authorizes a pause rather than deletion.
    #[serde(skip_serializing_if = "std::ops::Not::not", default)]
    pub auto_pause: bool,

    /// Auto-resume: when true, an incoming request hitting a paused sandbox
    /// is transparently resumed instead of erroring. Field name matches
    /// CubeMaster's `auto_resume` JSON tag.
    #[serde(skip_serializing_if = "std::ops::Not::not", default)]
    pub auto_resume: bool,

    /// CoW backend (xfs | jfs | cubestor). Omitted keeps the historical Cubelet default.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub backend: Option<String>,

    #[serde(skip_serializing_if = "Option::is_none")]
    pub restart_policy: Option<String>,

    #[serde(skip_serializing_if = "Option::is_none")]
    pub restart_backoff: Option<RestartBackoffConfig>,

    #[serde(skip_serializing_if = "Option::is_none")]
    pub liveness_probe: Option<CubeLivenessProbe>,

    #[serde(skip_serializing_if = "Option::is_none")]
    pub resources: Option<CreateTemplateResources>,

    #[serde(skip_serializing_if = "Option::is_none")]
    pub rootfs_size: Option<String>,
}

/// Wire shape of cubebox.RestartBackoffConfig (proto JSON names).
#[derive(Debug, Serialize, Clone, Default)]
pub struct RestartBackoffConfig {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub initial_interval_second: Option<i32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub max_interval_second: Option<i32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub multiplier: Option<f64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub max_restarts: Option<i32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub jitter: Option<f64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub stable_duration_second: Option<i32>,
}

/// Wire shape of cubebox.LivenessProbe.
#[derive(Debug, Serialize, Clone, Default)]
pub struct CubeLivenessProbe {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub probe_handler: Option<CubeProbeHandler>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub initial_delay_second: Option<i32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub period_second: Option<i32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub failure_threshold: Option<i32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub probe_timeout_second: Option<i32>,
}

#[derive(Debug, Serialize, Clone, Default)]
pub struct CubeProbeHandler {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub http_get: Option<CubeHTTPGet>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub tcp_socket: Option<CubeTCPSocket>,
}

#[derive(Debug, Serialize, Clone, Default)]
pub struct CubeHTTPGet {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub path: Option<String>,
    pub port: i32,
}

#[derive(Debug, Serialize, Clone, Default)]
pub struct CubeTCPSocket {
    pub port: i32,
}

/// Network egress control sent to CubeMaster.
#[derive(Debug, Serialize, Deserialize, Clone, Default)]
pub struct CubeNetworkConfig {
    /// Allow internet (public) access. Maps to CubeMaster allowInternetAccess.
    #[serde(
        rename = "allowInternetAccess",
        skip_serializing_if = "Option::is_none"
    )]
    pub allow_internet_access: Option<bool>,

    /// Gate inbound public-URL access. When Some(false), CubeMaster mints a
    /// per-sandbox traffic_access_token that CubeProxy then enforces via the
    /// e2b-traffic-access-token / cube-traffic-access-token request headers.
    /// Omitted on the wire when None to keep request bodies minimal for the
    /// public-by-default case. Maps to CubeMaster allowPublicTraffic.
    #[serde(rename = "allowPublicTraffic", skip_serializing_if = "Option::is_none")]
    pub allow_public_traffic: Option<bool>,

    /// Host authority CubeProxy forwards to user services. This is consumed by
    /// CubeMaster/CubeProxy only and is intentionally not sent to Cubelet.
    #[serde(rename = "maskRequestHost", skip_serializing_if = "Option::is_none")]
    pub mask_request_host: Option<String>,

    /// Allowed outbound CIDRs whitelist.
    #[serde(default, rename = "allowOut", skip_serializing_if = "Vec::is_empty")]
    pub allow_out: Vec<String>,

    /// Denied outbound CIDRs blacklist.
    #[serde(default, rename = "denyOut", skip_serializing_if = "Vec::is_empty")]
    pub deny_out: Vec<String>,

    /// L7 egress rules, evaluated first-match-wins in list order.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub rules: Vec<CubeEgressRule>,
    /// Set by CubeMaster when the persisted config carried rules (which are
    /// scrubbed from this same payload).
    #[serde(default, rename = "rules_present")]
    pub rules_present: Option<bool>,
}

/// L7 egress rule forwarded to CubeMaster (camelCase wire keys).
#[derive(Debug, Serialize, Deserialize, Clone)]
pub struct CubeEgressRule {
    pub name: String,
    // types.EgressRule marks these omitempty; persisted template rules may lack either.
    #[serde(default)]
    pub r#match: CubeEgressRuleMatch,
    #[serde(default)]
    pub action: CubeEgressRuleAction,
}

#[derive(Debug, Serialize, Deserialize, Clone, Default)]
pub struct CubeEgressRuleMatch {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub sni: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub host: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub method: Option<Vec<String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub path: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub scheme: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub port: Option<i32>,
}

#[derive(Debug, Serialize, Deserialize, Clone, Default)]
pub struct CubeEgressRuleAction {
    pub allow: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub audit: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub inject: Option<Vec<CubeEgressRuleInject>>,
}

#[derive(Debug, Serialize, Deserialize, Clone)]
pub struct CubeEgressRuleInject {
    pub header: String,
    pub secret: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub format: Option<String>,
}

#[derive(Debug, Serialize, Clone)]
pub struct ContainerSpec {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
    pub image: ImageSpec,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub command: Option<Vec<String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub args: Option<Vec<String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub working_dir: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub resources: Option<ResourceSpec>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub envs: Option<Vec<EnvVar>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub volume_mounts: Option<Vec<VolumeMount>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub dns_config: Option<DnsConfig>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub r_limit: Option<RLimit>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub security_context: Option<SecurityContext>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub probe: Option<Probe>,
    /// Per-container annotations (separate from top-level sandbox annotations).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub annotations: Option<HashMap<String, String>>,
}

#[derive(Debug, Serialize, Clone)]
pub struct ImageSpec {
    pub image: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub storage_media: Option<String>,
}

#[derive(Debug, Serialize, Clone)]
pub struct ResourceSpec {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub cpu: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub mem: Option<String>,
}

/// EnvVar uses `key` (not `name`) per the CubeMaster JSON schema.
#[derive(Debug, Serialize, Clone)]
pub struct EnvVar {
    pub key: String,
    pub value: String,
}

/// Volume mount entry as returned by CubeMaster sandbox info/list APIs.
#[derive(Debug, Deserialize, Clone)]
pub struct CubeVolumeMount {
    #[serde(default)]
    pub name: String,
    #[serde(default, alias = "containerPath")]
    pub container_path: String,
    #[serde(default)]
    pub readonly: bool,
}

#[derive(Debug, Serialize, Clone)]
pub struct VolumeMount {
    pub name: String,
    pub container_path: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub readonly: Option<bool>,
}

#[derive(Debug, Serialize, Clone)]
pub struct VolumeSpec {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub volume_source: Option<VolumeSource>,
}

#[derive(Debug, Serialize, Clone)]
pub struct VolumeSource {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub empty_dir: Option<EmptyDir>,
}

#[derive(Debug, Serialize, Clone)]
pub struct EmptyDir {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub size_limit: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub medium: Option<i32>,
}

/// One /etc/hosts line: an address and the names that resolve to it.
#[derive(Debug, Serialize, Clone)]
pub struct HostAlias {
    pub ip: String,
    pub hostnames: Vec<String>,
}

/// DNS configuration injected into the container's resolv.conf.
#[derive(Debug, Serialize, Clone)]
pub struct DnsConfig {
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub servers: Vec<String>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub searches: Vec<String>,
}

/// Resource limit overrides (ulimit).
#[derive(Debug, Serialize, Clone)]
pub struct RLimit {
    /// RLIMIT_NOFILE — max open file descriptors.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub no_file: Option<u64>,
    /// RLIMIT_NPROC — max child processes.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub no_proc: Option<u64>,
}

/// Container security context.
#[derive(Debug, Serialize, Clone)]
pub struct SecurityContext {
    /// Run container as root with full privileges.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub privileged: Option<bool>,
    /// UID to run the container process as.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub run_as_user: Option<i64>,
}

/// Readiness / liveness probe configuration.
#[derive(Debug, Serialize, Clone)]
pub struct Probe {
    pub probe_handler: ProbeHandler,
    /// Probe timeout in milliseconds.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub timeout_ms: Option<u64>,
    /// How often to probe (ms).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub period_ms: Option<u64>,
    /// Min consecutive successes to be considered healthy.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub success_threshold: Option<u32>,
    /// Max failures before the sandbox is considered unhealthy.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub failure_threshold: Option<u32>,
}

#[derive(Debug, Serialize, Clone)]
pub struct ProbeHandler {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub http_get: Option<HttpGetAction>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub exec: Option<ExecAction>,
}

#[derive(Debug, Serialize, Clone)]
pub struct HttpGetAction {
    pub path: String,
    pub port: u16,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub host: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub scheme: Option<String>,
}

#[derive(Debug, Serialize, Clone)]
pub struct ExecAction {
    pub command: Vec<String>,
}

#[derive(Debug, Deserialize)]
pub struct CreateSandboxResponse {
    #[serde(rename = "RequestID", alias = "requestID")]
    pub request_id: String,
    #[serde(default)]
    pub sandbox_id: String,
    /// Per-sandbox token CubeProxy enforces against
    /// e2b-traffic-access-token / cube-traffic-access-token request
    /// headers. Populated only when the create request set
    /// allowPublicTraffic = false. Empty/None otherwise.
    #[serde(default)]
    pub traffic_access_token: Option<String>,
    pub ret: RetCode,
    /// Generic extension metadata echoed by CubeMaster on success (e.g. the
    /// collected envd version). Not surfaced wholesale to the external API.
    #[serde(default)]
    pub ext_info: HashMap<String, String>,
}

// ─── Delete sandbox ────────────────────────────────────────────────────────

#[derive(Debug, Serialize)]
pub struct DeleteSandboxRequest {
    #[serde(rename = "RequestID", alias = "requestID")]
    pub request_id: String,
    pub sandbox_id: String,
    pub instance_type: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub filter: Option<DeleteFilter>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub sync: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub annotations: Option<HashMap<String, String>>,
}

#[derive(Debug, Serialize)]
pub struct DeleteFilter {
    pub label_selector: HashMap<String, String>,
}

#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct DeleteSandboxResponse {
    #[serde(rename = "RequestID", alias = "requestID")]
    pub request_id: String,
    #[serde(default)]
    pub sandbox_id: String,
    pub ret: RetCode,
}

// ─── List sandboxes ────────────────────────────────────────────────────────

#[derive(Debug, Serialize)]
pub struct ListSandboxRequest {
    #[serde(rename = "RequestID", alias = "requestID")]
    pub request_id: String,
    pub instance_type: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub host_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub start_idx: Option<i32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub size: Option<i32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub filter: Option<ListFilter>,
}

#[derive(Debug, Serialize)]
pub struct ListFilter {
    pub label_selector: HashMap<String, String>,
}

#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct ListSandboxResponse {
    #[serde(rename = "RequestID", alias = "requestID")]
    pub request_id: String,
    #[serde(default, alias = "data")]
    pub sandboxes: Vec<SandboxInfo>,
    pub ret: RetCode,
    /// Number of nodes this window actually covered
    /// (`rsp.Size = len(nodeList)`), which is what says whether another window
    /// remains.
    #[serde(default, alias = "Size")]
    pub size: Option<i32>,
    /// Last node `Index` this window covered — the backend's own cursor, and
    /// what the walker advances on (`end_idx + 1` is the next node's position
    /// in both `IndexByPage` branches, `node.go`). It is a node *row id*
    /// (`Index: int(elem.ID)`), **not** a position, so it must not be compared
    /// against the healthy-node count the backend also reports as `Total` to
    /// decide whether more nodes remain — `size` answers that.
    #[serde(default, alias = "EndIdx")]
    pub end_idx: Option<i32>,
}

/// Restart bookkeeping from CubeMaster `restart_status`.
#[derive(Debug, Clone, Deserialize, Default)]
pub struct CubeRestartStatus {
    #[serde(default, alias = "restartPolicy")]
    pub restart_policy: String,
    #[serde(default, alias = "restartState")]
    pub restart_state: String,
    #[serde(default, alias = "restartCount")]
    pub restart_count: i32,
    #[serde(default, alias = "lastExitCode")]
    pub last_exit_code: Option<i32>,
    #[serde(default, alias = "lastExitReason")]
    pub last_exit_reason: String,
    #[serde(
        default,
        alias = "lastRestartAt",
        deserialize_with = "deserialize_optional_datetime"
    )]
    pub last_restart_at: Option<DateTime<Utc>>,
    #[serde(
        default,
        alias = "lastSuccessfulRestartAt",
        deserialize_with = "deserialize_optional_datetime"
    )]
    pub last_successful_restart_at: Option<DateTime<Utc>>,
    #[serde(
        default,
        alias = "lastFailedRestartAt",
        deserialize_with = "deserialize_optional_datetime"
    )]
    pub last_failed_restart_at: Option<DateTime<Utc>>,
    #[serde(
        default,
        alias = "nextRestartAt",
        deserialize_with = "deserialize_optional_datetime"
    )]
    pub next_restart_at: Option<DateTime<Utc>>,
}

/// One sandbox entry as returned by /cube/sandbox/list.
#[derive(Debug, Deserialize)]
pub struct SandboxInfo {
    pub sandbox_id: String,
    #[serde(default)]
    pub host_id: String,
    #[serde(default, deserialize_with = "deserialize_sandbox_status")]
    pub status: String,
    #[serde(default, deserialize_with = "deserialize_optional_datetime")]
    pub started_at: Option<DateTime<Utc>>,
    /// Unix nanoseconds from Cubelet sandbox.created_at — used as fallback for started_at.
    #[serde(default)]
    pub create_at: i64,
    #[serde(default, deserialize_with = "deserialize_optional_datetime")]
    pub end_at: Option<DateTime<Utc>>,
    #[serde(default, alias = "cpuCount")]
    pub cpu_count: i32,
    #[serde(default, alias = "memoryMB")]
    pub memory_mb: i32,
    #[serde(default)]
    pub cpu_milli: i32,
    #[serde(default)]
    pub memory_mib: i32,
    #[serde(default)]
    pub disk_size_mb: i32,
    #[serde(default)]
    pub template_id: String,
    #[serde(default)]
    pub backend: String,
    #[serde(default)]
    pub pause_snapshot_id: String,
    #[serde(default)]
    pub remote_status: String,
    #[serde(default)]
    pub annotations: HashMap<String, String>,
    #[serde(default)]
    pub labels: HashMap<String, String>,
    #[serde(default)]
    pub volume_mounts: Vec<CubeVolumeMount>,
    #[serde(default)]
    pub restart_status: Option<CubeRestartStatus>,
    #[serde(default)]
    pub auto_pause: Option<bool>,
    #[serde(default)]
    pub auto_resume: Option<bool>,
    #[serde(default)]
    pub cube_network_config: Option<CubeNetworkConfig>,
    #[serde(default)]
    pub end_at_status: Option<String>,
}

// ─── Get single sandbox ────────────────────────────────────────────────────
// CubeMaster GET /cube/sandbox/info returns: { requestID, ret, data: [{ sandbox_id, status, containers, namespace }] }

#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct GetSandboxResponse {
    #[serde(rename = "RequestID", alias = "requestID")]
    pub request_id: String,
    #[serde(default)]
    pub data: Vec<GetSandboxDataItem>,
    pub ret: RetCode,
}

#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct GetSandboxDataItem {
    #[serde(default)]
    pub sandbox_id: String,
    #[serde(default)]
    pub status: i32,
    #[serde(default)]
    pub host_id: String,
    #[serde(default)]
    pub error_reason: Option<String>,
    #[serde(default)]
    pub template_id: String,
    #[serde(default)]
    pub backend: String,
    #[serde(default)]
    pub pause_snapshot_id: String,
    #[serde(default)]
    pub remote_status: String,
    #[serde(default)]
    pub disk_size_mb: i32,
    #[serde(default)]
    pub annotations: HashMap<String, String>,
    #[serde(default)]
    pub labels: HashMap<String, String>,
    #[serde(default)]
    pub configured_qos: Option<CubeQosConfig>,
    #[serde(default)]
    pub containers: Vec<GetSandboxContainerItem>,
    #[serde(default)]
    pub namespace: String,
    /// Sandbox creation time in Unix nanoseconds. `end_at` below is
    /// millisecond-based.
    #[serde(default)]
    pub create_at: i64,
    #[serde(default, deserialize_with = "deserialize_optional_datetime")]
    pub end_at: Option<DateTime<Utc>>,
    #[serde(default)]
    pub volume_mounts: Vec<CubeVolumeMount>,
    #[serde(default)]
    pub restart_status: Option<CubeRestartStatus>,
    #[serde(default)]
    pub auto_pause: Option<bool>,
    #[serde(default)]
    pub auto_resume: Option<bool>,
    #[serde(default)]
    pub cube_network_config: Option<CubeNetworkConfig>,
    #[serde(default)]
    pub end_at_status: Option<String>,
    #[serde(default)]
    pub host_ip: String,
    #[serde(default)]
    pub sandbox_ip: String,
    #[serde(default)]
    pub exposed_port_endpoint: String,
    #[serde(default)]
    pub exposed_port_mode: String,
    #[serde(default)]
    pub exposed_port_host_port: i32,
}

#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct GetSandboxContainerItem {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub container_id: String,
    #[serde(default)]
    pub status: i32,
    #[serde(default)]
    pub image: String,
    #[serde(default)]
    pub create_at: i64,
    #[serde(default)]
    pub cpu: String,
    #[serde(default)]
    pub mem: String,
    #[serde(default)]
    pub cpu_milli: i32,
    #[serde(default)]
    pub memory_mib: i32,
    #[serde(rename = "type", default)]
    pub kind: String,
    #[serde(default)]
    pub pause_at: i64,
}

/// Normalized sandbox detail used by handlers (built from GetSandboxDataItem).
#[derive(Debug, Clone)]
#[allow(dead_code)]
pub struct SandboxDetail {
    pub sandbox_id: String,
    pub host_id: String,
    pub error_reason: Option<String>,
    pub instance_type: String,
    pub status: SandboxStatus,
    pub template_id: String,
    pub backend: Option<String>,
    pub pause_snapshot_id: Option<String>,
    pub pause_remote_status: Option<String>,
    pub started_at: Option<DateTime<Utc>>,
    pub end_at: Option<DateTime<Utc>>,
    pub cpu_count: i32,
    pub cpu_milli: i32,
    pub memory_mb: i32,
    pub disk_size_mb: i32,
    pub annotations: HashMap<String, String>,
    pub labels: HashMap<String, String>,
    pub volume_mounts: Vec<CubeVolumeMount>,
    pub restart_status: Option<CubeRestartStatus>,
    pub configured_qos: Option<CubeQosConfig>,
    pub auto_pause: Option<bool>,
    pub auto_resume: Option<bool>,
    pub cube_network_config: Option<CubeNetworkConfig>,
    pub end_at_status: Option<String>,
}

fn parse_cpu_millicores(s: &str) -> i32 {
    let value = s.trim();
    if value.is_empty() {
        return 0;
    }
    if let Some(milli) = value.strip_suffix('m') {
        // Clamp on overflow to match the decimal branch and CubeMaster's Go
        // parser, instead of silently truncating to 0.
        let value: i64 = milli.parse().unwrap_or(0).max(0);
        return value.min(i32::MAX as i64) as i32;
    }

    let cores = value.parse::<f64>().unwrap_or(0.0);
    if !cores.is_finite() || cores < 0.0 {
        return 0;
    }
    (cores * 1000.0).round().min(i32::MAX as f64) as i32
}

fn parse_mem_mib(s: &str) -> i32 {
    let value = s.trim();
    let (number, multiplier) = if let Some(number) = value.strip_suffix("Ki") {
        (number, 1024.0)
    } else if let Some(number) = value.strip_suffix("Mi") {
        (number, 1024.0 * 1024.0)
    } else if let Some(number) = value.strip_suffix("Gi") {
        (number, 1024.0 * 1024.0 * 1024.0)
    } else if let Some(number) = value.strip_suffix("Ti") {
        (number, 1024.0 * 1024.0 * 1024.0 * 1024.0)
    } else if let Some(number) = value.strip_suffix("KB") {
        (number, 1000.0)
    } else if let Some(number) = value.strip_suffix("MB") {
        (number, 1_000_000.0)
    } else if let Some(number) = value.strip_suffix("GB") {
        (number, 1_000_000_000.0)
    } else if let Some(number) = value.strip_suffix("TB") {
        (number, 1_000_000_000_000.0)
    } else if let Some(number) = value.strip_suffix('K') {
        (number, 1000.0)
    } else if let Some(number) = value.strip_suffix('M') {
        (number, 1_000_000.0)
    } else if let Some(number) = value.strip_suffix('G') {
        (number, 1_000_000_000.0)
    } else if let Some(number) = value.strip_suffix('T') {
        (number, 1_000_000_000_000.0)
    } else {
        (value, 1.0)
    };

    let bytes = number.parse::<f64>().unwrap_or(0.0) * multiplier;
    if !bytes.is_finite() || bytes <= 0.0 {
        return 0;
    }
    (bytes / (1024.0 * 1024.0)).ceil().min(i32::MAX as f64) as i32
}

pub(crate) fn disk_size_mb_from_annotations(annotations: &HashMap<String, String>) -> i32 {
    if let Some(raw) = annotations.get("cube.master.rootfs.writable_layer_size") {
        let mib = parse_mem_mib(raw);
        if mib > 0 {
            return mib;
        }
    }
    if let Some(raw) = annotations.get("cube.master.system_disk_size") {
        if let Ok(gib) = raw.trim().parse::<i64>() {
            if gib > 0 {
                return (gib.saturating_mul(1024)).min(i32::MAX as i64) as i32;
            }
        }
    }
    0
}

pub(crate) fn datetime_from_unix_nanos(value: i64) -> Option<DateTime<Utc>> {
    if value <= 0 {
        return None;
    }

    let seconds = value.div_euclid(1_000_000_000);
    let nanos = value.rem_euclid(1_000_000_000) as u32;
    DateTime::<Utc>::from_timestamp(seconds, nanos)
}

pub(crate) fn datetime_from_unix_millis(value: i64) -> Option<DateTime<Utc>> {
    if value <= 0 {
        return None;
    }
    let seconds = value.div_euclid(1_000);
    let nanos = (value.rem_euclid(1_000) as u32) * 1_000_000;
    DateTime::<Utc>::from_timestamp(seconds, nanos)
}

/// Deserialise an `Option<DateTime<Utc>>` from one of three on-the-wire
/// shapes our CubeMaster fleet has used over time:
///
///   * `null` or missing                 → `None`
///   * RFC 3339 string  ("2026-..Z")     → parsed via `DateTime::parse_from_rfc3339`
///   * integer / numeric string          → treated as unix-milliseconds
///
pub(crate) fn deserialize_optional_datetime<'de, D>(
    deserializer: D,
) -> Result<Option<DateTime<Utc>>, D::Error>
where
    D: Deserializer<'de>,
{
    use serde::de::Error;

    #[derive(Deserialize)]
    #[serde(untagged)]
    enum DateTimeValue {
        Null,
        Int(i64),
        Float(f64),
        Str(String),
    }

    let raw = Option::<DateTimeValue>::deserialize(deserializer)?;
    let parsed = match raw {
        None | Some(DateTimeValue::Null) => None,
        Some(DateTimeValue::Int(ms)) => datetime_from_unix_millis(ms),
        Some(DateTimeValue::Float(ms)) => datetime_from_unix_millis(ms.round() as i64),
        Some(DateTimeValue::Str(s)) => {
            let trimmed = s.trim();
            if trimmed.is_empty() {
                None
            } else if let Ok(ms) = trimmed.parse::<i64>() {
                datetime_from_unix_millis(ms)
            } else {
                Some(
                    DateTime::parse_from_rfc3339(trimmed)
                        .map_err(D::Error::custom)?
                        .with_timezone(&Utc),
                )
            }
        }
    };
    Ok(parsed)
}

#[derive(Deserialize)]
#[serde(untagged)]
enum SandboxStatusValue {
    Text(String),
    Number(i32),
}

fn sandbox_status_text_from_code(number: i32) -> &'static str {
    // CubeMaster CONTAINER_* status codes:
    // 0=CREATED, 1=RUNNING, 2=EXITED/STOPPED, 3=UNKNOWN, 4=PAUSING, 5=PAUSED
    match number {
        1 => "running",
        2 => "stopped",
        4 => "pausing",
        5 => "paused",
        _ => "unknown",
    }
}

fn deserialize_sandbox_status<'de, D>(deserializer: D) -> Result<String, D::Error>
where
    D: Deserializer<'de>,
{
    let value = Option::<SandboxStatusValue>::deserialize(deserializer)?;
    Ok(match value {
        Some(SandboxStatusValue::Text(text)) => normalize_sandbox_status_text(&text),
        Some(SandboxStatusValue::Number(number)) => {
            sandbox_status_text_from_code(number).to_string()
        }
        None => String::new(),
    })
}

fn normalize_sandbox_status_text(raw: &str) -> String {
    match raw.trim().to_lowercase().as_str() {
        "1" => sandbox_status_text_from_code(1).to_string(),
        "2" => sandbox_status_text_from_code(2).to_string(),
        "3" => sandbox_status_text_from_code(3).to_string(),
        "4" => sandbox_status_text_from_code(4).to_string(),
        "5" => sandbox_status_text_from_code(5).to_string(),
        "running" | "paused" | "pausing" | "stopped" | "error" => raw.trim().to_lowercase(),
        other => other.to_string(),
    }
}

pub(crate) fn extract_template_id(
    explicit_template_id: &str,
    annotations: &HashMap<String, String>,
    labels: &HashMap<String, String>,
) -> String {
    if !explicit_template_id.trim().is_empty() {
        return explicit_template_id.to_string();
    }
    annotations
        .get(TEMPLATE_ID_LABEL_KEY)
        .cloned()
        .or_else(|| labels.get(TEMPLATE_ID_LABEL_KEY).cloned())
        .unwrap_or_default()
}

impl GetSandboxResponse {
    /// Take the first item from `data` and convert to SandboxDetail. Returns None if data is empty.
    pub fn into_first_sandbox(self, instance_type: &str) -> Option<SandboxDetail> {
        let item = self.data.into_iter().next()?;
        let primary_container = item
            .containers
            .iter()
            .find(|c| c.kind == "sandbox" || c.container_id == item.sandbox_id)
            .or_else(|| item.containers.first());
        // Prefer CubeMaster's exact millicore/MiB values; fall back to parsing
        // the raw container spec strings for older CubeMaster responses.
        let cpu_milli = primary_container.map_or(0, |c| {
            if c.cpu_milli > 0 {
                c.cpu_milli
            } else {
                parse_cpu_millicores(&c.cpu)
            }
        });
        let memory_mb = primary_container.map_or(0, |c| {
            if c.memory_mib > 0 {
                c.memory_mib
            } else {
                parse_mem_mib(&c.mem)
            }
        });
        let status = match item.status {
            0 => SandboxStatus::Unknown, // CONTAINER_CREATED
            1 => SandboxStatus::Running, // CONTAINER_RUNNING
            2 => SandboxStatus::Stopped, // CONTAINER_EXITED
            3 => SandboxStatus::Unknown, // CONTAINER_UNKNOWN
            4 => SandboxStatus::Pausing, // CONTAINER_PAUSING
            5 => SandboxStatus::Paused,  // CONTAINER_PAUSED
            _ => SandboxStatus::Unknown,
        };
        let template_id = extract_template_id(&item.template_id, &item.annotations, &item.labels);
        let sid = item.sandbox_id;
        let disk_size_mb = if item.disk_size_mb > 0 {
            item.disk_size_mb
        } else {
            disk_size_mb_from_annotations(&item.annotations)
        };
        let non_empty = |v: String| {
            let trimmed = v.trim();
            if trimmed.is_empty() {
                None
            } else {
                Some(trimmed.to_string())
            }
        };
        Some(SandboxDetail {
            sandbox_id: sid.clone(),
            host_id: item.host_id,
            error_reason: item.error_reason.filter(|reason| !reason.trim().is_empty()),
            instance_type: instance_type.to_string(),
            status,
            template_id,
            backend: non_empty(item.backend),
            pause_snapshot_id: non_empty(item.pause_snapshot_id),
            pause_remote_status: non_empty(item.remote_status),
            started_at: datetime_from_unix_nanos(item.create_at)
                .or_else(|| primary_container.and_then(|c| datetime_from_unix_nanos(c.create_at))),
            end_at: item.end_at,
            cpu_count: cpu_milli / 1000,
            cpu_milli,
            memory_mb,
            disk_size_mb,
            annotations: item.annotations,
            labels: item.labels,
            volume_mounts: item.volume_mounts,
            restart_status: item.restart_status,
            configured_qos: item.configured_qos,
            auto_pause: item.auto_pause,
            auto_resume: item.auto_resume,
            cube_network_config: item.cube_network_config,
            end_at_status: item.end_at_status,
        })
    }
}

impl Default for SandboxStatus {
    fn default() -> Self {
        SandboxStatus::Unknown
    }
}

// ─── Update sandbox (pause / resume) ───────────────────────────────────────
// CubeMaster POST /cube/sandbox/update, action: "pause" | "resume"

#[derive(Debug, Serialize)]
pub struct SandboxUpdateRequest {
    #[serde(rename = "requestID")]
    pub request_id: String,
    #[serde(rename = "sandbox_id")]
    pub sandbox_id: String,
    #[serde(rename = "instance_type")]
    pub instance_type: String,
    /// "pause" | "resume"
    #[serde(rename = "action")]
    pub action: String,
    /// Idle timeout in seconds for resume. Omitted or 0 keeps the current
    /// timeout; -1 disables expiry; positive values start a new window.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub timeout: Option<i32>,
    /// Connect requests a minimum window; a direct resume may shorten it.
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub minimum_remaining: bool,
    /// Optional compute node IDs or host IPs eligible to host the sandbox when resuming.
    #[serde(rename = "distribution_scope", skip_serializing_if = "Option::is_none")]
    pub distribution_scope: Option<Vec<String>>,
}

#[derive(Debug, Deserialize)]
pub struct SandboxUpdateResponse {
    pub ret: RetCode,
}

// ─── Update sandbox network policy ────────────────────────────────────────
// ✅ Implemented: POST /cube/sandbox/network

#[derive(Debug, Serialize)]
pub struct SandboxNetworkRequest {
    #[serde(rename = "RequestID", alias = "requestID")]
    pub request_id: String,
    #[serde(rename = "sandboxID")]
    pub sandbox_id: String,
    #[serde(rename = "instanceType")]
    pub instance_type: String,
    /// Complete desired policy. Always sent, even when empty, because an empty
    /// policy is a meaningful request: it clears every egress rule.
    pub cube_network_config: CubeNetworkConfig,
}

#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct SandboxNetworkResponse {
    #[serde(rename = "RequestID", alias = "requestID")]
    pub request_id: String,
    #[serde(rename = "sandboxID", default)]
    pub sandbox_id: String,
    pub ret: RetCode,
}

// ─── Attach a plugin volume to a running sandbox ──────────────────────────
// POST /cube/sandbox/volume/attach

#[derive(Debug, Serialize)]
pub struct SandboxAttachVolumeRequest {
    #[serde(rename = "requestID")]
    pub request_id: String,
    #[serde(rename = "sandboxID")]
    pub sandbox_id: String,
    #[serde(rename = "instanceType")]
    pub instance_type: String,
    #[serde(rename = "volumeID")]
    pub volume_id: String,
    #[serde(rename = "containerPath")]
    pub container_path: String,
    /// CubeMaster's wire field is `readonly`, not `readOnly`.
    #[serde(rename = "readonly")]
    pub read_only: bool,
}

#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct SandboxAttachVolumeResponse {
    #[serde(rename = "requestID", alias = "RequestID", default)]
    pub request_id: String,
    #[serde(rename = "sandboxID", default)]
    pub sandbox_id: String,
    pub ret: RetCode,
}

// ─── Set sandbox timeout (absolute) ───────────────────────────────────────
// ✅ Implemented: POST /cube/sandbox/timeout

#[derive(Debug, Serialize)]
pub struct SandboxTimeoutRequest {
    #[serde(rename = "RequestID", alias = "requestID")]
    pub request_id: String,
    #[serde(rename = "sandboxID")]
    pub sandbox_id: String,
    #[serde(rename = "instanceType")]
    pub instance_type: String,
    /// New TTL in seconds from now.
    pub timeout: i32,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub minimum_remaining: bool,
}

#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct SandboxTimeoutResponse {
    #[serde(rename = "RequestID", alias = "requestID")]
    pub request_id: String,
    #[serde(rename = "sandboxID", default)]
    pub sandbox_id: String,
    #[serde(default, deserialize_with = "deserialize_optional_datetime")]
    pub end_at: Option<DateTime<Utc>>,
    pub ret: RetCode,
}

// ─── Refresh sandbox TTL (relative extend) ────────────────────────────────
// ✅ Implemented: POST /cube/sandbox/refresh

#[derive(Debug, Serialize)]
pub struct SandboxRefreshRequest {
    #[serde(rename = "RequestID", alias = "requestID")]
    pub request_id: String,
    #[serde(rename = "sandboxID")]
    pub sandbox_id: String,
    #[serde(rename = "instanceType")]
    pub instance_type: String,
    /// Seconds to add onto the current endAt.
    pub duration: i32,
}

#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct SandboxRefreshResponse {
    #[serde(rename = "RequestID", alias = "requestID")]
    pub request_id: String,
    #[serde(rename = "sandboxID", default)]
    pub sandbox_id: String,
    #[serde(default, deserialize_with = "deserialize_optional_datetime")]
    pub end_at: Option<DateTime<Utc>>,
    pub ret: RetCode,
}

// ─── Sandbox logs ──────────────────────────────────────────────────────────
// ✅ Implemented: POST /cube/sandbox/logs

#[derive(Debug, Serialize)]
pub struct SandboxLogsRequest {
    #[serde(rename = "sandboxID")]
    pub sandbox_id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub cursor: Option<i64>,
    /// Some(0) is a valid index and is serialized; None keeps the ms-only cursor.
    #[serde(rename = "cursorSeq", skip_serializing_if = "Option::is_none")]
    pub cursor_seq: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub tail: Option<bool>,
    pub limit: i32,
}

#[derive(Debug, Deserialize)]
pub struct SandboxLogsResponse {
    pub ret: RetCode,
    #[serde(default, deserialize_with = "deserialize_null_as_default")]
    pub logs: Vec<SandboxLogLine>,
    #[serde(default, rename = "nextCursor")]
    pub next_cursor: i64,
    #[serde(default, rename = "nextCursorSeq")]
    pub next_cursor_seq: i64,
    #[serde(default, rename = "hasMore")]
    pub has_more: bool,
}

/// A bare `#[serde(default)]` only covers a *missing* field, so an explicit
/// `null` would fail with `invalid type: null, expected a sequence`. See the
/// invariant documented on `SandboxLogsRes.Logs` in CubeMaster.
fn deserialize_null_as_default<'de, D, T>(deserializer: D) -> Result<T, D::Error>
where
    D: Deserializer<'de>,
    T: Default + Deserialize<'de>,
{
    Ok(Option::<T>::deserialize(deserializer)?.unwrap_or_default())
}

#[derive(Debug, Deserialize)]
pub struct SandboxLogLine {
    pub timestamp: DateTime<Utc>,
    pub message: String,
    #[serde(default)]
    pub level: String,
    #[serde(default)]
    pub module: Option<String>,
}

// ─── Snapshot APIs ─────────────────────────────────────────────────────

/// POST /cube/snapshot — request body.
#[derive(Debug, Serialize)]
pub struct CreateSnapshotRequest {
    pub request_id: String,
    pub sandbox_id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub ttl_seconds: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub display_name: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub backend: Option<String>,
    /// Canonical snapshot mode: full | fs-only.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub mode: Option<String>,
}

/// Snapshot resource as returned by CubeMaster.
#[derive(Debug, Deserialize, Clone)]
#[allow(dead_code)]
pub struct SnapshotResource {
    pub snapshot_id: String,
    #[serde(default)]
    pub expires_at: Option<DateTime<Utc>>,
    #[serde(default)]
    pub names: Vec<String>,
    #[serde(default)]
    pub display_name: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub origin_sandbox_id: String,
    #[serde(default)]
    pub origin_node_id: String,
    #[serde(default)]
    pub instance_type: String,
    #[serde(default)]
    pub storage_backend: String,
    #[serde(default)]
    pub backend: String,
    #[serde(default)]
    pub remote_status: String,
    /// Snapshot mode. Older Masters omit it; empty means full.
    #[serde(default)]
    pub mode: String,
    #[serde(default)]
    pub created_at: Option<DateTime<Utc>>,
    #[serde(default)]
    pub updated_at: Option<DateTime<Utc>>,
}

/// GET /cube/capabilities — the fields CubeAPI consumes.
///
/// The list is the set of `mode` values this Master accepts on create and fork.
/// It is empty when the Master predates the endpoint or its modes contract,
/// which is exactly the answer the caller needs: treated as "cannot do it".
#[derive(Debug, Deserialize, Default)]
pub struct CapabilitiesResponse {
    #[serde(default)]
    pub snapshot_modes: Vec<String>,
}

/// Slimmed mirror of CubeMaster's nested `operation` block returned alongside
/// snapshot create / rollback / delete responses.  Master populates the full
/// `templatecenter.SnapshotOperationInfo` (operation, phase, progress, error
/// message, audit timestamps, …) but CubeAPI only ever reads `operation_id`
/// (for the `x-operation-id` audit header) and `status` (used by
/// `ensure_operation_ready` to enforce CubeMaster's synchronous contract).
/// Anything else is recoverable via `GET /cube/operation/{id}` on master, so
/// we keep this type intentionally minimal — extra fields here only invite
/// dead-code drift the next time master adds a new column.
#[derive(Debug, Deserialize, Clone, Default)]
pub struct SnapshotOperationResource {
    #[serde(default)]
    pub operation_id: String,
    #[serde(default)]
    pub status: String,
}

/// POST /cube/snapshot — response.
///
/// The snapshot create flow is synchronous: by the time CubeMaster responds
/// `ret_code == 0`, the snapshot is already `READY` (or master returns an
/// error).  Callers therefore only need the `snapshot` payload to extract
/// the new `snapshot_id` and the populated names — the inner `operation`
/// block that older async clients consulted is intentionally not surfaced
/// on this struct.  If you need it for audit purposes, hit
/// `GET /cube/operation/{operation_id}` on master directly.
#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct CreateSnapshotResponse {
    #[serde(rename = "RequestID", alias = "requestID", default)]
    pub request_id: String,
    pub ret: RetCode,
    pub snapshot: SnapshotResource,
}

/// GET /cube/snapshot — query params (built manually as query string).
#[derive(Debug)]
pub struct ListSnapshotsRequest {
    pub request_id: String,
    pub instance_type: String,
    pub sandbox_id: Option<String>,
    pub name: Option<String>,
    pub status: Option<String>,
    pub limit: Option<i32>,
    pub next_token: Option<String>,
}

/// GET /cube/snapshot — response.
#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct ListSnapshotsResponse {
    #[serde(rename = "RequestID", alias = "requestID", default)]
    pub request_id: String,
    pub ret: RetCode,
    #[serde(default, alias = "data")]
    pub items: Vec<SnapshotResource>,
    #[serde(default)]
    pub next_token: String,
}

/// DELETE /cube/snapshot/{snapshot_id} — request body.
#[derive(Debug, Serialize)]
pub struct DeleteSnapshotRequest {
    pub request_id: String,
    pub instance_type: String,
}

/// DELETE /cube/snapshot/{snapshot_id} — response.
#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct DeleteSnapshotResponse {
    #[serde(rename = "RequestID", alias = "requestID", default)]
    pub request_id: String,
    pub ret: RetCode,
    #[serde(default)]
    pub snapshot_id: String,
    #[serde(default)]
    pub operation_id: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub operation: Option<SnapshotOperationResource>,
}

impl DeleteSnapshotResponse {
    pub fn operation_id(&self) -> Option<&str> {
        if let Some(value) = non_empty_str(self.operation_id.as_str()) {
            return Some(value);
        }
        self.operation
            .as_ref()
            .map(|operation| operation.operation_id.as_str())
            .and_then(non_empty_str)
    }

    pub fn status(&self) -> Option<&str> {
        if let Some(value) = non_empty_str(self.status.as_str()) {
            return Some(value);
        }
        self.operation
            .as_ref()
            .map(|operation| operation.status.as_str())
            .and_then(non_empty_str)
    }
}

/// POST /cube/sandbox/{sandbox_id}/rollback — request body.
#[derive(Debug, Serialize)]
pub struct RollbackRequest {
    pub request_id: String,
    pub snapshot_id: String,
    pub instance_type: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub backend: Option<String>,
}

/// POST /cube/sandbox/{sandbox_id}/rollback — response.
#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct RollbackResponse {
    #[serde(rename = "RequestID", alias = "requestID", default)]
    pub request_id: String,
    pub ret: RetCode,
    #[serde(default)]
    pub sandbox_id: String,
    #[serde(default)]
    pub snapshot_id: String,
    #[serde(default)]
    pub operation_id: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub operation: Option<SnapshotOperationResource>,
}

impl RollbackResponse {
    pub fn operation_id(&self) -> Option<&str> {
        if let Some(value) = non_empty_str(self.operation_id.as_str()) {
            return Some(value);
        }
        self.operation
            .as_ref()
            .map(|operation| operation.operation_id.as_str())
            .and_then(non_empty_str)
    }

    pub fn status(&self) -> Option<&str> {
        if let Some(value) = non_empty_str(self.status.as_str()) {
            return Some(value);
        }
        self.operation
            .as_ref()
            .map(|operation| operation.status.as_str())
            .and_then(non_empty_str)
    }
}

// `OperationResponse` (the wrapper for `GET /cube/operation/{id}`) used to
// live here.  It was removed alongside `CubeMasterClient::get_operation` once
// the snapshot create/rollback/delete contracts became synchronous, so the
// only consumer of `/cube/operation/{id}` left in the system is human audit.
// If a programmatic consumer comes back, restore the wrapper next to the
// commented-out method on `CubeMasterClient`.

// ─── POST /cube/sandbox/{sandbox_id}/fork ─────────────────────────────────
//
// Mirror of CubeMaster's server-side fork (pkg/service/httpservice/cube/fork.go):
// it snapshots the source sandbox once, derives `count` sandboxes from that
// snapshot with bounded concurrency, and returns one result per requested fork
// (each either a created sandbox or a business error). CubeAPI forwards the
// whole `results` array verbatim and only re-shapes each element into the
// E2B-compatible `{ sandbox | error }` model (see services::sandboxes::fork).

/// POST /cube/sandbox/{sandbox_id}/fork — request body.
#[derive(Debug, Serialize)]
pub struct ForkSandboxRequest {
    #[serde(
        rename = "request_id",
        skip_serializing_if = "String::is_empty",
        default
    )]
    pub request_id: String,
    /// Number of fork sandboxes to derive (1..=100).
    #[serde(skip_serializing_if = "is_zero", default)]
    pub count: i32,
    /// Optional idle TTL (seconds) applied to each forked sandbox.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub timeout: Option<i32>,
    /// Canonical snapshot mode for the one shared fork snapshot.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub mode: Option<String>,
}

fn is_zero(value: &i32) -> bool {
    *value == 0
}

/// One created sandbox inside a successful fork result — a slim mirror of
/// CubeMaster's `types.CreateCubeSandboxRes`. Only the fields CubeAPI needs to
/// assemble an E2B `Sandbox` are surfaced.
#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct ForkSandbox {
    #[serde(default)]
    pub sandbox_id: String,
    #[serde(default)]
    pub sandbox_ip: String,
    #[serde(default)]
    pub host_id: String,
    #[serde(default)]
    pub host_ip: String,
    /// Per-sandbox traffic token, populated only when the derived sandbox is
    /// not publicly reachable (`allowPublicTraffic=false`).
    #[serde(default)]
    pub traffic_access_token: Option<String>,
    /// Generic extension metadata echoed by CubeMaster (may carry envd version).
    #[serde(default)]
    pub ext_info: HashMap<String, String>,
}

/// One element of the `results` array: exactly one of `sandbox` or `ret` is
/// present, encoding per-fork success/failure independently.
#[derive(Debug, Deserialize)]
pub struct ForkSandboxResult {
    #[serde(default)]
    pub sandbox: Option<ForkSandbox>,
    #[serde(default)]
    pub ret: Option<RetCode>,
}

/// POST /cube/sandbox/{sandbox_id}/fork — response envelope.
#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct ForkSandboxResponse {
    #[serde(rename = "RequestID", alias = "requestID", default)]
    pub request_id: String,
    pub ret: RetCode,
    #[serde(default)]
    pub results: Vec<ForkSandboxResult>,
}

// Returns the trimmed slice of `value` if it contains any non-whitespace
// characters, otherwise `None`.
//
// We intentionally return the trimmed slice (not the original) because the
// only callers feed the result into places that reject surrounding whitespace
// downstream — most importantly the `x-operation-id` HTTP response header, where
// `HeaderValue::from_str` would accept the spaces as valid `field-value`
// octets but RFC 9110 then requires recipients to strip them, producing a
// header value that drifts between hops. Trimming here keeps the
// "non-empty" promise and the actual returned bytes consistent.
fn non_empty_str(value: &str) -> Option<&str> {
    let trimmed = value.trim();
    (!trimmed.is_empty()).then_some(trimmed)
}

// ─── Helper: parse HTTP response ───────────────────────────────────────────

async fn parse_response<T: for<'de> Deserialize<'de>>(
    resp: reqwest::Response,
) -> Result<T, CubeMasterError> {
    let status = resp.status();
    let body = resp.text().await.map_err(CubeMasterError::Http)?;

    // Try to parse the envelope first — CubeMaster may return HTTP 200 even on
    // logical failures, with ret.ret_code != 0.
    if let Ok(parsed) = serde_json::from_str::<serde_json::Value>(&body) {
        let ret_code = parsed
            .get("ret")
            .and_then(|r| r.get("ret_code"))
            .and_then(|c| c.as_i64())
            .map(|v| v as i32);

        if let Some(code) = ret_code {
            if code != 0 && code != 200 {
                let msg = parsed
                    .get("ret")
                    .and_then(|r| r.get("ret_msg"))
                    .and_then(|m| m.as_str())
                    .unwrap_or(&body)
                    .to_string();
                return Err(CubeMasterError::Api {
                    ret_code: code,
                    ret_msg: msg,
                });
            }
        } else if !status.is_success() {
            // No ret envelope, but HTTP error
            let code = status.as_u16() as i32;
            return Err(CubeMasterError::Api {
                ret_code: code,
                ret_msg: body,
            });
        }
    } else if !status.is_success() {
        return Err(CubeMasterError::Api {
            ret_code: status.as_u16() as i32,
            ret_msg: body,
        });
    }

    serde_json::from_str::<T>(&body)
        .map_err(|e| CubeMasterError::Deserialize(format!("{e}: body={body}")))
}

// ─── Templates ─────────────────────────────────────────────────────────────
// Maps CubeMaster /cube/template* responses.

/// Summary entry returned by GET /cube/template (list mode).
#[derive(Debug, Deserialize, Clone)]
pub struct TemplateSummaryItem {
    #[serde(default)]
    pub template_id: String,
    #[serde(default)]
    pub instance_type: String,
    #[serde(default)]
    pub version: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub last_error: String,
    #[serde(default)]
    pub display_name: String,
    #[serde(default)]
    pub created_at: String,
    #[serde(default)]
    pub image_info: String,
    #[serde(default)]
    pub job_id: String,
}

/// Envelope for GET /cube/template (list mode).
#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct TemplateListResponse {
    #[serde(rename = "RequestID", alias = "requestID", default)]
    pub request_id: String,
    #[serde(default)]
    pub data: Vec<TemplateSummaryItem>,
    pub ret: RetCode,
}

/// Envelope for GET /cube/template?template_id=... (detail) and
/// POST /cube/template (create).
#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct TemplateResponse {
    #[serde(rename = "RequestID", alias = "requestID", default)]
    pub request_id: String,
    pub ret: RetCode,
    #[serde(default)]
    pub template_id: String,
    #[serde(default)]
    pub instance_type: String,
    #[serde(default)]
    pub version: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub last_error: String,
    #[serde(default)]
    pub job_id: String,
    #[serde(default)]
    pub display_name: String,
    #[serde(default)]
    pub created_at: String,
    /// Opaque replica list (node placement). Left as raw JSON to avoid
    /// coupling to CubeMaster-internal types.
    #[serde(default)]
    pub replicas: Vec<serde_json::Value>,
    #[serde(default)]
    pub create_request: Option<serde_json::Value>,
    #[serde(default)]
    pub configured_qos: Option<CubeQosConfig>,
}

/// Body for DELETE /cube/template.
#[derive(Debug, Serialize)]
pub struct TemplateDeleteRequest {
    #[serde(rename = "RequestID", alias = "requestID")]
    pub request_id: String,
    pub template_id: String,
    pub instance_type: String,
    #[serde(default)]
    pub sync: bool,
}

/// Bare envelope used when CubeMaster only returns `ret`.
#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct RetEnvelope {
    #[serde(rename = "RequestID", alias = "requestID", default)]
    pub request_id: String,
    pub ret: RetCode,
}

#[derive(Debug, Deserialize, Default, Clone)]
pub struct TemplateCompatSummary {
    #[serde(default)]
    pub stale_templates: i32,
    #[serde(default)]
    pub stale_replicas: i32,
    #[serde(default)]
    pub affected_nodes: i32,
    #[serde(default)]
    pub missing_replicas: i32,
    #[serde(default)]
    pub unknown_replicas: i32,
}

#[derive(Debug, Deserialize, Default, Clone)]
pub struct TemplateNodeCompat {
    #[serde(default)]
    pub node_id: String,
    #[serde(default)]
    pub node_ip: String,
    #[serde(default)]
    pub compat_status: String,
    #[serde(default)]
    pub bound_guest_image_version: String,
    #[serde(default)]
    pub current_guest_image_version: String,
    #[serde(default)]
    pub bound_agent_version: String,
    #[serde(default)]
    pub current_agent_version: String,
    #[serde(default)]
    pub bound_kernel_version: String,
    #[serde(default)]
    pub current_kernel_version: String,
}

#[derive(Debug, Deserialize, Default, Clone)]
pub struct TemplateCompatRow {
    #[serde(default)]
    pub template_id: String,
    #[serde(default)]
    pub instance_type: String,
    #[serde(default)]
    pub overall: String,
    #[serde(default)]
    pub nodes: Vec<TemplateNodeCompat>,
}

#[derive(Debug, Deserialize, Default, Clone)]
pub struct TemplateCompatMatrix {
    #[serde(default)]
    pub summary: TemplateCompatSummary,
    #[serde(default)]
    pub templates: Vec<TemplateCompatRow>,
}

#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct TemplateCompatResponse {
    #[serde(rename = "RequestID", alias = "requestID", default)]
    pub request_id: String,
    pub ret: RetCode,
    #[serde(default)]
    pub data: Option<TemplateCompatMatrix>,
}

#[derive(Debug, Serialize)]
pub struct TemplateCompatAdoptRequest {
    pub action: String,
    pub template_id: String,
}

#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct TemplateCompatAdoptResponse {
    #[serde(rename = "RequestID", alias = "requestID", default)]
    pub request_id: String,
    pub ret: RetCode,
    #[serde(default)]
    pub updated: i32,
}

/// Body for POST /cube/template/from-image.
#[derive(Debug, Serialize)]
pub struct CreateTemplateFromImageReq {
    #[serde(rename = "requestID")]
    pub request_id: String,
    pub instance_type: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub template_id: String,
    /// CubeMaster field name for the source image.
    pub source_image_ref: String,
    /// Writable layer size, e.g. "1G".
    #[serde(skip_serializing_if = "Option::is_none")]
    pub writable_layer_size: Option<String>,
    /// Human-readable stable template alias.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub alias: Option<String>,
    /// Ports exposed by the container.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub exposed_ports: Option<Vec<u16>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub network_type: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub registry_username: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub registry_password: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub distribution_scope: Option<Vec<String>>,
    /// Container-level overrides (probe, resources, envs).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub container_overrides: Option<CreateTemplateContainerOverrides>,
    /// Network / internet-access context.
    #[serde(
        rename = "cube_network_config",
        skip_serializing_if = "Option::is_none"
    )]
    pub cube_network_config: Option<CreateTemplateCubeNetworkConfig>,
    /// Whether the template build sandbox should include ivshmem.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub enable_ivshmem: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub qos: Option<CubeQosConfig>,
    /// Whether CubeMaster bakes the CubeEgress root CA into the template rootfs.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub with_cube_ca: Option<bool>,
    /// Configure application CA environment defaults (server default: true).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub with_cube_ca_env: Option<bool>,
    /// CoW backend ("xfs" | "jfs" | "cubestor"); empty means historical xfs path.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub backend: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub lifecycle: Option<TemplateLifecycleCommands>,
    /// Maximum hotplug vCPU ceiling, e.g. "8000m".
    #[serde(skip_serializing_if = "Option::is_none")]
    pub max_cpu: Option<String>,
    /// Maximum hotplug memory ceiling, e.g. "8192Mi".
    #[serde(skip_serializing_if = "Option::is_none")]
    pub max_memory: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct CubeQosConfig {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub network: Option<CubeNetworkQosConfig>,
    #[serde(rename = "blockIo", default, skip_serializing_if = "Option::is_none")]
    pub block_io: Option<CubeBlockIoQosConfig>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct CubeNetworkQosConfig {
    #[serde(
        rename = "bandwidthMbps",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub bandwidth_mbps: Option<u32>,
    #[serde(
        rename = "packetsPerSecond",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub packets_per_second: Option<u32>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct CubeBlockIoQosConfig {
    #[serde(
        rename = "throughputMiBps",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub throughput_mibps: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub iops: Option<u32>,
}

/// Minimal container overrides for template creation.
#[derive(Debug, Serialize)]
pub struct CreateTemplateContainerOverrides {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub command: Option<Vec<String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub args: Option<Vec<String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub probe: Option<Probe>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub resources: Option<CreateTemplateResources>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub envs: Option<Vec<CreateTemplateEnv>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub dns_config: Option<DnsConfig>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub host_aliases: Option<Vec<HostAlias>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub security_context: Option<TemplateSecurityContext>,
}

#[derive(Debug, Serialize)]
pub struct TemplateLifecycleCommands {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub post_start: Option<Vec<String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub pre_stop: Option<Vec<String>>,
}

/// Numeric uid/gid wrapper expected by CubeMaster `Int64Value`.
#[derive(Debug, Serialize, Clone, PartialEq, Eq)]
pub struct TemplateInt64Value {
    pub value: i64,
}

/// User fields for a template container. Privileged stays on so the guest can
/// still set up devices; only the process uid/gid changes.
#[derive(Debug, Serialize, Clone, PartialEq, Eq)]
pub struct TemplateSecurityContext {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub privileged: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub run_as_user: Option<TemplateInt64Value>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub run_as_group: Option<TemplateInt64Value>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub run_as_username: Option<String>,
}

/// CPU / memory resources for template container or sandbox override.
#[derive(Debug, Serialize, Clone)]
pub struct CreateTemplateResources {
    /// CPU in millicores, e.g. "2000m".
    #[serde(skip_serializing_if = "Option::is_none")]
    pub cpu: Option<String>,
    /// Memory, e.g. "2000Mi".
    #[serde(skip_serializing_if = "Option::is_none")]
    pub mem: Option<String>,
}

/// Key-value env var.
#[derive(Debug, Serialize)]
pub struct CreateTemplateEnv {
    pub key: String,
    pub value: String,
}

/// Network config for template creation.
#[derive(Debug, Serialize)]
pub struct CreateTemplateCubeNetworkConfig {
    #[serde(
        rename = "allowInternetAccess",
        skip_serializing_if = "Option::is_none"
    )]
    pub allow_internet_access: Option<bool>,
    #[serde(rename = "allowOut", skip_serializing_if = "Vec::is_empty")]
    pub allow_out: Vec<String>,
    #[serde(rename = "denyOut", skip_serializing_if = "Vec::is_empty")]
    pub deny_out: Vec<String>,
}

/// Body for POST /cube/template/redo (rebuild).
#[derive(Debug, Serialize)]
pub struct RedoTemplateReq {
    #[serde(rename = "requestID", alias = "RequestID")]
    pub request_id: String,
    pub template_id: String,
    #[serde(flatten)]
    pub extra: serde_json::Map<String, serde_json::Value>,
}

/// Envelope for template-build jobs (from-image / redo).
#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct TemplateJobResponse {
    #[serde(rename = "RequestID", alias = "requestID", default)]
    pub request_id: String,
    pub ret: RetCode,
    #[serde(default)]
    pub job: Option<TemplateJob>,
}

#[derive(Debug, Deserialize, Clone)]
#[allow(dead_code)]
pub struct TemplateJob {
    #[serde(default)]
    pub job_id: String,
    #[serde(default)]
    pub template_id: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub phase: String,
    #[serde(default)]
    pub progress: i32,
    #[serde(default)]
    pub error_message: String,
    #[serde(default)]
    pub attempt_no: i32,
    #[serde(default)]
    pub retry_of_job_id: String,
}

/// Envelope for GET /cube/template/build/{id}/status.
#[derive(Debug, Deserialize)]
#[allow(dead_code)]
pub struct TemplateBuildStatusResponse {
    pub ret: RetCode,
    #[serde(default)]
    pub build_id: String,
    #[serde(default)]
    pub template_id: String,
    #[serde(default)]
    pub attempt_no: i32,
    #[serde(default)]
    pub retry_of_job_id: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub progress: i32,
    #[serde(default)]
    pub message: String,
}

#[cfg(test)]
mod tests {
    use super::{parse_cpu_millicores, parse_mem_mib};

    use super::{
        non_empty_str, validate_path_segment, validate_volume_id, CubeMasterError,
        GetSandboxResponse, SandboxInfo, TemplateResponse, TemplateSummaryItem,
    };

    // CubeMaster answers a sandbox with no log entries with `"logs": null`.
    // That has to decode to an empty list, not fail the whole response, or
    // GET /sandboxes/{id}/logs and /v2/sandboxes/{id}/logs return 500.
    #[test]
    fn authed_client_hot_reloads_token_file_with_cache() {
        let dir = std::env::temp_dir().join(format!("cubeapi-auth-test-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let file = dir.join("token");
        let path = file.to_str().unwrap();
        let client = super::AuthedClient::new(reqwest::Client::new());

        // Missing file falls back to env and is cached within TTL.
        let hdr = client
            .bearer_header_from(std::time::Duration::from_secs(30), path, "env-tok")
            .unwrap();
        assert_eq!(hdr.to_str().unwrap(), "Bearer env-tok");

        std::fs::write(&file, "new-tok,old-tok\n").unwrap();
        let cached = client
            .bearer_header_from(std::time::Duration::from_secs(30), path, "env-tok")
            .unwrap();
        assert_eq!(cached.to_str().unwrap(), "Bearer env-tok");

        // After TTL expires, file token takes over.
        let reloaded = client
            .bearer_header_from(std::time::Duration::ZERO, path, "env-tok")
            .unwrap();
        assert_eq!(reloaded.to_str().unwrap(), "Bearer new-tok");

        // Deleting file keeps last-known value (no fail-open/fallback flap).
        std::fs::remove_file(&file).unwrap();
        let kept = client
            .bearer_header_from(std::time::Duration::ZERO, path, "env-tok")
            .unwrap();
        assert_eq!(kept.to_str().unwrap(), "Bearer new-tok");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn sandbox_logs_response_accepts_null_logs() {
        let body = r#"{"ret":{"ret_code":0,"ret_msg":""},"logs":null,"hasMore":false}"#;
        let response: super::SandboxLogsResponse =
            serde_json::from_str(body).expect("null logs must decode to an empty list");
        assert!(response.logs.is_empty());
        assert_eq!(response.ret.ret_code, 0);
    }

    #[test]
    fn sandbox_logs_response_accepts_missing_logs() {
        let body = r#"{"ret":{"ret_code":0,"ret_msg":""}}"#;
        let response: super::SandboxLogsResponse =
            serde_json::from_str(body).expect("missing logs must decode to an empty list");
        assert!(response.logs.is_empty());
    }

    #[test]
    fn sandbox_logs_response_keeps_entries() {
        let body = r#"{"ret":{"ret_code":0,"ret_msg":""},"logs":[
            {"timestamp":"2026-11-24T06:03:55.455501721Z","message":"create req start","level":"info"}
        ],"hasMore":false}"#;
        let response: super::SandboxLogsResponse =
            serde_json::from_str(body).expect("non-empty logs must decode");
        assert_eq!(response.logs.len(), 1);
        assert_eq!(response.logs[0].message, "create req start");
    }

    // A wrong payload type must still be rejected: the null tolerance must not
    // silently swallow a malformed response.
    #[test]
    fn sandbox_logs_response_rejects_wrong_type() {
        let body = r#"{"ret":{"ret_code":0,"ret_msg":""},"logs":"nope"}"#;
        assert!(serde_json::from_str::<super::SandboxLogsResponse>(body).is_err());
    }

    #[tokio::test]
    async fn exposed_port_info_uses_explicit_host_port_sentinel() {
        use axum::{extract::Request, routing::get, Router};
        use std::sync::{Arc, Mutex};

        let seen = Arc::new(Mutex::new(None::<String>));
        let captured = seen.clone();
        let app = Router::new().route(
            "/cube/sandbox/info",
            get(move |request: Request| {
                let captured = captured.clone();
                async move {
                    let value = request
                        .headers()
                        .get("X-Cube-Caller-Host-IP")
                        .and_then(|v| v.to_str().ok())
                        .unwrap_or_default()
                        .to_string();
                    *captured.lock().unwrap() = Some(value);
                    axum::Json(serde_json::json!({
                        "requestID": "req-test",
                        "ret": {"ret_code": 200, "ret_msg": "success"},
                        "data": []
                    }))
                }
            }),
        );
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let address = listener.local_addr().unwrap();
        let server = tokio::spawn(async move {
            axum::serve(listener, app).await.unwrap();
        });

        let client =
            super::CubeMasterClient::new(format!("http://{address}"), reqwest::Client::new());
        let response = client
            .get_sandbox_exposed_port("sb-test", 8080)
            .await
            .unwrap();
        assert!(response.data.is_empty());
        assert_eq!(seen.lock().unwrap().as_deref(), Some("0.0.0.0"));
        server.abort();
    }

    #[test]
    fn sandbox_info_tolerates_egress_rules_without_match_or_action() {
        // Go's types.EgressRule marks match/action omitempty, so a persisted
        // template rule can carry neither; strict decode would 500 the response.
        let info: SandboxInfo = serde_json::from_value(serde_json::json!({
            "sandbox_id": "sb-1",
            "status": 1,
            "cube_network_config": {
                "rules": [
                    {"name": "tpl-rule"},
                    {"name": "host-rule", "match": {"host": "api.example.com"}}
                ]
            }
        }))
        .expect("rules without match/action must not fail the whole decode");

        let config = info.cube_network_config.expect("network config");
        assert_eq!(config.rules.len(), 2);
        assert!(config.rules[0].r#match.sni.is_none());
        assert!(!config.rules[0].action.allow);
    }

    #[test]
    fn non_empty_str_trims_surrounding_whitespace() {
        assert_eq!(non_empty_str(" op-1 "), Some("op-1"));
        assert_eq!(non_empty_str("\top-1\n"), Some("op-1"));
        assert_eq!(non_empty_str("op-1"), Some("op-1"));
    }

    #[test]
    fn non_empty_str_treats_blank_input_as_none() {
        assert_eq!(non_empty_str(""), None);
        assert_eq!(non_empty_str("   "), None);
        assert_eq!(non_empty_str("\t\n"), None);
    }

    #[test]
    fn build_id_path_segment_accepts_alphanumeric_and_hyphen() {
        for value in [
            "abc-123",
            "snap-5e40d162cda74b58a527037b",
            "tpl-abcdef0123456789",
            "sb-1",
            "op-9",
            "ABC123",
        ] {
            if let Err(err) = validate_path_segment("build_id", value) {
                panic!("expected {value:?} to be accepted, got {err:?}");
            }
        }
    }

    #[test]
    fn build_id_path_segment_rejects_path_control_characters() {
        for value in ["../../x", "abc/123", "abc?x=1", ""] {
            let err = validate_path_segment("build_id", value)
                .expect_err("build id should reject path control characters");

            assert!(matches!(
                err,
                CubeMasterError::InvalidPathParameter {
                    name: "build_id",
                    ..
                }
            ));
        }
    }

    #[test]
    fn volume_id_accepts_underscore_like_create_name() {
        for value in ["my_data", "vol-1", "abc_123-x", "A"] {
            validate_volume_id(value).unwrap_or_else(|err| {
                panic!("expected volume id {value:?} to be accepted, got {err:?}")
            });
        }
    }

    #[test]
    fn volume_id_rejects_invalid_characters() {
        for value in ["", "my.data", "vol/1", "a:b", "../../x"] {
            let err =
                validate_volume_id(value).expect_err("volume id should reject invalid characters");
            assert!(matches!(
                err,
                CubeMasterError::InvalidPathParameter {
                    name: "volume_id",
                    ..
                }
            ));
        }
    }

    /// CubeMaster only emits IDs with `[A-Za-z0-9-]`; the wrapper rejects every
    /// other byte so that a stray `_`, `.`, or `:` in user input fails fast at
    /// the API boundary instead of corrupting downstream URLs (Bug 4).
    #[test]
    fn build_id_path_segment_rejects_non_canonical_characters() {
        for value in [
            "abc_123",
            "abc.123",
            "abc:123",
            "abc 123",
            "abc#123",
            "abc@123",
            "abc%2F123",
            "héllo",
            "..",
            ".",
        ] {
            match validate_path_segment("snapshot_id", value) {
                Err(CubeMasterError::InvalidPathParameter { name, .. }) => {
                    assert_eq!(name, "snapshot_id");
                }
                Err(other) => panic!("unexpected error variant for {value:?}: {other:?}"),
                Ok(()) => panic!("validator unexpectedly accepted {value:?}"),
            }
        }
    }

    #[test]
    fn sandbox_info_deserializes_resource_fields_from_list_payload() {
        let payload = serde_json::json!({
            "sandbox_id": "sb-1",
            "host_id": "host-1",
            "status": 1,
            "cpu_count": 2,
            "memory_mb": 2048,
            "template_id": "tpl-1",
            "labels": { "user": "alice" }
        });

        let info: SandboxInfo =
            serde_json::from_value(payload).expect("sandbox info should deserialize");
        assert_eq!(info.cpu_count, 2);
        assert_eq!(info.memory_mb, 2048);
        assert_eq!(info.template_id, "tpl-1");
    }

    #[test]
    fn sandbox_info_accepts_camel_case_resource_aliases() {
        let payload = serde_json::json!({
            "sandbox_id": "sb-2",
            "cpuCount": 4,
            "memoryMB": 4096
        });

        let info: SandboxInfo =
            serde_json::from_value(payload).expect("sandbox info should deserialize aliases");
        assert_eq!(info.cpu_count, 4);
        assert_eq!(info.memory_mb, 4096);
    }

    #[test]
    fn sandbox_info_deserializes_exact_resource_fields() {
        let payload = serde_json::json!({
            "sandbox_id": "sb-small",
            "cpu_count": 0,
            "memory_mb": 537,
            "cpu_milli": 500,
            "memory_mib": 512
        });

        let info: SandboxInfo =
            serde_json::from_value(payload).expect("exact resource fields should deserialize");
        assert_eq!(info.cpu_milli, 500);
        assert_eq!(info.memory_mib, 512);
    }

    #[test]
    fn quantity_parsers_preserve_millicores_and_mib() {
        assert_eq!(parse_cpu_millicores("100m"), 100);
        assert_eq!(parse_cpu_millicores("0.5"), 500);
        // Overflow clamps to i32::MAX in both the m-suffix and decimal branches
        // instead of silently returning 0.
        assert_eq!(parse_cpu_millicores("9999999999999m"), i32::MAX);
        assert_eq!(parse_cpu_millicores("9999999999999"), i32::MAX);
        assert_eq!(parse_mem_mib("512Mi"), 512);
        assert_eq!(parse_mem_mib("2Gi"), 2048);
        assert_eq!(parse_mem_mib("537M"), 513);
    }

    #[test]
    fn template_summary_item_deserializes_display_name() {
        let item: TemplateSummaryItem = serde_json::from_value(serde_json::json!({
            "template_id": "tpl-1",
            "display_name": "stable-python",
            "status": "ready"
        }))
        .expect("summary should deserialize");

        assert_eq!(item.display_name, "stable-python");
    }

    #[test]
    fn template_response_deserializes_display_name() {
        let resp: TemplateResponse = serde_json::from_value(serde_json::json!({
            "ret": {"ret_code": 0, "ret_msg": "success"},
            "template_id": "tpl-1",
            "display_name": "stable-python",
            "created_at": "2026-07-06T00:00:00Z",
            "status": "ready"
        }))
        .expect("response should deserialize");

        assert_eq!(resp.display_name, "stable-python");
        assert_eq!(resp.created_at, "2026-07-06T00:00:00Z");
    }

    #[test]
    fn get_sandbox_prefers_sandbox_container_timestamps_and_host() {
        let payload = serde_json::json!({
            "requestID": "req-1",
            "ret": { "ret_code": 0, "ret_msg": "ok" },
            "data": [{
                "sandbox_id": "sb-1",
                "host_id": "host-1",
                "status": 1,
                "template_id": "tpl-1",
                "configured_qos": {
                    "network": { "bandwidthMbps": 100 }
                },
                "error_reason": "OOMKilled",
                "containers": [
                    {
                        "container_id": "workload-1",
                        "type": "workload",
                        "create_at": 1713953785140309977i64,
                        "cpu": "500m",
                        "mem": "512Mi"
                    },
                    {
                        "container_id": "sb-1",
                        "type": "sandbox",
                        "create_at": 1713953785140309977i64,
                        "cpu": "2000m",
                        "mem": "2048Mi"
                    }
                ]
            }]
        });

        let response: GetSandboxResponse =
            serde_json::from_value(payload).expect("response should deserialize");
        let detail = response
            .into_first_sandbox("cubebox")
            .expect("detail should exist");

        assert_eq!(detail.host_id, "host-1");
        assert_eq!(detail.error_reason.as_deref(), Some("OOMKilled"));
        assert_eq!(detail.cpu_count, 2);
        assert_eq!(detail.cpu_milli, 2000);
        assert_eq!(detail.memory_mb, 2048);
        assert_eq!(
            detail
                .configured_qos
                .as_ref()
                .and_then(|qos| qos.network.as_ref())
                .and_then(|network| network.bandwidth_mbps),
            Some(100)
        );
        assert_eq!(
            detail
                .started_at
                .expect("start time should exist")
                .timestamp_nanos_opt(),
            Some(1713953785140309977)
        );
    }

    #[test]
    fn get_sandbox_prefers_exact_container_resource_fields() {
        // CubeMaster now emits cpu_milli/memory_mib per container. The detail
        // path must consume those instead of re-parsing the raw spec strings,
        // which fail on fractional millicores such as "250.5m".
        let payload = serde_json::json!({
            "requestID": "req-1",
            "ret": { "ret_code": 0, "ret_msg": "ok" },
            "data": [{
                "sandbox_id": "sb-frac",
                "host_id": "host-1",
                "error_reason": " \t ",
                "status": 1,
                "containers": [{
                    "container_id": "sb-frac",
                    "type": "sandbox",
                    "cpu": "250.5m",
                    "mem": "2Gi",
                    "cpu_milli": 250,
                    "memory_mib": 2048
                }]
            }]
        });

        let response: GetSandboxResponse =
            serde_json::from_value(payload).expect("response should deserialize");
        let detail = response
            .into_first_sandbox("cubebox")
            .expect("detail should exist");

        assert_eq!(detail.cpu_count, 0);
        assert_eq!(detail.error_reason, None);
        assert_eq!(detail.cpu_milli, 250);
        assert_eq!(detail.memory_mb, 2048);
    }

    #[test]
    fn get_sandbox_falls_back_to_raw_spec_strings() {
        // Older CubeMaster responses carry only the raw cpu/mem strings.
        let payload = serde_json::json!({
            "requestID": "req-1",
            "ret": { "ret_code": 0, "ret_msg": "ok" },
            "data": [{
                "sandbox_id": "sb-legacy",
                "host_id": "host-1",
                "status": 1,
                "containers": [{
                    "container_id": "sb-legacy",
                    "type": "sandbox",
                    "cpu": "500m",
                    "mem": "2Gi"
                }]
            }]
        });

        let response: GetSandboxResponse =
            serde_json::from_value(payload).expect("response should deserialize");
        let detail = response
            .into_first_sandbox("cubebox")
            .expect("detail should exist");

        assert_eq!(detail.cpu_milli, 500);
        assert_eq!(detail.error_reason, None);
        assert_eq!(detail.memory_mb, 2048);
    }

    #[tokio::test]
    async fn create_snapshot_forwards_traceparent_to_cubemaster() {
        use super::{CreateSnapshotRequest, CubeMasterClient};
        use opentelemetry::trace::{
            FutureExt, Span as _, TraceContextExt, Tracer, TracerProvider as _,
        };
        use opentelemetry::{global, Context};
        use opentelemetry_http::HeaderExtractor;
        use opentelemetry_sdk::propagation::TraceContextPropagator;
        use opentelemetry_sdk::trace::SdkTracerProvider;
        use std::time::Duration;
        use tokio::io::AsyncReadExt;
        use tokio::net::TcpListener;

        const INBOUND: &str = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01";

        global::set_text_map_propagator(TraceContextPropagator::new());
        let listener = TcpListener::bind("127.0.0.1:0")
            .await
            .expect("bind loopback");
        let addr = listener.local_addr().expect("local addr");
        let server = tokio::spawn(async move {
            let (mut sock, _) = listener.accept().await.expect("accept loopback");
            let mut head: Vec<u8> = Vec::new();
            let mut chunk = [0u8; 1024];
            while !head.windows(4).any(|w| w == b"\r\n\r\n") {
                match sock.read(&mut chunk).await {
                    Ok(0) | Err(_) => break,
                    Ok(n) => head.extend_from_slice(&chunk[..n]),
                }
            }
            String::from_utf8_lossy(&head).to_string()
        });

        // A local provider keeps the client span off the concurrently-replaced global one.
        let mut inbound = reqwest::header::HeaderMap::new();
        inbound.insert(
            "traceparent",
            reqwest::header::HeaderValue::from_static(INBOUND),
        );
        let parent = global::get_text_map_propagator(|p| p.extract(&HeaderExtractor(&inbound)));
        let provider = SdkTracerProvider::builder().build();
        let tracer = provider.tracer("cube-api-test");
        let span = tracer
            .span_builder("client")
            .start_with_context(&tracer, &parent);
        let expected = format!(
            "00-{}-{}-01",
            span.span_context().trace_id(),
            span.span_context().span_id()
        );

        let client = CubeMasterClient::new(format!("http://{addr}"), reqwest::Client::new());
        let snapshot_request = CreateSnapshotRequest {
            request_id: "req-1".to_string(),
            sandbox_id: "sb-1".to_string(),
            ttl_seconds: None,
            display_name: None,
            backend: None,
            mode: None,
        };
        let call = client.create_snapshot(&snapshot_request);
        let _ = tokio::time::timeout(
            Duration::from_secs(5),
            call.with_context(Context::current_with_span(span)),
        )
        .await
        .expect("create_snapshot call timed out");

        let head = tokio::time::timeout(Duration::from_secs(5), server)
            .await
            .expect("loopback server timed out")
            .expect("loopback server task failed");
        assert!(
            head.starts_with("POST /cube/snapshot"),
            "unexpected request line: {head}"
        );
        assert!(
            head.to_ascii_lowercase()
                .contains(&format!("traceparent: {expected}")),
            "create_snapshot must forward the client span as traceparent {expected}; captured request: {head}"
        );
    }

    #[tokio::test]
    async fn update_sandbox_forwards_traceparent_to_cubemaster() {
        use super::{CubeMasterClient, SandboxUpdateRequest};
        use opentelemetry::trace::{
            FutureExt, Span as _, TraceContextExt, Tracer, TracerProvider as _,
        };
        use opentelemetry::{global, Context};
        use opentelemetry_http::HeaderExtractor;
        use opentelemetry_sdk::propagation::TraceContextPropagator;
        use opentelemetry_sdk::trace::SdkTracerProvider;
        use std::time::Duration;
        use tokio::io::AsyncReadExt;
        use tokio::net::TcpListener;

        const INBOUND: &str = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01";

        global::set_text_map_propagator(TraceContextPropagator::new());
        let listener = TcpListener::bind("127.0.0.1:0")
            .await
            .expect("bind loopback");
        let addr = listener.local_addr().expect("local addr");
        let server = tokio::spawn(async move {
            let (mut sock, _) = listener.accept().await.expect("accept loopback");
            let mut head: Vec<u8> = Vec::new();
            let mut chunk = [0u8; 1024];
            while !head.windows(4).any(|w| w == b"\r\n\r\n") {
                match sock.read(&mut chunk).await {
                    Ok(0) | Err(_) => break,
                    Ok(n) => head.extend_from_slice(&chunk[..n]),
                }
            }
            String::from_utf8_lossy(&head).to_string()
        });

        let mut inbound = reqwest::header::HeaderMap::new();
        inbound.insert(
            "traceparent",
            reqwest::header::HeaderValue::from_static(INBOUND),
        );
        let parent = global::get_text_map_propagator(|p| p.extract(&HeaderExtractor(&inbound)));
        let provider = SdkTracerProvider::builder().build();
        let tracer = provider.tracer("cube-api-test");
        let span = tracer
            .span_builder("client")
            .start_with_context(&tracer, &parent);
        let expected = format!(
            "00-{}-{}-01",
            span.span_context().trace_id(),
            span.span_context().span_id()
        );

        let client = CubeMasterClient::new(format!("http://{addr}"), reqwest::Client::new());
        let update_request = SandboxUpdateRequest {
            request_id: "req-1".to_string(),
            sandbox_id: "sb-1".to_string(),
            instance_type: "cubebox".to_string(),
            action: "pause".to_string(),
            timeout: None,
            minimum_remaining: false,
            distribution_scope: None,
        };
        let call = client.update_sandbox(&update_request);
        let _ = tokio::time::timeout(
            Duration::from_secs(5),
            call.with_context(Context::current_with_span(span)),
        )
        .await
        .expect("update_sandbox call timed out");

        let head = tokio::time::timeout(Duration::from_secs(5), server)
            .await
            .expect("loopback server timed out")
            .expect("loopback server task failed");
        assert!(
            head.starts_with("POST /cube/sandbox/update"),
            "unexpected request line: {head}"
        );
        assert!(
            head.to_ascii_lowercase()
                .contains(&format!("traceparent: {expected}")),
            "update_sandbox must forward the client span as traceparent {expected}; captured request: {head}"
        );
    }

    #[tokio::test]
    async fn update_sandbox_sends_no_traceparent_without_an_active_span() {
        use super::{CubeMasterClient, SandboxUpdateRequest};
        use std::time::Duration;
        use tokio::io::AsyncReadExt;
        use tokio::net::TcpListener;

        let listener = TcpListener::bind("127.0.0.1:0")
            .await
            .expect("bind loopback");
        let addr = listener.local_addr().expect("local addr");
        let server = tokio::spawn(async move {
            let (mut sock, _) = listener.accept().await.expect("accept loopback");
            let mut head: Vec<u8> = Vec::new();
            let mut chunk = [0u8; 1024];
            while !head.windows(4).any(|w| w == b"\r\n\r\n") {
                match sock.read(&mut chunk).await {
                    Ok(0) | Err(_) => break,
                    Ok(n) => head.extend_from_slice(&chunk[..n]),
                }
            }
            String::from_utf8_lossy(&head).to_string()
        });

        let client = CubeMasterClient::new(format!("http://{addr}"), reqwest::Client::new());
        let update_request = SandboxUpdateRequest {
            request_id: "req-1".to_string(),
            sandbox_id: "sb-1".to_string(),
            instance_type: "cubebox".to_string(),
            action: "resume".to_string(),
            timeout: None,
            minimum_remaining: false,
            distribution_scope: None,
        };
        let _ = tokio::time::timeout(
            Duration::from_secs(5),
            client.update_sandbox(&update_request),
        )
        .await
        .expect("update_sandbox call timed out");

        let head = tokio::time::timeout(Duration::from_secs(5), server)
            .await
            .expect("loopback server timed out")
            .expect("loopback server task failed");
        assert!(
            !head.to_ascii_lowercase().contains("traceparent"),
            "no active span means no traceparent header; captured request: {head}"
        );
    }
}

// ─── Volume APIs ─────────────────────────────────────────────────────────────
//
// Wire types for /cube/volume* endpoints on CubeMaster.

/// Volume resource as returned by CubeMaster.
#[derive(Debug, Deserialize, Clone)]
pub struct CubeMasterVolume {
    #[serde(default, alias = "volumeID")]
    pub volume_id: String,
    #[serde(default)]
    pub name: String,
    /// Auth token used by volume-content service; present on create/get.
    #[serde(default)]
    pub token: String,
}

/// GET /cube/volume — request context.
#[derive(Debug)]
pub struct ListVolumesRequest {
    pub request_id: String,
}

/// GET /cube/volume — response.
#[allow(dead_code)]
#[derive(Debug, Deserialize)]
pub struct ListVolumesResponse {
    #[serde(rename = "RequestID", alias = "requestID", default)]
    pub request_id: String,
    pub ret: RetCode,
    #[serde(default, alias = "data", alias = "volumes")]
    pub items: Vec<CubeMasterVolume>,
}

/// POST /cube/volume — request body.
#[derive(Debug, Serialize)]
pub struct CreateVolumeRequest {
    pub request_id: String,
    pub name: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub driver: Option<String>,
    /// Opaque caller input for the Controller Create hook.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub private_data: Option<String>,
}

/// POST /cube/volume — response.
#[allow(dead_code)]
#[derive(Debug, Deserialize)]
pub struct CreateVolumeResponse {
    #[serde(rename = "RequestID", alias = "requestID", default)]
    pub request_id: String,
    pub ret: RetCode,
    pub volume: CubeMasterVolume,
}

/// GET /cube/volume/{volume_id} — response.
#[allow(dead_code)]
#[derive(Debug, Deserialize)]
pub struct GetVolumeResponse {
    #[serde(rename = "RequestID", alias = "requestID", default)]
    pub request_id: String,
    pub ret: RetCode,
    pub volume: CubeMasterVolumeDetails,
}

#[derive(Debug, Deserialize)]
pub struct CubeMasterVolumeDetails {
    #[serde(flatten)]
    pub volume: CubeMasterVolume,
    pub in_flight_creates: Option<i64>,
    pub deleting: Option<bool>,
}

/// POST /cube/volume/{volume_id}/content-url — response.
#[derive(Debug, Deserialize)]
pub struct VolumeContentUrlResponse {
    pub ret: RetCode,
    #[serde(default)]
    pub urls: HashMap<String, String>,
    #[serde(default)]
    pub prefix: String,
    #[serde(default)]
    pub expires_at: i64,
}

/// DELETE /cube/volume/{volume_id} — response.
#[allow(dead_code)]
#[derive(Debug, Deserialize)]
pub struct DeleteVolumeResponse {
    #[serde(rename = "RequestID", alias = "requestID", default)]
    pub request_id: String,
    pub ret: RetCode,
}

// ─── plugin_volume VolumeSource extension ──────────────────────────────────
//
// Used when building RunCubeSandboxRequest.volumes[] from a sandbox create
// request that carries volume_mounts.  Cubelet routes volumes whose
// VolumeSource has a non-nil plugin_volume field to the VolumePlugin framework.

/// Mirrors cubelet.services.volumeplugin.v1.PluginVolumeSource.
#[derive(Debug, Serialize, Clone)]
pub struct PluginVolumeSource {
    /// Driver name — must match a registered VolumePlugin on the Cubelet node.
    pub driver: String,
}

/// Extended VolumeSource that includes plugin_volume alongside the existing
/// empty_dir field.  Replaces the narrower VolumeSource used in sandbox create.
#[derive(Debug, Serialize, Clone)]
pub struct VolumeSourceExt {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub empty_dir: Option<EmptyDir>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub plugin_volume: Option<PluginVolumeSource>,
}

/// VolumeSpec extended with the new VolumeSourceExt.
#[derive(Debug, Serialize, Clone)]
pub struct VolumeSpecExt {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub volume_source: Option<VolumeSourceExt>,
}
