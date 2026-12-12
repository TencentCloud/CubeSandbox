# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Hermetic unit tests for framework.global_egress temporary exemption helper."""

from __future__ import annotations

import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

import pytest

from framework.global_egress import _normalize_target, temporary_global_allow_out

pytestmark = [pytest.mark.framework]


class _FakeOps:
    def __init__(
        self,
        initial_allow: list[str] | None = None,
        *,
        deny_out: list[str] | None = None,
        auto_deny_node_local: bool = True,
        node_host_ip: str = "9.135.152.214",
    ) -> None:
        self.lock = threading.Lock()
        self.allow_out: list[str] = list(initial_allow or [])
        self.deny_out: list[str] = list(
            deny_out if deny_out is not None else ["10.0.0.0/8", "172.16.0.0/12"]
        )
        self.auto_deny_node_local = auto_deny_node_local
        self.node_host_ip = node_host_ip
        self.revision = 1
        self.conflicts_remaining = 0
        self.patch_calls = 0
        self.drifted_polls_after_patch = 0
        self._drifted_polls_remaining = 0
        self.valid_token = "tok-1"
        self.login_counter = 0
        self.fail_next_patch_status: int | None = None

    def view(self, *, consume_drift: bool = True) -> dict[str, Any]:
        synced = self._drifted_polls_remaining <= 0
        if consume_drift and self._drifted_polls_remaining > 0:
            self._drifted_polls_remaining -= 1
        return {
            "spec": {
                "deny_out": list(self.deny_out),
                "allow_out": list(self.allow_out),
                "auto_allow_default_dns": True,
                "auto_deny_node_local": self.auto_deny_node_local,
            },
            "revision": self.revision,
            "spec_hash": f"sha256:r{self.revision}",
            "nodes": [
                {
                    "node_id": "node-1",
                    "host_ip": self.node_host_ip,
                    "online": True,
                    "status": "synced" if synced else "drifted",
                    "actual_hash": (
                        f"sha256:r{self.revision}" if synced else "sha256:old"
                    ),
                    "last_error": "",
                }
            ],
        }


def _start_ops(state: _FakeOps):
    class Handler(BaseHTTPRequestHandler):
        def _send(self, status: int, body: Any) -> None:
            raw = json.dumps(body).encode("utf-8")
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def _authorized(self) -> bool:
            return self.headers.get("Authorization") == f"Bearer {state.valid_token}"

        def do_POST(self) -> None:  # noqa: N802
            if self.path == "/api/v1/auth/login":
                with state.lock:
                    state.login_counter += 1
                    state.valid_token = f"tok-{state.login_counter}"
                    tok = state.valid_token
                self._send(200, {"accessToken": tok})
                return
            self._send(404, {})

        def do_GET(self) -> None:  # noqa: N802
            with state.lock:
                if not self._authorized():
                    self._send(401, {"error": "expired"})
                    return
                self._send(200, state.view())

        def do_PATCH(self) -> None:  # noqa: N802
            length = int(self.headers.get("Content-Length", "0"))
            payload = json.loads(self.rfile.read(length).decode("utf-8"))
            with state.lock:
                if not self._authorized():
                    self._send(401, {"error": "expired"})
                    return
                if state.fail_next_patch_status is not None:
                    code = state.fail_next_patch_status
                    state.fail_next_patch_status = None
                    self._send(code, {"error": "injected failure"})
                    return
                if state.conflicts_remaining > 0:
                    state.conflicts_remaining -= 1
                    self._send(409, {"error": "conflict"})
                    return
                state.patch_calls += 1
                for item in payload.get("add_allow_out") or []:
                    canon = _normalize_target(item)
                    if canon and canon not in state.allow_out:
                        state.allow_out.append(canon)
                for item in payload.get("remove_allow_out") or []:
                    canon = _normalize_target(item)
                    state.allow_out = [x for x in state.allow_out if x != canon]
                state.revision += 1
                state._drifted_polls_remaining = state.drifted_polls_after_patch
                self._send(200, {"view": state.view(consume_drift=False)})

        def log_message(self, *_args: object) -> None:
            pass

    srv = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv


def test_normalize_target_matches_cubeops_canonical_form() -> None:
    assert _normalize_target("10.0.0.1") == "10.0.0.1/32"
    assert _normalize_target("10.1.2.3/32:443:TCP") == "10.1.2.3:443:tcp"
    assert _normalize_target("198.51.100.9/32:ICMP") == "198.51.100.9:icmp"
    assert _normalize_target("10.20.0.5/24") == "10.20.0.0/24"
    assert _normalize_target("example.com") == ""
    assert _normalize_target("10.0.0.0/24:443:tcp") == ""


def test_temporary_allow_adds_refcounts_and_preserves_preexisting(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    state = _FakeOps(initial_allow=["10.0.0.1/32", "10.1.2.3:443:tcp"])
    state.conflicts_remaining = 1
    srv = _start_ops(state)
    try:
        monkeypatch.setenv("CUBEOPS_URL", f"http://127.0.0.1:{srv.server_port}")
        monkeypatch.setenv("SDK_E2E_AUTO_EXEMPT_GLOBAL_EGRESS", "1")

        # Nested contexts simulate two concurrent xdist workers leasing the same IP
        # and port-scoped target spelled with/without /32 and uppercase protocol.
        with temporary_global_allow_out(
            ["10.0.0.1", "10.0.0.2", "10.1.2.3/32:443:TCP", "10.1.2.4/32:8080:TCP"],
            state_dir=tmp_path,
        ) as active1:
            assert active1 is True
            assert sorted(state.allow_out) == [
                "10.0.0.1/32",
                "10.0.0.2/32",
                "10.1.2.3:443:tcp",
                "10.1.2.4:8080:tcp",
            ]
            with temporary_global_allow_out(
                ["10.0.0.2", "10.1.2.4:8080:tcp"], state_dir=tmp_path
            ) as active2:
                assert active2 is True
                assert "10.1.2.4:8080:tcp" in state.allow_out
            # Inner lease released, outer lease still active -> entries remain!
            assert "10.0.0.2/32" in state.allow_out
            assert "10.1.2.4:8080:tcp" in state.allow_out

        # Outer lease released -> temporary entries removed, pre-existing preserved!
        assert sorted(state.allow_out) == ["10.0.0.1/32", "10.1.2.3:443:tcp"]
    finally:
        srv.shutdown()
        srv.server_close()


def test_only_if_denied_exempts_deny_out_and_node_ip_but_skips_public(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    state = _FakeOps(
        deny_out=["172.16.0.0/12"],
        auto_deny_node_local=True,
        node_host_ip="9.135.152.214",
    )
    srv = _start_ops(state)
    try:
        monkeypatch.setenv("CUBEOPS_URL", f"http://127.0.0.1:{srv.server_port}")
        monkeypatch.setenv("SDK_E2E_AUTO_EXEMPT_GLOBAL_EGRESS", "1")

        # Public IP and hostname are not denied -> no PATCH, no revision bump.
        with temporary_global_allow_out(
            ["8.8.8.8", "example.com"], only_if_denied=True, state_dir=tmp_path
        ) as active:
            assert active is True
            assert state.patch_calls == 0
            assert state.allow_out == []

        # RFC 6890 port target + non-RFC6890 node IP are both denied -> exempted.
        with temporary_global_allow_out(
            ["172.19.0.1:12865:tcp", "9.135.152.214", "1.1.1.1:80:tcp"],
            only_if_denied=True,
            state_dir=tmp_path,
        ) as active:
            assert active is True
            assert sorted(state.allow_out) == [
                "172.19.0.1:12865:tcp",
                "9.135.152.214/32",
            ]
        assert state.allow_out == []
    finally:
        srv.shutdown()
        srv.server_close()


def test_temporary_allow_waits_for_convergence_on_reuse_and_teardown(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    state = _FakeOps()
    state.drifted_polls_after_patch = 1
    srv = _start_ops(state)
    try:
        monkeypatch.setenv("CUBEOPS_URL", f"http://127.0.0.1:{srv.server_port}")
        monkeypatch.setenv("SDK_E2E_AUTO_EXEMPT_GLOBAL_EGRESS", "1")

        with temporary_global_allow_out(["10.0.0.5"], state_dir=tmp_path) as active1:
            assert active1 is True
            assert state._drifted_polls_remaining == 0
            # Simulate an in-flight convergence when a second worker reuses the lease:
            # 1 drifted poll for the initial GET under lock + 1 for _wait_converged.
            state._drifted_polls_remaining = 2
            with temporary_global_allow_out(["10.0.0.5"], state_dir=tmp_path) as active2:
                assert active2 is True
                assert state._drifted_polls_remaining == 0
        # Teardown remove_allow_out must also wait until nodes converge.
        assert state.allow_out == []
        assert state._drifted_polls_remaining == 0
    finally:
        srv.shutdown()
        srv.server_close()


def test_temporary_allow_cleans_up_on_test_failure_and_expired_token(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    state = _FakeOps()
    srv = _start_ops(state)
    try:
        monkeypatch.setenv("CUBEOPS_URL", f"http://127.0.0.1:{srv.server_port}")
        monkeypatch.setenv("SDK_E2E_AUTO_EXEMPT_GLOBAL_EGRESS", "1")

        with pytest.raises(AssertionError, match="boom"):
            with temporary_global_allow_out(["10.0.0.7"], state_dir=tmp_path):
                assert state.allow_out == ["10.0.0.7/32"]
                # Simulate JWT expiring while a long test body runs.
                state.valid_token = "rotated-expired"
                raise AssertionError("boom")

        assert state.allow_out == []
        assert state.login_counter >= 2
    finally:
        srv.shutdown()
        srv.server_close()


def test_temporary_allow_cleans_up_if_interrupted_during_convergence(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    import framework.global_egress as ge

    state = _FakeOps()
    srv = _start_ops(state)
    real_wait = ge._wait_converged
    interrupted_once = False

    def _interrupt_first(*args: Any, **kwargs: Any) -> None:
        nonlocal interrupted_once
        if not interrupted_once:
            interrupted_once = True
            raise KeyboardInterrupt("ctrl-c during converge")
        real_wait(*args, **kwargs)

    try:
        monkeypatch.setenv("CUBEOPS_URL", f"http://127.0.0.1:{srv.server_port}")
        monkeypatch.setenv("SDK_E2E_AUTO_EXEMPT_GLOBAL_EGRESS", "1")
        monkeypatch.setattr(ge, "_wait_converged", _interrupt_first)

        with pytest.raises(KeyboardInterrupt):
            with temporary_global_allow_out(["10.0.0.8"], state_dir=tmp_path):
                pytest.fail("body should not execute after convergence interrupt")

        assert state.allow_out == []
    finally:
        srv.shutdown()
        srv.server_close()


def test_temporary_allow_failed_patch_does_not_leak_reused_lease_or_lock(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    state = _FakeOps()
    srv = _start_ops(state)
    try:
        monkeypatch.setenv("CUBEOPS_URL", f"http://127.0.0.1:{srv.server_port}")
        monkeypatch.setenv("SDK_E2E_AUTO_EXEMPT_GLOBAL_EGRESS", "1")

        with temporary_global_allow_out(["10.0.0.11"], state_dir=tmp_path) as outer:
            assert outer is True
            assert state.allow_out == ["10.0.0.11/32"]

            # Inner call reuses 10.0.0.11 and tries to add 10.0.0.12, but PATCH fails.
            state.fail_next_patch_status = 500
            with temporary_global_allow_out(
                ["10.0.0.11", "10.0.0.12"], state_dir=tmp_path
            ) as inner:
                assert inner is False
                # Lock must already be released so another acquisition does not deadlock.
                with temporary_global_allow_out(["10.0.0.13"], state_dir=tmp_path) as third:
                    assert third is True
                    assert "10.0.0.13/32" in state.allow_out
                assert "10.0.0.13/32" not in state.allow_out

        # Outer lease count was never inflated by failed inner call -> 10.0.0.11 removed.
        assert state.allow_out == []
    finally:
        srv.shutdown()
        srv.server_close()


def test_temporary_allow_noops_when_disabled(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    monkeypatch.setenv("SDK_E2E_AUTO_EXEMPT_GLOBAL_EGRESS", "0")
    with temporary_global_allow_out(["10.0.0.9"], state_dir=tmp_path) as active:
        assert active is False
