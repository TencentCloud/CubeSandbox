// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//
// VolumeService — thin adapter between the CubeAPI handler layer and the
// CubeMaster /cube/volume* endpoints.  Each method maps 1:1 to one
// CubeMaster call; all error translation lives here so handlers stay clean.

use uuid::Uuid;

use crate::{
    cubemaster::{CreateVolumeRequest, CubeMasterClient, CubeMasterError, ListVolumesRequest},
    error::{AppError, AppResult},
    models::{Volume, VolumeAndToken, VolumeContentCredentials, VolumeDetails},
};

fn new_request_id() -> String {
    Uuid::new_v4().to_string()
}

fn cm_err_to_app(e: CubeMasterError) -> AppError {
    // Map CubeMaster's standard error codes to HTTP semantics:
    //   NotFound (130404) → 404, Conflict (130409) → 409,
    //   MasterParamsError (130400) → 400; everything else → 500.
    match &e {
        CubeMasterError::Api { ret_code, .. } if *ret_code == 404 || *ret_code == 130404 => {
            AppError::NotFound(e.to_string())
        }
        CubeMasterError::Api { ret_code, .. } if *ret_code == 409 || *ret_code == 130409 => {
            AppError::Conflict(e.to_string())
        }
        CubeMasterError::Api { ret_code, .. } if *ret_code == 400 || *ret_code == 130400 => {
            AppError::BadRequest(e.to_string())
        }
        CubeMasterError::Api { ret_code, .. } if *ret_code == 501 => {
            AppError::NotImplemented(e.to_string())
        }
        CubeMasterError::Api { ret_code, .. } if *ret_code == 503 => AppError::ServiceUnavailable {
            message: e.to_string(),
            retry_after: 1,
        },
        _ => AppError::Internal(anyhow::anyhow!("{e}")),
    }
}

/// Business-logic facade for volume management.
#[derive(Clone)]
pub struct VolumeService {
    cubemaster: CubeMasterClient,
}

impl VolumeService {
    pub fn new(cubemaster: CubeMasterClient) -> Self {
        Self { cubemaster }
    }

    // ── GET /volumes ──────────────────────────────────────────────────────

    /// List all volumes. Returns a flat list without auth tokens
    /// (tokens are only surfaced on create / get-single).
    pub async fn list(&self) -> AppResult<Vec<Volume>> {
        let req = ListVolumesRequest {
            request_id: new_request_id(),
        };

        let resp = self
            .cubemaster
            .list_volumes(&req)
            .await
            .map_err(cm_err_to_app)?;

        resp.ret.into_result().map_err(cm_err_to_app)?;

        Ok(resp
            .items
            .into_iter()
            .map(|v| Volume {
                volume_id: v.volume_id,
                name: v.name,
            })
            .collect())
    }

    // ── POST /volumes ─────────────────────────────────────────────────────

    /// Create a new volume. The legacy token field is retained for response compatibility;
    /// direct content access obtains a separate short-lived token on demand.
    pub async fn create(&self, name: String, driver: Option<String>) -> AppResult<VolumeAndToken> {
        self.create_with_private_data(name, driver, None).await
    }

    /// Create with opaque plugin input supplied by the versioned API.
    pub async fn create_with_private_data(
        &self,
        name: String,
        driver: Option<String>,
        private_data: Option<String>,
    ) -> AppResult<VolumeAndToken> {
        let req = CreateVolumeRequest {
            request_id: new_request_id(),
            name,
            driver,
            private_data,
        };

        let resp = self
            .cubemaster
            .create_volume(&req)
            .await
            .map_err(cm_err_to_app)?;

        resp.ret.into_result().map_err(cm_err_to_app)?;

        Ok(VolumeAndToken {
            volume_id: resp.volume.volume_id,
            name: resp.volume.name,
            token: resp.volume.token,
        })
    }

    // ── GET /volumes/{volumeID} ───────────────────────────────────────────

    /// Fetch a single volume by ID, including its auth token.
    pub async fn get(&self, volume_id: &str) -> AppResult<VolumeDetails> {
        let resp = self
            .cubemaster
            .get_volume(volume_id)
            .await
            .map_err(cm_err_to_app)?;

        resp.ret.into_result().map_err(cm_err_to_app)?;

        let details = resp.volume;
        Ok(VolumeDetails {
            volume_id: details.volume.volume_id,
            name: details.volume.name,
            token: details.volume.token,
            in_flight_creates: details.in_flight_creates,
            deleting: details.deleting,
        })
    }

    // ── POST /volumes/{volumeID}/content-token ───────────────────────────

    /// Issue fresh direct-storage credentials through the selected driver.
    pub async fn issue_content_credentials(
        &self,
        volume_id: &str,
    ) -> AppResult<VolumeContentCredentials> {
        let response = self
            .cubemaster
            .issue_volume_content_credentials(volume_id)
            .await
            .map_err(cm_err_to_app)?;
        response.ret.into_result().map_err(cm_err_to_app)?;
        Ok(VolumeContentCredentials {
            provider: response.provider,
            endpoint: response.endpoint,
            bucket: response.bucket,
            region: response.region,
            prefix: response.prefix,
            addressing_style: if response.addressing_style.is_empty() {
                "auto".to_string()
            } else {
                response.addressing_style
            },
            access_key_id: response.access_key_id,
            secret_access_key: response.secret_access_key,
            session_token: response.session_token,
            expires_at: response.expires_at,
        })
    }

    // ── DELETE /volumes/{volumeID} ────────────────────────────────────────

    /// Delete a volume. Returns `Ok(())` on success; maps 404 → `AppError::NotFound`.
    pub async fn delete(&self, volume_id: &str) -> AppResult<()> {
        let resp = self
            .cubemaster
            .delete_volume(volume_id)
            .await
            .map_err(cm_err_to_app)?;

        resp.ret.into_result().map_err(cm_err_to_app)?;
        Ok(())
    }
}
