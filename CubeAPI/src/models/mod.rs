// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};
use std::collections::HashMap;
use utoipa::{IntoParams, ToSchema};
use validator::Validate;

pub mod snapshot_mode;
pub use snapshot_mode::{normalize_request, SnapshotMode};

// ─── Common ────────────────────────────────────────────────────────────────

#[derive(Debug, Serialize, Deserialize, ToSchema)]
pub struct ApiError {
    pub code: i32,
    pub message: String,
}

impl ApiError {
    pub fn new(code: i32, message: impl Into<String>) -> Self {
        Self {
            code,
            message: message.into(),
        }
    }
}

// ─── Sandbox shared types ──────────────────────────────────────────────────

pub type SandboxMetadata = HashMap<String, String>;
pub type EnvVars = HashMap<String, String>;

/// State of the sandbox (running | paused | pausing | unknown)
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq, ToSchema)]
#[serde(rename_all = "lowercase")]
pub enum SandboxState {
    Running,
    Paused,
    Pausing,
    /// The backend reported a state CubeAPI cannot map to a live lifecycle
    /// phase. An exited container (`Stopped`) lands here, but so does a
    /// sandbox that is still being created and one whose state could not be
    /// read from its node, so `unknown` is not by itself a terminal signal:
    /// `POST /sandboxes/{id}/connect` returns 409 only for the states that are
    /// terminal. Exposed instead of silently reporting `Running` so clients
    /// stop treating a dead sandbox as usable.
    Unknown,
}

/// Network configuration for sandbox egress/ingress control.
#[derive(Debug, Clone, Serialize, Deserialize, Default, ToSchema)]
pub struct SandboxNetworkConfig {
    #[serde(rename = "allowPublicTraffic", skip_serializing_if = "Option::is_none")]
    pub allow_public_traffic: Option<bool>,
    /// Allowed outbound targets: IPv4 addresses and CIDRs, domains
    /// (`api.example.com`, `*.example.com`), or a single IPv4 address or
    /// domain limited to one port and protocol (`host:port:tcp`,
    /// `host:port:udp`, `host:icmp`; a CubeSandbox extension). Domain targets
    /// require deny-all (`allowInternetAccess=false` or `0.0.0.0/0` in
    /// `denyOut`).
    #[serde(
        rename = "allowOut",
        alias = "allow_out",
        skip_serializing_if = "Option::is_none"
    )]
    pub allow_out: Option<Vec<String>>,
    #[serde(
        rename = "denyOut",
        alias = "deny_out",
        skip_serializing_if = "Option::is_none"
    )]
    pub deny_out: Option<Vec<String>>,
    /// Host authority forwarded to user services by CubeProxy. `${PORT}` is
    /// expanded to the requested sandbox port; envd traffic is exempt.
    #[serde(rename = "maskRequestHost", skip_serializing_if = "Option::is_none")]
    pub mask_request_host: Option<String>,
    /// L7 egress rules. Accepts CubeSandbox's ordered rule array and E2B's
    /// host-keyed transform map for compatibility. Both are normalized to the
    /// ordered internal rule model.
    #[serde(
        default,
        deserialize_with = "deserialize_egress_rules",
        skip_serializing_if = "Option::is_none"
    )]
    #[schema(value_type = Option<SandboxNetworkRulesInput>)]
    pub rules: Option<Vec<EgressRule>>,
}

impl SandboxNetworkConfig {
    /// True when the caller supplied no policy field at all. Distinguishes
    /// "policy omitted" from "policy explicitly emptied".
    pub fn is_empty(&self) -> bool {
        self.allow_public_traffic.is_none()
            && self.allow_out.is_none()
            && self.deny_out.is_none()
            && self.mask_request_host.is_none()
            && self.rules.is_none()
    }
}

/// Query-response form of [`SandboxNetworkConfig`]. Egress `rules` never
/// appear here — they carry plaintext inject secrets and are scrubbed before
/// a response is built — so the response schema must not declare them.
#[derive(Debug, Clone, Serialize, Deserialize, Default, ToSchema)]
pub struct SandboxNetworkConfigEcho {
    #[serde(rename = "allowPublicTraffic", skip_serializing_if = "Option::is_none")]
    pub allow_public_traffic: Option<bool>,
    #[serde(
        rename = "allowOut",
        alias = "allow_out",
        skip_serializing_if = "Option::is_none"
    )]
    pub allow_out: Option<Vec<String>>,
    #[serde(
        rename = "denyOut",
        alias = "deny_out",
        skip_serializing_if = "Option::is_none"
    )]
    pub deny_out: Option<Vec<String>>,
    #[serde(rename = "maskRequestHost", skip_serializing_if = "Option::is_none")]
    pub mask_request_host: Option<String>,
    /// True when the persisted config carried egress rules, which never
    /// appear on the wire (plaintext inject secrets).
    #[serde(rename = "rulesPresent", skip_serializing_if = "Option::is_none")]
    pub rules_present: Option<bool>,
}

impl SandboxNetworkConfigEcho {
    /// True when there is nothing worth echoing.
    pub fn is_empty(&self) -> bool {
        self.allow_public_traffic.is_none()
            && self.allow_out.is_none()
            && self.deny_out.is_none()
            && self.mask_request_host.is_none()
            && self.rules_present.is_none()
    }
}

/// Deserialize CubeSandbox's ordered rule list and E2B's host-keyed rule map
/// into the same internal representation. E2B uses the map form for
/// per-host request transforms, while CubeEgress evaluates an ordered list.
fn deserialize_egress_rules<'de, D>(deserializer: D) -> Result<Option<Vec<EgressRule>>, D::Error>
where
    D: serde::Deserializer<'de>,
{
    let Some(input) = Option::<SandboxNetworkRulesInput>::deserialize(deserializer)? else {
        return Ok(None);
    };

    let hosts = match input {
        SandboxNetworkRulesInput::CubeSandbox(rules) => return Ok(Some(rules)),
        SandboxNetworkRulesInput::E2B(hosts) => hosts,
    };
    let mut rules = Vec::new();

    for (host, entries) in hosts {
        if host.is_empty() {
            return Err(serde::de::Error::custom(
                "network.rules host keys must be non-empty strings",
            ));
        }

        let injects: Vec<Vec<EgressRuleInject>> = entries
            .into_iter()
            .filter_map(|entry| {
                entry.transform.and_then(|transform| {
                    let injects: Vec<EgressRuleInject> = transform
                        .headers
                        .into_iter()
                        .map(|(header, secret)| EgressRuleInject {
                            header,
                            secret,
                            format: None,
                        })
                        .collect();
                    (!injects.is_empty()).then_some(injects)
                })
            })
            .collect();

        let suffix_needed = injects.len() > 1;
        for (index, inject) in injects.into_iter().enumerate() {
            let name = if suffix_needed {
                format!("e2b-transform-{host}-{index}")
            } else {
                format!("e2b-transform-{host}")
            };
            rules.push(EgressRule {
                name,
                r#match: EgressRuleMatch {
                    host: Some(host.clone()),
                    ..Default::default()
                },
                action: EgressRuleAction {
                    allow: true,
                    audit: None,
                    inject: Some(inject),
                },
            });
        }
    }

    Ok(Some(rules))
}

/// Accepted wire shapes for `SandboxNetworkConfig.rules`.
///
/// CubeSandbox clients use the ordered rule array. E2B clients use a
/// host-keyed map whose values are request transforms. CubeAPI normalizes both
/// shapes into the internal ordered egress-rule model.
#[derive(Debug, Deserialize, ToSchema)]
#[serde(untagged)]
enum SandboxNetworkRulesInput {
    CubeSandbox(Vec<EgressRule>),
    E2B(std::collections::BTreeMap<String, Vec<E2BNetworkRule>>),
}

#[derive(Debug, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct E2BNetworkRule {
    #[serde(default)]
    transform: Option<E2BNetworkTransform>,
}

#[derive(Debug, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct E2BNetworkTransform {
    #[serde(default)]
    headers: std::collections::BTreeMap<String, String>,
}

/// L7 egress rule: match conditions + action (allow/deny, audit, credential injection).
#[derive(Debug, Clone, Serialize, Deserialize, ToSchema)]
pub struct EgressRule {
    /// Human-readable label used for audit logging.
    pub name: String,
    pub r#match: EgressRuleMatch,
    pub action: EgressRuleAction,
}

/// Rule match conditions. All fields optional; empty match matches any request.
///
/// Multi-field semantics: AND across fields, OR within `method`.
/// Comparisons on sni/host/scheme are case-insensitive.
///
/// `port` + `scheme` together pin the (host, port) tuple CubeEgress intercepts.
/// Both nil keeps the legacy default {80/http, 443/https}. When `port` is set,
/// `scheme` MUST also be set — same-`(host, port)` rules across the policy
/// must agree on `scheme` (the server rejects the whole policy on mismatch).
#[derive(Debug, Clone, Serialize, Deserialize, Default, ToSchema)]
pub struct EgressRuleMatch {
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

/// Rule action.
///
/// - `allow=true`: pass the request through; optional credential injection.
/// - `allow=false`: reject (HTTP 403); `inject` is ignored if set.
/// - `audit` defaults to `"metadata"` server-side when omitted.
#[derive(Debug, Clone, Serialize, Deserialize, ToSchema)]
pub struct EgressRuleAction {
    pub allow: bool,
    /// One of `"full"`, `"metadata"`, `"none"`.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub audit: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub inject: Option<Vec<EgressRuleInject>>,
}

/// Credential injection. Only honored when `Action.allow=true` and the
/// request is HTTPS with matching SNI/Host (downstream enforces).
#[derive(Debug, Clone, Serialize, Deserialize, ToSchema)]
pub struct EgressRuleInject {
    pub header: String,
    pub secret: String,
    /// Template containing `${SECRET}`; defaults to `"${SECRET}"` when omitted.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub format: Option<String>,
}

/// Header rewrite in E2B's per-host `rules` shape.
///
/// Unknown keys are rejected rather than ignored: `headers` is the only
/// transform CubeEgress can express, and silently dropping another kind would
/// leave the caller believing a rewrite is in place that never runs.
#[derive(Debug, Clone, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub struct E2bNetworkTransform {
    /// Headers to inject or override on matching requests.
    pub headers: Option<std::collections::BTreeMap<String, String>>,
}

/// One entry of E2B's per-host `rules` mapping.
#[derive(Debug, Clone, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub struct E2bNetworkRule {
    pub transform: Option<E2bNetworkTransform>,
}

/// The two accepted shapes of `rules`.
///
/// CubeSandbox rules are a list carrying the full L7 semantics: a match on
/// sni/host/method/path/scheme/port, an allow-or-deny verdict, an audit level
/// and credential injection. E2B's are a map from host to header rewrites, with
/// no verdict, no audit and no match beyond the host -- a strict subset, and one
/// that its own docs note "does not allow egress on its own".
///
/// Both are accepted so an E2B client works unchanged, but the list stays the
/// canonical form: converting our rules into E2B's map would silently drop
/// `allow: false`, `audit`, and every match field except the host.
///
/// A JSON array and a JSON object cannot be confused, so the shape alone
/// discriminates.
#[derive(Debug, Clone, Deserialize, ToSchema)]
#[serde(untagged)]
pub enum EgressRulesInput {
    List(Vec<EgressRule>),
    PerHost(std::collections::BTreeMap<String, Vec<E2bNetworkRule>>),
}

impl EgressRulesInput {
    /// Collapse either shape into the canonical rule list.
    ///
    /// Mirrors the conversion the Python SDK already performs client-side, down
    /// to the `e2b-transform-<host>[-<index>]` rule names, so the same request
    /// produces the same audit records whichever side did the translation.
    /// Anything the subset cannot express is rejected rather than dropped.
    pub fn into_rules(self) -> Result<Vec<EgressRule>, String> {
        let per_host = match self {
            Self::List(rules) => return Ok(rules),
            Self::PerHost(per_host) => per_host,
        };

        let mut out = Vec::new();
        for (host, entries) in per_host {
            if host.is_empty() {
                return Err("network rules host keys must be non-empty".to_string());
            }
            if entries.is_empty() {
                return Err(format!(
                    "network rules[{host}] is empty; every host must declare at least one transform"
                ));
            }
            let single = entries.len() == 1;
            for (index, entry) in entries.into_iter().enumerate() {
                let transform = entry.transform.ok_or_else(|| {
                    format!("network rules[{host}][{index}] is missing 'transform'")
                })?;
                let headers = transform.headers.ok_or_else(|| {
                    format!("network rules[{host}][{index}].transform requires 'headers'")
                })?;
                if headers.is_empty() {
                    return Err(format!(
                        "network rules[{host}][{index}].transform.headers is empty"
                    ));
                }
                let inject = headers
                    .into_iter()
                    .map(|(header, secret)| EgressRuleInject {
                        header,
                        secret,
                        format: None,
                    })
                    .collect();
                let suffix = if single {
                    String::new()
                } else {
                    format!("-{index}")
                };
                out.push(EgressRule {
                    name: format!("e2b-transform-{host}{suffix}"),
                    r#match: EgressRuleMatch {
                        host: Some(host.clone()),
                        ..Default::default()
                    },
                    action: EgressRuleAction {
                        allow: true,
                        audit: None,
                        inject: Some(inject),
                    },
                });
            }
        }
        Ok(out)
    }
}

/// Sandbox lifecycle configuration. Mirrors the e2b SDK's `lifecycle` object —
/// see https://e2b.dev/docs/sandbox/auto-resume for the canonical reference.
///
/// `on_timeout` selects the action when the sandbox is idle: "kill" (delete,
/// the default) or "pause". With "pause", enabling `auto_resume` allows an
/// authorized incoming request to wake the sandbox.
#[derive(Debug, Clone, Default, Serialize, Deserialize, ToSchema)]
pub struct SandboxLifecycleConfig {
    /// "kill" (default) | "pause".
    #[serde(rename = "onTimeout", alias = "on_timeout", default)]
    pub on_timeout: SandboxOnTimeout,

    /// Auto-resume on activity. Defaults to false. Only meaningful when
    /// `on_timeout` is set to "pause".
    #[serde(rename = "autoResume", alias = "auto_resume", default)]
    pub auto_resume: bool,
}

