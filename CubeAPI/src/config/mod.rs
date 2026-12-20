// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use serde::Deserialize;

pub const DEFAULT_METRICS_BIND: &str = "127.0.0.1:13000";

#[derive(Debug, Deserialize, Clone)]
pub struct ServerConfig {
    /// Bind address, e.g. "0.0.0.0:3000". Env var: CUBE_API_BIND (default "0.0.0.0:3000")
    #[serde(default = "default_bind")]
    pub bind: String,

    /// Prometheus metrics bind address. Env var: CUBE_API_METRICS_BIND (default "127.0.0.1:13000"; empty or "off" disables)
    #[serde(default = "default_metrics_bind")]
    pub metrics_bind: String,

    /// True when metrics_bind was explicitly configured rather than defaulted.
    #[serde(skip)]
    pub metrics_bind_explicit: bool,

    /// Log level: trace | debug | info | warn | error
    #[serde(default = "default_log_level")]
    pub log_level: String,

    /// Tokio worker thread count (0 = number of CPU cores)
    #[serde(default = "default_worker_threads")]
    pub worker_threads: usize,

    /// Shared rate limit: max requests per second per authenticated credential for requests
    /// without a dedicated class quota. Once `rate_limit_read_per_sec` and
    /// `rate_limit_write_per_sec` are both configured, this value only
    /// applies to unclassified methods (anything outside GET/HEAD and
    /// POST/PUT/PATCH/DELETE) and no longer acts as a total ceiling — a
    /// key's effective read+write budget is then
    /// `rate_limit_read_per_sec + rate_limit_write_per_sec`.
    #[serde(default = "default_rate_limit")]
    pub rate_limit_per_sec: u32,

    /// Optional rate limit for read requests (GET/HEAD): max requests per
    /// second per authenticated credential. Env var: RATE_LIMIT_READ_PER_SEC.
    /// When unset, read requests use `rate_limit_per_sec`.
    #[serde(default)]
    pub rate_limit_read_per_sec: Option<u32>,

    /// Optional rate limit for write requests (POST/PUT/PATCH/DELETE): max
    /// requests per second per authenticated credential. Env var: RATE_LIMIT_WRITE_PER_SEC.
    /// When unset, write requests use `rate_limit_per_sec`.
    #[serde(default)]
    pub rate_limit_write_per_sec: Option<u32>,

    /// CubeMaster base URL, e.g. "http://10.0.0.1:8080". Env var: CUBE_MASTER_ADDR (default "http://127.0.0.1:8089")
    #[serde(default = "default_cubemaster_url")]
    pub cubemaster_url: String,

    /// Default instance_type sent to CubeMaster ("cubebox")
    #[serde(default = "default_instance_type")]
    pub instance_type: String,

    /// Domain returned in sandbox API responses (`domain` JSON field). Env: CUBE_API_SANDBOX_DOMAIN (default "cube.app")
    #[serde(default = "default_sandbox_domain")]
    pub sandbox_domain: String,

    /// Directory for rolling log files (default: <binary_dir>/log)
    #[serde(default = "default_log_dir")]
    pub log_dir: String,

    /// File log prefix, e.g. "cube-api" → "cube-api-2026-03-16.log"
    #[serde(default = "default_log_prefix")]
    pub log_prefix: String,

    /// Write structured business events to stdout instead of rolling files.
    /// Env var: CUBE_API_LOG_CONSOLE. Helm sets it to "true" so CRI captures the stream.
    #[serde(skip)]
    pub log_console: bool,

    /// Auth callback URL for HTTP authentication.
    ///
    /// When set, every request (except /health) must carry either:
    ///   - `Authorization: Bearer <token>`, or
    ///   - `X-API-Key: <key>`
    ///
    /// The middleware will POST to this URL with the credential headers plus:
    ///   - `X-Request-Path: <original request path>`
    ///   - `X-Request-Method: <HTTP method>` (e.g. GET, POST, DELETE, PATCH)
    ///
    /// An HTTP 200 response grants access; any other status code returns 401 to the client.
    ///
    /// When unset (default), all requests are allowed through without authentication.
    ///
    /// CLI flag: --auth-callback-url  |  Env var: AUTH_CALLBACK_URL
    #[serde(default)]
    pub auth_callback_url: Option<String>,

