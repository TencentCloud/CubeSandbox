# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Domain allow_out under static L7 port steering (exact and leading ``*.`` wildcard)."""

from __future__ import annotations

import os

import pytest
from framework.assertions import assert_command_ok
from framework.capabilities import NETWORK_DNS_ALLOW
from framework.l7_egress import (
    BLOCKED_DOMAIN,
    DOMAIN_PORT,
    DOMAIN_SCHEME,
    L7_HTTP_TIMEOUT,
    assert_domain_blocked,
    domain_grant,
    domain_url,
    l7_command_timeout,
)

ALLOWED_DOMAIN = os.environ.get("SDK_E2E_DNS_ALLOW_DOMAIN", "example.com")
ALLOWED_WILDCARD = os.environ.get("SDK_E2E_DNS_ALLOW_WILDCARD", "*.example.com")
WILDCARD_SUBDOMAIN = os.environ.get(
    "SDK_E2E_DNS_ALLOW_WILDCARD_SUBDOMAIN",
    "www.example.com",
)

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.network,
    pytest.mark.p1,
    pytest.mark.requires_internet,
    pytest.mark.requires_capability(NETWORK_DNS_ALLOW),
]


def _resolve_and_l7_probe_command(
    host: str,
    timeout: int,
    *,
    resolve_attempts: int = 3,
    request_attempts: int = 1,
) -> str:
    """Resolve *host*, print addrs, then send a real HTTP/HTTPS request carrying SNI/Host.

    Under static L7 port steering, configured ports are TPROXY'd to CubeEgress
    before TLS ClientHello / HTTP parsing, so a bare TCP ``connect_ex`` would
    succeed against the transparent proxy socket even for blocked domains.
    Enforcing domain policy requires probing at the TLS/HTTP layer (SNI or Host).
    """
    return (
        "python3 - <<'PY'\n"
        "import socket, ssl, time, urllib.error, urllib.request\n"
        f"host = {host!r}\n"
        f"port = {DOMAIN_PORT!r}\n"
        f"url = {domain_url(host)!r}\n"
        f"timeout = {timeout!r}\n"
        f"resolve_attempts = {resolve_attempts!r}\n"
        f"request_attempts = {request_attempts!r}\n"
        "infos = None\n"
        "last = None\n"
        "for attempt in range(resolve_attempts):\n"
        "    try:\n"
        "        infos = socket.getaddrinfo(host, port, socket.AF_INET, socket.SOCK_STREAM)\n"
        "        break\n"
        "    except Exception as exc:\n"
        "        last = exc\n"
        "        if attempt + 1 < resolve_attempts:\n"
        "            time.sleep(min(2 ** attempt, 5))\n"
        "if infos is None:\n"
        "    print(f'RESOLVE:ERROR:{type(last).__name__}:{last}')\n"
        "    raise SystemExit(0)\n"
        "addrs = [sockaddr[0] for family, _, _, _, sockaddr in infos if family == socket.AF_INET]\n"
        "print('RESOLVED:' + ','.join(dict.fromkeys(addrs)))\n"
        "if not addrs:\n"
        "    print('PROBE:ERROR:no_ipv4')\n"
        "    raise SystemExit(0)\n"
        "ctx = ssl._create_unverified_context()\n"
        "req_err = None\n"
        "for attempt in range(request_attempts):\n"
        "    try:\n"
        "        req = urllib.request.Request(url, method='GET', headers={'User-Agent': 'curl/8.0'})\n"
        "        with urllib.request.urlopen(req, context=ctx, timeout=timeout) as resp:\n"
        "            print(f'PROBE:STATUS:{resp.status}')\n"
        "        break\n"
        "    except urllib.error.HTTPError as exc:\n"
        "        if exc.code in (502, 504) and attempt + 1 < request_attempts:\n"
        "            exc.close()\n"
        "            time.sleep(min(2 ** attempt, 5))\n"
        "            continue\n"
        "        print(f'PROBE:STATUS:{exc.code}')\n"
        "        break\n"
        "    except Exception as exc:\n"
        "        req_err = exc\n"
        "        if attempt + 1 < request_attempts:\n"
        "            time.sleep(min(2 ** attempt, 5))\n"
        "else:\n"
        "    print(f'PROBE:ERROR:{type(req_err).__name__}:{req_err}')\n"
        "PY"
    )


def _assert_domain_reachable(result, host: str) -> None:
    assert_command_ok(result)
    lines = [line.strip() for line in result.stdout.splitlines() if line.strip()]
    resolve_err = next((line for line in lines if line.startswith("RESOLVE:ERROR:")), "")
    assert not resolve_err, (
        f"{host} DNS resolve failed inside sandbox (not a policy verdict); "
        f"stdout={result.stdout!r} stderr={result.stderr!r}"
    )
    resolved = next((line for line in lines if line.startswith("RESOLVED:")), "")
    probe = next((line for line in lines if line.startswith("PROBE:")), "")
    assert resolved.startswith("RESOLVED:") and resolved != "RESOLVED:", (
        f"{host} should resolve inside sandbox; "
        f"stdout={result.stdout!r} stderr={result.stderr!r}"
    )
    assert probe.startswith("PROBE:STATUS:"), (
        f"{host}:{DOMAIN_PORT} should be reachable through CubeEgress; "
        f"stdout={result.stdout!r} stderr={result.stderr!r}"
    )
    status = int(probe.split(":", 2)[2])
    assert status != 403 and status < 500, (
        f"{host}:{DOMAIN_PORT} returned unexpected status {status}; "
        f"stdout={result.stdout!r} stderr={result.stderr!r}"
    )


@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={
        "allow_out": [domain_grant(ALLOWED_DOMAIN)],
        "deny_out": ["0.0.0.0/0"],
    },
)
def test_domain_allow_out_blocks_other_domains(sdk_sandbox, sdk_e2e_config):
    """Exact domain allow_out permits matching TLS SNI or HTTP Host and blocks other domains."""
    timeout = max(sdk_e2e_config.network_probe_timeout, L7_HTTP_TIMEOUT)
    allowed = sdk_sandbox.run_command(
        _resolve_and_l7_probe_command(ALLOWED_DOMAIN, timeout, request_attempts=3),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout, request_timeout=timeout),
    )
    _assert_domain_reachable(allowed, ALLOWED_DOMAIN)

    assert_domain_blocked(sdk_sandbox, sdk_e2e_config, BLOCKED_DOMAIN, DOMAIN_PORT, scheme=DOMAIN_SCHEME)


@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={
        "allow_out": [domain_grant(ALLOWED_WILDCARD)],
        "deny_out": ["0.0.0.0/0"],
    },
)
def test_wildcard_domain_allow_matches_subdomain_not_apex(sdk_sandbox, sdk_e2e_config):
    """``*.example.com`` matches subdomain; apex and unrelated domains are rejected."""
    timeout = max(sdk_e2e_config.network_probe_timeout, L7_HTTP_TIMEOUT)
    assert_domain_blocked(sdk_sandbox, sdk_e2e_config, ALLOWED_DOMAIN, DOMAIN_PORT, scheme=DOMAIN_SCHEME)

    subdomain = sdk_sandbox.run_command(
        _resolve_and_l7_probe_command(WILDCARD_SUBDOMAIN, timeout, request_attempts=3),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout, request_timeout=timeout),
    )
    _assert_domain_reachable(subdomain, WILDCARD_SUBDOMAIN)

    assert_domain_blocked(sdk_sandbox, sdk_e2e_config, BLOCKED_DOMAIN, DOMAIN_PORT, scheme=DOMAIN_SCHEME)
