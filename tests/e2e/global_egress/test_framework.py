# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Hermetic unit tests for GlobalEgressOpsClient (run without --run-e2e)."""

from __future__ import annotations

import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any
from urllib.parse import parse_qs, urlsplit

import pytest

from ops_client import (
    DEFAULT_RFC6890_CIDRS,
    GlobalEgressOpsClient,
    OpsError,
    canonical_allow_target,
)

pytestmark = [pytest.mark.framework, pytest.mark.global_egress]


class _FakeCubeOps:
    def __init__(self) -> None:
        self.lock = threading.Lock()
        self.spec: dict[str, Any] = {
            "enabled": True,
            "deny_out": list(DEFAULT_RFC6890_CIDRS),
            "allow_out": [],
            "auto_allow_default_dns": True,
            "auto_deny_node_local": True,
        }
        self.revision = 1
        self.source = "bootstrap"
        self.updated_by = "bootstrap"
        self.get_polls_remaining = 0
        self.put_conflicts_remaining = 0

    def view(self) -> dict[str, Any]:
        with self.lock:
            synced = self.get_polls_remaining <= 0
            if self.get_polls_remaining > 0:
                self.get_polls_remaining -= 1
            return {
                "spec": dict(self.spec),
                "revision": self.revision,
                "source": self.source,
                "updated_by": self.updated_by,
                "synced_count": 1 if synced else 0,
                "drifted_count": 0 if synced else 1,
                "unknown_count": 0,
                "nodes": [
                    {
                        "node_id": "node-1",
                        "host_ip": "10.0.0.10",
                        "online": True,
                        "status": "synced" if synced else "drifted",
                        "applied_revision": self.revision if synced else max(0, self.revision - 1),
                        "deny_count": len(self.spec["deny_out"]) if self.spec["enabled"] else 0,
                        "allow_count": len(self.spec["allow_out"]) if self.spec["enabled"] else 0,
                        "last_error": "",
                    }
                ],
            }


def _serve(state: _FakeCubeOps):
    class Handler(BaseHTTPRequestHandler):
        def _send(self, status: int, body: Any) -> None:
            raw = json.dumps(body).encode("utf-8")
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def _read_json(self) -> Any:
            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(length) if length else b""
            return json.loads(raw.decode("utf-8")) if raw else {}

        def do_POST(self) -> None:  # noqa: N802
            parsed = urlsplit(self.path)
            if parsed.path == "/api/v1/auth/login":
                self._send(200, {"accessToken": "test-jwt"})
                return
            self._send(404, {"error": "not found"})

        def do_GET(self) -> None:  # noqa: N802
            parsed = urlsplit(self.path)
            if parsed.path.endswith("/global-egress-policy"):
                self._send(200, state.view())
                return
            self._send(404, {"error": "not found"})

        def do_PUT(self) -> None:  # noqa: N802
            parsed = urlsplit(self.path)
            if not parsed.path.endswith("/global-egress-policy"):
                self._send(404, {"error": "not found"})
                return
            payload = self._read_json()
            op = parse_qs(parsed.query).get("operator", ["admin"])[0]
            with state.lock:
                if state.put_conflicts_remaining > 0:
                    state.put_conflicts_remaining -= 1
                    self._send(409, {"error": "revision conflict"})
                    return
                if payload.get("revision") is not None and payload["revision"] != state.revision:
                    self._send(409, {"error": "revision mismatch"})
                    return
                for field in ("enabled", "deny_out", "allow_out", "auto_allow_default_dns", "auto_deny_node_local"):
                    if field in payload and payload[field] is not None:
                        state.spec[field] = payload[field]
                state.revision += 1
                state.source = "runtime"
                state.updated_by = op
            self._send(200, state.view())

        def log_message(self, *_args: object) -> None:
            pass

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server


def test_wait_converged_polls_until_synced() -> None:
    state = _FakeCubeOps()
    state.get_polls_remaining = 2
    server = _serve(state)
    try:
        client = GlobalEgressOpsClient(f"http://127.0.0.1:{server.server_port}")
        client.login()
        res = client.wait_converged(1, timeout=5.0, interval=0.05)
        assert res["nodes"][0]["status"] == "synced"
        assert res["nodes"][0]["applied_revision"] == 1
    finally:
        server.shutdown()
        server.server_close()


def test_restore_snapshot_retries_on_409_conflict() -> None:
    state = _FakeCubeOps()
    server = _serve(state)
    try:
        client = GlobalEgressOpsClient(f"http://127.0.0.1:{server.server_port}")
        client.login()
        before = client.get_policy()

        client.update_policy(
            lambda s: s["allow_out"].append("10.20.0.5:443:tcp"),
            operator="e2e-test",
        )
        assert client.get_policy()["spec"]["allow_out"] == ["10.20.0.5:443:tcp"]

        state.put_conflicts_remaining = 2
        restored = client.restore_snapshot(before, operator="e2e-restore", converge_timeout=5.0)
        assert restored["spec"]["allow_out"] == []
        assert restored["spec"]["enabled"] is True
        assert state.put_conflicts_remaining == 0
        assert restored["updated_by"] == "e2e-restore"
    finally:
        server.shutdown()
        server.server_close()


def test_canonical_allow_target_drops_host_prefix() -> None:
    assert canonical_allow_target("198.51.100.91/32:993:tcp") == "198.51.100.91:993:tcp"
    assert canonical_allow_target("198.51.100.91/32:993:TCP") == "198.51.100.91:993:tcp"
    assert canonical_allow_target("198.51.100.92/32:ICMP") == "198.51.100.92:icmp"
    assert canonical_allow_target("10.96.0.10:53:udp") == "10.96.0.10:53:udp"
    assert canonical_allow_target("198.51.100.0/24") == "198.51.100.0/24"


def test_ops_error_captures_http_status_on_stale_revision() -> None:
    state = _FakeCubeOps()
    server = _serve(state)
    try:
        client = GlobalEgressOpsClient(f"http://127.0.0.1:{server.server_port}")
        client.login()
        with pytest.raises(OpsError) as exc_info:
            client.replace_policy(revision=99, deny_out=[], allow_out=[])
        assert exc_info.value.status == 409
    finally:
        server.shutdown()
        server.server_close()
