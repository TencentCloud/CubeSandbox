// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

use axum::{
    extract::{MatchedPath, Request},
    http::{header, StatusCode},
    middleware::Next,
    response::{IntoResponse, Response},
    routing::get,
    Router,
};
use dashmap::DashMap;
use std::fmt::Write as _;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::OnceLock;
use std::time::{Instant, SystemTime, UNIX_EPOCH};

const HIST_BUCKETS: [f64; 13] = [
    0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0, 10.0, 30.0, 60.0,
];

struct Histogram {
    buckets: [AtomicU64; 14], // 13 finite bounds + +Inf
    sum_micros: AtomicU64,
    count: AtomicU64,
}

impl Histogram {
    fn new() -> Self {
        Self {
            buckets: std::array::from_fn(|_| AtomicU64::new(0)),
            sum_micros: AtomicU64::new(0),
            count: AtomicU64::new(0),
        }
    }

    fn observe(&self, secs: f64) {
        for (i, &bound) in HIST_BUCKETS.iter().enumerate() {
            if secs <= bound {
                self.buckets[i].fetch_add(1, Ordering::Relaxed);
            }
        }
        self.buckets[HIST_BUCKETS.len()].fetch_add(1, Ordering::Relaxed);
        let micros = (secs.max(0.0) * 1_000_000.0) as u64;
        self.sum_micros.fetch_add(micros, Ordering::Relaxed);
        self.count.fetch_add(1, Ordering::Relaxed);
    }
}

struct Registry {
    start_time_secs: f64,
    requests: DashMap<(String, String, u16), AtomicU64>,
    durations: DashMap<(String, String), Histogram>,
    auth_failures: DashMap<&'static str, AtomicU64>,
    upstream_errors: DashMap<&'static str, AtomicU64>,
}

pub fn init() {
    let _ = registry();
}

fn registry() -> &'static Registry {
    static REG: OnceLock<Registry> = OnceLock::new();
    REG.get_or_init(|| Registry {
        start_time_secs: SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_secs_f64())
            .unwrap_or(0.0),
        requests: DashMap::new(),
        durations: DashMap::new(),
        auth_failures: DashMap::new(),
        upstream_errors: DashMap::new(),
    })
}

fn record_http_request(method: String, route: String, status: u16, elapsed_secs: f64) {
    let reg = registry();
    let req_key = (method.clone(), route.clone(), status);
    if let Some(c) = reg.requests.get(&req_key) {
        c.fetch_add(1, Ordering::Relaxed);
    } else {
        reg.requests
            .entry(req_key)
            .or_insert_with(|| AtomicU64::new(0))
            .fetch_add(1, Ordering::Relaxed);
    }
    let dur_key = (method, route);
    if let Some(h) = reg.durations.get(&dur_key) {
        h.observe(elapsed_secs);
    } else {
        reg.durations
            .entry(dur_key)
            .or_insert_with(Histogram::new)
            .observe(elapsed_secs);
    }
}

pub fn inc_auth_failure(reason: &'static str) {
    let m = &registry().auth_failures;
    if let Some(c) = m.get(reason) {
        c.fetch_add(1, Ordering::Relaxed);
    } else {
        m.entry(reason)
            .or_insert_with(|| AtomicU64::new(0))
            .fetch_add(1, Ordering::Relaxed);
    }
}

pub fn inc_upstream_error(kind: &'static str) {
    let m = &registry().upstream_errors;
    if let Some(c) = m.get(kind) {
        c.fetch_add(1, Ordering::Relaxed);
    } else {
        m.entry(kind)
            .or_insert_with(|| AtomicU64::new(0))
            .fetch_add(1, Ordering::Relaxed);
    }
}

fn normalize_method(method: &str) -> &'static str {
    match method {
        "GET" => "GET",
        "HEAD" => "HEAD",
        "POST" => "POST",
        "PUT" => "PUT",
        "PATCH" => "PATCH",
        "DELETE" => "DELETE",
        "OPTIONS" => "OPTIONS",
        "CONNECT" => "CONNECT",
        "TRACE" => "TRACE",
        _ => "other",
    }
}

pub async fn bind_metrics_listener(
    bind: &str,
    explicit: bool,
) -> std::io::Result<Option<tokio::net::TcpListener>> {
    let addr = bind.trim();
    if addr.is_empty() || addr.eq_ignore_ascii_case("off") {
        return Ok(None);
    }
    match tokio::net::TcpListener::bind(addr).await {
        Ok(listener) => Ok(Some(listener)),
        Err(err) if !explicit => {
            tracing::warn!(error = %err, bind = %addr, "cube-api default metrics bind skipped");
            Ok(None)
        }
        Err(err) => Err(err),
    }
}

