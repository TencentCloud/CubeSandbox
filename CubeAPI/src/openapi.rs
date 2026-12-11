// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use std::{fs, path::Path};

use utoipa::{
    openapi::security::{ApiKey, ApiKeyValue, HttpAuthScheme, HttpBuilder, SecurityScheme},
    Modify, OpenApi,
};

use crate::{
    handlers,
    models::{
        ApiError, AttachVolumeRequest, BlockIoQosConfig, ConnectSandbox, ConnectSandboxV2,
        CreateSnapshotRequest, CreateTemplateRequest, ForkError, ForkRequest, ForkResult,
        NetworkQosConfig, NewSandbox, NewSandboxV2, NewVolume, NewVolumeV2, QosConfig,
        RebuildTemplateRequest, RefreshRequest, ResumedSandbox, RollbackRequest, RollbackResponse,
        Sandbox, SandboxDetail, SandboxLogEntry, SandboxLogs, SandboxLogsV2Response, SandboxState,
        SandboxVolumeMount, SetTemplateAliasRequest, SetTimeoutRequest, SnapshotInfo,
        SnapshotListItem, TemplateAliasLookupResponse, TemplateBuildJob, TemplateBuildStatus,
        TemplateCompatAdoptResponseView, TemplateCompatMatrixView, TemplateCompatRowView,
        TemplateCompatSummaryView, TemplateDetail, TemplateLifecycle, TemplateLifecycleExec,
        TemplateLifecycleHook, TemplateNodeCompatView, TemplateSummary,
        UpdateSandboxNetworkRequest, Volume, VolumeAndToken, VolumeContentRequest,
        VolumeContentUrls, VolumeDetails,
    },
};

struct SecurityAddon;

impl Modify for SecurityAddon {
    fn modify(&self, openapi: &mut utoipa::openapi::OpenApi) {
        let components = openapi.components.get_or_insert_with(Default::default);
        components.add_security_scheme(
            "bearerAuth",
            SecurityScheme::Http(
                HttpBuilder::new()
                    .scheme(HttpAuthScheme::Bearer)
                    .bearer_format("JWT")
                    .build(),
            ),
        );
        components.add_security_scheme(
            "apiKeyAuth",
            SecurityScheme::ApiKey(ApiKey::Header(ApiKeyValue::new("X-API-Key"))),
        );
    }
}

#[derive(OpenApi)]
#[openapi(
    info(
        title = "CubeAPI",
        version = "0.1.0",
        description = "E2B-compatible sandbox API server."
    ),
    servers((
        url = "/cubeapi/v1",
        description = "CubeAPI SDK/dashboard surface (source of truth generated via `cube-api --export-openapi`)"
    )),
    paths(
        handlers::health::health,
        handlers::templates::list_templates,
        handlers::templates::get_template,
        handlers::templates::get_template_replica_storage,
        handlers::templates::get_template_by_alias,
        handlers::templates::create_template,
        handlers::templates::rebuild_template,
        handlers::templates::update_template,
        handlers::templates::set_template_alias,
        handlers::templates::delete_template,
        handlers::templates::start_template_build,
        handlers::templates::get_template_build_status,
        handlers::templates::get_template_build_logs,
        handlers::templates::template_compat,
        handlers::templates::adopt_template_compat_baseline,
        handlers::sandboxes::list_sandboxes,
        handlers::sandboxes::create_sandbox,
        handlers::sandboxes::create_sandbox_v2,
        handlers::sandboxes::list_sandboxes_v2,
        handlers::sandboxes::get_sandbox,
        handlers::sandboxes::get_sandbox_exposed_port,
        handlers::sandboxes::kill_sandbox,
        handlers::sandboxes::pause_sandbox,
        handlers::sandboxes::resume_sandbox,
        handlers::sandboxes::connect_sandbox,
        handlers::sandboxes::connect_sandbox_v2,
        handlers::sandboxes::get_sandbox_logs,
        handlers::sandboxes::get_sandbox_logs_v2,
        handlers::sandboxes::attach_sandbox_volume,
        handlers::sandboxes::set_sandbox_timeout,
        handlers::sandboxes::update_sandbox_network,
        handlers::sandboxes::refresh_sandbox,
        handlers::sandboxes::fork_sandbox,
        handlers::snapshots::create_snapshot,
        handlers::snapshots::list_snapshots,
        handlers::snapshots::rollback_sandbox,
        handlers::volumes::list_volumes,
        handlers::volumes::create_volume,
        handlers::volumes::create_volume_v2,
        handlers::volumes::get_volume,
        handlers::volumes::volume_content_url,
        handlers::volumes::delete_volume
    ),
    components(schemas(
        ApiError,
        handlers::health::HealthResponse,
        // Web type generation needs these dashboard models without CubeAPI routes.
        crate::models::ClusterOverview,
        crate::models::NodeView,
        crate::models::ComponentVersionView,
        crate::models::VersionMatrixView,
        TemplateSummary,
        TemplateDetail,
        crate::models::TemplateReplicaStorage,
        crate::models::ReplicaStorage,
        crate::models::ReplicaStorageSizes,
        crate::models::ReplicaStorageError,
        TemplateAliasLookupResponse,
        TemplateBuildJob,
        TemplateBuildStatus,
        CreateTemplateRequest,
        TemplateLifecycle,
        TemplateLifecycleHook,
        TemplateLifecycleExec,
        QosConfig,
        NetworkQosConfig,
        BlockIoQosConfig,
        RebuildTemplateRequest,
        SetTemplateAliasRequest,
        TemplateCompatSummaryView,
        TemplateNodeCompatView,
        TemplateCompatRowView,
        TemplateCompatMatrixView,
        TemplateCompatAdoptResponseView,
        SandboxState,
        SandboxVolumeMount,
        crate::models::ListedSandbox,
        SandboxDetail,
        Sandbox,
        NewSandbox,
        NewSandboxV2,
        ConnectSandbox,
        ConnectSandboxV2,
        ResumedSandbox,
        AttachVolumeRequest,
        SetTimeoutRequest,
        UpdateSandboxNetworkRequest,
        RefreshRequest,
        SandboxLogEntry,
        SandboxLogs,
        SandboxLogsV2Response,
        ForkRequest,
        ForkError,
        ForkResult,
        CreateSnapshotRequest,
        SnapshotInfo,
        SnapshotListItem,
        RollbackRequest,
        RollbackResponse,
        NewVolume,
        NewVolumeV2,
        Volume,
        VolumeAndToken,
        VolumeContentRequest,
        VolumeContentUrls,
        VolumeDetails
    )),
    modifiers(&SecurityAddon),
    tags(
        (name = "health", description = "Health and liveness"),
        (name = "templates", description = "Template catalog"),
        (name = "sandboxes", description = "Sandbox lifecycle and logs"),
        (name = "snapshots", description = "Sandbox snapshots"),
        (name = "volumes", description = "Persistent volumes")
    )
)]
struct ApiDoc;

