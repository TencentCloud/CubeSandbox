// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

pub mod sandboxes;
pub mod snapshots;
pub mod templates;
#[cfg(test)]
pub(crate) mod test_support;
pub mod volumes;

use crate::{
    config::ServerConfig,
    cubemaster::{CubeBlockIoQosConfig, CubeMasterClient, CubeNetworkQosConfig, CubeQosConfig},
    error::{AppError, AppResult},
    models::{BlockIoQosConfig, NetworkQosConfig, QosConfig},
};

impl From<CubeQosConfig> for QosConfig {
    fn from(qos: CubeQosConfig) -> Self {
        Self {
            network: qos.network.map(|network| NetworkQosConfig {
                bandwidth_mbps: network.bandwidth_mbps.filter(|value| *value > 0),
                packets_per_second: network.packets_per_second.filter(|value| *value > 0),
            }),
            block_io: qos.block_io.map(|block_io| BlockIoQosConfig {
                throughput_mibps: block_io.throughput_mibps.filter(|value| *value > 0),
                iops: block_io.iops.filter(|value| *value > 0),
            }),
        }
    }
}

impl From<&QosConfig> for CubeQosConfig {
    fn from(qos: &QosConfig) -> Self {
        Self {
            network: qos.network.as_ref().map(|network| CubeNetworkQosConfig {
                bandwidth_mbps: network.bandwidth_mbps,
                packets_per_second: network.packets_per_second,
            }),
            block_io: qos.block_io.as_ref().map(|block_io| CubeBlockIoQosConfig {
                throughput_mibps: block_io.throughput_mibps,
                iops: block_io.iops,
            }),
        }
    }
}

/// Normalize a collected envd annotation without inventing a version when unknown.
pub(crate) fn envd_version_from_annotation(value: Option<&str>) -> Option<String> {
    value
        .map(str::trim)
        .filter(|v| !v.is_empty())
        .map(str::to_owned)
}

const DENY_ALL_IPV4_CIDR: &str = "0.0.0.0/0";
const ALLOW_OUT_DOMAIN_REQUIRES_DENY_ALL: &str =
    "When specifying allowed domains in allow_out, you must disable public outbound traffic or include '0.0.0.0/0' in deny_out to block all other traffic.";

/// Validates allow_out / deny_out targets before they reach CubeMaster:
/// port-scoped allow_out entries must be well formed, deny_out takes no
/// port-scoped entries, and allow_out domains (port-scoped ones included)
/// require deny-all.
pub(crate) fn validate_network_targets(
    allow_out: &[String],
    deny_out: &[String],
    default_deny_all: bool,
) -> AppResult<()> {
    for target in allow_out {
        let target = target.trim();
        if is_port_scoped_target(target) {
            parse_port_scoped_target(target).map_err(AppError::BadRequest)?;
        }
    }
    if let Some(target) = deny_out
        .iter()
        .map(|t| t.trim())
        .find(|t| is_port_scoped_target(t))
    {
        return Err(AppError::BadRequest(format!(
            "invalid deny_out target '{target}': deny_out does not support port-scoped targets"
        )));
    }
    validate_allow_out_domains_require_deny_all(allow_out, deny_out, default_deny_all)
}

fn validate_allow_out_domains_require_deny_all(
    allow_out: &[String],
    deny_out: &[String],
    default_deny_all: bool,
) -> AppResult<()> {
    if !allow_out
        .iter()
        .any(|target| is_domain_allow_out_target(target))
    {
        return Ok(());
    }
    if default_deny_all
        || deny_out
            .iter()
            .any(|target| target.trim() == DENY_ALL_IPV4_CIDR)
    {
        return Ok(());
    }
    Err(AppError::BadRequest(
        ALLOW_OUT_DOMAIN_REQUIRES_DENY_ALL.to_string(),
    ))
}