/// Wire shape of the top-level `autoResume` field the e2b SDK sends. Current
/// SDK releases send `{"enabled": true}`; older ones and hand-rolled clients
/// send a bare `true`. Both mean the same thing, so accept either rather than
/// rejecting on shape.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, ToSchema)]
#[serde(untagged)]
pub enum SandboxAutoResume {
    Enabled(bool),
    Config { enabled: bool },
}

impl SandboxAutoResume {
    pub fn enabled(&self) -> bool {
        match self {
            Self::Enabled(enabled) | Self::Config { enabled } => *enabled,
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize, ToSchema)]
#[serde(rename_all = "lowercase")]
pub enum SandboxOnTimeout {
    Kill,
    Pause,
}

impl Default for SandboxOnTimeout {
    fn default() -> Self {
        Self::Kill
    }
}

/// Volume mount inside the sandbox.
#[derive(Debug, Clone, Serialize, Deserialize, ToSchema)]
pub struct SandboxVolumeMount {
    pub name: String,
    pub path: String,
    /// CubeSandbox extension: mount this volume read-only for this sandbox
    /// attachment. Defaults to false when omitted.
    #[serde(rename = "readOnly", default, skip_serializing_if = "is_false")]
    pub read_only: bool,
}

fn is_false(value: &bool) -> bool {
    !*value
}

// ─── Sandbox — create request ──────────────────────────────────────────────

/// Request body for POST /sandboxes
/// Field names match exactly what the E2B SDK sends.
/// Rule: ID abbreviations → uppercase (templateID, sandboxID, envVars);
///       allow_internet_access is a known SDK snake_case quirk;
///       lifecycle is a nested object — see SandboxLifecycleConfig.
/// `envVars` is the canonical field name; `envs` is accepted as a compatibility
/// alias for E2B SDK callers.
#[derive(Debug, Deserialize, Validate, ToSchema)]
#[allow(dead_code)]
pub struct NewSandbox {
    #[serde(rename = "templateID")]
    pub template_id: String,

    /// Optional idle TTL in seconds. See docs/guide/lifecycle.md.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub timeout: Option<i32>,

    /// Sandbox lifecycle configuration. Maps to e2b's `lifecycle` object so
    /// callers that already speak e2b can pass through unchanged. Absent
    /// (None) means today's behaviour: idle sandboxes are killed.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub lifecycle: Option<SandboxLifecycleConfig>,

    /// e2b SDK compatibility: the SDK flattens its user-facing `lifecycle`
    /// object into top-level `autoPause` / `autoResume` before it hits the
    /// wire, so `lifecycle` never arrives from an SDK caller. Ignored when
    /// `lifecycle` is present.
    #[serde(rename = "autoPause", alias = "auto_pause", default)]
    pub auto_pause: Option<bool>,

    /// See `auto_pause`. Only meaningful alongside `autoPause = true`.
    #[serde(rename = "autoResume", alias = "auto_resume", default)]
    pub auto_resume: Option<SandboxAutoResume>,

    #[serde(skip_serializing_if = "Option::is_none")]
    pub secure: Option<bool>,

    /// SDK sends this as snake_case (known quirk).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub allow_internet_access: Option<bool>,

    #[serde(skip_serializing_if = "Option::is_none")]
    pub network: Option<SandboxNetworkConfig>,

    #[serde(skip_serializing_if = "Option::is_none")]
    pub metadata: Option<SandboxMetadata>,

    #[serde(
        rename = "distributionScope",
        alias = "distribution_scope",
        skip_serializing_if = "Option::is_none"
    )]
    pub distribution_scope: Option<Vec<String>>,

    #[serde(
        alias = "envs",
        rename = "envVars",
        skip_serializing_if = "Option::is_none"
    )]
    pub env_vars: Option<EnvVars>,

    /// E2B-compatible MCP servers keyed by server name, e.g.
    /// `{"duckduckgo": {}, "arxiv": {"storagePath": "/"}}`. Keys starting with
    /// `github/<owner>/<repo>` require `runCmd` and may set `installCmd` and
    /// `envs`. CubeAPI validates the shape only; the SDK starts `mcp-gateway`
    /// inside the sandbox, and the value is never forwarded or returned.
    #[serde(skip_serializing_if = "Option::is_none")]
    #[schema(value_type = Option<HashMap<String, Object>>)]
    pub mcp: Option<serde_json::Value>,

    #[serde(rename = "volumeMounts", skip_serializing_if = "Option::is_none")]
    pub volume_mounts: Option<Vec<SandboxVolumeMount>>,

    /// CoW backend (xfs | jfs | cubestor). Omitted = inherit from the template, else xfs.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub backend: Option<String>,

    /// Never, OnFailure or Always. Omitted defaults to OnFailure.
    #[serde(
        rename = "restartPolicy",
        alias = "restart_policy",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub restart_policy: Option<String>,

    /// Optional override of the node restart backoff.
    #[serde(
        rename = "restartBackoff",
        alias = "restart_backoff",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub restart_backoff: Option<RestartBackoff>,

    /// Optional runtime health check applied to the sandbox. Times are seconds.
    /// Omitted means no liveness probe.
    #[serde(
        rename = "livenessProbe",
        alias = "liveness_probe",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub liveness_probe: Option<LivenessProbe>,

    /// Optional requested CPU in millicores (whole vCPUs, e.g. 4000 = 4 vCPUs, within template [cpu, maxCpu]).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    #[schema(minimum = 1)]
    pub cpu: Option<u32>,

    /// E2B SDK compatibility: optional requested CPU in whole vCPUs (e.g. 4 = 4000 millicores,
    /// within template [cpu, maxCpu]). Validated against `cpu` when both are provided.
    #[serde(
        rename = "cpuCount",
        alias = "cpu_count",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    #[schema(minimum = 1)]
    pub cpu_count: Option<u32>,

    /// Optional requested memory in MiB (within template [memory, maxMemory], 128 MiB step).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    #[schema(minimum = 1)]
    pub memory: Option<u32>,

    /// E2B SDK compatibility: optional requested memory in MiB (alias for `memory`, within
    /// template [memory, maxMemory], 128 MiB step). Validated against `memory` when both are
    /// provided.
    #[serde(
        rename = "memoryMB",
        alias = "memory_mb",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    #[schema(minimum = 1)]
    pub memory_mb: Option<u32>,

    /// Optional writable rootfs target size in Kubernetes quantity syntax (e.g. "2560Mi", "4Gi").
    /// Must be >= the template/snapshot baseline rootfs size (scale-up only), a multiple of 512Mi,
    /// and at most 1Pi.
    #[serde(
        rename = "rootfsSize",
        alias = "rootfs_size",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub rootfs_size: Option<String>,
}

/// Backoff between sandbox restarts. Zero fields use the node default.
#[derive(Debug, Clone, Serialize, Deserialize, ToSchema, Default)]
pub struct RestartBackoff {
    #[serde(
        rename = "initialIntervalSecond",
        alias = "initial_interval_second",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub initial_interval_second: Option<i32>,
    #[serde(
        rename = "maxIntervalSecond",
        alias = "max_interval_second",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub max_interval_second: Option<i32>,
    /// 0 or omitted uses the node default (2). It does not select a constant interval.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub multiplier: Option<f64>,
    /// 0 means unlimited.
    #[serde(
        rename = "maxRestarts",
        alias = "max_restarts",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub max_restarts: Option<i32>,
    /// 0 or omitted uses the node default (0.1). It does not turn jitter off.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub jitter: Option<f64>,
    #[serde(
        rename = "stableDurationSecond",
        alias = "stable_duration_second",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub stable_duration_second: Option<i32>,
}

/// One health check. Exactly one of tcp or http.
#[derive(Debug, Clone, Serialize, Deserialize, ToSchema, Default)]
pub struct LivenessProbe {
    #[serde(
        rename = "initialDelaySecond",
        alias = "initial_delay_second",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub initial_delay_second: Option<i32>,
    #[serde(
        rename = "periodSecond",
        alias = "period_second",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub period_second: Option<i32>,
    #[serde(
        rename = "failureThreshold",
        alias = "failure_threshold",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub failure_threshold: Option<i32>,
    #[serde(
        rename = "probeTimeoutSecond",
        alias = "probe_timeout_second",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub probe_timeout_second: Option<i32>,
    #[serde(
        rename = "httpGet",
        alias = "http_get",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub http_get: Option<LivenessHTTPGet>,
    #[serde(
        rename = "tcpSocket",
        alias = "tcp_socket",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub tcp_socket: Option<LivenessTCP>,
}

#[derive(Debug, Clone, Serialize, Deserialize, ToSchema, Default)]
pub struct LivenessHTTPGet {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub path: Option<String>,
    pub port: i32,
}

#[derive(Debug, Clone, Serialize, Deserialize, ToSchema, Default)]
pub struct LivenessTCP {
    pub port: i32,
}

// ─── Sandbox — create / connect v2 request ────────────────────────────────

/// Request body for POST /v2/sandboxes (E2B SDK >= 2.51.0).
///
/// Reuses the v1 [`NewSandbox`] shape and adds the v2-only
/// `autoPauseMemory` flag. CubeSandbox always keeps the full memory snapshot
/// on pause, so `autoPauseMemory=false` (filesystem-only snapshot) is rejected
/// by the handler rather than silently ignored.
#[derive(Debug, Deserialize, ToSchema)]
pub struct NewSandboxV2 {
    #[serde(flatten)]
    pub base: NewSandbox,

    /// Keep the full memory snapshot when auto-pausing. Defaults to true.
    /// `false` (filesystem-only, cold-boot on resume) is not supported and is
    /// rejected by the handler.
    #[serde(rename = "autoPauseMemory", alias = "auto_pause_memory", default)]
    pub auto_pause_memory: Option<bool>,
}

/// Request body for POST /v2/sandboxes/{id}/connect (E2B SDK >= 2.51.0).
///
/// Reuses the v1 [`ConnectSandbox`] shape and adds the v2-only `memory` flag.
/// CubeSandbox always resumes from the memory snapshot, so `memory=false`
/// (cold-boot from disk) is rejected by the handler.
#[derive(Debug, Deserialize, ToSchema)]
pub struct ConnectSandboxV2 {
    #[serde(flatten)]
    pub base: ConnectSandbox,

    /// Resume from the memory snapshot. Defaults to true. `false` (cold-boot
    /// from disk) is not supported and is rejected by the handler.
    #[serde(default)]
    pub memory: Option<bool>,
}

// ─── Sandbox — create / connect response ──────────────────────────────────

/// Response for POST /sandboxes and POST /sandboxes/{id}/connect.
/// All ID abbreviations uppercase per E2B OpenAPI spec.
#[derive(Debug, Serialize, Deserialize, ToSchema)]
pub struct Sandbox {
    #[serde(rename = "templateID")]
    pub template_id: String,

    #[serde(rename = "sandboxID")]
    pub sandbox_id: String,

    #[serde(skip_serializing_if = "Option::is_none")]
    pub alias: Option<String>,

    #[serde(rename = "clientID")]
    pub client_id: String,

    #[serde(rename = "envdVersion")]
    pub envd_version: String,

    #[serde(rename = "envdAccessToken", skip_serializing_if = "Option::is_none")]
    pub envd_access_token: Option<String>,

    #[serde(rename = "trafficAccessToken", skip_serializing_if = "Option::is_none")]
    pub traffic_access_token: Option<String>,

    #[serde(skip_serializing_if = "Option::is_none")]
    pub domain: Option<String>,
}

// ─── Sandbox — fork request / response ─────────────────────────────────────

/// Request body for POST /sandboxes/{sandboxID}/fork.
#[derive(Debug, Serialize, Deserialize, ToSchema)]
pub struct ForkRequest {
    /// Number of fork sandboxes to derive (1..=100). Defaults to 1 when absent.
    #[serde(default = "default_fork_count")]
    pub count: i32,
    /// Optional idle TTL (seconds) applied to each forked sandbox.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub timeout: Option<i32>,
    /// Snapshot artifact mode for the one shared fork snapshot.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub mode: Option<String>,
}

fn default_fork_count() -> i32 {
    1
}

/// Per-fork error entry inside a fork response element. CubeMaster's business
/// ret_code is carried in `code`.
#[derive(Debug, Serialize, Deserialize, ToSchema)]
pub struct ForkError {
    pub code: i32,
    pub message: String,
}

impl ForkError {
    pub fn new(code: i32, message: impl Into<String>) -> Self {
        Self {
            code,
            message: message.into(),
        }
    }
}

/// One element of a fork response: exactly one of `sandbox` or `error` is
/// present, encoding that fork's independent success/failure.
#[derive(Debug, Serialize, Deserialize, ToSchema)]
pub struct ForkResult {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub sandbox: Option<Sandbox>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error: Option<ForkError>,
}

/// Response body for POST /sandboxes/{sandboxID}/fork — an array of length
/// `count`, each element either a fully-connectable `Sandbox` or an `error`.
pub type ForkResponse = Vec<ForkResult>;

// ─── Sandbox — list / detail responses ────────────────────────────────────

/// Node-local restart bookkeeping. Separate from `state`, which stays the
/// lifecycle value (`running`, `paused`, …).
#[derive(Debug, Clone, Serialize, Deserialize, ToSchema)]
pub struct RestartStatus {
    #[serde(rename = "restartPolicy", alias = "restart_policy", default)]
    pub restart_policy: String,
    #[serde(rename = "restartState", alias = "restart_state", default)]
    pub restart_state: String,
    #[serde(rename = "restartCount", alias = "restart_count", default)]
    pub restart_count: i32,
    #[serde(
        rename = "lastExitCode",
        alias = "last_exit_code",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub last_exit_code: Option<i32>,
    #[serde(
        rename = "lastExitReason",
        alias = "last_exit_reason",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub last_exit_reason: Option<String>,
    #[serde(
        rename = "lastRestartAt",
        alias = "last_restart_at",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub last_restart_at: Option<DateTime<Utc>>,
    #[serde(
        rename = "lastSuccessfulRestartAt",
        alias = "last_successful_restart_at",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub last_successful_restart_at: Option<DateTime<Utc>>,
    #[serde(
        rename = "lastFailedRestartAt",
        alias = "last_failed_restart_at",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub last_failed_restart_at: Option<DateTime<Utc>>,
    #[serde(
        rename = "nextRestartAt",
        alias = "next_restart_at",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub next_restart_at: Option<DateTime<Utc>>,
}

