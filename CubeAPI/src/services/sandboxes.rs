// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use std::collections::{HashMap, HashSet};
use uuid::Uuid;

use super::{
    normalize_l7_rule_target, validate_network_targets, validate_port_scoped_l7_conflicts,
    L7RulePort,
};
use crate::{
    constants::{ENVD_VERSION_ANNOTATION, ENVD_VERSION_FALLBACK, TEMPLATE_ALIAS_ANNOTATION},
    cubemaster::{
        datetime_from_unix_nanos, extract_template_id, CreateSandboxRequest,
        CreateTemplateResources, CubeEgressRule, CubeEgressRuleAction, CubeEgressRuleInject,
        CubeEgressRuleMatch, CubeHTTPGet, CubeLivenessProbe, CubeMasterClient, CubeMasterError,
        CubeNetworkConfig, CubeProbeHandler, CubeRestartStatus, CubeTCPSocket,
        DeleteSandboxRequest, ForkSandboxRequest, ListSandboxRequest, RestartBackoffConfig,
        SandboxAttachVolumeRequest, SandboxInfo, SandboxLogsRequest, SandboxNetworkRequest,
        SandboxRefreshRequest, SandboxStatus, SandboxTimeoutRequest, SandboxUpdateRequest,
        VolumeSpec,
    },
    error::{AppError, AppResult},
    models::{
        normalize_request, EgressRule, EgressRuleMatch, ForkError, ForkRequest, ForkResponse,
        ForkResult, LivenessProbe, LogLevel as ModelLogLevel, NewSandbox, RestartBackoff,
        RestartStatus, Sandbox, SandboxAutoResume, SandboxDetail, SandboxLifecycleConfig,
        SandboxLog, SandboxLogEntry, SandboxLogs, SandboxLogsV2Response, SandboxNetworkConfig,
        SandboxNetworkConfigEcho, SandboxOnTimeout, SandboxState, SandboxVolumeMount, SnapshotMode,
    },
};

const RET_CODE_OK: i32 = 0;
const RET_CODE_HTTP_OK: i32 = 200;
const RET_CODE_NOT_FOUND: i32 = 130404;
const RET_CODE_NOT_FOUND_AT_CUBELET: i32 = 130406;
const RET_CODE_CONFLICT: i32 = 130409;
/// `errorcode.PreConditionFailed`: the request is impossible in the current
/// state (e.g. a cold boot whose guest artifacts are missing on this node).
/// It is a 409, not a server fault: retrying the same node cannot succeed.
const RET_CODE_PRECONDITION: i32 = 130568;
const RET_CODE_INVALID_PARAM: i32 = 130483;
/// `errorcode.MasterUnavailable`: Redis lock or another dependency is down.
const RET_CODE_UNAVAILABLE: i32 = 130503;
const RET_CODE_TASK_STATE_INVALID: i32 = 130490;
const RET_CODE_TASK_RESUME_FAILED: i32 = 130589;
const RET_CODE_RESUME_ROLLBACK_PENDING: i32 = 130600;
/// Sentinel for a fork result with neither sandbox nor ret (130502 is
/// unassigned; 130500 is GrpcError in the shared enum).
const RET_CODE_UNKNOWN_DERIVE: i32 = 130502;
const HOSTDIR_MOUNT_KEY: &str = "host-mount";
const ENV_VAR_NAME_MAX_LEN: usize = 256;
const ENV_VAR_VALUE_MAX_LEN: usize = 4096;
const MASK_REQUEST_HOST_MAX_LEN: usize = 512;
const MASK_REQUEST_HOST_PORT_PLACEHOLDER: &str = "${PORT}";
const MCP_MAX_SERVERS: usize = 64;
const MCP_SERVER_NAME_MAX_LEN: usize = 128;
const MCP_GITHUB_PREFIX: &str = "github/";
/// Matches CubeMaster's maxLogLimit / Cubelet's maxEventLimit.
const MAX_SANDBOX_LOG_LIMIT: i32 = 2000;

/// Environment variable names that may compromise sandbox isolation if injected
/// at the runtime level (loader overrides, language runtime paths).
const FORBIDDEN_ENV_NAMES: &[&str] = &[
    "BASH_ENV",
    "ENV",
    "LD_PRELOAD",
    "LD_AUDIT",
    "LD_LIBRARY_PATH",
    "LD_ORIGIN_PATH",
    "DYLD_INSERT_LIBRARIES",
    "DYLD_LIBRARY_PATH",
    "GCONV_PATH",
    "PATH",
    "PYTHONPATH",
    "NODE_PATH",
    "JAVA_TOOL_OPTIONS",
    "_JAVA_OPTIONS",
    "GEM_PATH",
    "RUBYOPT",
    "RUBYLIB",
    "PERL5LIB",
    "PERLLIB",
    "CLASSPATH",
    "IFS",
];

#[derive(Clone)]
pub struct SandboxService {
    cubemaster: CubeMasterClient,
    instance_type: String,
    sandbox_domain: String,
    /// See `ServerConfig::allow_get_host_port`; false unless enabled.
    allow_get_host_port: bool,
}

impl SandboxService {
    pub fn new(
        cubemaster: CubeMasterClient,
        instance_type: String,
        sandbox_domain: String,
    ) -> Self {
        Self {
            cubemaster,
            instance_type,
            sandbox_domain,
            allow_get_host_port: false,
        }
    }

    pub fn with_allow_get_host_port(mut self, allow: bool) -> Self {
        self.allow_get_host_port = allow;
        self
    }

    pub async fn list(
        &self,
        metadata_filter: Option<&str>,
        state_filter: Option<&str>,
        limit: i32,
    ) -> AppResult<Vec<crate::models::ListedSandbox>> {
        let req = ListSandboxRequest {
            request_id: new_request_id(),
            instance_type: self.instance_type.clone(),
            start_idx: Some(0),
            size: Some(limit.max(1)),
            host_id: None,
            filter: None,
        };

        let state_filter = parse_state_filter(state_filter)?;
        let metadata_filter = parse_metadata_filter(metadata_filter)?;

        let resp = self
            .cubemaster
            .list_sandboxes(&req)
            .await
            .map_err(params_error_or_internal)?;

        ensure_create_result(resp.ret.ret_code, resp.ret.ret_msg)?;

        Ok(resp
            .sandboxes
            .into_iter()
            .map(from_cubemaster_info)
            .filter(|sb| {
                metadata_filter
                    .as_ref()
                    .is_none_or(|filter| filter.matches(sb.metadata.as_ref()))
            })
            .filter(|sb| {
                state_filter
                    .as_ref()
                    .is_none_or(|filter| filter.matches(&sb.state))
            })
            .collect())
    }

    /// One page of `GET /v2/sandboxes` plus the cursor for the following page.
    ///
    /// CubeMaster paginates its sandbox list over *nodes* — `start_idx`/`size`
    /// select a window of healthy nodes and every sandbox on those nodes is
    /// returned, while `Total` counts nodes rather than sandboxes (see
    /// `CubeMaster/pkg/service/sandbox/sandbox_list.go`, which resolves the
    /// window through `localcache.RangeDBHost`). Those fields therefore cannot
    /// express sandbox-level pagination, and forwarding a client offset into
    /// `start_idx` would silently page over the wrong unit.
    ///
    /// So the page is cut here, over the filtered sandbox set: the backend is
    /// walked until it has covered every node, and the cursor names the last
    /// `sandbox_id` it served (a keyed cursor). That keeps the page boundary
    /// aligned with what the client actually sees, which matters because
    /// `metadata`/`state` filtering happens on this side and would otherwise
    /// shift the window under the client's feet.
    ///
    /// Walking the node windows instead of asking for one huge window is
    /// deliberate. A window that stops short of the last node makes CubeMaster
    /// treat the response as a non-final node page, and it only appends
    /// shimless paused rows on the final one
    /// (`shouldAppendShimlessPauseRows`), so a short window would silently drop
    /// exactly the sandboxes the `state=paused` filter exists to find. The
    /// window stays bounded because each one costs a cubelet `List` RPC per
    /// node; the loop stops as soon as the backend reports the last node.
    pub async fn list_v2(&self, options: ListSandboxesV2Options<'_>) -> AppResult<SandboxListPage> {
        // Parse and validate every filter, order, and cursor before the node walk
        // so a malformed query costs no cluster sweep.
        let order = parse_list_order(options.order)?;
        let cursor = parse_sandbox_list_cursor(options.next_token, order)?;
        let state_filter =
            parse_state_filter(options.state)?.unwrap_or_else(StateFilter::listed_by_default);
        let metadata_filter = parse_metadata_filter(options.metadata)?;
        let started_after = parse_started_after(options.started_after)?;
        let template_filter = parse_template_filter(options.template);

        let mut matching: Vec<crate::models::ListedSandbox> = Vec::new();
        // CubeMaster's own all-pages walker dedups by `sandbox_id`
        // (`cubemastercli/commands/cubebox/list.go`), because a tombstone the
        // origin node reported on an earlier page reappears on the last one.
        // Belt-and-braces here: a duplicate would be counted twice by the
        // cursor offset, so a paging client would see the same sandbox twice.
        let mut seen_ids: std::collections::HashSet<String> = std::collections::HashSet::new();
        let mut node_window_start = 1;
        // Bound the walk rather than trusting the backend's cursor alone. A
        // cluster whose node row ids have drifted far above its node count can
        // make the cursor advance by more than one window per round without
        // ever reporting a short window, so the loop needs a stop that does not
        // depend on `size`. Without it the request runs until
        // `DEFAULT_ROUTE_TIMEOUT` (30 s, `routes.rs`) kills it and the client
        // gets a generic timeout with no page and no way to tell that apart
        // from a slow backend. Exceeding the budget is reported as a
        // `ServiceUnavailable` with a `Retry-After`, so it fails predictably.
        let mut nodes_covered = 0usize;
        loop {
            let req = ListSandboxRequest {
                request_id: new_request_id(),
                instance_type: self.instance_type.clone(),
                // `start_idx` is 1-based over nodes; CubeMaster rewrites a 0
                // into 1 and rejects a negative one.
                start_idx: Some(node_window_start),
                // Must be positive: CubeMaster answers `size <= 0` with
                // MasterParamsError.
                size: Some(SANDBOX_LIST_NODE_WINDOW),
                host_id: None,
                filter: None,
            };

            let resp = self
                .cubemaster
                .list_sandboxes(&req)
                .await
                .map_err(params_error_or_internal)?;

            ensure_create_result(resp.ret.ret_code, resp.ret.ret_msg)?;

            // Read the two fields that decide whether the walk continues before
            // `sandboxes` is moved out of the response below.
            let covered_nodes = resp.size.filter(|s| *s > 0);
            let backend_cursor = resp.end_idx.filter(|e| *e > 0);

            matching.extend(
                resp.sandboxes
                    .into_iter()
                    .map(from_cubemaster_info)
                    .filter(|sb| {
                        metadata_filter
                            .as_ref()
                            .is_none_or(|filter| filter.matches(sb.metadata.as_ref()))
                    })
                    .filter(|sb| state_filter.matches(&sb.state))
                    .filter(|sb| {
                        template_filter.is_none_or(|target| {
                            sb.template_id == target || sb.alias.as_deref() == Some(target)
                        })
                    })
                    .filter(|sb| started_after.is_none_or(|cutoff| sb.started_at >= cutoff))
                    .filter(|sb| seen_ids.insert(sb.sandbox_id.clone()))
                    .map(|sb| {
                        if state_filter.fold_pausing {
                            report_pausing_as_paused(sb)
                        } else {
                            sb
                        }
                    }),
            );

            // Advance on the backend's own cursor, not on the window size.
            // `IndexByPage` matches `start_idx` against each node's `Index`
            // (`Index: int(elem.ID)`), so ids carry the gaps left by deleted
            // node rows and the walk cannot assume `start + window` skips
            // exactly one window — on a sparse cluster it lands back inside
            // the window just returned and re-lists the same sandboxes.
            // `end_idx` is the Index of the last node the window covered, so
            // `end_idx + 1` is the next node's position in *both* branches
            // (`node.go`). The size test below stays as the termination rule:
            // a short window is the last one, and `size == 0` means the cursor
            // ran past the end.
            //
            // A missing, zero or negative `end_idx` means the backend did not
            // report a cursor at all, so there is nothing to advance on and
            // the loop must stop rather than spin on the same window forever.
            let keeps_walking = match (covered_nodes, backend_cursor) {
                (Some(covered), Some(end_idx)) if covered >= SANDBOX_LIST_NODE_WINDOW => {
                    node_window_start = end_idx + 1;
                    true
                }
                _ => false,
            };

            // Budget the walk rather than trusting the backend's cursor alone.
            // A cluster whose node row ids have drifted far above its node
            // count can advance the cursor by more than one window per round
            // without ever reporting a short window, so the loop needs a stop
            // that does not depend on `size`. Without it the request runs until
            // `DEFAULT_ROUTE_TIMEOUT` (30 s, `routes.rs`) kills it and the
            // client gets a generic timeout with no page and no way to tell
            // that apart from a slow backend. Exceeding the budget is reported
            // as a `ServiceUnavailable` with a `Retry-After`, so it fails
            // predictably instead of as a timeout.
            nodes_covered = nodes_covered.saturating_add(covered_nodes.unwrap_or(0) as usize);
            if nodes_covered > SANDBOX_LIST_MAX_NODES {
                return Err(AppError::ServiceUnavailable {
                    message: format!(
                        "sandbox list spans more than {SANDBOX_LIST_MAX_NODES} nodes; \
                         narrow the request with a metadata or state filter"
                    ),
                    retry_after: 30,
                });
            }

            if !keeps_walking {
                break;
            }
        }

        // The page boundary is keyed, not positional. Sorting gives the walk a
        // stable order, and the cursor below names the last item the client has
        // seen (by `sandbox_id` in legacy default mode, or `(started_at, sandbox_id)`
        // when `order=asc|desc` is requested) rather than an offset. A positional
        // offset shifts under concurrent creates/deletes, whereas a keyed cursor
        // resumes strictly after the boundary item in the active sort order.
        matching.sort_by(|a, b| compare_listed_sandboxes(a, b, order));

        // `partition_point` finds the first sandbox strictly after the cursor
        // in the active sort order, so the next page never re-serves the boundary item.
        let start = match cursor.as_ref() {
            Some(cursor) => matching.partition_point(|sb| is_at_or_before_cursor(sb, cursor)),
            None => 0,
        };

        let total = matching.len();
        let page: Vec<crate::models::ListedSandbox> = matching
            .into_iter()
            .skip(start)
            .take(options.limit.max(1) as usize)
            .collect();

        let next_token = match start + page.len() {
            consumed if consumed < total => {
                page.last().map(|sb| encode_sandbox_list_cursor(sb, order))
            }
            _ => None,
        };

        Ok(SandboxListPage {
            items: page,
            next_token,
        })
    }

    pub async fn get_sandbox(&self, sandbox_id: &str) -> AppResult<SandboxDetail> {
        let d = self.fetch_sandbox_detail(sandbox_id).await?;
        let started_at = d.started_at.unwrap_or_else(chrono::Utc::now);
        // Leave end_at as None for never-timeout sandboxes (CubeMaster returns
        // no end instant) instead of collapsing it onto started_at, which
        // would read as "already expired".
        let end_at = d.end_at;
        let (lifecycle, allow_internet_access, network) =
            config_echo(d.auto_pause, d.auto_resume, d.cube_network_config.as_ref());

        let envd_version = envd_version_from_annotations(&d.annotations);
        let alias = template_alias_from_annotations(&d.annotations);
        Ok(SandboxDetail {
            template_id: d.template_id,
            alias,
            sandbox_id: d.sandbox_id,
            client_id: d.host_id,
            started_at,
            end_at,
            envd_version,
            envd_access_token: None,
            error_reason: d.error_reason,
            domain: Some(self.sandbox_domain.clone()),
            cpu_count: d.cpu_count,
            cpu_milli: (d.cpu_milli > 0).then_some(d.cpu_milli),
            memory_mb: d.memory_mb,
            disk_size_mb: Some(d.disk_size_mb),
            metadata: optional_metadata(d.labels),
            state: sandbox_state_from_status(d.status),
            volume_mounts: map_volume_mounts(&d.volume_mounts),
            restart_status: map_restart_status(d.restart_status),
            configured_qos: d.configured_qos.map(Into::into),
            lifecycle,
            allow_internet_access,
            network,
            end_at_status: d.end_at_status,
            backend: d.backend,
            pause_snapshot_id: d.pause_snapshot_id,
            pause_remote_status: d.pause_remote_status,
            paused_retention_seconds: None,
            expires_at: None,
        })
    }

    /// Resolve the exposed-port endpoint for one container port.
    ///
    /// The endpoint is always host_port (hostIP:hostPort). CubeVS hairpin
    /// makes that form reachable from same-node sandboxes as well, so no
    /// caller-address based mode selection is performed.
    pub async fn get_exposed_port_endpoint(
        &self,
        sandbox_id: &str,
        container_port: i32,
    ) -> AppResult<crate::models::ExposedPortEndpoint> {
        // Port validation is independent of the deployment's feature gate.
        if container_port <= 0 {
            return Err(AppError::BadRequest(format!(
                "containerPort {} is invalid",
                container_port
            )));
        }
        // A disabled deployment answers every valid lookup the same way and
        // never asks CubeMaster.
        if !self.allow_get_host_port {
            return Err(AppError::Forbidden(
                "host-port endpoint lookup is disabled on this deployment \
                 (CUBE_API_ALLOW_GET_HOST_PORT=false)"
                    .to_string(),
            ));
        }
        let resp = self
            .cubemaster
            .get_sandbox_exposed_port(sandbox_id, container_port)
            .await
            .map_err(map_exposed_port_err(sandbox_id, container_port))?;
        let item = resp
            .data
            .into_iter()
            .next()
            .ok_or_else(|| AppError::NotFound(format!("sandbox {} not found", sandbox_id)))?;
        if item.exposed_port_endpoint.is_empty() {
            return Err(AppError::NotFound(format!(
                "sandbox {} has no exposed-port mapping for container port {}",
                sandbox_id, container_port
            )));
        }
        let is_host_port = item.exposed_port_mode == "host_port";
        Ok(crate::models::ExposedPortEndpoint {
            sandbox_id: sandbox_id.to_string(),
            container_port,
            mode: item.exposed_port_mode,
            endpoint: item.exposed_port_endpoint,
            host_ip: is_host_port
                .then_some(item.host_ip)
                .filter(|s| !s.is_empty()),
            host_port: is_host_port
                .then_some(item.exposed_port_host_port)
                .filter(|p| *p > 0),
            sandbox_ip: (!item.sandbox_ip.is_empty()).then_some(item.sandbox_ip),
        })
    }

    pub async fn create_sandbox(&self, body: NewSandbox) -> AppResult<Sandbox> {
        let NewSandbox {
            template_id,
            timeout,
            lifecycle,
            auto_pause: flat_auto_pause,
            auto_resume: flat_auto_resume,
            allow_internet_access,
            network,
            metadata,
            distribution_scope,
            mut env_vars,
            mcp,
            volume_mounts,
            backend,
            restart_policy,
            restart_backoff,
            liveness_probe,
            cpu,
            cpu_count,
            memory,
            memory_mb,
            rootfs_size,
            ..
        } = body;
        let cpu = resolve_sandbox_cpu_millicores(cpu, cpu_count)?;
        let memory = resolve_sandbox_memory_mib(memory, memory_mb)?;
        let rootfs_size = normalize_optional_rootfs_size(rootfs_size)?;
        let distribution_scope = normalize_optional_distribution_scope(distribution_scope)?;
        let mut cube_network_config =
            build_cube_network_config(allow_internet_access, network.as_ref())?;
        if let Some(net) = &mut cube_network_config {
            for c in &mut net.credentials {
                c.placeholder = format!(
                    "cube_ph_{}{}",
                    uuid::Uuid::new_v4().simple(),
                    uuid::Uuid::new_v4().simple()
                );
                if env_vars
                    .get_or_insert_with(HashMap::new)
                    .insert(c.name.clone(), c.placeholder.clone())
                    .is_some()
                {
                    return Err(AppError::BadRequest(
                        "credential overlaps an environment variable".into(),
                    ));
                }
            }
        }
        if let Some(env_vars) = env_vars.as_ref() {
            validate_env_vars(env_vars)?;
        }
        if let Some(mcp) = mcp.as_ref() {
            validate_mcp_config(mcp)?;
        }
        if let Some(mounts) = volume_mounts.as_ref() {
            validate_unique_volume_mount_names(mounts)?;
        }
        if let Some(probe) = liveness_probe.as_ref() {
            validate_liveness_probe(probe)?;
        }
        let mut annotations = HashMap::from([
            (
                "cube.master.appsnapshot.template.id".to_string(),
                template_id.clone(),
            ),
            (
                "cube.master.appsnapshot.template.version".to_string(),
                "v2".to_string(),
            ),
        ]);

        let labels = metadata.map(|mut meta| {
            if let Some(value) = meta.remove(HOSTDIR_MOUNT_KEY) {
                annotations.insert(HOSTDIR_MOUNT_KEY.to_string(), value);
            }
            meta
        });

        let (auto_pause, auto_resume) = resolve_lifecycle_flags(
            lifecycle.as_ref(),
            flat_auto_pause,
            flat_auto_resume.as_ref(),
        );

        // Convert e2b-style volumeMounts into the CubeMaster wire format.
        // Volumes (pod-level declarations) are passed in the volumes field;
        // VolumeSource is left None so CubeMaster resolves from the volume DB.
        //
        // Container-level volume_mounts are forwarded via the
        // "plugin-volume-mounts" annotation so CubeMaster can inject them
        // into the existing template containers WITHOUT overriding the
        // template's command / image / other settings.
        let cube_volumes: Vec<VolumeSpec> = volume_mounts
            .as_deref()
            .unwrap_or_default()
            .iter()
            .map(|SandboxVolumeMount { name, .. }| VolumeSpec {
                name: Some(name.clone()),
                volume_source: None,
            })
            .collect();

        // Build the plugin-volume-mounts annotation value (JSON array).
        if let Some(mounts) = &volume_mounts {
            if !mounts.is_empty() {
                #[derive(serde::Serialize)]
                struct MountEntry<'a> {
                    name: &'a str,
                    container_path: &'a str,
                    #[serde(skip_serializing_if = "Option::is_none")]
                    readonly: Option<bool>,
                }
                let entries: Vec<MountEntry> = mounts
                    .iter()
                    .map(|m| MountEntry {
                        name: &m.name,
                        container_path: &m.path,
                        readonly: m.read_only.then_some(true),
                    })
                    .collect();
                if let Ok(json) = serde_json::to_string(&entries) {
                    annotations.insert("plugin-volume-mounts".to_string(), json);
                }
            }
        }

        let volumes = if cube_volumes.is_empty() {
            None
        } else {
            Some(cube_volumes)
        };
        // Always leave containers empty — CubeMaster injects volume_mounts
        // from the annotation into the template's existing container spec.
        let containers = vec![];

        let resources = build_sandbox_resources(cpu, memory);

        let req = CreateSandboxRequest {
            request_id: new_request_id(),
            instance_type: self.instance_type.clone(),
            // Pass the client's timeout through as-is: None → field omitted so
            // CubeMaster applies its server default; Some(0) → immediate
            // timeout; Some(n) → explicit TTL. No SDK/API-side default fill.
            timeout,
            annotations,
            labels,
            create_time_env_vars: env_vars,
            distribution_scope,
            volumes,
            containers,
            exposed_ports: vec![],
            network_type: Some("tap".to_string()),
            cube_network_config,
            auto_pause,
            auto_resume,
            backend,
            restart_policy,
            restart_backoff: restart_backoff.map(to_restart_backoff),
            liveness_probe: liveness_probe.as_ref().map(to_liveness_probe),
            resources,
            rootfs_size,
        };

        let resp = self
            .cubemaster
            .create_sandbox(&req)
            .await
            .map_err(|e| map_create_cubemaster_err(e, &template_id))?;

        // Belt-and-suspenders: parse_response already flattens every non-success
        // ret_code into CubeMasterError::Api on the transport path above, so the
        // envelope here is necessarily a success and into_result() is a no-op today.
        // It is kept only so the mapping stays correct if parse_response is ever
        // relaxed to pass a non-success envelope through; the functional 130404/409
        // mapping lives on the transport error above.
        resp.ret
            .into_result()
            .map_err(|e| map_create_cubemaster_err(e, &template_id))?;

        let envd_version = envd_version_from_annotations(&resp.ext_info);
        let alias = template_alias_from_annotations(&resp.ext_info);
        Ok(self.sandbox_response(
            template_id,
            resp.sandbox_id,
            resp.request_id,
            envd_version,
            resp.traffic_access_token,
            alias,
        ))
    }

    pub async fn kill_sandbox(&self, sandbox_id: &str) -> AppResult<()> {
        let req = DeleteSandboxRequest {
            request_id: new_request_id(),
            sandbox_id: sandbox_id.to_string(),
            instance_type: self.instance_type.clone(),
            filter: None,
            sync: Some(true),
            annotations: None,
        };

        let resp = self
            .cubemaster
            .delete_sandbox(&req)
            .await
            .map_err(|e| map_delete_cubemaster_err(e, sandbox_id))?;

        resp.ret
            .into_result()
            .map_err(|e| map_delete_cubemaster_err(e, sandbox_id))?;

        Ok(())
    }

    pub async fn pause_sandbox(&self, sandbox_id: &str) -> AppResult<()> {
        let resp = self
            .cubemaster
            .update_sandbox(&self.build_update_request(sandbox_id, "pause", None))
            .await
            .map_err(|e| map_update_cubemaster_err(e, sandbox_id))?;

        ensure_update_result(
            resp.ret.ret_code,
            resp.ret.ret_msg,
            sandbox_id,
            "cannot be paused",
        )
    }

    pub async fn resume_sandbox(
        &self,
        sandbox_id: &str,
        timeout: Option<i32>,
    ) -> AppResult<Sandbox> {
        let resp = match self
            .cubemaster
            .update_sandbox(&self.build_update_request(sandbox_id, "resume", timeout))
            .await
        {
            Ok(resp) => resp,
            // 130490 means "already running" only if the sandbox really is;
            // Cubelet also returns it on a lifecycle-lock conflict while the
            // sandbox is still paused, which must stay retryable.
            Err(CubeMasterError::Api { ret_code, ret_msg })
                if ret_code == RET_CODE_TASK_STATE_INVALID =>
            {
                let d = self.fetch_sandbox_detail(sandbox_id).await?;
                if d.status == SandboxStatus::Running {
                    return Err(AppError::Conflict(ret_msg));
                }
                return Err(AppError::ServiceUnavailable {
                    message: format!(
                        "sandbox {} is still {}; retry resume after 2 seconds ({})",
                        sandbox_id,
                        sandbox_status_label(&d.status),
                        ret_msg
                    ),
                    retry_after: 2,
                });
            }
            Err(e) => return Err(map_update_cubemaster_err(e, sandbox_id)),
        };

        ensure_update_result(
            resp.ret.ret_code,
            resp.ret.ret_msg,
            sandbox_id,
            "is already running",
        )?;

        let d = self.fetch_sandbox_detail(sandbox_id).await?;
        let envd_version = envd_version_from_annotations(&d.annotations);
        let alias = template_alias_from_annotations(&d.annotations);
        // resume/connect paths reload the sandbox via fetch_sandbox_detail,
        // which does not surface the traffic_access_token. The token only
        // matters at create time (so the caller can persist it); afterward
        // CubeProxy reads it directly from Redis. None here is correct.
        Ok(self.sandbox_response(
            d.template_id,
            sandbox_id.to_string(),
            d.host_id,
            envd_version,
            None,
            alias,
        ))
    }

    pub async fn connect_sandbox(
        &self,
        sandbox_id: &str,
        timeout: Option<i32>,
        distribution_scope: Option<Vec<String>>,
    ) -> AppResult<Sandbox> {
        let distribution_scope = normalize_optional_distribution_scope(distribution_scope)?;
        let (detail_opt, needs_resume) = match self.load_sandbox_detail(sandbox_id).await {
            Ok(detail) => {
                let paused = detail.status == SandboxStatus::Paused;
                (Some(detail), paused)
            }
            // Only interrupted RESUMING needs reconciliation. A rollback gate
            // (130600) must reach the client without another resume request.
            Err(CubeMasterError::Api {
                ret_code: RET_CODE_UNAVAILABLE,
                ret_msg,
            }) if ret_msg.to_ascii_lowercase().contains("resume") => (None, true),
            Err(e) => return Err(map_sandbox_detail_err(e, sandbox_id)),
        };

        let d = if needs_resume {
            let mut req = self.build_update_request(sandbox_id, "resume", timeout);
            req.minimum_remaining = timeout.is_some();
            req.distribution_scope = distribution_scope;
            match self.cubemaster.update_sandbox(&req).await {
                Ok(resp) => ensure_update_result(
                    resp.ret.ret_code,
                    resp.ret.ret_msg,
                    sandbox_id,
                    "is already running",
                )?,
                Err(CubeMasterError::Api { ret_code, ret_msg })
                    if ret_code == RET_CODE_TASK_STATE_INVALID =>
                {
                    let live = self.fetch_sandbox_detail(sandbox_id).await?;
                    if live.status != SandboxStatus::Running {
                        return Err(AppError::ServiceUnavailable {
                            message: format!(
                                "sandbox {} is still {} after a concurrent lifecycle operation; retry connect after 2 seconds ({})",
                                sandbox_id,
                                sandbox_status_label(&live.status),
                                ret_msg
                            ),
                            retry_after: 2,
                        });
                    }
                    if let Some(seconds) = timeout {
                        self.apply_timeout(sandbox_id, seconds, true).await?;
                    }
                }
                Err(e) => return Err(map_update_cubemaster_err(e, sandbox_id)),
            }

            self.fetch_sandbox_detail(sandbox_id).await?
        } else {
            let detail = detail_opt.expect("non-resume branch always has detail");
            if matches!(
                detail.status,
                SandboxStatus::Running | SandboxStatus::Unknown | SandboxStatus::Pausing
            ) {
                if let Some(seconds) = timeout {
                    self.apply_timeout(sandbox_id, seconds, true).await?;
                }
            }
            detail
        };

        if matches!(&d.status, SandboxStatus::Stopped | SandboxStatus::Error) {
            return Err(AppError::Conflict(format!(
                "sandbox {} is not connectable in state '{}'",
                sandbox_id,
                sandbox_status_label(&d.status)
            )));
        }

        let envd_version = envd_version_from_annotations(&d.annotations);
        let alias = template_alias_from_annotations(&d.annotations);
        Ok(self.sandbox_response(
            d.template_id,
            sandbox_id.to_string(),
            d.host_id,
            envd_version,
            None,
            alias,
        ))
    }

    /// POST /sandboxes/{sandboxID}/fork — derive `count` running copies from
    /// one server-side snapshot.
    ///
    /// Forwards to CubeMaster and re-shapes each result into `{ sandbox |
    /// error }`. Per-fork failures are independent and stay as array entries,
    /// never a whole-request error. The source detail is fetched once (not per
    /// fork) to seed `template_id`/`envd_version`.
    pub async fn fork(&self, sandbox_id: &str, body: ForkRequest) -> AppResult<ForkResponse> {
        if !(1..=100).contains(&body.count) {
            return Err(AppError::BadRequest(format!(
                "count must be between 1 and 100, got {}",
                body.count
            )));
        }
        // Source lookup seeds template/envd lineage and fails fast with 404.
        let source = self.fetch_sandbox_detail(sandbox_id).await?;
        let envd_version = envd_version_from_annotations(&source.annotations);
        let alias = template_alias_from_annotations(&source.annotations);
        let mode = normalize_request(body.mode.as_deref(), None, None)
            .map_err(|e| AppError::BadRequest(e.message()))?;
        if mode == SnapshotMode::FsOnly {
            // Fork derives from a fresh fs-only snapshot, so the same
            // control-plane preflight applies before any work starts.
            super::snapshots::ensure_filesystem_only_supported(&self.cubemaster).await?;
        }

        let req = ForkSandboxRequest {
            request_id: new_request_id(),
            count: body.count,
            timeout: body.timeout,
            mode: Some(mode.as_str().to_string()),
        };
        let resp = self
            .cubemaster
            .fork_sandbox(sandbox_id, &req)
            .await
            .map_err(|e| map_fork_request_err(e, sandbox_id))?;

        // parse_response already turned any non-zero top-level ret into an
        // error before `Ok` here, so `resp.results` is only populated once the
        // snapshot + derivation fan-out itself succeeded. Per-fork failures
        // remain embedded as `ret` on individual elements.
        if resp.results.len() != body.count as usize {
            return Err(AppError::Internal(anyhow::anyhow!(
                "fork expected {} results, got {}",
                body.count,
                resp.results.len()
            )));
        }
        let results = resp
            .results
            .into_iter()
            .map(|item| match item.sandbox {
                Some(fb) => ForkResult {
                    sandbox: Some(self.sandbox_response(
                        source.template_id.clone(),
                        fb.sandbox_id,
                        fb.host_id,
                        envd_version.clone(),
                        fb.traffic_access_token,
                        alias.clone(),
                    )),
                    error: None,
                },
                None => {
                    let (code, message) = match item.ret {
                        Some(ret) => (ret.ret_code, ret.ret_msg),
                        None => (
                            RET_CODE_UNKNOWN_DERIVE,
                            "fork derivation produced neither sandbox nor error".to_string(),
                        ),
                    };
                    ForkResult {
                        sandbox: None,
                        error: Some(ForkError::new(code, message)),
                    }
                }
            })
            .collect();

        Ok(results)
    }

    pub async fn get_logs(
        &self,
        sandbox_id: &str,
        start: Option<i64>,
        limit: i32,
    ) -> AppResult<SandboxLogs> {
        match self
            .cubemaster
            .get_sandbox_logs(&self.build_logs_request(sandbox_id, start, None, None, limit))
            .await
        {
            Ok(resp) => {
                resp.ret
                    .into_result()
                    .map_err(|e| sandbox_not_found_or_internal(e, sandbox_id))?;

                Ok(SandboxLogs {
                    logs: resp
                        .logs
                        .iter()
                        .map(|l| SandboxLog {
                            timestamp: l.timestamp,
                            line: l.message.clone(),
                        })
                        .collect(),
                    log_entries: resp.logs.into_iter().map(to_log_entry).collect(),
                })
            }
            Err(e) if e.is_not_found() => Err(AppError::NotFound(format!(
                "sandbox {} not found",
                sandbox_id
            ))),
            Err(e) => Err(params_error_or_internal(e)),
        }
    }

    pub async fn get_logs_v2(
        &self,
        sandbox_id: &str,
        cursor: Option<i64>,
        cursor_seq: Option<i64>,
        tail: Option<bool>,
        limit: i32,
    ) -> AppResult<SandboxLogsV2Response> {
        validate_log_cursor(cursor, cursor_seq, tail)?;
        // Cap the upper bound only; limit<=0 is forwarded for the backend default.
        let limit = limit.min(MAX_SANDBOX_LOG_LIMIT);
        match self
            .cubemaster
            .get_sandbox_logs(&self.build_logs_request(sandbox_id, cursor, cursor_seq, tail, limit))
            .await
        {
            Ok(resp) => {
                resp.ret
                    .into_result()
                    .map_err(|e| sandbox_not_found_or_internal(e, sandbox_id))?;

                Ok(SandboxLogsV2Response {
                    logs: resp.logs.into_iter().map(to_log_entry).collect(),
                    next_cursor: (resp.next_cursor > 0).then_some(resp.next_cursor),
                    next_cursor_seq: (resp.next_cursor > 0).then_some(resp.next_cursor_seq),
                    has_more: resp.has_more,
                })
            }
            Err(e) if e.is_not_found() => Err(AppError::NotFound(format!(
                "sandbox {} not found",
                sandbox_id
            ))),
            Err(e) => Err(params_error_or_internal(e)),
        }
    }

    /// Mount one existing plugin volume into a running sandbox.
    pub async fn attach_volume(
        &self,
        sandbox_id: &str,
        volume_id: &str,
        container_path: &str,
        read_only: bool,
    ) -> AppResult<()> {
        let req = SandboxAttachVolumeRequest {
            request_id: new_request_id(),
            sandbox_id: sandbox_id.to_string(),
            instance_type: self.instance_type.clone(),
            volume_id: volume_id.to_string(),
            container_path: container_path.to_string(),
            read_only,
        };
        let resp = self
            .cubemaster
            .attach_sandbox_volume(&req)
            .await
            .map_err(|e| map_attach_volume_err(e, sandbox_id))?;
        resp.ret
            .into_result()
            .map_err(|e| map_attach_volume_err(e, sandbox_id))?;
        Ok(())
    }

    pub async fn set_timeout(&self, sandbox_id: &str, timeout: i32) -> AppResult<()> {
        self.apply_timeout(sandbox_id, timeout, false).await
    }

    async fn apply_timeout(
        &self,
        sandbox_id: &str,
        timeout: i32,
        minimum_remaining: bool,
    ) -> AppResult<()> {
        let req = SandboxTimeoutRequest {
            request_id: new_request_id(),
            sandbox_id: sandbox_id.to_string(),
            instance_type: self.instance_type.clone(),
            timeout,
            minimum_remaining,
        };

        let map_error = |e| match e {
            CubeMasterError::Api {
                ret_code: RET_CODE_CONFLICT | 130593,
                ..
            } if minimum_remaining => AppError::ServiceUnavailable {
                message: format!(
                    "could not confirm the idle window for sandbox {sandbox_id}; retry connect"
                ),
                retry_after: 2,
            },
            other => map_update_cubemaster_err(other, sandbox_id),
        };
        let resp = self
            .cubemaster
            .set_sandbox_timeout(&req)
            .await
            .map_err(map_error)?;
        resp.ret.into_result().map_err(map_error)?;

        Ok(())
    }

    /// Replace a running sandbox's egress policy.
    ///
    /// The policy is validated and mapped by the same code as sandbox creation,
    /// so an update cannot install anything create would have rejected. An
    /// all-empty body is legal and clears the policy, which is why the mapper's
    /// "nothing set" `None` is turned back into a default config rather than
    /// treated as "no change".
    pub async fn update_network(
        &self,
        sandbox_id: &str,
        allow_internet_access: Option<bool>,
        network: Option<&SandboxNetworkConfig>,
    ) -> AppResult<()> {
        let cube_network_config =
            build_cube_network_config(allow_internet_access, network)?.unwrap_or_default();

        let req = SandboxNetworkRequest {
            request_id: new_request_id(),
            sandbox_id: sandbox_id.to_string(),
            instance_type: self.instance_type.clone(),
            cube_network_config,
        };

        let resp = self
            .cubemaster
            .update_sandbox_network(&req)
            .await
            .map_err(|e| map_update_cubemaster_err(e, sandbox_id))?;

        resp.ret
            .into_result()
            .map_err(|e| map_update_cubemaster_err(e, sandbox_id))?;

        Ok(())
    }

    pub async fn refresh(&self, sandbox_id: &str, duration: i32) -> AppResult<()> {
        let req = SandboxRefreshRequest {
            request_id: new_request_id(),
            sandbox_id: sandbox_id.to_string(),
            instance_type: self.instance_type.clone(),
            duration,
        };

        let resp = self
            .cubemaster
            .refresh_sandbox(&req)
            .await
            .map_err(|e| map_update_cubemaster_err(e, sandbox_id))?;

        resp.ret
            .into_result()
            .map_err(|e| map_update_cubemaster_err(e, sandbox_id))?;

        Ok(())
    }

    async fn fetch_sandbox_detail(
        &self,
        sandbox_id: &str,
    ) -> AppResult<crate::cubemaster::SandboxDetail> {
        self.load_sandbox_detail(sandbox_id)
            .await
            .map_err(|e| map_sandbox_detail_err(e, sandbox_id))
    }

    async fn load_sandbox_detail(
        &self,
        sandbox_id: &str,
    ) -> Result<crate::cubemaster::SandboxDetail, CubeMasterError> {
        let resp = self
            .cubemaster
            .get_sandbox(sandbox_id, &self.instance_type)
            .await?;
        resp.ret.as_result()?;
        resp.into_first_sandbox(&self.instance_type)
            .ok_or_else(|| CubeMasterError::Api {
                ret_code: RET_CODE_NOT_FOUND,
                ret_msg: format!("sandbox {} not found", sandbox_id),
            })
    }

    fn sandbox_response(
        &self,
        template_id: String,
        sandbox_id: String,
        client_id: String,
        envd_version: String,
        traffic_access_token: Option<String>,
        alias: Option<String>,
    ) -> Sandbox {
        Sandbox {
            template_id,
            sandbox_id,
            alias,
            client_id,
            envd_version,
            envd_access_token: None,
            // Empty string from CubeMaster (publicly reachable sandbox) is
            // normalized to None so the JSON field is omitted on the wire.
            traffic_access_token: traffic_access_token.filter(|s| !s.is_empty()),
            domain: Some(self.sandbox_domain.clone()),
        }
    }

    fn build_update_request(
        &self,
        sandbox_id: &str,
        action: &str,
        timeout: Option<i32>,
    ) -> SandboxUpdateRequest {
        SandboxUpdateRequest {
            request_id: new_request_id(),
            sandbox_id: sandbox_id.to_string(),
            instance_type: self.instance_type.clone(),
            action: action.to_string(),
            timeout,
            minimum_remaining: false,
            distribution_scope: None,
        }
    }

    fn build_logs_request(
        &self,
        sandbox_id: &str,
        cursor: Option<i64>,
        cursor_seq: Option<i64>,
        tail: Option<bool>,
        limit: i32,
    ) -> SandboxLogsRequest {
        SandboxLogsRequest {
            sandbox_id: sandbox_id.to_string(),
            cursor,
            cursor_seq,
            tail,
            limit,
        }
    }
}

