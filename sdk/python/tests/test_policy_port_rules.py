# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

from __future__ import annotations

import pytest

from cubesandbox._exceptions import ApiError
from cubesandbox._policy import (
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
        ("imap.qq.com:993:tcp", "imap.qq.com"),
        ("IMAP.QQ.com.:65535:tcp", "IMAP.QQ.com."),
        ("*.qq.com:465:tcp", "*.qq.com"),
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
    ],
)
def test_rejects_invalid_port_scoped_targets(target: str) -> None:
    with pytest.raises(ApiError) as exc:
        _validate_allow_out_domains_require_deny_all([target], None, default_deny_all=True)
    assert exc.value.status_code == 400


def test_ipv6_is_not_port_scoped() -> None:
    assert not _is_port_scoped_target("2001:db8::1")
    assert not _is_port_scoped_target("2001:db8::/32")


def test_port_scoped_domain_requires_deny_all() -> None:
    assert _is_domain_allow_out_target("imap.qq.com:993:tcp")
    assert not _is_domain_allow_out_target("203.0.113.10:993:tcp")
    with pytest.raises(ApiError, match="must disable public"):
        _validate_allow_out_domains_require_deny_all(["imap.qq.com:993:tcp"], None)
    _validate_allow_out_domains_require_deny_all(["imap.qq.com:993:tcp"], ["0.0.0.0/0"])
    _validate_allow_out_domains_require_deny_all(
        ["imap.qq.com:993:tcp"], None, default_deny_all=True
    )
    _validate_allow_out_domains_require_deny_all(["203.0.113.10:993:tcp", "8.8.8.8:icmp"], None)


def test_deny_out_rejects_port_scoped_targets() -> None:
    with pytest.raises(ApiError, match="deny_out does not support port-scoped targets"):
        _validate_allow_out_domains_require_deny_all(None, ["1.2.3.4:22:tcp"])