/// Whether an allow_out entry uses the port-scoped syntax
/// ("<host>:<port>:tcp|udp", "<host>:icmp"). IPv6 literals and CIDRs also
/// contain ':' but are not port-scoped.
fn is_port_scoped_target(target: &str) -> bool {
    let addr = target.split('/').next().unwrap_or(target);
    target.contains(':') && addr.parse::<std::net::Ipv6Addr>().is_err()
}

/// One parsed port-scoped allow_out entry. `port` is 0 for ICMP.
#[derive(Debug, PartialEq, Eq)]
struct PortScopedTarget<'a> {
    host: &'a str,
    port: u16,
    tcp: bool,
}

/// Parses a port-scoped allow_out entry, mirroring CubeNet's
/// parsePortScopedTarget: a port requires tcp or udp, icmp takes no port, and
/// the host is a single IPv4 address or a domain (no CIDR).
fn parse_port_scoped_target(target: &str) -> Result<PortScopedTarget<'_>, String> {
    let parts: Vec<&str> = target.split(':').collect();
    let (port, tcp) = match parts.as_slice() {
        [_, proto] if proto.eq_ignore_ascii_case("icmp") => (0, false),
        [_, port, proto] => {
            if proto.eq_ignore_ascii_case("icmp") {
                return Err(format!(
                    "invalid allow_out target '{target}': icmp takes no port, use <host>:icmp"
                ));
            }
            if !proto.eq_ignore_ascii_case("tcp") && !proto.eq_ignore_ascii_case("udp") {
                return Err(format!(
                    "invalid allow_out target '{target}': protocol must be tcp or udp"
                ));
            }
            if !is_canonical_port(port) {
                return Err(format!(
                    "invalid allow_out target '{target}': port must be a decimal number in 1-65535"
                ));
            }
            (
                port.parse::<u16>().unwrap_or_default(),
                proto.eq_ignore_ascii_case("tcp"),
            )
        }
        _ => {
            return Err(format!(
                "invalid allow_out target '{target}': want <host>:<port>:tcp, <host>:<port>:udp or <host>:icmp"
            ))
        }
    };

    let mut host = parts[0];
    if let Some((addr, prefix)) = host.split_once('/') {
        // "<ip>/32" names the same single address; anything wider cannot carry
        // a port.
        if prefix != "32" || addr.parse::<std::net::Ipv4Addr>().is_err() {
            return Err(format!(
                "invalid allow_out target '{target}': a port-scoped target must be a single IPv4 address (optionally /32) or a domain, not a CIDR"
            ));
        }
        host = addr;
    }
    if host.is_empty() {
        return Err(format!("invalid allow_out target '{target}': empty host"));
    }
    match host.parse::<std::net::IpAddr>() {
        Ok(ip) if ip.is_ipv4() => return Ok(PortScopedTarget { host, port, tcp }),
        Ok(_) => return Err(format!("unsupported allow_out IP target: {target}")),
        Err(_) => {}
    }
    if is_dotted_decimal_like_target(host) {
        return Err(format!("unsupported allow_out IP target: {target}"));
    }
    if !is_plain_domain_target(host) {
        return Err(format!("invalid allow_out domain target: {target}"));
    }
    Ok(PortScopedTarget { host, port, tcp })
}

/// One (host, port) an L7 rule intercepts, with the index of the rule that
/// asked for it. `host` is normalized like CubeVS keys it: a canonical IPv4
/// address or a lowercased domain without a trailing dot.
pub(crate) struct L7RulePort {
    pub host: String,
    pub port: u16,
    pub rule_index: usize,
}