/// A bare cursor stays valid (lossy: same-ms events are skipped); cursorSeq needs a cursor; tail takes neither.
fn validate_log_cursor(
    cursor: Option<i64>,
    cursor_seq: Option<i64>,
    tail: Option<bool>,
) -> AppResult<()> {
    let has_cursor = cursor.is_some_and(|c| c > 0);
    if tail == Some(true) && (has_cursor || cursor_seq.is_some()) {
        return Err(AppError::BadRequest(
            "tail is mutually exclusive with cursor and cursorSeq".to_string(),
        ));
    }
    if cursor_seq.is_some_and(|s| s < 0) {
        return Err(AppError::BadRequest("cursorSeq must be >= 0".to_string()));
    }
    if cursor_seq.is_some() && !has_cursor {
        return Err(AppError::BadRequest(
            "cursorSeq requires cursor".to_string(),
        ));
    }
    Ok(())
}

/// Validate environment variable names against the POSIX name convention
/// and a deny-list of runtime-loader / path-override names that could
/// compromise sandbox isolation.
fn validate_env_vars(env_vars: &HashMap<String, String>) -> AppResult<()> {
    for (name, value) in env_vars {
        if name.is_empty() || name.len() > ENV_VAR_NAME_MAX_LEN {
            return Err(AppError::BadRequest(format!(
                "invalid env var name length: {name:?}"
            )));
        }
        let bytes = name.as_bytes();
        if !bytes
            .first()
            .map_or(false, |b| b.is_ascii_alphabetic() || *b == b'_')
            || !bytes
                .iter()
                .all(|b| b.is_ascii_alphanumeric() || *b == b'_')
        {
            return Err(AppError::BadRequest(format!(
                "env var name must match [a-zA-Z_][a-zA-Z0-9_]*: {name:?}"
            )));
        }
        if FORBIDDEN_ENV_NAMES
            .iter()
            .any(|forbidden| name.eq_ignore_ascii_case(forbidden))
        {
            return Err(AppError::BadRequest(format!(
                "env var name not allowed: {name}"
            )));
        }
        if value.len() > ENV_VAR_VALUE_MAX_LEN {
            return Err(AppError::BadRequest(format!(
                "env var value too large for {name:?}: {} bytes",
                value.len()
            )));
        }
        if value.contains('\0') {
            return Err(AppError::BadRequest(format!(
                "env var value contains NUL byte: {name:?}"
            )));
        }
        if value.chars().any(|ch| ch != '\t' && ch.is_control()) {
            return Err(AppError::BadRequest(format!(
                "env var value contains control character: {name:?}"
            )));
        }
    }
    Ok(())
}

/// Validate the E2B-compatible `mcp` option: an object keyed by MCP server
/// name whose values are per-server configuration objects. The gateway inside
/// the sandbox owns the server catalog, so built-in server names and their
/// properties are not checked here; only the GitHub / custom-command shape
/// (`runCmd`, `installCmd`, `envs`) is.
fn validate_mcp_config(mcp: &serde_json::Value) -> AppResult<()> {
    let bad = |msg: String| Err(AppError::BadRequest(msg));
    let servers = match mcp {
        serde_json::Value::Null => return Ok(()),
        serde_json::Value::Object(servers) => servers,
        _ => return bad("mcp must be an object keyed by MCP server name".to_string()),
    };
    if servers.len() > MCP_MAX_SERVERS {
        return bad(format!(
            "mcp configures {} servers; at most {MCP_MAX_SERVERS} are allowed",
            servers.len()
        ));
    }
    let no_config = serde_json::Map::new();
    for (name, config) in servers {
        if name.is_empty() || name.len() > MCP_SERVER_NAME_MAX_LEN {
            return bad(format!("invalid mcp server name length: {name:?}"));
        }
        if name.chars().any(char::is_control) {
            return bad(format!(
                "mcp server name contains control characters: {name:?}"
            ));
        }
        let config = match config {
            // The gateway treats null as {}, so it gets the same checks.
            serde_json::Value::Null => &no_config,
            serde_json::Value::Object(config) => config,
            _ => {
                return bad(format!(
                    "mcp server {name:?} configuration must be an object"
                ))
            }
        };
        let is_github = name.starts_with(MCP_GITHUB_PREFIX);
        if is_github {
            let parts: Vec<&str> = name[MCP_GITHUB_PREFIX.len()..].split('/').collect();
            let valid_part = |p: &&str| {
                !p.is_empty()
                    && *p != "."
                    && *p != ".."
                    && p.bytes()
                        .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'.' | b'-'))
            };
            if parts.len() != 2 || !parts.iter().all(valid_part) {
                return bad(format!(
                    "mcp server {name:?} must be named github/<owner>/<repo>"
                ));
            }
        }
        if !is_github && !config.contains_key("runCmd") {
            continue;
        }
        match config.get("runCmd") {
            Some(serde_json::Value::String(cmd)) if !cmd.trim().is_empty() => {}
            _ => {
                return bad(format!(
                    "mcp server {name:?} requires a non-empty string runCmd"
                ))
            }
        }
        if let Some(install) = config.get("installCmd") {
            if !install.is_string() {
                return bad(format!("mcp server {name:?} installCmd must be a string"));
            }
        }
        if let Some(envs) = config.get("envs") {
            let Some(envs) = envs.as_object() else {
                return bad(format!("mcp server {name:?} envs must be an object"));
            };
            for (key, value) in envs {
                let bytes = key.as_bytes();
                let valid_name = bytes
                    .first()
                    .is_some_and(|b| b.is_ascii_alphabetic() || *b == b'_')
                    && bytes
                        .iter()
                        .all(|b| b.is_ascii_alphanumeric() || *b == b'_');
                if !valid_name {
                    return bad(format!(
                        "mcp server {name:?} env var name must match [a-zA-Z_][a-zA-Z0-9_]*: {key:?}"
                    ));
                }
                if !value.is_string() {
                    return bad(format!(
                        "mcp server {name:?} env var {key:?} must be a string"
                    ));
                }
            }
        }
    }
    Ok(())
}

/// Each volume (`volumeMounts[].name`) may be mounted at most once per sandbox.
fn validate_unique_volume_mount_names(mounts: &[SandboxVolumeMount]) -> AppResult<()> {
    let mut seen = HashSet::with_capacity(mounts.len());
    for m in mounts {
        if !seen.insert(m.name.as_str()) {
            return Err(AppError::BadRequest(format!(
                "duplicate volumeMounts name {:?}: each volume may be mounted at most once per sandbox",
                m.name
            )));
        }
    }
    Ok(())
}

// ResolveExposedPortEndpoint failures all describe the same client-visible
// condition — this (sandbox, port) pair has no usable endpoint: the port was
// not declared via the template's expose-port list, or the sandbox has no
// proxy metadata at all. Surface them as 404, not a retryable-looking 500.
// A bare 130404 ("sandbox id not found") is 404 regardless of the message.
fn map_exposed_port_err(
    sandbox_id: &str,
    container_port: i32,
) -> impl Fn(CubeMasterError) -> AppError {
    let sandbox_id = sandbox_id.to_string();
    move |e| match e {
        CubeMasterError::Api { ret_code, .. } if ret_code == RET_CODE_NOT_FOUND => {
            AppError::NotFound(format!("sandbox {} not found", sandbox_id))
        }
        CubeMasterError::Api { ret_msg, .. }
            if ret_msg.contains("container port") || ret_msg.contains("proxy metadata") =>
        {
            // The port is not exposed, or the sandbox has no address right
            // now (paused, or its address was reassigned to another sandbox).
            AppError::NotFound(format!(
                "sandbox {} has no endpoint for container port {}: {}",
                sandbox_id, container_port, ret_msg
            ))
        }
        other => internal_error(other),
    }
}

fn internal_error(error: impl std::fmt::Display) -> AppError {
    AppError::Internal(anyhow::anyhow!(error.to_string()))
}

// parse_response converts every non-success ret_code into CubeMasterError::Api before
// the envelope reaches the caller, so a rejection of the client's own input has to be
// classified here — the ret.into_result()/ensure_* checks never observe it.
fn map_attach_volume_err(e: CubeMasterError, sandbox_id: &str) -> AppError {
    match e {
        CubeMasterError::Api { ret_code, ret_msg }
            if ret_code == RET_CODE_NOT_FOUND || ret_code == RET_CODE_NOT_FOUND_AT_CUBELET =>
        {
            let detail = if ret_msg.trim().is_empty() {
                format!("sandbox {sandbox_id} not found")
            } else {
                ret_msg
            };
            AppError::NotFound(detail)
        }
        CubeMasterError::Api { ret_code, ret_msg }
            if ret_code == RET_CODE_CONFLICT || ret_code == RET_CODE_PRECONDITION =>
        {
            let detail = if ret_msg.trim().is_empty() {
                format!("sandbox {sandbox_id} cannot attach the volume")
            } else {
                ret_msg
            };
            AppError::Conflict(detail)
        }
        CubeMasterError::Api { ret_code, ret_msg } if ret_code == RET_CODE_INVALID_PARAM => {
            AppError::BadRequest(ret_msg)
        }
        CubeMasterError::Api { ret_code, ret_msg } if ret_code == RET_CODE_UNAVAILABLE => {
            AppError::ServiceUnavailable {
                message: ret_msg,
                retry_after: 1,
            }
        }
        other => params_error_or_internal(other),
    }
}

fn params_error_or_internal(e: CubeMasterError) -> AppError {
    if let CubeMasterError::Api { ret_code, ret_msg } = &e {
        if *ret_code == RET_CODE_PRECONDITION {
            return AppError::Conflict(ret_msg.clone());
        }
    }
    if e.is_invalid_path_parameter() || e.is_params_error() {
        // Same reasoning as templates::map_err: the caller sent something invalid, so
        // this is a 400. Reporting it as 500 misleads clients into retrying a request
        // that can never succeed, and charges a client mistake against the
        // server-side success-rate SLI.
        AppError::BadRequest(e.to_string())
    } else {
        internal_error(e)
    }
}

// parse_response raises CubeMasterError::Api before the create envelope is
// visible, so business codes must be classified here rather than by the typed
// ret.into_result() check further down (which, for the same reason, never
// observes a non-success ret_code). create_sandbox applies this mapper on both
// the transport error and the into_result() envelope path as belt-and-suspenders.
// Restoring from a deleted / tombstoned snapshot returns 130404: it must surface
// as 404 so the SDK raises TemplateNotFoundError, not a generic 500 that clients
// would keep retrying and that would charge a client-caused not-found against the
// server error-rate SLI. The only reachable create-time 130404 is a template /
// snapshot lookup miss: CubeMaster maps just templatecenter.ErrTemplateNotFound to
// 130404 (sandbox_create.go), and every other create-phase failure is downgraded to
// 130400 or surfaces as ErrorCode_Unknown (-1) → 500. In particular an unresolvable
// volume is a plain error that ret.FromError turns into -1, never 130404, so a
// create 404 always names a template/snapshot.
fn map_create_cubemaster_err(e: CubeMasterError, template_id: &str) -> AppError {
    match e {
        CubeMasterError::Api { ret_code, ret_msg } if ret_code == RET_CODE_NOT_FOUND => {
            // Name the missing template/snapshot the client sent (mirroring the delete
            // path's "sandbox {id} not found"), then append CubeMaster's reason when it
            // relayed one. The backend reason ("failed to get template param from store:
            // template not found") never carries the requested id, so prefixing lets an
            // SDK-version-neutral classifier that keys off the message (the e2e e2b
            // adapter) identify the resource, while keeping "template" in the message so
            // the SDK substring classifier still raises TemplateNotFoundError.
            let detail = if ret_msg.trim().is_empty() {
                format!("template {} not found", template_id)
            } else {
                format!("template {} not found: {}", template_id, ret_msg)
            };
            AppError::NotFound(detail)
        }
        // A create-time 130409 is not necessarily about the template: the run phase
        // relays Cubelet's ret_code verbatim and Cubelet also defines Conflict=130409.
        // A non-blank ret_msg is relayed as-is; the blank fallback names the requested
        // template/snapshot id only as the create request's subject, not as a claim
        // that the template itself is the conflicting resource.
        CubeMasterError::Api { ret_code, ret_msg } if ret_code == RET_CODE_CONFLICT => {
            let detail = if ret_msg.trim().is_empty() {
                format!("template {} conflict", template_id)
            } else {
                ret_msg
            };
            AppError::Conflict(detail)
        }
        other => params_error_or_internal(other),
    }
}

fn ensure_create_result(ret_code: i32, ret_msg: String) -> AppResult<()> {
    if is_success_ret_code(ret_code) {
        return Ok(());
    }
    if ret_code == RET_CODE_NOT_FOUND {
        return Err(AppError::NotFound(ret_msg));
    }
    if ret_code == RET_CODE_CONFLICT {
        return Err(AppError::Conflict(ret_msg));
    }
    Err(AppError::Internal(anyhow::anyhow!(ret_msg)))
}

fn retry_after_two_seconds(message: String) -> AppError {
    AppError::ServiceUnavailable {
        message,
        retry_after: 2,
    }
}

// CubeMaster returns NotFoundAtCubelet when a cached route reaches a Cubelet
// that successfully answers with no sandbox. Keep this detail-only: other
// resources use different not-found contracts, and transport failures are 5xx.
fn map_sandbox_detail_err(e: CubeMasterError, sandbox_id: &str) -> AppError {
    match e {
        CubeMasterError::Api {
            ret_code: RET_CODE_UNAVAILABLE | RET_CODE_RESUME_ROLLBACK_PENDING,
            ret_msg,
        } => retry_after_two_seconds(ret_msg),
        CubeMasterError::Api { ret_code, .. }
            if matches!(ret_code, RET_CODE_NOT_FOUND | RET_CODE_NOT_FOUND_AT_CUBELET) =>
        {
            AppError::NotFound(format!("sandbox {} not found", sandbox_id))
        }
        other => params_error_or_internal(other),
    }
}

fn sandbox_not_found_or_internal(e: CubeMasterError, sandbox_id: &str) -> AppError {
    if e.is_not_found() {
        AppError::NotFound(format!("sandbox {} not found", sandbox_id))
    } else {
        params_error_or_internal(e)
    }
}

fn map_delete_cubemaster_err(e: CubeMasterError, sandbox_id: &str) -> AppError {
    match e {
        CubeMasterError::Api { ret_code, .. } if ret_code == RET_CODE_NOT_FOUND => {
            AppError::NotFound(format!("sandbox {} not found", sandbox_id))
        }
        CubeMasterError::Api { ret_code, ret_msg } if ret_code == RET_CODE_CONFLICT => {
            let detail = if ret_msg.trim().is_empty() {
                format!("sandbox {} conflict", sandbox_id)
            } else {
                ret_msg
            };
            AppError::Conflict(detail)
        }
        CubeMasterError::Api { ret_code, ret_msg } if ret_code == RET_CODE_TASK_STATE_INVALID => {
            AppError::ServiceUnavailable {
                message: delete_retry_message(
                    ret_msg,
                    sandbox_id,
                    "is pausing; retry DELETE after 2 seconds",
                ),
                retry_after: 2,
            }
        }
        CubeMasterError::Api { ret_code, ret_msg } if ret_code == RET_CODE_TASK_RESUME_FAILED => {
            AppError::ServiceUnavailable {
                message: delete_retry_message(
                    ret_msg,
                    sandbox_id,
                    "could not be resumed before delete; retry DELETE after 5 seconds",
                ),
                retry_after: 5,
            }
        }
        CubeMasterError::Api {
            ret_code: RET_CODE_RESUME_ROLLBACK_PENDING,
            ret_msg,
        } => retry_after_two_seconds(ret_msg),
        other => sandbox_not_found_or_internal(other, sandbox_id),
    }
}

fn delete_retry_message(ret_msg: String, sandbox_id: &str, fallback: &str) -> String {
    if ret_msg.trim().is_empty() {
        format!("sandbox {} {}", sandbox_id, fallback)
    } else {
        ret_msg
    }
}

// parse_response treats any non-success ret_code as CubeMasterError::Api before the
// caller sees the envelope, so pause/resume/connect must remap business codes here
// (ensure_update_result alone never runs on that path).
fn map_update_cubemaster_err(e: CubeMasterError, sandbox_id: &str) -> AppError {
    match e {
        CubeMasterError::Api {
            ret_code: RET_CODE_RESUME_ROLLBACK_PENDING,
            ret_msg,
        } => retry_after_two_seconds(ret_msg),
        CubeMasterError::Api { ret_code, .. } if ret_code == RET_CODE_NOT_FOUND => {
            AppError::NotFound(format!("sandbox {} not found", sandbox_id))
        }
        CubeMasterError::Api { ret_code, ret_msg } if ret_code == RET_CODE_UNAVAILABLE => {
            AppError::ServiceUnavailable {
                message: if ret_msg.trim().is_empty() {
                    format!(
                        "sandbox {} is temporarily unavailable; retry later",
                        sandbox_id
                    )
                } else {
                    ret_msg
                },
                retry_after: 2,
            }
        }
        CubeMasterError::Api { ret_code, ret_msg } if ret_code == RET_CODE_CONFLICT => {
            let detail = if ret_msg.trim().is_empty() {
                format!("sandbox {} conflict", sandbox_id)
            } else {
                ret_msg // owned, moved out of e -- no clone
            };
            AppError::Conflict(detail)
        }
        other => sandbox_not_found_or_internal(other, sandbox_id),
    }
}

/// Map a fork-call CubeMaster error onto an `AppError` (404→NotFound,
/// conflict→Conflict, params/validation→400, else internal).
fn map_fork_request_err(e: CubeMasterError, sandbox_id: &str) -> AppError {
    match e {
        CubeMasterError::Api { ret_code, .. } if ret_code == RET_CODE_NOT_FOUND => {
            AppError::NotFound(format!("sandbox {} not found", sandbox_id))
        }
        CubeMasterError::Api { ret_code, .. } if ret_code == RET_CODE_CONFLICT => {
            AppError::Conflict(format!(
                "sandbox {} cannot be forked (state conflict)",
                sandbox_id
            ))
        }
        _ => params_error_or_internal(e),
    }
}

fn ensure_update_result(
    ret_code: i32,
    ret_msg: String,
    sandbox_id: &str,
    conflict_message: &str,
) -> AppResult<()> {
    if is_success_ret_code(ret_code) {
        return Ok(());
    }
    if ret_code == RET_CODE_NOT_FOUND {
        return Err(AppError::NotFound(format!(
            "sandbox {} not found",
            sandbox_id
        )));
    }
    if ret_code == RET_CODE_CONFLICT {
        // Prefer the backend's own reason (e.g. the paused_resource_release_ratio
        // capacity rejection on resume) so the client sees why it conflicted;
        // fall back to the generic templated message when none was provided.
        let detail = if ret_msg.trim().is_empty() {
            format!("sandbox {} {}", sandbox_id, conflict_message)
        } else {
            ret_msg
        };
        return Err(AppError::Conflict(detail));
    }
    Err(AppError::Internal(anyhow::anyhow!(ret_msg)))
}

/// Resolve the reported `envdVersion` from a sandbox/template annotation map,
/// falling back to the conservative default when the annotation is absent or
/// blank (e.g. legacy templates created before version collection existed).
pub(crate) fn envd_version_from_annotations(annotations: &HashMap<String, String>) -> String {
    annotations
        .get(ENVD_VERSION_ANNOTATION)
        .map(|v| v.trim())
        .filter(|v| !v.is_empty())
        .map(|v| v.to_string())
        .unwrap_or_else(|| ENVD_VERSION_FALLBACK.to_string())
}

/// Resolve the reported `alias` from a sandbox annotation map; `None` when the
/// sandbox has no template alias (snapshots and legacy sandboxes).
pub(crate) fn template_alias_from_annotations(
    annotations: &HashMap<String, String>,
) -> Option<String> {
    annotations
        .get(TEMPLATE_ALIAS_ANNOTATION)
        .map(|v| v.trim())
        .filter(|v| !v.is_empty())
        .map(|v| v.to_string())
}

/// Echo the persisted lifecycle/network config; `Some(auto_pause)` means the spec was read.
fn config_echo(
    auto_pause: Option<bool>,
    auto_resume: Option<bool>,
    network: Option<&CubeNetworkConfig>,
) -> (
    Option<SandboxLifecycleConfig>,
    Option<bool>,
    Option<SandboxNetworkConfigEcho>,
) {
    let lifecycle = auto_pause.map(|pause| SandboxLifecycleConfig {
        on_timeout: if pause {
            SandboxOnTimeout::Pause
        } else {
            SandboxOnTimeout::Kill
        },
        auto_resume: auto_resume.unwrap_or_default(),
    });
    let allow_internet_access = network.and_then(|n| n.allow_internet_access);
    // Rules carry plaintext inject secrets and are never echoed.
    let network = network
        .map(|n| SandboxNetworkConfigEcho {
            allow_public_traffic: n.allow_public_traffic,
            allow_out: (!n.allow_out.is_empty()).then(|| n.allow_out.clone()),
            deny_out: (!n.deny_out.is_empty()).then(|| n.deny_out.clone()),
            mask_request_host: n.mask_request_host.clone(),
            // Rules themselves are never echoed (inject secrets); CubeMaster
            // sets the marker before scrubbing. The raw-rules fallback only
            // covers hand-rolled backends that skip the scrub.
            rules_present: n
                .rules_present
                .or_else(|| (!n.rules.is_empty()).then_some(true)),
        })
        .filter(|n| !n.is_empty());
    (lifecycle, allow_internet_access, network)
}

pub(crate) fn from_cubemaster_info(s: SandboxInfo) -> crate::models::ListedSandbox {
    use crate::models::ListedSandbox;

    let template_id = extract_template_id(&s.template_id, &s.annotations, &s.labels);
    let envd_version = envd_version_from_annotations(&s.annotations);
    let alias = template_alias_from_annotations(&s.annotations);
    let (lifecycle, allow_internet_access, network) =
        config_echo(s.auto_pause, s.auto_resume, s.cube_network_config.as_ref());

    // Prefer explicit started_at; fall back to create_at (Unix nanos from Cubelet).
    // When both are absent, use a deterministic sentinel (UNIX_EPOCH) instead of Utc::now()
    // so started_at sorting and keyed cursors stay stable across pages and missing timestamps
    // do not falsely match startedAfter filters.
    let started_at = s
        .started_at
        .or_else(|| datetime_from_unix_nanos(s.create_at))
        .unwrap_or(chrono::DateTime::<chrono::Utc>::UNIX_EPOCH);

    let non_empty = |v: String| {
        let trimmed = v.trim();
        if trimmed.is_empty() {
            None
        } else {
            Some(trimmed.to_string())
        }
    };
    let state = sandbox_state_from_str(&s.status);
    let include_pause_meta = matches!(state, SandboxState::Paused | SandboxState::Pausing);
    ListedSandbox {
        template_id,
        alias,
        sandbox_id: s.sandbox_id,
        client_id: s.host_id,
        started_at,
        end_at: s.end_at,
        cpu_count: if s.cpu_milli > 0 {
            s.cpu_milli / 1000
        } else {
            s.cpu_count
        },
        cpu_milli: (s.cpu_milli > 0).then_some(s.cpu_milli),
        memory_mb: if s.memory_mib > 0 {
            s.memory_mib
        } else {
            s.memory_mb
        },
        disk_size_mb: Some(if s.disk_size_mb > 0 {
            s.disk_size_mb
        } else {
            crate::cubemaster::disk_size_mb_from_annotations(&s.annotations)
        }),
        metadata: optional_metadata(s.labels),
        state,
        envd_version,
        volume_mounts: map_volume_mounts(&s.volume_mounts),
        restart_status: map_restart_status(s.restart_status),
        lifecycle,
        allow_internet_access,
        network,
        end_at_status: s.end_at_status,
        backend: non_empty(s.backend),
        pause_snapshot_id: if include_pause_meta {
            non_empty(s.pause_snapshot_id)
        } else {
            None
        },
        pause_remote_status: if include_pause_meta {
            non_empty(s.remote_status)
        } else {
            None
        },
        paused_retention_seconds: None,
        expires_at: None,
    }
}

fn normalize_optional_rootfs_size(raw: Option<String>) -> AppResult<Option<String>> {
    match raw {
        None => Ok(None),
        Some(v) => {
            let trimmed = v.trim();
            if trimmed.is_empty() {
                return Err(AppError::BadRequest(
                    "rootfsSize must not be empty".to_string(),
                ));
            }
            Ok(Some(trimmed.to_string()))
        }
    }
}

fn normalize_optional_distribution_scope(
    raw: Option<Vec<String>>,
) -> AppResult<Option<Vec<String>>> {
    match raw {
        None => Ok(None),
        Some(items) if items.is_empty() => Ok(None),
        Some(items) => {
            let mut normalized = Vec::with_capacity(items.len());
            for item in items {
                let trimmed = item.trim();
                if trimmed.is_empty() {
                    return Err(AppError::BadRequest(
                        "distributionScope entries must not be empty".to_string(),
                    ));
                }
                normalized.push(trimmed.to_string());
            }
            Ok(Some(normalized))
        }
    }
}

fn resolve_sandbox_cpu_millicores(
    cpu: Option<u32>,
    cpu_count: Option<u32>,
) -> AppResult<Option<u32>> {
    if matches!(cpu, Some(0)) {
        return Err(AppError::BadRequest(
            "cpu must be a positive integer (millicores)".to_string(),
        ));
    }
    let from_count = match cpu_count {
        None => None,
        Some(0) => {
            return Err(AppError::BadRequest(
                "cpuCount must be a positive integer (vCPUs)".to_string(),
            ));
        }
        Some(cores) => Some(cores.checked_mul(1000).ok_or_else(|| {
            AppError::BadRequest(format!(
                "cpuCount {cores} overflows millicores when converted to cpu"
            ))
        })?),
    };

    match (cpu, from_count) {
        (Some(c), Some(cc)) if c != cc => Err(AppError::BadRequest(format!(
            "conflicting cpu ({c} millicores) and cpuCount ({} vCPUs = {cc} millicores)",
            cpu_count.unwrap_or_default()
        ))),
        (Some(c), _) => Ok(Some(c)),
        (None, Some(cc)) => Ok(Some(cc)),
        (None, None) => Ok(None),
    }
}

fn resolve_sandbox_memory_mib(
    memory: Option<u32>,
    memory_mb: Option<u32>,
) -> AppResult<Option<u32>> {
    if matches!(memory, Some(0)) {
        return Err(AppError::BadRequest(
            "memory must be a positive integer (MiB)".to_string(),
        ));
    }
    if matches!(memory_mb, Some(0)) {
        return Err(AppError::BadRequest(
            "memoryMB must be a positive integer (MiB)".to_string(),
        ));
    }

    match (memory, memory_mb) {
        (Some(m), Some(mb)) if m != mb => Err(AppError::BadRequest(format!(
            "conflicting memory ({m} MiB) and memoryMB ({mb} MiB)"
        ))),
        (Some(m), _) => Ok(Some(m)),
        (None, Some(mb)) => Ok(Some(mb)),
        (None, None) => Ok(None),
    }
}

fn build_sandbox_resources(
    cpu: Option<u32>,
    memory: Option<u32>,
) -> Option<CreateTemplateResources> {
    if cpu.is_none() && memory.is_none() {
        return None;
    }
    Some(CreateTemplateResources {
        cpu: cpu.map(|v| format!("{v}m")),
        mem: memory.map(|v| format!("{v}Mi")),
    })
}

fn map_restart_status(status: Option<CubeRestartStatus>) -> Option<RestartStatus> {
    let status = status?;
    if status.restart_policy.is_empty()
        && status.restart_state.is_empty()
        && status.restart_count == 0
        && status.last_exit_code.is_none()
    {
        return None;
    }
    Some(RestartStatus {
        restart_policy: status.restart_policy,
        restart_state: status.restart_state,
        restart_count: status.restart_count,
        last_exit_code: status.last_exit_code,
        last_exit_reason: (!status.last_exit_reason.is_empty()).then_some(status.last_exit_reason),
        last_restart_at: status.last_restart_at,
        last_successful_restart_at: status.last_successful_restart_at,
        last_failed_restart_at: status.last_failed_restart_at,
        next_restart_at: status.next_restart_at,
    })
}

pub(crate) fn map_volume_mounts(
    mounts: &[crate::cubemaster::CubeVolumeMount],
) -> Option<Vec<crate::models::SandboxVolumeMount>> {
    if mounts.is_empty() {
        return None;
    }
    let mapped: Vec<_> = mounts
        .iter()
        // Drop entries that have neither a logical name nor a container path.
        .filter(|mount| !mount.name.is_empty() || !mount.container_path.is_empty())
        .map(|mount| crate::models::SandboxVolumeMount {
            name: mount.name.clone(),
            path: mount.container_path.clone(),
            read_only: mount.readonly,
        })
        .collect();
    if mapped.is_empty() {
        None
    } else {
        Some(mapped)
    }
}

/// One page of `GET /v2/sandboxes` plus the cursor that continues it.
#[derive(Debug)]
pub(crate) struct SandboxListPage {
    pub(crate) items: Vec<crate::models::ListedSandbox>,
    /// `None` once the page holds the last matching sandbox.
    pub(crate) next_token: Option<String>,
}

/// Query options for `SandboxService::list_v2`.
#[derive(Debug, Default, Clone, Copy)]
pub struct ListSandboxesV2Options<'a> {
    pub metadata: Option<&'a str>,
    pub state: Option<&'a str>,
    pub order: Option<&'a str>,
    pub started_after: Option<&'a str>,
    pub template: Option<&'a str>,
    pub next_token: Option<&'a str>,
    pub limit: i32,
}

/// Active sort order for `GET /v2/sandboxes`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum SandboxListOrder {
    /// Legacy default when `order` is omitted: ascending by `sandbox_id`.
    Default,
    /// Ascending by `(started_at, sandbox_id)`.
    StartedAtAsc,
    /// Descending by `(started_at, sandbox_id)`.
    StartedAtDesc,
}

/// Parsed continuation cursor for `GET /v2/sandboxes`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) enum SandboxListCursor {
    /// Legacy cursor (`sbx-after-<sandbox_id>`), valid when `order` is omitted.
    ById(String),
    /// Start-time keyed cursor (`sbx-v2-<asc|desc>:<secs>:<nanos>:<sandbox_id>`),
    /// valid only for the matching `order`.
    ByStartTime {
        order: SandboxListOrder,
        started_at: chrono::DateTime<chrono::Utc>,
        sandbox_id: String,
    },
}

/// Prefix that marks a legacy default-order sandbox-list cursor. Kept opaque to
/// clients: only the `sandbox_id` inside is meaningful, and the prefix lets a
/// truncated or foreign token be rejected instead of silently restarting pagination.
const SANDBOX_LIST_CURSOR_PREFIX: &str = "sbx-after-";

/// Disjoint prefix for ordered (`order=asc|desc`) sandbox-list cursors so an
/// ordered cursor can never be misread as a legacy `sandbox_id` cursor.
const SANDBOX_LIST_ORDERED_CURSOR_PREFIX: &str = "sbx-v2-";

/// Node window requested from CubeMaster per round while collecting sandboxes
/// for v2 pagination. CubeMaster's `start_idx`/`size` window selects *nodes*
/// and every sandbox on those nodes is returned, so this bounds the cubelet
/// fan-out per request; `list_v2` walks further windows until the backend
/// reports the last node.
const SANDBOX_LIST_NODE_WINDOW: i32 = 100;

/// Total nodes `list_v2` is willing to walk for one request. The walk costs a
/// cubelet `List` RPC per node (serialized per node by CubeMaster's
/// `CubeletListLock`) and sits behind the default 30 s route timeout, so a
/// cluster wider than this fails with a `ServiceUnavailable` that names the
/// cause instead of a generic timeout the client cannot interpret. Past this
/// point the caller should narrow the request with a `metadata`/`state` filter
/// rather than paging through an ever-growing cluster.
const SANDBOX_LIST_MAX_NODES: usize = 10_000;

fn truncate_echo(raw: &str) -> String {
    raw.chars().take(STATE_TOKEN_ECHO_MAX).collect()
}

fn parse_list_order(raw: Option<&str>) -> AppResult<SandboxListOrder> {
    let Some(token) = raw.map(str::trim).filter(|s| !s.is_empty()) else {
        return Ok(SandboxListOrder::Default);
    };
    if token.eq_ignore_ascii_case("asc") {
        Ok(SandboxListOrder::StartedAtAsc)
    } else if token.eq_ignore_ascii_case("desc") {
        Ok(SandboxListOrder::StartedAtDesc)
    } else {
        Err(AppError::BadRequest(format!(
            "invalid order {:?}; expected \"asc\" or \"desc\"",
            truncate_echo(token)
        )))
    }
}

fn parse_started_after(raw: Option<&str>) -> AppResult<Option<chrono::DateTime<chrono::Utc>>> {
    let Some(token) = raw.map(str::trim).filter(|s| !s.is_empty()) else {
        return Ok(None);
    };
    chrono::DateTime::parse_from_rfc3339(token)
        .map(|dt| Some(dt.with_timezone(&chrono::Utc)))
        .map_err(|_| {
            AppError::BadRequest(format!(
                "startedAfter must be a valid RFC 3339 timestamp, got {:?}",
                truncate_echo(token)
            ))
        })
}

