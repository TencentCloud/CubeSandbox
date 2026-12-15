# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Shared CubeOps HTTP client for platform global egress policy E2E suites."""

from __future__ import annotations

import json
import time
from collections.abc import Callable
from typing import Any
from urllib.error import HTTPError
from urllib.parse import quote
from urllib.request import Request, urlopen

POLICY_PATH = "/api/v1/cluster/network/global-egress-policy"
NODES_PATH = "/api/v1/nodes"


def canonical_allow_target(raw: str) -> str:
    """Stored form of a global allow entry.

    CubeOps accepts ``<ipv4>/32:<port>:<proto>`` and ``<ipv4>/32:icmp``, then
    stores the host without ``/32`` and the protocol in lowercase. Callers
    compare API output against this form, not the spelling they submitted.
    """
    text = raw.strip()
    host, sep, rest = text.partition(":")
    if sep:
        host = host.removesuffix("/32")
        return f"{host}:{rest.lower()}"
    return text


DEFAULT_RFC6890_CIDRS: tuple[str, ...] = (
    "0.0.0.0/8",
    "10.0.0.0/8",
    "100.64.0.0/10",
    "127.0.0.0/8",
    "169.254.0.0/16",
    "172.16.0.0/12",
    "192.0.0.0/24",
    "192.0.2.0/24",
    "192.168.0.0/16",
    "198.18.0.0/15",
    "198.51.100.0/24",
    "203.0.113.0/24",
    "224.0.0.0/4",
    "240.0.0.0/4",
)


class OpsError(RuntimeError):
    def __init__(self, status: int, body: str) -> None:
        super().__init__(f"HTTP {status}: {body}")
        self.status = status
        self.body = body