    /// Built-in simple API key for lightweight authentication.
    ///
    /// When `auth_callback_url` is unset and this field is set, every request
    /// (except /health) must carry either:
    ///   - `Authorization: Bearer <token>`, or
    ///   - `X-API-Key: <key>`
    ///
    /// The extracted credential is compared as a string against this value.
    /// A match grants access; a mismatch or missing credential returns 401.
    ///
    /// This is mutually exclusive with `auth_callback_url`: when both are set,
    /// `auth_callback_url` (callback mode) takes priority.
    ///
    /// Env var: CUBE_API_KEY
    #[serde(default)]
    pub cube_api_key: Option<String>,

    /// Whether GET /sandboxes/{id}/exposed-ports/{port} may return a node's
    /// hostIP:hostPort endpoint. Off by default: the endpoint lets a caller
    /// dial the sandbox directly, past CubeProxy's routing and traffic-token
    /// checks. Turning it off only hides the address; the host port itself
    /// stays reachable at the node, so this is not a security boundary.
    ///
    /// Env var: CUBE_API_ALLOW_GET_HOST_PORT (true/1/yes/on; default false)
    #[serde(default = "default_allow_get_host_port")]
    pub allow_get_host_port: bool,
}

fn default_bind() -> String {
    std::env::var("CUBE_API_BIND").unwrap_or_else(|_| "0.0.0.0:3000".to_string())
}
fn default_metrics_bind() -> String {
    resolve_metrics_bind(std::env::var("CUBE_API_METRICS_BIND").ok().as_deref())
}

fn resolve_metrics_bind(value: Option<&str>) -> String {
    value.unwrap_or(DEFAULT_METRICS_BIND).to_string()
}
fn default_log_level() -> String {
    "info".to_string()
}
fn default_worker_threads() -> usize {
    16
}
fn default_rate_limit() -> u32 {
    100
}
fn default_cubemaster_url() -> String {
    std::env::var("CUBE_MASTER_ADDR").unwrap_or_else(|_| "http://127.0.0.1:8089".to_string())
}
fn default_instance_type() -> String {
    "cubebox".to_string()
}
fn default_sandbox_domain() -> String {
    std::env::var("CUBE_API_SANDBOX_DOMAIN").unwrap_or_else(|_| "cube.app".to_string())
}
fn default_log_dir() -> String {
    std::env::current_exe()
        .ok()
        .and_then(|p| p.parent().map(|d| d.join("log")))
        .map(|p| p.display().to_string())
        .unwrap_or_else(|| "./log".to_string())
}
fn default_log_prefix() -> String {
    "cube-api".to_string()
}
fn default_allow_get_host_port() -> bool {
    std::env::var("CUBE_API_ALLOW_GET_HOST_PORT")
        .map(|v| parse_bool_flag(&v))
        .unwrap_or(false)
}

/// Parses an opt-in flag. Anything but an explicit yes is false, so a typo
/// keeps the feature off.
fn parse_bool_flag(value: &str) -> bool {
    matches!(
        value.trim().to_ascii_lowercase().as_str(),
        "1" | "true" | "yes" | "on"
    )
}

/// The raw `CUBE_API_ALLOW_GET_HOST_PORT` value when it is set but is neither
/// a recognized yes nor no, so startup can warn that it was read as false.
pub fn unrecognized_allow_get_host_port() -> Option<String> {
    std::env::var("CUBE_API_ALLOW_GET_HOST_PORT")
        .ok()
        .filter(|v| is_unrecognized_bool_flag(v))
}

fn is_unrecognized_bool_flag(value: &str) -> bool {
    let v = value.trim().to_ascii_lowercase();
    !v.is_empty()
        && !matches!(
            v.as_str(),
            "1" | "true" | "yes" | "on" | "0" | "false" | "no" | "off"
        )
}

fn parse_log_console(value: Option<&str>) -> bool {
    value.map(parse_bool_flag).unwrap_or(false)
}

fn log_console_from_env() -> bool {
    let raw = std::env::var("CUBE_API_LOG_CONSOLE").ok();
    if let Some(value) = raw
        .as_deref()
        .filter(|value| is_unrecognized_bool_flag(value))
    {
        eprintln!(
            "cube-api: CUBE_API_LOG_CONSOLE={value:?} is not a recognized boolean; treating it as false"
        );
    }
    parse_log_console(raw.as_deref())
}

impl ServerConfig {
    fn from_config_source(source: config::Environment) -> anyhow::Result<Self> {
        let cfg = config::Config::builder()
            .add_source(source)
            .build()?
            .try_deserialize()?;
        Ok(cfg)
    }