/// Rejects a tcp port-scoped allow_out entry on the same host and port as an
/// L7 rule. Both would install the same (ip, port, TCP) datapath key, and the
/// passthrough would bypass CubeEgress. CubeNet enforces the same rule; this
/// reports it as a 400 before the request reaches a node.
pub(crate) fn validate_port_scoped_l7_conflicts(
    allow_out: &[String],
    l7_ports: &[L7RulePort],
) -> AppResult<()> {
    if l7_ports.is_empty() {
        return Ok(());
    }
    for raw in allow_out {
        let target = raw.trim();
        if !is_port_scoped_target(target) {
            continue;
        }
        let Ok(t) = parse_port_scoped_target(target) else {
            continue;
        };
        if !t.tcp {
            continue;
        }
        let host = normalize_port_scoped_host(t.host);
        if let Some(l7) = l7_ports
            .iter()
            .find(|l7| l7.port == t.port && l7.host == host)
        {
            return Err(AppError::BadRequest(format!(
                "allow_out entry '{target}' conflicts with network.rules[{}] on {}:{}: \
                 a tcp passthrough on an L7 rule's host and port would bypass the egress proxy",
                l7.rule_index, l7.host, l7.port
            )));
        }
    }
    Ok(())
}

fn normalize_port_scoped_host(host: &str) -> String {
    match host.parse::<std::net::Ipv4Addr>() {
        Ok(ip) => ip.to_string(),
        Err(_) => host.trim_end_matches('.').to_ascii_lowercase(),
    }
}

/// Normalizes an L7 rule's `sni` or `host` the way Cubelet projects it into a
/// CubeVS target; None when it projects to nothing a port-scoped entry could
/// collide with (invalid names, IPv6, CIDRs wider than /32).
pub(crate) fn normalize_l7_rule_target(raw: &str, is_sni: bool) -> Option<String> {
    let mut target = raw.trim();
    if !is_sni {
        // A Host match may carry a port ("api.example.com:8443"). Cubelet
        // strips it with net.SplitHostPort, whatever the port string is.
        if let Some(host) = split_host_port_host(target) {
            target = host;
        }
        if let Ok(ip) = target.parse::<std::net::IpAddr>() {
            return ip.is_ipv4().then(|| ip.to_string());
        }
        if let Some((addr, prefix)) = target.split_once('/') {
            // Cubelet keeps an IPv4 CIDR and CubeVS accepts only /32 as an L7
            // host: the same single address a port-scoped entry names.
            return match addr.parse::<std::net::Ipv4Addr>() {
                Ok(ip) if prefix == "32" => Some(ip.to_string()),
                _ => None,
            };
        }
    }
    let domain = target.trim_end_matches('.').to_ascii_lowercase();
    if is_dotted_decimal_like_target(&domain) || !is_plain_domain_target(&domain) {
        return None;
    }
    Some(domain)
}

/// The host part of `s` as Go's net.SplitHostPort returns it, or None where
/// SplitHostPort fails (no port, too many colons, misplaced brackets).
fn split_host_port_host(s: &str) -> Option<&str> {
    let last_colon = s.rfind(':')?;
    let host = if let Some(rest) = s.strip_prefix('[') {
        let end = rest.find(']')? + 1;
        if end + 1 != last_colon || s[1..].contains('[') || s[end + 1..].contains(']') {
            return None;
        }
        &s[1..end]
    } else {
        let host = &s[..last_colon];
        if host.contains(':') || s.contains('[') || s.contains(']') {
            return None;
        }
        host
    };
    Some(host)
}

fn is_canonical_port(port: &str) -> bool {
    !port.is_empty()
        && port.len() <= 5
        && !port.starts_with('0')
        && port.chars().all(|ch| ch.is_ascii_digit())
        && port.parse::<u32>().is_ok_and(|n| n <= 65535)
}

fn is_domain_allow_out_target(target: &str) -> bool {
    let target = target.trim();
    if is_port_scoped_target(target) {
        return parse_port_scoped_target(target)
            .is_ok_and(|t| t.host.parse::<std::net::IpAddr>().is_err());
    }
    is_plain_domain_target(target)
}

fn is_plain_domain_target(target: &str) -> bool {
    if target.is_empty() || target.contains('/') || target.parse::<std::net::IpAddr>().is_ok() {
        return false;
    }
    if is_dotted_decimal_like_target(target) {
        return false;
    }

    let mut domain = target.trim_end_matches('.').to_ascii_lowercase();
    if let Some(stripped) = domain.strip_prefix("*.") {
        domain = stripped.to_string();
    } else if domain.contains('*') {
        return false;
    }
    is_valid_dns_domain_name(&domain)
}

