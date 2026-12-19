# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""E2E coverage for static L7 port steering and cross-rule validation."""

from __future__ import annotations

import os

import pytest
from adapters import create_adapter
from framework.assertions import assert_command_ok
from framework.capabilities import (
    NETWORK_DYNAMIC_UPDATE,
    NETWORK_L7_CUSTOM_PORT,
    NETWORK_L7_EGRESS,
    capabilities_for_backend,
)
from framework.cleanup import safe_kill
from framework.config import SdkE2EConfig
from framework.l7_egress import (
    assert_http_blocked,
    is_mitm_ca_issuer,
    l7_command_timeout,
    raw_https_request_command,
    tls_issuer_command,
)

LONGER_WILDCARD_HOST = os.environ.get("SDK_E2E_L7_LONGER_WILDCARD_HOST", "docs.cloud.google.com")

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.network,
    pytest.mark.p1,
    pytest.mark.requires_capability(NETWORK_L7_EGRESS),
    pytest.mark.requires_capability(NETWORK_L7_CUSTOM_PORT),
]


def _skip_without_capabilities(backend: str) -> None:
    caps = capabilities_for_backend(backend)
    for cap in (NETWORK_L7_EGRESS, NETWORK_L7_CUSTOM_PORT):
        if cap not in caps:
            pytest.skip(f"backend {backend!r} does not support {cap}")


def _assert_create_rejected(
    sdk_backend: str,
    sdk_e2e_config: SdkE2EConfig,
    *,
    case_name: str,
    create_options: dict,
    expected_substrings: tuple[str, ...],
) -> None:
    _skip_without_capabilities(sdk_backend)
    if not sdk_e2e_config.cube_template_id:
        pytest.skip("a CubeSandbox template is required for SDK E2E create")

    adapter = None
    try:
        with pytest.raises(Exception) as exc_info:
            adapter = create_adapter(
                sdk_backend,
                sdk_e2e_config,
                metadata={
                    "test_suite": "sdk_compat",
                    "test_backend": sdk_backend,
                    "test_case": case_name,
                },
                create_options=create_options,
            )
        message = str(exc_info.value).lower()
        assert any(token in message for token in expected_substrings), (
            f"expected error mentioning one of {expected_substrings!r}; got={exc_info.value!r}"
        )
    finally:
        if adapter is not None:
            safe_kill(adapter, sdk_e2e_config)


def test_conflicting_schemes_on_same_port_rejected_at_create(
    sdk_backend: str, sdk_e2e_config: SdkE2EConfig
):
    """Two rules / allow_out entries on the same sandbox port cannot use different schemes."""
    _assert_create_rejected(
        sdk_backend,
        sdk_e2e_config,
        case_name="conflicting_port_schemes",
        create_options={
            "allow_internet_access": False,
            "network": {
                "allow_out": ["a.example.com:8443:https"],
                "rules": [
                    {
                        "name": "http_same_port",
                        "match": {"scheme": "http", "host": "b.example.com", "port": 8443},
                        "action": {"allow": True},
                    }
                ],
            },
        },
        expected_substrings=("conflict", "scheme", "8443"),
    )


STEERED_PORTS = list(range(8001, 8010))


@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={"allow_out": [f"api.example.com:{port}:http" for port in STEERED_PORTS]},
)
def test_all_nine_steered_ports_reach_http_policy(sdk_sandbox, sdk_e2e_config):
    """A 403 for an unlisted Host proves each port reached the proxy, not L4 deny-all."""
    result = sdk_sandbox.run_command(
        f"""python3 - <<'PY'
import http.client
for port in {STEERED_PORTS!r}:
    conn = http.client.HTTPConnection("203.0.113.10", port, timeout=3)
    conn.request("GET", "/", headers={{"Host": f"blocked.example.com:{{port}}"}})
    print(port, conn.getresponse().status)
    conn.close()
PY""",
        timeout=max(sdk_e2e_config.command_timeout, 35),
    )
    assert_command_ok(result)
    assert result.stdout.splitlines() == [f"{port} 403" for port in STEERED_PORTS]


