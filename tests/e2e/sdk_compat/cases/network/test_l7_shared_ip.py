# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Shared-IP L7 intercept must not override another identity's L3 verdict.

When one domain rule learns an address, CubeVS redirects TCP/80 and TCP/443
for that IP to CubeEgress. A request whose SNI, Host, and destination IP are
not themselves L7 targets then follows the L3 verdict CubeVS stored on the
ingress session.
"""

from __future__ import annotations

import os

import pytest
from adapters import create_adapter_with_capacity_retry
from framework.assertions import assert_command_ok
from framework.capabilities import NETWORK_DNS_ALLOW, NETWORK_L7_EGRESS
from framework.cleanup import safe_kill
from framework.l7_egress import (
    L7_HTTP_TIMEOUT,
    http_json_command,
    l7_command_timeout,
)

HTTPBUN_HOST = os.environ.get("SDK_E2E_L7_ECHO_HOST", "httpbun.com")
OTHER_IDENTITY = os.environ.get(
    "SDK_E2E_L7_SHARED_IP_OTHER_IDENTITY", "shared-ip-fallback.invalid"
)

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.network,
    pytest.mark.p1,
    pytest.mark.requires_internet,
    pytest.mark.requires_capability(NETWORK_L7_EGRESS),
]


def _https_rule(name: str, *, host: str, allow: bool, path: str | None = None) -> dict:
    match: dict = {"scheme": "https", "sni": host, "host": host}
    if path is not None:
        match["path"] = path
    return {"name": name, "match": match, "action": {"allow": allow}}


def _parse_status_and_body(result) -> tuple[int | None, str]:
    assert_command_ok(result)
    text = result.stdout
    lines = text.splitlines()
    status_idx = next(
        (i for i, line in enumerate(lines) if line.startswith("STATUS:")),
        None,
    )
    assert status_idx is not None, (
        f"expected STATUS: line; stdout={text!r} stderr={result.stderr!r}"
    )
    assert not any(line.startswith("ERROR:") for line in lines[:status_idx]), (
        f"HTTPS request failed inside sandbox; stdout={text!r} stderr={result.stderr!r}"
    )
    status = int(lines[status_idx].split(":", 1)[1])
    return status, "\n".join(lines[status_idx + 1 :])


def _is_cubeegress_deny(status: int | None, body: str) -> bool:
    if status != 403:
        return False
    lowered = body.lower()
    return "403 forbidden" in lowered and (
        "openresty" in lowered or "nginx" in lowered or "<center>" in lowered
    )


def _learn_then_https_command(
    host: str,
    *,
    sni: str | None,
    host_header: str | None,
    path: str = "/headers",
    timeout: int = L7_HTTP_TIMEOUT,
) -> str:
    """Resolve *host*, then send HTTPS to that IP with explicit SNI, Host, and path."""
    return (
        "python3 - <<'PY'\n"
        "import socket, ssl, time\n"
        f"host = {host!r}\n"
        f"sni = {sni!r}\n"
        f"host_header = {host_header!r}\n"
        f"path = {path!r}\n"
        f"timeout = {timeout!r}\n"
        "infos = None\n"
        "last = None\n"
        "for attempt in range(3):\n"
        "    try:\n"
        "        infos = socket.getaddrinfo(host, 443, socket.AF_INET, socket.SOCK_STREAM)\n"
        "        break\n"
        "    except Exception as exc:\n"
        "        last = exc\n"
        "        if attempt + 1 < 3:\n"
        "            time.sleep(min(2 ** attempt, 5))\n"
        "if not infos:\n"
        "    print(f'ERROR:resolve:{type(last).__name__}:{last}')\n"
        "    raise SystemExit(0)\n"
        "ip = infos[0][4][0]\n"
        "print('RESOLVED:' + ip)\n"
        "hdr_host = ip if host_header is None else host_header\n"
        "ctx = ssl._create_unverified_context()\n"
        "try:\n"
        "    with socket.create_connection((ip, 443), timeout=timeout) as sock:\n"
        "        wrap_kwargs = {} if sni is None else {'server_hostname': sni}\n"
        "        with ctx.wrap_socket(sock, **wrap_kwargs) as ssock:\n"
        "            req = (\n"
        "                f'GET {path} HTTP/1.1\\r\\n'\n"
        "                f'Host: {hdr_host}\\r\\n'\n"
        "                'Connection: close\\r\\n\\r\\n'\n"
        "            )\n"
        "            ssock.sendall(req.encode())\n"
        "            chunks = []\n"
        "            while True:\n"
        "                chunk = ssock.recv(4096)\n"
        "                if not chunk:\n"
        "                    break\n"
        "                chunks.append(chunk)\n"
        "    raw = b''.join(chunks).decode('utf-8', errors='replace')\n"
        "except Exception as exc:\n"
        "    print(f'ERROR:{type(exc).__name__}:{exc}')\n"
        "    raise SystemExit(0)\n"
        "head, _, body = raw.partition('\\r\\n\\r\\n')\n"
        "status = None\n"
        "first = head.splitlines()[0] if head else ''\n"
        "parts = first.split()\n"
        "if len(parts) >= 2 and parts[1].isdigit():\n"
        "    status = int(parts[1])\n"
        "print(f'STATUS:{status}')\n"
        "print(body)\n"
        "PY"
    )


def _direct_ip_https_command(
    ip: str,
    *,
    sni: str | None = None,
    host_header: str | None = None,
    path: str = "/get",
    timeout: int = L7_HTTP_TIMEOUT,
) -> str:
    """Send HTTPS directly to a literal IP without performing DNS resolution."""
    return (
        "python3 - <<'PY'\n"
        "import socket, ssl\n"
        f"ip = {ip!r}\n"
        f"sni = {sni!r}\n"
        f"host_header = {host_header!r}\n"
        f"path = {path!r}\n"
        f"timeout = {timeout!r}\n"
        "hdr_host = ip if host_header is None else host_header\n"
        "ctx = ssl._create_unverified_context()\n"
        "try:\n"
        "    with socket.create_connection((ip, 443), timeout=timeout) as sock:\n"
        "        wrap_kwargs = {} if sni is None else {'server_hostname': sni}\n"
        "        with ctx.wrap_socket(sock, **wrap_kwargs) as ssock:\n"
        "            req = (\n"
        "                f'GET {path} HTTP/1.1\\r\\n'\n"
        "                f'Host: {hdr_host}\\r\\n'\n"
        "                'Connection: close\\r\\n\\r\\n'\n"
        "            )\n"
        "            ssock.sendall(req.encode())\n"
        "            chunks = []\n"
        "            while True:\n"
        "                chunk = ssock.recv(4096)\n"
        "                if not chunk:\n"
        "                    break\n"
        "                chunks.append(chunk)\n"
        "    raw = b''.join(chunks).decode('utf-8', errors='replace')\n"
        "except Exception as exc:\n"
        "    print(f'ERROR:{type(exc).__name__}:{exc}')\n"
        "    raise SystemExit(0)\n"
        "head, _, body = raw.partition('\\r\\n\\r\\n')\n"
        "status = None\n"
        "first = head.splitlines()[0] if head else ''\n"
        "parts = first.split()\n"
        "if len(parts) >= 2 and parts[1].isdigit():\n"
        "    status = int(parts[1])\n"
        "print(f'STATUS:{status}')\n"
        "print(body)\n"
        "PY"
    )


def _parse_resolved_ip(result) -> str:
    for line in result.stdout.splitlines():
        if line.startswith("RESOLVED:"):
            ip = line.split(":", 1)[1].strip()
            if ip:
                return ip
    raise AssertionError(
        f"expected RESOLVED:<ip> line; stdout={result.stdout!r} stderr={result.stderr!r}"
    )


def _learn_then_other_identity_command(host: str, other: str, timeout: int) -> str:
    """Resolve *host*, then HTTPS to that IP with a different SNI and Host."""
    return _learn_then_https_command(
        host,
        sni=other,
        host_header=other,
        path="/headers",
        timeout=timeout,
    )


def _learn_named_host(sdk_sandbox, sdk_e2e_config) -> None:
    result = sdk_sandbox.run_command(
        http_json_command(
            f"https://{HTTPBUN_HOST}/headers",
            timeout=L7_HTTP_TIMEOUT,
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    status, body = _parse_status_and_body(result)
    assert status == 200, (
        f"named L7 host should stay allowed; status={status} body={body[:200]!r}"
    )


@pytest.mark.sandbox_create_options(
    allow_internet_access=True,
    network={
        "rules": [
            _https_rule("allow_httpbun", host=HTTPBUN_HOST, allow=True),
        ],
    },
)
def test_shared_ip_other_identity_follows_l3_allow(sdk_sandbox, sdk_e2e_config):
    """After the named host is learned, another identity keeps L3 allow."""
    _learn_named_host(sdk_sandbox, sdk_e2e_config)

    unmatched = sdk_sandbox.run_command(
        http_json_command(
            f"https://{HTTPBUN_HOST}/get",
            timeout=L7_HTTP_TIMEOUT,
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    status, body = _parse_status_and_body(unmatched)
    assert status == 200, (
        "named host with no path constraint should still match the L7 allow rule; "
        f"status={status} body={body[:200]!r}"
    )

    other = sdk_sandbox.run_command(
        _learn_then_other_identity_command(
            HTTPBUN_HOST, OTHER_IDENTITY, L7_HTTP_TIMEOUT
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    status, body = _parse_status_and_body(other)
    assert not _is_cubeegress_deny(status, body), (
        "unnamed identity on the shared IP should follow L3 allow, "
        f"not CubeEgress deny; status={status} body={body[:200]!r}"
    )


@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={
        "rules": [
            _https_rule(
                "allow_httpbun_headers",
                host=HTTPBUN_HOST,
                allow=True,
                path="/headers",
            ),
        ],
    },
)
def test_shared_ip_other_identity_follows_l3_deny(sdk_sandbox, sdk_e2e_config):
    """When L3 would deny, an unnamed identity on the shared IP stays denied."""
    allowed = sdk_sandbox.run_command(
        http_json_command(
            f"https://{HTTPBUN_HOST}/headers",
            timeout=L7_HTTP_TIMEOUT,
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    status, body = _parse_status_and_body(allowed)
    assert status == 200, (
        f"named L7 host should stay allowed; status={status} body={body[:200]!r}"
    )

    unmatched = sdk_sandbox.run_command(
        http_json_command(
            f"https://{HTTPBUN_HOST}/get",
            timeout=L7_HTTP_TIMEOUT,
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    status, body = _parse_status_and_body(unmatched)
    assert status == 403, (
        "named L7 host must stay on the L7 path and not fall back to L3; "
        f"status={status} body={body[:200]!r}"
    )

    other = sdk_sandbox.run_command(
        _learn_then_other_identity_command(
            HTTPBUN_HOST, OTHER_IDENTITY, L7_HTTP_TIMEOUT
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    status, body = _parse_status_and_body(other)
    assert _is_cubeegress_deny(status, body), (
        "unnamed identity should be denied when L3 would not SNAT; "
        f"status={status} body={body[:200]!r}"
    )


@pytest.mark.sandbox_create_options(
    allow_internet_access=True,
    network={
        "rules": [
            _https_rule(
                "deny_httpbun_get",
                host=HTTPBUN_HOST,
                allow=False,
                path="/get",
            ),
            _https_rule(
                "allow_httpbun_headers",
                host=HTTPBUN_HOST,
                allow=True,
                path="/headers",
            ),
        ],
    },
)
def test_shared_ip_trailing_dot_host_sni_matches_l7_rule(
    sdk_sandbox, sdk_e2e_config
):
    """Trailing-dot SNI and Host still match L7 rules and must not bypass via l3_fallback (#3008)."""
    _learn_named_host(sdk_sandbox, sdk_e2e_config)
    trailing_dot = f"{HTTPBUN_HOST}."

    denied = sdk_sandbox.run_command(
        _learn_then_https_command(
            HTTPBUN_HOST,
            sni=trailing_dot,
            host_header=trailing_dot,
            path="/get",
            timeout=L7_HTTP_TIMEOUT,
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    status, body = _parse_status_and_body(denied)
    assert _is_cubeegress_deny(status, body), (
        "trailing-dot SNI/Host on denied path must stay on L7 deny and not "
        f"bypass via l3_fallback; status={status} body={body[:200]!r}"
    )

    allowed_host_dot = sdk_sandbox.run_command(
        _learn_then_https_command(
            HTTPBUN_HOST,
            sni=HTTPBUN_HOST,
            host_header=trailing_dot,
            path="/headers",
            timeout=L7_HTTP_TIMEOUT,
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    status, body = _parse_status_and_body(allowed_host_dot)
    assert status == 200, (
        "trailing-dot Host on allowed path should still match L7 allow rule; "
        f"status={status} body={body[:200]!r}"
    )

    # Trailing-dot SNI also matches the normalized L7 allow rule and is not
    # rejected by CubeEgress (403); upstream TLS SAN verification may return
    # 200 or 502 because proxy_ssl_name forwards the raw SNI.
    allowed_sni_dot = sdk_sandbox.run_command(
        _learn_then_https_command(
            HTTPBUN_HOST,
            sni=trailing_dot,
            host_header=trailing_dot,
            path="/headers",
            timeout=L7_HTTP_TIMEOUT,
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    status, body = _parse_status_and_body(allowed_sni_dot)
    assert not _is_cubeegress_deny(status, body), (
        "trailing-dot SNI on allowed path should match L7 allow rule and not "
        f"be denied by CubeEgress; status={status} body={body[:200]!r}"
    )


@pytest.mark.sandbox_create_options(
    allow_internet_access=True,
    network={
        "rules": [
            _https_rule("allow_httpbun", host=HTTPBUN_HOST, allow=True),
            {
                "name": "allow_post_no_identity",
                "match": {
                    "scheme": "https",
                    "method": ["POST"],
                    "path": "/post",
                },
                "action": {"allow": True},
            },
        ],
    },
)
def test_shared_ip_rule_omitting_host_and_sni_falls_back_to_l3(
    sdk_sandbox, sdk_e2e_config
):
    """A rule omitting both host and sni does not mark unnamed identities as L7 targets (#3008)."""
    _learn_named_host(sdk_sandbox, sdk_e2e_config)

    other = sdk_sandbox.run_command(
        _learn_then_other_identity_command(
            HTTPBUN_HOST, OTHER_IDENTITY, L7_HTTP_TIMEOUT
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    status, body = _parse_status_and_body(other)
    assert not _is_cubeegress_deny(status, body), (
        "unnamed identity should follow L3 allow even when another rule omits "
        f"both host and sni; status={status} body={body[:200]!r}"
    )


@pytest.mark.sandbox_create_options(
    allow_internet_access=True,
    network={
        "rules": [
            _https_rule(
                "allow_httpbun_headers",
                host=HTTPBUN_HOST,
                allow=True,
                path="/headers",
            ),
        ],
    },
)
def test_shared_ip_direct_literal_ip_fallback_vs_named_ip(
    sdk_sandbox, sdk_backend, sdk_e2e_config
):
    """Direct literal-IP HTTPS follows L3 fallback unless a rule explicitly names that IP (#3008)."""
    _learn_named_host(sdk_sandbox, sdk_e2e_config)

    direct = sdk_sandbox.run_command(
        _learn_then_https_command(
            HTTPBUN_HOST,
            sni=None,
            host_header=None,
            path="/get",
            timeout=L7_HTTP_TIMEOUT,
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    status, body = _parse_status_and_body(direct)
    assert not _is_cubeegress_deny(status, body), (
        "direct literal-IP HTTPS when rules name only a domain should follow "
        f"L3 allow, not CubeEgress 403; status={status} body={body[:200]!r}"
    )
    resolved_ip = _parse_resolved_ip(direct)

    named_ip_sandbox = None
    cleanup_errors: list[str] = []
    try:
        named_ip_sandbox = create_adapter_with_capacity_retry(
            sdk_backend,
            sdk_e2e_config,
            metadata={
                "test_suite": "sdk_compat",
                "test_backend": sdk_backend,
                "test_case": "shared_ip_named_literal_ip",
            },
            create_options={
                "allow_internet_access": True,
                "network": {
                    "rules": [
                        {
                            "name": "allow_literal_ip_headers",
                            "match": {
                                "scheme": "https",
                                "host": resolved_ip,
                                "path": "/headers",
                            },
                            "action": {"allow": True},
                        },
                    ],
                },
            },
        )
        named_unmatched = named_ip_sandbox.run_command(
            _direct_ip_https_command(
                resolved_ip,
                sni=None,
                host_header=resolved_ip,
                path="/get",
                timeout=L7_HTTP_TIMEOUT,
            ),
            timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
        )
        status, body = _parse_status_and_body(named_unmatched)
        assert _is_cubeegress_deny(status, body), (
            "unmatched path to an explicitly named literal IP must stay on L7 "
            f"and return CubeEgress 403; ip={resolved_ip} status={status} body={body[:200]!r}"
        )
    finally:
        if named_ip_sandbox is not None:
            cleanup_errors.extend(safe_kill(named_ip_sandbox, sdk_e2e_config))
    assert not cleanup_errors, f"named-IP sandbox cleanup failed: {cleanup_errors!r}"


@pytest.mark.requires_capability(NETWORK_DNS_ALLOW)
@pytest.mark.sandbox_create_options(
    allow_internet_access=True,
    network={
        "rules": [
            {
                "name": "catch_all_https_headers",
                "match": {
                    "scheme": "https",
                    "sni": "*",
                    "host": "*",
                    "path": "/headers",
                },
                "action": {"allow": True},
            },
        ],
    },
)
def test_shared_ip_catch_all_disables_l3_fallback(sdk_sandbox, sdk_e2e_config):
    """Catch-all '*' marks every identity as an L7 target and disables L3 fallback (#3008)."""
    _learn_named_host(sdk_sandbox, sdk_e2e_config)

    unmatched_named = sdk_sandbox.run_command(
        http_json_command(
            f"https://{HTTPBUN_HOST}/get",
            timeout=L7_HTTP_TIMEOUT,
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    status, body = _parse_status_and_body(unmatched_named)
    assert _is_cubeegress_deny(status, body), (
        "unmatched path under catch-all '*' must return CubeEgress 403 even "
        f"when allow_internet_access=True; status={status} body={body[:200]!r}"
    )

    unmatched_other = sdk_sandbox.run_command(
        _learn_then_https_command(
            HTTPBUN_HOST,
            sni=OTHER_IDENTITY,
            host_header=OTHER_IDENTITY,
            path="/get",
            timeout=L7_HTTP_TIMEOUT,
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    status, body = _parse_status_and_body(unmatched_other)
    assert _is_cubeegress_deny(status, body), (
        "another identity on the learned IP must also return CubeEgress 403 "
        f"under catch-all '*'; status={status} body={body[:200]!r}"
    )
