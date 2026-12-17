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

_REQUIRED_PUT_FIELDS = (
    "revision",
    "deny_out",
    "allow_out",
)


class _FakeCubeOps:
    def __init__(self) -> None:
        self.lock = threading.Lock()
        self.spec: dict[str, Any] = {
            "deny_out": list(DEFAULT_RFC6890_CIDRS),
            "allow_out": [],
        }
        self.node_deny_enabled = True
        self.revision = 1
        self.updated_by = "bootstrap"
        self.node_polls_remaining = 0
        self.put_conflicts_remaining = 0
        self.on_put_conflict: Any = None
        self.put_count = 0

    def policy(self) -> dict[str, Any]:
        return {
            "spec": dict(self.spec),
            "revision": self.revision,
            "updated_by": self.updated_by,
        }

    def nodes(self) -> list[dict[str, Any]]:
        synced = self.node_polls_remaining <= 0
        if self.node_polls_remaining > 0:
            self.node_polls_remaining -= 1
        return [
            {
                "nodeID": "node-1",
                "hostIP": "10.0.0.10",
                "healthy": True,
                "globalEgress": {
                    "appliedRevision": self.revision if synced else max(0, self.revision - 1),
                    "denyEnabled": self.node_deny_enabled,
                    "denyCount": len(self.spec["deny_out"]) if self.node_deny_enabled else 0,
                    "allowCount": len(self.spec["allow_out"]),
                    "lastError": "",
                },
            }
        ]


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

        def do_POST(self) -> None:
            parsed = urlsplit(self.path)
            if parsed.path == "/api/v1/auth/login":
                self._send(200, {"accessToken": "test-jwt"})
                return
            self._send(404, {"error": "not found"})

        def do_GET(self) -> None:
            parsed = urlsplit(self.path)
            with state.lock:
                if parsed.path.endswith("/global-egress-policy"):
                    self._send(200, state.policy())
                    return
                if parsed.path == "/api/v1/nodes":
                    self._send(200, state.nodes())
                    return
            self._send(404, {"error": "not found"})

        def do_PUT(self) -> None:
            parsed = urlsplit(self.path)
            if not parsed.path.endswith("/global-egress-policy"):
                self._send(404, {"error": "not found"})
                return
            payload = self._read_json()
            op = parse_qs(parsed.query).get("operator", ["admin"])[0]
            if set(payload) != set(_REQUIRED_PUT_FIELDS) or None in payload.values():
                self._send(400, {"error": "expected revision and complete three-field spec"})
                return
            with state.lock:
                state.put_count += 1
                if state.put_conflicts_remaining > 0:
                    state.put_conflicts_remaining -= 1
                    if state.on_put_conflict is not None:
                        state.on_put_conflict(state)
                    self._send(409, {"error": "revision conflict"})
                    return
                if payload["revision"] != state.revision:
                    self._send(409, {"error": "revision mismatch"})
                    return
                for field in state.spec:
                    state.spec[field] = payload[field]
                state.revision += 1
                state.updated_by = op
                self._send(200, state.policy())

        def log_message(self, *_args: object) -> None:
            pass

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server


def test_wait_converged_polls_nodes_until_synced() -> None:
    state = _FakeCubeOps()
    state.node_polls_remaining = 2
    server = _serve(state)
    try:
        client = GlobalEgressOpsClient(f"http://127.0.0.1:{server.server_port}")
        client.login()
        with pytest.raises(ValueError, match="positive"):
            client.wait_converged(0)
        nodes = client.wait_converged(1, timeout=5.0, interval=0.05)
        assert len(nodes) == 1
        assert nodes[0]["globalEgress"]["appliedRevision"] == 1
    finally:
        server.shutdown()
        server.server_close()


def test_convergence_requires_original_nodes_and_error_free_reports(monkeypatch) -> None:
    client = GlobalEgressOpsClient("http://127.0.0.1:1")
    synced = {"healthy": True, "globalEgress": {"appliedRevision": 2, "denyEnabled": False}}
    nodes = [{"nodeID": "a", **synced}]
    monkeypatch.setattr(client, "list_nodes", lambda: nodes)
    baseline = {"a", "b"}
    for status in (
        None,
        {"healthy": False},
        {"healthy": True},
        {"healthy": True, "globalEgress": {"appliedRevision": 2}},
        {"healthy": True, "globalEgress": {"appliedRevision": 2, "denyEnabled": "false"}},
        {"healthy": True, "globalEgress": {**synced["globalEgress"], "lastError": "apply failed"}},
    ):
        nodes[1:] = [{"nodeID": "b", **status}] if status else []
        with pytest.raises(AssertionError, match="did not converge"):
            client.wait_converged(2, expected_nodes=baseline, timeout=0)
    nodes[1:] = [{"nodeID": "b", **synced}]
    assert client.wait_converged(2, expected_nodes=baseline, timeout=0) == nodes
    nodes.clear()
    assert client.wait_converged(2, require_nodes=False, timeout=0) == []