pub async fn http_metrics_layer(request: Request, next: Next) -> Response {
    let method = normalize_method(request.method().as_str()).to_string();
    let route = request
        .extensions()
        .get::<MatchedPath>()
        .map(|p| p.as_str().to_string())
        .unwrap_or_else(|| "unmatched".to_string());
    let start = Instant::now();
    let response = next.run(request).await;
    record_http_request(
        method,
        route,
        response.status().as_u16(),
        start.elapsed().as_secs_f64(),
    );
    response
}

pub fn metrics_router() -> Router {
    Router::new().route("/metrics", get(metrics_handler))
}

async fn metrics_handler() -> impl IntoResponse {
    (
        StatusCode::OK,
        [(
            header::CONTENT_TYPE,
            "text/plain; version=0.0.4; charset=utf-8",
        )],
        render(),
    )
}

fn esc(s: &str) -> String {
    s.replace('\\', "\\\\")
        .replace('"', "\\\"")
        .replace('\n', "\\n")
}

pub fn render() -> String {
    let reg = registry();
    let mut out = String::with_capacity(4096);

    out.push_str("# HELP cube_api_http_requests_total Total HTTP requests served by CubeAPI.\n");
    out.push_str("# TYPE cube_api_http_requests_total counter\n");
    let mut reqs: Vec<_> = reg
        .requests
        .iter()
        .map(|e| (e.key().clone(), e.value().load(Ordering::Relaxed)))
        .collect();
    reqs.sort_by(|a, b| a.0.cmp(&b.0));
    for ((method, route, status), count) in reqs {
        let _ = writeln!(
            out,
            "cube_api_http_requests_total{{method=\"{}\",route=\"{}\",status=\"{}\"}} {}",
            esc(&method),
            esc(&route),
            status,
            count
        );
    }

    out.push_str(
        "# HELP cube_api_http_request_duration_seconds HTTP request duration in seconds.\n",
    );
    out.push_str("# TYPE cube_api_http_request_duration_seconds histogram\n");
    let mut durs: Vec<_> = reg.durations.iter().map(|e| e.key().clone()).collect();
    durs.sort();
    for key in durs {
        if let Some(h) = reg.durations.get(&key) {
            let m = esc(&key.0);
            let r = esc(&key.1);
            for (i, &bound) in HIST_BUCKETS.iter().enumerate() {
                let _ = writeln!(
                    out,
                    "cube_api_http_request_duration_seconds_bucket{{method=\"{}\",route=\"{}\",le=\"{}\"}} {}",
                    m, r, bound, h.buckets[i].load(Ordering::Relaxed)
                );
            }
            let _ = writeln!(
                out,
                "cube_api_http_request_duration_seconds_bucket{{method=\"{}\",route=\"{}\",le=\"+Inf\"}} {}",
                m, r, h.buckets[HIST_BUCKETS.len()].load(Ordering::Relaxed)
            );
            let _ = writeln!(
                out,
                "cube_api_http_request_duration_seconds_sum{{method=\"{}\",route=\"{}\"}} {:.6}",
                m,
                r,
                h.sum_micros.load(Ordering::Relaxed) as f64 / 1_000_000.0
            );
            let _ = writeln!(
                out,
                "cube_api_http_request_duration_seconds_count{{method=\"{}\",route=\"{}\"}} {}",
                m,
                r,
                h.count.load(Ordering::Relaxed)
            );
        }
    }

    out.push_str("# HELP cube_api_auth_failures_total Total authentication failures.\n");
    out.push_str("# TYPE cube_api_auth_failures_total counter\n");
    let mut auths: Vec<_> = reg
        .auth_failures
        .iter()
        .map(|e| (*e.key(), e.value().load(Ordering::Relaxed)))
        .collect();
    auths.sort_by_key(|(k, _)| *k);
    for (reason, count) in auths {
        let _ = writeln!(
            out,
            "cube_api_auth_failures_total{{reason=\"{}\"}} {}",
            reason, count
        );
    }

    out.push_str("# HELP cube_api_upstream_errors_total Total CubeMaster upstream errors.\n");
    out.push_str("# TYPE cube_api_upstream_errors_total counter\n");
    let mut ups: Vec<_> = reg
        .upstream_errors
        .iter()
        .map(|e| (*e.key(), e.value().load(Ordering::Relaxed)))
        .collect();
    ups.sort_by_key(|(k, _)| *k);
    for (kind, count) in ups {
        let _ = writeln!(
            out,
            "cube_api_upstream_errors_total{{kind=\"{}\"}} {}",
            kind, count
        );
    }

    render_process_metrics(&mut out, reg.start_time_secs);
    out
}