fn is_dotted_decimal_like_target(target: &str) -> bool {
    let parts: Vec<&str> = target.trim_end_matches('.').split('.').collect();
    parts.len() == 4
        && parts
            .iter()
            .all(|part| !part.is_empty() && part.chars().all(|ch| ch.is_ascii_digit()))
}

fn is_valid_dns_domain_name(domain: &str) -> bool {
    !domain.is_empty()
        && domain.len() < 255
        && domain.split('.').all(|label| {
            !label.is_empty()
                && label.len() <= 63
                && !label.starts_with('-')
                && !label.ends_with('-')
                && label
                    .chars()
                    .all(|ch| ch.is_ascii_lowercase() || ch.is_ascii_digit() || ch == '-')
        })
}

#[derive(Clone)]
pub struct AppServices {
    pub sandboxes: sandboxes::SandboxService,
    pub snapshots: snapshots::SnapshotService,
    pub templates: templates::TemplateService,
    pub volumes: volumes::VolumeService,
}

impl AppServices {
    pub fn new(config: &ServerConfig, cubemaster: CubeMasterClient) -> Self {
        Self {
            sandboxes: sandboxes::SandboxService::new(
                cubemaster.clone(),
                config.instance_type.clone(),
                config.sandbox_domain.clone(),
            )
            .with_allow_get_host_port(config.allow_get_host_port),
            snapshots: snapshots::SnapshotService::new(
                cubemaster.clone(),
                config.instance_type.clone(),
            ),
            templates: templates::TemplateService::new(
                cubemaster.clone(),
                config.instance_type.clone(),
            ),
            volumes: volumes::VolumeService::new(cubemaster),
        }
    }

    /// Decide whether `DELETE /templates/{id}` targets a snapshot. `snap-*` is a
    /// snapshot, `tpl-*` is never looked up by snapshot name, and a name that
    /// matches both a template and a snapshot (or several snapshots) is a 409.
    pub async fn resolve_snapshot_delete_target(&self, id: &str) -> AppResult<Option<String>> {
        let id = id.trim();
        if id.is_empty() || id.starts_with("tpl-") {
            return Ok(None);
        }
        if snapshots::is_snapshot_identity(id) {
            return Ok(Some(id.to_string()));
        }
        let mut ids = self.snapshots.ids_by_name(id).await?;
        if ids.is_empty() {
            return Ok(None);
        }
        match self.templates.get_template(id).await {
            Ok(_) => {
                return Err(AppError::Conflict(format!(
                "{id:?} matches both a template alias and a snapshot name; use a tpl- or snap- id"
            )))
            }
            Err(AppError::NotFound(_)) => {}
            Err(e) => return Err(e),
        }
        if ids.len() > 1 {
            return Err(snapshots::ambiguous_name_conflict(id));
        }
        Ok(ids.pop())
    }
}

#[cfg(test)]
mod port_scoped_target_tests {
    use super::*;

    fn strings(v: &[&str]) -> Vec<String> {
        v.iter().map(|s| s.to_string()).collect()
    }

    #[test]
    fn parses_valid_port_scoped_targets() {
        for (target, host) in [
            ("203.0.113.10:993:tcp", "203.0.113.10"),
            ("8.8.8.8:53:UDP", "8.8.8.8"),
            ("8.8.8.8:icmp", "8.8.8.8"),
            ("imap.qq.com:993:tcp", "imap.qq.com"),
            ("IMAP.QQ.com.:65535:tcp", "IMAP.QQ.com."),
            ("*.qq.com:465:tcp", "*.qq.com"),
            ("10.0.0.56/32:3000:tcp", "10.0.0.56"),
            ("10.0.0.56/32:icmp", "10.0.0.56"),
        ] {
            assert!(is_port_scoped_target(target), "{target}");
            assert_eq!(
                parse_port_scoped_target(target).map(|t| t.host),
                Ok(host),
                "{target}"
            );
        }
    }

