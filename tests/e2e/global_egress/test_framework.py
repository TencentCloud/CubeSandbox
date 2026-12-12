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
            "deny_out": list(DEFAULT_RFC6890_CIDRS),
            "allow_out": [],
            "auto_allow_default_dns": True,
            "auto_deny_node_local": True,
        }
        self.revision = 1
        self.source = "bootstrap"
        self.spec_hash = "sha256:rev1"
        self.get_polls_remaining = 0
        self.put_conflicts_remaining = 0
        self.history: list[dict[str, Any]] = []

    def view(self) -> dict[str, Any]:
        with self.lock:
            synced = self.get_polls_remaining <= 0
            if self.get_polls_remaining > 0:
                self.get_polls_remaining -= 1
            return {
                "spec": dict(self.spec),
                "revision": self.revision,
                "spec_hash": self.spec_hash,
                "source": self.source,
                "updated_by": "admin",
                "synced_count": 1 if synced else 0,
                "drifted_count": 0 if synced else 1,
                "unknown_count": 0,
                "nodes": [
                    {
                        "node_id": "node-1",
                        "host_ip": "10.0.0.10",
                        "online": True,
                        "status": "synced" if synced else "drifted",
                        "actual_hash": self.spec_hash if synced else "sha256:old",
                        "deny_count": len(self.spec["deny_out"]),
                        "allow_count": len(self.spec["allow_out"]),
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
            if parsed.path.endswith("/global-egress-policy/reset-defaults"):
                with state.lock:
                    state.spec = {
                        "deny_out": list(DEFAULT_RFC6890_CIDRS),
                        "allow_out": [],
                        "auto_allow_default_dns": True,
                        "auto_deny_node_local": True,
                    }
                    state.revision += 1
                    state.source = "runtime"
                    state.spec_hash = f"sha256:rev{state.revision}"
                self._send(
                    200,
                    {"view": state.view(), "propagation": {"total": 1, "pushed": 1, "failed": 0, "skipped": 0}},
                )
                return
            self._send(404, {"error": "not found"})

        def do_GET(self) -> None:  # noqa: N802
            parsed = urlsplit(self.path)
            if parsed.path.endswith("/global-egress-policy"):
                self._send(200, state.view())
                return
            if parsed.path.endswith("/global-egress-policy/history"):
                self._send(200, state.history)
                return
            self._send(404, {"error": "not found"})

        def do_PUT(self) -> None:  # noqa: N802
            parsed = urlsplit(self.path)
            if not parsed.path.endswith("/global-egress-policy"):
                self._send(404, {"error": "not found"})
                return
            payload = self._read_json()
            op = parse_qs(parsed.query).get("operator", [""])[0]
            with state.lock:
                if state.put_conflicts_remaining > 0:
                    state.put_conflicts_remaining -= 1
                    self._send(409, {"error": "revision conflict"})
                    return
                state.spec = payload
                state.revision += 1
                state.source = "runtime"
                state.spec_hash = f"sha256:rev{state.revision}"
                state.history.insert(
                    0,
                    {"type": "global_egress_update", "operator": op, "detail": f"revision={state.revision}"},
                )
            self._send(
                200,
                {"view": state.view(), "propagation": {"total": 1, "pushed": 1, "failed": 0, "skipped": 0}},
            )

        def do_PATCH(self) -> None:  # noqa: N802
            parsed = urlsplit(self.path)
            if not parsed.path.endswith("/global-egress-policy"):
                self._send(404, {"error": "not found"})
                return
            payload = self._read_json()
            op = parse_qs(parsed.query).get("operator", [""])[0]
            with state.lock:
                allow = list(state.spec["allow_out"])
                for entry in payload.get("add_allow_out") or []:
                    if entry not in allow:
                        allow.append(entry)
                for entry in payload.get("remove_allow_out") or []:
                    allow = [x for x in allow if x != entry]
                state.spec["allow_out"] = allow
                state.revision += 1
                state.source = "runtime"
                state.spec_hash = f"sha256:rev{state.revision}"
                state.history.insert(
                    0,
                    {"type": "global_egress_update", "operator": op, "detail": f"revision={state.revision}"},
                )
            self._send(
                200,
                {"view": state.view(), "propagation": {"total": 1, "pushed": 1, "failed": 0, "skipped": 0}},
            )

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
        res = client.wait_converged("sha256:rev1", timeout=5.0, interval=0.05)
        assert res["nodes"][0]["status"] == "synced"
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

        client.patch_policy(add_allow_out=["10.20.0.5:443:tcp"], operator="e2e-test")
        assert client.get_policy()["spec"]["allow_out"] == ["10.20.0.5:443:tcp"]

        state.put_conflicts_remaining = 2
        restored = client.restore_snapshot(before, operator="e2e-restore", converge_timeout=5.0)
        assert restored["spec"]["allow_out"] == []
        assert state.put_conflicts_remaining == 0
        hist = client.history(limit=5)
        assert hist[0]["operator"] == "e2e-restore"
    finally:
        server.shutdown()
        server.server_close()


def test_canonical_allow_target_drops_host_prefix() -> None:
    assert canonical_allow_target("198.51.100.91/32:993:tcp") == "198.51.100.91:993:tcp"
    assert canonical_allow_target("198.51.100.91/32:993:TCP") == "198.51.100.91:993:tcp"
    assert canonical_allow_target("198.51.100.92/32:ICMP") == "198.51.100.92:icmp"
    assert canonical_allow_target("10.96.0.10:53:udp") == "10.96.0.10:53:udp"
    assert canonical_allow_target("198.51.100.0/24") == "198.51.100.0/24"


def test_ops_error_captures_http_status() -> None:
    state = _FakeCubeOps()
    state.put_conflicts_remaining = 1
    server = _serve(state)
    try:
        client = GlobalEgressOpsClient(f"http://127.0.0.1:{server.server_port}")
        client.login()
        with pytest.raises(OpsError) as exc_info:
            client.replace_policy(deny_out=[], allow_out=[])
        assert exc_info.value.status == 409
    finally:
        server.shutdown()
        server.server_close()