/// 9999-12-31 sentinel for "never expires"; the E2B SDK requires endAt on every response.
const NEVER_END_AT_TS: i64 = 253_402_300_799;

fn never_timeout_end_at() -> DateTime<Utc> {
    DateTime::from_timestamp(NEVER_END_AT_TS, 0).expect("9999-12-31T23:59:59Z is a valid timestamp")
}

fn serialize_end_at<S>(end_at: &Option<DateTime<Utc>>, serializer: S) -> Result<S::Ok, S::Error>
where
    S: serde::Serializer,
{
    serializer.serialize_some(&end_at.unwrap_or_else(never_timeout_end_at))
}

/// Maps the sentinel back to `None`, so `end_at.is_none()` stays trustworthy.
fn deserialize_end_at<'de, D>(deserializer: D) -> Result<Option<DateTime<Utc>>, D::Error>
where
    D: serde::Deserializer<'de>,
{
    let value = Option::<DateTime<Utc>>::deserialize(deserializer)?;
    Ok(value.filter(|v| v.timestamp() != NEVER_END_AT_TS))
}

/// One entry in GET /sandboxes (RunningSandbox in OpenAPI spec).
#[derive(Debug, Serialize, Deserialize, ToSchema)]
pub struct ListedSandbox {
    #[serde(rename = "templateID")]
    pub template_id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub alias: Option<String>,
    #[serde(rename = "sandboxID")]
    pub sandbox_id: String,
    #[serde(rename = "clientID")]
    pub client_id: String,
    #[serde(rename = "startedAt")]
    pub started_at: DateTime<Utc>,
    /// Estimated deadline. If none is available, the E2B SDK receives a 9999-12-31 sentinel; see endAtStatus.
    #[serde(
        rename = "endAt",
        default,
        serialize_with = "serialize_end_at",
        deserialize_with = "deserialize_end_at"
    )]
    #[schema(required = true, nullable = false)]
    pub end_at: Option<DateTime<Utc>>,
    /// "deadline" | "never" | "unknown"; absent when the backend did not report it.
    #[serde(rename = "endAtStatus", skip_serializing_if = "Option::is_none")]
    pub end_at_status: Option<String>,
    /// Persisted lifecycle config; absent when the spec was not read.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub lifecycle: Option<SandboxLifecycleConfig>,
    /// Persisted internet-access flag; absent when the spec was not read.
    #[serde(
        rename = "allowInternetAccess",
        skip_serializing_if = "Option::is_none"
    )]
    pub allow_internet_access: Option<bool>,
    /// Persisted egress config; absent when the spec was not read or when it
    /// carried only egress rules (rules never appear on the wire).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub network: Option<SandboxNetworkConfigEcho>,
    #[serde(rename = "cpuCount")]
    pub cpu_count: i32,
    /// Exact CPU allocation in millicores. Optional for compatibility with older responses.
    #[serde(rename = "cpuMilli", skip_serializing_if = "Option::is_none")]
    pub cpu_milli: Option<i32>,
    #[serde(rename = "memoryMB")]
    /// Historical field name; the value is memory in MiB.
    pub memory_mb: i32,
    #[serde(rename = "diskSizeMB", skip_serializing_if = "Option::is_none")]
    pub disk_size_mb: Option<i32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub metadata: Option<SandboxMetadata>,
    pub state: SandboxState,
    #[serde(rename = "envdVersion")]
    pub envd_version: String,
    #[serde(rename = "volumeMounts", skip_serializing_if = "Option::is_none")]
    pub volume_mounts: Option<Vec<SandboxVolumeMount>>,
    #[serde(rename = "restartStatus", skip_serializing_if = "Option::is_none")]
    pub restart_status: Option<RestartStatus>,
    /// CoW storage backend (xfs | jfs | cubestor). Omitted when unreported.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub backend: Option<String>,
    /// Active pause snapshot ID when the sandbox is paused.
    #[serde(rename = "pauseSnapshotID", skip_serializing_if = "Option::is_none")]
    pub pause_snapshot_id: Option<String>,
    /// Shared-backend sync status of the pause package (pending|inprogress|ready|failed).
    #[serde(rename = "pauseRemoteStatus", skip_serializing_if = "Option::is_none")]
    pub pause_remote_status: Option<String>,
    /// Optional paused-state retention period in seconds. Always serialized
    /// (explicit `null` when unset) because E2B Python SDK >= 2.67.0 requires
    /// the key on every `ListedSandbox` response.
    #[serde(rename = "pausedRetentionSeconds", default)]
    #[schema(required = true, nullable = true)]
    pub paused_retention_seconds: Option<i64>,
    /// When a paused sandbox will be deleted under its paused retention policy.
    /// Always serialized (explicit `null` while running or when no paused
    /// retention is configured) for E2B Python SDK >= 2.67.0 compatibility.
    #[serde(rename = "expiresAt", default)]
    #[schema(required = true, nullable = true)]
    pub expires_at: Option<DateTime<Utc>>,
}

/// Detailed sandbox info returned by GET /sandboxes/{sandboxID}.
#[derive(Debug, Serialize, Deserialize, ToSchema)]
pub struct SandboxDetail {
    #[serde(rename = "templateID")]
    pub template_id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub alias: Option<String>,
    #[serde(rename = "sandboxID")]
    pub sandbox_id: String,
    #[serde(rename = "clientID")]
    pub client_id: String,
    #[serde(rename = "startedAt")]
    pub started_at: DateTime<Utc>,
    /// Estimated deadline. If none is available, the E2B SDK receives a 9999-12-31 sentinel; see endAtStatus.
    #[serde(
        rename = "endAt",
        default,
        serialize_with = "serialize_end_at",
        deserialize_with = "deserialize_end_at"
    )]
    #[schema(required = true, nullable = false)]
    pub end_at: Option<DateTime<Utc>>,
    /// "deadline" | "never" | "unknown"; absent when the backend did not report it.
    #[serde(rename = "endAtStatus", skip_serializing_if = "Option::is_none")]
    pub end_at_status: Option<String>,
    /// Persisted lifecycle config; absent when the spec was not read.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub lifecycle: Option<SandboxLifecycleConfig>,
    /// Persisted internet-access flag; absent when the spec was not read.
    #[serde(
        rename = "allowInternetAccess",
        skip_serializing_if = "Option::is_none"
    )]
    pub allow_internet_access: Option<bool>,
    /// Persisted egress config; absent when the spec was not read or when it
    /// carried only egress rules (rules never appear on the wire).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub network: Option<SandboxNetworkConfigEcho>,
    #[serde(rename = "envdVersion")]
    pub envd_version: String,
    #[serde(rename = "envdAccessToken", skip_serializing_if = "Option::is_none")]
    pub envd_access_token: Option<String>,
    /// Stored status or exit reason for the primary container. Omitted when unavailable.
    #[serde(rename = "errorReason", skip_serializing_if = "Option::is_none")]
    #[schema(nullable = false)]
    pub error_reason: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub domain: Option<String>,
    #[serde(rename = "cpuCount")]
    pub cpu_count: i32,
    /// Exact CPU allocation in millicores. Optional for compatibility with older responses.
    #[serde(rename = "cpuMilli", skip_serializing_if = "Option::is_none")]
    pub cpu_milli: Option<i32>,
    #[serde(rename = "memoryMB")]
    /// Historical field name; the value is memory in MiB.
    pub memory_mb: i32,
    #[serde(rename = "diskSizeMB", skip_serializing_if = "Option::is_none")]
    pub disk_size_mb: Option<i32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub metadata: Option<SandboxMetadata>,
    pub state: SandboxState,
    #[serde(rename = "volumeMounts", skip_serializing_if = "Option::is_none")]
    pub volume_mounts: Option<Vec<SandboxVolumeMount>>,
    #[serde(rename = "restartStatus", skip_serializing_if = "Option::is_none")]
    pub restart_status: Option<RestartStatus>,
    #[serde(rename = "configuredQos", skip_serializing_if = "Option::is_none")]
    pub configured_qos: Option<QosConfig>,
    /// CoW storage backend (xfs | jfs | cubestor). Omitted when unreported.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub backend: Option<String>,
    /// Active pause snapshot ID when the sandbox is paused.
    #[serde(rename = "pauseSnapshotID", skip_serializing_if = "Option::is_none")]
    pub pause_snapshot_id: Option<String>,
    /// Shared-backend sync status of the pause package (pending|inprogress|ready|failed).
    #[serde(rename = "pauseRemoteStatus", skip_serializing_if = "Option::is_none")]
    pub pause_remote_status: Option<String>,
    /// Optional paused-state retention period in seconds. Always serialized
    /// (explicit `null` when unset) because E2B Python SDK >= 2.67.0 requires
    /// the key on every `SandboxDetail` response.
    #[serde(rename = "pausedRetentionSeconds", default)]
    #[schema(required = true, nullable = true)]
    pub paused_retention_seconds: Option<i64>,
    /// When a paused sandbox will be deleted under its paused retention policy.
    /// Always serialized (explicit `null` while running or when no paused
    /// retention is configured) for E2B Python SDK >= 2.67.0 compatibility.
    #[serde(rename = "expiresAt", default)]
    #[schema(required = true, nullable = true)]
    pub expires_at: Option<DateTime<Utc>>,
}

// ─── Sandbox — pause/resume/connect/snapshot ──────────────────────────────

/// Request body for POST /sandboxes/{id}/resume (deprecated).
#[derive(Debug, Deserialize, Validate, ToSchema)]
#[allow(dead_code)]
pub struct ResumedSandbox {
    /// Idle timeout in seconds; None keeps the current value, 0 keeps the
    /// current value for this deprecated endpoint, -1 disables expiry, and a
    /// positive value starts a new window after resume.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    #[validate(custom(function = "validate_timeout_value"))]
    pub timeout: Option<i32>,
    #[serde(rename = "autoPause", default)]
    pub auto_pause: bool,
}

/// Request body for POST /sandboxes/{id}/connect.
#[derive(Debug, Deserialize, Validate, ToSchema)]
pub struct ConnectSandbox {
    /// Idle timeout in seconds; omitted to keep the current value, -1 for no expiry,
    /// and a positive value ensures at least that much remaining idle time without
    /// shortening a longer or unlimited window. Use POST /sandboxes/{id}/timeout
    /// to shorten it.
    /// Zero and values below -1 are invalid.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    #[validate(custom(function = "validate_connect_timeout_value"))]
    pub timeout: Option<i32>,
    /// Compute node IDs or host IPs eligible to host the sandbox when resuming
    /// a paused sandbox (ignored if the sandbox is already running).
    #[serde(
        rename = "distributionScope",
        alias = "distribution_scope",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub distribution_scope: Option<Vec<String>>,
}

/// Request body for POST /sandboxes/{id}/snapshots.
#[derive(Debug, Deserialize, ToSchema)]
pub struct CreateSnapshotRequest {
    pub name: Option<String>,
    /// Lifetime from READY in seconds; omitted or zero means no expiration.
    #[serde(default, rename = "ttlSeconds", alias = "ttl_seconds")]
    pub ttl_seconds: Option<i64>,
    /// CoW backend (xfs | jfs | cubestor). Empty means xfs.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub backend: Option<String>,
    /// Snapshot artifact mode: full | fs-only | filesystem (E2B alias).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub mode: Option<String>,
    /// E2B compatibility alias: false means fs-only.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub memory: Option<bool>,
    /// Deprecated E2B alias for `memory`; false means fs-only.
    #[serde(
        default,
        rename = "keepMemory",
        skip_serializing_if = "Option::is_none"
    )]
    pub keep_memory: Option<bool>,
}

/// Response for POST /sandboxes/{id}/snapshots.
#[derive(Debug, Serialize, ToSchema)]
pub struct SnapshotInfo {
    #[serde(rename = "snapshotID")]
    pub snapshot_id: String,
    pub names: Vec<String>,
    #[serde(rename = "expiresAt", skip_serializing_if = "Option::is_none")]
    pub expires_at: Option<DateTime<Utc>>,
    /// CoW backend that produced this snapshot (xfs | jfs | cubestor).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub backend: Option<String>,
    /// Shared-backend sync status (pending|running|ready|failed). Empty for xfs.
    #[serde(rename = "remoteStatus", skip_serializing_if = "Option::is_none")]
    pub remote_status: Option<String>,
    /// Snapshot artifact mode. Always one of full | fs-only.
    pub mode: SnapshotMode,
}

/// Query parameters for GET /snapshots.
#[derive(Debug, Deserialize, IntoParams)]
#[into_params(parameter_in = Query)]
pub struct ListSnapshotsQuery {
    /// Filter by originating sandbox ID.
    #[serde(rename = "sandboxID")]
    pub sandbox_id: Option<String>,
    /// Max items per page (default 100, max 100).
    pub limit: Option<i32>,
    /// Pagination cursor from previous response header x-next-token.
    #[serde(rename = "nextToken")]
    pub next_token: Option<String>,
    /// Filter by snapshot name or ID. (E2B SDK `list_snapshots` gained `name` in v2.33.0)
    pub name: Option<String>,
    /// Filter by CoW backend (xfs | jfs | cubestor).
    pub backend: Option<String>,
}

/// One entry in the GET /snapshots list.
#[derive(Debug, Serialize, ToSchema)]
pub struct SnapshotListItem {
    #[serde(rename = "snapshotID")]
    pub snapshot_id: String,
    pub names: Vec<String>,
    #[serde(rename = "expiresAt", skip_serializing_if = "Option::is_none")]
    pub expires_at: Option<DateTime<Utc>>,
    pub status: String,
    #[serde(rename = "originSandboxID", skip_serializing_if = "Option::is_none")]
    pub origin_sandbox_id: Option<String>,
    #[serde(rename = "createdAt", skip_serializing_if = "Option::is_none")]
    pub created_at: Option<DateTime<Utc>>,
    #[serde(rename = "updatedAt", skip_serializing_if = "Option::is_none")]
    pub updated_at: Option<DateTime<Utc>>,
    /// CoW backend that produced this snapshot (xfs | jfs | cubestor).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub backend: Option<String>,
    /// Shared-backend sync status (pending|running|ready|failed). Empty for xfs.
    #[serde(rename = "remoteStatus", skip_serializing_if = "Option::is_none")]
    pub remote_status: Option<String>,
    /// Snapshot artifact mode. Always one of full | fs-only.
    pub mode: SnapshotMode,
}

