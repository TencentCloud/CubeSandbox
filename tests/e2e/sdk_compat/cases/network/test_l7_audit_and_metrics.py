# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Node-local verification of CubeEgress audit JSONL, redaction, health, and metrics.

Covers:
  1. Structured audit JSONL records for allow/deny decisions and secret redaction
     in ``/data/log/cube-egress/access.jsonl`` (and 403 responses).
  2. Shared-IP ``l3_fallback`` audit reason when an unnamed identity hits an IP
     learned by a named HTTPS rule under ``allow_internet_access=True``.
  3. ``/admin/v1/health`` readiness fields and Prometheus ``/metrics`` counter
     increments for allowed (2xx) and policy-denied (4xx) requests.

Environment variables:
  * ``SDK_E2E_EGRESS_AUDIT_LOG`` (default ``/data/log/cube-egress/access.jsonl``)
  * ``SDK_E2E_EGRESS_ADMIN_URL`` (default ``http://127.0.0.1:9091``)
  * ``SDK_E2E_EGRESS_METRICS_URL`` (default ``{admin_url}/metrics``)

Cases skip cleanly when the audit log file is absent/unreadable or the admin /
metrics endpoint is unreachable (e.g. when running remotely off the compute node).
"""

from __future__ import annotations

import json
import os
import re
import subprocess
import threading
import time
import uuid
from collections.abc import Iterable, Iterator
from contextlib import contextmanager
from dataclasses import dataclass
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

import pytest
import requests
from adapters import create_adapter_with_capacity_retry
from framework.assertions import assert_command_ok
from framework.capabilities import (
    NETWORK_L7_CUSTOM_PORT,
    NETWORK_L7_EGRESS,
    NETWORK_NODE_LOCAL,
    require_capabilities,
)
from framework.cleanup import safe_kill
from framework.config import SdkE2EConfig
from framework.l7_egress import (
    L7_HTTP_TIMEOUT,
    http_json_command,
    l7_command_timeout,
)
from framework.network_probe import node_ipv4

DEFAULT_AUDIT_LOG_PATH = "/data/log/cube-egress/access.jsonl"
DEFAULT_ADMIN_URL = "http://127.0.0.1:9091"
HTTPBUN_HOST = os.environ.get("SDK_E2E_L7_ECHO_HOST", "httpbun.com")
OTHER_IDENTITY = os.environ.get(
    "SDK_E2E_L7_SHARED_IP_OTHER_IDENTITY", "shared-ip-fallback.invalid"
)
# Header name contains "Secret" so redactor.lua's HEADER_FRAGMENTS scrubs the
# injected value from audit.lua's redacted_request_headers snapshot as well.
AUDIT_INJECT_HEADER = "X-Cube-Audit-Secret"

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.network,
    pytest.mark.p1,
    pytest.mark.requires_capability(NETWORK_L7_EGRESS),
]

_PROM_LINE_RE = re.compile(
    r"^(?P<name>[a-zA-Z_:][a-zA-Z0-9_:]*)"
    r"(?:\{(?P<labels>[^}]*)\})?"
    r"\s+(?P<value>[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?|[+-]?Inf|NaN)"
    r"(?:\s+\d+)?$"
)
_PROM_LABEL_RE = re.compile(
    r'([a-zA-Z_][a-zA-Z0-9_]*)="((?:\\.|[^"\\])*)"'
)


@dataclass(frozen=True)
class PrometheusSample:
    name: str
    labels: dict[str, str]
    value: float


def _unescape_prom_label(value: str) -> str:
    out: list[str] = []
    i = 0
    length = len(value)
    while i < length:
        ch = value[i]
        if ch == "\\" and i + 1 < length:
            nxt = value[i + 1]
            if nxt == "n":
                out.append("\n")
            elif nxt == '"':
                out.append('"')
            elif nxt == "\\":
                out.append("\\")
            else:
                out.append(ch)
                out.append(nxt)
            i += 2
        else:
            out.append(ch)
            i += 1
    return "".join(out)


def parse_prometheus_text(text: str) -> list[PrometheusSample]:
    """Parse Prometheus text exposition format into samples."""
    samples: list[PrometheusSample] = []
    for raw_line in text.splitlines():
        line = raw_line.strip()
        if not line or line.startswith("#"):
            continue
        match = _PROM_LINE_RE.match(line)
        if not match:
            continue
        labels: dict[str, str] = {}
        raw_labels = match.group("labels")
        if raw_labels:
            for key, raw_val in _PROM_LABEL_RE.findall(raw_labels):
                labels[key] = _unescape_prom_label(raw_val)
        samples.append(
            PrometheusSample(
                name=match.group("name"),
                labels=labels,
                value=float(match.group("value")),
            )
        )
    return samples


def sum_prometheus_metric(
    samples: Iterable[PrometheusSample],
    name: str,
    labels: dict[str, str] | None = None,
) -> float:
    """Sum sample values matching *name* and all key/value pairs in *labels*."""
    wanted = labels or {}
    total = 0.0
    for sample in samples:
        if sample.name != name:
            continue
        if all(sample.labels.get(k) == v for k, v in wanted.items()):
            total += sample.value
    return total


def prometheus_counter_delta(
    before: Iterable[PrometheusSample],
    after: Iterable[PrometheusSample],
    name: str,
    labels: dict[str, str] | None = None,
) -> float:
    """Return the increase in *name* (filtered by *labels*) from *before* to *after*."""
    return sum_prometheus_metric(after, name, labels) - sum_prometheus_metric(
        before, name, labels
    )


def parse_audit_jsonl(
    raw_text: str, *, strict: bool = False
) -> list[dict[str, Any]]:
    """Parse CubeEgress JSONL audit lines into dicts."""
    records: list[dict[str, Any]] = []
    for raw_line in raw_text.splitlines():
        line = raw_line.strip()
        if not line:
            continue
        try:
            obj = json.loads(line)
        except json.JSONDecodeError:
            if strict:
                raise
            continue
        if isinstance(obj, dict):
            records.append(obj)
        elif strict:
            raise ValueError(f"audit JSONL line is not a JSON object: {line!r}")
    return records


def filter_audit_records(
    records: Iterable[dict[str, Any]],
    *,
    policy_id: str | None = None,
    matched_rule: str | None = None,
    event: str | None = None,
    decision: str | None = None,
    reason: str | None = None,
    path: str | None = None,
) -> list[dict[str, Any]]:
    """Filter parsed CubeEgress audit records by nested fields."""
    matched: list[dict[str, Any]] = []
    for rec in records:
        if event is not None and rec.get("event") != event:
            continue
        sandbox = rec.get("sandbox") or {}
        if policy_id is not None and sandbox.get("policy_id") != policy_id:
            continue
        pol = rec.get("policy") or {}
        if matched_rule is not None and pol.get("matched_rule") != matched_rule:
            continue
        if decision is not None and pol.get("decision") != decision:
            continue
        if reason is not None and pol.get("reason") != reason:
            continue
        http_info = rec.get("http") or {}
        if path is not None and http_info.get("path") != path:
            continue
        matched.append(rec)
    return matched


def find_leaked_secrets(
    texts: Iterable[str], secrets: Iterable[str]
) -> list[str]:
    """Return any non-empty secret found verbatim in any text entry."""
    active_secrets = [s for s in secrets if s]
    leaked: list[str] = []
    seen: set[str] = set()
    for text in texts:
        if not text:
            continue
        for secret in active_secrets:
            if secret not in seen and secret in text:
                seen.add(secret)
                leaked.append(secret)
    return leaked


def _audit_log_path() -> Path:
    return Path(
        os.environ.get("SDK_E2E_EGRESS_AUDIT_LOG", DEFAULT_AUDIT_LOG_PATH)
    )


def _admin_url() -> str:
    return os.environ.get("SDK_E2E_EGRESS_ADMIN_URL", DEFAULT_ADMIN_URL).rstrip("/")


def _metrics_url() -> str:
    override = os.environ.get("SDK_E2E_EGRESS_METRICS_URL", "").strip()
    if override:
        return override
    return f"{_admin_url()}/metrics"


def _require_audit_log() -> Path:
    path = _audit_log_path()
    if not path.is_file():
        pytest.skip(
            f"CubeEgress audit log {path} does not exist on this host; "
            "run on the sandbox compute node or set SDK_E2E_EGRESS_AUDIT_LOG"
        )
    try:
        with path.open("rb") as fh:
            fh.seek(0, os.SEEK_END)
    except OSError as exc:
        pytest.skip(f"CubeEgress audit log {path} is not readable ({exc})")
    return path


def _audit_log_offset(path: Path) -> int:
    try:
        return path.stat().st_size
    except OSError:
        return 0


def _read_appended_audit_lines(path: Path, offset: int) -> tuple[list[str], int]:
    """Read complete newline-terminated lines appended after *offset*."""
    size = path.stat().st_size
    if size < offset:
        offset = 0
    if size == offset:
        return [], offset
    with path.open("rb") as fh:
        fh.seek(offset)
        raw = fh.read()
    last_nl = raw.rfind(b"\n")
    if last_nl == -1:
        return [], offset
    complete = raw[: last_nl + 1]
    new_offset = offset + len(complete)
    lines = complete.decode("utf-8", errors="replace").splitlines()
    return lines, new_offset


def _require_cube_dev() -> None:
    try:
        subprocess.check_output(
            ["ip", "-4", "-o", "addr", "show", "dev", "cube-dev"], text=True
        )
    except (OSError, subprocess.CalledProcessError) as exc:
        pytest.skip(
            "cube-dev is not on this host; node-local audit/metrics cases run on "
            f"the sandbox node ({exc})"
        )


def _fetch_admin_health_or_skip() -> dict[str, Any]:
    url = f"{_admin_url()}/admin/v1/health"
    try:
        resp = requests.get(url, timeout=5)
    except requests.RequestException as exc:
        pytest.skip(
            f"CubeEgress admin health endpoint {url} is unreachable ({exc}); "
            "run on the compute node or set SDK_E2E_EGRESS_ADMIN_URL"
        )
    assert resp.status_code == 200, (
        f"GET {url} returned HTTP {resp.status_code}: {resp.text[:200]!r}"
    )
    try:
        data = resp.json()
    except ValueError as exc:
        raise AssertionError(
            f"GET {url} returned non-JSON body: {resp.text[:200]!r}"
        ) from exc
    assert isinstance(data, dict), f"expected JSON object from {url}; got {data!r}"
    return data


def _scrape_metrics_or_skip() -> list[PrometheusSample]:
    url = _metrics_url()
    try:
        resp = requests.get(url, timeout=5)
    except requests.RequestException as exc:
        pytest.skip(
            f"CubeEgress Prometheus metrics endpoint {url} is unreachable ({exc}); "
            "run on the compute node or set SDK_E2E_EGRESS_METRICS_URL"
        )
    assert resp.status_code == 200, (
        f"GET {url} returned HTTP {resp.status_code}: {resp.text[:200]!r}"
    )
    return parse_prometheus_text(resp.text)


class _EchoHandler(BaseHTTPRequestHandler):
    def do_GET(self) -> None:  # noqa: N802
        payload = json.dumps(
            {
                "path": self.path,
                "headers": dict(self.headers.items()),
            }
        ).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def log_message(self, *_args: object) -> None:
        pass


@contextmanager
def _local_http_echo_server() -> Iterator[int]:
    try:
        server = ThreadingHTTPServer(("0.0.0.0", 0), _EchoHandler)
    except OSError as exc:
        pytest.skip(f"cannot bind node-local HTTP echo listener ({exc})")
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield int(server.server_address[1])
    finally:
        server.shutdown()
        server.server_close()


def _parse_status_and_body(result) -> tuple[int, str]:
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
        f"HTTP request failed inside sandbox; stdout={text!r} stderr={result.stderr!r}"
    )
    status = int(lines[status_idx].split(":", 1)[1])
    return status, "\n".join(lines[status_idx + 1 :])


def _learn_then_other_identity_command(host: str, other: str, timeout: int) -> str:
    """Resolve *host*, then send an HTTPS request to that IP with *other* SNI/Host."""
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
        "status = 0\n"
        "first = head.splitlines()[0] if head else ''\n"
        "parts = first.split()\n"
        "if len(parts) >= 2 and parts[1].isdigit():\n"
        "    status = int(parts[1])\n"
        "print(f'STATUS:{status}')\n"
        "print(body)\n"
        "PY"
    )


@pytest.mark.requires_capability(NETWORK_NODE_LOCAL)
@pytest.mark.requires_capability(NETWORK_L7_CUSTOM_PORT)
def test_egress_audit_records_allow_deny_and_redacts_secret(
    sdk_backend: str,
    sdk_e2e_config: SdkE2EConfig,
):
    """Audit JSONL records allow & deny decisions and never leaks the injected secret."""
    require_capabilities(
        sdk_backend, NETWORK_L7_EGRESS, NETWORK_NODE_LOCAL, NETWORK_L7_CUSTOM_PORT
    )
    audit_path = _require_audit_log()
    _require_cube_dev()
    node_ip = node_ipv4()
    unique_secret = f"cube-e2e-secret-{uuid.uuid4().hex}"

    with _local_http_echo_server() as http_port:
        start_offset = _audit_log_offset(audit_path)
        adapter = None
        try:
            adapter = create_adapter_with_capacity_retry(
                sdk_backend,
                sdk_e2e_config,
                metadata={
                    "test_suite": "sdk_compat",
                    "test_backend": sdk_backend,
                    "test_case": "l7_audit_allow_deny_redact",
                },
                create_options={
                    "allow_internet_access": False,
                    "network": {
                        "rules": [
                            {
                                "name": "allow_audit_rule",
                                "match": {
                                    "scheme": "http",
                                    "host": node_ip,
                                    "port": http_port,
                                    "path": "/allow",
                                    "method": ["GET"],
                                },
                                "action": {
                                    "allow": True,
                                    "audit": "metadata",
                                    "inject": [
                                        {
                                            "header": AUDIT_INJECT_HEADER,
                                            "secret": unique_secret,
                                        }
                                    ],
                                },
                            },
                            {
                                "name": "deny_audit_rule",
                                "match": {
                                    "scheme": "http",
                                    "host": node_ip,
                                    "port": http_port,
                                    "path": "/deny",
                                    "method": ["GET"],
                                },
                                "action": {
                                    "allow": False,
                                    "audit": "metadata",
                                },
                            },
                        ],
                    },
                },
            )
            sandbox_id = adapter.sandbox_id

            allow_res = adapter.run_command(
                http_json_command(
                    f"http://{node_ip}:{http_port}/allow",
                    timeout=L7_HTTP_TIMEOUT,
                    attempts=1,
                    backoff_enabled=False,
                ),
                timeout=sdk_e2e_config.command_timeout,
            )
            allow_status, allow_body = _parse_status_and_body(allow_res)
            assert allow_status == 200, (
                f"/allow should return 200; status={allow_status} body={allow_body[:200]!r}"
            )
            echo_json = json.loads(allow_body)
            echo_headers = {
                str(k).lower(): str(v) for k, v in echo_json.get("headers", {}).items()
            }
            assert echo_headers.get(AUDIT_INJECT_HEADER.lower()) == unique_secret, (
                f"injected header {AUDIT_INJECT_HEADER!r} was not echoed; "
                f"headers={echo_headers!r}"
            )

            deny_res = adapter.run_command(
                http_json_command(
                    f"http://{node_ip}:{http_port}/deny",
                    timeout=L7_HTTP_TIMEOUT,
                    attempts=1,
                    backoff_enabled=False,
                ),
                timeout=sdk_e2e_config.command_timeout,
            )
            deny_status, deny_body = _parse_status_and_body(deny_res)
            assert deny_status == 403, (
                f"/deny should return 403; status={deny_status} body={deny_body[:200]!r}"
            )

            raw_lines: list[str] = []
            records: list[dict[str, Any]] = []
            allow_records: list[dict[str, Any]] = []
            deny_records: list[dict[str, Any]] = []
            cursor = start_offset
            deadline = time.monotonic() + 5.0
            while time.monotonic() < deadline:
                new_lines, cursor = _read_appended_audit_lines(audit_path, cursor)
                if new_lines:
                    raw_lines.extend(new_lines)
                    records.extend(parse_audit_jsonl("\n".join(new_lines)))
                    allow_records = [
                        rec
                        for rec in filter_audit_records(
                            records,
                            event="http_request",
                            decision="allow",
                            path="/allow",
                        )
                        if (rec.get("sandbox") or {}).get("policy_id") == sandbox_id
                        or (rec.get("policy") or {}).get("matched_rule")
                        == "allow_audit_rule"
                    ]
                    deny_records = [
                        rec
                        for rec in filter_audit_records(
                            records,
                            decision="deny",
                            path="/deny",
                        )
                        if rec.get("event") in {"http_request", "security_event"}
                        and (
                            (rec.get("sandbox") or {}).get("policy_id") == sandbox_id
                            or (rec.get("policy") or {}).get("matched_rule")
                            == "deny_audit_rule"
                        )
                    ]
                    if allow_records and deny_records:
                        break
                time.sleep(0.2)

            assert allow_records, (
                f"no allow http_request audit record found for sandbox={sandbox_id!r} "
                f"in {audit_path}; captured {len(records)} records"
            )
            assert deny_records, (
                f"no deny audit record found for /deny sandbox={sandbox_id!r} "
                f"in {audit_path}; captured {len(records)} records"
            )

            # CRITICAL SECURITY ASSERTION: the injected secret must never appear
            # in any newly appended audit log line or in the 403 response body.
            leaked = find_leaked_secrets([*raw_lines, deny_body], [unique_secret])
            assert not leaked, (
                "CRITICAL: injected secret leaked into audit log or 403 response body!"
            )
        finally:
            if adapter is not None:
                safe_kill(adapter, sdk_e2e_config)


@pytest.mark.requires_internet
def test_egress_audit_records_l3_fallback_reason(
    sdk_backend: str,
    sdk_e2e_config: SdkE2EConfig,
):
    """Unnamed identity on a shared learned IP logs policy.reason == 'l3_fallback'."""
    require_capabilities(sdk_backend, NETWORK_L7_EGRESS)
    audit_path = _require_audit_log()
    start_offset = _audit_log_offset(audit_path)

    adapter = None
    try:
        adapter = create_adapter_with_capacity_retry(
            sdk_backend,
            sdk_e2e_config,
            metadata={
                "test_suite": "sdk_compat",
                "test_backend": sdk_backend,
                "test_case": "l7_audit_l3_fallback",
            },
            create_options={
                "allow_internet_access": True,
                "network": {
                    "rules": [
                        {
                            "name": "allow_httpbun_l3_fallback",
                            "match": {
                                "scheme": "https",
                                "sni": HTTPBUN_HOST,
                                "host": HTTPBUN_HOST,
                            },
                            "action": {"allow": True},
                        }
                    ],
                },
            },
        )
        sandbox_id = adapter.sandbox_id

        # Step 1: hit the named HTTPS host so CubeVS learns its IP.
        learn_res = adapter.run_command(
            http_json_command(
                f"https://{HTTPBUN_HOST}/headers",
                timeout=L7_HTTP_TIMEOUT,
            ),
            timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
        )
        learn_status, learn_body = _parse_status_and_body(learn_res)
        assert learn_status == 200, (
            f"named HTTPS host {HTTPBUN_HOST} should return 200; "
            f"status={learn_status} body={learn_body[:200]!r}"
        )

        # Step 2: connect to that same IP using an unrelated SNI/Host identity.
        other_res = adapter.run_command(
            _learn_then_other_identity_command(
                HTTPBUN_HOST, OTHER_IDENTITY, L7_HTTP_TIMEOUT
            ),
            timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
        )
        _parse_status_and_body(other_res)

        records: list[dict[str, Any]] = []
        fallback_records: list[dict[str, Any]] = []
        cursor = start_offset
        deadline = time.monotonic() + 5.0
        while time.monotonic() < deadline:
            new_lines, cursor = _read_appended_audit_lines(audit_path, cursor)
            if new_lines:
                records.extend(parse_audit_jsonl("\n".join(new_lines)))
                fallback_records = filter_audit_records(
                    records,
                    policy_id=sandbox_id,
                    decision="allow",
                    reason="l3_fallback",
                )
                if fallback_records:
                    break
            time.sleep(0.2)

        assert fallback_records, (
            f"expected an audit record with policy.reason=='l3_fallback' and "
            f"policy.decision=='allow' for sandbox={sandbox_id!r}; "
            f"records for sandbox={filter_audit_records(records, policy_id=sandbox_id)!r}"
        )
    finally:
        if adapter is not None:
            safe_kill(adapter, sdk_e2e_config)


@pytest.mark.requires_capability(NETWORK_NODE_LOCAL)
@pytest.mark.requires_capability(NETWORK_L7_CUSTOM_PORT)
def test_egress_health_and_prometheus_metrics(
    sdk_backend: str,
    sdk_e2e_config: SdkE2EConfig,
):
    """/admin/v1/health reports ready+fallback_ready and /metrics counters increment."""
    require_capabilities(
        sdk_backend, NETWORK_L7_EGRESS, NETWORK_NODE_LOCAL, NETWORK_L7_CUSTOM_PORT
    )
    _require_cube_dev()
    health = _fetch_admin_health_or_skip()
    assert health.get("status") == "ok", f"unexpected health status: {health!r}"
    assert health.get("bootstrap_status") == "ready", (
        f"expected bootstrap_status=='ready'; got {health!r}"
    )
    assert health.get("fallback_ready") is True, (
        f"expected fallback_ready is True; got {health!r}"
    )

    before_samples = _scrape_metrics_or_skip()
    node_ip = node_ipv4()

    with _local_http_echo_server() as http_port:
        adapter = None
        try:
            adapter = create_adapter_with_capacity_retry(
                sdk_backend,
                sdk_e2e_config,
                metadata={
                    "test_suite": "sdk_compat",
                    "test_backend": sdk_backend,
                    "test_case": "l7_health_and_metrics",
                },
                create_options={
                    "allow_internet_access": False,
                    "network": {
                        "rules": [
                            {
                                "name": "metrics_allow",
                                "match": {
                                    "scheme": "http",
                                    "host": node_ip,
                                    "port": http_port,
                                    "path": "/allow",
                                    "method": ["GET"],
                                },
                                "action": {"allow": True},
                            },
                            {
                                "name": "metrics_deny",
                                "match": {
                                    "scheme": "http",
                                    "host": node_ip,
                                    "port": http_port,
                                    "path": "/deny",
                                    "method": ["GET"],
                                },
                                "action": {"allow": False},
                            },
                        ],
                    },
                },
            )

            allow_res = adapter.run_command(
                http_json_command(
                    f"http://{node_ip}:{http_port}/allow",
                    timeout=L7_HTTP_TIMEOUT,
                    attempts=1,
                    backoff_enabled=False,
                ),
                timeout=sdk_e2e_config.command_timeout,
            )
            allow_status, allow_body = _parse_status_and_body(allow_res)
            assert allow_status == 200, (
                f"/allow should return 200; status={allow_status} body={allow_body[:200]!r}"
            )

            deny_res = adapter.run_command(
                http_json_command(
                    f"http://{node_ip}:{http_port}/deny",
                    timeout=L7_HTTP_TIMEOUT,
                    attempts=1,
                    backoff_enabled=False,
                ),
                timeout=sdk_e2e_config.command_timeout,
            )
            deny_status, deny_body = _parse_status_and_body(deny_res)
            assert deny_status == 403, (
                f"/deny should return 403; status={deny_status} body={deny_body[:200]!r}"
            )

            delta_2xx = 0.0
            delta_4xx = 0.0
            delta_denied = 0.0
            deadline = time.monotonic() + 3.0
            while time.monotonic() < deadline:
                after_samples = _scrape_metrics_or_skip()
                delta_2xx = prometheus_counter_delta(
                    before_samples,
                    after_samples,
                    "cube_egress_requests_total",
                    {"scheme": "http", "status_class": "2xx"},
                )
                delta_4xx = prometheus_counter_delta(
                    before_samples,
                    after_samples,
                    "cube_egress_requests_total",
                    {"scheme": "http", "status_class": "4xx"},
                )
                delta_denied = prometheus_counter_delta(
                    before_samples,
                    after_samples,
                    "cube_egress_policy_denied_total",
                )
                if delta_2xx >= 1 and delta_4xx >= 1 and delta_denied >= 1:
                    break
                time.sleep(0.2)

            assert delta_2xx >= 1, (
                f"expected cube_egress_requests_total{{scheme='http',status_class='2xx'}} "
                f"to increase by >=1; got delta={delta_2xx}"
            )
            assert delta_4xx >= 1, (
                f"expected cube_egress_requests_total{{scheme='http',status_class='4xx'}} "
                f"to increase by >=1; got delta={delta_4xx}"
            )
            assert delta_denied >= 1, (
                f"expected cube_egress_policy_denied_total to increase by >=1; "
                f"got delta={delta_denied}"
            )
        finally:
            if adapter is not None:
                safe_kill(adapter, sdk_e2e_config)