pub fn build_openapi() -> utoipa::openapi::OpenApi {
    ApiDoc::openapi()
}

pub fn export_to_file(path: impl AsRef<Path>) -> anyhow::Result<()> {
    let path = path.as_ref();
    let yaml = build_openapi().to_yaml()?;
    if let Some(parent) = path.parent() {
        fs::create_dir_all(parent)?;
    }
    fs::write(
        path,
        format!(
            "# Copyright (c) 2026 Tencent Inc.\n# SPDX-License-Identifier: Apache-2.0\n#\n\n{yaml}"
        ),
    )?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn replica_storage_matches_checked_in_contract() {
        let generated = serde_json::to_value(build_openapi()).unwrap();
        let checked: serde_json::Value =
            serde_norway::from_str(include_str!("../../openapi.yml")).unwrap();
        let path = "/templates/{templateID}/replicas/storage";
        assert_eq!(generated["paths"][path], checked["paths"][path]);
        assert!(generated["paths"][path]["get"].is_object());
        for name in [
            "TemplateReplicaStorage",
            "ReplicaStorage",
            "ReplicaStorageSizes",
            "ReplicaStorageError",
        ] {
            assert_eq!(
                generated["components"]["schemas"][name],
                checked["components"]["schemas"][name]
            );
            assert!(generated["components"]["schemas"][name].is_object());
        }
        let sizes = &generated["components"]["schemas"]["ReplicaStorageSizes"]["properties"];
        for name in [
            "rootfsLogicalSizeBytes",
            "rootfsAllocatedSizeBytes",
            "memoryAllocatedSizeBytes",
            "metadataAllocatedSizeBytes",
            "totalAllocatedSizeBytes",
        ] {
            assert_eq!(sizes[name]["type"], serde_json::json!(["integer", "null"]));
        }
    }

    #[test]
    fn runtime_ca_option_matches_checked_in_contract() {
        let generated = serde_json::to_value(build_openapi()).expect("serialize OpenAPI document");
        let checked_in: serde_json::Value =
            serde_norway::from_str(include_str!("../../openapi.yml"))
                .expect("parse checked-in spec");
        let pointer = "/components/schemas/CreateTemplateRequest/properties/with_cube_ca_env";
        let option = generated
            .pointer(pointer)
            .expect("runtime CA option schema");
        assert_eq!(option["type"], serde_json::json!(["boolean", "null"]));
        assert_eq!(checked_in.pointer(pointer), Some(option));
        let removed = "/components/schemas/CreateTemplateRequest/properties/cube_ca_env_vars";
        assert!(generated.pointer(removed).is_none());
        assert!(checked_in.pointer(removed).is_none());
    }

    #[test]
    fn network_rules_schema_documents_native_and_e2b_shapes() {
        let document = serde_json::to_value(build_openapi()).expect("serialize OpenAPI document");
        let rules =
            &document["components"]["schemas"]["SandboxNetworkConfig"]["properties"]["rules"];
        assert!(
            rules.to_string().contains("SandboxNetworkRulesInput"),
            "network.rules should reference its compatibility input schema"
        );

        let input = &document["components"]["schemas"]["SandboxNetworkRulesInput"];
        let one_of = input["oneOf"]
            .as_array()
            .expect("network rules input should use oneOf");

        assert!(one_of.iter().any(|schema| schema["type"] == "array"));
        assert!(one_of.iter().any(|schema| {
            schema["type"] == "object" && schema["additionalProperties"]["type"] == "array"
        }));
    }

    #[test]
    fn sandbox_models_require_nullable_paused_retention_fields() {
        let generated = serde_json::to_value(build_openapi()).expect("serialize OpenAPI document");
        let checked_in: serde_json::Value =
            serde_norway::from_str(include_str!("../../openapi.yml"))
                .expect("parse checked-in spec");

        for schema_name in ["ListedSandbox", "SandboxDetail"] {
            for (label, doc) in [("generated", &generated), ("checked-in", &checked_in)] {
                let schema = &doc["components"]["schemas"][schema_name];
                let required: Vec<&str> = schema["required"]
                    .as_array()
                    .expect("schema must list required fields")
                    .iter()
                    .filter_map(|v| v.as_str())
                    .collect();
                assert!(
                    required.contains(&"pausedRetentionSeconds"),
                    "{label} {schema_name} missing required pausedRetentionSeconds: {required:?}"
                );
                assert!(
                    required.contains(&"expiresAt"),
                    "{label} {schema_name} missing required expiresAt: {required:?}"
                );
                assert_eq!(
                    schema["properties"]["pausedRetentionSeconds"]["type"],
                    serde_json::json!(["integer", "null"]),
                    "{label} {schema_name}.pausedRetentionSeconds must be nullable integer"
                );
                assert_eq!(
                    schema["properties"]["expiresAt"]["type"],
                    serde_json::json!(["string", "null"]),
                    "{label} {schema_name}.expiresAt must be nullable date-time string"
                );
                assert_eq!(
                    schema["properties"]["expiresAt"]["format"], "date-time",
                    "{label} {schema_name}.expiresAt must carry date-time format"
                );
            }
        }
    }

    #[test]
    fn new_sandbox_documents_e2b_cpu_count_and_memory_mb() {
        let generated = serde_json::to_value(build_openapi()).expect("serialize OpenAPI document");
        let checked_in: serde_json::Value =
            serde_norway::from_str(include_str!("../../openapi.yml"))
                .expect("parse checked-in spec");

        for (label, doc) in [("generated", &generated), ("checked-in", &checked_in)] {
            let props = &doc["components"]["schemas"]["NewSandbox"]["properties"];
            for field in ["cpuCount", "memoryMB"] {
                assert_eq!(
                    props[field]["type"],
                    serde_json::json!(["integer", "null"]),
                    "{label} NewSandbox.{field} must be nullable integer"
                );
                assert_eq!(
                    props[field]["format"], "int32",
                    "{label} NewSandbox.{field} must carry int32 format"
                );
                assert_eq!(
                    props[field]["minimum"], 1,
                    "{label} NewSandbox.{field} must carry minimum = 1"
                );
            }
        }
    }

    #[test]
    fn sandbox_logs_v2_documents_legacy_and_composite_cursor_params() {
        let document = serde_json::to_value(build_openapi()).expect("serialize OpenAPI document");
        let params = document["paths"]["/v2/sandboxes/{sandboxID}/logs"]["get"]["parameters"]
            .as_array()
            .expect("v2 logs should document its query parameters");
        let names: Vec<&str> = params.iter().filter_map(|p| p["name"].as_str()).collect();

        for expected in ["cursor", "cursorSeq", "limit", "tail", "direction"] {
            assert!(
                names.contains(&expected),
                "missing `{expected}` in {names:?}"
            );
        }
    }

    #[test]
    fn list_sandboxes_v2_documents_e2b_filter_and_order_params() {
        let generated = serde_json::to_value(build_openapi()).expect("serialize OpenAPI document");
        let checked_in: serde_json::Value =
            serde_norway::from_str(include_str!("../../openapi.yml"))
                .expect("parse checked-in spec");

        for (label, doc) in [("generated", &generated), ("checked-in", &checked_in)] {
            let params = doc["paths"]["/v2/sandboxes"]["get"]["parameters"]
                .as_array()
                .expect("v2 sandboxes list should document query parameters");
            let names: Vec<&str> = params.iter().filter_map(|p| p["name"].as_str()).collect();
            for expected in [
                "metadata",
                "state",
                "order",
                "startedAfter",
                "template",
                "nextToken",
                "limit",
            ] {
                assert!(
                    names.contains(&expected),
                    "{label} GET /v2/sandboxes missing `{expected}` in {names:?}"
                );
            }
        }
    }
}