/// Request body for POST /sandboxes/{id}/rollback.
#[derive(Debug, Deserialize, ToSchema)]
pub struct RollbackRequest {
    #[serde(rename = "snapshotID")]
    pub snapshot_id: String,
    /// CoW backend (xfs | jfs | cubestor). Empty means Cubelet uses the snapshot catalog.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub backend: Option<String>,
}

/// Response for POST /sandboxes/{id}/rollback after synchronous completion.
#[derive(Debug, Serialize, ToSchema)]
pub struct RollbackResponse {
    #[serde(rename = "sandboxID")]
    pub sandbox_id: String,
    #[serde(rename = "snapshotID")]
    pub snapshot_id: String,
    #[serde(rename = "operationID")]
    pub operation_id: String,
    pub status: String,
}

/// Response for DELETE /templates/{templateID} when the target is a snapshot.
#[derive(Debug, Serialize, ToSchema)]
pub struct DeleteSnapshotResponse {
    #[serde(rename = "templateID")]
    pub template_id: String,
    #[serde(rename = "operationID")]
    pub operation_id: String,
    pub status: String,
}

// ─── Sandbox — logs ────────────────────────────────────────────────────────

#[derive(Debug, Serialize, Deserialize, Clone, ToSchema)]
#[serde(rename_all = "lowercase")]
pub enum LogLevel {
    Debug,
    Info,
    Warn,
    Error,
}

/// Single raw log line — matches E2B SandboxLog schema (timestamp + line).
#[derive(Debug, Serialize, Deserialize, ToSchema)]
pub struct SandboxLog {
    pub timestamp: DateTime<Utc>,
    pub line: String,
}

/// Structured log entry (v2 logs).
#[derive(Debug, Serialize, Deserialize, ToSchema)]
pub struct SandboxLogEntry {
    pub timestamp: DateTime<Utc>,
    pub message: String,
    pub level: LogLevel,
    pub fields: HashMap<String, String>,
}

/// Legacy log response — matches E2B SandboxLogs schema.
#[derive(Debug, Serialize, Deserialize, ToSchema)]
pub struct SandboxLogs {
    pub logs: Vec<SandboxLog>,
    #[serde(rename = "logEntries")]
    pub log_entries: Vec<SandboxLogEntry>,
}

/// v2 log response.
#[derive(Debug, Serialize, Deserialize, ToSchema)]
pub struct SandboxLogsV2Response {
    pub logs: Vec<SandboxLogEntry>,
    /// Last entry's ms timestamp; pass back as `cursor` with `nextCursorSeq`.
    #[serde(rename = "nextCursor", skip_serializing_if = "Option::is_none")]
    pub next_cursor: Option<i64>,
    /// Last entry's index within its millisecond; pass back as `cursorSeq`. 0 is valid.
    #[serde(rename = "nextCursorSeq", skip_serializing_if = "Option::is_none")]
    pub next_cursor_seq: Option<i64>,
    /// True when more matching entries exist beyond the returned page.
    #[serde(rename = "hasMore", default)]
    pub has_more: bool,
}

/// Query params for v1 sandbox logs.
#[derive(Debug, Deserialize, IntoParams)]
#[into_params(parameter_in = Query)]
pub struct SandboxLogsQuery {
    pub start: Option<i64>,
    #[serde(default = "default_log_limit")]
    pub limit: i32,
}

/// Query params for v2 sandbox logs.
#[derive(Debug, Deserialize, IntoParams)]
#[into_params(parameter_in = Query)]
pub struct SandboxLogsV2Query {
    /// Previous `nextCursor`; without `cursorSeq` it skips every event in that millisecond.
    pub cursor: Option<i64>,
    /// Previous `nextCursorSeq`; send with `cursor` so same-ms events are not skipped.
    #[serde(rename = "cursorSeq")]
    pub cursor_seq: Option<i64>,
    /// Max entries per page (default 1000, max 2000).
    #[serde(default = "default_log_limit")]
    pub limit: i32,
    /// tail returns the newest entries; mutually exclusive with cursor and cursorSeq.
    pub tail: Option<bool>,
    /// Accepted and ignored; kept so existing clients and generated types keep working.
    #[allow(dead_code)]
    pub direction: Option<String>,
}

/// Public v2 default; do not "align" it with the internal 200 without a breaking-change note.
fn default_log_limit() -> i32 {
    1000
}

// ─── Sandbox — network policy ─────────────────────────────────────────────

/// Request body for PUT /sandboxes/{id}/network.
///
/// The body is the complete desired egress policy, not a patch: any egress
/// field left out clears what the sandbox currently has (see the create-only
/// inbound exception below).
///
/// The policy fields sit at the top level rather than under `network`, matching
/// E2B's update endpoint so a client written against either SDK reaches the same
/// wire format. Note this is deliberately *not* the shape of our own create body
/// (which nests them, as E2B's create also does) -- the inconsistency is
/// upstream's, and following it costs less than making E2B clients silently
/// apply an empty policy.
///
/// `allowPublicTraffic` and `maskRequestHost` are CubeSandbox extensions; E2B's
/// update schema carries neither.
///
/// Unknown fields are rejected. Under full-replacement semantics a key that fails
/// to match is indistinguishable from one deliberately left out, so a typo like
/// `allowOu` would clear that policy dimension and answer 204 -- and combined with
/// an omitted `allowInternetAccess` it reopens egress the caller was restricting.
/// Failing the request is the only outcome that cannot be mistaken for success.
/// E2B's own update body carries only `allowOut`, `denyOut`, `rules` and
/// `allowInternetAccess`, all accepted here, so strictness costs no compatibility.
/// The two CubeSandbox extensions below are accepted for compatibility with
/// existing clients, but their values are ignored: inbound access is create-only
/// and the stored spec keeps its create-time values. `maskRequestHost` is still
/// validated on update, so an invalid value returns 400. A body carrying only
/// these extensions is an empty egress policy and clears the egress rules.
#[derive(Debug, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub struct UpdateSandboxNetworkRequest {
    #[serde(rename = "allowInternetAccess", alias = "allow_internet_access")]
    pub allow_internet_access: Option<bool>,
    /// Allowed outbound targets: IPv4 addresses and CIDRs, domains
    /// (`api.example.com`, `*.example.com`), or a single IPv4 address or
    /// domain limited to one port and protocol (`host:port:tcp`,
    /// `host:port:udp`, `host:icmp`; a CubeSandbox extension). Domain targets
    /// require deny-all (`allowInternetAccess=false` or `0.0.0.0/0` in
    /// `denyOut`).
    #[serde(rename = "allowOut", alias = "allow_out", default)]
    pub allow_out: Option<Vec<String>>,
    #[serde(rename = "denyOut", alias = "deny_out", default)]
    pub deny_out: Option<Vec<String>>,
    #[serde(rename = "allowPublicTraffic", alias = "allow_public_traffic", default)]
    pub allow_public_traffic: Option<bool>,
    #[serde(rename = "maskRequestHost", alias = "mask_request_host", default)]
    pub mask_request_host: Option<String>,
    #[serde(default)]
    pub rules: Option<EgressRulesInput>,
}

impl UpdateSandboxNetworkRequest {
    /// Split the body into the internet-access flag and the policy.
    ///
    /// The policy is `None` when the caller sent no policy field at all, which
    /// has to stay distinct from an explicitly emptied one so the service keeps
    /// applying its documented default.
    pub fn into_parts(self) -> Result<(Option<bool>, Option<SandboxNetworkConfig>), String> {
        let rules = match self.rules {
            Some(input) => Some(input.into_rules()?),
            None => None,
        };
        let network = SandboxNetworkConfig {
            allow_public_traffic: self.allow_public_traffic,
            allow_out: self.allow_out,
            deny_out: self.deny_out,
            mask_request_host: self.mask_request_host,
            rules,
        };
        let network = if network.is_empty() {
            None
        } else {
            Some(network)
        };
        Ok((self.allow_internet_access, network))
    }
}

// ─── Sandbox — timeout / refresh ──────────────────────────────────────────

/// Request body for POST /sandboxes/{id}/timeout
#[derive(Debug, Deserialize, Validate, ToSchema)]
pub struct SetTimeoutRequest {
    #[validate(custom(function = "validate_timeout_value"))]
    pub timeout: i32,
}

/// Request body for POST /sandboxes/{id}/volumes.
///
/// Mounts one existing plugin volume into a running sandbox. The same volume
/// at the same path and read-only flag is success; a different path or flag
/// is rejected by CubeMaster.
#[derive(Debug, Deserialize, ToSchema)]
pub struct AttachVolumeRequest {
    #[serde(rename = "volumeID")]
    pub volume_id: String,
    /// Absolute container path below `/`.
    pub path: String,
    #[serde(rename = "readOnly", default)]
    pub read_only: bool,
}

/// Rejects a volume id or mount path CubeMaster would refuse, so the public
/// API returns 400 before the node call.
pub fn validate_attach_volume(req: &AttachVolumeRequest) -> Result<(), String> {
    let volume_id = req.volume_id.trim();
    if volume_id.is_empty()
        || volume_id.len() > 128
        || volume_id == "."
        || volume_id == ".."
        || volume_id.contains('/')
        || volume_id.contains('\0')
        || volume_id.chars().any(char::is_whitespace)
    {
        return Err("invalid volume id".to_string());
    }
    let path = req.path.trim();
    if !path.starts_with('/')
        || path == "/"
        || path.contains('\0')
        || path.split('/').any(|seg| seg == "." || seg == "..")
    {
        return Err("container path must be an absolute path below /".to_string());
    }
    Ok(())
}

/// Validates the timeout value for SetTimeoutRequest.
///
/// Accepts:
/// - `>= 0`: normal TTL in seconds (0 = immediate expire)
/// - `-1`:  never-timeout sentinel (see `NEVER_TIMEOUT` in SDK)
///
/// Rejects all other negative values.
fn validate_timeout_value(timeout: i32) -> Result<(), validator::ValidationError> {
    if timeout >= 0 || timeout == -1 {
        Ok(())
    } else {
        Err(validator::ValidationError::new(
            "timeout_must_be_non_negative_or_never",
        ))
    }
}

/// Connect accepts the never-timeout sentinel or a positive timeout. An
/// omitted value keeps the current timeout; zero is intentionally rejected so
/// it cannot trigger an immediate lifecycle action while connecting.
fn validate_connect_timeout_value(timeout: i32) -> Result<(), validator::ValidationError> {
    if timeout == -1 || timeout > 0 {
        Ok(())
    } else {
        Err(validator::ValidationError::new(
            "connect_timeout_must_be_positive_or_never",
        ))
    }
}

/// Request body for POST /sandboxes/{id}/refreshes
#[derive(Debug, Deserialize, Validate, ToSchema)]
pub struct RefreshRequest {
    #[validate(custom(function = "validate_refresh_duration"))]
    #[schema(minimum = 1)]
    pub duration: Option<i32>,
}

/// Refresh extends the idle window by `duration` seconds, so the value must be
/// positive. Zero means "extend by nothing", which CubeMaster rejects with
/// `MasterParamsError`, so rejecting it here only saves the round trip and
/// still answers 400.
///
/// An omitted duration is not covered: `custom` validators are wrapped in
/// `if let Some(..)`, so `None` never reaches this function. The handler turns
/// it into 0 and CubeMaster rejects that instead, so the caller gets the same
/// 400 one hop later. Rejecting `None` at the edge would need a `required`
/// rule, which would also change what an omitted duration means - left alone
/// deliberately.
///
/// There is deliberately no upper bound. CubeMaster accepts any positive
/// duration - `Refresh` only checks `Duration <= 0` - and `SetTimeoutRequest`,
/// which CubeMaster documents as semantically identical, has no upper bound
/// either. An earlier `range(min = 0, max = 3600)` annotation was never
/// enforced because this handler did not validate at all; turning it on as-is
/// would have started rejecting durations that used to succeed.
fn validate_refresh_duration(duration: i32) -> Result<(), validator::ValidationError> {
    if duration > 0 {
        Ok(())
    } else {
        Err(validator::ValidationError::new(
            "refresh_duration_must_be_positive",
        ))
    }
}

// ─── Sandbox — list query ──────────────────────────────────────────────────

/// Query params for GET /sandboxes.
#[derive(Debug, Deserialize, IntoParams)]
#[into_params(parameter_in = Query)]
pub struct ListSandboxesQuery {
    /// `key=value` pairs joined by `&`, written as is, percent-encoded, or double-encoded as E2B's SDKs send it.
    /// A `&` or `=` inside a value must stay `%`-encoded after URL decoding (`+` is a space when form-encoded).
    /// An empty value is the same as omitting `metadata`: no filter.
    pub metadata: Option<String>,
}

/// Query params for GET /v2/sandboxes.
///
/// `limit` is validated rather than silently clamped: `limit=0`/`-1` used to
/// fall through `.max(1)` to a one-item page, and because every page costs a
/// full node-window walk (see `SandboxService::list_v2`), a client paging one
/// item at a time forced one cluster sweep *per sandbox*. Rejecting it with a
/// 400 also tells the caller its own request was wrong instead of quietly
/// returning less than it asked for.
#[derive(Debug, Deserialize, Validate, IntoParams)]
#[into_params(parameter_in = Query)]
pub struct ListSandboxesV2Query {
    /// `key=value` pairs joined by `&`, written as is, percent-encoded, or double-encoded as E2B's SDKs send it.
    /// A `&` or `=` inside a value must stay `%`-encoded after URL decoding (`+` is a space when form-encoded).
    /// An empty value is the same as omitting `metadata`: no filter.
    pub metadata: Option<String>,
    /// Comma-separated states: `running`, `paused` (includes pausing), `pausing`, `unknown` (aliases `stopped`, `error`).
    /// `pausing` is a Cube-native state: asking for it returns `pausing`; otherwise a pausing sandbox reads `paused`.
    /// Defaults to running and paused sandboxes; any unrecognised or empty value is a 400.
    pub state: Option<String>,
    /// Sort direction by start time (`startedAt`) across the full filtered set before pagination: `asc` or `desc`.
    /// Omitting `order` (or passing an empty value) preserves the legacy `sandboxID`-ascending order. Any other value is a 400.
    pub order: Option<String>,
    /// RFC 3339 timestamp; keeps sandboxes started at or after this instant (`startedAt >= startedAfter`).
    /// An empty value is treated as omitted; malformed timestamps return 400.
    #[serde(rename = "startedAfter", alias = "started_after")]
    pub started_after: Option<String>,
    /// Filter sandboxes by template ID or template alias (exact match).
    /// Sandboxes created without a template alias have no `alias` field and can only be matched by `templateID`.
    /// An empty value is treated as omitted.
    pub template: Option<String>,
    /// Continuation cursor from the previous response's `x-next-token` header.
    /// Must be replayed with the same `order` and filter parameters (`state`, `metadata`, `template`, `startedAfter`);
    /// a mismatched `order` returns 400 and changing filters mid-pagination can cause duplicates or skipped items.
    #[serde(rename = "nextToken")]
    pub next_token: Option<String>,
    #[serde(default = "default_page_limit")]
    #[validate(range(min = 1, max = 1000, message = "limit must be between 1 and 1000"))]
    pub limit: i32,
}

