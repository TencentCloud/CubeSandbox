# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""E2E verification of CubeProxy E2B 502 error semantics (#2486) and metrics (#2680).

Covers:
  - Missing sandbox (random 32-hex ID) -> HTTP 502 with ``"was not found"``
    across all three HTTP routing styles (``host``, ``header``, ``path``).
  - Killed sandbox -> HTTP 502 with ``"was not found"`` across all three
    routing styles.
  - Running sandbox with an unexposed/closed port (59999) -> HTTP 502 across
    all three routing styles, distinguishing cross-node Lua JSON
    (``"port is not open"``) from same-node direct-dial upstream 502.
  - CubeProxy Prometheus metrics endpoint (``/metrics``) increments
    ``cube_proxy_request_total``, ``cube_proxy_route_cache_total``, and
    ``cube_proxy_upstream_response_seconds_count`` for ``sandbox_exec`` and
    ``sandbox_files`` traffic.
"""

from __future__ import annotations

import json
import os
import re
import time
import uuid
from dataclasses import dataclass
from typing import Any

import httpx
import pytest

from framework.assertions import assert_command_ok
from framework.capabilities import COMMANDS, FILESYSTEM
from framework.config import SdkE2EConfig

ENVD_PORT = 49983
UNEXPOSED_PORT = 59999
DEFAULT_PROXY_METRICS_URL = "http://127.0.0.1:18082/metrics"
ROUTING_STYLES = ("host", "header", "path")

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.network,
    pytest.mark.p1,
    pytest.mark.requires_cubeproxy,
]


@dataclass(frozen=True)
class PrometheusSample:
    """Single parsed sample line from Prometheus text exposition format."""

    name: str
    labels: dict[str, str]
    value: float


_METRIC_LINE_RE = re.compile(
    r"^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{([^}]*)\})?\s+([^\s]+)(?:\s+[^\s]+)?$"
)
_LABEL_PAIR_RE = re.compile(r'([a-zA-Z_][a-zA-Z0-9_]*)="((?:\\.|[^"\\])*)"')


def _unescape_label_value(raw: str) -> str:
    out: list[str] = []
    i = 0
    length = len(raw)
    while i < length:
        ch = raw[i]
        if ch == "\\" and i + 1 < length:
            nxt = raw[i + 1]
            if nxt == "n":
                out.append("\n")
            elif nxt == '"':
                out.append('"')
            elif nxt == "\\":
                out.append("\\")
            else:
                out.append("\\" + nxt)
            i += 2
        else:
            out.append(ch)
            i += 1
    return "".join(out)


def parse_prometheus_metrics(text: str) -> list[PrometheusSample]:
    """Parse Prometheus text exposition format emitted by ``CubeProxy/lua/metrics.lua``."""
    samples: list[PrometheusSample] = []
    for raw_line in text.splitlines():
        line = raw_line.strip()
        if not line or line.startswith("#"):
            continue
        match = _METRIC_LINE_RE.match(line)
        if not match:
            continue
        name, raw_labels, raw_value = match.groups()
        labels: dict[str, str] = {}
        if raw_labels:
            for key, escaped_val in _LABEL_PAIR_RE.findall(raw_labels):
                labels[key] = _unescape_label_value(escaped_val)
        try:
            value = float(raw_value)
        except ValueError:
            continue
        samples.append(PrometheusSample(name=name, labels=labels, value=value))
    return samples


def sum_metric(
    samples: list[PrometheusSample],
    name: str,
    **label_filters: str,
) -> float:
    """Return the sum of values for all samples matching *name* and *label_filters*."""
    total = 0.0
    for sample in samples:
        if sample.name != name:
            continue
        if all(sample.labels.get(k) == v for k, v in label_filters.items()):
            total += sample.value
    return total


def classify_e2b_502(
    status_code: int,
    body: str,
    content_type: str = "",
) -> str:
    """Classify a CubeProxy 502 response according to ``sandbox_backend.lua`` & ``utils.lua``.

    Returns one of:
      - ``"sandbox_not_found"``: E2B JSON 502 with ``"was not found"``
      - ``"port_not_open"``: cross-node E2B JSON 502 with ``"port is not open"``
      - ``"upstream_bad_gateway"``: same-node direct-dial upstream 502 (TCP
        connection refused to ``SandboxIP:<port>`` produces nginx's 502 page)
      - ``"other"``: any other status or unrecognized 502 body
    """
    if status_code != 502:
        return "other"

    trimmed = body.strip()
    is_json = "application/json" in content_type.lower() or trimmed.startswith("{")
    if is_json:
        try:
            doc: Any = json.loads(trimmed)
        except ValueError:
            doc = None
        if isinstance(doc, dict):
            message = str(doc.get("message", ""))
            code = doc.get("code")
            if code == 502 and "was not found" in message:
                return "sandbox_not_found"
            if code == 502 and "port is not open" in message:
                return "port_not_open"
            return "other"

    if "was not found" in body:
        return "sandbox_not_found"
    if "port is not open" in body:
        return "port_not_open"
    if "502 bad gateway" in body.lower():
        return "upstream_bad_gateway"
    return "other"


def assert_sandbox_not_found_502(
    status_code: int,
    body: str,
    *,
    content_type: str = "",
    context: str = "",
) -> None:
    """Assert CubeProxy returned an E2B-compatible 502 'was not found' response."""
    prefix = f"{context}: " if context else ""
    assert status_code == 502, (
        f"{prefix}expected HTTP 502 for missing/killed sandbox; "
        f"got {status_code}: {body[:200]!r}"
    )
    kind = classify_e2b_502(status_code, body, content_type)
    assert kind == "sandbox_not_found", (
        f"{prefix}expected E2B 'was not found' 502 payload; "
        f"classified as {kind!r}, body={body[:200]!r}"
    )


def assert_unexposed_port_502(
    status_code: int,
    body: str,
    *,
    port: int,
    content_type: str = "",
    context: str = "",
) -> str:
    """Assert CubeProxy returned 502 for an unexposed/closed port on a running sandbox.

    In ``CubeProxy/lua/sandbox_backend.lua``:
      - Cross-node callers have no host-port mapping for unexposed ports, so
        Lua returns E2B JSON 502 with ``"port is not open"`` and ``"port": <port>``.
      - Same-node callers (``caller_host_ip == resolved_host_ip``) dial
        ``SandboxIP:<port>`` directly; when nothing listens on ``<port>``,
        TCP connection refused yields nginx's upstream ``502 Bad Gateway``.

    Both outcomes must return HTTP 502 and must NOT misreport ``"was not found"``.
    Returns the classification (``"port_not_open"`` or ``"upstream_bad_gateway"``).
    """
    prefix = f"{context}: " if context else ""
    assert status_code == 502, (
        f"{prefix}expected HTTP 502 for unexposed port {port}; "
        f"got {status_code}: {body[:200]!r}"
    )
    assert "was not found" not in body, (
        f"{prefix}running sandbox on closed port {port} must not return 'was not found': "
        f"{body[:200]!r}"
    )
    kind = classify_e2b_502(status_code, body, content_type)
    assert kind in ("port_not_open", "upstream_bad_gateway"), (
        f"{prefix}unexpected 502 body for unexposed port {port} "
        f"(classified as {kind!r}): {body[:200]!r}"
    )
    if kind == "port_not_open":
        doc = json.loads(body.strip())
        assert doc.get("port") == port, (
            f"{prefix}expected port={port} in E2B 502 JSON; got {doc!r}"
        )
    return kind


def build_proxy_route_request(
    config: SdkE2EConfig,
    sandbox_id: str,
    port: int,
    route_style: str,
    *,
    path: str = "/health",
) -> tuple[str, dict[str, str]]:
    """Construct ``(url, headers)`` for ``host``, ``header``, or ``path`` routing."""
    if not path.startswith("/"):
        path = "/" + path
    if config.cube_proxy_node_ip:
        base = f"http://{config.cube_proxy_node_ip}:{config.cube_proxy_port_http}"
        if route_style == "host":
            return (
                f"{base}{path}",
                {"Host": f"{port}-{sandbox_id}.{config.cube_sandbox_domain}"},
            )
        if route_style == "header":
            return (
                f"{base}{path}",
                {
                    "E2b-Sandbox-Id": sandbox_id,
                    "E2b-Sandbox-Port": str(port),
                },
            )
        if route_style == "path":
            return f"{base}/sandbox/{sandbox_id}/{port}{path}", {}
        raise ValueError(f"unknown route_style: {route_style!r}")

    if route_style == "host":
        return f"http://{port}-{sandbox_id}.{config.cube_sandbox_domain}{path}", {}
    pytest.skip(
        f"CUBE_PROXY_NODE_IP is required for {route_style!r} routing through CubeProxy"
    )


def _proxy_get(
    client: httpx.Client,
    config: SdkE2EConfig,
    sandbox_id: str,
    port: int,
    route_style: str,
    *,
    path: str = "/health",
) -> httpx.Response:
    url, headers = build_proxy_route_request(
        config, sandbox_id, port, route_style, path=path
    )
    return client.get(url, headers=headers, follow_redirects=False)


@pytest.mark.parametrize("route_style", ROUTING_STYLES)
def test_missing_sandbox_returns_e2b_502_across_all_routes(
    sdk_e2e_config: SdkE2EConfig,
    route_style: str,
):
    """A random nonexistent 32-hex sandbox ID returns E2B 502 on every route style."""
    missing_id = uuid.uuid4().hex
    with httpx.Client(timeout=sdk_e2e_config.network_probe_timeout) as client:
        resp = _proxy_get(client, sdk_e2e_config, missing_id, ENVD_PORT, route_style)
    assert_sandbox_not_found_502(
        resp.status_code,
        resp.text,
        content_type=resp.headers.get("content-type", ""),
        context=f"missing sandbox ({route_style})",
    )


def test_killed_sandbox_returns_e2b_502_across_all_routes(
    sdk_sandbox,
    sdk_e2e_config: SdkE2EConfig,
):
    """After killing a reachable sandbox, all three routing styles return E2B 502."""
    sandbox_id = sdk_sandbox.sandbox_id
    styles = ROUTING_STYLES if sdk_e2e_config.cube_proxy_node_ip else ("host",)

    with httpx.Client(timeout=sdk_e2e_config.network_probe_timeout) as client:
        # Confirm the sandbox is reachable before killing it.
        live = _proxy_get(client, sdk_e2e_config, sandbox_id, ENVD_PORT, "host")
        assert live.status_code == 204, (
            f"expected live sandbox /health to return 204 before kill; "
            f"got {live.status_code}: {live.text[:200]!r}"
        )

        sdk_sandbox.kill()

        # Allow brief convergence for route purge / cache invalidation.
        deadline = time.monotonic() + 15.0
        for style in styles:
            while True:
                resp = _proxy_get(client, sdk_e2e_config, sandbox_id, ENVD_PORT, style)
                if (
                    resp.status_code == 502
                    and classify_e2b_502(
                        resp.status_code,
                        resp.text,
                        resp.headers.get("content-type", ""),
                    )
                    == "sandbox_not_found"
                ):
                    break
                if time.monotonic() >= deadline:
                    assert_sandbox_not_found_502(
                        resp.status_code,
                        resp.text,
                        content_type=resp.headers.get("content-type", ""),
                        context=f"killed sandbox ({style})",
                    )
                time.sleep(0.5)


def test_unexposed_port_returns_502_across_all_routes(
    sdk_sandbox,
    sdk_e2e_config: SdkE2EConfig,
):
    """Probing an unexposed/closed port on a running sandbox returns 502 on all routes."""
    sandbox_id = sdk_sandbox.sandbox_id
    styles = ROUTING_STYLES if sdk_e2e_config.cube_proxy_node_ip else ("host",)

    with httpx.Client(timeout=sdk_e2e_config.network_probe_timeout) as client:
        for style in styles:
            resp = _proxy_get(
                client, sdk_e2e_config, sandbox_id, UNEXPOSED_PORT, style, path="/"
            )
            assert_unexposed_port_502(
                resp.status_code,
                resp.text,
                port=UNEXPOSED_PORT,
                content_type=resp.headers.get("content-type", ""),
                context=f"unexposed port {UNEXPOSED_PORT} ({style})",
            )


@pytest.mark.requires_capability(COMMANDS)
@pytest.mark.requires_capability(FILESYSTEM)
def test_cubeproxy_prometheus_metrics_increment(
    sdk_sandbox,
    sdk_e2e_config: SdkE2EConfig,
):
    """CubeProxy ``/metrics`` counters and histogram counts increment on exec & file traffic."""
    metrics_url = (
        os.environ.get("SDK_E2E_PROXY_METRICS_URL", "").strip()
        or DEFAULT_PROXY_METRICS_URL
    )

    with httpx.Client(timeout=sdk_e2e_config.network_probe_timeout) as client:
        try:
            before_resp = client.get(metrics_url)
        except httpx.HTTPError as exc:
            pytest.skip(
                f"CubeProxy metrics endpoint {metrics_url} unreachable/disabled: {exc}"
            )
        if before_resp.status_code != 200 or "cube_proxy_" not in before_resp.text:
            pytest.skip(
                f"CubeProxy metrics endpoint {metrics_url} did not return Prometheus metrics "
                f"(status={before_resp.status_code})"
            )

        before = parse_prometheus_metrics(before_resp.text)

        cmd_res = sdk_sandbox.run_command(
            "printf cubeproxy-metrics-ok",
            timeout=sdk_e2e_config.command_timeout,
        )
        assert_command_ok(cmd_res)
        assert cmd_res.stdout == "cubeproxy-metrics-ok"

        probe_file = f"/tmp/cubeproxy_metrics_{uuid.uuid4().hex[:8]}.txt"
        sdk_sandbox.write_file(probe_file, "metrics-file-payload")
        assert sdk_sandbox.read_file(probe_file) == "metrics-file-payload"

        after_resp = client.get(metrics_url)
        assert after_resp.status_code == 200, (
            f"second metrics scrape failed: HTTP {after_resp.status_code}"
        )
        after = parse_prometheus_metrics(after_resp.text)

    checks = [
        ("cube_proxy_request_total", {"route": "sandbox_exec"}),
        ("cube_proxy_request_total", {"route": "sandbox_files"}),
        ("cube_proxy_route_cache_total", {}),
        ("cube_proxy_upstream_response_seconds_count", {"route": "sandbox_exec"}),
        ("cube_proxy_upstream_response_seconds_count", {"route": "sandbox_files"}),
    ]
    for metric_name, filters in checks:
        prev = sum_metric(before, metric_name, **filters)
        curr = sum_metric(after, metric_name, **filters)
        assert curr > prev, (
            f"expected {metric_name}{filters or ''} to increment after sandbox traffic; "
            f"before={prev}, after={curr}"
        )
