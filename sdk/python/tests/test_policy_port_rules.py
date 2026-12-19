# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

from __future__ import annotations

import pytest

from cubesandbox._exceptions import ApiError
from cubesandbox._policy import (
    Match,
    _build_network_payload,
    _build_network_update_body,
    _is_domain_allow_out_target,
    _is_port_scoped_target,
    _parse_port_scoped_target,
    _validate_allow_out_domains_require_deny_all,
)


@pytest.mark.parametrize(
    "target,host",
    [
        ("203.0.113.10:993:tcp", "203.0.113.10"),
        ("8.8.8.8:53:UDP", "8.8.8.8"),
        ("8.8.8.8:icmp", "8.8.8.8"),
        ("api.example.com:8080:http", "api.example.com"),
        ("API.Example.com.:8443:HTTPS", "API.Example.com."),
        ("*.example.com:9443:https", "*.example.com"),
        ("10.0.0.56/32:3000:tcp", "10.0.0.56"),
        ("10.0.0.56/32:icmp", "10.0.0.56"),
    ],
)
def test_parse_valid_port_scoped_targets(target: str, host: str) -> None:
    assert _is_port_scoped_target(target)
    assert _parse_port_scoped_target(target) == host


@pytest.mark.parametrize(
    "target",
    [
        "0.0.0.0",
        " 0.0.0.0/32 ",
        "0.0.0.0:443:tcp",
        "0.0.0.0/32:53:udp",
        "0.0.0.0:icmp",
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
        "1.2.3.4:443:https",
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
        "a b.com:8443:https",
        "api.*.example.com:8443:https",
        "imap.qq.com:993:tcp",
        "dns.example.com:53:udp",
        "example.com:icmp",
    ],
)
def test_rejects_invalid_allow_out_targets(target: str) -> None:
    with pytest.raises(ApiError) as exc:
        _validate_allow_out_domains_require_deny_all([target], None, default_deny_all=True)
    assert exc.value.status_code == 400


@pytest.mark.parametrize(
    "match",
    [
        {"host": "0.0.0.0"}, {"host": "0.0.0.0/32"}, {"host": "0.0.0.0:80"},
        {"host": "[0.0.0.0]:80"}, {"sni": "0.0.0.0"}, {"sni": "0.0.0.0."},
    ],
)
def test_rejects_zero_rule_target(match: dict) -> None:
    with pytest.raises(ValueError, match=r"0\.0\.0\.0"):
        Match(**match)
    with pytest.raises(ValueError, match=r"0\.0\.0\.0"):
        _build_network_update_body({
            "allow_internet_access": False,
            "rules": [{"name": "bad", "match": match, "action": {"allow": False}}],
        })


@pytest.mark.parametrize(
    "match",
    [
        {"host": "0.0.0.0/0"},
        {"sni": "0.0.0.0/0"},
        {"host": "198.51.100.0/24"},
        {"sni": "198.51.100.0/31"},
        {"host": "198.51.100.0/24:443", "scheme": "https"},
    ],
)
def test_rejects_rule_subnets(match: dict) -> None:
    with pytest.raises(ValueError, match="/32"):
        Match(**match)
    with pytest.raises(ValueError, match="/32"):
        _build_network_payload({"rules": [{"name": "bad", "match": match, "action": {"allow": True}}]})


@pytest.mark.parametrize(
    "match",
    [
        {"host": "198.51.100.1"},
        {"host": "198.51.100.1/32"},
        {"host": "198.51.100.1", "scheme": "HTTPS"},
        {"host": "198.51.100.1:8443", "scheme": "https", "port": 8443},
        {"host": "198.51.100.1/32:443", "scheme": "https"},
        {"sni": "198.51.100.1"},
        {"sni": "198.51.100.1/32", "scheme": "https"},
        {"sni": "2001:db8::1"},
        {"sni": ""},
        {"sni": "", "scheme": "http"},
        {"sni": "", "scheme": "https"},
        {"sni": "  "},
        {"sni": "example.com", "scheme": " HTTP "},
        {"sni": "*", "scheme": "http"},
    ],
)
def test_rejects_invalid_host_or_sni_for_scheme(match: dict) -> None:
    with pytest.raises(ValueError, match=r"Match\.(host|sni)"):
        Match(**match)
    rule = {"name": "bad", "match": match, "action": {"allow": True}}
    with pytest.raises(ValueError, match=r"match\.(host|sni)"):
        _build_network_update_body({"rules": [rule], "allow_internet_access": False})


def test_rejects_ip_in_scheme_less_per_host_transforms() -> None:
    rules = {"198.51.100.1": [{"transform": {"headers": {"X-Test": "value"}}}]}
    with pytest.raises(ValueError, match="match.host"):
        _build_network_payload({"rules": rules})
    with pytest.raises(ValueError, match="match.host"):
        _build_network_update_body({"rules": rules, "allow_internet_access": False})


def test_revalidates_mutated_match_on_serialization() -> None:
    match = Match(host="198.51.100.1", scheme="http")
    match.scheme = "https"
    with pytest.raises(ValueError, match="match.host"):
        match.to_wire()