fn default_page_limit() -> i32 {
    100
}

#[cfg(test)]
mod tests {
    use super::{
        ConnectSandbox, ConnectSandboxV2, CreateTemplateRequest, ListedSandbox, NewSandbox,
        NewSandboxV2, ResumedSandbox, SandboxDetail, SandboxLifecycleConfig, SandboxNetworkConfig,
        SandboxNetworkConfigEcho, SandboxOnTimeout, SandboxState, SetTimeoutRequest,
        TemplateAliasLookupResponse, UpdateSandboxNetworkRequest,
    };
    use chrono::{DateTime, Utc};
    use validator::Validate;

    const SENTINEL: &str = "9999-12-31T23:59:59Z";

    fn ts(secs: i64) -> DateTime<Utc> {
        DateTime::from_timestamp(secs, 0).unwrap()
    }

    fn listed(end_at: Option<DateTime<Utc>>) -> ListedSandbox {
        ListedSandbox {
            template_id: "tpl-1".into(),
            alias: None,
            sandbox_id: "sb-1".into(),
            client_id: "host-1".into(),
            started_at: ts(1_700_000_000),
            end_at,
            cpu_count: 2,
            cpu_milli: None,
            memory_mb: 1024,
            disk_size_mb: None,
            metadata: None,
            state: SandboxState::Running,
            envd_version: "v1".into(),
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
        }
    }

    fn detail(end_at: Option<DateTime<Utc>>) -> SandboxDetail {
        SandboxDetail {
            template_id: "tpl-1".into(),
            alias: None,
            sandbox_id: "sb-1".into(),
            client_id: "host-1".into(),
            started_at: ts(1_700_000_000),
            end_at,
            error_reason: None,
            envd_version: "v1".into(),
            envd_access_token: None,
            domain: None,
            cpu_count: 2,
            cpu_milli: None,
            memory_mb: 1024,
            disk_size_mb: None,
            metadata: None,
            state: SandboxState::Running,
            volume_mounts: None,
            restart_status: None,
            configured_qos: None,
            lifecycle: None,
            allow_internet_access: None,
            network: None,
            end_at_status: None,
            backend: None,
            pause_snapshot_id: None,
            pause_remote_status: None,
            paused_retention_seconds: None,
            expires_at: None,
        }
    }

    #[test]
    fn never_timeout_serializes_sentinel_end_at() {
        for value in [
            serde_json::to_value(listed(None)).unwrap(),
            serde_json::to_value(detail(None)).unwrap(),
        ] {
            assert_eq!(value["endAt"], SENTINEL);
        }
    }

    #[test]
    fn real_end_at_is_preserved() {
        let deadline = ts(1_800_000_000);
        for value in [
            serde_json::to_value(listed(Some(deadline))).unwrap(),
            serde_json::to_value(detail(Some(deadline))).unwrap(),
        ] {
            assert_eq!(value["endAt"], "2027-01-15T08:00:00Z");
        }
    }