def test_update_policy_preserves_other_list_and_tracks_node_counts() -> None:
    state = _FakeCubeOps()
    server = _serve(state)
    try:
        client = GlobalEgressOpsClient(f"http://127.0.0.1:{server.server_port}")
        initial = client.get_policy()
        assert len(initial["spec"]["deny_out"]) == 14
        allow = ["10.96.0.10:53:udp", "10.96.0.10:53:tcp"]
        for enabled in (True, False):
            state.node_deny_enabled = enabled
            policy = client.update_policy(lambda s: s.update(allow_out=allow))
            assert policy["spec"] == {**initial["spec"], "allow_out": allow}
            (node,) = client.wait_converged(policy["revision"])
            status = node["globalEgress"]
            assert status["allowCount"] == 2
            assert status["denyEnabled"] is enabled
            assert status["denyCount"] == (14 if enabled else 0)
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
        assert restored["spec"] == before["spec"]
        assert state.put_conflicts_remaining == 0
        assert restored["updated_by"] == "e2e-restore"
    finally:
        server.shutdown()
        server.server_close()


def test_restore_snapshot_skips_put_when_unchanged() -> None:
    state = _FakeCubeOps()
    server = _serve(state)
    try:
        client = GlobalEgressOpsClient(f"http://127.0.0.1:{server.server_port}")
        client.login()
        before = client.get_policy()

        restored = client.restore_snapshot(before, operator="e2e-restore", converge_timeout=5.0)
        assert restored["revision"] == before["revision"]
        assert state.put_count == 0
    finally:
        server.shutdown()
        server.server_close()


def test_restore_snapshot_waits_without_put_when_revision_changed_but_spec_matches() -> None:
    state = _FakeCubeOps()
    server = _serve(state)
    try:
        client = GlobalEgressOpsClient(f"http://127.0.0.1:{server.server_port}")
        client.login()
        before = client.get_policy()

        # Simulate another writer advancing revision while leaving the spec identical.
        state.revision = 3
        state.node_polls_remaining = 2
        restored = client.restore_snapshot(before, operator="e2e-restore", converge_timeout=5.0)
        assert restored["revision"] == 3
        assert state.put_count == 0
        assert state.node_polls_remaining == 0
    finally:
        server.shutdown()
        server.server_close()


def test_restore_snapshot_skips_second_put_if_concurrent_writer_already_restored() -> None:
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
        state.put_count = 0
        state.put_conflicts_remaining = 1

        def _concurrent_restore(st: _FakeCubeOps) -> None:
            st.spec["allow_out"] = []
            st.revision += 1
            st.node_polls_remaining = 1

        state.on_put_conflict = _concurrent_restore
        restored = client.restore_snapshot(before, operator="e2e-restore", converge_timeout=5.0)
        assert restored["spec"]["allow_out"] == []
        assert restored["revision"] == 3
        assert state.put_count == 1
        assert state.node_polls_remaining == 0
    finally:
        server.shutdown()
        server.server_close()


def test_restore_snapshot_and_update_policy_reject_incomplete_spec_and_bad_retries() -> None:
    client = GlobalEgressOpsClient("http://127.0.0.1:1")
    with pytest.raises(ValueError, match="missing required fields"):
        client.restore_snapshot({"revision": 1, "spec": {"deny_out": []}})
    with pytest.raises(ValueError, match="missing spec"):
        client.restore_snapshot({"revision": 1})
    with pytest.raises(ValueError, match="retries"):
        client.update_policy(lambda _s: None, retries=0)
    with pytest.raises(ValueError, match="retries"):
        client.restore_snapshot(
            {
                "revision": 1,
                "spec": {
                    "deny_out": [],
                    "allow_out": [],
                },
            },
            retries=0,
        )


def test_canonical_allow_target_drops_host_prefix() -> None:
    assert canonical_allow_target("198.51.100.91/32:993:tcp") == "198.51.100.91:993:tcp"
    assert canonical_allow_target("198.51.100.91/32:993:TCP") == "198.51.100.91:993:tcp"
    assert canonical_allow_target("198.51.100.92/32:ICMP") == "198.51.100.92:icmp"
    assert canonical_allow_target("10.96.0.10:53:udp") == "10.96.0.10:53:udp"
    assert canonical_allow_target("198.51.100.0/24") == "198.51.100.0/24"


def test_ops_error_captures_http_status_on_stale_revision_and_partial_put() -> None:
    state = _FakeCubeOps()
    server = _serve(state)
    try:
        client = GlobalEgressOpsClient(f"http://127.0.0.1:{server.server_port}")
        client.login()
        with pytest.raises(OpsError) as exc_partial:
            client.replace_policy(revision=1, deny_out=[])
        assert exc_partial.value.status == 400

        with pytest.raises(OpsError) as exc_stale:
            client.replace_policy(
                revision=99,
                deny_out=[],
                allow_out=[],
            )
        assert exc_stale.value.status == 409
    finally:
        server.shutdown()
        server.server_close()