@pytest.mark.parametrize(
    "match",
    [
        {},
        {"scheme": "https"},
        {"host": "198.51.100.1", "scheme": "http"},
        {"host": "198.51.100.1/32", "scheme": "http"},
        {"host": "198.51.100.1/32:80", "scheme": "http"},
        {"host": "*"},
        {"sni": "example.com"},
        {"sni": "*.example.com"},
        {"sni": "*"},
    ],
)
def test_preserves_valid_rule_match(match: dict) -> None:
    rule = {"name": "ok", "match": match, "action": {"allow": True}}
    assert _build_network_payload({"rules": [rule]})["rules"][0]["match"] == match
    assert Match(**match).to_wire() == match


@pytest.mark.parametrize(
    "match",
    [
        {"host": "example.com:80", "scheme": " HTTP "},
        {"host": "*.example.com:443", "scheme": "https"},
        {"host": "198.51.100.1:8080", "scheme": " Http ", "port": 8080},
    ],
)
def test_accepts_matching_host_port(match: dict) -> None:
    rule = {"name": "ok", "match": match, "action": {"allow": True}}
    wire = _build_network_payload({"rules": [rule]})["rules"][0]["match"]
    assert wire == Match(**match).to_wire()
    assert wire["host"] == match["host"]
    assert wire["scheme"] == match["scheme"].strip().lower()


@pytest.mark.parametrize(
    "match",
    [
        {"host": "example.com:80"},
        {"host": "example.com:80", "scheme": "https"},
        {"host": "example.com:443", "scheme": "https", "port": 8443},
        {"host": "example.com:080", "scheme": "http"},
        {"host": "example.com:http", "scheme": "http"},
        {"host": "example.com:", "scheme": "http"},
        {"host": "[::1]:443", "scheme": "https"},
        {"host": ":80", "scheme": "http"},
    ],
)
def test_rejects_invalid_or_ambiguous_host_port(match: dict) -> None:
    with pytest.raises(ValueError, match="Match.host port"):
        Match(**match)
    with pytest.raises(ValueError, match="match.host port"):
        _build_network_payload({"rules": [{"name": "bad", "match": match, "action": {"allow": True}}]})


@pytest.mark.parametrize("match", [{"host": "example.com"}, {"sni": "example.com"}, {}])
@pytest.mark.parametrize("allow", [True, False])
def test_rules_do_not_require_deny_all(match: dict, allow: bool) -> None:
    rules = [{"name": "request", "match": match, "action": {"allow": allow}}]
    assert _build_network_payload({"rules": rules}) == {"rules": rules}
    assert _build_network_update_body({"rules": rules}) == {"rules": rules}
    assert _build_network_update_body({"rules": rules, "allow_internet_access": True}) == {
        "rules": rules,
        "allowInternetAccess": True,
    }


@pytest.mark.parametrize("target", ["api.example.com", "api.example.com:8443:https"])
def test_allow_out_domain_still_requires_deny_all_with_rules(target: str) -> None:
    rules = [{"name": "request", "match": {"host": "example.com"}, "action": {"allow": True}}]
    policy = {"rules": rules, "allow_out": [target]}
    for build in (_build_network_payload, _build_network_update_body):
        with pytest.raises(ApiError, match="must disable public") as exc:
            build(policy)
        assert exc.value.status_code == 400
        assert build({**policy, "deny_out": ["0.0.0.0/0"]})["rules"] == rules
    assert _build_network_update_body({**policy, "allow_internet_access": False})["rules"] == rules


def test_zero_address_guard_excludes_wider_networks_and_deny_out() -> None:
    _validate_allow_out_domains_require_deny_all(
        ["0.0.0.0/0", "0.0.0.0/31", "198.51.100.0/24"],
        ["0.0.0.0", "0.0.0.0/32", "203.0.113.0/24"],
    )


def test_ipv6_is_not_port_scoped() -> None:
    assert not _is_port_scoped_target("2001:db8::1")
    assert not _is_port_scoped_target("2001:db8::/32")


def test_port_scoped_domain_requires_deny_all() -> None:
    assert _is_domain_allow_out_target("api.example.com:8443:https")
    assert _is_domain_allow_out_target("web.example.com:8080:http")
    assert not _is_domain_allow_out_target("203.0.113.10:993:tcp")
    with pytest.raises(ApiError, match="must disable public"):
        _validate_allow_out_domains_require_deny_all(["api.example.com:8443:https"], None)
    _validate_allow_out_domains_require_deny_all(["api.example.com:8443:https"], ["0.0.0.0/0"])
    _validate_allow_out_domains_require_deny_all(
        ["web.example.com:8080:http"], None, default_deny_all=True
    )
    _validate_allow_out_domains_require_deny_all(["203.0.113.10:993:tcp", "8.8.8.8:icmp"], None)


def test_deny_out_rejects_port_scoped_targets() -> None:
    with pytest.raises(ApiError, match="deny_out does not support port-scoped targets"):
        _validate_allow_out_domains_require_deny_all(None, ["1.2.3.4:22:tcp"])