    #[test]
    fn missing_end_at_still_deserializes_as_none() {
        let body = r#"{
            "templateID": "tpl-1", "sandboxID": "sb-1", "clientID": "host-1",
            "startedAt": "2023-11-14T22:13:20Z", "cpuCount": 2, "memoryMB": 1024,
            "envdVersion": "v1", "state": "running"
        }"#;
        let parsed: ListedSandbox = serde_json::from_str(body).unwrap();
        assert!(parsed.end_at.is_none());
        assert!(parsed.paused_retention_seconds.is_none());
        assert!(parsed.expires_at.is_none());
    }

    #[test]
    fn paused_retention_fields_always_serialize_when_unset() {
        for value in [
            serde_json::to_value(listed(None)).unwrap(),
            serde_json::to_value(detail(None)).unwrap(),
        ] {
            let obj = value
                .as_object()
                .expect("sandbox serializes as JSON object");
            assert_eq!(
                obj.get("pausedRetentionSeconds"),
                Some(&serde_json::Value::Null)
            );
            assert_eq!(obj.get("expiresAt"), Some(&serde_json::Value::Null));
        }
    }

    #[test]
    fn paused_retention_fields_round_trip_when_set() {
        let expiry = ts(1_800_000_000);
        let mut l = listed(None);
        l.paused_retention_seconds = Some(3600);
        l.expires_at = Some(expiry);
        let lv = serde_json::to_value(&l).unwrap();
        assert_eq!(lv["pausedRetentionSeconds"], 3600);
        assert_eq!(lv["expiresAt"], "2027-01-15T08:00:00Z");
        let l_parsed: ListedSandbox = serde_json::from_value(lv).unwrap();
        assert_eq!(l_parsed.paused_retention_seconds, Some(3600));
        assert_eq!(l_parsed.expires_at, Some(expiry));

        let mut d = detail(None);
        d.paused_retention_seconds = Some(86_400);
        d.expires_at = Some(expiry);
        let dv = serde_json::to_value(&d).unwrap();
        assert_eq!(dv["pausedRetentionSeconds"], 86_400);
        assert_eq!(dv["expiresAt"], "2027-01-15T08:00:00Z");
        let d_parsed: SandboxDetail = serde_json::from_value(dv).unwrap();
        assert_eq!(d_parsed.paused_retention_seconds, Some(86_400));
        assert_eq!(d_parsed.expires_at, Some(expiry));
    }

    #[test]
    fn end_at_round_trips_through_the_sentinel() {
        let listed_value = serde_json::to_value(listed(None)).unwrap();
        assert_eq!(listed_value["endAt"], SENTINEL);
        let parsed: ListedSandbox = serde_json::from_value(listed_value).unwrap();
        assert!(
            parsed.end_at.is_none(),
            "sentinel must deserialize back to None"
        );

        let detail_value = serde_json::to_value(detail(None)).unwrap();
        assert_eq!(detail_value["endAt"], SENTINEL);
        let parsed: SandboxDetail = serde_json::from_value(detail_value).unwrap();
        assert!(
            parsed.end_at.is_none(),
            "sentinel must deserialize back to None"
        );
    }

    #[test]
    fn config_echo_uses_e2b_wire_key_names() {
        let mut sandbox = listed(None);
        sandbox.lifecycle = Some(SandboxLifecycleConfig {
            on_timeout: SandboxOnTimeout::Pause,
            auto_resume: true,
        });
        sandbox.allow_internet_access = Some(false);
        sandbox.network = Some(SandboxNetworkConfigEcho {
            deny_out: Some(vec!["1.2.3.4/32".into()]),
            ..Default::default()
        });
        let value = serde_json::to_value(sandbox).unwrap();

        assert_eq!(
            value["lifecycle"],
            serde_json::json!({"onTimeout": "pause", "autoResume": true})
        );
        assert_eq!(value["allowInternetAccess"], false);
        assert_eq!(
            value["network"],
            serde_json::json!({"denyOut": ["1.2.3.4/32"]})
        );
    }

    fn update_parts(body: &str) -> Result<(Option<bool>, Option<SandboxNetworkConfig>), String> {
        serde_json::from_str::<UpdateSandboxNetworkRequest>(body)
            .expect("body should deserialize")
            .into_parts()
    }

    #[test]
    fn update_network_reads_the_flat_body() {
        let (internet, net) = update_parts(
            r#"{"allowInternetAccess": false, "allowOut": ["8.8.8.8"], "denyOut": ["1.1.1.1"]}"#,
        )
        .expect("valid body");
        assert_eq!(internet, Some(false));
        let net = net.expect("policy");
        assert_eq!(net.allow_out.as_deref(), Some(&["8.8.8.8".to_string()][..]));
        assert_eq!(net.deny_out.as_deref(), Some(&["1.1.1.1".to_string()][..]));
    }

    #[test]
    fn update_network_reads_the_e2b_snake_case_flag() {
        // E2B's schema spells this one field snake_case while the rest are camel.
        let (internet, _) =
            update_parts(r#"{"allowOut": ["8.8.8.8"], "allow_internet_access": false}"#)
                .expect("valid body");
        assert_eq!(internet, Some(false));
    }

    #[test]
    fn update_network_treats_an_empty_body_as_no_policy() {
        // Must stay None rather than an emptied policy, or `{}` would stop
        // meaning "apply the documented default".
        let (internet, net) = update_parts("{}").expect("valid body");
        assert!(internet.is_none());
        assert!(net.is_none());
    }

    #[test]
    fn update_network_still_accepts_create_only_inbound_extensions() {
        // Compatibility: existing CubeSandbox clients may still send these
        // fields. They must deserialize rather than fail deny_unknown_fields;
        // CubeMaster ignores the values and keeps the create-time spec.
        let (_, net) = update_parts(
            r#"{"denyOut": ["203.0.113.7/32"], "allowPublicTraffic": false, "maskRequestHost": "localhost:${PORT}"}"#,
        )
        .expect("create-only extensions remain accepted");
        let net = net.expect("policy");
        assert_eq!(net.allow_public_traffic, Some(false));
        assert_eq!(net.mask_request_host.as_deref(), Some("localhost:${PORT}"));
        assert_eq!(
            net.deny_out.as_deref(),
            Some(&["203.0.113.7/32".to_string()][..])
        );
    }

    #[test]
    fn update_network_rejects_bodies_that_would_silently_clear_the_policy() {
        // openapi.yml used to document the nested create shape for this endpoint.
        // A client following it sent the whole policy under `network`, which
        // deserialized into an all-None body and replaced the sandbox's egress
        // policy with the platform default -- public egress reopened, answered
        // with 204. A misspelled key clears one dimension the same silent way.
        // Both have to fail, because under full replacement a key that does not
        // match is indistinguishable from one deliberately omitted.
        for body in [
            r#"{"network": {"allowOut": ["8.8.8.8"]}}"#,
            r#"{"allowOu": ["8.8.8.8"]}"#,
        ] {
            serde_json::from_str::<UpdateSandboxNetworkRequest>(body)
                .expect_err(&format!("body must be rejected: {body}"));
        }
    }

    #[test]
    fn update_network_keeps_our_rule_list_verbatim() {
        let (_, net) = update_parts(
            r#"{"rules": [{"name": "n", "match": {"host": "h", "port": 443, "scheme": "https"},
                           "action": {"allow": false}}]}"#,
        )
        .expect("valid body");
        let rules = net.expect("policy").rules.expect("rules");
        assert_eq!(rules.len(), 1);
        assert_eq!(rules[0].name, "n");
        // The deny verdict is exactly what E2B's shape cannot carry.
        assert!(!rules[0].action.allow);
    }

    #[test]
    fn update_network_converts_e2b_catch_all_host() {
        let (_, net) = update_parts(
            r#"{"rules": {"*": [{"transform": {"headers": {"Authorization": "sek"}}}]}}"#,
        )
        .expect("catch-all host should convert");
        let rules = net.expect("policy").rules.expect("rules");
        assert_eq!(rules.len(), 1);
        assert_eq!(rules[0].name, "e2b-transform-*");
        assert_eq!(rules[0].r#match.host.as_deref(), Some("*"));
        let inject = rules[0].action.inject.as_ref().expect("inject");
        assert_eq!(inject[0].header, "Authorization");
        assert_eq!(inject[0].secret, "sek");
    }

    #[test]
    fn update_network_converts_e2b_per_host_rules() {
        let (_, net) = update_parts(
            r#"{"rules": {"api.example.com": [{"transform": {"headers": {"X-Token": "abc"}}}]}}"#,
        )
        .expect("valid body");
        let rules = net.expect("policy").rules.expect("rules");
        assert_eq!(rules.len(), 1);
        // Same naming the Python SDK produces, so audit records match whichever
        // side did the translation.
        assert_eq!(rules[0].name, "e2b-transform-api.example.com");
        assert_eq!(rules[0].r#match.host.as_deref(), Some("api.example.com"));
        assert!(rules[0].action.allow);
        let inject = rules[0].action.inject.as_ref().expect("inject");
        assert_eq!(inject[0].header, "X-Token");
        assert_eq!(inject[0].secret, "abc");
    }

    #[test]
    fn update_network_indexes_multiple_transforms_per_host() {
        let (_, net) = update_parts(
            r#"{"rules": {"h": [{"transform": {"headers": {"A": "1"}}},
                                {"transform": {"headers": {"B": "2"}}}]}}"#,
        )
        .expect("valid body");
        let rules = net.expect("policy").rules.expect("rules");
        assert_eq!(rules[0].name, "e2b-transform-h-0");
        assert_eq!(rules[1].name, "e2b-transform-h-1");
    }

    #[test]
    fn update_network_rejects_e2b_rules_it_cannot_express() {
        // An unsupported transform kind, and a host keyed to nothing, are the
        // two ways this subset silently loses intent.
        assert!(
            serde_json::from_str::<UpdateSandboxNetworkRequest>(
                r#"{"rules": {"h": [{"transform": {"rewrite": {}}}]}}"#
            )
            .is_err(),
            "unknown transform kind must not deserialize"
        );
        assert!(update_parts(r#"{"rules": {"h": []}}"#).is_err());
        assert!(update_parts(r#"{"rules": {"h": [{}]}}"#).is_err());
    }

    #[test]
    fn set_timeout_request_rejects_invalid_negative_values() {
        // Only -1 (NEVER_TIMEOUT) is accepted as a valid negative value.
        for timeout in [-2, -100, -999] {
            let req = SetTimeoutRequest { timeout };
            assert!(
                req.validate().is_err(),
                "timeout={timeout} should be rejected (only -1 is valid negative)"
            );
        }
    }

    #[test]
    fn set_timeout_request_accepts_never_timeout() {
        let req = SetTimeoutRequest { timeout: -1 };
        req.validate()
            .unwrap_or_else(|e| panic!("NEVER_TIMEOUT (-1) should be valid: {e}"));
    }

    #[test]
    fn set_timeout_request_accepts_zero_and_positive() {
        for timeout in [0, 60, 3600] {
            let req = SetTimeoutRequest { timeout };
            req.validate()
                .unwrap_or_else(|e| panic!("timeout={timeout} should be valid: {e}"));
        }
    }

    #[test]
    fn resume_and_connect_accept_omitted_never_and_positive_timeouts() {
        for timeout in [None, Some(-1), Some(60)] {
            ConnectSandbox {
                timeout,
                distribution_scope: None,
            }
            .validate()
            .unwrap_or_else(|e| panic!("connect timeout={timeout:?} should be valid: {e}"));
            ResumedSandbox {
                timeout,
                auto_pause: false,
            }
            .validate()
            .unwrap_or_else(|e| panic!("resume timeout={timeout:?} should be valid: {e}"));
        }

        ResumedSandbox {
            timeout: Some(0),
            auto_pause: false,
        }
        .validate()
        .expect("deprecated resume keeps the current timeout for zero");

        for timeout in [0, -2] {
            assert!(ConnectSandbox {
                timeout: Some(timeout),
                distribution_scope: None,
            }
            .validate()
            .is_err());
        }
        assert!(ResumedSandbox {
            timeout: Some(-2),
            auto_pause: false,
        }
        .validate()
        .is_err());
    }

    #[test]
    fn sandbox_network_config_accepts_snake_case_policy_fields() {
        let cfg: SandboxNetworkConfig = serde_json::from_value(serde_json::json!({
            "allow_out": ["api.example.com", "8.8.8.8"],
            "deny_out": ["0.0.0.0/0"],
            "maskRequestHost": "localhost:${PORT}"
        }))
        .expect("network config should deserialize");

        assert_eq!(
            cfg.allow_out,
            Some(vec!["api.example.com".to_string(), "8.8.8.8".to_string()])
        );
        assert_eq!(cfg.deny_out, Some(vec!["0.0.0.0/0".to_string()]));
        assert_eq!(cfg.mask_request_host.as_deref(), Some("localhost:${PORT}"));
    }

    #[test]
    fn sandbox_network_config_accepts_e2b_host_keyed_rules() {
        let cfg: SandboxNetworkConfig = serde_json::from_value(serde_json::json!({
            "rules": {
                "api.example.com": [{
                    "transform": {
                        "headers": {"X-Header": "Content"}
                    }
                }]
            }
        }))
        .expect("E2B network rules should deserialize");

        let rules = cfg.rules.expect("rules");
        assert_eq!(rules.len(), 1);
        assert_eq!(rules[0].name, "e2b-transform-api.example.com");
        assert_eq!(rules[0].r#match.host.as_deref(), Some("api.example.com"));
        assert!(rules[0].action.allow);
        assert_eq!(
            rules[0].action.inject.as_ref().unwrap()[0].header,
            "X-Header"
        );
        assert_eq!(
            rules[0].action.inject.as_ref().unwrap()[0].secret,
            "Content"
        );
    }

    #[test]
    fn sandbox_network_config_ignores_e2b_noop_rules() {
        let cfg: SandboxNetworkConfig = serde_json::from_value(serde_json::json!({
            "rules": {
                "api.example.com": [
                    {},
                    {"transform": {}},
                    {"transform": {"headers": {}}},
                    {"transform": {"headers": {"X-Header": "Content"}}}
                ]
            }
        }))
        .expect("E2B no-op network rules should deserialize");

        let rules = cfg.rules.expect("rules");
        assert_eq!(rules.len(), 1);
        assert_eq!(rules[0].name, "e2b-transform-api.example.com");
        assert_eq!(rules[0].r#match.host.as_deref(), Some("api.example.com"));
        assert_eq!(
            rules[0].action.inject.as_ref().unwrap()[0].header,
            "X-Header"
        );
    }

    #[test]
    fn sandbox_network_config_rejects_unknown_e2b_transforms() {
        let result = serde_json::from_value::<SandboxNetworkConfig>(serde_json::json!({
            "rules": {
                "api.example.com": [{
                    "transform": {
                        "rewrite": "https://other.example.com"
                    }
                }]
            }
        }));

        assert!(
            result.is_err(),
            "unsupported transforms must not be ignored"
        );
    }

    #[test]
    fn sandbox_network_config_preserves_array_rules() {
        let cfg: SandboxNetworkConfig = serde_json::from_value(serde_json::json!({
            "rules": [{
                "name": "existing",
                "match": {"host": "api.example.com"},
                "action": {"allow": false}
            }]
        }))
        .expect("array network rules should deserialize");

        let rule = &cfg.rules.expect("rules")[0];
        assert_eq!(rule.name, "existing");
        assert!(!rule.action.allow);
    }

    #[test]
    fn new_sandbox_accepts_e2b_network_rules_map() {
        let req: NewSandbox = serde_json::from_value(serde_json::json!({
            "templateID": "tpl-1",
            "network": {
                "allowOut": ["api.example.com"],
                "denyOut": ["0.0.0.0/0"],
                "rules": {
                    "api.example.com": [{
                        "transform": {
                            "headers": {"X-Header": "Content"}
                        }
                    }]
                }
            }
        }))
        .expect("E2B create request should deserialize");

        let rule = &req.network.expect("network").rules.expect("rules")[0];
        assert_eq!(rule.r#match.host.as_deref(), Some("api.example.com"));
        assert_eq!(rule.action.inject.as_ref().unwrap()[0].header, "X-Header");
    }

    #[test]
    fn new_sandbox_v2_flatten_preserves_network_rules_and_aliases() {
        // flatten must preserve v1's custom network.rules deserialization and envs alias.
        let req: NewSandboxV2 = serde_json::from_value(serde_json::json!({
            "templateID": "tpl-1",
            "autoPauseMemory": true,
            "envs": {"CUBE_TEST_ENV": "value"},
            "metadata": {"owner": "alice"},
            "volumeMounts": [{"name": "dataset", "path": "/data", "readOnly": true}],
            "network": {
                "allowOut": ["api.example.com"],
                "rules": {
                    "api.example.com": [{
                        "transform": {"headers": {"X-Header": "Content"}}
                    }]
                }
            }
        }))
        .expect("v2 sandbox request should deserialize through flatten");

        assert_eq!(req.auto_pause_memory, Some(true));
        let base = req.base;
        assert_eq!(
            base.env_vars
                .as_ref()
                .and_then(|e| e.get("CUBE_TEST_ENV"))
                .map(String::as_str),
            Some("value")
        );
        assert_eq!(
            base.metadata
                .as_ref()
                .and_then(|m| m.get("owner"))
                .map(String::as_str),
            Some("alice")
        );
        assert!(base.volume_mounts.as_ref().unwrap()[0].read_only);

        let rule = &base.network.as_ref().unwrap().rules.as_ref().unwrap()[0];
        assert_eq!(rule.name, "e2b-transform-api.example.com");
        assert_eq!(rule.r#match.host.as_deref(), Some("api.example.com"));
        assert_eq!(rule.action.inject.as_ref().unwrap()[0].header, "X-Header");
    }

    #[test]
    fn new_sandbox_v2_accepts_snake_case_auto_pause_memory() {
        // snake_case alias must resolve too, so a hand-rolled client cannot
        // silently bypass the false rejection.
        let req: NewSandboxV2 = serde_json::from_value(serde_json::json!({
            "templateID": "tpl-1",
            "auto_pause_memory": false
        }))
        .expect("snake_case auto_pause_memory should deserialize");

        assert_eq!(req.auto_pause_memory, Some(false));
    }

    #[test]
    fn new_sandbox_v2_flatten_preserves_cubesandbox_rule_array() {
        // CubeSandbox's ordered-array rules shape must also survive flatten.
        let req: NewSandboxV2 = serde_json::from_value(serde_json::json!({
            "templateID": "tpl-1",
            "network": {
                "rules": [{
                    "name": "n",
                    "match": {"host": "h", "port": 443, "scheme": "https"},
                    "action": {"allow": false}
                }]
            }
        }))
        .expect("v2 sandbox request with array rules should deserialize");

        let rule = &req.base.network.as_ref().unwrap().rules.as_ref().unwrap()[0];
        assert_eq!(rule.name, "n");
        assert!(!rule.action.allow);
    }

    #[test]
    fn connect_sandbox_v2_flatten_preserves_timeout_and_memory() {
        let req: ConnectSandboxV2 = serde_json::from_value(serde_json::json!({
            "timeout": 300,
            "memory": true,
            "distributionScope": ["node-a", "10.0.0.2"]
        }))
        .expect("v2 connect request should deserialize through flatten");

        assert_eq!(req.memory, Some(true));
        assert_eq!(req.base.timeout, Some(300));
        assert_eq!(
            req.base.distribution_scope,
            Some(vec!["node-a".to_string(), "10.0.0.2".to_string()])
        );
    }

    #[test]
    fn connect_sandbox_accepts_snake_case_distribution_scope() {
        let req: ConnectSandbox = serde_json::from_value(serde_json::json!({
            "distribution_scope": ["node-b"]
        }))
        .expect("connect request should accept snake_case distribution_scope");

        assert_eq!(req.distribution_scope, Some(vec!["node-b".to_string()]));
    }

    #[test]
    fn new_sandbox_accepts_e2b_envs_alias() {
        let req: NewSandbox = serde_json::from_value(serde_json::json!({
            "templateID": "tpl-1",
            "envs": {
                "CUBE_TEST_ENV": "value"
            }
        }))
        .expect("new sandbox request should deserialize");

        assert_eq!(
            req.env_vars
                .as_ref()
                .and_then(|envs| envs.get("CUBE_TEST_ENV"))
                .map(String::as_str),
            Some("value")
        );
    }

    #[test]
    fn new_sandbox_and_v2_accept_e2b_cpu_count_and_memory_mb() {
        let v1: NewSandbox = serde_json::from_value(serde_json::json!({
            "templateID": "tpl-1",
            "cpuCount": 4,
            "memoryMB": 4096
        }))
        .expect("v1 request with cpuCount/memoryMB should deserialize");
        assert_eq!(v1.cpu, None);
        assert_eq!(v1.cpu_count, Some(4));
        assert_eq!(v1.memory, None);
        assert_eq!(v1.memory_mb, Some(4096));

        let v2: NewSandboxV2 = serde_json::from_value(serde_json::json!({
            "templateID": "tpl-1",
            "cpuCount": 8,
            "memoryMB": 8192,
            "autoPauseMemory": true
        }))
        .expect("v2 request with cpuCount/memoryMB should deserialize through flatten");
        assert_eq!(v2.base.cpu_count, Some(8));
        assert_eq!(v2.base.memory_mb, Some(8192));
        assert_eq!(v2.auto_pause_memory, Some(true));

        let snake: NewSandboxV2 = serde_json::from_value(serde_json::json!({
            "templateID": "tpl-1",
            "cpu_count": 2,
            "memory_mb": 2048
        }))
        .expect("v2 request with snake_case cpu_count/memory_mb should deserialize");
        assert_eq!(snake.base.cpu_count, Some(2));
        assert_eq!(snake.base.memory_mb, Some(2048));
    }

    #[test]
    fn new_sandbox_volume_mount_read_only_is_optional() {
        let req: NewSandbox = serde_json::from_value(serde_json::json!({
            "templateID": "tpl-1",
            "volumeMounts": [
                {"name": "dataset", "path": "/data", "readOnly": true},
                {"name": "workspace", "path": "/workspace"},
                {"name": "cache", "path": "/cache", "readOnly": false}
            ]
        }))
        .expect("volume mounts should deserialize");

        let mounts = req.volume_mounts.expect("volume mounts");
        assert!(mounts[0].read_only);
        assert!(!mounts[1].read_only);
        assert!(!mounts[2].read_only);
        assert_eq!(
            serde_json::to_value(&mounts[0]).expect("serialize read-only mount"),
            serde_json::json!({"name": "dataset", "path": "/data", "readOnly": true})
        );
        assert_eq!(
            serde_json::to_value(&mounts[1]).expect("serialize read-write mount"),
            serde_json::json!({"name": "workspace", "path": "/workspace"})
        );
        assert_eq!(
            serde_json::to_value(&mounts[2]).expect("serialize explicit read-write mount"),
            serde_json::json!({"name": "cache", "path": "/cache"})
        );
    }

    #[test]
    fn create_template_request_accepts_name_and_alias() {
        let req: CreateTemplateRequest = serde_json::from_value(serde_json::json!({
            "name": "stable-python:v1",
            "alias": "legacy-python",
            "image": "python:3.11"
        }))
        .expect("create template request should deserialize");

        assert_eq!(req.name.as_deref(), Some("stable-python:v1"));
        assert_eq!(req.alias.as_deref(), Some("legacy-python"));
    }

    #[test]
    fn template_alias_lookup_response_serializes_e2b_shape() {
        let resp = TemplateAliasLookupResponse {
            template_id: "tpl-abc".to_string(),
            public: true,
        };

        let json = serde_json::to_value(resp).expect("response should serialize");
        assert_eq!(json["templateID"], "tpl-abc");
        assert_eq!(json["public"], true);
    }

    #[test]
    fn create_template_accepts_canonical_qos_shape() {
        let req: CreateTemplateRequest = serde_json::from_value(serde_json::json!({
            "image": "example.invalid/sandbox:latest",
            "qos": {
                "network": {
                    "bandwidthMbps": 100,
                    "packetsPerSecond": 5000
                }
            }
        }))
        .expect("template qos should deserialize");

        let qos = req.qos.expect("qos");
        let network = qos.network.expect("network qos");
        assert_eq!(network.bandwidth_mbps, Some(100));
        assert_eq!(network.packets_per_second, Some(5000));
    }

    #[test]
    fn create_template_accepts_packets_only_qos_shape() {
        let req: CreateTemplateRequest = serde_json::from_value(serde_json::json!({
            "image": "example.invalid/sandbox:latest",
            "qos": {
                "network": {
                    "packetsPerSecond": 5000
                }
            }
        }))
        .expect("packets-only template qos should deserialize");

        let qos = req.qos.expect("qos");
        let network = qos.network.as_ref().expect("network qos");
        assert_eq!(network.bandwidth_mbps, None);
        assert_eq!(network.packets_per_second, Some(5000));
        let serialized = serde_json::to_value(qos).expect("qos should serialize");
        assert_eq!(
            serialized,
            serde_json::json!({
                "network": {"packetsPerSecond": 5000}
            })
        );
    }

    #[test]
    fn create_template_accepts_block_io_only_qos_shape() {
        let req: CreateTemplateRequest = serde_json::from_value(serde_json::json!({
            "image": "example.invalid/sandbox:latest",
            "qos": {
                "blockIo": {
                    "throughputMiBps": 64,
                    "iops": 1000
                }
            }
        }))
        .expect("block-io-only template qos should deserialize");

        let qos = req.qos.expect("qos");
        assert!(qos.network.is_none());
        let block_io = qos.block_io.expect("block io qos");
        assert_eq!(block_io.throughput_mibps, Some(64));
        assert_eq!(block_io.iops, Some(1000));
    }

    #[test]
    fn create_template_rejects_unknown_qos_fields() {
        let err = serde_json::from_value::<CreateTemplateRequest>(serde_json::json!({
            "image": "example.invalid/sandbox:latest",
            "qos": {
                "network": {
                    "bandwidth_mbps": 100
                }
            }
        }))
        .expect_err("unknown qos fields must be rejected");

        assert!(err.to_string().contains("bandwidth_mbps"));
    }
}

// ─── Templates ─────────────────────────────────────────────────────────────

/// Query params for GET /templates.
#[derive(Debug, Deserialize, Default, IntoParams)]
#[into_params(parameter_in = Query)]
#[allow(dead_code)]
pub struct ListTemplatesQuery {
    /// Optional CubeMaster instance_type filter (currently no server-side filter;
    /// reserved for future use).
    pub instance_type: Option<String>,
}

/// Summary row returned by GET /templates.
#[derive(Debug, Serialize, Deserialize, Clone, ToSchema)]
pub struct TemplateSummary {
    #[serde(rename = "templateID")]
    pub template_id: String,
    pub public: bool,
    #[serde(rename = "instanceType", skip_serializing_if = "Option::is_none")]
    pub instance_type: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub version: Option<String>,
    pub status: String,
    #[serde(rename = "lastError", skip_serializing_if = "Option::is_none")]
    pub last_error: Option<String>,
    #[serde(rename = "createdAt", skip_serializing_if = "Option::is_none")]
    pub created_at: Option<String>,
    #[serde(rename = "imageInfo", skip_serializing_if = "Option::is_none")]
    pub image_info: Option<String>,
    /// Latest create/rebuild job id for the template.
    #[serde(rename = "jobID", skip_serializing_if = "Option::is_none")]
    pub job_id: Option<String>,
    /// E2B template aliases. CubeSandbox has no namespace model, so this
    /// mirrors the stable alias when one is configured.
    pub aliases: Vec<String>,
}

/// Detailed template response (GET /templates/:id).
#[derive(Debug, Serialize, ToSchema)]
pub struct TemplateDetail {
    #[serde(rename = "templateID")]
    pub template_id: String,
    pub public: bool,
    #[serde(rename = "instanceType", skip_serializing_if = "Option::is_none")]
    pub instance_type: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub version: Option<String>,
    pub status: String,
    #[serde(rename = "lastError", skip_serializing_if = "Option::is_none")]
    pub last_error: Option<String>,
    #[serde(rename = "createdAt", skip_serializing_if = "Option::is_none")]
    pub created_at: Option<String>,
    pub replicas: Vec<serde_json::Value>,
    #[serde(rename = "createRequest", skip_serializing_if = "Option::is_none")]
    pub create_request: Option<serde_json::Value>,
    /// Network type used when the template was created, e.g. "tap".
    #[serde(rename = "networkType", skip_serializing_if = "Option::is_none")]
    pub network_type: Option<String>,
    /// Whether public internet access is allowed for sandboxes from this template.
    #[serde(
        rename = "allowInternetAccess",
        skip_serializing_if = "Option::is_none"
    )]
    pub allow_internet_access: Option<bool>,
    #[serde(rename = "configuredQos", skip_serializing_if = "Option::is_none")]
    pub configured_qos: Option<QosConfig>,
    /// Latest create/rebuild job id for the template.
    #[serde(rename = "jobID", skip_serializing_if = "Option::is_none")]
    pub job_id: Option<String>,
    /// E2B template aliases. CubeSandbox has no namespace model, so this
    /// mirrors the stable alias when one is configured.
    pub aliases: Vec<String>,
}

/// One extra /etc/hosts entry supplied when creating a template.
#[derive(Debug, Deserialize, ToSchema, Clone)]
pub struct TemplateHost {
    /// Address written into /etc/hosts.
    pub ip: String,
    /// Names that resolve to `ip`.
    pub hostnames: Vec<String>,
}

/// Body for POST /templates (create from image).
#[derive(Debug, Deserialize, Validate, ToSchema)]
pub struct CreateTemplateRequest {
    /// Deprecated and ignored. Template IDs are always generated server-side
    /// with the `tpl-` prefix; clients must use the returned `templateID`.
    #[serde(rename = "templateID", default)]
    #[allow(dead_code)]
    pub template_id: String,
    /// E2B v3 template name. A tag suffix after ':' is accepted by CubeAPI but
    /// only the name portion is forwarded as the CubeMaster alias.
    #[serde(default)]
    pub name: Option<String>,
    /// Deprecated E2B template alias. Used when `name` is absent or blank.
    #[serde(default)]
    pub alias: Option<String>,
    #[serde(rename = "instanceType", default)]
    pub instance_type: Option<String>,
    /// Container image reference, e.g. `registry.example.com/code:latest`.
    #[validate(length(min = 1))]
    pub image: String,
    /// Writable layer size for the rootfs, e.g. "1G".
    #[serde(rename = "writableLayerSize", default)]
    pub writable_layer_size: Option<String>,
    /// Ports the container listens on.
    #[serde(rename = "exposedPorts", default)]
    pub exposed_ports: Option<Vec<u16>>,
    /// HTTP probe port.
    #[serde(rename = "probePort", default)]
    pub probe_port: Option<u16>,
    /// HTTP probe path, e.g. "/health". Defaults to "/health" when `probePort` is set.
    #[serde(rename = "probePath", default)]
    pub probe_path: Option<String>,
    /// CPU in millicores, e.g. 2000 means 2000m.
    #[serde(default)]
    pub cpu: Option<u32>,
    /// Memory in MiB, e.g. 2000.
    #[serde(default)]
    pub memory: Option<u32>,
    /// Maximum hotplug vCPU ceiling in millicores, e.g. 8000 means 8 vCPUs.
    #[serde(rename = "maxCpu", alias = "max_cpu", default)]
    #[schema(minimum = 1000)]
    pub max_cpu: Option<u32>,
    /// Maximum hotplug memory ceiling in MiB, e.g. 8192.
    #[serde(rename = "maxMemory", alias = "max_memory", default)]
    #[schema(minimum = 1)]
    pub max_memory: Option<u32>,
    /// Environment variables as "KEY=VALUE" strings.
    #[serde(default)]
    pub env: Option<Vec<String>>,
    /// Allow internet (public) access.
    #[serde(rename = "allowInternetAccess", default)]
    pub allow_internet_access: Option<bool>,
    /// Network mode, e.g. "tap".
    #[serde(rename = "networkType", default)]
    pub network_type: Option<String>,
    /// Limit template distribution to these node IDs or host IPs.
    #[serde(default)]
    pub nodes: Option<Vec<String>>,
    /// Registry username for private source images.
    #[serde(rename = "registryUsername", default)]
    pub registry_username: Option<String>,
    /// Registry password for private source images.
    #[serde(rename = "registryPassword", default)]
    pub registry_password: Option<String>,
    /// Override container ENTRYPOINT.
    #[serde(default)]
    pub command: Option<Vec<String>>,
    /// Override container CMD args.
    #[serde(default)]
    pub args: Option<Vec<String>>,
    /// Commands run inside sandboxes created from this template.
    #[serde(default)]
    pub lifecycle: Option<TemplateLifecycle>,
    /// Container DNS nameservers.
    #[serde(default)]
    pub dns: Option<Vec<String>>,
    /// Extra /etc/hosts entries for sandboxes created from this template.
    /// Each entry is an address plus the names that resolve to it. Cubelet
    /// writes them at start; they are not stored in the rootfs image.
    #[serde(default)]
    pub hosts: Option<Vec<TemplateHost>>,
    /// Allowed outbound targets: IPv4 addresses and CIDRs, domains
    /// (`api.example.com`, `*.example.com`), or a single IPv4 address or
    /// domain limited to one port and protocol (`host:port:tcp`,
    /// `host:port:udp`, `host:icmp`; a CubeSandbox extension). Domain targets
    /// require deny-all (`allowInternetAccess=false` or `0.0.0.0/0` in
    /// `denyOut`).
    #[serde(rename = "allowOut", default)]
    pub allow_out: Option<Vec<String>>,
    /// Denied outbound CIDRs for CubeVS egress policy.
    #[serde(rename = "denyOut", default)]
    pub deny_out: Option<Vec<String>>,
    /// Enable ivshmem when building the template snapshot.
    #[serde(rename = "enableIvshmem", default)]
    pub enable_ivshmem: Option<bool>,
    /// Optional template-level QoS. Every sandbox created from this template
    /// receives the same independent ingress and egress network ceilings.
    #[serde(default)]
    pub qos: Option<QosConfig>,
    /// Whether CubeMaster bakes the CubeEgress root CA into the template rootfs.
    /// Omitted or null defaults to true on CubeMaster.
    #[serde(rename = "with_cube_ca", default)]
    pub with_cube_ca: Option<bool>,
    /// Configure application CA environment defaults when CA baking is enabled.
    /// False keeps CA baking without automatic runtime environment variables.
    #[serde(rename = "with_cube_ca_env", default)]
    pub with_cube_ca_env: Option<bool>,
    /// CoW backend for this template and its sandboxes/snapshots ("xfs" | "jfs" | "cubestor").
    /// Omitted keeps the historical xfs path; normalized/validated by CubeMaster.
    #[serde(rename = "backend", default)]
    pub backend: Option<String>,
    /// Container user for the template build and later sandboxes.
    /// `uid`, `uid:gid`, `username`, or `username:gid`. The group must be numeric.
    /// Omitted keeps the default root user.
    #[serde(default)]
    pub user: Option<String>,
}

#[derive(Debug, Deserialize, ToSchema)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct TemplateLifecycle {
    /// Runs before a newly created sandbox becomes ready. Failure or timeout
    /// aborts creation. All containers in the sandbox share a 10-second hook
    /// execution budget.
    pub post_start: Option<TemplateLifecycleHook>,
    /// Runs during graceful deletion and shares up to 5 seconds with graceful
    /// shutdown. Failures are logged and deletion continues.
    pub pre_stop: Option<TemplateLifecycleHook>,
}

#[derive(Debug, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub struct TemplateLifecycleHook {
    pub exec: TemplateLifecycleExec,
}

#[derive(Debug, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub struct TemplateLifecycleExec {
    /// Executable and arguments. No shell is added implicitly.
    #[schema(min_items = 1)]
    pub command: Vec<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub struct QosConfig {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub network: Option<NetworkQosConfig>,
    #[serde(rename = "blockIo", default, skip_serializing_if = "Option::is_none")]
    pub block_io: Option<BlockIoQosConfig>,
}

#[derive(Debug, Clone, Serialize, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub struct NetworkQosConfig {
    #[schema(minimum = 1)]
    #[serde(
        rename = "bandwidthMbps",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub bandwidth_mbps: Option<u32>,
    #[schema(minimum = 1)]
    #[serde(
        rename = "packetsPerSecond",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub packets_per_second: Option<u32>,
}

#[derive(Debug, Clone, Serialize, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub struct BlockIoQosConfig {
    #[schema(minimum = 1)]
    #[serde(
        rename = "throughputMiBps",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub throughput_mibps: Option<u32>,
    #[schema(minimum = 1)]
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub iops: Option<u32>,
}

/// Body for POST /templates/:id (rebuild).
#[derive(Debug, Deserialize, ToSchema)]
pub struct RebuildTemplateRequest {
    #[serde(flatten)]
    pub extra: serde_json::Map<String, serde_json::Value>,
}

/// Body for PUT /templates/:id/alias (set / modify / clear alias).
///
/// `alias` is `None` / null / empty string ⇒ clear the current alias.
/// A non-empty value is validated by CubeMaster's `validateTemplateAlias`
/// (the single source of truth; CubeAPI does not re-validate).
#[derive(Debug, Deserialize, ToSchema)]
pub struct SetTemplateAliasRequest {
    #[serde(default)]
    pub alias: Option<String>,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct TemplateAliasLookupResponse {
    #[serde(rename = "templateID")]
    pub template_id: String,
    pub public: bool,
}

/// Job envelope returned by create / rebuild.
#[derive(Debug, Serialize, ToSchema)]
pub struct TemplateBuildJob {
    #[serde(rename = "jobID")]
    pub job_id: String,
    #[serde(rename = "templateID")]
    pub template_id: String,
    pub status: String,
    pub phase: String,
    pub progress: i32,
    #[serde(rename = "errorMessage", skip_serializing_if = "String::is_empty")]
    pub error_message: String,
}

/// Response for GET /templates/:id/builds/:bid/status
#[derive(Debug, Serialize, ToSchema)]
pub struct TemplateBuildStatus {
    #[serde(rename = "buildID")]
    pub build_id: String,
    #[serde(rename = "templateID")]
    pub template_id: String,
    pub status: String,
    pub progress: i32,
    pub message: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    #[schema(value_type = Object)]
    pub diagnostics: Option<serde_json::Value>,
}

#[derive(Debug, Serialize, Default, ToSchema)]
pub struct TemplateCompatSummaryView {
    #[serde(rename = "staleTemplates")]
    pub stale_templates: i32,
    #[serde(rename = "staleReplicas")]
    pub stale_replicas: i32,
    #[serde(rename = "affectedNodes")]
    pub affected_nodes: i32,
    #[serde(rename = "missingReplicas")]
    pub missing_replicas: i32,
    #[serde(rename = "unknownReplicas")]
    pub unknown_replicas: i32,
}

#[derive(Debug, Serialize, Default, ToSchema)]
pub struct TemplateNodeCompatView {
    #[serde(rename = "nodeID")]
    pub node_id: String,
    #[serde(rename = "nodeIP", skip_serializing_if = "Option::is_none")]
    pub node_ip: Option<String>,
    #[serde(rename = "compatStatus")]
    pub compat_status: String,
    #[serde(
        rename = "boundGuestImageVersion",
        skip_serializing_if = "Option::is_none"
    )]
    pub bound_guest_image_version: Option<String>,
    #[serde(
        rename = "currentGuestImageVersion",
        skip_serializing_if = "Option::is_none"
    )]
    pub current_guest_image_version: Option<String>,
    #[serde(rename = "boundAgentVersion", skip_serializing_if = "Option::is_none")]
    pub bound_agent_version: Option<String>,
    #[serde(
        rename = "currentAgentVersion",
        skip_serializing_if = "Option::is_none"
    )]
    pub current_agent_version: Option<String>,
    #[serde(rename = "boundKernelVersion", skip_serializing_if = "Option::is_none")]
    pub bound_kernel_version: Option<String>,
    #[serde(
        rename = "currentKernelVersion",
        skip_serializing_if = "Option::is_none"
    )]
    pub current_kernel_version: Option<String>,
}