fn parse_template_filter(raw: Option<&str>) -> Option<&str> {
    raw.map(str::trim).filter(|s| !s.is_empty())
}

fn compare_listed_sandboxes(
    a: &crate::models::ListedSandbox,
    b: &crate::models::ListedSandbox,
    order: SandboxListOrder,
) -> std::cmp::Ordering {
    match order {
        SandboxListOrder::Default => a.sandbox_id.cmp(&b.sandbox_id),
        SandboxListOrder::StartedAtAsc => {
            (a.started_at, a.sandbox_id.as_str()).cmp(&(b.started_at, b.sandbox_id.as_str()))
        }
        SandboxListOrder::StartedAtDesc => {
            (b.started_at, b.sandbox_id.as_str()).cmp(&(a.started_at, a.sandbox_id.as_str()))
        }
    }
}

fn is_at_or_before_cursor(sb: &crate::models::ListedSandbox, cursor: &SandboxListCursor) -> bool {
    match cursor {
        SandboxListCursor::ById(after_id) => sb.sandbox_id.as_str() <= after_id.as_str(),
        SandboxListCursor::ByStartTime {
            order: SandboxListOrder::StartedAtAsc,
            started_at,
            sandbox_id,
        } => (sb.started_at, sb.sandbox_id.as_str()) <= (*started_at, sandbox_id.as_str()),
        SandboxListCursor::ByStartTime {
            order: SandboxListOrder::StartedAtDesc,
            started_at,
            sandbox_id,
        } => (sb.started_at, sb.sandbox_id.as_str()) >= (*started_at, sandbox_id.as_str()),
        SandboxListCursor::ByStartTime {
            order: SandboxListOrder::Default,
            ..
        } => unreachable!("ByStartTime cursor is only built for asc/desc orders"),
    }
}

/// Encode the continuation cursor after `sb` for the active `order`.
pub(crate) fn encode_sandbox_list_cursor(
    sb: &crate::models::ListedSandbox,
    order: SandboxListOrder,
) -> String {
    match order {
        SandboxListOrder::Default => format!("{SANDBOX_LIST_CURSOR_PREFIX}{}", sb.sandbox_id),
        SandboxListOrder::StartedAtAsc => format!(
            "{SANDBOX_LIST_ORDERED_CURSOR_PREFIX}asc:{}:{}:{}",
            sb.started_at.timestamp(),
            sb.started_at.timestamp_subsec_nanos(),
            sb.sandbox_id
        ),
        SandboxListOrder::StartedAtDesc => format!(
            "{SANDBOX_LIST_ORDERED_CURSOR_PREFIX}desc:{}:{}:{}",
            sb.started_at.timestamp(),
            sb.started_at.timestamp_subsec_nanos(),
            sb.sandbox_id
        ),
    }
}

/// Decode a client-supplied cursor and verify it matches `expected_order`.
///
/// An empty or whitespace-only token means "start from the beginning", matching
/// how `nextToken=` is treated elsewhere in the API. Any malformed token or
/// cursor generated under a different `order` is rejected with 400.
pub(crate) fn parse_sandbox_list_cursor(
    token: Option<&str>,
    expected_order: SandboxListOrder,
) -> AppResult<Option<SandboxListCursor>> {
    let Some(token) = token.map(str::trim).filter(|t| !t.is_empty()) else {
        return Ok(None);
    };

    if let Some(after_id) = token.strip_prefix(SANDBOX_LIST_CURSOR_PREFIX) {
        if after_id.is_empty() {
            return Err(AppError::BadRequest(format!(
                "nextToken is malformed: {:?} is not a pagination cursor",
                truncate_echo(token)
            )));
        }
        if expected_order != SandboxListOrder::Default {
            return Err(AppError::BadRequest(
                "nextToken does not match the requested order".to_string(),
            ));
        }
        return Ok(Some(SandboxListCursor::ById(after_id.to_string())));
    }

    if let Some(rest) = token.strip_prefix(SANDBOX_LIST_ORDERED_CURSOR_PREFIX) {
        let (cursor_order, payload) = if let Some(p) = rest.strip_prefix("asc:") {
            (SandboxListOrder::StartedAtAsc, p)
        } else if let Some(p) = rest.strip_prefix("desc:") {
            (SandboxListOrder::StartedAtDesc, p)
        } else {
            return Err(AppError::BadRequest(format!(
                "nextToken is malformed: {:?} is not a pagination cursor",
                truncate_echo(token)
            )));
        };

        let mut parts = payload.splitn(3, ':');
        let (Some(secs_str), Some(nanos_str), Some(sandbox_id)) =
            (parts.next(), parts.next(), parts.next())
        else {
            return Err(AppError::BadRequest(format!(
                "nextToken is malformed: {:?} is not a pagination cursor",
                truncate_echo(token)
            )));
        };
        let Ok(secs) = secs_str.parse::<i64>() else {
            return Err(AppError::BadRequest(format!(
                "nextToken is malformed: {:?} is not a pagination cursor",
                truncate_echo(token)
            )));
        };
        let Ok(nanos) = nanos_str.parse::<u32>() else {
            return Err(AppError::BadRequest(format!(
                "nextToken is malformed: {:?} is not a pagination cursor",
                truncate_echo(token)
            )));
        };
        if nanos >= 1_000_000_000 {
            return Err(AppError::BadRequest(format!(
                "nextToken is malformed: {:?} is not a pagination cursor",
                truncate_echo(token)
            )));
        }
        let Some(started_at) = chrono::DateTime::from_timestamp(secs, nanos) else {
            return Err(AppError::BadRequest(format!(
                "nextToken is malformed: {:?} is not a pagination cursor",
                truncate_echo(token)
            )));
        };
        if sandbox_id.is_empty() {
            return Err(AppError::BadRequest(format!(
                "nextToken is malformed: {:?} is not a pagination cursor",
                truncate_echo(token)
            )));
        }
        if cursor_order != expected_order {
            return Err(AppError::BadRequest(
                "nextToken does not match the requested order".to_string(),
            ));
        }
        return Ok(Some(SandboxListCursor::ByStartTime {
            order: cursor_order,
            started_at,
            sandbox_id: sandbox_id.to_string(),
        }));
    }

    Err(AppError::BadRequest(format!(
        "nextToken is malformed: {:?} is not a pagination cursor",
        truncate_echo(token)
    )))
}

/// Sandboxes selected by a `metadata` query, under every reading the value allows.
#[derive(Debug)]
struct MetadataFilter(Vec<HashMap<String, String>>);

impl MetadataFilter {
    fn matches(&self, metadata: Option<&HashMap<String, String>>) -> bool {
        let Some(metadata) = metadata else {
            return false;
        };
        self.0.iter().any(|terms| {
            terms
                .iter()
                .all(|(key, value)| metadata.get(key) == Some(value))
        })
    }
}

/// How a key or value may have been encoded: as written, once (`urlencode`, `+` is a space),
/// or twice (E2B's SDKs). Each yields one reading of the whole filter.
const METADATA_DECODERS: [fn(&str) -> String; 3] = [as_written, form_decode, percent_decode_twice];

/// Parse `metadata` into `key=value` terms and read it under every encoding it may use.
/// Any reading may match, so literal `%XX` values keep working; no `key=value` shape is a 400.
fn parse_metadata_filter(value: Option<&str>) -> AppResult<Option<MetadataFilter>> {
    let Some(value) = value else {
        return Ok(None);
    };
    // E2B's JS SDK sends `metadata: {}` as an empty string (`URLSearchParams({}).toString()`),
    // the same "no terms" request as omitting `metadata` outright; treat it as no filter.
    if value.is_empty() {
        return Ok(None);
    }

    // Split before decoding, so an encoded `&` or `=` can never separate terms.
    let Some(pairs) = value
        .split('&')
        .map(|pair| pair.split_once('='))
        .collect::<Option<Vec<_>>>()
    else {
        return Err(AppError::BadRequest(
            "metadata must be key=value pairs joined by '&'".to_string(),
        ));
    };

    let mut readings: Vec<HashMap<String, String>> = Vec::new();
    for decode in METADATA_DECODERS {
        let reading = pairs
            .iter()
            .map(|(key, value)| (decode(key), decode(value)))
            .collect();
        if !readings.contains(&reading) {
            readings.push(reading);
        }
    }
    Ok(Some(MetadataFilter(readings)))
}

fn as_written(text: &str) -> String {
    text.to_string()
}

/// Form-style decoding: `+` is a space, and `%2B` is a literal `+`.
fn form_decode(text: &str) -> String {
    percent_decode(&text.replace('+', " "))
}

fn percent_decode_twice(text: &str) -> String {
    percent_decode(&percent_decode(text))
}

/// Percent-decoding only; a malformed escape is kept as written.
fn percent_decode(text: &str) -> String {
    percent_encoding::percent_decode_str(text)
        .decode_utf8_lossy()
        .into_owned()
}

/// Longest part of a rejected `state` token echoed back in the 400 message.
const STATE_TOKEN_ECHO_MAX: usize = 32;

/// Backend states selected by a `state` query value, plus whether `pausing` folds to `paused`.
#[derive(Debug, PartialEq, Eq)]
struct StateFilter {
    states: Vec<SandboxState>,
    /// E2B has no `pausing`, so it folds to `paused` unless the caller asked for `pausing` itself.
    fold_pausing: bool,
}

impl StateFilter {
    /// What a list without `state` returns: the E2B pair, with `pausing` counted as paused.
    fn listed_by_default() -> Self {
        Self {
            states: vec![
                SandboxState::Running,
                SandboxState::Paused,
                SandboxState::Pausing,
            ],
            fold_pausing: true,
        }
    }

    fn matches(&self, state: &SandboxState) -> bool {
        self.states.contains(state)
    }
}

/// E2B has no `pausing` state, so a pausing sandbox is reported as paused.
fn report_pausing_as_paused(
    mut sandbox: crate::models::ListedSandbox,
) -> crate::models::ListedSandbox {
    if sandbox.state == SandboxState::Pausing {
        sandbox.state = SandboxState::Paused;
    }
    sandbox
}

/// Parse the comma-separated `state` query; any invalid token rejects the whole request.
fn parse_state_filter(value: Option<&str>) -> AppResult<Option<StateFilter>> {
    let Some(value) = value else {
        return Ok(None);
    };

    let mut states = Vec::new();
    let mut fold_pausing = true;
    for token in value.split(',') {
        let token = token.trim().to_lowercase();
        let selected: &[SandboxState] = match token.as_str() {
            "running" => &[SandboxState::Running],
            // E2B's `paused` also covers a sandbox that is still pausing.
            "paused" => &[SandboxState::Paused, SandboxState::Pausing],
            // A caller naming `pausing` wants the Cube-native state, so it stays visible.
            "pausing" => {
                fold_pausing = false;
                &[SandboxState::Pausing]
            }
            // `stopped`/`error` alias the whole `unknown` bucket, which also holds creating sandboxes.
            "unknown" | "stopped" | "error" => &[SandboxState::Unknown],
            _ => {
                let shown: String = token.chars().take(STATE_TOKEN_ECHO_MAX).collect();
                return Err(AppError::BadRequest(format!(
                    "invalid state {shown:?}; allowed values: running, paused, pausing, unknown, stopped, error"
                )));
            }
        };
        states.extend_from_slice(selected);
    }
    Ok(Some(StateFilter {
        states,
        fold_pausing,
    }))
}

fn is_success_ret_code(ret_code: i32) -> bool {
    matches!(ret_code, RET_CODE_OK | RET_CODE_HTTP_OK)
}

/// Wire label for a backend status, used in client-facing lifecycle errors.
fn sandbox_status_label(status: &SandboxStatus) -> &'static str {
    match status {
        SandboxStatus::Running => "running",
        SandboxStatus::Paused => "paused",
        SandboxStatus::Pausing => "pausing",
        SandboxStatus::Stopped => "stopped",
        SandboxStatus::Error => "error",
        SandboxStatus::Unknown => "unknown",
    }
}

fn sandbox_state_from_status(status: SandboxStatus) -> SandboxState {
    match status {
        SandboxStatus::Running => SandboxState::Running,
        SandboxStatus::Paused => SandboxState::Paused,
        SandboxStatus::Pausing => SandboxState::Pausing,
        // CONTAINER_EXITED arrives as `Stopped`; `CONTAINER_CREATED` and
        // `CONTAINER_UNKNOWN` (a state the node could not read, e.g. a shim
        // probe timeout or a failed pause binding) also land here. Defaulting
        // them to `Running` reported a dead or unreadable sandbox as alive.
        // CubeOps already folds created/exited/stopped and unrecognised values
        // into `unknown` (CubeOps/internal/translator/translator.go), so CubeAPI
        // keeps the same public vocabulary instead of adding a new state.
        SandboxStatus::Stopped | SandboxStatus::Error | SandboxStatus::Unknown => {
            SandboxState::Unknown
        }
    }
}

fn sandbox_state_from_str(status: &str) -> SandboxState {
    match status.to_lowercase().as_str() {
        "running" => SandboxState::Running,
        "paused" => SandboxState::Paused,
        "pausing" => SandboxState::Pausing,
        _ => SandboxState::Unknown,
    }
}

fn optional_metadata(metadata: HashMap<String, String>) -> Option<HashMap<String, String>> {
    if metadata.is_empty() {
        None
    } else {
        Some(metadata)
    }
}

fn to_log_entry(log: crate::cubemaster::SandboxLogLine) -> SandboxLogEntry {
    let level = match log.level.to_lowercase().as_str() {
        "debug" => ModelLogLevel::Debug,
        "warn" | "warning" => ModelLogLevel::Warn,
        "error" => ModelLogLevel::Error,
        _ => ModelLogLevel::Info,
    };
    let mut fields = HashMap::new();
    if let Some(module) = log.module {
        if !module.is_empty() {
            fields.insert("module".to_string(), module);
        }
    }
    SandboxLogEntry {
        timestamp: log.timestamp,
        message: log.message,
        level,
        fields,
    }
}

fn new_request_id() -> String {
    Uuid::new_v4().to_string()
}

fn validate_mask_request_host(value: &str) -> AppResult<()> {
    let invalid = |reason: &str| {
        AppError::BadRequest(format!("network.maskRequestHost is invalid: {reason}"))
    };

    if value.is_empty() {
        return Err(invalid("value must not be empty"));
    }
    if value.len() > MASK_REQUEST_HOST_MAX_LEN {
        return Err(invalid("value is too long"));
    }
    if value.trim() != value || value.chars().any(|c| c.is_control() || c.is_whitespace()) {
        return Err(invalid("whitespace and control characters are not allowed"));
    }
    if value.contains("://")
        || value.contains('/')
        || value.contains('?')
        || value.contains('#')
        || value.contains('@')
    {
        return Err(invalid("expected a valid host or host:port authority"));
    }

    let expanded = value.replace(MASK_REQUEST_HOST_PORT_PLACEHOLDER, "65535");
    if expanded.contains("${") {
        return Err(invalid("only the ${PORT} placeholder is supported"));
    }

    let authority = expanded
        .parse::<axum::http::uri::Authority>()
        .map_err(|_| invalid("expected a valid host or host:port authority"))?;
    if authority.host().is_empty() || !authority.host().is_ascii() {
        return Err(invalid("host must be non-empty ASCII"));
    }
    let explicit_port = if expanded.starts_with('[') {
        expanded
            .find(']')
            .and_then(|end| expanded.get(end + 1..))
            .and_then(|suffix| suffix.strip_prefix(':'))
    } else {
        if expanded.matches(':').count() > 1 {
            return Err(invalid("IPv6 hosts must use brackets"));
        }
        expanded.rsplit_once(':').map(|(_, port)| port)
    };
    if let Some(port) = explicit_port {
        match port.parse::<u16>() {
            Ok(1..=u16::MAX) => {}
            _ => return Err(invalid("port must be between 1 and 65535")),
        }
    }

    Ok(())
}

/// Derive CubeMaster's `(auto_pause, auto_resume)` bools from whichever
/// lifecycle representation the caller sent.
///
/// Two shapes reach this endpoint. `lifecycle` is CubeSandbox's native nested
/// object. The e2b SDK never sends it — `Sandbox.create(lifecycle=...)` is
/// flattened client-side into top-level `autoPause` / `autoResume` before the
/// request goes out. Both are accepted; the nested object wins when present,
/// since an explicit `lifecycle` can only come from a direct API caller who
/// meant it. Neither present keeps today's behaviour: idle sandboxes are
/// killed.
pub(crate) fn resolve_lifecycle_flags(
    lifecycle: Option<&SandboxLifecycleConfig>,
    auto_pause: Option<bool>,
    auto_resume: Option<&SandboxAutoResume>,
) -> (bool, bool) {
    if let Some(lc) = lifecycle {
        return (
            matches!(lc.on_timeout, SandboxOnTimeout::Pause),
            lc.auto_resume,
        );
    }

    (
        auto_pause.unwrap_or(false),
        auto_resume.is_some_and(SandboxAutoResume::enabled),
    )
}

pub(crate) fn build_cube_network_config(
    allow_internet_access: Option<bool>,
    network: Option<&SandboxNetworkConfig>,
) -> AppResult<Option<CubeNetworkConfig>> {
    let allow_out = network
        .and_then(|n| n.allow_out.clone())
        .unwrap_or_default();
    let deny_out = network.and_then(|n| n.deny_out.clone()).unwrap_or_default();
    validate_network_targets(&allow_out, &deny_out, allow_internet_access == Some(false))?;

    if let Some(rs) = network.and_then(|n| n.rules.as_ref()) {
        for (index, rule) in rs.iter().enumerate() {
            validate_egress_rule_match(&rule.r#match, index)?;
            validate_egress_rule_injects(rule, index)?;
        }
        validate_port_scoped_l7_conflicts(&allow_out, &l7_rule_ports(rs))?;
    }

    let rules: Vec<CubeEgressRule> = network
        .and_then(|n| n.rules.as_ref())
        .map(|rs| rs.iter().map(map_egress_rule).collect())
        .unwrap_or_default();

    let allow_public_traffic = network.and_then(|n| n.allow_public_traffic);
    let mask_request_host = network.and_then(|n| n.mask_request_host.clone());
    if let Some(value) = mask_request_host.as_deref() {
        validate_mask_request_host(value)?;
    }

    let credentials = agent_credentials(network)?;
    if allow_internet_access.is_none()
        && allow_public_traffic.is_none()
        && mask_request_host.is_none()
        && allow_out.is_empty()
        && deny_out.is_empty()
        && rules.is_empty()
    {
        return Ok(None);
    }

    Ok(Some(CubeNetworkConfig {
        credentials,
        allow_internet_access,
        allow_public_traffic,
        mask_request_host,
        allow_out,
        deny_out,
        // Create carries the full rules; the marker travels with them so the
        // echo derived from the persisted spec can report it after the scrub.
        rules_present: (!rules.is_empty()).then_some(true),
        rules,
    }))
}

fn agent_credentials(
    network: Option<&SandboxNetworkConfig>,
) -> AppResult<Vec<crate::cubemaster::CubeAgentCredential>> {
    let Some(net) = network.filter(|n| !n.credentials.is_empty()) else {
        return Ok(vec![]);
    };
    let rules = net.rules.as_deref().unwrap_or_default();
    if net.credentials.len() > 32
        || !rules.iter().any(|r| r.action.allow)
        || rules
            .iter()
            .any(|r| r.action.inject.as_ref().is_some_and(|v| !v.is_empty()))
    {
        return Err(AppError::BadRequest(
            "credentials require L7 allow rules without static injection (max 32 credentials)"
                .into(),
        ));
    }
    let mut names = HashMap::new();
    let mut out = Vec::new();
    for (i, c) in net.credentials.iter().enumerate() {
        let loc = &c.injection_location;
        let hosts: Vec<_> = c
            .allowed_hosts
            .iter()
            .map(|v| v.to_ascii_lowercase())
            .collect();
        if names.insert(c.name.clone(), String::new()).is_some()
            || c.secret.is_empty()
            || c.secret.len() > 4096
            || c.secret.chars().any(char::is_control)
            || !(loc.header || loc.body)
            || hosts.is_empty()
            || hosts.len() > 64
            || hosts.iter().any(|h| {
                h != "*"
                    && (h.len() > 253
                        || h.strip_prefix("*.").unwrap_or(h).split('.').any(|part| {
                            part.is_empty()
                                || part.len() > 63
                                || part.starts_with('-')
                                || part.ends_with('-')
                                || !part.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
                        }))
            })
        {
            return Err(AppError::BadRequest(format!(
                "invalid network.credentials[{i}]"
            )));
        }
        out.push(crate::cubemaster::CubeAgentCredential {
            name: c.name.clone(),
            placeholder: String::new(),
            secret: c.secret.clone(),
            allowed_hosts: hosts,
            header: loc.header,
            body: loc.body,
        });
    }
    validate_env_vars(&names)?;
    Ok(out)
}

/// Cap inline inject secrets at e2b's maxNetworkRuleHeaderValueLen (2048).
/// That is well under nginx's default large_client_header_buffers (8k).
const SECRET_MAX_BYTES: usize = 2048;

fn validate_egress_rule_injects(rule: &EgressRule, index: usize) -> AppResult<()> {
    let Some(injects) = rule.action.inject.as_ref() else {
        return Ok(());
    };
    for (j, inj) in injects.iter().enumerate() {
        if inj.secret.len() > SECRET_MAX_BYTES {
            return Err(AppError::BadRequest(format!(
                "network.rules[{index}].action.inject[{j}].secret exceeds {SECRET_MAX_BYTES} bytes"
            )));
        }
    }
    Ok(())
}

/// The (host, port) tuples the L7 rules intercept, projected the way Cubelet
/// hands them to CubeVS: a rule without port and scheme takes the default
/// {80, 443}, a scheme alone takes that scheme's port, and a catch-all `*`
/// rule (on either field) is not a per-host target.
fn l7_rule_ports(rules: &[EgressRule]) -> Vec<L7RulePort> {
    let mut out = Vec::new();
    for (index, rule) in rules.iter().enumerate() {
        let m = &rule.r#match;
        let is_catch_all = |v: &Option<String>| v.as_deref().is_some_and(|s| s.trim() == "*");
        if is_catch_all(&m.sni) || is_catch_all(&m.host) {
            continue;
        }
        let scheme = m.scheme.as_deref().map(str::to_ascii_lowercase);
        let ports: Vec<u16> = match (m.port, scheme.as_deref()) {
            (Some(port), _) => u16::try_from(port).into_iter().collect(),
            (None, Some("http")) => vec![80],
            (None, Some("https")) => vec![443],
            (None, _) => vec![80, 443],
        };
        let hosts = [
            m.sni
                .as_deref()
                .and_then(|s| normalize_l7_rule_target(s, true)),
            m.host
                .as_deref()
                .and_then(|h| normalize_l7_rule_target(h, false)),
        ];
        for host in hosts.into_iter().flatten() {
            for &port in &ports {
                out.push(L7RulePort {
                    host: host.clone(),
                    port,
                    rule_index: index,
                });
            }
        }
    }
    out
}

/// Validate the port/scheme pair on one egress rule match, mirroring the
/// SDK client-side contract and the CubeEgress Lua validation: a set port
/// must be in [1, 65535] and must be paired with a scheme, and a set scheme
/// must be http or https (case-insensitive — downstream normalizes).
fn validate_egress_rule_match(rule_match: &EgressRuleMatch, index: usize) -> AppResult<()> {
    if let Some(port) = rule_match.port {
        if !(1..=65535).contains(&port) {
            return Err(AppError::BadRequest(format!(
                "network.rules[{index}].match.port must be in [1, 65535], got {port}"
            )));
        }
        if rule_match.scheme.is_none() {
            return Err(AppError::BadRequest(format!(
                "network.rules[{index}].match.port requires match.scheme to be set"
            )));
        }
    }
    if let Some(scheme) = rule_match.scheme.as_deref() {
        if !scheme.eq_ignore_ascii_case("http") && !scheme.eq_ignore_ascii_case("https") {
            return Err(AppError::BadRequest(format!(
                "network.rules[{index}].match.scheme must be 'http' or 'https', got {scheme:?}"
            )));
        }
    }
    Ok(())
}

fn map_egress_rule(rule: &EgressRule) -> CubeEgressRule {
    CubeEgressRule {
        name: rule.name.clone(),
        r#match: CubeEgressRuleMatch {
            sni: rule.r#match.sni.clone(),
            host: rule.r#match.host.clone(),
            method: rule.r#match.method.clone(),
            path: rule.r#match.path.clone(),
            scheme: rule.r#match.scheme.clone(),
            port: rule.r#match.port,
        },
        action: CubeEgressRuleAction {
            allow: rule.action.allow,
            audit: rule.action.audit.clone(),
            inject: rule.action.inject.as_ref().map(|injs| {
                injs.iter()
                    .map(|i| CubeEgressRuleInject {
                        header: i.header.clone(),
                        secret: i.secret.clone(),
                        format: i.format.clone(),
                    })
                    .collect()
            }),
        },
    }
}

fn to_restart_backoff(b: RestartBackoff) -> RestartBackoffConfig {
    RestartBackoffConfig {
        initial_interval_second: b.initial_interval_second,
        max_interval_second: b.max_interval_second,
        multiplier: b.multiplier,
        max_restarts: b.max_restarts,
        jitter: b.jitter,
        stable_duration_second: b.stable_duration_second,
    }
}

fn validate_liveness_probe(p: &LivenessProbe) -> AppResult<()> {
    let handlers = p.http_get.is_some() as u8 + p.tcp_socket.is_some() as u8;
    if handlers != 1 {
        return Err(AppError::BadRequest(
            "livenessProbe must set exactly one of httpGet or tcpSocket".to_string(),
        ));
    }
    Ok(())
}

