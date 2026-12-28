# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Shared-IP L7 intercept must not override another identity's L3 verdict.

When one domain rule learns an address, CubeVS redirects TCP/80 and TCP/443
for that IP to CubeEgress. A request whose SNI, Host, and destination IP are
not themselves L7 targets then follows the live L3 verdict returned by the
cgroup GETSOCKOPT hook.
"""

from __future__ import annotations

import os

import pytest
from framework.assertions import assert_command_ok
from framework.capabilities import NETWORK_L7_EGRESS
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


def _learn_then_other_identity_command(host: str, other: str, timeout: int) -> str:
    """Resolve *host*, then HTTPS to that IP with a different SNI and Host."""
    return (
        "python3 - <<'PY'\n"
        "import socket, ssl, time\n"
        f"host = {host!r}\n"
        f"other = {other!r}\n"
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
        "ctx = ssl._create_unverified_context()\n"
        "try:\n"
        "    with socket.create_connection((ip, 443), timeout=timeout) as sock:\n"
        "        with ctx.wrap_socket(sock, server_hostname=other) as ssock:\n"
        "            req = (\n"
        "                f'GET /headers HTTP/1.1\\r\\n'\n"
        "                f'Host: {other}\\r\\n'\n"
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