#[derive(Debug, Serialize, Default, ToSchema)]
pub struct TemplateCompatRowView {
    #[serde(rename = "templateID")]
    pub template_id: String,
    #[serde(rename = "instanceType", skip_serializing_if = "Option::is_none")]
    pub instance_type: Option<String>,
    pub overall: String,
    pub nodes: Vec<TemplateNodeCompatView>,
}

#[derive(Debug, Serialize, Default, ToSchema)]
pub struct TemplateCompatMatrixView {
    pub summary: TemplateCompatSummaryView,
    pub templates: Vec<TemplateCompatRowView>,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct TemplateCompatAdoptResponseView {
    pub updated: i32,
}

// ─── Cluster & Nodes ───────────────────────────────────────────────────────

#[derive(Debug, Serialize, Default, ToSchema)]
pub struct ClusterOverview {
    #[serde(rename = "nodeCount")]
    pub node_count: usize,
    #[serde(rename = "healthyNodes")]
    pub healthy_nodes: usize,
    /// Total CPU across the cluster, expressed in millicpu.
    #[serde(rename = "totalCpuMilli")]
    pub total_cpu_milli: i64,
    /// Currently-allocatable CPU in millicpu.
    #[serde(rename = "allocatableCpuMilli")]
    pub allocatable_cpu_milli: i64,
    /// Total memory in MiB.
    #[serde(rename = "totalMemoryMB")]
    pub total_memory_mb: i64,
    /// Currently-allocatable memory in MiB.
    #[serde(rename = "allocatableMemoryMB")]
    pub allocatable_memory_mb: i64,
    /// Sum of every node's maximum MVM slots.
    #[serde(rename = "maxMvmSlots")]
    pub max_mvm_slots: i64,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct NodeResourcesView {
    /// CPU capacity or availability expressed in millicpu.
    #[serde(rename = "cpuMilli")]
    pub cpu_milli: i64,
    #[serde(rename = "memoryMB")]
    /// Memory in MiB. The MB suffix is retained for API compatibility.
    pub memory_mb: i64,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct NodeConditionView {
    #[serde(rename = "type")]
    pub kind: String,
    pub status: String,
    #[serde(rename = "lastHeartbeatTime", skip_serializing_if = "Option::is_none")]
    pub last_heartbeat_time: Option<DateTime<Utc>>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub reason: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub message: String,
}

#[derive(Debug, Serialize, ToSchema)]
pub struct NodeView {
    #[serde(rename = "nodeID")]
    pub node_id: String,
    #[serde(rename = "hostIP")]
    pub host_ip: String,
    #[serde(rename = "instanceType", skip_serializing_if = "String::is_empty")]
    pub instance_type: String,
    pub healthy: bool,
    pub capacity: NodeResourcesView,
    pub allocatable: NodeResourcesView,
    /// Percentage (0-100) of CPU currently in use.
    #[serde(rename = "cpuSaturation")]
    pub cpu_saturation: f32,
    /// Percentage (0-100) of memory currently in use.
    #[serde(rename = "memorySaturation")]
    pub memory_saturation: f32,
    #[serde(rename = "maxMvmSlots")]
    pub max_mvm_slots: i64,
    /// CPU quota in millicores assigned to this node.
    #[serde(rename = "quotaCpu")]
    pub quota_cpu: i64,
    /// Memory quota in MiB assigned to this node.
    #[serde(rename = "quotaMemMB")]
    pub quota_mem_mb: i64,
    /// Max concurrent sandbox-create operations on this node.
    #[serde(rename = "createConcurrentNum")]
    pub create_concurrent_num: i64,
    #[serde(rename = "heartbeatTime", skip_serializing_if = "Option::is_none")]
    pub heartbeat_time: Option<DateTime<Utc>>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub conditions: Vec<NodeConditionView>,
    #[serde(rename = "localTemplates", skip_serializing_if = "Vec::is_empty")]
    pub local_templates: Vec<String>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub versions: Vec<ComponentVersionView>,
}

/// One component's version on a node.
#[derive(Debug, Serialize, ToSchema, Clone, Default)]
pub struct ComponentVersionView {
    pub component: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub version: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub commit: String,
    #[serde(rename = "buildTime", skip_serializing_if = "String::is_empty")]
    pub build_time: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub source: String,
}

/// Control-plane reference version (the cluster's target version).
#[derive(Debug, Serialize, ToSchema, Clone, Default)]
pub struct ControlPlaneVersionView {
    pub version: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub commit: String,
    #[serde(rename = "buildTime", skip_serializing_if = "String::is_empty")]
    pub build_time: String,
}

/// A group of nodes that report the same version of a component.
#[derive(Debug, Serialize, ToSchema, Clone, Default)]
pub struct ComponentVersionGroupView {
    pub version: String,
    pub nodes: Vec<String>,
}

/// Per-component aggregation across all nodes.
#[derive(Debug, Serialize, ToSchema, Clone, Default)]
pub struct ComponentMatrixRowView {
    pub component: String,
    #[serde(rename = "declaredVersion", skip_serializing_if = "String::is_empty")]
    pub declared_version: String,
    #[serde(rename = "declaredVersions", skip_serializing_if = "Vec::is_empty")]
    pub declared_versions: Vec<String>,
    pub consistent: bool,
    pub versions: Vec<ComponentVersionGroupView>,
}

/// A single component version on a single node, with release declaration membership.
#[derive(Debug, Serialize, ToSchema, Clone, Default)]
pub struct NodeComponentEntryView {
    pub component: String,
    pub version: String,
    pub declared: bool,
}

/// Per-node view of the version matrix.
#[derive(Debug, Serialize, ToSchema, Clone, Default)]
pub struct NodeVersionRowView {
    #[serde(rename = "nodeID")]
    pub node_id: String,
    pub healthy: bool,
    pub components: Vec<NodeComponentEntryView>,
}

/// Full node x component version matrix.
#[derive(Debug, Serialize, ToSchema, Clone, Default)]
pub struct VersionMatrixView {
    #[serde(rename = "controlPlane")]
    pub control_plane: ControlPlaneVersionView,
    pub components: Vec<ComponentMatrixRowView>,
    pub nodes: Vec<NodeVersionRowView>,
}

// ─── Volume API models ──────────────────────────────────────────────────────

/// Maximum length of a customer-supplied volume `name` (matches `t_cube_volume.name`).
pub const MAX_VOLUME_NAME_LEN: usize = 128;

/// Maximum UTF-8 byte length of volume plugin private data (matches CubeMaster).
pub const MAX_VOLUME_PRIVATE_DATA_LEN: usize = 1024;

/// Request body for POST /volumes.
///
/// `name` must match `^[a-zA-Z0-9_-]+$` and be at most [`MAX_VOLUME_NAME_LEN`] characters
/// (validated in the handler).
/// `driver` selects the Controller Hook Plugin in CubeMaster; omit to use the
/// default plugin configured in CubeMaster.
#[derive(Debug, Serialize, Deserialize, ToSchema, Clone)]
pub struct NewVolume {
    /// Human-readable name for the volume. Optional;
    /// if omitted a UUIDv4 is generated and used as both name and volume_id.
    #[serde(default)]
    pub name: String,
    /// Plugin/driver to use, e.g. "nfs", "cos", "host-mount".
    /// Omit to use CubeMaster's default plugin.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub driver: Option<String>,
}

/// Request body for POST /v2/volumes, extending the legacy creation request
/// with opaque plugin input. Existing /volumes callers keep using NewVolume.
#[derive(Debug, Serialize, Deserialize, ToSchema, Clone)]
pub struct NewVolumeV2 {
    #[serde(flatten)]
    pub base: NewVolume,
    /// Opaque input forwarded unchanged to the volume plugin's Create hook.
    /// Valid UTF-8, at most 1024 bytes, with no NUL or characters outside the
    /// Basic Multilingual Plane. Use credential references, never plaintext
    /// credentials. This field is not included in volume responses.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub private_data: Option<String>,
}

impl NewVolume {
    /// Returns true iff `name` matches `^[a-zA-Z0-9_-]+$` and is within length limit.
    pub fn name_is_valid(&self) -> bool {
        !self.name.is_empty()
            && self.name.len() <= MAX_VOLUME_NAME_LEN
            && self
                .name
                .chars()
                .all(|c| c.is_ascii_alphanumeric() || c == '_' || c == '-')
    }
}

/// Volume descriptor returned in list responses (no token).
#[derive(Debug, Serialize, Deserialize, ToSchema, Clone)]
pub struct Volume {
    #[serde(rename = "volumeID")]
    pub volume_id: String,
    pub name: String,
}

/// Volume descriptor with auth token — returned on create.
/// E2B SDK requires `token` to always be present (non-optional); use empty
/// string when the plugin does not return a token.
#[derive(Debug, Serialize, Deserialize, ToSchema, Clone)]
pub struct VolumeAndToken {
    #[serde(rename = "volumeID")]
    pub volume_id: String,
    pub name: String,
    /// Auth token returned by the volume plugin. Empty string when not applicable.
    #[serde(default)]
    pub token: String,
}

/// Single-volume GET response, including admission state when supplied by CubeMaster.
#[derive(Debug, Serialize, ToSchema)]
pub struct VolumeDetails {
    #[serde(rename = "volumeID")]
    pub volume_id: String,
    pub name: String,
    pub token: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub in_flight_creates: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub deleting: Option<bool>,
}

/// Request body of POST /volumes/{volumeID}/content-url.
#[derive(Debug, Serialize, Deserialize, ToSchema)]
pub struct VolumeContentRequest {
    /// `read`, `stat` or `list`.
    pub op: String,
    /// Path inside the volume; `/` is the volume root.
    pub path: String,
    /// List every key under the path instead of one level.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub recursive: bool,
    /// Continuation token from the previous ListObjectsV2 page.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub continuation: Option<String>,
}

/// Presigned object-store URLs for one volume path. The client sends them to
/// the object store itself; volume bytes never pass through Cube.
#[derive(Debug, Serialize, Deserialize, ToSchema)]
pub struct VolumeContentUrls {
    /// `file` (GET for read, HEAD for stat), `dir` (HEAD on the directory
    /// marker) and `list` (ListObjectsV2), depending on `op`.
    pub urls: HashMap<String, String>,
    /// Key prefix a `list` URL lists under.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub prefix: String,
    /// Unix seconds after which the URLs are rejected.
    #[serde(rename = "expiresAt", alias = "expires_at")]
    pub expires_at: i64,
}

/// Exposed-port endpoint returned by GET /sandboxes/{sandboxID}/exposed-ports/{containerPort}.
///
/// `mode` selects the address family of `endpoint`: "host_port" (endpoint is
/// hostIP:hostPort, usable from any caller) or "tap_ip" (endpoint is
/// sandboxIP:containerPort, only meaningful for callers on the sandbox's own
/// node).
#[derive(Debug, Serialize, Deserialize, ToSchema)]
pub struct ExposedPortEndpoint {
    #[serde(rename = "sandboxID")]
    pub sandbox_id: String,
    #[serde(rename = "containerPort")]
    pub container_port: i32,
    pub mode: String,
    pub endpoint: String,
    #[serde(rename = "hostIP", skip_serializing_if = "Option::is_none")]
    pub host_ip: Option<String>,
    #[serde(rename = "hostPort", skip_serializing_if = "Option::is_none")]
    pub host_port: Option<i32>,
    #[serde(rename = "sandboxIP", skip_serializing_if = "Option::is_none")]
    pub sandbox_ip: Option<String>,
}

/// Live per-replica snapshot storage inspection. Unknown sizes serialize as null.
#[derive(Debug, Serialize, Deserialize, ToSchema)]
pub struct TemplateReplicaStorage {
    #[serde(rename = "templateID")]
    pub template_id: String,
    pub replicas: Vec<ReplicaStorage>,
}

#[derive(Debug, Serialize, Deserialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct ReplicaStorage {
    #[serde(rename = "nodeID")]
    pub node_id: String,
    #[serde(rename = "nodeIP")]
    pub node_ip: String,
    pub status: String,
    pub backend: String,
    #[schema(required = true)]
    pub storage: Option<ReplicaStorageSizes>,
    /// referenced includes shared CoW extents; unsupported means no allocation metric.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub allocation_semantics: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub collected_at: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub warnings: Vec<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error: Option<ReplicaStorageError>,
}

#[derive(Debug, Serialize, Deserialize, ToSchema)]
#[serde(rename_all = "camelCase")]
pub struct ReplicaStorageSizes {
    /// Provisioned rootfs bytes recorded in the local catalog, not disk usage.
    #[schema(required = true)]
    pub rootfs_logical_size_bytes: Option<u64>,
    /// Referenced allocated bytes, including shared CoW extents. Not exclusive usage.
    #[schema(required = true)]
    pub rootfs_allocated_size_bytes: Option<u64>,
    #[schema(required = true)]
    pub memory_allocated_size_bytes: Option<u64>,
    #[schema(required = true)]
    pub metadata_allocated_size_bytes: Option<u64>,
    /// Sum only when every component is known; not additive across replicas/templates.
    #[schema(required = true)]
    pub total_allocated_size_bytes: Option<u64>,
}

#[derive(Debug, Serialize, Deserialize, ToSchema)]
pub struct ReplicaStorageError {
    pub code: String,
    pub message: String,
}