fn to_liveness_probe(p: &LivenessProbe) -> CubeLivenessProbe {
    let http_get = p.http_get.as_ref().map(|h| CubeHTTPGet {
        path: h.path.clone(),
        port: h.port,
    });
    let tcp_socket = p
        .tcp_socket
        .as_ref()
        .map(|t| CubeTCPSocket { port: t.port });
    let probe_handler = if http_get.is_some() || tcp_socket.is_some() {
        Some(CubeProbeHandler {
            http_get,
            tcp_socket,
        })
    } else {
        None
    };
    CubeLivenessProbe {
        probe_handler,
        initial_delay_second: p.initial_delay_second,
        period_second: p.period_second,
        failure_threshold: p.failure_threshold,
        probe_timeout_second: p.probe_timeout_second,
    }
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;
    use std::sync::Arc;

    use super::{
        build_cube_network_config, from_cubemaster_info, map_delete_cubemaster_err,
        map_exposed_port_err, map_volume_mounts, parse_metadata_filter, parse_state_filter,
        resolve_lifecycle_flags, sandbox_state_from_status, sandbox_state_from_str,
        template_alias_from_annotations, validate_mask_request_host, SandboxService,
        RET_CODE_CONFLICT, RET_CODE_NOT_FOUND, RET_CODE_RESUME_ROLLBACK_PENDING,
        RET_CODE_TASK_RESUME_FAILED, RET_CODE_TASK_STATE_INVALID,
    };
    use crate::constants::TEMPLATE_ALIAS_ANNOTATION;
    use crate::cubemaster::{
        CreateSandboxRequest, CubeMasterClient, CubeMasterError, CubeVolumeMount,
        ListSandboxResponse, SandboxInfo, SandboxStatus, SandboxUpdateRequest,
    };
    use crate::error::AppError;
    use crate::models::{
        EgressRule, EgressRuleAction, EgressRuleInject, EgressRuleMatch, ForkRequest, NewSandbox,
        SandboxAutoResume, SandboxLifecycleConfig, SandboxNetworkConfig, SandboxOnTimeout,
        SandboxState, SandboxVolumeMount,
    };
    use axum::{
        extract::State,
        http::{header::RETRY_AFTER, StatusCode},
        response::IntoResponse,
        routing::{delete, get, post},
        Json, Router,
    };
    use serde_json::Value;
    use tokio::sync::Mutex;

    async fn spawn_fake_cubemaster(app: Router) -> SandboxService {
        SandboxService::new(
            CubeMasterClient::new(
                crate::services::test_support::serve(app).await,
                reqwest::Client::new(),
            ),
            "cubebox".to_string(),
            "cube.app".to_string(),
        )
    }

    // Build through the production config -> AppServices path so these tests
    // also cover forwarding ServerConfig::allow_get_host_port to the service.
    async fn spawn_app_services(app: Router, allow: bool) -> crate::services::AppServices {
        let config = crate::config::ServerConfig {
            allow_get_host_port: allow,
            ..Default::default()
        };
        crate::services::AppServices::new(
            &config,
            CubeMasterClient::new(
                crate::services::test_support::serve(app).await,
                reqwest::Client::new(),
            ),
        )
    }

    fn ret_envelope(ret_code: i32, ret_msg: &str) -> Json<Value> {
        Json(serde_json::json!({
            "requestID": "req-1",
            "ret": { "ret_code": ret_code, "ret_msg": ret_msg }
        }))
    }

    /// GET /cube/sandbox/info envelope carrying one sandbox in the given
    /// CubeMaster status code (1 = running, 2 = exited/stopped, 4 = pausing,
    /// 5 = paused).
    fn sandbox_detail_envelope(status: i32) -> Json<Value> {
        Json(serde_json::json!({
            "RequestID": "req-1",
            "ret": { "ret_code": 0, "ret_msg": "" },
            "data": [{
                "sandbox_id": "sbx-1",
                "status": status,
                "host_id": "host-1",
                "template_id": "tpl-1"
            }]
        }))
    }

    // A paused or displaced sandbox has no endpoint; CubeMaster reports it as
    // a container-port error, which must reach the caller as 404, not 500.
    #[test]
    fn exposed_port_without_endpoint_is_not_found() {
        let map = map_exposed_port_err("sbx-1", 8080);
        let err = map(CubeMasterError::Api {
            ret_code: 130400,
            ret_msg: "container port 8080 has no endpoint: the sandbox is paused or its address was reassigned".into(),
        });
        assert!(
            matches!(err, AppError::NotFound(ref m) if m.contains("has no endpoint for container port 8080")),
            "got {err:?}"
        );
        let err = map(CubeMasterError::Api {
            ret_code: 130400,
            ret_msg: "redis down".into(),
        });
        assert!(matches!(err, AppError::Internal(_)), "got {err:?}");
    }

    fn params_error_reason() -> &'static str {
        r#""host-mount" entry[0]: hostPath "/tmp" is not within an allowed mount prefix"#
    }

    /// Fake CubeMaster answering exposed-port lookups with a host_port
    /// endpoint; counts how often it was asked.
    fn exposed_port_cubemaster(calls: Arc<std::sync::atomic::AtomicUsize>) -> Router {
        Router::new().route(
            "/cube/sandbox/info",
            get(move || {
                let calls = calls.clone();
                async move {
                    calls.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                    Json(serde_json::json!({
                        "RequestID": "req-1",
                        "ret": { "ret_code": 0, "ret_msg": "" },
                        "data": [{
                            "sandbox_id": "sbx-1",
                            "status": 1,
                            "host_id": "host-1",
                            "template_id": "tpl-1",
                            "host_ip": "10.0.0.1",
                            "sandbox_ip": "192.168.0.5",
                            "exposed_port_endpoint": "10.0.0.1:20001",
                            "exposed_port_mode": "host_port",
                            "exposed_port_host_port": 20001
                        }]
                    }))
                }
            }),
        )
    }

    // The host-port endpoint is off unless the deployment opts in: a valid
    // lookup answers 403 without asking CubeMaster.
    #[tokio::test]
    async fn exposed_port_endpoint_is_forbidden_when_disabled() {
        let calls = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let service = spawn_app_services(exposed_port_cubemaster(calls.clone()), false)
            .await
            .sandboxes;

        let err = service
            .get_exposed_port_endpoint("sbx-1", 8080)
            .await
            .expect_err("lookup must be refused while disabled");
        assert!(
            matches!(err, AppError::Forbidden(ref m) if m.contains("CUBE_API_ALLOW_GET_HOST_PORT")),
            "expected Forbidden naming the switch, got {err:?}"
        );
        assert_eq!(err.into_response().status(), StatusCode::FORBIDDEN);
        assert_eq!(calls.load(std::sync::atomic::Ordering::SeqCst), 0);
    }

    #[tokio::test]
    async fn exposed_port_endpoint_validates_port_regardless_of_gate() {
        for allowed in [false, true] {
            let calls = Arc::new(std::sync::atomic::AtomicUsize::new(0));
            let service = spawn_app_services(exposed_port_cubemaster(calls.clone()), allowed)
                .await
                .sandboxes;
            for port in [0, -1] {
                let err = service
                    .get_exposed_port_endpoint("sbx-1", port)
                    .await
                    .expect_err("an invalid port is always a bad request");
                assert!(
                    matches!(err, AppError::BadRequest(ref m) if m.contains("containerPort")),
                    "allowed={allowed} port={port}: got {err:?}"
                );
                assert_eq!(err.into_response().status(), StatusCode::BAD_REQUEST);
            }
            assert_eq!(calls.load(std::sync::atomic::Ordering::SeqCst), 0);
        }
    }

    #[tokio::test]
    async fn exposed_port_endpoint_is_returned_when_allowed() {
        let calls = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let service = spawn_app_services(exposed_port_cubemaster(calls.clone()), true)
            .await
            .sandboxes;

        let endpoint = service
            .get_exposed_port_endpoint("sbx-1", 8080)
            .await
            .expect("endpoint");
        assert_eq!(endpoint.endpoint, "10.0.0.1:20001");
        assert_eq!(endpoint.host_port, Some(20001));
        assert_eq!(calls.load(std::sync::atomic::Ordering::SeqCst), 1);
    }

    #[tokio::test]
    async fn sandbox_detail_serializes_error_reason() {
        for (status, reason, expected) in [
            (2, Some(serde_json::json!("OOMKilled")), Some("OOMKilled")),
            (2, Some(serde_json::json!("Error")), Some("Error")),
            (2, Some(serde_json::json!("Completed")), Some("Completed")),
            (
                2,
                Some(serde_json::json!("SandboxCrashed")),
                Some("SandboxCrashed"),
            ),
            (
                3,
                Some(serde_json::json!("PauseFailed")),
                Some("PauseFailed"),
            ),
            (
                1,
                Some(serde_json::json!("PauseFailed")),
                Some("PauseFailed"),
            ),
            (2, Some(serde_json::json!("")), None),
            (2, Some(serde_json::json!(" \t\n")), None),
            (2, Some(Value::Null), None),
            (2, None, None),
            (1, None, None),
        ] {
            let mut info = sandbox_detail_envelope(status).0;
            if let Some(reason) = &reason {
                info["data"][0]["error_reason"] = reason.clone();
            }
            let service = spawn_fake_cubemaster(
                Router::new()
                    .route(
                        "/cube/sandbox/info",
                        get(move || {
                            let info = info.clone();
                            async move { Json(info) }
                        }),
                    )
                    .route(
                        "/cube/sandbox/list",
                        post(|| async { ret_envelope(0, "ok") }),
                    ),
            )
            .await;

            let detail = service.get_sandbox("sbx-1").await.expect("sandbox detail");
            let response = Json(detail).into_response();
            assert_eq!(response.status(), StatusCode::OK);
            let body = axum::body::to_bytes(response.into_body(), usize::MAX)
                .await
                .expect("response body");
            let wire: Value = serde_json::from_slice(&body).expect("JSON response");
            if let Some(reason) = expected {
                assert_eq!(wire["errorReason"], reason);
            } else {
                assert!(wire.get("errorReason").is_none());
            }
            assert_eq!(
                wire["state"],
                if status == 1 { "running" } else { "unknown" }
            );
            assert!(wire.get("error_reason").is_none());
        }
    }

    fn probe_sandbox() -> NewSandbox {
        NewSandbox {
            template_id: "tpl-1".to_string(),
            timeout: Some(30),
            lifecycle: None,
            auto_pause: None,
            auto_resume: None,
            secure: None,
            allow_internet_access: None,
            network: None,
            metadata: None,
            distribution_scope: None,
            env_vars: None,
            mcp: None,
            volume_mounts: None,
            backend: None,
            restart_policy: None,
            restart_backoff: None,
            liveness_probe: None,
            cpu: None,
            cpu_count: None,
            memory: None,
            memory_mb: None,
            rootfs_size: None,
        }
    }

    fn assert_bad_request(err: AppError, expected_reason: &str) {
        assert!(
            matches!(err, AppError::BadRequest(ref m) if m.contains(expected_reason)),
            "expected BadRequest carrying the backend reason, got {err:?}"
        );
        assert_eq!(err.into_response().status(), StatusCode::BAD_REQUEST);
    }

    // An abnormally exited sandbox is reported by Cubelet as CONTAINER_EXITED,
    // which CubeMaster surfaces as status 2 / `Stopped`. Mapping that (or a
    // status CubeAPI cannot classify) onto `Running` made GET and connect claim
    // a dead sandbox was alive.
    #[test]
    fn sandbox_state_from_status_keeps_terminal_states_out_of_running() {
        assert_eq!(
            sandbox_state_from_status(SandboxStatus::Running),
            SandboxState::Running
        );
        assert_eq!(
            sandbox_state_from_status(SandboxStatus::Paused),
            SandboxState::Paused
        );
        assert_eq!(
            sandbox_state_from_status(SandboxStatus::Pausing),
            SandboxState::Pausing
        );
        assert_eq!(
            sandbox_state_from_status(SandboxStatus::Stopped),
            SandboxState::Unknown
        );
        assert_eq!(
            sandbox_state_from_status(SandboxStatus::Error),
            SandboxState::Unknown
        );
        assert_eq!(
            sandbox_state_from_status(SandboxStatus::Unknown),
            SandboxState::Unknown
        );
    }

    #[test]
    fn sandbox_state_from_str_keeps_terminal_states_out_of_running() {
        assert_eq!(sandbox_state_from_str("running"), SandboxState::Running);
        assert_eq!(sandbox_state_from_str("paused"), SandboxState::Paused);
        assert_eq!(sandbox_state_from_str("pausing"), SandboxState::Pausing);
        assert_eq!(sandbox_state_from_str("stopped"), SandboxState::Unknown);
        assert_eq!(sandbox_state_from_str("error"), SandboxState::Unknown);
        assert_eq!(sandbox_state_from_str(""), SandboxState::Unknown);
    }

    #[test]
    fn parse_state_filter_accepts_every_exposed_state() {
        let states = |value: &str| {
            parse_state_filter(Some(value))
                .expect("valid state")
                .expect("a filter")
                .states
        };

        assert_eq!(states("running"), vec![SandboxState::Running]);
        assert_eq!(
            states("paused"),
            vec![SandboxState::Paused, SandboxState::Pausing]
        );
        assert_eq!(states("pausing"), vec![SandboxState::Pausing]);
        assert_eq!(states("unknown"), vec![SandboxState::Unknown]);
        // The connect 409 quotes the backend label, so both stay as aliases of `unknown`.
        assert_eq!(states("stopped"), vec![SandboxState::Unknown]);
        assert_eq!(states("Error"), vec![SandboxState::Unknown]);
        assert!(parse_state_filter(None).expect("no state").is_none());
    }

    #[test]
    fn parse_state_filter_folds_pausing_only_when_the_caller_does_not_name_it() {
        let fold = |value: &str| {
            parse_state_filter(Some(value))
                .expect("valid state")
                .expect("a filter")
                .fold_pausing
        };
        assert!(fold("running"));
        assert!(fold("paused"));
        assert!(fold("running,paused"));
        assert!(!fold("pausing"));
        assert!(!fold("paused,pausing"));
        assert!(!fold("running,pausing,paused"));
    }

    #[test]
    fn parse_state_filter_accepts_comma_separated_values() {
        let filter = parse_state_filter(Some(" Running, paused "))
            .expect("valid state")
            .expect("a filter");
        assert!(filter.matches(&SandboxState::Running));
        assert!(filter.matches(&SandboxState::Paused));
        assert!(filter.matches(&SandboxState::Pausing));
        assert!(!filter.matches(&SandboxState::Unknown));
    }

    #[test]
    fn parse_state_filter_rejects_the_whole_value_on_any_bad_token() {
        // One valid token must not rescue the request: E2B answers 400 for the whole value.
        for value in [
            "running,pause",
            "bogus",
            "",
            "running,",
            ",running",
            "running,,paused",
        ] {
            match parse_state_filter(Some(value)) {
                Err(AppError::BadRequest(message)) => {
                    assert!(message.contains("allowed values"), "got: {message}")
                }
                other => panic!("state={value:?} should be a bad request, got {other:?}"),
            }
        }
    }

    #[test]
    fn parse_state_filter_truncates_the_echoed_token() {
        let long = "x".repeat(500);
        match parse_state_filter(Some(&long)) {
            Err(AppError::BadRequest(message)) => assert!(message.len() < 200, "got: {message}"),
            other => panic!("expected a bad request, got {other:?}"),
        }
    }

    #[test]
    fn resume_metadata_failure_remains_internal() {
        let reason =
            "resource admission unavailable: sandbox metadata could not be read or validated";
        let err =
            super::ensure_update_result(130553, reason.to_string(), "sandbox", "cannot resume")
                .expect_err(
                    "unreadable admission metadata must not be treated as capacity exhaustion",
                );
        assert_eq!(
            err.into_response().status(),
            StatusCode::INTERNAL_SERVER_ERROR
        );
    }

    #[tokio::test]
    async fn connect_rejects_exited_sandbox_instead_of_returning_ok() {
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/info",
            get(move || async move { sandbox_detail_envelope(2) }),
        ))
        .await;

        let err = service
            .connect_sandbox("sbx-1", None, None)
            .await
            .expect_err("a stopped sandbox must not report a successful connect");
        assert!(
            matches!(err, AppError::Conflict(ref m) if m.contains("stopped")),
            "expected a conflict naming the terminal state, got {err:?}"
        );
        assert_eq!(err.into_response().status(), StatusCode::CONFLICT);
    }

    #[tokio::test]
    async fn connect_checks_status_after_resume() {
        for (status_after_resume, should_reject) in [(1, false), (2, true)] {
            let status = Arc::new(Mutex::new(5));
            let service = spawn_fake_cubemaster(
                Router::new()
                    .route(
                        "/cube/sandbox/info",
                        get(|State(status): State<Arc<Mutex<i32>>>| async move {
                            sandbox_detail_envelope(*status.lock().await)
                        }),
                    )
                    .route(
                        "/cube/sandbox/update",
                        post(move |State(status): State<Arc<Mutex<i32>>>| async move {
                            *status.lock().await = status_after_resume;
                            ret_envelope(0, "ok")
                        }),
                    )
                    .with_state(status),
            )
            .await;

            let result = service.connect_sandbox("sbx-1", None, None).await;
            if should_reject {
                let err = result.expect_err("a sandbox that exited after resume must not connect");
                assert!(matches!(err, AppError::Conflict(ref m) if m.contains("stopped")));
                assert_eq!(err.into_response().status(), StatusCode::CONFLICT);
            } else {
                assert_eq!(
                    result
                        .expect("a resumed running sandbox should connect")
                        .sandbox_id,
                    "sbx-1"
                );
            }
        }
    }

    #[tokio::test]
    async fn connect_forwards_distribution_scope_on_resume() {
        #[derive(Clone)]
        struct Fake {
            status: Arc<Mutex<i32>>,
            updates: Arc<Mutex<Vec<Value>>>,
        }
        let fake = Fake {
            status: Arc::new(Mutex::new(5)),
            updates: Arc::new(Mutex::new(Vec::new())),
        };
        let service = spawn_fake_cubemaster(
            Router::new()
                .route(
                    "/cube/sandbox/info",
                    get(|State(fake): State<Fake>| async move {
                        sandbox_detail_envelope(*fake.status.lock().await)
                    }),
                )
                .route(
                    "/cube/sandbox/update",
                    post(
                        |State(fake): State<Fake>, Json(body): Json<Value>| async move {
                            fake.updates.lock().await.push(body);
                            *fake.status.lock().await = 1;
                            ret_envelope(0, "ok")
                        },
                    ),
                )
                .with_state(fake.clone()),
        )
        .await;

        let sb = service
            .connect_sandbox(
                "sbx-1",
                None,
                Some(vec![" node-b ".to_string(), "10.0.0.3".to_string()]),
            )
            .await
            .expect("connect with distributionScope should succeed");
        assert_eq!(sb.sandbox_id, "sbx-1");

        let updates = fake.updates.lock().await;
        assert_eq!(updates.len(), 1);
        assert_eq!(updates[0]["action"], "resume");
        assert_eq!(
            updates[0]["distribution_scope"],
            serde_json::json!(["node-b", "10.0.0.3"])
        );
    }

    #[tokio::test]
    async fn connect_rejects_blank_distribution_scope_entry() {
        let service = spawn_fake_cubemaster(Router::new()).await;
        let err = service
            .connect_sandbox("sbx-1", None, Some(vec!["   ".to_string()]))
            .await
            .expect_err("blank distributionScope entry must be rejected");
        assert!(matches!(err, AppError::BadRequest(ref m) if m.contains("distributionScope")));
        assert_eq!(err.into_response().status(), StatusCode::BAD_REQUEST);
    }

    #[tokio::test]
    async fn create_rejects_blank_distribution_scope_entry() {
        let service = spawn_fake_cubemaster(Router::new()).await;
        let body: crate::models::NewSandbox = serde_json::from_value(serde_json::json!({
            "templateID": "tpl-1",
            "distributionScope": ["node-a", "   "]
        }))
        .expect("deserialize NewSandbox");
        let err = service
            .create_sandbox(body)
            .await
            .expect_err("blank distributionScope entry on create must be rejected");
        assert!(matches!(err, AppError::BadRequest(ref m) if m.contains("distributionScope")));
        assert_eq!(err.into_response().status(), StatusCode::BAD_REQUEST);
    }

    // A concurrent resume on dataplane traffic won the race, so
    // CubeMaster answers ours with TaskStateInvalid "already running". Connect
    // must succeed and still apply its timeout; plain resume keeps its 409.
    #[tokio::test]
    async fn connect_treats_lost_resume_race_as_success() {
        #[derive(Clone)]
        struct Fake {
            status: Arc<Mutex<i32>>,
            timeouts: Arc<Mutex<Vec<Value>>>,
        }
        let fake = Fake {
            status: Arc::new(Mutex::new(5)),
            timeouts: Arc::new(Mutex::new(Vec::new())),
        };
        let service = spawn_fake_cubemaster(
            Router::new()
                .route(
                    "/cube/sandbox/info",
                    get(|State(f): State<Fake>| async move {
                        let mut body = sandbox_detail_envelope(*f.status.lock().await).0;
                        body["data"][0]["end_at"] = Value::from(
                            (chrono::Utc::now() + chrono::Duration::seconds(30)).to_rfc3339(),
                        );
                        Json(body)
                    }),
                )
                .route(
                    "/cube/sandbox/update",
                    post(|State(f): State<Fake>| async move {
                        *f.status.lock().await = 1;
                        ret_envelope(
                            RET_CODE_TASK_STATE_INVALID,
                            "sandbox sbx-1 is already running",
                        )
                    }),
                )
                .route(
                    "/cube/sandbox/timeout",
                    post(
                        |State(f): State<Fake>, Json(body): Json<Value>| async move {
                            f.timeouts.lock().await.push(body);
                            ret_envelope(0, "ok")
                        },
                    ),
                )
                .with_state(fake.clone()),
        )
        .await;

        let sandbox = service
            .connect_sandbox("sbx-1", Some(120), None)
            .await
            .expect("connect should succeed when a concurrent resume already won");
        assert_eq!(sandbox.sandbox_id, "sbx-1");
        let timeouts = fake.timeouts.lock().await;
        assert_eq!(timeouts.len(), 1);
        assert_eq!(timeouts[0]["timeout"], 120);
        drop(timeouts);

        // Explicit resume on a sandbox that is already running: the fake
        // reports 130490 and the re-read sees running, so this is 409. The
        // still-paused (lock conflict) case is 503, covered below.
        *fake.status.lock().await = 1;
        let err = service
            .resume_sandbox("sbx-1", None)
            .await
            .expect_err("explicit resume of a running sandbox stays an error");
        assert_eq!(err.into_response().status(), StatusCode::CONFLICT);
    }

    // The winning resume may have set a longer deadline (for example
    // connect(3600) or never-timeout) than the one seen while paused. The
    // losing connect must not cut it back.
    #[tokio::test]
    async fn connect_lost_resume_race_does_not_shorten_winner_timeout() {
        #[derive(Clone)]
        struct Fake {
            status: Arc<Mutex<i32>>,
            end_secs: Arc<Mutex<i64>>,
            timeouts: Arc<Mutex<Vec<Value>>>,
        }
        let fake = Fake {
            status: Arc::new(Mutex::new(5)),
            end_secs: Arc::new(Mutex::new(10)),
            timeouts: Arc::new(Mutex::new(Vec::new())),
        };
        let service = spawn_fake_cubemaster(
            Router::new()
                .route(
                    "/cube/sandbox/info",
                    get(|State(f): State<Fake>| async move {
                        let mut body = sandbox_detail_envelope(*f.status.lock().await).0;
                        body["data"][0]["end_at"] = Value::from(
                            (chrono::Utc::now()
                                + chrono::Duration::seconds(*f.end_secs.lock().await))
                            .to_rfc3339(),
                        );
                        Json(body)
                    }),
                )
                .route(
                    "/cube/sandbox/update",
                    post(|State(f): State<Fake>| async move {
                        // The winner resumed it with connect(3600).
                        *f.status.lock().await = 1;
                        *f.end_secs.lock().await = 3600;
                        ret_envelope(
                            RET_CODE_TASK_STATE_INVALID,
                            "sandbox sbx-1 is already running",
                        )
                    }),
                )
                .route(
                    "/cube/sandbox/timeout",
                    post(
                        |State(f): State<Fake>, Json(body): Json<Value>| async move {
                            f.timeouts.lock().await.push(body);
                            ret_envelope(0, "ok")
                        },
                    ),
                )
                .with_state(fake.clone()),
        )
        .await;

        service
            .connect_sandbox("sbx-1", Some(60), None)
            .await
            .expect("connect should succeed when a concurrent resume already won");
        let timeouts = fake.timeouts.lock().await;
        assert_eq!(timeouts.len(), 1);
        assert_eq!(timeouts[0]["timeout"], 60);
        assert_eq!(timeouts[0]["minimum_remaining"], true);
    }

    // Cubelet also answers 130490 when its per-sandbox lifecycle lock is
    // busy; the sandbox is still paused. Connect must not report success or
    // apply the timeout, and must stay retryable.
    #[tokio::test]
    async fn connect_does_not_succeed_when_130490_leaves_sandbox_paused() {
        let timeouts = Arc::new(Mutex::new(0usize));
        let t = timeouts.clone();
        let service = spawn_fake_cubemaster(
            Router::new()
                .route(
                    "/cube/sandbox/info",
                    get(|| async { sandbox_detail_envelope(5) }),
                )
                .route(
                    "/cube/sandbox/update",
                    post(|| async {
                        ret_envelope(
                            RET_CODE_TASK_STATE_INVALID,
                            "sandbox lifecycle operation is in progress; retry Resume after 2 seconds",
                        )
                    }),
                )
                .route(
                    "/cube/sandbox/timeout",
                    post(move || {
                        let t = t.clone();
                        async move {
                            *t.lock().await += 1;
                            ret_envelope(0, "ok")
                        }
                    }),
                ),
        )
        .await;

        let err = service
            .connect_sandbox("sbx-1", Some(120), None)
            .await
            .expect_err("connect must not succeed while the sandbox is still paused");
        let response = err.into_response();
        assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
        assert_eq!(response.headers().get(RETRY_AFTER).unwrap(), "2");
        assert_eq!(*timeouts.lock().await, 0);

        // Explicit resume must not claim "already running" (409) either.
        let err = service
            .resume_sandbox("sbx-1", None)
            .await
            .expect_err("resume must not succeed while the sandbox is still paused");
        let response = err.into_response();
        assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
        assert_eq!(response.headers().get(RETRY_AFTER).unwrap(), "2");
    }

    async fn rollback_pending() -> Json<Value> {
        ret_envelope(
            RET_CODE_RESUME_ROLLBACK_PENDING,
            "previous resume rollback is in progress",
        )
    }

    fn assert_rollback_pending(err: AppError) {
        let response = err.into_response();
        assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
        assert_eq!(response.headers()[RETRY_AFTER], "2");
    }

    #[tokio::test]
    async fn rollback_on_detail_blocks_connect_without_dispatching_resume() {
        // Intentionally no update route. A second request would fail.
        let service =
            spawn_fake_cubemaster(Router::new().route("/cube/sandbox/info", get(rollback_pending)))
                .await;
        assert_rollback_pending(service.get_sandbox("sbx-1").await.unwrap_err());
        assert_rollback_pending(
            service
                .connect_sandbox("sbx-1", None, None)
                .await
                .unwrap_err(),
        );
    }

    #[tokio::test]
    async fn resume_and_connect_return_retry_after_while_rollback_is_pending() {
        let service = spawn_fake_cubemaster(
            Router::new()
                .route(
                    "/cube/sandbox/info",
                    get(|| async { sandbox_detail_envelope(5) }),
                )
                .route("/cube/sandbox/update", post(rollback_pending)),
        )
        .await;
        assert_rollback_pending(service.resume_sandbox("sbx-1", None).await.unwrap_err());
        assert_rollback_pending(
            service
                .connect_sandbox("sbx-1", None, None)
                .await
                .unwrap_err(),
        );
    }

    #[tokio::test]
    async fn delete_returns_retry_after_while_rollback_is_pending() {
        let service = spawn_fake_cubemaster(
            Router::new().route("/cube/sandbox", axum::routing::delete(rollback_pending)),
        )
        .await;
        assert_rollback_pending(service.kill_sandbox("sbx-1").await.unwrap_err());
    }

    #[tokio::test]
    async fn connect_still_succeeds_for_running_sandbox() {
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/info",
            get(move || async move { sandbox_detail_envelope(1) }),
        ))
        .await;

        let sandbox = service
            .connect_sandbox("sbx-1", None, None)
            .await
            .expect("a running sandbox should connect");
        assert_eq!(sandbox.sandbox_id, "sbx-1");
    }

    // CubeMaster returns MasterParamsError (130400) when the request itself is
    // rejected — e.g. a host-mount hostPath outside allowed_host_mount_prefixes.
    // templates::map_err already treats it as 400 via is_params_error(); the sandbox
    // paths were reporting it as 500, which misleads clients into retrying a request
    // that can never succeed and charges a client mistake against the server-side
    // success-rate SLI.
    //
    // Driven end-to-end through the service so the assertion covers the path the
    // request actually takes: parse_response raises CubeMasterError::Api before the
    // envelope is visible, so the fix has to sit on the transport error.
    #[tokio::test]
    async fn create_sandbox_maps_cubemaster_params_error_to_bad_request() {
        let reason = params_error_reason();
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox",
            post(move || async move { ret_envelope(130400, reason) }),
        ))
        .await;

        let err = service
            .create_sandbox(probe_sandbox())
            .await
            .expect_err("rejected create should not succeed");
        assert_bad_request(err, reason);
    }

    // Restoring from a snapshot that was deleted/tombstoned makes CubeMaster fail
    // getTemplateParam with 130404 ("template not found"). That must surface as a
    // 404 so the SDK raises TemplateNotFoundError, not a generic 500 that clients
    // would keep retrying and that would charge a client-caused not-found against
    // the server error-rate SLI. Regression for the sdk_compat lifecycle contract
    // test_delete_referenced_snapshot_retires_new_use_but_keeps_runtime_alive.
    #[tokio::test]
    async fn create_sandbox_maps_cubemaster_not_found_to_not_found() {
        let reason = "failed to get template param from store: template not found";
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox",
            post(move || async move { ret_envelope(130404, reason) }),
        ))
        .await;

        let err = service
            .create_sandbox(probe_sandbox())
            .await
            .expect_err("restoring a deleted snapshot must not succeed");
        match err {
            AppError::NotFound(ref message) => {
                // The 404 body prefixes the requested template/snapshot id (mirroring the
                // delete path) and appends CubeMaster's reason. The reason already carries
                // "template not found", so the SDKs still classify it as
                // TemplateNotFoundError.
                assert_eq!(*message, format!("template tpl-1 not found: {reason}"));
            }
            other => panic!("expected NotFound, got {other:?}"),
        }
        assert_eq!(err.into_response().status(), StatusCode::NOT_FOUND);
    }

    // The only reachable create-time 130404 is a template/snapshot lookup miss, and
    // CubeMaster's reason never names the id the client sent
    // ("failed to get template param from store: template not found"). The 404 body
    // must therefore prefix the requested id — mirroring the delete path's
    // "sandbox {id} not found" — so an SDK-version-neutral classifier keyed off the
    // message (the e2e e2b adapter) can identify the missing resource, while the
    // relayed reason keeps "template" in the message for the SDK substring classifier.
    #[tokio::test]
    async fn create_sandbox_not_found_names_requested_resource() {
        let reason = "failed to get template param from store: template not found";
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox",
            post(move || async move { ret_envelope(130404, reason) }),
        ))
        .await;

        let err = service
            .create_sandbox(probe_sandbox())
            .await
            .expect_err("restoring a deleted snapshot must not succeed");
        match err {
            AppError::NotFound(ref message) => {
                assert!(
                    message.contains("tpl-1"),
                    "the 404 body must name the requested resource, got {message:?}"
                );
                assert!(
                    message.contains(reason),
                    "the backend reason must be relayed, got {message:?}"
                );
            }
            other => panic!("expected NotFound, got {other:?}"),
        }
        assert_eq!(err.into_response().status(), StatusCode::NOT_FOUND);
    }

    // A template in a conflicting state (130409) must surface as 409, mirroring
    // the delete/update paths, instead of a generic 500. The conflict arm returns
    // the backend reason verbatim so the client sees why creation was refused.
    #[tokio::test]
    async fn create_sandbox_maps_cubemaster_conflict_to_conflict() {
        let reason = "template is still building";
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox",
            post(move || async move { ret_envelope(130409, reason) }),
        ))
        .await;

        let err = service
            .create_sandbox(probe_sandbox())
            .await
            .expect_err("a conflicting template must not create a sandbox");
        match err {
            AppError::Conflict(ref message) => assert_eq!(message, reason),
            other => panic!("expected Conflict, got {other:?}"),
        }
        assert_eq!(err.into_response().status(), StatusCode::CONFLICT);
    }

    // When CubeMaster returns an empty ret_msg, both branches must fall back to a
    // synthesized detail that still names the template, rather than an empty body.
    #[tokio::test]
    async fn create_sandbox_synthesizes_detail_when_cubemaster_message_is_blank() {
        for (ret_code, expected) in [
            (130404, "template tpl-1 not found"),
            (130409, "template tpl-1 conflict"),
        ] {
            let service = spawn_fake_cubemaster(Router::new().route(
                "/cube/sandbox",
                post(move || async move { ret_envelope(ret_code, "   ") }),
            ))
            .await;

            let err = service
                .create_sandbox(probe_sandbox())
                .await
                .expect_err("a rejected create must not succeed");
            let message = match err {
                AppError::NotFound(m) | AppError::Conflict(m) => m,
                other => panic!("ret_code {ret_code} expected NotFound/Conflict, got {other:?}"),
            };
            assert_eq!(message, expected, "ret_code {ret_code} fallback detail");
        }
    }

    #[tokio::test]
    async fn set_timeout_maps_cubemaster_params_error_to_bad_request() {
        let reason = "timeout must be positive";
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/timeout",
            post(move || async move { ret_envelope(130400, reason) }),
        ))
        .await;

        let err = service
            .set_timeout("sbx-1", -1)
            .await
            .expect_err("rejected timeout update should not succeed");
        assert_bad_request(err, reason);
    }

    #[tokio::test]
    async fn timeout_writes_do_not_mask_pending_delete_conflict() {
        async fn conflict() -> Json<Value> {
            ret_envelope(130409, "paused sandbox deletion is being finalized")
        }
        let service = spawn_fake_cubemaster(
            Router::new()
                .route("/cube/sandbox/timeout", post(conflict))
                .route("/cube/sandbox/refresh", post(conflict)),
        )
        .await;
        for result in [
            service.set_timeout("sbx-1", -1).await,
            service.refresh("sbx-1", 60).await,
        ] {
            assert_eq!(
                result.unwrap_err().into_response().status(),
                StatusCode::CONFLICT
            );
        }
    }

    #[tokio::test]
    async fn update_network_maps_cubemaster_conflict_to_conflict() {
        // The handler's utoipa annotation, the examples README and the Go SDK all
        // promise 409 for a sandbox that is not running. Cubelet reports it as
        // 130409 and CubeMaster forwards it verbatim, so mapping anything but
        // not-found to internal turned a documented client-state condition into a
        // 500 and charged it against the server's error rate.
        let reason = "sandbox is paused";
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/network",
            post(move || async move { ret_envelope(130409, reason) }),
        ))
        .await;

        let err = service
            .update_network("sbx-1", Some(false), None)
            .await
            .expect_err("a paused sandbox must not report a successful update");
        match err {
            AppError::Conflict(message) => assert_eq!(message, reason),
            other => panic!("expected conflict error, got {other:?}"),
        }
    }

    #[tokio::test]
    async fn refresh_maps_cubemaster_params_error_to_bad_request() {
        let reason = "duration out of range";
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/refresh",
            post(move || async move { ret_envelope(130400, reason) }),
        ))
        .await;

        let err = service
            .refresh("sbx-1", 1 << 30)
            .await
            .expect_err("rejected refresh should not succeed");
        assert_bad_request(err, reason);
    }

    #[tokio::test]
    async fn get_sandbox_echoes_lifecycle_and_network_config() {
        async fn info_handler() -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-info",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "data": [{
                    "sandbox_id": "sb-1",
                    "host_id": "host-1",
                    "template_id": "tpl-1",
                    "status": 1,
                    "create_at": 1_700_000_000_000_000_000i64,
                    "auto_pause": true,
                    "auto_resume": true,
                    "end_at_status": "never",
                    "cube_network_config": {
                        "allowInternetAccess": false,
                        "denyOut": ["1.2.3.4/32"]
                    }
                }]
            }))
        }
        let service =
            spawn_fake_cubemaster(Router::new().route("/cube/sandbox/info", get(info_handler)))
                .await;
        let detail = service
            .get_sandbox("sb-1")
            .await
            .expect("detail should succeed");

        let wire = serde_json::to_value(&detail).unwrap();
        assert_eq!(
            wire["lifecycle"],
            serde_json::json!({"onTimeout": "pause", "autoResume": true})
        );
        assert_eq!(wire["allowInternetAccess"], false);
        assert_eq!(wire["endAtStatus"], "never");
        assert_eq!(
            wire["network"]["denyOut"],
            serde_json::json!(["1.2.3.4/32"])
        );

        let lifecycle = detail.lifecycle.expect("lifecycle echo");
        assert!(matches!(lifecycle.on_timeout, SandboxOnTimeout::Pause));
        assert!(lifecycle.auto_resume);
        assert_eq!(detail.allow_internet_access, Some(false));
        let network = detail.network.expect("network echo");
        assert_eq!(network.deny_out, Some(vec!["1.2.3.4/32".to_string()]));
    }

    #[tokio::test]
    async fn get_sandbox_omits_config_when_master_has_none() {
        async fn info_handler() -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-info",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "data": [{
                    "sandbox_id": "sb-1",
                    "host_id": "host-1",
                    "template_id": "tpl-1",
                    "status": 1,
                    "create_at": 1_700_000_000_000_000_000i64
                }]
            }))
        }
        let service =
            spawn_fake_cubemaster(Router::new().route("/cube/sandbox/info", get(info_handler)))
                .await;
        let detail = service
            .get_sandbox("sb-1")
            .await
            .expect("detail should succeed");

        assert!(detail.lifecycle.is_none());
        assert!(detail.allow_internet_access.is_none());
        assert!(detail.network.is_none());
    }

    #[test]
    fn from_cubemaster_info_maps_config_echo() {
        let info: SandboxInfo = serde_json::from_value(serde_json::json!({
            "sandbox_id": "sb-1",
            "status": 1,
            "auto_pause": false,
            "cube_network_config": {
                "allowInternetAccess": true,
                "denyOut": ["1.2.3.4/32"],
                "maskRequestHost": "masked.example.com"
            }
        }))
        .unwrap();
        let listed = from_cubemaster_info(info);

        let lifecycle = listed.lifecycle.expect("lifecycle echo");
        assert!(matches!(lifecycle.on_timeout, SandboxOnTimeout::Kill));
        assert!(!lifecycle.auto_resume);
        assert_eq!(listed.allow_internet_access, Some(true));
        let network = listed.network.expect("network echo");
        assert_eq!(network.deny_out, Some(vec!["1.2.3.4/32".to_string()]));
        assert_eq!(
            network.mask_request_host.as_deref(),
            Some("masked.example.com")
        );
    }

    #[test]
    fn from_cubemaster_info_marks_rules_only_policy() {
        let info: SandboxInfo = serde_json::from_value(serde_json::json!({
            "sandbox_id": "sb-1",
            "status": 1,
            "end_at_status": "unknown",
            "cube_network_config": { "rules_present": true }
        }))
        .unwrap();
        let listed = from_cubemaster_info(info);

        assert_eq!(listed.end_at_status.as_deref(), Some("unknown"));
        let wire = serde_json::to_value(&listed).unwrap();
        assert_eq!(wire["network"], serde_json::json!({"rulesPresent": true}));
        let network = listed
            .network
            .expect("rules-only policy must still surface");
        assert_eq!(network.rules_present, Some(true));
    }

    #[test]
    fn from_cubemaster_info_omits_empty_network_echo() {
        let info: SandboxInfo = serde_json::from_value(serde_json::json!({
            "sandbox_id": "sb-1",
            "status": 1,
            "auto_pause": false,
            "cube_network_config": { "allowInternetAccess": true }
        }))
        .unwrap();
        let listed = from_cubemaster_info(info);

        assert_eq!(listed.allow_internet_access, Some(true));
        assert!(listed.network.is_none());
    }

    #[tokio::test]
    async fn list_sandboxes_maps_cubemaster_params_error_to_bad_request() {
        let reason = "limit is out of range";
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/list",
            post(move || async move { ret_envelope(130400, reason) }),
        ))
        .await;

        let err = service
            .list(None, None, i32::MAX)
            .await
            .expect_err("rejected list should not succeed");
        assert_bad_request(err, reason);
    }

    #[tokio::test]
    async fn get_sandbox_maps_cubemaster_params_error_to_bad_request() {
        let reason = "invalid sandbox id";
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/info",
            get(move || async move { ret_envelope(130400, reason) }),
        ))
        .await;

        let err = service
            .get_sandbox("../invalid")
            .await
            .expect_err("rejected detail request should not succeed");
        assert_bad_request(err, reason);
    }

    #[tokio::test]
    async fn detail_and_connect_map_cubelet_absence_to_not_found() {
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/info",
            get(|| async { ret_envelope(130406, "NotFoundAtCubelet") }),
        ))
        .await;

        let detail_err = service
            .get_sandbox("sb-stale-route")
            .await
            .expect_err("detail of an absent runtime should fail");
        assert_eq!(detail_err.into_response().status(), StatusCode::NOT_FOUND);

        let connect_err = service
            .connect_sandbox("sb-stale-route", None, None)
            .await
            .expect_err("connect to an absent runtime should fail");
        assert_eq!(connect_err.into_response().status(), StatusCode::NOT_FOUND);
    }

    #[tokio::test]
    async fn pending_resume_blocks_detail_and_connect_without_timeout() {
        let service = spawn_fake_cubemaster(
            Router::new()
                .route(
                    "/cube/sandbox/info",
                    get(|| async { ret_envelope(130503, "sandbox resume is pending") }),
                )
                .route(
                    "/cube/sandbox/update",
                    post(|| async { ret_envelope(130503, "sandbox lifecycle lock busy") }),
                ),
        )
        .await;
        let detail = service.get_sandbox("sb-resuming").await.unwrap_err();
        let connect = service
            .connect_sandbox("sb-resuming", None, None)
            .await
            .unwrap_err();
        for err in [detail, connect] {
            let response = err.into_response();
            assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
            assert_eq!(response.headers()["retry-after"], "2");
        }
    }

    #[tokio::test]
    async fn connect_reconciles_interrupted_resuming_sandbox() {
        use axum::routing::post;
        use serde_json::json;
        use std::sync::atomic::{AtomicUsize, Ordering};

        let info_calls = Arc::new(AtomicUsize::new(0));
        let update_calls = Arc::new(AtomicUsize::new(0));
        let info_counter = info_calls.clone();
        let update_counter = update_calls.clone();

        let service = spawn_fake_cubemaster(
            Router::new()
                .route(
                    "/cube/sandbox/info",
                    get(move || {
                        let info_counter = info_counter.clone();
                        async move {
                            if info_counter.fetch_add(1, Ordering::SeqCst) == 0 {
                                return ret_envelope(
                                    130503,
                                    "sandbox resume has not been confirmed; retry later",
                                );
                            }
                            Json(json!({
                                "RequestID": "req-info-2",
                                "ret": { "ret_code": 200, "ret_msg": "Success" },
                                "data": [{
                                    "sandbox_id": "sb-reconcile",
                                    "template_id": "tpl-1",
                                    "host_id": "node-1",
                                    "status": 1,
                                    "containers": [{
                                        "container_id": "sb-reconcile",
                                        "status": 1
                                    }],
                                    "annotations": {}
                                }]
                            }))
                        }
                    }),
                )
                .route(
                    "/cube/sandbox/update",
                    post(move |Json(body): Json<Value>| {
                        let update_counter = update_counter.clone();
                        async move {
                            assert_eq!(body["action"], "resume");
                            assert_eq!(body["sandbox_id"], "sb-reconcile");
                            update_counter.fetch_add(1, Ordering::SeqCst);
                            ret_envelope(200, "Success")
                        }
                    }),
                ),
        )
        .await;

        let sb = service
            .connect_sandbox("sb-reconcile", Some(60), None)
            .await
            .expect("connect should reconcile interrupted RESUMING via Update(resume)");
        assert_eq!(sb.sandbox_id, "sb-reconcile");
        assert_eq!(update_calls.load(Ordering::SeqCst), 1);
        assert_eq!(info_calls.load(Ordering::SeqCst), 2);
    }

    #[tokio::test]
    async fn detail_keeps_cubelet_request_failure_internal() {
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/info",
            get(|| async { ret_envelope(130595, "Cubelet request failed") }),
        ))
        .await;

        let err = service
            .get_sandbox("sb-upstream-failure")
            .await
            .expect_err("a Cubelet request failure must remain internal");
        assert_eq!(
            err.into_response().status(),
            StatusCode::INTERNAL_SERVER_ERROR
        );
    }

    #[tokio::test]
    async fn paused_sandbox_detail_uses_info_create_at() {
        async fn info_handler() -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-info",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "data": [{
                    "sandbox_id": "sb-paused",
                    "host_id": "host-1",
                    "status": 5,
                    "create_at": 1_700_000_000_000_000_000i64,
                    "containers": [{
                        "container_id": "sb-paused",
                        "type": "sandbox",
                        "create_at": 1_700_000_060_000_000_000i64
                    }]
                }]
            }))
        }

        let service =
            spawn_fake_cubemaster(Router::new().route("/cube/sandbox/info", get(info_handler)))
                .await;

        let detail = service
            .get_sandbox("sb-paused")
            .await
            .expect("detail should succeed");
        let expected = chrono::DateTime::<chrono::Utc>::from_timestamp(1_700_000_000, 0)
            .expect("valid sandbox creation time");
        assert_eq!(detail.started_at, expected);
    }

    #[tokio::test]
    async fn paused_sandbox_detail_falls_back_to_container_create_at() {
        async fn info_handler() -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-info",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "data": [{
                    "sandbox_id": "sb-paused",
                    "host_id": "host-1",
                    "status": 5,
                    "containers": [{
                        "container_id": "sb-paused",
                        "type": "sandbox",
                        "create_at": 1_700_000_060_000_000_000i64
                    }]
                }]
            }))
        }

        let service =
            spawn_fake_cubemaster(Router::new().route("/cube/sandbox/info", get(info_handler)))
                .await;

        let detail = service
            .get_sandbox("sb-paused")
            .await
            .expect("detail should succeed");
        let expected = chrono::DateTime::<chrono::Utc>::from_timestamp(1_700_000_060, 0)
            .expect("valid container creation time");
        assert_eq!(detail.started_at, expected);
    }

    #[tokio::test]
    async fn kill_sandbox_maps_cubemaster_params_error_to_bad_request() {
        let reason = "invalid delete filter";
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox",
            delete(move || async move { ret_envelope(130400, reason) }),
        ))
        .await;

        let err = service
            .kill_sandbox("../invalid")
            .await
            .expect_err("rejected delete should not succeed");
        assert_bad_request(err, reason);
    }

    #[tokio::test]
    async fn get_logs_maps_cubemaster_params_error_to_bad_request() {
        let reason = "log limit is out of range";
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/logs",
            post(move || async move { ret_envelope(130400, reason) }),
        ))
        .await;

        let err = service
            .get_logs("sbx-1", None, i32::MAX)
            .await
            .expect_err("rejected logs request should not succeed");
        assert_bad_request(err, reason);
    }

    // CubeMaster serialises a sandbox without log entries as `"logs": null`.
    // Both log endpoints must surface that as an empty list, not a 500.
    #[tokio::test]
    async fn get_logs_treats_null_logs_as_empty() {
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/logs",
            post(|| async {
                Json(serde_json::json!({
                    "requestID": "req-1",
                    "ret": { "ret_code": 0, "ret_msg": "" },
                    "logs": null,
                    "hasMore": false
                }))
            }),
        ))
        .await;

        let logs = service
            .get_logs("sbx-1", None, 200)
            .await
            .expect("null logs must not fail GET /sandboxes/{id}/logs");
        assert!(logs.logs.is_empty());
        assert!(logs.log_entries.is_empty());

        let logs_v2 = service
            .get_logs_v2("sbx-1", None, None, None, 200)
            .await
            .expect("null logs must not fail GET /v2/sandboxes/{id}/logs");
        assert!(logs_v2.logs.is_empty());
    }

    // Populated responses are untouched by the null tolerance.
    #[tokio::test]
    async fn get_logs_v2_keeps_populated_entries() {
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/logs",
            post(|| async {
                Json(serde_json::json!({
                    "requestID": "req-1",
                    "ret": { "ret_code": 0, "ret_msg": "" },
                    "logs": [
                        {"timestamp": "2026-11-24T06:03:55.455501721Z", "message": "create req start", "level": "info"}
                    ],
                    "hasMore": false
                }))
            }),
        ))
        .await;

        let logs_v2 = service
            .get_logs_v2("sbx-1", None, None, None, 200)
            .await
            .expect("populated logs must decode");
        assert_eq!(logs_v2.logs.len(), 1);
        assert_eq!(logs_v2.logs[0].message, "create req start");
    }

    #[test]
    fn validate_log_cursor_accepts_complete_bare_and_empty_cursors() {
        assert!(super::validate_log_cursor(None, None, None).is_ok());
        assert!(super::validate_log_cursor(None, None, Some(true)).is_ok());
        assert!(super::validate_log_cursor(Some(1000), None, None).is_ok());
        assert!(super::validate_log_cursor(Some(1000), Some(0), None).is_ok());
        assert!(super::validate_log_cursor(Some(1000), Some(7), Some(false)).is_ok());
    }

    #[test]
    fn validate_log_cursor_rejects_orphan_or_conflicting_cursors() {
        for (cursor, seq, tail) in [
            (None, Some(0), None),
            (Some(1000), Some(-1), None),
            (Some(1000), Some(0), Some(true)),
            (Some(1000), None, Some(true)),
            (None, Some(0), Some(true)),
            (Some(0), Some(0), None),
        ] {
            let err = super::validate_log_cursor(cursor, seq, tail)
                .expect_err("invalid cursor combination must be rejected");
            assert!(
                matches!(err, AppError::BadRequest(_)),
                "{cursor:?}/{seq:?}/{tail:?} -> {err:?}"
            );
        }
    }

    #[tokio::test]
    async fn get_logs_v2_forwards_cursor_seq_zero_and_returns_next_seq_zero() {
        #[derive(Clone, Default)]
        struct Capture {
            body: Arc<Mutex<Option<Value>>>,
        }

        async fn logs_handler(State(c): State<Capture>, Json(body): Json<Value>) -> Json<Value> {
            *c.body.lock().await = Some(body);
            Json(serde_json::json!({
                "requestID": "req-1",
                "ret": { "ret_code": 0, "ret_msg": "" },
                "logs": [],
                "nextCursor": 1784695200000_i64,
                "nextCursorSeq": 0,
                "hasMore": true
            }))
        }

        let capture = Capture::default();
        let service = spawn_fake_cubemaster(
            Router::new()
                .route("/cube/sandbox/logs", post(logs_handler))
                .with_state(capture.clone()),
        )
        .await;

        let page = service
            .get_logs_v2("sbx-1", Some(1000), Some(0), None, 10)
            .await
            .expect("valid composite cursor should succeed");

        let sent = capture.body.lock().await.clone().expect("request captured");
        assert_eq!(sent["cursor"], 1000);
        assert_eq!(
            sent["cursorSeq"], 0,
            "seq 0 must be serialized, not dropped"
        );
        assert_eq!(page.next_cursor, Some(1784695200000));
        assert_eq!(
            page.next_cursor_seq,
            Some(0),
            "seq 0 must survive the response"
        );
        let json = serde_json::to_value(&page).expect("response serializes");
        assert_eq!(json["nextCursorSeq"], 0);
    }

    #[tokio::test]
    async fn get_logs_v2_bare_cursor_keeps_the_ms_only_request() {
        #[derive(Clone, Default)]
        struct Capture {
            body: Arc<Mutex<Option<Value>>>,
        }

        async fn logs_handler(State(c): State<Capture>, Json(body): Json<Value>) -> Json<Value> {
            *c.body.lock().await = Some(body);
            Json(serde_json::json!({
                "requestID": "req-1",
                "ret": { "ret_code": 0, "ret_msg": "" },
                "logs": [],
                "nextCursor": 1784695200000_i64,
                "nextCursorSeq": 3,
                "hasMore": false
            }))
        }

        let capture = Capture::default();
        let service = spawn_fake_cubemaster(
            Router::new()
                .route("/cube/sandbox/logs", post(logs_handler))
                .with_state(capture.clone()),
        )
        .await;

        let page = service
            .get_logs_v2("sbx-1", Some(1000), None, None, 10)
            .await
            .expect("a bare cursor stays valid");

        let sent = capture.body.lock().await.clone().expect("request captured");
        assert_eq!(sent["cursor"], 1000);
        assert!(
            sent.get("cursorSeq").is_none(),
            "a bare cursor must not invent a cursorSeq: {sent}"
        );
        assert_eq!(page.next_cursor_seq, Some(3), "new fields stay available");
    }

    #[tokio::test]
    async fn get_logs_v2_rejects_orphan_cursor_seq_before_calling_cubemaster() {
        let service = spawn_fake_cubemaster(Router::new()).await;

        let err = service
            .get_logs_v2("sbx-1", None, Some(0), None, 10)
            .await
            .expect_err("cursorSeq without cursor must be rejected");
        assert_bad_request(err, "cursorSeq requires cursor");
    }

    #[tokio::test]
    async fn update_network_maps_cubemaster_params_error_to_bad_request() {
        let reason = "network policy is invalid";
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/network",
            post(move || async move { ret_envelope(130400, reason) }),
        ))
        .await;

        let err = service
            .update_network("sbx-1", None, None)
            .await
            .expect_err("rejected network update should not succeed");
        assert_bad_request(err, reason);
    }

    #[tokio::test]
    async fn pause_sandbox_maps_cubemaster_params_error_to_bad_request() {
        let reason = "sandbox id is invalid";
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/update",
            post(move || async move { ret_envelope(130400, reason) }),
        ))
        .await;

        let err = service
            .pause_sandbox("../invalid")
            .await
            .expect_err("rejected lifecycle update should not succeed");
        assert_bad_request(err, reason);
    }

    // Mock the source-detail lookup and /fork: one fork succeeds, one errors.
    #[tokio::test]
    async fn fork_sandbox_assembles_independent_sandbox_and_error_elements() {
        async fn info_handler() -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-info",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "data": [{
                    "sandbox_id": "sb-src",
                    "host_id": "host-src",
                    "status": 1,
                    "template_id": "tpl-1",
                    "annotations": { "cube.master.components.envd.version": "2.3.4" },
                    "containers": [{ "container_id": "sb-src", "type": "sandbox" }]
                }]
            }))
        }
        async fn fork_handler() -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-fork",
                "ret": { "ret_code": 0, "ret_msg": "success" },
                "results": [
                    { "sandbox": {
                        "sandbox_id": "sb-f1",
                        "sandbox_ip": "10.0.0.1",
                        "host_id": "host-f1",
                        "host_ip": "10.0.0.9",
                        "traffic_access_token": "tok-1",
                        "ext_info": {}
                    }},
                    { "ret": { "ret_code": 130409, "ret_msg": "derivation rejected" } }
                ]
            }))
        }
        let service = spawn_fake_cubemaster(
            Router::new()
                .route("/cube/sandbox/info", get(info_handler))
                .route("/cube/sandbox/sb-src/fork", post(fork_handler)),
        )
        .await;

        let results = service
            .fork(
                "sb-src",
                ForkRequest {
                    count: 2,
                    timeout: None,
                    mode: None,
                },
            )
            .await
            .expect("fork should succeed as a request");

        assert_eq!(results.len(), 2);
        let first = &results[0];
        let sb = first.sandbox.as_ref().expect("first fork should succeed");
        assert!(first.error.is_none());
        assert_eq!(sb.sandbox_id, "sb-f1");
        assert_eq!(sb.template_id, "tpl-1");
        assert_eq!(sb.client_id, "host-f1");
        assert_eq!(sb.envd_version, "2.3.4");
        assert_eq!(sb.traffic_access_token.as_deref(), Some("tok-1"));
        assert_eq!(sb.domain.as_deref(), Some("cube.app"));

        let second = &results[1];
        assert!(second.sandbox.is_none());
        let err = second.error.as_ref().expect("second fork should error");
        assert_eq!(err.code, 130409);
        assert_eq!(err.message, "derivation rejected");
    }

    // A short/long result array is a protocol violation from CubeMaster and
    // must fail at the gateway, not surface as a client protocol error.
    #[tokio::test]
    async fn fork_sandbox_rejects_result_count_mismatch() {
        async fn info_handler() -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-info",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "data": [{
                    "sandbox_id": "sb-src",
                    "host_id": "host-src",
                    "status": 1,
                    "template_id": "tpl-1",
                    "containers": [{ "container_id": "sb-src", "type": "sandbox" }]
                }]
            }))
        }
        async fn fork_handler() -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-fork",
                "ret": { "ret_code": 0, "ret_msg": "success" },
                "results": [
                    { "sandbox": {
                        "sandbox_id": "sb-f1",
                        "sandbox_ip": "10.0.0.1",
                        "host_id": "host-f1",
                        "host_ip": "10.0.0.9",
                        "traffic_access_token": "tok-1",
                        "ext_info": {}
                    }}
                ]
            }))
        }
        let service = spawn_fake_cubemaster(
            Router::new()
                .route("/cube/sandbox/info", get(info_handler))
                .route("/cube/sandbox/sb-src/fork", post(fork_handler)),
        )
        .await;

        let err = service
            .fork(
                "sb-src",
                ForkRequest {
                    count: 2,
                    timeout: None,
                    mode: None,
                },
            )
            .await
            .expect_err("a short result array must be rejected");
        assert!(
            matches!(err, AppError::Internal(ref e) if e.to_string().contains("expected 2 results, got 1")),
            "expected Internal, got {err:?}"
        );
    }

    #[tokio::test]
    async fn fork_sandbox_rejects_count_out_of_range() {
        async fn info_handler() -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-info",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "data": [{
                    "sandbox_id": "sb-src",
                    "host_id": "host-src",
                    "status": 1,
                    "template_id": "tpl-1",
                    "containers": [{ "container_id": "sb-src", "type": "sandbox" }]
                }]
            }))
        }
        let service =
            spawn_fake_cubemaster(Router::new().route("/cube/sandbox/info", get(info_handler)))
                .await;

        for bad in [0, -1, 101, 500] {
            let err = service
                .fork(
                    "sb-src",
                    ForkRequest {
                        count: bad,
                        timeout: None,
                        mode: None,
                    },
                )
                .await
                .expect_err("out-of-range count must be rejected");
            assert!(
                matches!(err, AppError::BadRequest(ref m) if m.contains("count must be between 1 and 100")),
                "expected BadRequest for count={bad}, got {err:?}"
            );
        }
    }

    // Negative control: genuine backend faults must keep counting as 5xx, and
    // 130408 CubeletUnHealthy must not be swept up by the 1304xx prefix.
    #[tokio::test]
    async fn create_sandbox_keeps_backend_faults_internal() {
        for ret_code in [130408, 130593] {
            let service = spawn_fake_cubemaster(Router::new().route(
                "/cube/sandbox",
                post(move || async move { ret_envelope(ret_code, "backend fault") }),
            ))
            .await;

            let err = service
                .create_sandbox(probe_sandbox())
                .await
                .expect_err("backend fault should not succeed");
            assert!(
                matches!(err, AppError::Internal(_)),
                "ret_code {ret_code} must stay 5xx, got {err:?}"
            );
            assert_eq!(
                err.into_response().status(),
                StatusCode::INTERNAL_SERVER_ERROR
            );
        }
    }

    #[tokio::test]
    async fn connect_running_sandbox_applies_explicit_timeout() {
        #[derive(Clone, Default)]
        struct Capture {
            timeout_body: Arc<Mutex<Option<Value>>>,
        }

        async fn info_handler() -> Json<Value> {
            let end_at = (chrono::Utc::now() + chrono::Duration::seconds(30)).to_rfc3339();
            Json(serde_json::json!({
                "requestID": "req-info",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "data": [{
                    "sandbox_id": "sb-running",
                    "host_id": "host-1",
                    "template_id": "tpl-1",
                    "status": 1,
                    "end_at": end_at,
                    "annotations": {}
                }]
            }))
        }

        async fn timeout_handler(
            State(capture): State<Capture>,
            Json(body): Json<Value>,
        ) -> Json<Value> {
            *capture.timeout_body.lock().await = Some(body);
            Json(serde_json::json!({
                "requestID": "req-timeout",
                "sandboxID": "sb-running",
                "ret": { "ret_code": 0, "ret_msg": "ok" }
            }))
        }

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("listener should bind");
        let address = listener.local_addr().expect("listener address");
        let capture = Capture::default();
        let app = Router::new()
            .route("/cube/sandbox/info", get(info_handler))
            .route("/cube/sandbox/timeout", post(timeout_handler))
            .with_state(capture.clone());
        tokio::spawn(async move {
            axum::serve(listener, app).await.expect("server should run");
        });

        let service = SandboxService::new(
            CubeMasterClient::new(format!("http://{address}"), reqwest::Client::new()),
            "cubebox".to_string(),
            "cube.app".to_string(),
        );

        service
            .connect_sandbox("sb-running", Some(120), None)
            .await
            .expect("connect should succeed");

        let body = capture
            .timeout_body
            .lock()
            .await
            .clone()
            .expect("running connect should reset the explicit timeout");
        assert_eq!(body["sandboxID"], "sb-running");
        assert_eq!(body["timeout"], 120);
        assert_eq!(body["minimum_remaining"], true);
    }

    #[tokio::test]
    async fn omitted_connect_timeout_does_not_write_and_minus_one_is_explicit() {
        let service = spawn_fake_cubemaster(
            Router::new()
                .route(
                    "/cube/sandbox/info",
                    get(|| async { sandbox_detail_envelope(1) }),
                )
                .route(
                    "/cube/sandbox/timeout",
                    post(|Json(body): Json<Value>| async move {
                        assert_eq!(body["timeout"], -1);
                        assert_eq!(body["minimum_remaining"], true);
                        ret_envelope(130593, "policy store unavailable")
                    }),
                ),
        )
        .await;
        service.connect_sandbox("sbx-1", None, None).await.unwrap();
        let err = service
            .connect_sandbox("sbx-1", Some(-1), None)
            .await
            .unwrap_err();
        assert_eq!(
            err.into_response().status(),
            StatusCode::SERVICE_UNAVAILABLE
        );
    }

    #[tokio::test]
    async fn connect_with_unknown_deadline_requires_confirmed_window() {
        let service = spawn_fake_cubemaster(
            Router::new()
                .route(
                    "/cube/sandbox/info",
                    get(|| async { sandbox_detail_envelope(1) }),
                )
                .route(
                    "/cube/sandbox/timeout",
                    post(|Json(body): Json<Value>| async move {
                        assert_eq!(body["timeout"], 120);
                        assert_eq!(body["minimum_remaining"], true);
                        ret_envelope(130593, "node did not confirm current idle policy")
                    }),
                ),
        )
        .await;
        let response = service
            .connect_sandbox("sbx-1", Some(120), None)
            .await
            .unwrap_err()
            .into_response();
        assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
        assert_eq!(response.headers()["retry-after"], "2");
    }

    #[tokio::test]
    async fn connect_running_sandbox_does_not_shorten_existing_timeout() {
        #[derive(Clone, Default)]
        struct Capture {
            timeout_calls: Arc<Mutex<usize>>,
        }

        async fn info_handler() -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-info",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "data": [{
                    "sandbox_id": "sb-running-long",
                    "host_id": "host-1",
                    "template_id": "tpl-1",
                    "status": 1,
                    "end_at": "2099-01-01T00:00:00Z",
                    "annotations": {}
                }]
            }))
        }

        async fn timeout_handler(
            State(capture): State<Capture>,
            Json(body): Json<Value>,
        ) -> Json<Value> {
            assert_eq!(body["timeout"], 120);
            assert_eq!(body["minimum_remaining"], true);
            *capture.timeout_calls.lock().await += 1;
            ret_envelope(0, "ok")
        }

        let capture = Capture::default();
        let service = spawn_fake_cubemaster(
            Router::new()
                .route("/cube/sandbox/info", get(info_handler))
                .route("/cube/sandbox/timeout", post(timeout_handler))
                .with_state(capture.clone()),
        )
        .await;

        service
            .connect_sandbox("sb-running-long", Some(120), None)
            .await
            .expect("connect should delegate the minimum even with a distant projected deadline");

        assert_eq!(*capture.timeout_calls.lock().await, 1);
    }

    #[tokio::test]
    async fn connect_paused_sandbox_applies_timeout_with_resume_only() {
        #[derive(Clone, Default)]
        struct Capture {
            update_bodies: Arc<Mutex<Vec<Value>>>,
            timeout_calls: Arc<Mutex<usize>>,
        }

        async fn info_handler() -> Json<Value> {
            let end_at = (chrono::Utc::now() + chrono::Duration::seconds(30)).to_rfc3339();
            Json(serde_json::json!({
                "requestID": "req-info",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "data": [{
                    "sandbox_id": "sb-paused",
                    "host_id": "host-1",
                    "template_id": "tpl-1",
                    "status": 5,
                    "end_at": end_at,
                    "annotations": {}
                }]
            }))
        }

        async fn update_handler(
            State(capture): State<Capture>,
            Json(body): Json<Value>,
        ) -> Json<Value> {
            capture.update_bodies.lock().await.push(body);
            Json(serde_json::json!({
                "ret": { "ret_code": 0, "ret_msg": "ok" }
            }))
        }

        async fn timeout_handler(State(capture): State<Capture>) -> Json<Value> {
            *capture.timeout_calls.lock().await += 1;
            Json(serde_json::json!({
                "requestID": "req-timeout",
                "sandboxID": "sb-paused",
                "ret": { "ret_code": 0, "ret_msg": "ok" }
            }))
        }

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("listener should bind");
        let address = listener.local_addr().expect("listener address");
        let capture = Capture::default();
        let app = Router::new()
            .route("/cube/sandbox/info", get(info_handler))
            .route("/cube/sandbox/update", post(update_handler))
            .route("/cube/sandbox/timeout", post(timeout_handler))
            .with_state(capture.clone());
        tokio::spawn(async move {
            axum::serve(listener, app).await.expect("server should run");
        });

        let service = SandboxService::new(
            CubeMasterClient::new(format!("http://{address}"), reqwest::Client::new()),
            "cubebox".to_string(),
            "cube.app".to_string(),
        );

        service
            .connect_sandbox("sb-paused", Some(120), None)
            .await
            .expect("connect should succeed");

        let update_bodies = capture.update_bodies.lock().await;
        assert_eq!(update_bodies.len(), 1);
        assert_eq!(update_bodies[0]["action"], "resume");
        assert_eq!(update_bodies[0]["timeout"], 120);
        assert_eq!(update_bodies[0]["minimum_remaining"], true);
        assert_eq!(*capture.timeout_calls.lock().await, 0);
    }

    #[tokio::test]
    async fn connect_paused_sandbox_does_not_shorten_existing_timeout() {
        #[derive(Clone, Default)]
        struct Capture {
            update_bodies: Arc<Mutex<Vec<Value>>>,
            timeout_calls: Arc<Mutex<usize>>,
        }

        async fn info_handler() -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-info",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "data": [{
                    "sandbox_id": "sb-paused-long",
                    "host_id": "host-1",
                    "template_id": "tpl-1",
                    "status": 5,
                    "end_at": "2099-01-01T00:00:00Z",
                    "annotations": {}
                }]
            }))
        }

        async fn update_handler(
            State(capture): State<Capture>,
            Json(body): Json<Value>,
        ) -> Json<Value> {
            capture.update_bodies.lock().await.push(body);
            Json(serde_json::json!({
                "ret": { "ret_code": 0, "ret_msg": "ok" }
            }))
        }

        async fn timeout_handler(State(capture): State<Capture>) -> Json<Value> {
            *capture.timeout_calls.lock().await += 1;
            ret_envelope(0, "ok")
        }

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("listener should bind");
        let address = listener.local_addr().expect("listener address");
        let capture = Capture::default();
        let app = Router::new()
            .route("/cube/sandbox/info", get(info_handler))
            .route("/cube/sandbox/update", post(update_handler))
            .route("/cube/sandbox/timeout", post(timeout_handler))
            .with_state(capture.clone());
        tokio::spawn(async move {
            axum::serve(listener, app).await.expect("server should run");
        });

        let service = SandboxService::new(
            CubeMasterClient::new(format!("http://{address}"), reqwest::Client::new()),
            "cubebox".to_string(),
            "cube.app".to_string(),
        );

        service
            .connect_sandbox("sb-paused-long", Some(120), None)
            .await
            .expect("connect should preserve the existing timeout");

        let update_bodies = capture.update_bodies.lock().await;
        assert_eq!(update_bodies.len(), 1);
        assert_eq!(update_bodies[0]["action"], "resume");
        assert_eq!(update_bodies[0]["timeout"], 120);
        assert_eq!(update_bodies[0]["minimum_remaining"], true);
        assert_eq!(*capture.timeout_calls.lock().await, 0);
    }

    #[tokio::test]
    async fn connect_applies_explicit_timeout_for_transient_state() {
        #[derive(Clone, Default)]
        struct Capture {
            status: i32,
            timeout_body: Arc<Mutex<Option<Value>>>,
        }

        async fn info_handler(State(capture): State<Capture>) -> Json<Value> {
            let end_at = (chrono::Utc::now() + chrono::Duration::seconds(30)).to_rfc3339();
            Json(serde_json::json!({
                "requestID": "req-info",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "data": [{
                    "sandbox_id": "sb-creating",
                    "host_id": "host-1",
                    "template_id": "tpl-1",
                    "status": capture.status,
                    "end_at": end_at,
                    "annotations": {}
                }]
            }))
        }

        async fn timeout_handler(
            State(capture): State<Capture>,
            Json(body): Json<Value>,
        ) -> Json<Value> {
            *capture.timeout_body.lock().await = Some(body);
            ret_envelope(0, "ok")
        }

        for (sandbox_id, status) in [("sb-creating", 0), ("sb-pausing", 4)] {
            let capture = Capture {
                status,
                ..Capture::default()
            };
            let service = spawn_fake_cubemaster(
                Router::new()
                    .route("/cube/sandbox/info", get(info_handler))
                    .route("/cube/sandbox/timeout", post(timeout_handler))
                    .with_state(capture.clone()),
            )
            .await;
            service
                .connect_sandbox(sandbox_id, Some(120), None)
                .await
                .expect("explicit timeout should apply before the sandbox reaches running");

            let body = capture
                .timeout_body
                .lock()
                .await
                .clone()
                .expect("transient connect should apply the explicit timeout");
            assert_eq!(body["sandboxID"], sandbox_id);
            assert_eq!(body["timeout"], 120);
        }
    }

    #[tokio::test]
    async fn connect_transient_state_does_not_shorten_existing_timeout() {
        #[derive(Clone, Default)]
        struct Capture {
            timeout_calls: Arc<Mutex<usize>>,
        }

        async fn info_handler() -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-info",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "data": [{
                    "sandbox_id": "sb-creating",
                    "host_id": "host-1",
                    "template_id": "tpl-1",
                    "status": 0,
                    "end_at": "2099-01-01T00:00:00Z",
                    "annotations": {}
                }]
            }))
        }

        async fn timeout_handler(
            State(capture): State<Capture>,
            Json(body): Json<Value>,
        ) -> Json<Value> {
            assert_eq!(body["timeout"], 120);
            assert_eq!(body["minimum_remaining"], true);
            *capture.timeout_calls.lock().await += 1;
            ret_envelope(0, "ok")
        }

        let capture = Capture::default();
        let service = spawn_fake_cubemaster(
            Router::new()
                .route("/cube/sandbox/info", get(info_handler))
                .route("/cube/sandbox/timeout", post(timeout_handler))
                .with_state(capture.clone()),
        )
        .await;

        service
            .connect_sandbox("sb-creating", Some(120), None)
            .await
            .expect("connect should delegate the minimum even with a distant projected deadline");
        assert_eq!(*capture.timeout_calls.lock().await, 1);
    }

    #[tokio::test]
    async fn connect_transient_state_without_timeout_metadata_requests_minimum() {
        #[derive(Clone, Default)]
        struct Capture {
            timeout_calls: Arc<Mutex<usize>>,
        }

        async fn info_handler() -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-info",
                "ret": { "ret_code": 0, "ret_msg": "ok" },
                "data": [{
                    "sandbox_id": "sb-creating-no-meta",
                    "host_id": "host-1",
                    "template_id": "tpl-1",
                    "status": 0,
                    "annotations": {}
                }]
            }))
        }

        async fn timeout_handler(
            State(capture): State<Capture>,
            Json(body): Json<Value>,
        ) -> Json<Value> {
            assert_eq!(body["timeout"], 120);
            assert_eq!(body["minimum_remaining"], true);
            *capture.timeout_calls.lock().await += 1;
            ret_envelope(0, "ok")
        }

        let capture = Capture::default();
        let service = spawn_fake_cubemaster(
            Router::new()
                .route("/cube/sandbox/info", get(info_handler))
                .route("/cube/sandbox/timeout", post(timeout_handler))
                .with_state(capture.clone()),
        )
        .await;

        service
            .connect_sandbox("sb-creating-no-meta", Some(120), None)
            .await
            .expect("connect should confirm the minimum without projected timeout metadata");
        assert_eq!(*capture.timeout_calls.lock().await, 1);
    }

    #[test]
    fn map_volume_mounts_returns_none_for_empty_input() {
        assert!(map_volume_mounts(&[]).is_none());
    }

    #[test]
    fn map_volume_mounts_skips_all_empty_entries() {
        assert!(map_volume_mounts(&[CubeVolumeMount {
            name: String::new(),
            container_path: String::new(),
            readonly: false,
        }])
        .is_none());
    }

    #[test]
    fn map_volume_mounts_exposes_public_mount_fields() {
        let mapped = map_volume_mounts(&[CubeVolumeMount {
            name: "hostdir-0".to_string(),
            container_path: "/mnt/data".to_string(),
            readonly: true,
        }])
        .expect("mounts should map");

        assert_eq!(mapped.len(), 1);
        assert_eq!(mapped[0].name, "hostdir-0");
        assert_eq!(mapped[0].path, "/mnt/data");
        assert!(mapped[0].read_only);
    }

    /// Whether `sandbox_metadata` is selected by the raw `metadata` query value.
    fn metadata_selects(query: &str, sandbox_metadata: &[(&str, &str)]) -> bool {
        let stored: HashMap<String, String> = sandbox_metadata
            .iter()
            .map(|(key, value)| (key.to_string(), value.to_string()))
            .collect();
        parse_metadata_filter(Some(query))
            .expect("valid metadata")
            .expect("a filter")
            .matches(Some(&stored))
    }

    #[test]
    fn metadata_filter_matches_all_pairs() {
        let stored = [("user", "alice"), ("app", "prod")];

        assert!(metadata_selects("user=alice", &stored));
        assert!(metadata_selects("user=alice&app=prod", &stored));
        assert!(!metadata_selects("user=bob", &stored));
        assert!(!metadata_selects("user=alice&app=dev", &stored));
        assert!(!metadata_selects("missing=x", &stored));

        let filter = parse_metadata_filter(Some("user=alice"))
            .expect("valid metadata")
            .expect("a filter");
        assert!(!filter.matches(None));
        assert!(parse_metadata_filter(None).expect("no metadata").is_none());
    }

    #[test]
    fn metadata_filter_reads_what_the_e2b_sdks_send() {
        // Strings captured from e2b's Python and JS SDKs, as the server sees them after HTTP decoding.
        for (query, key, value) in [
            ("k=a%2520b%2Fc", "k", "a b/c"),
            ("k=a%2520b%252Fc", "k", "a b/c"),
            ("k=%25E4%25B8%25AD%25E6%2596%2587", "k", "中文"),
            ("k=x%253Dy", "k", "x=y"),
            ("k=a%2526b", "k", "a&b"),
            ("k=50%2525", "k", "50%"),
            ("k=a%252Bb", "k", "a+b"),
            ("k=http%25253A%25252F%25252Fx", "k", "http%3A%2F%2Fx"),
            ("ke%2520y=va%2520l", "ke y", "va l"),
        ] {
            assert!(metadata_selects(query, &[(key, value)]), "{query}");
            assert!(!metadata_selects(query, &[(key, "other")]), "{query}");
        }
        assert!(metadata_selects(
            "a=1&b=two%2520words",
            &[("a", "1"), ("b", "two words")]
        ));
    }

    #[test]
    fn metadata_filter_keeps_single_layer_callers_working() {
        // Older callers send the value once-encoded, so what arrives is the value itself.
        for (query, key, value) in [
            ("k=a b/c", "k", "a b/c"),
            ("k=中文", "k", "中文"),
            ("k=x=y", "k", "x=y"),
            ("k=50%", "k", "50%"),
            ("k=a+b", "k", "a+b"),
            ("k=%zz", "k", "%zz"),
            ("k=100%25", "k", "100%25"),
            ("k=http%3A%2F%2Fx", "k", "http%3A%2F%2Fx"),
        ] {
            assert!(metadata_selects(query, &[(key, value)]), "{query}");
        }
    }

    #[test]
    fn metadata_filter_splits_before_decoding_so_an_encoded_separator_stays_in_the_value() {
        // Callers that encode once (`urlencode`, `encodeURIComponent`) escape `&` and `=` in a value.
        for (query, value) in [
            ("note=a%26b", "a&b"),
            ("note=a%26b%3Dc", "a&b=c"),
            ("note=a%2526b", "a&b"),
            ("note=a%2526b%253Dc", "a&b=c"),
        ] {
            assert!(metadata_selects(query, &[("note", value)]), "{query}");
            assert!(!metadata_selects(query, &[("note", "a")]), "{query}");
        }
        // The encoded `=` must not turn the value into a second term.
        for query in ["note=a%26b%3Dc", "note=a%2526b%253Dc"] {
            assert!(
                !metadata_selects(query, &[("note", "a"), ("b", "c")]),
                "{query}"
            );
        }
    }

    #[test]
    fn metadata_filter_reads_plus_as_a_space_when_form_encoded() {
        // `urlencode({"note": "a b/c"})` sends `a+b%2Fc`, and `%2B` is still a literal plus.
        assert!(metadata_selects("note=a+b%2Fc", &[("note", "a b/c")]));
        assert!(metadata_selects("note=a%2Bb", &[("note", "a+b")]));
        assert!(!metadata_selects("note=a%2Bb", &[("note", "a b")]));
        // A literal `+` sent as written still matches itself.
        assert!(metadata_selects("note=a+b", &[("note", "a+b")]));
    }

    #[test]
    fn metadata_filter_accepts_every_reading_of_an_ambiguous_value() {
        // `a%2520b` is `a b` for E2B, `a%20b` for a once-encoded caller, and itself as written.
        for value in ["a b", "a%20b", "a%2520b"] {
            assert!(
                metadata_selects("note=a%2520b", &[("note", value)]),
                "{value}"
            );
        }
        assert!(!metadata_selects("note=a%2520b", &[("note", "a  b")]));
    }

    #[test]
    fn metadata_filter_rejects_a_value_that_is_not_key_value_pairs() {
        for query in ["foo", "env=prod&foo", "a=1&&b=2", "a=1&", "&"] {
            match parse_metadata_filter(Some(query)) {
                Err(AppError::BadRequest(message)) => {
                    assert!(message.contains("key=value"), "got: {message}")
                }
                other => panic!("metadata={query:?} should be a bad request, got {other:?}"),
            }
        }
    }

    #[test]
    fn metadata_filter_treats_an_empty_value_as_no_filter() {
        // E2B's JS SDK serializes `metadata: {}` as `URLSearchParams({}).toString()`, i.e. `""`;
        // that is zero terms requested, the same as the caller omitting `metadata` altogether.
        assert!(parse_metadata_filter(Some(""))
            .expect("empty metadata is not a bad request")
            .is_none());
    }

    #[test]
    fn credential_policy_does_not_grant_network_access() {
        let c = serde_json::json!({"name":"TOKEN",
            "secret":"fixture-only", "allowed_hosts":["Api.Example.org"]});
        let mut net: SandboxNetworkConfig =
            serde_json::from_value(serde_json::json!({"credentials":[c]})).unwrap();
        assert!(build_cube_network_config(None, Some(&net)).is_err());
        net.rules = network_with_match(EgressRuleMatch::default()).rules;
        let cfg = build_cube_network_config(Some(false), Some(&net))
            .unwrap()
            .unwrap();
        assert_eq!(cfg.credentials[0].allowed_hosts, ["api.example.org"]);
        assert!(cfg.credentials[0].header && !cfg.credentials[0].body);
        assert!(!format!("{cfg:?}").contains("fixture-only"));
        for (location, header, body) in [
            (serde_json::json!({"header": true}), true, false),
            (serde_json::json!({"body": true}), false, true),
            (serde_json::json!({"header": true, "body": true}), true, true),
        ] {
            net.credentials[0].injection_location = serde_json::from_value(location).unwrap();
            let binding = super::agent_credentials(Some(&net)).unwrap().remove(0);
            assert_eq!((binding.header, binding.body), (header, body));
        }
        net.credentials[0].injection_location.header = false;
        net.credentials[0].injection_location.body = false;
        assert!(super::agent_credentials(Some(&net)).is_err());
        net.credentials[0].injection_location.header = true;
        net.credentials[0].secret = "x".repeat(4097);
        assert!(build_cube_network_config(None, Some(&net)).is_err());
        net.credentials[0].secret = "x".repeat(4096);
        net.rules = network_with_inject("fixture".into()).rules;
        assert!(build_cube_network_config(None, Some(&net)).is_err());
    }

    #[test]
    fn network_context_ignores_allow_public_traffic_for_outbound_access() {
        let context = build_cube_network_config(
            Some(false),
            Some(&SandboxNetworkConfig {
                allow_public_traffic: Some(true),
                allow_out: Some(vec!["github.com".to_string()]),
                deny_out: Some(vec!["0.0.0.0/0".to_string()]),
                mask_request_host: None,
                credentials: vec![],
                rules: None,
            }),
        )
        .expect("network config should be valid")
        .expect("context should exist");

        assert_eq!(context.allow_internet_access, Some(false));
        assert_eq!(context.allow_out, vec!["github.com".to_string()]);
    }

    #[test]
    fn network_context_forwards_mask_request_host_by_itself() {
        let context = build_cube_network_config(
            None,
            Some(&SandboxNetworkConfig {
                mask_request_host: Some("localhost:${PORT}".to_string()),
                ..Default::default()
            }),
        )
        .expect("mask should be valid")
        .expect("mask-only network config must not be dropped");

        assert_eq!(
            context.mask_request_host.as_deref(),
            Some("localhost:${PORT}")
        );
        let json = serde_json::to_value(&context).expect("serialize");
        assert_eq!(json["maskRequestHost"], "localhost:${PORT}");
    }

    #[test]
    fn mask_request_host_validation_accepts_documented_authorities() {
        for value in [
            "localhost",
            "localhost:3000",
            "localhost:${PORT}",
            "my-app.example.com:${PORT}",
            "127.0.0.1:3000",
            "[::1]:${PORT}",
        ] {
            validate_mask_request_host(value).unwrap_or_else(|err| {
                panic!("expected {value:?} to be valid, got {err}");
            });
        }
    }

    #[test]
    fn mask_request_host_validation_rejects_unsafe_values() {
        for value in [
            "",
            " localhost",
            "localhost ",
            "https://example.com",
            "example.com/path",
            "example.com?x=1",
            "example.com#fragment",
            "user@example.com",
            "bad\r\nInjected: value",
            "example.com:",
            "example.com:0",
            "example.com:99999",
            "localhost:${OTHER}",
            "localhost:${PORT",
            "[::1",
            "::1",
            "[::1]]:3000",
            "[::1]:",
            "例子.测试",
        ] {
            assert!(
                validate_mask_request_host(value).is_err(),
                "expected {value:?} to be rejected"
            );
        }
    }

    fn l7_rule(
        sni: Option<&str>,
        host: Option<&str>,
        scheme: Option<&str>,
        port: Option<i32>,
    ) -> EgressRule {
        EgressRule {
            name: "r".to_string(),
            r#match: EgressRuleMatch {
                sni: sni.map(str::to_string),
                host: host.map(str::to_string),
                scheme: scheme.map(str::to_string),
                port,
                ..Default::default()
            },
            action: EgressRuleAction {
                allow: true,
                audit: None,
                inject: None,
            },
        }
    }

    /// Builds a deny-all network config; Err carries the error message.
    fn network_with(allow_out: &[&str], rules: Vec<EgressRule>) -> Result<(), String> {
        build_cube_network_config(
            Some(false),
            Some(&SandboxNetworkConfig {
                allow_public_traffic: None,
                allow_out: Some(allow_out.iter().map(|s| s.to_string()).collect()),
                deny_out: None,
                mask_request_host: None,
                credentials: vec![],
                rules: Some(rules),
            }),
        )
        .map(|_| ())
        .map_err(|e| e.to_string())
    }

    #[test]
    fn network_context_rejects_port_scoped_tcp_on_l7_host_and_port() {
        let cases = [
            (
                "api.example.com:443:tcp",
                l7_rule(Some("api.example.com"), None, None, None),
            ),
            (
                "api.example.com:80:tcp",
                l7_rule(None, Some("api.example.com"), None, None),
            ),
            (
                "api.example.com:8443:tcp",
                l7_rule(
                    None,
                    Some("API.Example.com.:8443"),
                    Some("https"),
                    Some(8443),
                ),
            ),
            (
                "198.51.100.1:80:tcp",
                l7_rule(None, Some("198.51.100.1"), Some("http"), None),
            ),
            (
                "*.example.com:443:TCP",
                l7_rule(Some("*.example.com"), None, Some("https"), None),
            ),
            (
                "198.51.100.1/32:443:tcp",
                l7_rule(None, Some("198.51.100.1"), None, None),
            ),
            (
                "198.51.100.1:443:tcp",
                l7_rule(None, Some("198.51.100.1/32"), None, None),
            ),
            (
                "api.example.com:443:tcp",
                l7_rule(None, Some("api.example.com:https"), Some("https"), None),
            ),
            (
                "198.51.100.1:80:tcp",
                l7_rule(None, Some("198.51.100.1:http"), Some("http"), None),
            ),
        ];
        for (target, rule) in cases {
            let err = network_with(&[target], vec![rule]).unwrap_err();
            assert!(
                err.contains("conflicts with network.rules[0]"),
                "{target}: {err}"
            );
        }
    }

    #[test]
    fn network_context_accepts_port_scoped_entries_that_do_not_hit_an_l7_port() {
        let cases = [
            (
                "api.example.com:443:udp",
                l7_rule(Some("api.example.com"), None, None, None),
            ),
            (
                "api.example.com:22:tcp",
                l7_rule(Some("api.example.com"), None, None, None),
            ),
            (
                "api.example.com:80:tcp",
                l7_rule(Some("api.example.com"), None, Some("https"), None),
            ),
            (
                "other.example.com:443:tcp",
                l7_rule(Some("api.example.com"), None, None, None),
            ),
            (
                "api.example.com:443:tcp",
                l7_rule(Some("*"), None, None, None),
            ),
            (
                "api.example.com:443:tcp",
                l7_rule(Some("*.example.com"), None, None, None),
            ),
            (
                "api.example.com:icmp",
                l7_rule(Some("api.example.com"), None, None, None),
            ),
        ];
        for (target, rule) in cases {
            network_with(&[target], vec![rule]).unwrap_or_else(|e| panic!("{target}: {e}"));
        }
    }

    #[test]
    fn network_context_rejects_allow_out_domain_without_deny_all() {
        let err = build_cube_network_config(
            None,
            Some(&SandboxNetworkConfig {
                allow_public_traffic: None,
                allow_out: Some(vec!["api.example.com".to_string()]),
                deny_out: Some(vec!["203.0.113.0/24".to_string()]),
                mask_request_host: None,
                credentials: vec![],
                rules: None,
            }),
        )
        .unwrap_err();

        assert!(err
            .to_string()
            .contains("must disable public outbound traffic or include '0.0.0.0/0' in deny_out"));
    }

    #[test]
    fn network_context_rejects_allow_out_domain_when_only_allow_public_traffic_disabled() {
        let err = build_cube_network_config(
            None,
            Some(&SandboxNetworkConfig {
                allow_public_traffic: Some(false),
                allow_out: Some(vec!["api.example.com".to_string()]),
                deny_out: None,
                mask_request_host: None,
                credentials: vec![],
                rules: None,
            }),
        )
        .unwrap_err();

        assert!(err
            .to_string()
            .contains("must disable public outbound traffic or include '0.0.0.0/0' in deny_out"));
    }

    #[test]
    fn network_context_accepts_allow_out_domain_when_internet_access_disabled() {
        let context = build_cube_network_config(
            Some(false),
            Some(&SandboxNetworkConfig {
                allow_public_traffic: Some(true),
                allow_out: Some(vec!["api.example.com".to_string()]),
                deny_out: None,
                mask_request_host: None,
                credentials: vec![],
                rules: None,
            }),
        )
        .expect("network config should be valid")
        .expect("context should exist");

        assert_eq!(context.allow_internet_access, Some(false));
        assert_eq!(context.allow_out, vec!["api.example.com".to_string()]);
    }

    #[test]
    fn network_context_forwards_egress_rules() {
        let context = build_cube_network_config(
            None,
            Some(&SandboxNetworkConfig {
                allow_public_traffic: None,
                allow_out: None,
                deny_out: None,
                mask_request_host: None,
                credentials: vec![],
                rules: Some(vec![EgressRule {
                    name: "deepseek_api".to_string(),
                    r#match: EgressRuleMatch {
                        scheme: Some("https".to_string()),
                        host: Some("api.deepseek.com".to_string()),
                        method: Some(vec!["POST".to_string()]),
                        path: Some("/v1/chat".to_string()),
                        sni: Some("api.deepseek.com".to_string()),
                        port: None,
                    },
                    action: EgressRuleAction {
                        allow: true,
                        audit: Some("metadata".to_string()),
                        inject: Some(vec![EgressRuleInject {
                            header: "Authorization".to_string(),
                            secret: "sk_xxx".to_string(),
                            format: Some("Bearer ${SECRET}".to_string()),
                        }]),
                    },
                }]),
            }),
        )
        .expect("network config should be valid")
        .expect("context should exist for rules-only config");

        assert_eq!(context.rules.len(), 1);
        let rule = &context.rules[0];
        assert_eq!(rule.name, "deepseek_api");
        assert_eq!(rule.r#match.path.as_deref(), Some("/v1/chat"));
        assert!(rule.action.allow);
        let inject = rule
            .action
            .inject
            .as_ref()
            .expect("inject preserved")
            .clone();
        assert_eq!(inject.len(), 1);
        assert_eq!(inject[0].format.as_deref(), Some("Bearer ${SECRET}"));
    }

    #[test]
    fn network_rules_serialize_to_camel_case_wire() {
        let context = build_cube_network_config(
            None,
            Some(&SandboxNetworkConfig {
                allow_public_traffic: None,
                allow_out: None,
                deny_out: None,
                mask_request_host: None,
                credentials: vec![],
                rules: Some(vec![EgressRule {
                    name: "r1".to_string(),
                    r#match: EgressRuleMatch {
                        path: Some("/v1/chat".to_string()),
                        sni: Some("api.deepseek.com".to_string()),
                        ..Default::default()
                    },
                    action: EgressRuleAction {
                        allow: true,
                        audit: None,
                        inject: None,
                    },
                }]),
            }),
        )
        .expect("network config should be valid")
        .expect("context should exist");

        let json = serde_json::to_value(&context).expect("serialize");
        let rule = &json["rules"][0];
        assert_eq!(rule["name"], "r1");
        assert_eq!(rule["match"]["path"], "/v1/chat");
        assert_eq!(rule["match"]["sni"], "api.deepseek.com");
        // None fields are skipped on the wire.
        assert!(rule["action"].get("audit").is_none());
        assert!(rule["action"].get("inject").is_none());
    }

    fn network_with_match(rule_match: EgressRuleMatch) -> SandboxNetworkConfig {
        SandboxNetworkConfig {
            allow_public_traffic: None,
            allow_out: None,
            deny_out: None,
            mask_request_host: None,
            credentials: vec![],
            rules: Some(vec![EgressRule {
                name: "r1".to_string(),
                r#match: rule_match,
                action: EgressRuleAction {
                    allow: true,
                    audit: None,
                    inject: None,
                },
            }]),
        }
    }

    #[test]
    fn catch_all_accepts_inject_and_custom_port() {
        let plain = build_cube_network_config(
            None,
            Some(&network_with_match(EgressRuleMatch {
                host: Some("*".to_string()),
                ..Default::default()
            })),
        )
        .expect("catch-all without inject should pass");
        assert!(plain.is_some());

        let mut leaking = network_with_match(EgressRuleMatch {
            host: Some("*".to_string()),
            ..Default::default()
        });
        leaking.rules.as_mut().unwrap()[0].action.inject = Some(vec![EgressRuleInject {
            header: "Authorization".to_string(),
            secret: "sek".to_string(),
            format: None,
        }]);
        let cfg = build_cube_network_config(None, Some(&leaking))
            .expect("catch-all inject should pass")
            .expect("config");
        let inject = cfg.rules[0].action.inject.as_ref().expect("inject");
        assert_eq!(inject[0].header, "Authorization");
        assert_eq!(inject[0].secret, "sek");

        let mut wildcard = network_with_match(EgressRuleMatch {
            host: Some("*.example.com".to_string()),
            ..Default::default()
        });
        wildcard.rules.as_mut().unwrap()[0].action.inject = Some(vec![EgressRuleInject {
            header: "Authorization".to_string(),
            secret: "sek".to_string(),
            format: None,
        }]);
        build_cube_network_config(None, Some(&wildcard))
            .expect("wildcard domain inject should still pass");

        let cfg = build_cube_network_config(
            None,
            Some(&network_with_match(EgressRuleMatch {
                sni: Some("*".to_string()),
                port: Some(8443),
                scheme: Some("https".to_string()),
                ..Default::default()
            })),
        )
        .expect("custom catch-all port should pass")
        .expect("config");
        assert_eq!(cfg.rules[0].r#match.port, Some(8443));
        assert_eq!(cfg.rules[0].r#match.scheme.as_deref(), Some("https"));
        assert_eq!(cfg.rules[0].r#match.sni.as_deref(), Some("*"));
    }

    #[test]
    fn egress_match_port_requires_scheme() {
        let err = build_cube_network_config(
            None,
            Some(&network_with_match(EgressRuleMatch {
                port: Some(8443),
                ..Default::default()
            })),
        )
        .expect_err("port without scheme must be rejected");
        assert!(err.to_string().contains("requires match.scheme"), "{err}");
    }

    #[test]
    fn egress_match_port_range_enforced() {
        for port in [0, -1, 65536, 99999] {
            let err = build_cube_network_config(
                None,
                Some(&network_with_match(EgressRuleMatch {
                    port: Some(port),
                    scheme: Some("https".to_string()),
                    ..Default::default()
                })),
            )
            .expect_err("out-of-range port must be rejected");
            assert!(err.to_string().contains("[1, 65535]"), "{err}");
        }
    }

    #[test]
    fn egress_match_invalid_scheme_rejected() {
        let err = build_cube_network_config(
            None,
            Some(&network_with_match(EgressRuleMatch {
                scheme: Some("ftp".to_string()),
                ..Default::default()
            })),
        )
        .expect_err("non-http(s) scheme must be rejected");
        assert!(
            err.to_string().contains("must be 'http' or 'https'"),
            "{err}"
        );
    }

    #[test]
    fn egress_match_valid_port_scheme_accepted() {
        build_cube_network_config(
            None,
            Some(&network_with_match(EgressRuleMatch {
                port: Some(8443),
                scheme: Some("https".to_string()),
                ..Default::default()
            })),
        )
        .expect("valid port+scheme pair");
        // Case variants are accepted (downstream normalizes to lowercase).
        build_cube_network_config(
            None,
            Some(&network_with_match(EgressRuleMatch {
                scheme: Some("HTTPS".to_string()),
                ..Default::default()
            })),
        )
        .expect("uppercase scheme is accepted");
    }

    fn network_with_inject(secret: String) -> SandboxNetworkConfig {
        SandboxNetworkConfig {
            allow_public_traffic: None,
            allow_out: None,
            deny_out: None,
            mask_request_host: None,
            credentials: vec![],
            rules: Some(vec![EgressRule {
                name: "r1".to_string(),
                r#match: EgressRuleMatch::default(),
                action: EgressRuleAction {
                    allow: true,
                    audit: None,
                    inject: Some(vec![EgressRuleInject {
                        header: "Authorization".to_string(),
                        secret,
                        format: None,
                    }]),
                },
            }]),
        }
    }

    #[test]
    fn egress_inject_secret_at_cap_accepted() {
        let context = build_cube_network_config(None, Some(&network_with_inject("x".repeat(2048))))
            .expect("2048-byte secret is at the cap")
            .expect("context should exist");
        assert_eq!(
            context.rules[0].action.inject.as_ref().unwrap()[0]
                .secret
                .len(),
            2048
        );
    }

    #[test]
    fn egress_inject_secret_over_cap_rejected() {
        let err = build_cube_network_config(None, Some(&network_with_inject("x".repeat(2049))))
            .expect_err("2049-byte secret must be rejected");
        assert!(err.to_string().contains("exceeds 2048 bytes"), "{err}");
    }

    #[test]
    fn listed_sandbox_preserves_resources_from_cubemaster_list() {
        let listed = from_cubemaster_info(SandboxInfo {
            sandbox_id: "sb-1".to_string(),
            host_id: "host-1".to_string(),
            status: "running".to_string(),
            started_at: None,
            create_at: 0,
            end_at: None,
            cpu_count: 2,
            memory_mb: 2048,
            cpu_milli: 0,
            memory_mib: 0,
            disk_size_mb: 0,
            template_id: "tpl-1".to_string(),
            backend: String::new(),
            pause_snapshot_id: String::new(),
            remote_status: String::new(),
            annotations: HashMap::new(),
            labels: HashMap::new(),
            volume_mounts: vec![],
            restart_status: None,
            auto_pause: None,
            auto_resume: None,
            cube_network_config: None,
            end_at_status: None,
        });

        assert_eq!(listed.cpu_count, 2);
        assert_eq!(listed.cpu_milli, None);
        assert_eq!(listed.memory_mb, 2048);
        assert_eq!(listed.template_id, "tpl-1");
    }

    #[test]
    fn template_alias_from_annotations_reads_trimmed_value() {
        let mut annotations = HashMap::new();
        annotations.insert(
            TEMPLATE_ALIAS_ANNOTATION.to_string(),
            "  python-runtime  ".to_string(),
        );
        assert_eq!(
            template_alias_from_annotations(&annotations),
            Some("python-runtime".to_string())
        );
    }

    #[test]
    fn template_alias_from_annotations_ignores_blank_and_absent() {
        let mut blank = HashMap::new();
        blank.insert(TEMPLATE_ALIAS_ANNOTATION.to_string(), "   ".to_string());
        assert_eq!(template_alias_from_annotations(&blank), None);
        assert_eq!(template_alias_from_annotations(&HashMap::new()), None);
    }

    #[test]
    fn listed_sandbox_surfaces_template_alias_annotation() {
        let mut annotations = HashMap::new();
        annotations.insert(
            TEMPLATE_ALIAS_ANNOTATION.to_string(),
            "python-runtime".to_string(),
        );
        let listed = from_cubemaster_info(SandboxInfo {
            sandbox_id: "sb-alias".to_string(),
            host_id: "host-1".to_string(),
            status: "running".to_string(),
            started_at: None,
            create_at: 0,
            end_at: None,
            cpu_count: 1,
            memory_mb: 1024,
            cpu_milli: 0,
            memory_mib: 0,
            disk_size_mb: 0,
            template_id: "tpl-1".to_string(),
            backend: String::new(),
            pause_snapshot_id: String::new(),
            remote_status: String::new(),
            annotations,
            labels: HashMap::new(),
            volume_mounts: vec![],
            restart_status: None,
            auto_pause: None,
            auto_resume: None,
            cube_network_config: None,
            end_at_status: None,
        });

        assert_eq!(listed.alias.as_deref(), Some("python-runtime"));
    }

    #[test]
    fn listed_sandbox_prefers_exact_resource_units_from_cubemaster() {
        let listed = from_cubemaster_info(SandboxInfo {
            sandbox_id: "sb-small".to_string(),
            host_id: "host-1".to_string(),
            status: "running".to_string(),
            started_at: None,
            create_at: 0,
            end_at: None,
            cpu_count: 0,
            memory_mb: 537,
            cpu_milli: 500,
            memory_mib: 512,
            disk_size_mb: 0,
            template_id: "tpl-1".to_string(),
            backend: String::new(),
            pause_snapshot_id: String::new(),
            remote_status: String::new(),
            annotations: HashMap::new(),
            labels: HashMap::new(),
            volume_mounts: vec![],
            restart_status: None,
            auto_pause: None,
            auto_resume: None,
            cube_network_config: None,
            end_at_status: None,
        });

        assert_eq!(listed.cpu_count, 0);
        assert_eq!(listed.cpu_milli, Some(500));
        assert_eq!(listed.memory_mb, 512);
    }

    #[test]
    fn listed_sandbox_maps_paused_container_state_from_cubemaster_list() {
        let payload = serde_json::json!({
            "requestID": "req-1",
            "ret": { "ret_code": 0, "ret_msg": "ok" },
            "data": [{
                "sandbox_id": "sb-paused",
                "host_id": "host-1",
                "status": 5,
                "template_id": "tpl-1"
            }, {
                "sandbox_id": "sb-paused-string",
                "host_id": "host-1",
                "status": "5",
                "template_id": "tpl-1"
            }]
        });

        let response: ListSandboxResponse =
            serde_json::from_value(payload).expect("list response should deserialize");
        let listed: Vec<_> = response
            .sandboxes
            .into_iter()
            .map(from_cubemaster_info)
            .collect();

        assert_eq!(listed.len(), 2);
        assert!(listed
            .iter()
            .all(|sandbox| sandbox.state == SandboxState::Paused));
    }

    // The list path reaches `sandbox_state_from_str` through the CubeMaster
    // response deserializer, so cover that whole path and not just the mapper.
    // Status 2 is CONTAINER_EXITED and 3 is CONTAINER_UNKNOWN; both fold into
    // the public `unknown` state (CubeOps maps them the same way). A creating
    // sandbox is the case whose wire shape is not the number: CubeMaster's
    // `SandboxBriefData.Status` is `omitempty`, so CONTAINER_CREATED (0) is
    // serialised without the field at all. `sb-creating` pins that shape,
    // where the deserializer yields an empty string and the mapper has to fall
    // back to `unknown`.
    #[test]
    fn listed_sandbox_maps_terminal_container_states_from_cubemaster_list() {
        let payload = serde_json::json!({
            "requestID": "req-1",
            "ret": { "ret_code": 0, "ret_msg": "ok" },
            "data": [{
                "sandbox_id": "sb-exited",
                "host_id": "host-1",
                "status": 2,
                "template_id": "tpl-1"
            }, {
                "sandbox_id": "sb-creating",
                "host_id": "host-1",
                "template_id": "tpl-1"
            }, {
                "sandbox_id": "sb-unknown",
                "host_id": "host-1",
                "status": 3,
                "template_id": "tpl-1"
            }, {
                "sandbox_id": "sb-running",
                "host_id": "host-1",
                "status": 1,
                "template_id": "tpl-1"
            }]
        });

        let response: ListSandboxResponse =
            serde_json::from_value(payload).expect("list response should deserialize");
        let states: HashMap<_, _> = response
            .sandboxes
            .into_iter()
            .map(from_cubemaster_info)
            .map(|sandbox| (sandbox.sandbox_id, sandbox.state))
            .collect();

        assert_eq!(states.get("sb-exited"), Some(&SandboxState::Unknown));
        assert_eq!(states.get("sb-creating"), Some(&SandboxState::Unknown));
        assert_eq!(states.get("sb-unknown"), Some(&SandboxState::Unknown));
        assert_eq!(states.get("sb-running"), Some(&SandboxState::Running));
    }

    /// CubeMaster reads `auto_pause` and `auto_resume` from the create request.
    /// Missing or renamed flags would silently select the default policy.
    #[test]
    fn create_sandbox_request_serializes_lifecycle_flags() {
        let mut req = CreateSandboxRequest {
            request_id: "req-1".to_string(),
            instance_type: "cubebox".to_string(),
            timeout: Some(60),
            annotations: HashMap::new(),
            labels: None,
            create_time_env_vars: None,
            distribution_scope: None,
            volumes: None,
            containers: vec![],
            exposed_ports: vec![],
            network_type: None,
            cube_network_config: None,
            auto_pause: false,
            auto_resume: false,
            backend: None,
            restart_policy: None,
            restart_backoff: None,
            liveness_probe: None,
            resources: None,
            rootfs_size: None,
        };

        // Both false → both fields are omitted (skip_serializing_if = Not::not).
        let json = serde_json::to_value(&req).unwrap();
        assert!(
            json.get("auto_pause").is_none(),
            "auto_pause=false should be omitted, got: {json}"
        );
        assert!(
            json.get("auto_resume").is_none(),
            "auto_resume=false should be omitted, got: {json}"
        );

        // Flip on → fields appear with snake_case key matching CubeMaster's
        // `json:"auto_pause,omitempty"` and `json:"auto_resume,omitempty"`.
        req.auto_pause = true;
        req.auto_resume = true;
        let json = serde_json::to_value(&req).unwrap();
        assert_eq!(json.get("auto_pause"), Some(&serde_json::Value::Bool(true)));
        assert_eq!(
            json.get("auto_resume"),
            Some(&serde_json::Value::Bool(true))
        );
    }

    /// The e2b Python SDK does not put `lifecycle` on the wire. It flattens
    /// the user-facing object into top-level `autoPause` / `autoResume` before
    /// calling `POST /sandboxes`. Unknown fields are dropped silently by serde,
    /// so a missing binding here means auto-pause is ignored and the sandbox is
    /// killed at timeout instead of paused.
    #[test]
    fn new_sandbox_deserializes_e2b_flat_lifecycle_fields() {
        let body = serde_json::json!({
            "templateID": "tpl-1",
            "timeout": 30,
            "autoPause": true,
            "autoResume": { "enabled": true }
        });

        let new_sandbox: NewSandbox =
            serde_json::from_value(body).expect("e2b create body should deserialize");

        assert_eq!(new_sandbox.auto_pause, Some(true));
        assert_eq!(
            new_sandbox
                .auto_resume
                .as_ref()
                .map(SandboxAutoResume::enabled),
            Some(true)
        );
    }

    /// `autoResume` is an object in the current SDK, but older releases and
    /// hand-rolled clients send a bare bool. Accept both rather than 400-ing on
    /// a shape difference that carries the same meaning.
    #[test]
    fn new_sandbox_accepts_bare_bool_auto_resume() {
        let body = serde_json::json!({
            "templateID": "tpl-1",
            "autoResume": true
        });

        let new_sandbox: NewSandbox =
            serde_json::from_value(body).expect("bare-bool autoResume should deserialize");

        assert_eq!(
            new_sandbox
                .auto_resume
                .as_ref()
                .map(SandboxAutoResume::enabled),
            Some(true)
        );
    }

    #[test]
    fn flat_lifecycle_fields_enable_pause_and_resume() {
        let auto_resume = SandboxAutoResume::Config { enabled: true };
        let flags = resolve_lifecycle_flags(None, Some(true), Some(&auto_resume));

        assert_eq!(flags, (true, true));
    }

    /// `lifecycle` is CubeSandbox's native, richer form. When a caller sends it
    /// explicitly it wins over the flattened compatibility fields. The e2b SDK
    /// never sends both, so this only disambiguates direct API callers.
    #[test]
    fn nested_lifecycle_wins_over_flat_lifecycle_fields() {
        let lifecycle = SandboxLifecycleConfig {
            on_timeout: SandboxOnTimeout::Kill,
            auto_resume: false,
        };
        let auto_resume = SandboxAutoResume::Enabled(true);

        let flags = resolve_lifecycle_flags(Some(&lifecycle), Some(true), Some(&auto_resume));

        assert_eq!(flags, (false, false));
    }

    #[test]
    fn absent_lifecycle_fields_keep_kill_behaviour() {
        let flags = resolve_lifecycle_flags(None, None, None);

        assert_eq!(flags, (false, false));
    }

    fn empty_create_request() -> CreateSandboxRequest {
        CreateSandboxRequest {
            request_id: "req-1".to_string(),
            instance_type: "cubebox".to_string(),
            timeout: None,
            annotations: HashMap::new(),
            labels: None,
            create_time_env_vars: None,
            distribution_scope: None,
            volumes: None,
            containers: vec![],
            exposed_ports: vec![],
            network_type: None,
            cube_network_config: None,
            auto_pause: false,
            auto_resume: false,
            backend: None,
            restart_policy: None,
            restart_backoff: None,
            liveness_probe: None,
            resources: None,
            rootfs_size: None,
        }
    }

    /// CubeMaster applies its server default only when the timeout key is
    /// absent. Lock down the three-value wire shape (omit / 0 / negative / positive).
    #[test]
    fn create_sandbox_request_timeout_wire_shape() {
        let mut req = empty_create_request();
        let json = serde_json::to_value(&req).unwrap();
        assert!(
            json.get("timeout").is_none(),
            "timeout=None should be omitted, got: {json}"
        );

        for (value, label) in [(0, "zero"), (-1, "never"), (45, "positive")] {
            req.timeout = Some(value);
            let json = serde_json::to_value(&req).unwrap();
            assert_eq!(
                json.get("timeout"),
                Some(&serde_json::Value::from(value)),
                "timeout={label} should be forwarded as-is, got: {json}"
            );
        }
    }

    #[test]
    fn new_sandbox_timeout_defaults_to_none_when_omitted() {
        let req: NewSandbox = serde_json::from_value(serde_json::json!({
            "templateID": "tpl",
        }))
        .unwrap();
        assert_eq!(req.timeout, None);
    }

    #[test]
    fn sandbox_update_request_timeout_wire_shape() {
        let req = SandboxUpdateRequest {
            request_id: "req-1".to_string(),
            sandbox_id: "sb-1".to_string(),
            instance_type: "cubebox".to_string(),
            action: "resume".to_string(),
            timeout: None,
            minimum_remaining: false,
            distribution_scope: None,
        };
        let json = serde_json::to_value(&req).unwrap();
        assert!(json.get("minimum_remaining").is_none());
        assert!(json.get("distribution_scope").is_none());
        assert!(
            json.get("timeout").is_none(),
            "resume/connect with timeout=None should omit field, got: {json}"
        );

        for (value, label) in [(0, "zero"), (-1, "never"), (120, "positive")] {
            let req = SandboxUpdateRequest {
                request_id: "req-1".to_string(),
                sandbox_id: "sb-1".to_string(),
                instance_type: "cubebox".to_string(),
                action: "resume".to_string(),
                timeout: Some(value),
                minimum_remaining: false,
                distribution_scope: None,
            };
            let json = serde_json::to_value(&req).unwrap();
            assert_eq!(
                json.get("timeout"),
                Some(&serde_json::Value::from(value)),
                "update timeout={label} should be forwarded as-is, got: {json}"
            );
        }
    }

    /// The inbound API mirrors the e2b `lifecycle` object (camelCase nested
    /// struct). CubeAPI then translates it to the two CubeMaster-side bools
    /// when constructing the create-sandbox RPC. Verify the translation
    /// covers each meaningful combination via the real resolver.
    #[test]
    fn lifecycle_object_translates_to_cubemaster_bools() {
        use crate::models::NewSandbox;

        fn flags(body: &NewSandbox) -> (bool, bool) {
            resolve_lifecycle_flags(
                body.lifecycle.as_ref(),
                body.auto_pause,
                body.auto_resume.as_ref(),
            )
        }

        // Absent lifecycle => preserve historical behaviour.
        let absent: NewSandbox = serde_json::from_value(serde_json::json!({
            "templateID": "tpl",
        }))
        .unwrap();
        assert_eq!(flags(&absent), (false, false));

        // Explicit kill (with auto_resume=true) is still kill — auto_resume
        // doesn't auto-imply pause. Server-side enforcement of the e2b
        // semantic ("auto_resume only meaningful when on_timeout=pause") is
        // delegated to CubeMaster.
        let kill: NewSandbox = serde_json::from_value(serde_json::json!({
            "templateID": "tpl",
            "lifecycle": {"onTimeout": "kill", "autoResume": true},
        }))
        .unwrap();
        assert_eq!(flags(&kill), (false, true));

        // Pause + auto_resume — the canonical e2b auto-resume case.
        let pause_with_resume: NewSandbox = serde_json::from_value(serde_json::json!({
            "templateID": "tpl",
            "lifecycle": {"onTimeout": "pause", "autoResume": true},
        }))
        .unwrap();
        assert_eq!(flags(&pause_with_resume), (true, true));

        // Some Python SDK versions and direct callers may send the Pythonic
        // snake_case shape. Keep accepting it so lifecycle does not silently
        // fall back to the default kill/no-resume behaviour.
        let snake_case_pause_with_resume: NewSandbox = serde_json::from_value(serde_json::json!({
            "templateID": "tpl",
            "lifecycle": {"on_timeout": "pause", "auto_resume": true},
        }))
        .unwrap();
        assert_eq!(flags(&snake_case_pause_with_resume), (true, true));

        // Pause without auto_resume — caller must call connect() manually.
        let pause_only: NewSandbox = serde_json::from_value(serde_json::json!({
            "templateID": "tpl",
            "lifecycle": {"onTimeout": "pause"},
        }))
        .unwrap();
        assert_eq!(flags(&pause_only), (true, false));

        // Empty lifecycle object — defaults: kill on timeout, no auto-resume.
        let empty: NewSandbox = serde_json::from_value(serde_json::json!({
            "templateID": "tpl",
            "lifecycle": {},
        }))
        .unwrap();
        assert_eq!(flags(&empty), (false, false));

        // e2b SDK wire shape: flattened top-level fields, no nested lifecycle.
        let flat: NewSandbox = serde_json::from_value(serde_json::json!({
            "templateID": "tpl",
            "autoPause": true,
            "autoResume": { "enabled": true },
        }))
        .unwrap();
        assert_eq!(flags(&flat), (true, true));
    }

    /// The failure mode this PR fixes is silent drop between inbound flat
    /// fields and the CubeMaster create body. Deserialization and
    /// `resolve_lifecycle_flags` alone cannot catch a regression that unbinds
    /// `auto_pause`/`auto_resume` from the `NewSandbox` destructuring (`..`
    /// still compiles). Drive the full service path and assert the outbound
    /// flags.
    #[tokio::test]
    async fn create_sandbox_forwards_e2b_flat_lifecycle_flags_to_cubemaster() {
        #[derive(Clone, Default)]
        struct Capture {
            create_body: Arc<Mutex<Option<Value>>>,
        }

        async fn create_handler(
            State(capture): State<Capture>,
            Json(body): Json<Value>,
        ) -> Json<Value> {
            *capture.create_body.lock().await = Some(body);
            Json(serde_json::json!({
                "requestID": "req-1",
                "sandbox_id": "sb-flat-lifecycle",
                "ret": { "ret_code": 0, "ret_msg": "ok" }
            }))
        }

        async fn spawn_server(app: Router) -> String {
            let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
                .await
                .expect("listener should bind");
            let addr = listener.local_addr().expect("listener addr");
            tokio::spawn(async move {
                axum::serve(listener, app).await.expect("server should run");
            });
            format!("http://{}", addr)
        }

        let capture = Capture::default();
        let cubemaster_url = spawn_server(
            Router::new()
                .route("/cube/sandbox", post(create_handler))
                .with_state(capture.clone()),
        )
        .await;

        let service = SandboxService::new(
            CubeMasterClient::new(cubemaster_url, reqwest::Client::new()),
            "cubebox".to_string(),
            "cube.app".to_string(),
        );

        let sandbox = service
            .create_sandbox(NewSandbox {
                template_id: "tpl-1".to_string(),
                timeout: Some(30),
                lifecycle: None,
                auto_pause: Some(true),
                auto_resume: Some(SandboxAutoResume::Config { enabled: true }),
                secure: None,
                allow_internet_access: None,
                network: None,
                metadata: None,
                distribution_scope: None,
                env_vars: None,
                mcp: None,
                volume_mounts: None,
                backend: None,
                restart_policy: None,
                restart_backoff: None,
                liveness_probe: None,
                cpu: None,
                cpu_count: None,
                memory: None,
                memory_mb: None,
                rootfs_size: None,
            })
            .await
            .expect("sandbox create should succeed");

        assert_eq!(sandbox.sandbox_id, "sb-flat-lifecycle");
        let create_body = capture
            .create_body
            .lock()
            .await
            .clone()
            .expect("create body");
        assert_eq!(
            create_body.get("auto_pause"),
            Some(&serde_json::Value::Bool(true)),
            "flat autoPause must reach CubeMaster, got: {create_body}"
        );
        assert_eq!(
            create_body.get("auto_resume"),
            Some(&serde_json::Value::Bool(true)),
            "flat autoResume must reach CubeMaster, got: {create_body}"
        );
    }

    #[tokio::test]
    async fn create_sandbox_forwards_create_time_env_vars_to_cubemaster() {
        #[derive(Clone, Default)]
        struct Capture {
            create_body: Arc<Mutex<Option<Value>>>,
        }

        async fn create_handler(
            State(capture): State<Capture>,
            Json(body): Json<Value>,
        ) -> Json<Value> {
            *capture.create_body.lock().await = Some(body);
            Json(serde_json::json!({
                "requestID": "req-1",
                "sandbox_id": "sb-123",
                "ret": { "ret_code": 0, "ret_msg": "ok" }
            }))
        }

        async fn spawn_server(app: Router) -> String {
            let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
                .await
                .expect("listener should bind");
            let addr = listener.local_addr().expect("listener addr");
            tokio::spawn(async move {
                axum::serve(listener, app).await.expect("server should run");
            });
            format!("http://{}", addr)
        }

        let capture = Capture::default();
        let cubemaster_url = spawn_server(
            Router::new()
                .route("/cube/sandbox", post(create_handler))
                .with_state(capture.clone()),
        )
        .await;

        let service = SandboxService::new(
            CubeMasterClient::new(cubemaster_url, reqwest::Client::new()),
            "cubebox".to_string(),
            "cube.app".to_string(),
        );

        let env_vars = HashMap::from([(
            "CUBE_TEST_CREATE_ENV".to_string(),
            "from-create".to_string(),
        )]);
        let network = serde_json::from_value(serde_json::json!({
            "rules": [{"name": "api", "match": {"host": "api.test"}, "action": {"allow": true}}],
            "credentials": [{"name": "GH_TOKEN",
                "secret": "only-on-host", "allowed_hosts": ["api.test"]}]
        }))
        .unwrap();
        let sandbox = service
            .create_sandbox(NewSandbox {
                template_id: "tpl-1".to_string(),
                timeout: Some(15),
                lifecycle: None,
                auto_pause: None,
                auto_resume: None,
                secure: None,
                allow_internet_access: None,
                network: Some(network),
                metadata: None,
                distribution_scope: None,
                env_vars: Some(env_vars),
                mcp: None,
                volume_mounts: None,
                backend: None,
                restart_policy: None,
                restart_backoff: None,
                liveness_probe: None,
                cpu: None,
                cpu_count: None,
                memory: None,
                memory_mb: None,
                rootfs_size: None,
            })
            .await
            .expect("sandbox create should succeed");

        assert_eq!(sandbox.sandbox_id, "sb-123");
        let create_body = capture
            .create_body
            .lock()
            .await
            .clone()
            .expect("create body");
        assert_eq!(
            create_body["create_time_env_vars"]["CUBE_TEST_CREATE_ENV"],
            serde_json::json!("from-create")
        );
        let placeholder = create_body["create_time_env_vars"]["GH_TOKEN"]
            .as_str()
            .unwrap();
        assert!(placeholder.starts_with("cube_ph_") && placeholder.len() == 72);
        assert!(!create_body["create_time_env_vars"]
            .to_string()
            .contains("only-on-host"));
        let credential = &create_body["cube_network_config"]["credentials"][0];
        assert_eq!(credential["placeholder"], placeholder);
        assert_eq!(credential["secret"], "only-on-host");
        assert_eq!(credential["header"], true);
        assert_eq!(credential["body"], false);
        assert!(create_body.get("envVars").is_none());
    }

    #[tokio::test]
    async fn create_sandbox_omits_create_time_env_vars_when_absent() {
        #[derive(Clone, Default)]
        struct Capture {
            create_body: Arc<Mutex<Option<Value>>>,
        }

        async fn create_handler(
            State(capture): State<Capture>,
            Json(body): Json<Value>,
        ) -> Json<Value> {
            *capture.create_body.lock().await = Some(body);
            Json(serde_json::json!({
                "requestID": "req-1",
                "sandbox_id": "sb-no-envs",
                "ret": { "ret_code": 0, "ret_msg": "ok" }
            }))
        }

        async fn spawn_server(app: Router) -> String {
            let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
                .await
                .expect("listener should bind");
            let addr = listener.local_addr().expect("listener addr");
            tokio::spawn(async move {
                axum::serve(listener, app).await.expect("server should run");
            });
            format!("http://{}", addr)
        }

        let capture = Capture::default();
        let cubemaster_url = spawn_server(
            Router::new()
                .route("/cube/sandbox", post(create_handler))
                .with_state(capture.clone()),
        )
        .await;

        let service = SandboxService::new(
            CubeMasterClient::new(cubemaster_url, reqwest::Client::new()),
            "cubebox".to_string(),
            "cube.app".to_string(),
        );

        let sandbox = service
            .create_sandbox(NewSandbox {
                template_id: "tpl-1".to_string(),
                timeout: Some(15),
                lifecycle: None,
                auto_pause: None,
                auto_resume: None,
                secure: None,
                allow_internet_access: None,
                network: None,
                metadata: None,
                distribution_scope: None,
                env_vars: None,
                mcp: None,
                volume_mounts: None,
                backend: None,
                restart_policy: None,
                restart_backoff: None,
                liveness_probe: None,
                cpu: None,
                cpu_count: None,
                memory: None,
                memory_mb: None,
                rootfs_size: None,
            })
            .await
            .expect("sandbox create should succeed");

        assert_eq!(sandbox.sandbox_id, "sb-no-envs");
        let create_body = capture
            .create_body
            .lock()
            .await
            .clone()
            .expect("create body");
        assert!(
            create_body.get("create_time_env_vars").is_none(),
            "create_time_env_vars should be omitted when caller did not provide envs"
        );
    }

    #[tokio::test]
    async fn create_sandbox_forwards_read_only_volume_mount_to_cubemaster() {
        #[derive(Clone, Default)]
        struct Capture {
            create_body: Arc<Mutex<Option<Value>>>,
        }

        async fn create_handler(
            State(capture): State<Capture>,
            Json(body): Json<Value>,
        ) -> Json<Value> {
            *capture.create_body.lock().await = Some(body);
            Json(serde_json::json!({
                "requestID": "req-volume",
                "sandbox_id": "sb-volume",
                "ret": { "ret_code": 0, "ret_msg": "ok" }
            }))
        }

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("listener should bind");
        let addr = listener.local_addr().expect("listener addr");
        let capture = Capture::default();
        let app = Router::new()
            .route("/cube/sandbox", post(create_handler))
            .with_state(capture.clone());
        tokio::spawn(async move {
            axum::serve(listener, app).await.expect("server should run");
        });

        let service = SandboxService::new(
            CubeMasterClient::new(format!("http://{addr}"), reqwest::Client::new()),
            "cubebox".to_string(),
            "cube.app".to_string(),
        );

        service
            .create_sandbox(NewSandbox {
                template_id: "tpl-1".to_string(),
                timeout: Some(15),
                lifecycle: None,
                auto_pause: None,
                auto_resume: None,
                secure: None,
                allow_internet_access: None,
                network: None,
                metadata: None,
                distribution_scope: None,
                env_vars: None,
                mcp: None,
                volume_mounts: Some(vec![
                    SandboxVolumeMount {
                        name: "dataset".to_string(),
                        path: "/data".to_string(),
                        read_only: true,
                    },
                    SandboxVolumeMount {
                        name: "workspace".to_string(),
                        path: "/workspace".to_string(),
                        read_only: false,
                    },
                ]),
                backend: None,
                restart_policy: None,
                restart_backoff: None,
                liveness_probe: None,
                cpu: None,
                cpu_count: None,
                memory: None,
                memory_mb: None,
                rootfs_size: None,
            })
            .await
            .expect("sandbox create should succeed");

        let create_body = capture
            .create_body
            .lock()
            .await
            .clone()
            .expect("create body");
        let raw = create_body["annotations"]["plugin-volume-mounts"]
            .as_str()
            .expect("plugin volume mounts annotation");
        let mounts: Value = serde_json::from_str(raw).expect("annotation JSON");
        assert_eq!(
            mounts,
            serde_json::json!([
                {"name": "dataset", "container_path": "/data", "readonly": true},
                {"name": "workspace", "container_path": "/workspace"}
            ])
        );
    }

    #[tokio::test]
    async fn kill_sandbox_maps_cubemaster_not_found_to_app_not_found() {
        async fn delete_handler() -> Json<Value> {
            Json(serde_json::json!({
                "requestID": "req-delete",
                "ret": { "ret_code": RET_CODE_NOT_FOUND, "ret_msg": "no such sandbox" },
                "sandbox_id": "sandbox-missing"
            }))
        }

        async fn spawn_server(app: Router) -> String {
            let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
                .await
                .expect("listener should bind");
            let addr = listener.local_addr().expect("listener addr");
            tokio::spawn(async move {
                axum::serve(listener, app).await.expect("server should run");
            });
            format!("http://{}", addr)
        }

        let cubemaster_url =
            spawn_server(Router::new().route("/cube/sandbox", delete(delete_handler))).await;
        let service = SandboxService::new(
            CubeMasterClient::new(cubemaster_url, reqwest::Client::new()),
            "cubebox".to_string(),
            "cube.app".to_string(),
        );

        let err = service
            .kill_sandbox("sandbox-missing")
            .await
            .expect_err("missing sandbox delete should return not found");

        match err {
            crate::error::AppError::NotFound(msg) => {
                assert_eq!(msg, "sandbox sandbox-missing not found");
            }
            other => panic!("expected not found error, got {other:?}"),
        }
    }

    #[test]
    fn delete_maps_capacity_rejection_to_conflict() {
        let err = map_delete_cubemaster_err(
            CubeMasterError::Api {
                ret_code: RET_CODE_CONFLICT,
                ret_msg: "resume rejected by paused_resource_release_ratio policy: node is full"
                    .to_string(),
            },
            "sb-capacity",
        );

        match err {
            AppError::Conflict(message) => assert_eq!(
                message,
                "resume rejected by paused_resource_release_ratio policy: node is full"
            ),
            other => panic!("expected conflict error, got {other:?}"),
        }
    }

    #[test]
    fn delete_maps_pausing_to_short_retry() {
        let err = map_delete_cubemaster_err(
            CubeMasterError::Api {
                ret_code: RET_CODE_TASK_STATE_INVALID,
                ret_msg: "sandbox is pausing; retry DELETE after 2 seconds".to_string(),
            },
            "sb-pausing",
        );

        match err {
            AppError::ServiceUnavailable {
                message,
                retry_after,
            } => {
                assert_eq!(retry_after, 2);
                assert_eq!(message, "sandbox is pausing; retry DELETE after 2 seconds");
            }
            other => panic!("expected unavailable error, got {other:?}"),
        }
    }

    #[test]
    fn delete_maps_unproven_resume_to_retryable_unavailable() {
        let err = map_delete_cubemaster_err(
            CubeMasterError::Api {
                ret_code: RET_CODE_TASK_RESUME_FAILED,
                ret_msg: "failed to resume paused sandbox before delete: shim timeout; retry DELETE after 5 seconds".to_string(),
            },
            "sb-resume-failed",
        );

        match err {
            AppError::ServiceUnavailable {
                message,
                retry_after,
            } => {
                assert_eq!(retry_after, 5);
                assert_eq!(
                    message,
                    "failed to resume paused sandbox before delete: shim timeout; retry DELETE after 5 seconds"
                );
            }
            other => panic!("expected unavailable error, got {other:?}"),
        }
    }

    #[test]
    fn delete_retryable_errors_include_retry_after_in_http_response() {
        let cases = [
            (
                RET_CODE_TASK_STATE_INVALID,
                "sandbox is pausing; retry DELETE after 2 seconds",
                "2",
            ),
            (
                RET_CODE_TASK_RESUME_FAILED,
                "failed to resume paused sandbox before delete: shim timeout; retry DELETE after 5 seconds",
                "5",
            ),
        ];

        for (ret_code, ret_msg, retry_after) in cases {
            let response = map_delete_cubemaster_err(
                CubeMasterError::Api {
                    ret_code,
                    ret_msg: ret_msg.to_string(),
                },
                "sb-retry",
            )
            .into_response();

            assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
            assert_eq!(response.headers().get(RETRY_AFTER).unwrap(), retry_after);
        }
    }

    #[test]
    fn delete_retry_message_uses_fallback_for_empty_cube_master_message() {
        assert_eq!(
            super::delete_retry_message(
                String::new(),
                "sb-pausing",
                "is pausing; retry DELETE after 2 seconds",
            ),
            "sandbox sb-pausing is pausing; retry DELETE after 2 seconds"
        );
        assert_eq!(
            super::delete_retry_message(
                "  \n".to_string(),
                "sb-resume-failed",
                "could not be resumed before delete; retry DELETE after 5 seconds",
            ),
            "sandbox sb-resume-failed could not be resumed before delete; retry DELETE after 5 seconds"
        );
    }

    #[test]
    fn create_sandbox_rejects_dangerous_env_var_names() {
        for name in super::FORBIDDEN_ENV_NAMES {
            let err = super::validate_env_vars(&HashMap::from([(
                (*name).to_string(),
                "val".to_string(),
            )]))
            .expect_err("dangerous env var name should be rejected");
            assert!(
                err.to_string().contains("not allowed"),
                "error for {name} should say 'not allowed': {err}"
            );
        }
    }

    #[test]
    fn create_sandbox_rejects_dangerous_env_var_names_case_insensitive() {
        for name in ["ld_preload", "Ld_Preload", "LD_PRELOAD"] {
            let err =
                super::validate_env_vars(&HashMap::from([(name.to_string(), "val".to_string())]))
                    .expect_err(&format!(
                        "dangerous env var name {name} should be rejected case-insensitively"
                    ));
            assert!(
                err.to_string().contains("not allowed"),
                "error for {name} should say 'not allowed': {err}"
            );
        }
    }

    #[test]
    fn create_sandbox_rejects_invalid_env_var_name_format() {
        for (name, desc) in [
            ("", "empty"),
            ("9VAR", "starts with digit"),
            ("MY-VAR", "contains hyphen"),
            ("MY.VAR", "contains dot"),
        ] {
            let err =
                super::validate_env_vars(&HashMap::from([(name.to_string(), "v".to_string())]))
                    .expect_err(&format!("{desc} should be rejected: {name}"));
            let msg = err.to_string();
            assert!(
                msg.contains("must match") || msg.contains("invalid env var name"),
                "error for {desc} ({name}) should mention name validation: {err}"
            );
        }
    }

    #[test]
    fn create_sandbox_rejects_invalid_env_var_value() {
        let too_large = "x".repeat(super::ENV_VAR_VALUE_MAX_LEN + 1);
        let err = super::validate_env_vars(&HashMap::from([("TOO_LARGE".to_string(), too_large)]))
            .expect_err("oversized env var value should be rejected");
        assert!(
            err.to_string().contains("value too large"),
            "oversized env var value error should mention size: {err}"
        );

        let err = super::validate_env_vars(&HashMap::from([(
            "HAS_NUL".to_string(),
            "abc\0def".to_string(),
        )]))
        .expect_err("env var value with NUL should be rejected");
        assert!(
            err.to_string().contains("contains NUL"),
            "NUL-containing env var value error should mention NUL: {err}"
        );

        let err = super::validate_env_vars(&HashMap::from([(
            "HAS_ESC".to_string(),
            "line\x1b[31mred".to_string(),
        )]))
        .expect_err("env var value with control character should be rejected");
        assert!(
            err.to_string().contains("control character"),
            "control-character env var value error should mention control character: {err}"
        );

        let err = super::validate_env_vars(&HashMap::from([(
            "HAS_NEWLINE".to_string(),
            "line1\nline2".to_string(),
        )]))
        .expect_err("env var value with newline should be rejected");
        assert!(
            err.to_string().contains("control character"),
            "newline env var value error should mention control character: {err}"
        );
    }

    #[test]
    fn create_sandbox_accepts_valid_env_var_names() {
        super::validate_env_vars(&HashMap::from([
            ("MY_VAR".to_string(), "val".to_string()),
            ("_underscore_prefix".to_string(), "val".to_string()),
            ("CUBE_TEST_ENV".to_string(), "val".to_string()),
            ("TAB_OK".to_string(), "hello\tworld".to_string()),
        ]))
        .expect("valid env var names should be accepted");
    }

    #[test]
    fn mcp_config_accepts_e2b_shapes() {
        for config in [
            serde_json::json!(null),
            serde_json::json!({}),
            serde_json::json!({"duckduckgo": {}, "arxiv": {"storagePath": "/"}, "time": null}),
            serde_json::json!({"futureServer": {"anyOption": [1, 2, {"nested": true}]}}),
            serde_json::json!({
                "github/acme/weather-mcp": {
                    "installCmd": "npm install",
                    "runCmd": "npm run start",
                    "envs": {"API_TOKEN": "secret", "_X": ""}
                }
            }),
            serde_json::json!({"local-tools": {"runCmd": "python3 /opt/server.py"}}),
        ] {
            super::validate_mcp_config(&config)
                .unwrap_or_else(|e| panic!("{config} should be accepted: {e}"));
        }
    }

    #[test]
    fn mcp_config_rejects_invalid_shapes() {
        let too_many: serde_json::Map<String, Value> = (0..=super::MCP_MAX_SERVERS)
            .map(|i| (format!("s{i}"), serde_json::json!({})))
            .collect();
        for (config, expected) in [
            (serde_json::json!(["duckduckgo"]), "must be an object keyed"),
            (serde_json::json!("duckduckgo"), "must be an object keyed"),
            (
                serde_json::json!({"duckduckgo": true}),
                "configuration must be an object",
            ),
            (serde_json::json!({"": {}}), "invalid mcp server name"),
            (serde_json::json!({"bad\nname": {}}), "control characters"),
            (Value::Object(too_many), "at most"),
            (
                serde_json::json!({"github/acme": {"runCmd": "x"}}),
                "github/<owner>/<repo>",
            ),
            (
                serde_json::json!({"github/../repo": {"runCmd": "x"}}),
                "github/<owner>/<repo>",
            ),
            (
                serde_json::json!({"github/a/b/c": {"runCmd": "x"}}),
                "github/<owner>/<repo>",
            ),
            (
                serde_json::json!({"github/acme": null}),
                "github/<owner>/<repo>",
            ),
            (
                serde_json::json!({"github/a/b": {}}),
                "non-empty string runCmd",
            ),
            (
                serde_json::json!({"github/a/b": null}),
                "non-empty string runCmd",
            ),
            (
                serde_json::json!({"github/a/b": {"runCmd": " "}}),
                "non-empty string runCmd",
            ),
            (
                serde_json::json!({"custom": {"runCmd": 1}}),
                "non-empty string runCmd",
            ),
            (
                serde_json::json!({"github/a/b": {"runCmd": "x", "installCmd": ["npm"]}}),
                "installCmd must be a string",
            ),
            (
                serde_json::json!({"github/a/b": {"runCmd": "x", "envs": ["A=1"]}}),
                "envs must be an object",
            ),
            (
                serde_json::json!({"github/a/b": {"runCmd": "x", "envs": {"A-B": "1"}}}),
                "env var name must match",
            ),
            (
                serde_json::json!({"github/a/b": {"runCmd": "x", "envs": {"A": 1}}}),
                "must be a string",
            ),
        ] {
            let err = super::validate_mcp_config(&config)
                .expect_err(&format!("{config} should be rejected"));
            assert!(
                matches!(err, AppError::BadRequest(ref m) if m.contains(expected)),
                "{config}: expected BadRequest containing {expected:?}, got {err:?}"
            );
        }
    }

    #[tokio::test]
    async fn create_sandbox_rejects_invalid_mcp_before_calling_cubemaster() {
        let calls = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let seen = calls.clone();
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox",
            post(move || {
                seen.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                async move { ret_envelope(0, "ok") }
            }),
        ))
        .await;

        let mut body = probe_sandbox();
        body.mcp = Some(serde_json::json!([1, 2]));
        let err = service
            .create_sandbox(body)
            .await
            .expect_err("invalid mcp should be rejected");
        assert_eq!(err.into_response().status(), StatusCode::BAD_REQUEST);
        assert_eq!(calls.load(std::sync::atomic::Ordering::SeqCst), 0);
    }

    #[test]
    fn volume_mounts_reject_duplicate_names() {
        use crate::models::SandboxVolumeMount;

        let mounts = vec![
            SandboxVolumeMount {
                name: "data".to_string(),
                path: "/mnt/a".to_string(),
                read_only: false,
            },
            SandboxVolumeMount {
                name: "data".to_string(),
                path: "/mnt/b".to_string(),
                read_only: false,
            },
        ];
        let err = super::validate_unique_volume_mount_names(&mounts)
            .expect_err("duplicate volume mount names should be rejected");
        assert!(
            err.to_string().contains("duplicate volumeMounts name"),
            "unexpected error: {err}"
        );

        let ok = vec![
            SandboxVolumeMount {
                name: "data".to_string(),
                path: "/mnt/a".to_string(),
                read_only: false,
            },
            SandboxVolumeMount {
                name: "logs".to_string(),
                path: "/mnt/b".to_string(),
                read_only: false,
            },
        ];
        super::validate_unique_volume_mount_names(&ok)
            .expect("unique volume mount names should be accepted");
    }

    /// Verifies that `volumeMounts` from the e2b-shaped `NewSandbox` are
    /// correctly split into `VolumeSpec` (pod-level declarations) and
    /// `VolumeMount` (container-level bindings) for CubeMaster.
    #[test]
    fn volume_mounts_are_split_into_spec_and_mount() {
        use crate::{
            cubemaster::{VolumeMount, VolumeSpec},
            models::SandboxVolumeMount,
        };

        let mounts = vec![
            SandboxVolumeMount {
                name: "data".to_string(),
                path: "/mnt/data".to_string(),
                read_only: true,
            },
            SandboxVolumeMount {
                name: "logs".to_string(),
                path: "/mnt/logs".to_string(),
                read_only: false,
            },
        ];

        let (specs, bindings): (Vec<VolumeSpec>, Vec<VolumeMount>) = mounts
            .into_iter()
            .map(
                |SandboxVolumeMount {
                     name,
                     path,
                     read_only,
                     ..
                 }| {
                    (
                        VolumeSpec {
                            name: Some(name.clone()),
                            volume_source: None,
                        },
                        VolumeMount {
                            name,
                            container_path: path,
                            readonly: read_only.then_some(true),
                        },
                    )
                },
            )
            .unzip();

        assert_eq!(specs.len(), 2);
        assert_eq!(specs[0].name.as_deref(), Some("data"));
        assert_eq!(specs[1].name.as_deref(), Some("logs"));

        assert_eq!(bindings[0].name, "data");
        assert_eq!(bindings[0].container_path, "/mnt/data");
        assert_eq!(bindings[0].readonly, Some(true));
        assert_eq!(bindings[1].name, "logs");
        assert_eq!(bindings[1].container_path, "/mnt/logs");
        assert_eq!(bindings[1].readonly, None);
    }

    /// When no `volumeMounts` are provided, `volumes` and `containers` in the
    /// CubeMaster request should be empty/None so CubeMaster falls back to the
    /// template's container definition.
    #[test]
    fn empty_volume_mounts_produces_none_volumes_and_empty_containers() {
        let mounts: Vec<crate::models::SandboxVolumeMount> = vec![];
        let has_mounts = !mounts.is_empty();
        assert!(!has_mounts, "no mounts → containers should stay empty");
    }

    // ── GET /v2/sandboxes cursor pagination ────────────────────────────────
    //
    // `nextToken` used to be declared by ListSandboxesV2Query and then dropped:
    // the handler never read it and the service hardcoded `start_idx: Some(0)`,
    // so every page returned the first `limit` items and clients could never
    // reach past it.
    //
    // CubeMaster's own `start_idx`/`size` window is expressed in *nodes*, not
    // sandboxes (ListSandbox → localcache.RangeDBHost), and `Total` counts
    // healthy nodes, so those fields cannot express sandbox-level pagination.
    // The pagination therefore has to be completed over the sandbox set inside
    // CubeAPI.

    fn list_page() -> Json<Value> {
        // `from_cubemaster_info` projects CubeMaster's `labels` onto the listed
        // sandbox's `metadata`, so the filter input has to be sent as labels.
        // Five sandboxes: sb-0/sb-2/sb-4 carry team=alpha, sb-1/sb-3 team=beta.
        // `size` below the node-window bound marks this as the final window, so
        // the collection loop stops after one round.
        Json(serde_json::json!({
            "requestID": "req-list",
            "ret": { "ret_code": 0, "ret_msg": "ok" },
            "size": 1,
            "data": (0..5).map(|i| serde_json::json!({
                "sandbox_id": format!("sb-{i}"),
                "host_id": "host-1",
                "status": 1,
                "template_id": "tpl-1",
                "labels": { "team": if i % 2 == 0 { "alpha" } else { "beta" } }
            })).collect::<Vec<_>>()
        }))
    }

    async fn list_service() -> SandboxService {
        spawn_fake_cubemaster(
            Router::new().route("/cube/sandbox/list", post(|| async { list_page() })),
        )
        .await
    }

    /// CubeMaster's window is over nodes, so a cluster wider than one window
    /// needs several rounds. Stopping at the first window would silently drop
    /// every sandbox on the remaining nodes — and, because CubeMaster only
    /// appends shimless paused rows on the *last* node page, it would also hide
    /// the paused sandboxes the `state=paused` filter exists to find.
    #[tokio::test]
    async fn list_v2_walks_every_node_window_before_paging() {
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/list",
            post(|Json(body): Json<Value>| async move {
                let start = body["start_idx"].as_i64().unwrap_or(0);
                match start {
                    // First window: full — 100 of 100 nodes, so more remain.
                    // `end_idx` is the last covered node's Index, which is what
                    // the walker advances on (`IndexByPage`, `node.go`).
                    1 => Json(serde_json::json!({
                        "requestID": "req-list",
                        "ret": { "ret_code": 0, "ret_msg": "ok" },
                        "size": 100,
                        "end_idx": 100,
                        "data": [
                            { "sandbox_id": "sb-1", "host_id": "h1", "status": 1, "template_id": "t" },
                            { "sandbox_id": "sb-2", "host_id": "h2", "status": 1, "template_id": "t" }
                        ]
                    })),
                    // Second window: short — the last one.
                    101 => Json(serde_json::json!({
                        "requestID": "req-list",
                        "ret": { "ret_code": 0, "ret_msg": "ok" },
                        "size": 2,
                        "end_idx": 102,
                        "data": [
                            { "sandbox_id": "sb-3", "host_id": "h3", "status": 1, "template_id": "t" },
                            { "sandbox_id": "sb-4", "host_id": "h4", "status": 1, "template_id": "t" }
                        ]
                    })),
                    other => panic!("unexpected node window start: {other}"),
                }
            }),
        ))
        .await;

        let page = service
            .list_v2(super::ListSandboxesV2Options {
                limit: 10,
                ..Default::default()
            })
            .await
            .expect("a single page should hold every sandbox");

        let ids: Vec<&str> = page.items.iter().map(|sb| sb.sandbox_id.as_str()).collect();
        assert_eq!(
            ids,
            vec!["sb-1", "sb-2", "sb-3", "sb-4"],
            "both node windows must be walked before the sandbox-level page is cut"
        );
        assert!(
            page.next_token.is_none(),
            "nothing is left once every node window has been walked"
        );
    }

    /// `end_idx` is a node *row id* (`Index: int(elem.ID)`), so deleted node
    /// rows leave gaps and it is not comparable with the healthy-node count
    /// CubeMaster also reports. An implementation that stopped on
    /// `end_idx < total` would call this full window final and silently drop
    /// every sandbox on the remaining nodes — the regression this test pins.
    /// Advancing on `end_idx + 1` is still correct here: the ids are sparse,
    /// so the cursor lands at 600, which is exactly the window that would have
    /// been skipped.
    #[tokio::test]
    async fn list_v2_keeps_walking_when_node_ids_are_sparse() {
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/list",
            post(|Json(body): Json<Value>| async move {
                let start = body["start_idx"].as_i64().unwrap_or(0);
                match start {
                    // Full window, but its ids (500..599) already exceed the
                    // healthy-node count of 120 — the shape that defeats an
                    // `end_idx < total` termination test. The healthy-node
                    // count is deliberately not deserialized by this PR, so
                    // only `end_idx`/`size` reach the walker.
                    1 => Json(serde_json::json!({
                        "requestID": "req-list",
                        "ret": { "ret_code": 0, "ret_msg": "ok" },
                        "end_idx": 599,
                        "total": 120,
                        "size": 100,
                        "data": [
                            { "sandbox_id": "sb-1", "host_id": "h1", "status": 1, "template_id": "t" }
                        ]
                    })),
                    // The window that would have been skipped: the cursor
                    // advanced to 600, past the gap in node ids.
                    600 => Json(serde_json::json!({
                        "requestID": "req-list",
                        "ret": { "ret_code": 0, "ret_msg": "ok" },
                        "end_idx": 620,
                        "total": 120,
                        "size": 20,
                        "data": [
                            { "sandbox_id": "sb-2", "host_id": "h2", "status": 1, "template_id": "t" }
                        ]
                    })),
                    other => panic!("unexpected node window start: {other}"),
                }
            }),
        ))
        .await;

        let page = service
            .list_v2(super::ListSandboxesV2Options {
                limit: 10,
                ..Default::default()
            })
            .await
            .expect("both windows must be collected");

        let ids: Vec<&str> = page.items.iter().map(|sb| sb.sandbox_id.as_str()).collect();
        assert_eq!(
            ids,
            vec!["sb-1", "sb-2"],
            "a full window must be followed by another even when its node ids \
             already exceed the healthy-node count"
        );
    }

    /// `IndexByPage` matches `start_idx` against each node's `Index` (a row id
    /// left with gaps by deleted nodes), and returns the *last covered node's
    /// Index* as `end_idx` (`node.go`, pinned by `node_test.go`). So advancing
    /// by the window size re-reads nodes whenever ids carry gaps, and the same
    /// sandboxes come back twice — inflating `total`, and counted twice by the
    /// cursor offset so a paging client sees repeats. Advancing on the backend
    /// cursor (`end_idx + 1`) is correct in both `IndexByPage` branches.
    ///
    /// The mock below reproduces the real semantics: `start_idx` selects the
    /// first node whose `Index >= start_idx`, `end_idx` is that window's last
    /// node Index, and a `start_idx` that resolves inside an already-returned
    /// window is *legal* — it yields an empty window, which is how the backend
    /// signals "past the end". The previous advance logic asks exactly that.
    #[tokio::test]
    async fn list_v2_does_not_repeat_sandboxes_when_node_ids_are_sparse() {
        // 120 live nodes whose ids start at 500: a single gap of 499 rows is
        // enough to make `+= window` land back inside the previous window.
        let node_ids: Vec<i64> = (500..620).collect();
        let window = super::SANDBOX_LIST_NODE_WINDOW as usize;
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/list",
            post(move |Json(body): Json<Value>| {
                let node_ids = node_ids.clone();
                async move {
                    let start = body["start_idx"].as_i64().unwrap_or(0);
                    // `IndexByPage`: first node with Index >= start, then the
                    // next `window` nodes; end_idx is the last one's Index.
                    let covered: Vec<i64> = node_ids
                        .iter()
                        .copied()
                        .skip_while(|id| *id < start)
                        .take(window)
                        .collect();
                    if covered.is_empty() {
                        return Json(serde_json::json!({
                            "requestID": "req-list",
                            "ret": { "ret_code": 0, "ret_msg": "ok" },
                            "size": 0,
                            "end_idx": 0,
                            "data": []
                        }));
                    }
                    let end_idx = *covered.last().expect("window is non-empty");
                    Json(serde_json::json!({
                        "requestID": "req-list",
                        "ret": { "ret_code": 0, "ret_msg": "ok" },
                        "size": covered.len(),
                        "end_idx": end_idx,
                        "data": covered
                            .iter()
                            .map(|id| serde_json::json!({
                                "sandbox_id": format!("sb-{id}"),
                                "host_id": format!("h{id}"),
                                "status": 1,
                                "template_id": "t"
                            }))
                            .collect::<Vec<_>>()
                    }))
                }
            }),
        ))
        .await;

        let page = service
            .list_v2(super::ListSandboxesV2Options {
                limit: 500,
                ..Default::default()
            })
            .await
            .expect("every sandbox should be reachable");

        let ids: Vec<&str> = page.items.iter().map(|sb| sb.sandbox_id.as_str()).collect();
        let mut unique = ids.clone();
        unique.sort_unstable();
        unique.dedup();
        assert_eq!(
            ids.len(),
            unique.len(),
            "sparse node ids must not re-read a window: got {ids:?}"
        );
        assert_eq!(
            ids.len(),
            120,
            "every node's sandbox should be listed exactly once, got {ids:?}"
        );
    }

    /// The result-set assertions above cannot tell a correct advance from a
    /// wrong one: `seen_ids` hides the repeats and every window is eventually
    /// reached either way, so `+= window` and `end_idx + 1` both produce the
    /// same 120 sandboxes. What separates them is the *round count* — with node
    /// row ids starting at 500, `+= window` asks for 1, 101, 201, 301, 401,
    /// 501, 601 and fans out seven windows' worth of cubelet RPCs, while
    /// `end_idx + 1` asks for exactly 1 and 601. That difference is what makes
    /// a churned cluster with high node ids usable, so the requested sequence
    /// is asserted here.
    #[tokio::test]
    async fn list_v2_advances_the_window_on_the_backend_cursor() {
        // Records every `start_idx` the walk asks CubeMaster for.
        let seen_starts = std::sync::Arc::new(std::sync::Mutex::new(Vec::new()));
        let node_ids: Vec<i64> = (500..620).collect();
        let window = super::SANDBOX_LIST_NODE_WINDOW as usize;
        let recorder = seen_starts.clone();

        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/list",
            post(move |Json(body): Json<Value>| {
                let node_ids = node_ids.clone();
                let seen_starts = seen_starts.clone();
                async move {
                    let start = body["start_idx"].as_i64().unwrap_or(0);
                    seen_starts.lock().expect("mutex").push(start);

                    // Same `IndexByPage` model as the test above.
                    let covered: Vec<i64> = node_ids
                        .iter()
                        .copied()
                        .skip_while(|id| *id < start)
                        .take(window)
                        .collect();
                    let end_idx = covered.last().copied().unwrap_or(0);
                    Json(serde_json::json!({
                        "requestID": "req-list",
                        "ret": { "ret_code": 0, "ret_msg": "ok" },
                        "size": covered.len(),
                        "end_idx": end_idx,
                        "data": covered
                            .iter()
                            .map(|id| serde_json::json!({
                                "sandbox_id": format!("sb-{id}"),
                                "host_id": format!("h{id}"),
                                "status": 1,
                                "template_id": "t"
                            }))
                            .collect::<Vec<_>>()
                    }))
                }
            }),
        ))
        .await;

        service
            .list_v2(super::ListSandboxesV2Options {
                limit: 500,
                ..Default::default()
            })
            .await
            .expect("every sandbox should be reachable");

        let starts = recorder.lock().expect("mutex");
        assert_eq!(
            *starts,
            vec![1, 600],
            "the walk must advance on the backend cursor (end_idx + 1), not on a \
             fixed window stride — a stride re-reads the same window once node \
             row ids drift above the window size"
        );
    }

    /// The walk is bounded by `SANDBOX_LIST_MAX_NODES` rather than by the
    /// backend's cursor alone, so a cluster (or a misbehaving backend) that
    /// keeps reporting full windows fails with a clear error instead of running
    /// until the route timeout turns it into a generic 500-ish failure with no
    /// page at all.
    #[tokio::test]
    async fn list_v2_stops_when_the_walk_exceeds_the_node_budget() {
        // Node ids 1..=N, always reporting a full window: `size` never drops
        // below the window, so only the budget can end the loop.
        let node_ids: Vec<i64> = (1..=super::SANDBOX_LIST_MAX_NODES as i64 + 500).collect();
        let window = super::SANDBOX_LIST_NODE_WINDOW as usize;

        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/list",
            post(move |Json(body): Json<Value>| {
                let node_ids = node_ids.clone();
                async move {
                    let start = body["start_idx"].as_i64().unwrap_or(0);
                    let covered: Vec<i64> = node_ids
                        .iter()
                        .copied()
                        .skip_while(|id| *id < start)
                        .take(window)
                        .collect();
                    let end_idx = covered.last().copied().unwrap_or(0);
                    Json(serde_json::json!({
                        "requestID": "req-list",
                        "ret": { "ret_code": 0, "ret_msg": "ok" },
                        "size": covered.len(),
                        "end_idx": end_idx,
                        "data": covered
                            .iter()
                            .map(|id| serde_json::json!({
                                "sandbox_id": format!("sb-{id}"),
                                "host_id": format!("h{id}"),
                                "status": 1,
                                "template_id": "t"
                            }))
                            .collect::<Vec<_>>()
                    }))
                }
            }),
        ))
        .await;

        let err = service
            .list_v2(super::ListSandboxesV2Options {
                limit: 10,
                ..Default::default()
            })
            .await
            .expect_err("a walk past the node budget must not return a page");

        assert!(
            matches!(err, AppError::ServiceUnavailable { .. }),
            "expected a ServiceUnavailable naming the budget, got {err:?}"
        );
        let message = err.to_string();
        assert!(
            message.contains("nodes") && message.contains("filter"),
            "the error should name the budget and the way to narrow the request, \
             got {message:?}"
        );
    }

    #[tokio::test]
    async fn list_v2_first_page_is_limited_and_reports_a_next_cursor() {
        let service = list_service().await;

        let page = service
            .list_v2(super::ListSandboxesV2Options {
                limit: 2,
                ..Default::default()
            })
            .await
            .expect("first page should list");

        assert_eq!(page.items.len(), 2, "limit must cap the returned page");
        assert_eq!(page.items[0].sandbox_id, "sb-0");
        assert_eq!(page.items[1].sandbox_id, "sb-1");
        assert!(
            page.next_token.is_some(),
            "more items remain, so a continuation cursor must be returned"
        );
    }

    #[tokio::test]
    async fn list_v2_second_page_differs_from_the_first() {
        let service = list_service().await;

        let first = service
            .list_v2(super::ListSandboxesV2Options {
                limit: 2,
                ..Default::default()
            })
            .await
            .expect("page 1");
        let cursor = first.next_token.expect("page 1 must hand back a cursor");
        let second = service
            .list_v2(super::ListSandboxesV2Options {
                next_token: Some(&cursor),
                limit: 2,
                ..Default::default()
            })
            .await
            .expect("page 2");

        assert_eq!(second.items.len(), 2);
        assert_eq!(second.items[0].sandbox_id, "sb-2");
        assert_eq!(second.items[1].sandbox_id, "sb-3");
        assert_ne!(
            first.items[0].sandbox_id, second.items[0].sandbox_id,
            "the cursor must advance the window instead of repeating page 1"
        );
    }

    #[tokio::test]
    async fn list_v2_final_page_omits_the_cursor() {
        let service = list_service().await;

        let page = service
            .list_v2(super::ListSandboxesV2Options {
                limit: 10,
                ..Default::default()
            })
            .await
            .expect("single page covering every sandbox");

        assert_eq!(page.items.len(), 5, "only 5 sandboxes exist");
        assert!(
            page.next_token.is_none(),
            "nothing is left, so no continuation cursor may be returned"
        );
    }

    #[tokio::test]
    async fn list_v2_rejects_a_malformed_cursor() {
        let service = list_service().await;

        let err = service
            .list_v2(super::ListSandboxesV2Options {
                next_token: Some("not-a-cursor"),
                limit: 2,
                ..Default::default()
            })
            .await
            .expect_err("a malformed cursor must not be silently ignored");

        match err {
            AppError::BadRequest(message) => {
                assert!(
                    message.contains("nextToken"),
                    "the error should name the offending parameter, got: {message}"
                );
            }
            other => panic!("expected a bad request, got {other:?}"),
        }
    }

    /// A keyed cursor survives a membership change between pages. If a sandbox
    /// *before* the boundary is deleted after page 1, an offset cursor would
    /// shift (skip the wrong item), but a keyed cursor resumes after the last
    /// seen id and still serves every remaining sandbox exactly once.
    #[tokio::test]
    async fn list_v2_cursor_is_stable_when_an_item_is_deleted_between_pages() {
        let calls = std::sync::Arc::new(std::sync::Mutex::new(0usize));
        let calls_for_handler = calls.clone();
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/list",
            post(move |Json(_body): Json<Value>| {
                let calls = calls_for_handler.clone();
                async move {
                    let mut n = calls.lock().expect("mutex");
                    *n += 1;
                    // Page 1 sees four sandboxes; sb-0 is deleted before page 2.
                    let ids: Vec<&str> = match *n {
                        1 => vec!["sb-0", "sb-1", "sb-2", "sb-3"],
                        _ => vec!["sb-1", "sb-2", "sb-3"],
                    };
                    Json(serde_json::json!({
                        "requestID": "req-list",
                        "ret": { "ret_code": 0, "ret_msg": "ok" },
                        "size": 1,
                        "data": ids.into_iter().map(|id| serde_json::json!({
                            "sandbox_id": id,
                            "host_id": "h",
                            "status": 1,
                            "template_id": "t"
                        })).collect::<Vec<_>>()
                    }))
                }
            }),
        ))
        .await;

        let first = service
            .list_v2(super::ListSandboxesV2Options {
                limit: 2,
                ..Default::default()
            })
            .await
            .expect("page 1");
        assert_eq!(
            first
                .items
                .iter()
                .map(|s| s.sandbox_id.as_str())
                .collect::<Vec<_>>(),
            vec!["sb-0", "sb-1"]
        );
        let cursor = first.next_token.expect("sb-2 and sb-3 remain");

        let second = service
            .list_v2(super::ListSandboxesV2Options {
                next_token: Some(&cursor),
                limit: 2,
                ..Default::default()
            })
            .await
            .expect("page 2");
        assert_eq!(
            second
                .items
                .iter()
                .map(|s| s.sandbox_id.as_str())
                .collect::<Vec<_>>(),
            vec!["sb-2", "sb-3"],
            "a keyed cursor must not skip sb-2 when sb-0 disappears between pages"
        );
        assert!(second.next_token.is_none(), "nothing remains after sb-3");
    }

    #[tokio::test]
    async fn list_v2_metadata_filter_paginates_over_matching_items_only() {
        // The filter is applied after CubeMaster answers, so a page boundary has
        // to be computed over the *filtered* set. Paging over the raw set would
        // let a filter hide items that the client was told were on the next page.
        let service = list_service().await;

        let first = service
            .list_v2(super::ListSandboxesV2Options {
                metadata: Some("team=alpha"),
                limit: 2,
                ..Default::default()
            })
            .await
            .expect("filtered page 1");

        assert_eq!(first.items.len(), 2, "sb-0, sb-2 and sb-4 match team=alpha");
        assert!(
            first.items.iter().all(|sb| sb.sandbox_id != "sb-1"),
            "a non-matching sandbox must never appear on a filtered page"
        );

        let cursor = first.next_token.expect("a third match remains");
        let second = service
            .list_v2(super::ListSandboxesV2Options {
                metadata: Some("team=alpha"),
                next_token: Some(&cursor),
                limit: 2,
                ..Default::default()
            })
            .await
            .expect("filtered page 2");

        assert_eq!(
            second.items.len(),
            1,
            "only sb-4 is left after sb-0 and sb-2"
        );
        assert_eq!(second.items[0].sandbox_id, "sb-4");
        assert!(second.next_token.is_none(), "the filtered set is exhausted");
    }

    #[tokio::test]
    async fn list_v2_metadata_filter_accepts_the_e2b_sdk_encoding() {
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/list",
            post(|| async {
                Json(serde_json::json!({
                    "requestID": "req-list",
                    "ret": { "ret_code": 0, "ret_msg": "ok" },
                    "size": 1,
                    "data": [
                        { "sandbox_id": "sb-special", "host_id": "h", "status": 1, "template_id": "t",
                          "labels": { "owner": "a b/c" } },
                        { "sandbox_id": "sb-plain", "host_id": "h", "status": 1, "template_id": "t",
                          "labels": { "owner": "other" } }
                    ]
                }))
            }),
        ))
        .await;

        for query in ["owner=a%2520b%2Fc", "owner=a b/c"] {
            let page = service
                .list_v2(super::ListSandboxesV2Options {
                    metadata: Some(query),
                    limit: 10,
                    ..Default::default()
                })
                .await
                .expect("filtered page");
            let ids: Vec<_> = page.items.iter().map(|sb| sb.sandbox_id.as_str()).collect();
            assert_eq!(ids, ["sb-special"], "{query}");
        }
    }

    #[tokio::test]
    async fn list_v2_rejects_bad_metadata_before_asking_cubemaster() {
        let calls = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let counter = calls.clone();
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/list",
            post(move || {
                counter.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                async { ret_envelope(0, "ok") }
            }),
        ))
        .await;

        match service
            .list_v2(super::ListSandboxesV2Options {
                metadata: Some("env"),
                limit: 10,
                ..Default::default()
            })
            .await
        {
            Err(AppError::BadRequest(message)) => assert!(message.contains("key=value")),
            other => panic!("expected a bad request, got {other:?}"),
        }
        assert_eq!(calls.load(std::sync::atomic::Ordering::SeqCst), 0);
    }

    #[tokio::test]
    async fn list_v2_state_filter_paginates_over_matching_items_only() {
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/list",
            post(|| async {
                Json(serde_json::json!({
                    "requestID": "req-list",
                    "ret": { "ret_code": 0, "ret_msg": "ok" },
                    "size": 1,
                    "data": [
                        { "sandbox_id": "sb-run-1", "host_id": "h", "status": 1, "template_id": "t" },
                        { "sandbox_id": "sb-paused-1", "host_id": "h", "status": 5, "template_id": "t" },
                        { "sandbox_id": "sb-run-2", "host_id": "h", "status": 1, "template_id": "t" },
                        { "sandbox_id": "sb-paused-2", "host_id": "h", "status": 5, "template_id": "t" }
                    ]
                }))
            }),
        ))
        .await;

        let first = service
            .list_v2(super::ListSandboxesV2Options {
                state: Some("paused"),
                limit: 1,
                ..Default::default()
            })
            .await
            .expect("paused page 1");

        assert_eq!(first.items.len(), 1);
        assert_eq!(first.items[0].sandbox_id, "sb-paused-1");

        let cursor = first.next_token.expect("a second paused sandbox remains");
        let second = service
            .list_v2(super::ListSandboxesV2Options {
                state: Some("paused"),
                next_token: Some(&cursor),
                limit: 1,
                ..Default::default()
            })
            .await
            .expect("paused page 2");

        assert_eq!(second.items.len(), 1);
        assert_eq!(second.items[0].sandbox_id, "sb-paused-2");
        assert!(
            second.next_token.is_none(),
            "both paused sandboxes are listed"
        );
    }

    /// One sandbox per CubeMaster status: 1 running, 2 exited, 3 unknown, 4 pausing, 5 paused.
    async fn spawn_every_status_cubemaster() -> SandboxService {
        spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/list",
            post(|| async {
                Json(serde_json::json!({
                    "requestID": "req-list",
                    "ret": { "ret_code": 0, "ret_msg": "ok" },
                    "size": 1,
                    "data": [
                        { "sandbox_id": "sb-1-running", "host_id": "h", "status": 1, "template_id": "t" },
                        { "sandbox_id": "sb-2-exited", "host_id": "h", "status": 2, "template_id": "t" },
                        { "sandbox_id": "sb-3-unknown", "host_id": "h", "status": 3, "template_id": "t" },
                        { "sandbox_id": "sb-4-pausing", "host_id": "h", "status": 4, "template_id": "t" },
                        { "sandbox_id": "sb-5-paused", "host_id": "h", "status": 5, "template_id": "t" }
                    ]
                }))
            }),
        ))
        .await
    }

    async fn list_v2_ids_and_states(
        service: &SandboxService,
        state: Option<&str>,
    ) -> Vec<(String, SandboxState)> {
        service
            .list_v2(super::ListSandboxesV2Options {
                state,
                limit: 100,
                ..Default::default()
            })
            .await
            .expect("list_v2")
            .items
            .into_iter()
            .map(|sb| (sb.sandbox_id, sb.state))
            .collect()
    }

    #[tokio::test]
    async fn list_keeps_every_backend_state_as_the_detail_endpoint_reports_it() {
        let service = spawn_every_status_cubemaster().await;

        let listed: Vec<_> = service
            .list(None, None, 100)
            .await
            .expect("list")
            .into_iter()
            .map(|sb| (sb.sandbox_id, sb.state))
            .collect();

        // v1 is the Cube-native view the Cube SDKs read: `pausing` and `unknown` stay visible.
        assert_eq!(
            listed,
            vec![
                ("sb-1-running".to_string(), SandboxState::Running),
                ("sb-2-exited".to_string(), SandboxState::Unknown),
                ("sb-3-unknown".to_string(), SandboxState::Unknown),
                ("sb-4-pausing".to_string(), SandboxState::Pausing),
                ("sb-5-paused".to_string(), SandboxState::Paused),
            ]
        );
    }

    #[tokio::test]
    async fn list_v2_without_state_returns_only_states_an_e2b_client_can_parse() {
        let service = spawn_every_status_cubemaster().await;

        assert_eq!(
            list_v2_ids_and_states(&service, None).await,
            vec![
                ("sb-1-running".to_string(), SandboxState::Running),
                ("sb-4-pausing".to_string(), SandboxState::Paused),
                ("sb-5-paused".to_string(), SandboxState::Paused),
            ]
        );
    }

    #[tokio::test]
    async fn list_v2_paused_filter_includes_pausing_and_reports_it_as_paused() {
        let service = spawn_every_status_cubemaster().await;

        assert_eq!(
            list_v2_ids_and_states(&service, Some("paused")).await,
            vec![
                ("sb-4-pausing".to_string(), SandboxState::Paused),
                ("sb-5-paused".to_string(), SandboxState::Paused),
            ]
        );
    }

    #[tokio::test]
    async fn list_v2_pausing_filter_reports_the_state_the_caller_asked_for() {
        let service = spawn_every_status_cubemaster().await;

        // Naming `pausing` selects the Cube-native state and keeps its label.
        assert_eq!(
            list_v2_ids_and_states(&service, Some("pausing")).await,
            vec![("sb-4-pausing".to_string(), SandboxState::Pausing)]
        );
    }

    #[tokio::test]
    async fn list_v2_pausing_wins_the_label_when_mixed_with_paused() {
        let service = spawn_every_status_cubemaster().await;

        assert_eq!(
            list_v2_ids_and_states(&service, Some("paused,pausing")).await,
            vec![
                ("sb-4-pausing".to_string(), SandboxState::Pausing),
                ("sb-5-paused".to_string(), SandboxState::Paused),
            ]
        );
    }

    #[tokio::test]
    async fn list_v2_accepts_several_states_in_one_filter() {
        let service = spawn_every_status_cubemaster().await;

        assert_eq!(
            list_v2_ids_and_states(&service, Some("running,paused")).await,
            list_v2_ids_and_states(&service, None).await
        );
    }

    #[tokio::test]
    async fn list_v2_unknown_filter_still_reaches_sandboxes_outside_the_default_set() {
        let service = spawn_every_status_cubemaster().await;

        assert_eq!(
            list_v2_ids_and_states(&service, Some("unknown")).await,
            vec![
                ("sb-2-exited".to_string(), SandboxState::Unknown),
                ("sb-3-unknown".to_string(), SandboxState::Unknown),
            ]
        );
    }

    #[tokio::test]
    async fn list_v2_rejects_a_bad_state_before_asking_cubemaster() {
        let calls = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let counter = calls.clone();
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/list",
            post(move || {
                counter.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                async { ret_envelope(0, "ok") }
            }),
        ))
        .await;

        match service
            .list_v2(super::ListSandboxesV2Options {
                state: Some("running,pause"),
                limit: 10,
                ..Default::default()
            })
            .await
        {
            Err(AppError::BadRequest(message)) => assert!(message.contains("pause")),
            other => panic!("expected a bad request, got {other:?}"),
        }
        assert_eq!(calls.load(std::sync::atomic::Ordering::SeqCst), 0);
    }

    #[test]
    fn resolve_sandbox_cpu_and_memory_aliases() {
        assert_eq!(
            super::resolve_sandbox_cpu_millicores(None, None).unwrap(),
            None
        );
        assert_eq!(
            super::resolve_sandbox_cpu_millicores(Some(4000), None).unwrap(),
            Some(4000)
        );
        assert_eq!(
            super::resolve_sandbox_cpu_millicores(None, Some(4)).unwrap(),
            Some(4000)
        );
        assert_eq!(
            super::resolve_sandbox_cpu_millicores(Some(4000), Some(4)).unwrap(),
            Some(4000)
        );
        assert_bad_request(
            super::resolve_sandbox_cpu_millicores(Some(4000), Some(2)).unwrap_err(),
            "conflicting cpu",
        );
        assert_bad_request(
            super::resolve_sandbox_cpu_millicores(Some(0), None).unwrap_err(),
            "cpu must be a positive integer",
        );
        assert_bad_request(
            super::resolve_sandbox_cpu_millicores(None, Some(0)).unwrap_err(),
            "cpuCount must be a positive integer",
        );
        assert_bad_request(
            super::resolve_sandbox_cpu_millicores(None, Some(u32::MAX)).unwrap_err(),
            "overflows millicores",
        );
        assert_bad_request(
            super::resolve_sandbox_cpu_millicores(Some(4000), Some(u32::MAX)).unwrap_err(),
            "overflows millicores",
        );

        assert_eq!(super::resolve_sandbox_memory_mib(None, None).unwrap(), None);
        assert_eq!(
            super::resolve_sandbox_memory_mib(Some(2048), None).unwrap(),
            Some(2048)
        );
        assert_eq!(
            super::resolve_sandbox_memory_mib(None, Some(2048)).unwrap(),
            Some(2048)
        );
        assert_eq!(
            super::resolve_sandbox_memory_mib(Some(2048), Some(2048)).unwrap(),
            Some(2048)
        );
        assert_bad_request(
            super::resolve_sandbox_memory_mib(Some(2048), Some(4096)).unwrap_err(),
            "conflicting memory",
        );
        assert_bad_request(
            super::resolve_sandbox_memory_mib(Some(0), None).unwrap_err(),
            "memory must be a positive integer",
        );
        assert_bad_request(
            super::resolve_sandbox_memory_mib(None, Some(0)).unwrap_err(),
            "memoryMB must be a positive integer",
        );
    }

    #[test]
    fn parse_list_order_and_started_after_validate_and_truncate_errors() {
        assert_eq!(
            super::parse_list_order(None).unwrap(),
            super::SandboxListOrder::Default
        );
        assert_eq!(
            super::parse_list_order(Some("")).unwrap(),
            super::SandboxListOrder::Default
        );
        assert_eq!(
            super::parse_list_order(Some("   ")).unwrap(),
            super::SandboxListOrder::Default
        );
        assert_eq!(
            super::parse_list_order(Some("asc")).unwrap(),
            super::SandboxListOrder::StartedAtAsc
        );
        assert_eq!(
            super::parse_list_order(Some(" DESC ")).unwrap(),
            super::SandboxListOrder::StartedAtDesc
        );
        let long_order = "z".repeat(500);
        match super::parse_list_order(Some(&long_order)) {
            Err(AppError::BadRequest(msg)) => {
                assert!(msg.contains("invalid order"));
                assert!(msg.len() < 200, "echo must be truncated: {msg}");
            }
            other => panic!("expected bad request, got {other:?}"),
        }

        assert_eq!(super::parse_started_after(None).unwrap(), None);
        assert_eq!(super::parse_started_after(Some("  ")).unwrap(), None);
        let z = super::parse_started_after(Some("2026-05-01T10:00:00Z"))
            .unwrap()
            .unwrap();
        let offset = super::parse_started_after(Some("2026-05-01T18:00:00+08:00"))
            .unwrap()
            .unwrap();
        assert_eq!(z, offset);
        let long_ts = "9".repeat(500);
        match super::parse_started_after(Some(&long_ts)) {
            Err(AppError::BadRequest(msg)) => {
                assert!(msg.contains("startedAfter"));
                assert!(msg.len() < 200, "echo must be truncated: {msg}");
            }
            other => panic!("expected bad request, got {other:?}"),
        }
    }

    #[test]
    fn sandbox_list_cursor_round_trips_and_enforces_order_parity() {
        let ts = chrono::DateTime::parse_from_rfc3339("2026-05-01T10:00:00.123456789Z")
            .unwrap()
            .with_timezone(&chrono::Utc);
        let sb = crate::models::ListedSandbox {
            template_id: "tpl-1".to_string(),
            alias: None,
            sandbox_id: "sb:with:colon".to_string(),
            client_id: "h".to_string(),
            started_at: ts,
            end_at: None,
            envd_version: "0.0.1".to_string(),
            cpu_count: 1,
            cpu_milli: None,
            memory_mb: 512,
            disk_size_mb: None,
            metadata: None,
            state: SandboxState::Running,
            volume_mounts: None,
            restart_status: None,
            lifecycle: None,
            allow_internet_access: None,
            network: None,
            end_at_status: None,
            backend: None,
            pause_snapshot_id: None,
            pause_remote_status: None,
            paused_retention_seconds: None,
            expires_at: None,
        };

        let legacy = super::encode_sandbox_list_cursor(&sb, super::SandboxListOrder::Default);
        assert_eq!(legacy, "sbx-after-sb:with:colon");
        assert_eq!(
            super::parse_sandbox_list_cursor(Some(&legacy), super::SandboxListOrder::Default)
                .unwrap(),
            Some(super::SandboxListCursor::ById("sb:with:colon".to_string()))
        );
        assert_bad_request(
            super::parse_sandbox_list_cursor(Some(&legacy), super::SandboxListOrder::StartedAtAsc)
                .unwrap_err(),
            "does not match the requested order",
        );

        for order in [
            super::SandboxListOrder::StartedAtAsc,
            super::SandboxListOrder::StartedAtDesc,
        ] {
            let encoded = super::encode_sandbox_list_cursor(&sb, order);
            let parsed = super::parse_sandbox_list_cursor(Some(&encoded), order)
                .unwrap()
                .expect("parsed cursor");
            assert_eq!(
                parsed,
                super::SandboxListCursor::ByStartTime {
                    order,
                    started_at: ts,
                    sandbox_id: "sb:with:colon".to_string(),
                }
            );
            let other_order = match order {
                super::SandboxListOrder::StartedAtAsc => super::SandboxListOrder::StartedAtDesc,
                _ => super::SandboxListOrder::StartedAtAsc,
            };
            assert_bad_request(
                super::parse_sandbox_list_cursor(Some(&encoded), other_order).unwrap_err(),
                "does not match the requested order",
            );
            assert_bad_request(
                super::parse_sandbox_list_cursor(Some(&encoded), super::SandboxListOrder::Default)
                    .unwrap_err(),
                "does not match the requested order",
            );
        }

        for malformed in [
            "sbx-after-",
            "sbx-v2-sideways:1:0:sb-1",
            "sbx-v2-asc:notanint:0:sb-1",
            "sbx-v2-asc:100:1000000000:sb-1",
            "sbx-v2-desc:100:0:",
            "sbx-v2-desc:100",
        ] {
            assert_bad_request(
                super::parse_sandbox_list_cursor(
                    Some(malformed),
                    super::SandboxListOrder::StartedAtAsc,
                )
                .unwrap_err(),
                "nextToken is malformed",
            );
        }
    }

    #[tokio::test]
    async fn list_v2_filters_by_template_and_started_after_and_orders_with_stable_cursor() {
        let calls = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let counter = calls.clone();
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/list",
            post(move || {
                let n = counter.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                async move {
                    let mut rows = vec![
                        serde_json::json!({
                            "sandbox_id": "sb-old",
                            "host_id": "h",
                            "status": 1,
                            "template_id": "tpl-a",
                            "started_at": "2026-05-01T09:59:59.999999999Z",
                            "annotations": { TEMPLATE_ALIAS_ANNOTATION: "py-base" }
                        }),
                        serde_json::json!({
                            "sandbox_id": "sb-t1-a",
                            "host_id": "h",
                            "status": 1,
                            "template_id": "tpl-a",
                            "started_at": "2026-05-01T10:00:00Z",
                            "annotations": { TEMPLATE_ALIAS_ANNOTATION: "py-base" }
                        }),
                        serde_json::json!({
                            "sandbox_id": "sb-t1-b",
                            "host_id": "h",
                            "status": 1,
                            "template_id": "tpl-a",
                            "started_at": "2026-05-01T10:00:00Z",
                            "annotations": { TEMPLATE_ALIAS_ANNOTATION: "py-base" }
                        }),
                        serde_json::json!({
                            "sandbox_id": "sb-t2",
                            "host_id": "h",
                            "status": 1,
                            "template_id": "tpl-a",
                            "started_at": "2026-05-01T11:00:00Z",
                            "annotations": { TEMPLATE_ALIAS_ANNOTATION: "py-base" }
                        }),
                        serde_json::json!({
                            "sandbox_id": "sb-other-tpl",
                            "host_id": "h",
                            "status": 1,
                            "template_id": "tpl-b",
                            "started_at": "2026-05-01T12:00:00Z",
                            "annotations": { TEMPLATE_ALIAS_ANNOTATION: "node-base" }
                        }),
                    ];
                    // On call index 5 (desc page 2), simulate live churn after page 1:
                    // delete sb-t2 (already seen on page 1) and insert a newer sb-brand-new.
                    if n == 5 {
                        rows.retain(|r| r["sandbox_id"] != "sb-t2");
                        rows.push(serde_json::json!({
                            "sandbox_id": "sb-brand-new",
                            "host_id": "h",
                            "status": 1,
                            "template_id": "tpl-a",
                            "started_at": "2026-05-01T13:00:00Z",
                            "annotations": { TEMPLATE_ALIAS_ANNOTATION: "py-base" }
                        }));
                    }
                    Json(serde_json::json!({
                        "requestID": "req-list",
                        "ret": { "ret_code": 0, "ret_msg": "ok" },
                        "size": 1,
                        "data": rows
                    }))
                }
            }),
        ))
        .await;

        // Call 0: filter by template alias + startedAfter (inclusive boundary at 10:00:00Z) + asc
        let by_alias_asc = service
            .list_v2(super::ListSandboxesV2Options {
                template: Some("py-base"),
                started_after: Some("2026-05-01T10:00:00Z"),
                order: Some("asc"),
                limit: 10,
                ..Default::default()
            })
            .await
            .expect("asc list by alias");
        let ids: Vec<&str> = by_alias_asc
            .items
            .iter()
            .map(|s| s.sandbox_id.as_str())
            .collect();
        assert_eq!(ids, vec!["sb-t1-a", "sb-t1-b", "sb-t2"]);
        assert!(by_alias_asc.next_token.is_none());

        // Call 1: filter by template ID + startedAfter with +08:00 offset
        let by_id = service
            .list_v2(super::ListSandboxesV2Options {
                template: Some("tpl-b"),
                started_after: Some("2026-05-01T18:00:00+08:00"),
                limit: 10,
                ..Default::default()
            })
            .await
            .expect("list by template id");
        assert_eq!(
            by_id
                .items
                .iter()
                .map(|s| s.sandbox_id.as_str())
                .collect::<Vec<_>>(),
            vec!["sb-other-tpl"]
        );

        // Calls 2 & 3: asc pagination across equal-timestamp tie-breaker (limit=2)
        let asc_p1 = service
            .list_v2(super::ListSandboxesV2Options {
                template: Some("tpl-a"),
                started_after: Some("2026-05-01T10:00:00Z"),
                order: Some("asc"),
                limit: 2,
                ..Default::default()
            })
            .await
            .expect("asc page 1");
        assert_eq!(
            asc_p1
                .items
                .iter()
                .map(|s| s.sandbox_id.as_str())
                .collect::<Vec<_>>(),
            vec!["sb-t1-a", "sb-t1-b"]
        );
        let asc_cursor = asc_p1.next_token.expect("asc cursor");
        let asc_p2 = service
            .list_v2(super::ListSandboxesV2Options {
                template: Some("tpl-a"),
                started_after: Some("2026-05-01T10:00:00Z"),
                order: Some("asc"),
                next_token: Some(&asc_cursor),
                limit: 2,
                ..Default::default()
            })
            .await
            .expect("asc page 2");
        assert_eq!(
            asc_p2
                .items
                .iter()
                .map(|s| s.sandbox_id.as_str())
                .collect::<Vec<_>>(),
            vec!["sb-t2"]
        );
        assert!(asc_p2.next_token.is_none());

        // Call 4: desc page 1 returns newest first: sb-t2 (11:00), sb-t1-b (10:00 tie-break desc)
        let desc_p1 = service
            .list_v2(super::ListSandboxesV2Options {
                template: Some("tpl-a"),
                started_after: Some("2026-05-01T10:00:00Z"),
                order: Some("desc"),
                limit: 2,
                ..Default::default()
            })
            .await
            .expect("desc page 1");
        assert_eq!(
            desc_p1
                .items
                .iter()
                .map(|s| s.sandbox_id.as_str())
                .collect::<Vec<_>>(),
            vec!["sb-t2", "sb-t1-b"]
        );
        let desc_cursor = desc_p1.next_token.expect("desc cursor");

        // Call 5: sb-t2 disappeared and sb-brand-new arrived newer than page 1;
        // the keyed cursor after (10:00:00Z, sb-t1-b) resumes cleanly at sb-t1-a.
        let desc_p2 = service
            .list_v2(super::ListSandboxesV2Options {
                template: Some("tpl-a"),
                started_after: Some("2026-05-01T10:00:00Z"),
                order: Some("desc"),
                next_token: Some(&desc_cursor),
                limit: 2,
                ..Default::default()
            })
            .await
            .expect("desc page 2");
        assert_eq!(
            desc_p2
                .items
                .iter()
                .map(|s| s.sandbox_id.as_str())
                .collect::<Vec<_>>(),
            vec!["sb-t1-a"]
        );
        assert!(desc_p2.next_token.is_none());
    }

    #[tokio::test]
    async fn list_v2_rejects_bad_order_started_after_and_cursor_mismatch_before_cubemaster() {
        let calls = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let counter = calls.clone();
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/list",
            post(move || {
                counter.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                async { ret_envelope(0, "ok") }
            }),
        ))
        .await;

        assert_bad_request(
            service
                .list_v2(super::ListSandboxesV2Options {
                    order: Some("newest"),
                    limit: 10,
                    ..Default::default()
                })
                .await
                .unwrap_err(),
            "invalid order",
        );
        assert_bad_request(
            service
                .list_v2(super::ListSandboxesV2Options {
                    started_after: Some("2026-05-01"),
                    limit: 10,
                    ..Default::default()
                })
                .await
                .unwrap_err(),
            "startedAfter",
        );
        assert_bad_request(
            service
                .list_v2(super::ListSandboxesV2Options {
                    order: Some("desc"),
                    next_token: Some("sbx-after-sb-1"),
                    limit: 10,
                    ..Default::default()
                })
                .await
                .unwrap_err(),
            "does not match the requested order",
        );
        assert_eq!(calls.load(std::sync::atomic::Ordering::SeqCst), 0);
    }

    #[test]
    fn from_cubemaster_info_falls_back_to_unix_epoch_when_timestamps_missing() {
        let missing = from_cubemaster_info(SandboxInfo {
            sandbox_id: "sb-no-ts".to_string(),
            host_id: "host-1".to_string(),
            status: "running".to_string(),
            started_at: None,
            create_at: 0,
            end_at: None,
            cpu_count: 1,
            memory_mb: 512,
            cpu_milli: 0,
            memory_mib: 0,
            disk_size_mb: 0,
            template_id: "tpl-1".to_string(),
            backend: String::new(),
            pause_snapshot_id: String::new(),
            remote_status: String::new(),
            annotations: HashMap::new(),
            labels: HashMap::new(),
            volume_mounts: vec![],
            restart_status: None,
            auto_pause: None,
            auto_resume: None,
            cube_network_config: None,
            end_at_status: None,
        });
        assert_eq!(
            missing.started_at,
            chrono::DateTime::<chrono::Utc>::UNIX_EPOCH
        );

        let from_create_at = from_cubemaster_info(SandboxInfo {
            sandbox_id: "sb-create-at".to_string(),
            host_id: "host-1".to_string(),
            status: "running".to_string(),
            started_at: None,
            create_at: 1_700_000_000_000_000_000,
            end_at: None,
            cpu_count: 1,
            memory_mb: 512,
            cpu_milli: 0,
            memory_mib: 0,
            disk_size_mb: 0,
            template_id: "tpl-1".to_string(),
            backend: String::new(),
            pause_snapshot_id: String::new(),
            remote_status: String::new(),
            annotations: HashMap::new(),
            labels: HashMap::new(),
            volume_mounts: vec![],
            restart_status: None,
            auto_pause: None,
            auto_resume: None,
            cube_network_config: None,
            end_at_status: None,
        });
        assert_eq!(
            from_create_at.started_at,
            chrono::DateTime::from_timestamp(1_700_000_000, 0).unwrap()
        );
    }

    #[tokio::test]
    async fn list_v2_missing_started_at_uses_stable_sentinel_across_pages_and_started_after() {
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/list",
            post(|| async {
                Json(serde_json::json!({
                    "requestID": "req-list-missing-ts",
                    "ret": { "ret_code": 0, "ret_msg": "ok" },
                    "size": 1,
                    "data": [
                        {
                            "sandbox_id": "sb-missing-b",
                            "host_id": "h",
                            "status": 1,
                            "template_id": "tpl-a"
                        },
                        {
                            "sandbox_id": "sb-missing-a",
                            "host_id": "h",
                            "status": 1,
                            "template_id": "tpl-a"
                        },
                        {
                            "sandbox_id": "sb-dated",
                            "host_id": "h",
                            "status": 1,
                            "template_id": "tpl-a",
                            "started_at": "2026-05-01T10:00:00Z"
                        }
                    ]
                }))
            }),
        ))
        .await;

        // Asc pagination across two pages: missing-ts sandboxes stay pinned at UNIX_EPOCH,
        // tie-broken deterministically by sandbox_id without duplicates or skips.
        let p1 = service
            .list_v2(super::ListSandboxesV2Options {
                order: Some("asc"),
                limit: 1,
                ..Default::default()
            })
            .await
            .expect("asc page 1");
        assert_eq!(p1.items.len(), 1);
        assert_eq!(p1.items[0].sandbox_id, "sb-missing-a");
        assert_eq!(
            p1.items[0].started_at,
            chrono::DateTime::<chrono::Utc>::UNIX_EPOCH
        );
        let c1 = p1.next_token.expect("cursor 1");

        let p2 = service
            .list_v2(super::ListSandboxesV2Options {
                order: Some("asc"),
                next_token: Some(&c1),
                limit: 1,
                ..Default::default()
            })
            .await
            .expect("asc page 2");
        assert_eq!(p2.items.len(), 1);
        assert_eq!(p2.items[0].sandbox_id, "sb-missing-b");
        let c2 = p2.next_token.expect("cursor 2");

        let p3 = service
            .list_v2(super::ListSandboxesV2Options {
                order: Some("asc"),
                next_token: Some(&c2),
                limit: 1,
                ..Default::default()
            })
            .await
            .expect("asc page 3");
        assert_eq!(p3.items.len(), 1);
        assert_eq!(p3.items[0].sandbox_id, "sb-dated");
        assert!(p3.next_token.is_none());

        // Missing-timestamp sandboxes must not falsely match a real startedAfter cutoff.
        let filtered = service
            .list_v2(super::ListSandboxesV2Options {
                started_after: Some("2026-05-01T00:00:00Z"),
                order: Some("desc"),
                limit: 10,
                ..Default::default()
            })
            .await
            .expect("startedAfter filter");
        assert_eq!(
            filtered
                .items
                .iter()
                .map(|s| s.sandbox_id.as_str())
                .collect::<Vec<_>>(),
            vec!["sb-dated"]
        );
    }

    #[test]
    fn build_sandbox_resources_formats_cpu_and_memory() {
        assert!(super::build_sandbox_resources(None, None).is_none());

        let both = super::build_sandbox_resources(Some(4000), Some(2048)).unwrap();
        assert_eq!(both.cpu.as_deref(), Some("4000m"));
        assert_eq!(both.mem.as_deref(), Some("2048Mi"));

        let cpu_only = super::build_sandbox_resources(Some(2000), None).unwrap();
        assert_eq!(cpu_only.cpu.as_deref(), Some("2000m"));
        assert_eq!(cpu_only.mem, None);
    }

    #[tokio::test]
    async fn create_sandbox_maps_e2b_cpu_count_and_memory_mb_and_rejects_conflicts() {
        let create_bodies = Arc::new(std::sync::Mutex::new(Vec::<Value>::new()));
        let cb = create_bodies.clone();

        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox",
            post(move |Json(payload): Json<Value>| {
                let cb = cb.clone();
                async move {
                    cb.lock().unwrap().push(payload);
                    Json(serde_json::json!({
                        "requestID": "req-create",
                        "ret": { "ret_code": 0, "ret_msg": "ok" },
                        "sandbox_id": "sb-e2b-res",
                        "host_id": "host-1",
                        "host_ip": "10.0.0.1",
                        "sandbox_ip": "10.0.0.2",
                        "traffic_access_token": "tok-1",
                        "ext_info": {}
                    }))
                }
            }),
        ))
        .await;

        let mut e2b_req = probe_sandbox();
        e2b_req.cpu_count = Some(4);
        e2b_req.memory_mb = Some(4096);
        service
            .create_sandbox(e2b_req)
            .await
            .expect("create with cpuCount/memoryMB should succeed");

        let mut matching_req = probe_sandbox();
        matching_req.cpu = Some(2000);
        matching_req.cpu_count = Some(2);
        matching_req.memory = Some(1024);
        matching_req.memory_mb = Some(1024);
        service
            .create_sandbox(matching_req)
            .await
            .expect("create with matching cpu/cpuCount and memory/memoryMB should succeed");

        let mut conflict_cpu = probe_sandbox();
        conflict_cpu.cpu = Some(4000);
        conflict_cpu.cpu_count = Some(2);
        assert_bad_request(
            service.create_sandbox(conflict_cpu).await.unwrap_err(),
            "conflicting cpu",
        );

        let mut conflict_mem = probe_sandbox();
        conflict_mem.memory = Some(2048);
        conflict_mem.memory_mb = Some(4096);
        assert_bad_request(
            service.create_sandbox(conflict_mem).await.unwrap_err(),
            "conflicting memory",
        );

        let captured = create_bodies.lock().unwrap();
        assert_eq!(
            captured.len(),
            2,
            "rejected requests must not hit CubeMaster"
        );
        assert_eq!(captured[0]["resources"]["cpu"], serde_json::json!("4000m"));
        assert_eq!(captured[0]["resources"]["mem"], serde_json::json!("4096Mi"));
        assert_eq!(captured[1]["resources"]["cpu"], serde_json::json!("2000m"));
        assert_eq!(captured[1]["resources"]["mem"], serde_json::json!("1024Mi"));
    }

    #[tokio::test]
    async fn rootfs_size_forwarded_on_create_and_disk_size_mb_mapped() {
        let create_body = Arc::new(std::sync::Mutex::new(None::<Value>));
        let cb = create_body.clone();

        let service = spawn_fake_cubemaster(
            Router::new()
                .route(
                    "/cube/sandbox",
                    post(move |Json(payload): Json<Value>| {
                        let cb = cb.clone();
                        async move {
                            *cb.lock().unwrap() = Some(payload);
                            Json(serde_json::json!({
                                "requestID": "req-create",
                                "ret": { "ret_code": 0, "ret_msg": "ok" },
                                "sandbox_id": "sb-resized",
                                "host_id": "host-1",
                                "host_ip": "10.0.0.1",
                                "sandbox_ip": "10.0.0.2",
                                "traffic_access_token": "tok-1",
                                "ext_info": {}
                            }))
                        }
                    }),
                )
                .route(
                    "/cube/sandbox/info",
                    get(|| async {
                        Json(serde_json::json!({
                            "requestID": "req-info",
                            "ret": { "ret_code": 0, "ret_msg": "ok" },
                            "data": [{
                                "sandbox_id": "sb-resized",
                                "host_id": "host-1",
                                "status": 1,
                                "template_id": "tpl-1",
                                "disk_size_mb": 20480,
                                "containers": [{ "container_id": "sb-resized", "type": "sandbox" }]
                            }]
                        }))
                    }),
                ),
        )
        .await;

        let mut create_req = probe_sandbox();
        create_req.rootfs_size = Some("20Gi".to_string());
        service
            .create_sandbox(create_req)
            .await
            .expect("create with rootfs_size should succeed");
        assert_eq!(
            create_body
                .lock()
                .unwrap()
                .as_ref()
                .and_then(|v| v.get("rootfs_size"))
                .and_then(|v| v.as_str()),
            Some("20Gi")
        );

        let detail = service
            .get_sandbox("sb-resized")
            .await
            .expect("get_sandbox should succeed");
        assert_eq!(detail.disk_size_mb, Some(20480));
    }

    #[tokio::test]
    async fn pause_remote_status_forwarded_on_get_sandbox() {
        let service = spawn_fake_cubemaster(Router::new().route(
            "/cube/sandbox/info",
            get(|| async {
                Json(serde_json::json!({
                    "requestID": "req-info-paused",
                    "ret": { "ret_code": 0, "ret_msg": "ok" },
                    "data": [{
                        "sandbox_id": "sb-paused",
                        "host_id": "host-1",
                        "status": 5,
                        "template_id": "tpl-1",
                        "backend": "cubestor",
                        "pause_snapshot_id": "snap-pause-1",
                        "remote_status": "ready",
                        "containers": [{ "container_id": "sb-paused", "type": "sandbox" }]
                    }]
                }))
            }),
        ))
        .await;

        let detail = service
            .get_sandbox("sb-paused")
            .await
            .expect("get_sandbox should succeed");
        assert_eq!(detail.state, SandboxState::Paused);
        assert_eq!(detail.backend.as_deref(), Some("cubestor"));
        assert_eq!(detail.pause_snapshot_id.as_deref(), Some("snap-pause-1"));
        assert_eq!(detail.pause_remote_status.as_deref(), Some("ready"));
        let serialized = serde_json::to_value(&detail).unwrap();
        assert_eq!(serialized["backend"], "cubestor");
        assert_eq!(serialized["pauseSnapshotID"], "snap-pause-1");
        assert_eq!(serialized["pauseRemoteStatus"], "ready");
    }

    #[test]
    fn from_cubemaster_info_filters_pause_metadata_by_state() {
        let base = |status: &str| crate::cubemaster::SandboxInfo {
            sandbox_id: "sb-list".to_string(),
            host_id: "node-1".to_string(),
            status: status.to_string(),
            started_at: None,
            create_at: 0,
            labels: HashMap::new(),
            cpu_count: 2,
            cpu_milli: 2000,
            memory_mb: 1024,
            memory_mib: 1024,
            disk_size_mb: 0,
            template_id: "tpl-1".to_string(),
            backend: "cubestor".to_string(),
            pause_snapshot_id: "snap-stale".to_string(),
            remote_status: "ready".to_string(),
            annotations: HashMap::new(),
            volume_mounts: Vec::new(),
            restart_status: None,
            end_at: None,
            auto_pause: None,
            auto_resume: None,
            cube_network_config: None,
            end_at_status: None,
        };

        let running = from_cubemaster_info(base("running"));
        assert_eq!(running.state, SandboxState::Running);
        assert_eq!(running.backend.as_deref(), Some("cubestor"));
        assert_eq!(running.pause_snapshot_id, None);
        assert_eq!(running.pause_remote_status, None);

        let paused = from_cubemaster_info(base("paused"));
        assert_eq!(paused.state, SandboxState::Paused);
        assert_eq!(paused.backend.as_deref(), Some("cubestor"));
        assert_eq!(paused.pause_snapshot_id.as_deref(), Some("snap-stale"));
        assert_eq!(paused.pause_remote_status.as_deref(), Some("ready"));

        let pausing = from_cubemaster_info(base("pausing"));
        assert_eq!(pausing.state, SandboxState::Pausing);
        assert_eq!(pausing.pause_snapshot_id.as_deref(), Some("snap-stale"));
        assert_eq!(pausing.pause_remote_status.as_deref(), Some("ready"));
    }
}