    #[test]
    fn rejects_invalid_port_scoped_targets() {
        for target in [
            "1.2.3.4:993",
            "1.2.3.4:tcp",
            "1.2.3.4:0:tcp",
            "1.2.3.4:65536:tcp",
            "1.2.3.4:099:tcp",
            "1.2.3.4:+99:tcp",
            "1.2.3.4: 99:tcp",
            "1.2.3.4:0:icmp",
            "1.2.3.4:993:icmp",
            "1.2.3.4:icmp:8",
            "1.2.3.4:993:sctp",
            "1.2.3.4:993:tcp:x",
            "10.0.0.0/24:993:tcp",
            "1.2.3.4/31:993:tcp",
            "/32:993:tcp",
            "10.0.0.56/32/24:3000:tcp",
            "10.0.0.56/32/:3000:tcp",
            "foo.com/32:53:udp",
            "1.2.3.4/032:icmp",
            ":993:tcp",
            "999.1.1.1:53:udp",
            "a b.com:53:udp",
            "api.*.example.com:53:udp",
        ] {
            assert!(
                parse_port_scoped_target(target).is_err(),
                "{target} accepted"
            );
            let err = validate_network_targets(&strings(&[target]), &[], true).unwrap_err();
            assert!(matches!(err, AppError::BadRequest(_)), "{target}: {err}");
        }
        assert!(!is_port_scoped_target("2001:db8::1"));
        assert!(!is_port_scoped_target("2001:db8::/32"));
    }

    #[test]
    fn port_scoped_domains_require_deny_all() {
        assert!(is_domain_allow_out_target("imap.qq.com:993:tcp"));
        assert!(!is_domain_allow_out_target("203.0.113.10:993:tcp"));

        let domain = strings(&["imap.qq.com:993:tcp"]);
        let err = validate_network_targets(&domain, &[], false).unwrap_err();
        assert!(err
            .to_string()
            .contains("must disable public outbound traffic"));
        validate_network_targets(&domain, &[], true).expect("deny-all by default");
        validate_network_targets(&domain, &strings(&["0.0.0.0/0"]), false)
            .expect("deny-all in deny_out");

        validate_network_targets(
            &strings(&["203.0.113.10:993:tcp", "8.8.8.8:icmp"]),
            &[],
            false,
        )
        .expect("IP port rules need no deny-all");
    }

    #[test]
    fn deny_out_rejects_port_scoped_targets() {
        let err = validate_network_targets(&[], &strings(&["1.2.3.4:22:tcp"]), false).unwrap_err();
        assert!(err
            .to_string()
            .contains("deny_out does not support port-scoped targets"));
        validate_network_targets(&[], &strings(&["2001:db8::/32"]), false)
            .expect("IPv6 deny_out keeps its existing handling");
    }

