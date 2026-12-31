# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Pause/resume must restore create-time network policy (egress + public access)."""

from __future__ import annotations

import json
import os

import pytest

from framework.assertions import assert_command_ok
from framework.capabilities import (
    FORK,
    NETWORK_ALLOW_DENY,
    NETWORK_DNS_ALLOW,
    NETWORK_L7_EGRESS,
    NETWORK_PORT_SCOPED,
    NETWORK_PUBLIC_ACCESS,
    PAUSE_RESUME,
    ROLLBACK_CLONE,
)
from framework.cleanup import delete_snapshot_after_runtime_release, safe_kill
from framework.l7_egress import (
    L7_HTTP_TIMEOUT,
    http_json_command,
    l7_command_timeout,
)
from framework.lifecycle import (
    wait_until_data_plane_ready,
    wait_until_paused,
    wait_until_running,
)
from framework.network_probe import (
    ALTERNATE_TCP_TARGET_IP,
    TCP_TARGET_IP,
    TRAFFIC_ACCESS_TOKEN_HEADERS,
    assert_forbidden,
    assert_public_response,
    assert_tcp_blocked,
    assert_tcp_reachable,
    get_public_url,
    public_url,
    tcp_probe_command,
    wait_for_public_response,
)

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.lifecycle,
    pytest.mark.network,
    pytest.mark.p1,
    pytest.mark.requires_internet,
    pytest.mark.requires_capability(PAUSE_RESUME),
]


def _pause_and_resume(sdk_sandbox, sdk_e2e_config):
    sdk_sandbox.pause(timeout=sdk_e2e_config.default_timeout)
    wait_until_paused(sdk_sandbox, timeout=sdk_e2e_config.default_timeout)
    resumed = sdk_sandbox.resume_or_connect(timeout=sdk_e2e_config.default_timeout)
    wait_until_running(resumed, timeout=sdk_e2e_config.default_timeout)
    wait_until_data_plane_ready(
        resumed,
        timeout=sdk_e2e_config.default_timeout,
        command_timeout=sdk_e2e_config.command_timeout,
    )
    return resumed


@pytest.mark.requires_capability(NETWORK_PUBLIC_ACCESS)
@pytest.mark.sandbox_create_options(allow_internet_access=False)
def test_pause_resume_keeps_allow_internet_access_false(sdk_sandbox, sdk_e2e_config):
    before = sdk_sandbox.run_command(
        tcp_probe_command(timeout=sdk_e2e_config.network_probe_timeout),
        timeout=sdk_e2e_config.command_timeout,
    )
    assert_tcp_blocked(before, TCP_TARGET_IP)

    resumed = _pause_and_resume(sdk_sandbox, sdk_e2e_config)
    try:
        after = resumed.run_command(
            tcp_probe_command(timeout=sdk_e2e_config.network_probe_timeout),
            timeout=sdk_e2e_config.command_timeout,
        )
        assert_tcp_blocked(after, TCP_TARGET_IP)
    finally:
        resumed.close()


@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.sandbox_create_options(
    network={
        "deny_out": ["0.0.0.0/0"],
    },
)
def test_pause_resume_keeps_deny_out_all(sdk_sandbox, sdk_e2e_config):
    before = sdk_sandbox.run_command(
        tcp_probe_command(timeout=sdk_e2e_config.network_probe_timeout),
        timeout=sdk_e2e_config.command_timeout,
    )
    assert_tcp_blocked(before, TCP_TARGET_IP)

    resumed = _pause_and_resume(sdk_sandbox, sdk_e2e_config)
    try:
        after = resumed.run_command(
            tcp_probe_command(timeout=sdk_e2e_config.network_probe_timeout),
            timeout=sdk_e2e_config.command_timeout,
        )
        assert_tcp_blocked(after, TCP_TARGET_IP)
    finally:
        resumed.close()


