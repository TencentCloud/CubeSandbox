# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Domain allow_out under static L7 port steering (exact and leading ``*.`` wildcard)."""

from __future__ import annotations

import os

import pytest
from framework.assertions import assert_command_ok
from framework.capabilities import NETWORK_DNS_ALLOW
from framework.l7_egress import (
    ALLOWED_DOMAIN,
    BLOCKED_DOMAIN,
    DOMAIN_PORT,
    DOMAIN_SCHEME,
    L7_ATTEMPTS,
    L7_HTTP_TIMEOUT,
    assert_domain_blocked,
    domain_grant,
    domain_url,
    l7_command_timeout,
    resolve_ipv4_script,
)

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


def _assert_domain_reachable(sandbox, config, host: str) -> None:
    """Check IPv4 resolution and the L7 verdict; TCP alone only reaches the proxy."""
    timeout = max(config.network_probe_timeout, L7_HTTP_TIMEOUT)
    result = sandbox.run_command(
        f"""python3 - <<'PY'
import ssl, urllib.error, urllib.request
{resolve_ipv4_script(host, DOMAIN_PORT)}
ctx = ssl._create_unverified_context()
for attempt in range({L7_ATTEMPTS}):
    try:
        req = urllib.request.Request({domain_url(host)!r}, headers={{'User-Agent': 'curl/8.0'}})
        with urllib.request.urlopen(req, context=ctx, timeout={timeout!r}) as resp:
            print(f'PROBE:STATUS:{{resp.status}}')
        break
    except urllib.error.HTTPError as exc:
        exc.close()
        if exc.code not in (502, 504) or attempt + 1 == {L7_ATTEMPTS}:
            print(f'PROBE:STATUS:{{exc.code}}')
            break
    except Exception as exc:
        if attempt + 1 == {L7_ATTEMPTS}:
            print(f'PROBE:ERROR:{{type(exc).__name__}}:{{exc}}')
            break
    time.sleep(min(2 ** attempt, 5))
PY""",
        timeout=l7_command_timeout(config.command_timeout, request_timeout=timeout),
    )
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
    _assert_domain_reachable(sdk_sandbox, sdk_e2e_config, ALLOWED_DOMAIN)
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
    assert_domain_blocked(sdk_sandbox, sdk_e2e_config, ALLOWED_DOMAIN, DOMAIN_PORT, scheme=DOMAIN_SCHEME)
    _assert_domain_reachable(sdk_sandbox, sdk_e2e_config, WILDCARD_SUBDOMAIN)
    assert_domain_blocked(sdk_sandbox, sdk_e2e_config, BLOCKED_DOMAIN, DOMAIN_PORT, scheme=DOMAIN_SCHEME)