    pub fn from_env() -> anyhow::Result<Self> {
        let _ = dotenvy::dotenv();
        let mut cfg = Self::from_config_source(
            config::Environment::default()
                .ignore_empty(true)
                .separator("__"),
        )?;
        cfg.metrics_bind_explicit = std::env::var_os("CUBE_API_METRICS_BIND").is_some()
            || cfg.metrics_bind.trim() != DEFAULT_METRICS_BIND;
        // Read only the explicit, namespaced switch. LOG_CONSOLE must not
        // shadow it through serde's generic environment binding.
        cfg.log_console = log_console_from_env();
        Ok(cfg)
    }
}

impl Default for ServerConfig {
    fn default() -> Self {
        Self {
            bind: default_bind(),
            metrics_bind: default_metrics_bind(),
            metrics_bind_explicit: false,
            log_level: default_log_level(),
            worker_threads: default_worker_threads(),
            rate_limit_per_sec: default_rate_limit(),
            rate_limit_read_per_sec: None,
            rate_limit_write_per_sec: None,
            cubemaster_url: default_cubemaster_url(),
            instance_type: default_instance_type(),
            sandbox_domain: default_sandbox_domain(),
            log_dir: default_log_dir(),
            log_prefix: default_log_prefix(),
            log_console: false,
            auth_callback_url: None,
            cube_api_key: std::env::var("CUBE_API_KEY").ok().filter(|s| !s.is_empty()),
            allow_get_host_port: default_allow_get_host_port(),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::{is_unrecognized_bool_flag, parse_bool_flag, parse_log_console, ServerConfig};
    use std::collections::HashMap;

    #[test]
    fn parse_bool_flag_accepts_only_explicit_yes() {
        for yes in ["1", "true", "TRUE", " yes ", "On"] {
            assert!(parse_bool_flag(yes), "{yes:?} should enable");
        }
        for no in ["", "0", "false", "no", "off", "ture", "enabled"] {
            assert!(!parse_bool_flag(no), "{no:?} should keep it disabled");
        }
    }

    #[test]
    fn unrecognized_bool_flag_flags_only_typos() {
        for known in [
            "", " ", "1", "TRUE", " yes ", "On", "0", "false", "No", "OFF",
        ] {
            assert!(!is_unrecognized_bool_flag(known), "{known:?} is recognized");
        }
        for typo in ["ture", "enabled", "2", "y"] {
            assert!(
                is_unrecognized_bool_flag(typo),
                "{typo:?} should be flagged"
            );
        }
    }

    #[test]
    fn parse_log_console_requires_only_explicit_yes() {
        assert!(!parse_log_console(None));
        for yes in ["1", "true", "TRUE", " yes ", "On"] {
            assert!(parse_log_console(Some(yes)), "{yes:?} should enable");
        }
        for no in ["", "0", "false", "no", "off", "ture", "enabled"] {
            assert!(
                !parse_log_console(Some(no)),
                "{no:?} should keep it disabled"
            );
        }
    }

    #[test]
    fn empty_metrics_bind_stays_disabled() {
        // ignore_empty(true) makes serde call default_metrics_bind() for an
        // empty CUBE_API_METRICS_BIND. That fallback must preserve the
        // explicit empty value instead of restoring the default listener.
        assert_eq!(
            super::resolve_metrics_bind(None),
            super::DEFAULT_METRICS_BIND
        );
        assert_eq!(super::resolve_metrics_bind(Some("")), "");
        assert_eq!(super::resolve_metrics_bind(Some("off")), "off");
    }

    #[test]
    fn empty_optional_values_default_and_unprefixed_log_console_is_ignored() {
        let env: HashMap<String, String> = [
            ("RATE_LIMIT_READ_PER_SEC", ""),
            ("RATE_LIMIT_WRITE_PER_SEC", ""),
            ("WORKER_THREADS", ""),
            ("LOG_CONSOLE", "true"),
            ("CUBE_API_LOG_CONSOLE", "true"),
        ]
        .into_iter()
        .map(|(key, value)| (key.to_string(), value.to_string()))
        .collect();
        let source = config::Environment::default()
            .ignore_empty(true)
            .separator("__")
            .source(Some(env));

        let cfg = ServerConfig::from_config_source(source).unwrap();

        assert_eq!(cfg.rate_limit_read_per_sec, None);
        assert_eq!(cfg.rate_limit_write_per_sec, None);
        assert_eq!(cfg.worker_threads, 16);
        // Neither serde name is accepted here; from_env() applies only
        // CUBE_API_LOG_CONSOLE explicitly after deserialization.
        assert!(!cfg.log_console);
    }
}