class GlobalEgressOpsClient:
    def __init__(
        self,
        base_url: str,
        username: str = "admin",
        password: str = "admin",
        timeout: float = 30.0,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.username = username
        self.password = password
        self.timeout = timeout
        self._token: str | None = None

    def _send(
        self,
        method: str,
        path: str,
        body: Any | None = None,
        *,
        auth: bool = True,
    ) -> tuple[int, Any]:
        url = f"{self.base_url}{path}"
        data = json.dumps(body).encode("utf-8") if body is not None else None
        req = Request(url, data=data, method=method)
        if data is not None:
            req.add_header("Content-Type", "application/json")
        if auth and self._token:
            req.add_header("Authorization", f"Bearer {self._token}")
        try:
            with urlopen(req, timeout=self.timeout) as resp:
                raw = resp.read().decode("utf-8")
                return resp.status, (json.loads(raw) if raw else None)
        except HTTPError as exc:
            raise OpsError(
                exc.code, exc.read().decode("utf-8", errors="replace")
            ) from exc

    def _request(
        self,
        method: str,
        path: str,
        body: Any | None = None,
    ) -> tuple[int, Any]:
        try:
            return self._send(method, path, body)
        except OpsError as exc:
            if exc.status == 401 and self._token:
                self.login()
                return self._send(method, path, body)
            raise

    def login(self) -> None:
        status, payload = self._send(
            "POST",
            "/api/v1/auth/login",
            {"username": self.username, "password": self.password},
            auth=False,
        )
        if status != 200 or not isinstance(payload, dict) or not payload.get("accessToken"):
            raise OpsError(status, json.dumps(payload))
        self._token = payload["accessToken"]

    def list_nodes(self) -> list[dict[str, Any]]:
        _, payload = self._request("GET", NODES_PATH)
        return payload or []

    def get_policy(self) -> dict[str, Any]:
        """Return GlobalEgressPolicy from GET /api/v1/cluster/network/global-egress-policy."""
        _, payload = self._request("GET", POLICY_PATH)
        return payload or {}

    def replace_policy(
        self,
        *,
        revision: int | None = None,
        deny_enabled: bool | None = None,
        deny_out: list[str] | None = None,
        allow_out: list[str] | None = None,
        operator: str = "",
    ) -> dict[str, Any]:
        """PUT /cluster/network/global-egress-policy and return GlobalEgressPolicy."""
        body: dict[str, Any] = {}
        if revision is not None:
            body["revision"] = revision
        if deny_enabled is not None:
            body["deny_enabled"] = deny_enabled
        if deny_out is not None:
            body["deny_out"] = list(deny_out)
        if allow_out is not None:
            body["allow_out"] = list(allow_out)
        path = (
            f"{POLICY_PATH}?operator={quote(operator, safe='')}"
            if operator
            else POLICY_PATH
        )
        _, payload = self._request("PUT", path, body)
        return payload or {}

    def update_policy(
        self,
        mutate: Callable[[dict[str, Any]], None],
        *,
        operator: str = "",
        retries: int = 5,
    ) -> dict[str, Any]:
        """Read-modify-write via GET -> full PUT(revision) with 409 retry."""
        if retries < 1:
            raise ValueError(f"retries must be >= 1, got {retries}")
        attempt = 0
        while True:
            current = self.get_policy()
            spec = _extract_spec(current)
            mutate(spec)
            try:
                return self.replace_policy(
                    revision=int(current["revision"]),
                    operator=operator,
                    **spec,
                )
            except OpsError as exc:
                attempt += 1
                if exc.status == 409 and attempt < retries:
                    time.sleep(0.2 * attempt)
                    continue
                raise

    def wait_converged(
        self,
        expected_revision: int | None = None,
        *,
        timeout: float = 45.0,
        interval: float = 1.0,
        require_nodes: bool = True,
        expected_nodes: set[str] | None = None,
    ) -> list[dict[str, Any]]:
        """Require the baseline nodes to stay healthy and all healthy nodes to sync."""
        desired_rev = (
            expected_revision
            if expected_revision is not None
            else int(self.get_policy().get("revision") or 0)
        )
        if desired_rev <= 0:
            raise ValueError("expected a positive global egress revision")
        deadline = time.monotonic() + timeout
        while True:
            nodes = self.list_nodes()
            online_nodes = [n for n in nodes if n["healthy"]]
            missing = (expected_nodes or set()) - {n["nodeID"] for n in online_nodes}
            # A node may not have sent its first policy report yet.
            if not missing and (online_nodes or not require_nodes) and all(
                (ge := n.get("globalEgress") or {}).get("appliedRevision") == desired_rev
                and not ge.get("lastError")
                for n in online_nodes
            ):
                return online_nodes
            if time.monotonic() >= deadline:
                raise AssertionError(
                    f"global egress policy did not converge to revision={desired_rev} "
                    f"within {timeout}s: missing or unhealthy={sorted(missing)}, nodes={nodes!r}"
                )
            time.sleep(interval)

    def restore_snapshot(
        self,
        snapshot: dict[str, Any],
        *,
        operator: str = "e2e-restore",
        retries: int = 5,
        converge_timeout: float = 45.0,
    ) -> dict[str, Any]:
        """Restore a previously captured GlobalEgressPolicy, skipping PUT when unchanged.

        Re-checks equality on every 409 retry so an already-restored policy is
        never written again. Convergence wait uses ``require_nodes=False`` so
        teardown still restores control-plane state even if all nodes went
        offline mid-test.
        """
        if retries < 1:
            raise ValueError(f"retries must be >= 1, got {retries}")
        target = _extract_spec(snapshot)
        attempt = 0
        while True:
            current = self.get_policy()
            current_spec = _extract_spec(current)
            if current_spec == target:
                if current.get("revision") != snapshot.get("revision"):
                    self.wait_converged(
                        current["revision"],
                        timeout=converge_timeout,
                        require_nodes=False,
                    )
                return current
            try:
                updated = self.replace_policy(
                    revision=int(current["revision"]),
                    operator=operator,
                    **target,
                )
            except OpsError as exc:
                attempt += 1
                if exc.status == 409 and attempt < retries:
                    time.sleep(0.2 * attempt)
                    continue
                raise
            self.wait_converged(
                updated["revision"],
                timeout=converge_timeout,
                require_nodes=False,
            )
            return updated


_REQUIRED_SPEC_FIELDS = ("deny_enabled", "deny_out", "allow_out")


def _extract_spec(policy: dict[str, Any]) -> dict[str, Any]:
    if "spec" not in policy:
        raise ValueError(f"policy missing spec object: {policy!r}")
    spec = policy["spec"]
    if not isinstance(spec, dict):
        raise TypeError("policy spec must be an object")
    missing = [k for k in _REQUIRED_SPEC_FIELDS if k not in spec or spec[k] is None]
    if missing:
        raise ValueError(f"policy spec missing required fields {missing}: {spec!r}")
    return {
        "deny_enabled": bool(spec["deny_enabled"]),
        "deny_out": list(spec["deny_out"]),
        "allow_out": list(spec["allow_out"]),
    }
