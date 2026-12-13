# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Hermetic unit tests for framework.global_egress temporary exemption helper."""

from __future__ import annotations

import json
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer
from typing import Any

import pytest

from framework.global_egress import _normalize_target, temporary_global_allow_out

pytestmark = [pytest.mark.framework]


class _FakeCubeOps:
    def __init__(self, *, enabled: bool = True, allow_out: list[str] | None = None) -> None:
        self.revision = 1
        self.put_count = 0
        self.spec: dict[str, Any] = {
            "enabled": enabled,
            "deny_out": ["10.0.0.0/8", "192.168.0.0/16"],
            "allow_out": list(allow_out or []),
            "auto_allow_default_dns": True,
            "auto_deny_node_local": True,
        }
        self._server = HTTPServer(("127.0.0.1", 0), self._make_handler())
        self.url = f"http://127.0.0.1:{self._server.server_port}"
        threading.Thread(target=self._server.serve_forever, daemon=True).start()

    def close(self) -> None:
        self._server.shutdown()
        self._server.server_close()

    def _make_handler(self):
        state = self

        class _H(BaseHTTPRequestHandler):
            def log_message(self, fmt: str, *args: object) -> None:
                return

            def _send(self, code: int, payload: Any) -> None:
                raw = json.dumps(payload).encode()
                self.send_response(code)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_POST(self) -> None:
                self._send(200, {"accessToken": "tok"})

            def do_GET(self) -> None:
                if self.path.startswith("/api/v1/nodes"):
                    self._send(200, [{"nodeID": "n1", "hostIP": "9.135.152.214", "globalEgress": {"appliedRevision": state.revision}}])
                else:
                    self._send(200, {"revision": state.revision, "spec": state.spec})

            def do_PUT(self) -> None:
                body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", "0"))))
                state.revision += 1
                state.put_count += 1
                state.spec = {k: body[k] for k in ("enabled", "deny_out", "allow_out", "auto_allow_default_dns", "auto_deny_node_local")}
                self._send(200, {"revision": state.revision, "spec": state.spec})

        return _H


def test_normalize_target() -> None:
    assert _normalize_target("10.0.0.5") == "10.0.0.5/32"
    assert _normalize_target("10.0.0.5/32:8080:TCP") == "10.0.0.5:8080:tcp"
    assert _normalize_target("10.0.0.5:ICMP") == "10.0.0.5:icmp"
    assert _normalize_target("example.com") == ""


def test_disabled_policy_is_zero_write_noop(monkeypatch: pytest.MonkeyPatch) -> None:
    srv = _FakeCubeOps(enabled=False)
    try:
        monkeypatch.setenv("CUBEOPS_URL", srv.url)
        with temporary_global_allow_out(["10.0.0.5"]) as active:
            assert active is False
        assert srv.put_count == 0
    finally:
        srv.close()


def test_adds_missing_target_and_restores_preserving_preexisting(monkeypatch: pytest.MonkeyPatch) -> None:
    srv = _FakeCubeOps(enabled=True, allow_out=["10.0.0.99/32"])
    try:
        monkeypatch.setenv("CUBEOPS_URL", srv.url)
        with temporary_global_allow_out(["10.0.0.5", "10.0.0.99"]) as active:
            assert active is True
            assert srv.spec["allow_out"] == ["10.0.0.99/32", "10.0.0.5/32"]
        assert srv.spec["allow_out"] == ["10.0.0.99/32"]
        assert srv.put_count == 2
    finally:
        srv.close()


def test_only_if_denied_skips_public_ip_and_exempts_node_local(monkeypatch: pytest.MonkeyPatch) -> None:
    srv = _FakeCubeOps(enabled=True)
    try:
        monkeypatch.setenv("CUBEOPS_URL", srv.url)
        with temporary_global_allow_out(["1.1.1.1:80:tcp"], only_if_denied=True):
            assert srv.put_count == 0
        with temporary_global_allow_out(["9.135.152.214:8080:tcp"], only_if_denied=True):
            assert "9.135.152.214:8080:tcp" in srv.spec["allow_out"]
        assert srv.spec["allow_out"] == []
    finally:
        srv.close()