fn render_process_metrics(out: &mut String, start_time_secs: f64) {
    let _ = writeln!(
        out,
        "# TYPE process_start_time_seconds gauge\nprocess_start_time_seconds {:.3}",
        start_time_secs
    );
    #[cfg(target_os = "linux")]
    {
        if let Ok(stat) = std::fs::read_to_string("/proc/self/stat") {
            if let Some(after_comm) = stat.rsplit_once(')').map(|(_, rest)| rest) {
                let fields: Vec<&str> = after_comm.split_whitespace().collect();
                // fields[11]=utime, fields[12]=stime in Linux USER_HZ (100 ticks/sec)
                if fields.len() > 12 {
                    let utime: u64 = fields[11].parse().unwrap_or(0);
                    let stime: u64 = fields[12].parse().unwrap_or(0);
                    let _ = writeln!(
                        out,
                        "# TYPE process_cpu_seconds_total counter\nprocess_cpu_seconds_total {:.6}",
                        (utime + stime) as f64 / 100.0
                    );
                }
            }
        }
        if let Ok(status) = std::fs::read_to_string("/proc/self/status") {
            if let Some(kb) = status
                .lines()
                .find_map(|l| l.strip_prefix("VmRSS:"))
                .and_then(|v| v.split_whitespace().next())
                .and_then(|v| v.parse::<u64>().ok())
            {
                let _ = writeln!(
                    out,
                    "# TYPE process_resident_memory_bytes gauge\nprocess_resident_memory_bytes {}",
                    kb.saturating_mul(1024)
                );
            }
        }
        if let Ok(entries) = std::fs::read_dir("/proc/self/fd") {
            let open_fds = entries.count();
            let _ = writeln!(
                out,
                "# TYPE process_open_fds gauge\nprocess_open_fds {}",
                open_fds
            );
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum_test::TestServer;

    #[tokio::test]
    async fn metrics_endpoint_exposes_recorded_and_process_series() {
        let mut config = crate::config::ServerConfig::default();
        config.cubemaster_url = "http://127.0.0.1:9".to_string();
        let state = crate::state::AppState::new(
            config,
            crate::logging::arc(crate::logging::noop::NoopLogger),
        )
        .await;
        let app = TestServer::new(crate::routes::build_router(state)).unwrap();
        app.get("/health").await.assert_status_ok();
        let _ = app.get("/sandboxes/sb-metrics-test").await;

        inc_auth_failure("invalid");

        let server = TestServer::new(metrics_router()).unwrap();
        let resp = server.get("/metrics").await;
        resp.assert_status_ok();
        let body = resp.text();
        assert!(body.contains(
            "cube_api_http_requests_total{method=\"GET\",route=\"/health\",status=\"200\"}"
        ));
        assert!(body.contains(
            "cube_api_http_requests_total{method=\"GET\",route=\"/sandboxes/:sandboxID\",status=\""
        ));
        assert!(body.contains(
            "cube_api_http_request_duration_seconds_bucket{method=\"GET\",route=\"/health\","
        ));
        assert!(body.contains("cube_api_auth_failures_total{reason=\"invalid\"}"));
        assert!(body.contains("cube_api_upstream_errors_total{kind=\"http\"}"));
        assert!(body.contains("process_start_time_seconds "));
    }

    #[test]
    fn normalize_method_caps_cardinality() {
        assert_eq!(normalize_method("GET"), "GET");
        assert_eq!(normalize_method("DELETE"), "DELETE");
        assert_eq!(normalize_method("PROPFIND"), "other");
        assert_eq!(normalize_method("X-CUSTOM-123"), "other");
    }

    #[tokio::test]
    async fn bind_metrics_listener_skips_occupied_default_but_fails_explicit() {
        assert!(bind_metrics_listener("", false).await.unwrap().is_none());
        assert!(bind_metrics_listener("OFF", true).await.unwrap().is_none());

        let occupied = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = occupied.local_addr().unwrap().to_string();
        assert!(bind_metrics_listener(&addr, false).await.unwrap().is_none());
        assert!(bind_metrics_listener(&addr, true).await.is_err());
    }
}