    #[test]
    fn l7_host_targets_match_cubelet_projection() {
        for (host, want) in [
            ("api.example.com", Some("api.example.com")),
            ("API.Example.com.:8443", Some("api.example.com")),
            ("api.example.com:https", Some("api.example.com")),
            ("api.example.com:", Some("api.example.com")),
            ("198.51.100.1", Some("198.51.100.1")),
            ("198.51.100.1:https", Some("198.51.100.1")),
            ("198.51.100.1/32", Some("198.51.100.1")),
            ("198.51.100.1/32:443", Some("198.51.100.1")),
            ("[198.51.100.1]:443", Some("198.51.100.1")),
            ("198.51.100.0/24", None),
            ("api.example.com/32", None),
            ("[::1]:443", None),
            ("2001:db8::1", None),
            ("a:b:c", None),
            ("[198.51.100.1]", None),
        ] {
            assert_eq!(
                normalize_l7_rule_target(host, false).as_deref(),
                want,
                "{host}"
            );
        }
        // An SNI never carries a port or an address.
        assert_eq!(normalize_l7_rule_target("api.example.com:443", true), None);
        assert_eq!(normalize_l7_rule_target("198.51.100.1", true), None);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::models::QosConfig;
    use axum::{extract::State, routing::get, Json, Router};
    use std::sync::{
        atomic::{AtomicUsize, Ordering},
        Arc,
    };

    #[derive(Clone, Default)]
    struct Counters {
        snapshot_lists: Arc<AtomicUsize>,
        template_gets: Arc<AtomicUsize>,
    }

    /// Fake CubeMaster: `snapshots` is returned for any snapshot list, and
    /// `template` is `Some(json)` for a template GET response (None => 404 ret).
    async fn spawn_master(
        snapshots: Vec<&'static str>,
        template: Option<serde_json::Value>,
    ) -> (AppServices, Counters) {
        let counters = Counters::default();
        let state = (counters.clone(), snapshots, template);

        async fn list_snapshots(
            State((c, ids, _)): State<(Counters, Vec<&'static str>, Option<serde_json::Value>)>,
        ) -> Json<serde_json::Value> {
            c.snapshot_lists.fetch_add(1, Ordering::SeqCst);
            let items: Vec<_> = ids
                .iter()
                .map(|id| {
                    serde_json::json!({
                        "snapshot_id": id,
                        "display_name": "prod",
                        "status": "READY",
                    })
                })
                .collect();
            Json(serde_json::json!({
                "RequestID": "req-1",
                "ret": { "ret_code": 0, "ret_msg": "success" },
                "data": items,
                "next_token": ""
            }))
        }

        async fn get_template(
            State((c, _, tpl)): State<(Counters, Vec<&'static str>, Option<serde_json::Value>)>,
        ) -> Json<serde_json::Value> {
            c.template_gets.fetch_add(1, Ordering::SeqCst);
            Json(tpl.unwrap_or_else(|| {
                serde_json::json!({
                    "RequestID": "req-1",
                    "ret": { "ret_code": 130404, "ret_msg": "template not found" },
                })
            }))
        }

        let app = Router::new()
            .route("/cube/snapshot", get(list_snapshots))
            .route("/cube/template", get(get_template))
            .with_state(state);
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("listener should bind");
        let addr = listener.local_addr().expect("listener addr");
        tokio::spawn(async move {
            axum::serve(listener, app).await.expect("server should run");
        });

        let client = CubeMasterClient::new(format!("http://{addr}"), reqwest::Client::new());
        (AppServices::new(&ServerConfig::default(), client), counters)
    }

    fn existing_template() -> Option<serde_json::Value> {
        Some(serde_json::json!({
            "RequestID": "req-1",
            "ret": { "ret_code": 0, "ret_msg": "success" },
            "template_id": "tpl-abc",
            "display_name": "prod",
            "status": "ready",
            "replicas": []
        }))
    }

    fn calls(counters: &Counters) -> (usize, usize) {
        (
            counters.snapshot_lists.load(Ordering::SeqCst),
            counters.template_gets.load(Ordering::SeqCst),
        )
    }

    #[tokio::test]
    async fn delete_target_empty_is_none() {
        let (svc, counters) = spawn_master(vec!["snap-a"], None).await;
        assert_eq!(
            svc.resolve_snapshot_delete_target("  ").await.unwrap(),
            None
        );
        assert_eq!(calls(&counters), (0, 0));
    }

    #[tokio::test]
    async fn delete_target_tpl_id_never_queries_snapshot_names() {
        let (svc, counters) = spawn_master(vec!["snap-a"], existing_template()).await;
        assert_eq!(
            svc.resolve_snapshot_delete_target("tpl-abc").await.unwrap(),
            None
        );
        assert_eq!(calls(&counters), (0, 0));
    }

    #[tokio::test]
    async fn delete_target_snap_id_resolves_to_itself_without_requests() {
        let (svc, counters) = spawn_master(vec![], existing_template()).await;
        assert_eq!(
            svc.resolve_snapshot_delete_target("  snap-abc ")
                .await
                .unwrap(),
            Some("snap-abc".to_string())
        );
        assert_eq!(calls(&counters), (0, 0));
    }

    #[tokio::test]
    async fn delete_target_name_without_snapshot_skips_template_probe() {
        let (svc, counters) = spawn_master(vec![], existing_template()).await;
        assert_eq!(
            svc.resolve_snapshot_delete_target("prod").await.unwrap(),
            None
        );
        assert_eq!(calls(&counters), (1, 0));
    }

    #[tokio::test]
    async fn delete_target_snapshot_only_name_returns_snapshot_id() {
        let (svc, counters) = spawn_master(vec!["snap-x"], None).await;
        assert_eq!(
            svc.resolve_snapshot_delete_target("prod").await.unwrap(),
            Some("snap-x".to_string())
        );
        assert_eq!(calls(&counters), (1, 1));
    }

    #[tokio::test]
    async fn delete_target_name_shared_with_template_is_conflict() {
        let (svc, _) = spawn_master(vec!["snap-x"], existing_template()).await;
        match svc.resolve_snapshot_delete_target("prod").await {
            Err(AppError::Conflict(msg)) => {
                assert!(msg.contains("template alias and a snapshot name"), "{msg}");
            }
            other => panic!("expected Conflict, got {other:?}"),
        }
    }

    #[tokio::test]
    async fn delete_target_duplicate_snapshots_without_template_is_conflict() {
        let (svc, _) = spawn_master(vec!["snap-a", "snap-b"], None).await;
        match svc.resolve_snapshot_delete_target("prod").await {
            Err(AppError::Conflict(msg)) => assert!(msg.contains("ambiguous"), "{msg}"),
            other => panic!("expected Conflict, got {other:?}"),
        }
    }

    #[tokio::test]
    async fn delete_target_template_probe_error_is_propagated() {
        let broken = Some(serde_json::json!({
            "RequestID": "req-1",
            "ret": { "ret_code": 500, "ret_msg": "boom" },
        }));
        let (svc, _) = spawn_master(vec!["snap-x"], broken).await;
        match svc.resolve_snapshot_delete_target("prod").await {
            Err(AppError::Internal(_)) => {}
            other => panic!("expected Internal, got {other:?}"),
        }
    }

    #[test]
    fn qos_response_conversion_omits_zero_values() {
        let response: QosConfig = CubeQosConfig {
            network: Some(crate::cubemaster::CubeNetworkQosConfig {
                bandwidth_mbps: Some(0),
                packets_per_second: Some(0),
            }),
            block_io: Some(crate::cubemaster::CubeBlockIoQosConfig {
                throughput_mibps: Some(0),
                iops: Some(0),
            }),
        }
        .into();

        let network = response.network.expect("network section");
        assert!(network.bandwidth_mbps.is_none());
        assert!(network.packets_per_second.is_none());
        let block_io = response.block_io.expect("block io section");
        assert!(block_io.throughput_mibps.is_none());
        assert!(block_io.iops.is_none());
    }

    #[test]
    fn allow_out_domain_requires_deny_all_or_default_deny_all() {
        let err = validate_allow_out_domains_require_deny_all(
            &["api.example.com".to_string()],
            &[],
            false,
        )
        .unwrap_err();
        assert!(err
            .to_string()
            .contains("must disable public outbound traffic or include '0.0.0.0/0' in deny_out"));
    }

    #[test]
    fn allow_out_domain_accepts_explicit_deny_all() {
        validate_allow_out_domains_require_deny_all(
            &["*.example.com".to_string()],
            &["0.0.0.0/0".to_string()],
            false,
        )
        .expect("deny-all should satisfy domain allow_out requirement");
    }

    #[test]
    fn allow_out_domain_accepts_default_deny_all() {
        validate_allow_out_domains_require_deny_all(&["*.example.com".to_string()], &[], true)
            .expect("default deny-all should satisfy domain allow_out requirement");
    }

    #[test]
    fn allow_out_cidr_does_not_require_deny_all() {
        validate_allow_out_domains_require_deny_all(
            &["203.0.113.0/24".to_string(), "8.8.8.8".to_string()],
            &[],
            false,
        )
        .expect("IP/CIDR allow_out targets should not require deny-all");
    }
}