@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.requires_capability(NETWORK_PUBLIC_ACCESS)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={"allow_out": [TCP_TARGET_IP]},
)
def test_pause_resume_keeps_allow_out_allowlist(sdk_sandbox, sdk_e2e_config):
    allowed = sdk_sandbox.run_command(
        tcp_probe_command(TCP_TARGET_IP, timeout=sdk_e2e_config.network_probe_timeout),
        timeout=sdk_e2e_config.command_timeout,
    )
    assert_tcp_reachable(allowed, TCP_TARGET_IP)

    resumed = _pause_and_resume(sdk_sandbox, sdk_e2e_config)
    try:
        still_allowed = resumed.run_command(
            tcp_probe_command(
                TCP_TARGET_IP,
                timeout=sdk_e2e_config.network_probe_timeout,
            ),
            timeout=sdk_e2e_config.command_timeout,
        )
        assert_tcp_reachable(still_allowed, TCP_TARGET_IP)

        still_blocked = resumed.run_command(
            tcp_probe_command(
                ALTERNATE_TCP_TARGET_IP,
                timeout=sdk_e2e_config.network_probe_timeout,
            ),
            timeout=sdk_e2e_config.command_timeout,
        )
        assert_tcp_blocked(still_blocked, ALTERNATE_TCP_TARGET_IP)
    finally:
        resumed.close()


@pytest.mark.requires_capability(NETWORK_PUBLIC_ACCESS)
@pytest.mark.requires_cubeproxy
@pytest.mark.sandbox_create_options(network={"allow_public_traffic": False})
def test_pause_resume_keeps_restricted_public_access_token(sdk_sandbox, sdk_e2e_config):
    token = sdk_sandbox.traffic_access_token()
    assert token, "restricted public access should issue a traffic token"
    url = public_url(sdk_sandbox)

    assert_forbidden(get_public_url(url), "missing traffic token before pause")
    before = wait_for_public_response(
        url,
        headers={TRAFFIC_ACCESS_TOKEN_HEADERS[0]: token},
    )
    assert_public_response(before)

    # Restricted public access also gates envd behind the traffic token, so do
    # not use the command-based data-plane probe from `_pause_and_resume`.
    sdk_sandbox.pause(timeout=sdk_e2e_config.default_timeout)
    wait_until_paused(sdk_sandbox, timeout=sdk_e2e_config.default_timeout)
    resumed = sdk_sandbox.resume_or_connect(timeout=sdk_e2e_config.default_timeout)
    wait_until_running(resumed, timeout=sdk_e2e_config.default_timeout)
    try:
        # Host/proxy path may change after resume; rebuild the public URL from
        # the resumed adapter so CubeProxy HostIP rewrite is covered.
        resumed_url = public_url(resumed)
        resumed_token = resumed.traffic_access_token() or token

        assert_forbidden(
            get_public_url(resumed_url),
            "missing traffic token after resume",
        )
        for header_name in TRAFFIC_ACCESS_TOKEN_HEADERS:
            assert_forbidden(
                get_public_url(
                    resumed_url,
                    headers={header_name: "invalid-token"},
                ),
                f"invalid traffic token in {header_name} after resume",
            )

        for header_name in TRAFFIC_ACCESS_TOKEN_HEADERS:
            response = wait_for_public_response(
                resumed_url,
                headers={header_name: resumed_token},
            )
            assert_public_response(response)
    finally:
        resumed.close()


_HTTPBUN_HOST = os.environ.get("SDK_E2E_L7_ECHO_HOST", "httpbun.com")
_PAUSE_INJECT_HEADER = "X-Cube-E2E-Pause-Inject"
_PAUSE_INJECT_SECRET = "e2e-pause-inject-secret-not-a-real-key"
_PORT_SCOPED_DOMAIN = os.environ.get("SDK_E2E_DNS_ALLOW_DOMAIN", "example.com")
_PORT_SCOPED_ALLOW_PORT = int(os.environ.get("SDK_E2E_DNS_ALLOW_TCP_PORT", "443"))
_PORT_SCOPED_BLOCK_PORT = int(
    os.environ.get("SDK_E2E_PORT_SCOPED_DOMAIN_OTHER_PORT", "80")
)