@pytest.mark.requires_internet
@pytest.mark.requires_capability(NETWORK_DYNAMIC_UPDATE)
@pytest.mark.sandbox_create_options(allow_internet_access=False)
@pytest.mark.parametrize(
    ("host", "grant", "deny"),
    [
        ("www.example.com", "www.example.com", "*.example.com"),
        (LONGER_WILDCARD_HOST, None, None),
        ("www.example.com", "*.example.com", "*"),
    ],
    ids=["exact-over-wildcard", "longer-wildcard", "wildcard-over-catch-all"],
)
def test_more_specific_domain_passes_https_without_mitm(
    sdk_sandbox, sdk_e2e_config, host, grant, deny
):
    """The winning allow_out domain uses SNI passthrough even on an HTTPS rules port."""
    timeout = l7_command_timeout(sdk_e2e_config.command_timeout)
    request = raw_https_request_command(host, sni=host, host_header=host)
    if grant is None:
        labels = host.split(".")
        assert len(labels) >= 4 and all(labels), (
            "SDK_E2E_L7_LONGER_WILDCARD_HOST requires at least four non-empty DNS labels"
        )
        grant = "*." + ".".join(labels[1:])
        deny = "*." + ".".join(labels[2:])
        # Establish reachability through the same guest and proxy before
        # introducing overlapping policies. Never skip a failed baseline.
        sdk_sandbox.update_network(
            network={"allow_internet_access": False, "allow_out": [f"{host}:443:https"]}
        )
        baseline = sdk_sandbox.run_command(request, timeout=timeout)
        assert_command_ok(baseline)
        assert baseline.stdout.startswith(("STATUS:2", "STATUS:3")), (
            f"exact-grant baseline failed for {host} before wildcard comparison: "
            f"{baseline.stdout[:300]!r}; check SDK_E2E_L7_LONGER_WILDCARD_HOST"
        )

    sdk_sandbox.update_network(
        network={
            "allow_internet_access": False,
            "allow_out": [f"{grant}:443:https"],
            "rules": [
                {
                    "name": "broader_deny",
                    "match": {"scheme": "https", "sni": deny},
                    "action": {"allow": False},
                }
            ],
        }
    )
    # Do not follow redirects to another host outside the policy.
    result = sdk_sandbox.run_command(request, timeout=timeout)
    assert_command_ok(result)
    assert result.stdout.startswith(("STATUS:2", "STATUS:3")), result.stdout[:300]
    peer = sdk_sandbox.run_command(tls_issuer_command(host), timeout=timeout)
    assert_command_ok(peer)
    issuer = peer.stdout.strip()
    assert issuer.startswith("ISSUER:") and not issuer.startswith("ISSUER:ERROR:"), issuer
    assert not is_mitm_ca_issuer(issuer), issuer
    without_sni = sdk_sandbox.run_command(
        raw_https_request_command(host, host_header=host), timeout=timeout
    )
    assert_http_blocked(without_sni, f"{host} without SNI")


@pytest.mark.parametrize(
    "match", [{"host": "0.0.0.0:80"}, {"sni": "0.0.0.0"}, {"host": "0.0.0.0/32"}]
)
def test_zero_rule_target_rejected_at_create(sdk_backend, sdk_e2e_config, match):
    _assert_create_rejected(
        sdk_backend,
        sdk_e2e_config,
        case_name="zero_rule_target",
        create_options={
            "allow_internet_access": False,
            "network": {"rules": [{"name": "bad", "match": match, "action": {"allow": True}}]},
        },
        expected_substrings=("0.0.0.0",),
    )


@pytest.mark.parametrize(
    ("match", "field"),
    [
        ({"host": "192.0.2.7"}, "host"),
        ({"host": "192.0.2.7/32:443", "scheme": "https"}, "host"),
        ({"sni": "192.0.2.7", "scheme": "https"}, "sni"),
        ({"sni": "*.example.com", "scheme": "http"}, "sni"),
    ],
)
def test_incompatible_rule_identity_rejected_at_create(sdk_backend, sdk_e2e_config, match, field):
    _assert_create_rejected(
        sdk_backend,
        sdk_e2e_config,
        case_name="incompatible_rule_identity",
        create_options={
            "allow_internet_access": False,
            "network": {"rules": [{"name": "bad", "match": match, "action": {"allow": False}}]},
        },
        expected_substrings=(field,),
    )


@pytest.mark.parametrize(
    ("case_name", "network"),
    [
        ("allow_out_domain_without_deny_all", {"allow_out": ["example.com"]}),
        ("allow_out_port_domain_without_deny_all", {"allow_out": ["example.com:8443:https"]}),
    ],
)
def test_domains_require_deny_all_at_create(
    sdk_backend: str,
    sdk_e2e_config: SdkE2EConfig,
    case_name: str,
    network: dict,
):
    """Domain grants require deny-all in the create request itself."""
    _assert_create_rejected(
        sdk_backend,
        sdk_e2e_config,
        case_name=case_name,
        create_options={
            "allow_internet_access": True,
            "network": network,
        },
        expected_substrings=("0.0.0.0/0", "deny", "allow_internet_access", "public"),
    )