def _https_rule(
    name: str,
    *,
    host: str,
    allow: bool,
    path: str | None = None,
    method: list[str] | None = None,
    inject: list[dict] | None = None,
) -> dict:
    match: dict = {"scheme": "https", "sni": host, "host": host}
    if path is not None:
        match["path"] = path
    if method is not None:
        match["method"] = method
    action: dict = {"allow": allow}
    if inject is not None:
        action["inject"] = inject
    return {"name": name, "match": match, "action": action}


def _parse_l7_status_and_body(result) -> tuple[int, str]:
    assert_command_ok(result)
    text = result.stdout
    assert not text.startswith("ERROR:"), (
        f"HTTPS request failed inside sandbox; stdout={text!r} stderr={result.stderr!r}"
    )
    lines = text.splitlines()
    assert lines and lines[0].startswith("STATUS:"), (
        f"expected STATUS: line; stdout={text!r} stderr={result.stderr!r}"
    )
    return int(lines[0].split(":", 1)[1]), "\n".join(lines[1:])


def _header_ci(headers: dict[str, str], name: str) -> str | None:
    want = name.lower()
    for key, value in headers.items():
        if key.lower() == want:
            return value
    return None


def _assert_l7_inject_and_deny(adapter, sdk_e2e_config, *, phase: str) -> None:
    allowed = adapter.run_command(
        http_json_command(
            f"https://{_HTTPBUN_HOST}/headers",
            timeout=L7_HTTP_TIMEOUT,
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    status, body = _parse_l7_status_and_body(allowed)
    assert status == 200, (
        f"expected 200 on /headers {phase}; status={status} body={body[:200]!r}"
    )
    try:
        data = json.loads(body)
    except json.JSONDecodeError as exc:
        raise AssertionError(
            f"httpbun response was not JSON {phase}; status={status} body={body[:200]!r}: {exc}"
        ) from exc
    raw_headers = data.get("headers") or data
    assert isinstance(raw_headers, dict), (
        f"unexpected httpbun body {phase}; body={body[:200]!r}"
    )
    headers = {str(k): str(v) for k, v in raw_headers.items()}
    assert _header_ci(headers, _PAUSE_INJECT_HEADER) == _PAUSE_INJECT_SECRET, (
        f"injected header {_PAUSE_INJECT_HEADER!r} missing or wrong {phase}; headers={headers!r}"
    )

    denied = adapter.run_command(
        http_json_command(
            f"https://{_HTTPBUN_HOST}/get",
            timeout=L7_HTTP_TIMEOUT,
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    status, body = _parse_l7_status_and_body(denied)
    assert status == 403, (
        f"expected 403 on /get {phase}; status={status} body={body[:200]!r}"
    )


def _resolve_domain_ipv4(adapter, sdk_e2e_config, host: str) -> str:
    result = adapter.run_command(
        "python3 - <<'PY'\n"
        "import socket, time\n"
        f"host = {host!r}\n"
        "for attempt in range(3):\n"
        "    try:\n"
        "        infos = socket.getaddrinfo(host, None, socket.AF_INET, socket.SOCK_STREAM)\n"
        "        print('RESOLVED:' + infos[0][4][0])\n"
        "        break\n"
        "    except Exception as exc:\n"
        "        if attempt == 2:\n"
        "            print(f'ERROR:{type(exc).__name__}:{exc}')\n"
        "        else:\n"
        "            time.sleep(min(2 ** attempt, 5))\n"
        "PY",
        timeout=sdk_e2e_config.command_timeout,
    )
    assert_command_ok(result)
    for line in result.stdout.splitlines():
        if line.startswith("RESOLVED:"):
            ip = line.split(":", 1)[1].strip()
            if ip:
                return ip
    raise AssertionError(
        f"{host} DNS resolve failed inside sandbox; "
        f"stdout={result.stdout!r} stderr={result.stderr!r}"
    )


def _assert_domain_port_scoped(adapter, sdk_e2e_config) -> None:
    ip = _resolve_domain_ipv4(adapter, sdk_e2e_config, _PORT_SCOPED_DOMAIN)
    allowed = adapter.run_command(
        tcp_probe_command(
            ip,
            port=_PORT_SCOPED_ALLOW_PORT,
            timeout=sdk_e2e_config.network_probe_timeout,
        ),
        timeout=sdk_e2e_config.command_timeout,
    )
    assert_tcp_reachable(allowed, ip, _PORT_SCOPED_ALLOW_PORT)

    blocked = adapter.run_command(
        tcp_probe_command(
            ip,
            port=_PORT_SCOPED_BLOCK_PORT,
            timeout=sdk_e2e_config.network_probe_timeout,
        ),
        timeout=sdk_e2e_config.command_timeout,
    )
    assert_tcp_blocked(blocked, ip, _PORT_SCOPED_BLOCK_PORT)


@pytest.mark.requires_capability(NETWORK_L7_EGRESS)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={
        "rules": [
            _https_rule(
                "allow_headers_with_inject",
                host=_HTTPBUN_HOST,
                allow=True,
                path="/headers",
                method=["GET"],
                inject=[
                    {
                        "header": _PAUSE_INJECT_HEADER,
                        "secret": _PAUSE_INJECT_SECRET,
                    }
                ],
            ),
            _https_rule(
                "deny_get",
                host=_HTTPBUN_HOST,
                allow=False,
                path="/get",
                method=["GET"],
            ),
        ],
    },
)
def test_pause_resume_keeps_l7_rules_and_credential_injection(
    sdk_sandbox, sdk_e2e_config
):
    """Pause/resume preserves CubeEgress L7 allow/deny rules and header injection."""
    _assert_l7_inject_and_deny(sdk_sandbox, sdk_e2e_config, phase="before pause")

    resumed = _pause_and_resume(sdk_sandbox, sdk_e2e_config)
    try:
        _assert_l7_inject_and_deny(resumed, sdk_e2e_config, phase="after resume")
    finally:
        resumed.close()


@pytest.mark.requires_capability(NETWORK_DNS_ALLOW)
@pytest.mark.requires_capability(NETWORK_PORT_SCOPED)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={
        "allow_out": [f"{_PORT_SCOPED_DOMAIN}:{_PORT_SCOPED_ALLOW_PORT}:tcp"],
        "deny_out": ["0.0.0.0/0"],
    },
)
def test_pause_resume_keeps_domain_and_port_scoped_allow_out(
    sdk_sandbox, sdk_e2e_config
):
    """Pause/resume restores domain + port-scoped allow_out entries."""
    _assert_domain_port_scoped(sdk_sandbox, sdk_e2e_config)

    resumed = _pause_and_resume(sdk_sandbox, sdk_e2e_config)
    try:
        _assert_domain_port_scoped(resumed, sdk_e2e_config)
    finally:
        resumed.close()


@pytest.mark.requires_capability(ROLLBACK_CLONE)
@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={"allow_out": [TCP_TARGET_IP]},
)
def test_rollback_keeps_network_policy(sdk_sandbox, sdk_e2e_config):
    """Rolling back to a snapshot preserves the sandbox's network allow_out policy."""
    snapshot_id = None
    cleanup_errors: list[str] = []
    cleanup_error = None
    try:
        snapshot_id = sdk_sandbox.create_snapshot()

        before_allowed = sdk_sandbox.run_command(
            tcp_probe_command(
                TCP_TARGET_IP, timeout=sdk_e2e_config.network_probe_timeout
            ),
            timeout=sdk_e2e_config.command_timeout,
        )
        assert_tcp_reachable(before_allowed, TCP_TARGET_IP)

        before_blocked = sdk_sandbox.run_command(
            tcp_probe_command(
                ALTERNATE_TCP_TARGET_IP,
                timeout=sdk_e2e_config.network_probe_timeout,
            ),
            timeout=sdk_e2e_config.command_timeout,
        )
        assert_tcp_blocked(before_blocked, ALTERNATE_TCP_TARGET_IP)

        response = sdk_sandbox.rollback(snapshot_id)
        assert response.get("sandboxID") == sdk_sandbox.sandbox_id, (
            f"rollback response has unexpected sandbox: {response!r}"
        )
        assert response.get("snapshotID") == snapshot_id, (
            f"rollback response has unexpected snapshot: {response!r}"
        )
        wait_until_running(sdk_sandbox, timeout=sdk_e2e_config.default_timeout)
        wait_until_data_plane_ready(
            sdk_sandbox,
            timeout=sdk_e2e_config.default_timeout,
            command_timeout=sdk_e2e_config.command_timeout,
        )

        after_allowed = sdk_sandbox.run_command(
            tcp_probe_command(
                TCP_TARGET_IP, timeout=sdk_e2e_config.network_probe_timeout
            ),
            timeout=sdk_e2e_config.command_timeout,
        )
        assert_tcp_reachable(after_allowed, TCP_TARGET_IP)

        after_blocked = sdk_sandbox.run_command(
            tcp_probe_command(
                ALTERNATE_TCP_TARGET_IP,
                timeout=sdk_e2e_config.network_probe_timeout,
            ),
            timeout=sdk_e2e_config.command_timeout,
        )
        assert_tcp_blocked(after_blocked, ALTERNATE_TCP_TARGET_IP)
    finally:
        cleanup_errors.extend(safe_kill(sdk_sandbox, sdk_e2e_config))
        if snapshot_id:
            try:
                delete_snapshot_after_runtime_release(
                    sdk_sandbox,
                    snapshot_id,
                    timeout=sdk_e2e_config.default_timeout,
                )
            except Exception as exc:  # noqa: BLE001 - do not mask the test failure
                cleanup_error = exc
    assert not cleanup_errors, f"sandbox cleanup failed: {cleanup_errors!r}"
    assert cleanup_error is None, (
        f"snapshot cleanup failed for {snapshot_id}: {cleanup_error}"
    )


@pytest.mark.requires_capability(FORK)
@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={"allow_out": [TCP_TARGET_IP]},
)
def test_fork_inherits_network_policy(sdk_sandbox, sdk_e2e_config):
    """A forked child sandbox inherits the parent's allow_out egress policy."""
    forks: list = []
    cleanup_errors: list[str] = []
    try:
        results = sdk_sandbox.fork(count=1)
        assert len(results) == 1, f"expected 1 fork result, got {len(results)}"
        fork, err = results[0]
        assert err is None, f"fork failed: {err!r}"
        assert fork is not None
        forks.append(fork)

        wait_until_running(fork, timeout=sdk_e2e_config.default_timeout)
        wait_until_data_plane_ready(
            fork,
            timeout=sdk_e2e_config.default_timeout,
            command_timeout=sdk_e2e_config.command_timeout,
        )

        allowed = fork.run_command(
            tcp_probe_command(
                TCP_TARGET_IP, timeout=sdk_e2e_config.network_probe_timeout
            ),
            timeout=sdk_e2e_config.command_timeout,
        )
        assert_tcp_reachable(allowed, TCP_TARGET_IP)

        blocked = fork.run_command(
            tcp_probe_command(
                ALTERNATE_TCP_TARGET_IP,
                timeout=sdk_e2e_config.network_probe_timeout,
            ),
            timeout=sdk_e2e_config.command_timeout,
        )
        assert_tcp_blocked(blocked, ALTERNATE_TCP_TARGET_IP)
    finally:
        for fork in forks:
            cleanup_errors.extend(safe_kill(fork, sdk_e2e_config))
        cleanup_errors.extend(safe_kill(sdk_sandbox, sdk_e2e_config))
    assert not cleanup_errors, f"sandbox cleanup failed: {cleanup_errors!r}"
