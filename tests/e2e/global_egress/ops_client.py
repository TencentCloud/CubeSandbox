# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Thin CubeOps HTTP client for the platform global egress policy E2E suite."""

from __future__ import annotations

import json
import time
from collections.abc import Callable
from typing import Any
from urllib.error import HTTPError
from urllib.parse import quote
from urllib.request import Request, urlopen

POLICY_PATH = "/api/v1/cluster/network/global-egress-policy"
INTERNAL_POLICY_PATH = "/internal/v1/cluster/network/global-egress-policy"


def canonical_allow_target(raw: str) -> str:
    """Stored form of a global allow entry.

    CubeOps accepts ``<ipv4>/32:<port>:<proto>`` and ``<ipv4>/32:icmp``, then
    stores the host without ``/32`` and the protocol in lowercase. Callers
    compare API output against this form, not the spelling they submitted.
    """
    text = raw.strip()
    host, sep, rest = text.partition(":")
    if sep:
        if host.endswith("/32"):
            host = host[:-3]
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

    def _request(
        self,
        method: str,
        path: str,
        body: Any | None = None,
        *,
        raw_body: bytes | None = None,
        auth: bool = True,
    ) -> tuple[int, Any]:
        url = f"{self.base_url}{path}"
        if raw_body is not None:
            data = raw_body
        elif body is not None:
            data = json.dumps(body).encode("utf-8")
        else:
            data = None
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
            raise OpsError(exc.code, exc.read().decode("utf-8", errors="replace")) from exc

    def login(self) -> None:
        status, payload = self._request(
            "POST",
            "/api/v1/auth/login",
            {"username": self.username, "password": self.password},
            auth=False,
        )
        if status != 200 or not isinstance(payload, dict) or not payload.get("accessToken"):
            raise OpsError(status, json.dumps(payload))
        self._token = payload["accessToken"]

    def list_nodes(self) -> list[dict[str, Any]]:
        _, payload = self._request("GET", "/api/v1/nodes")
        return payload or []

    def get_policy(self) -> dict[str, Any]:
        """Return GlobalEgressView from GET /api/v1/cluster/network/global-egress-policy."""
        _, payload = self._request("GET", POLICY_PATH)
        return payload or {}

    def replace_policy(
        self,
        *,
        revision: int | None = None,
        enabled: bool | None = None,
        deny_out: list[str] | None = None,
        allow_out: list[str] | None = None,
        auto_allow_default_dns: bool | None = None,
        auto_deny_node_local: bool | None = None,
        operator: str = "",
        use_internal: bool = False,
    ) -> dict[str, Any]:
        """PUT /cluster/network/global-egress-policy and return GlobalEgressView."""
        body: dict[str, Any] = {}
        if revision is not None:
            body["revision"] = revision
        if enabled is not None:
            body["enabled"] = enabled
        if deny_out is not None:
            body["deny_out"] = list(deny_out)
        if allow_out is not None:
            body["allow_out"] = list(allow_out)
        if auto_allow_default_dns is not None:
            body["auto_allow_default_dns"] = auto_allow_default_dns
        if auto_deny_node_local is not None:
            body["auto_deny_node_local"] = auto_deny_node_local
        base = INTERNAL_POLICY_PATH if use_internal else POLICY_PATH
        path = f"{base}?operator={quote(operator, safe='')}" if operator else base
        _, payload = self._request("PUT", path, body, auth=not use_internal)
        return payload or {}

    def update_policy(
        self,
        mutate: Callable[[dict[str, Any]], None],
        *,
        operator: str = "",
        use_internal: bool = False,
        retries: int = 5,
    ) -> dict[str, Any]:
        """Read-modify-write via GET -> PUT(revision) with 409 retry."""
        last_exc: Exception | None = None
        for attempt in range(retries):
            view = self.get_policy()
            spec = dict(view.get("spec") or {})
            spec["deny_out"] = list(spec.get("deny_out") or [])
            spec["allow_out"] = list(spec.get("allow_out") or [])
            mutate(spec)
            try:
                return self.replace_policy(
                    revision=view.get("revision"),
                    enabled=bool(spec.get("enabled", True)),
                    deny_out=spec["deny_out"],
                    allow_out=spec["allow_out"],
                    auto_allow_default_dns=bool(spec.get("auto_allow_default_dns", True)),
                    auto_deny_node_local=bool(spec.get("auto_deny_node_local", True)),
                    operator=operator,
                    use_internal=use_internal,
                )
            except OpsError as exc:
                last_exc = exc
                if exc.status == 409 and attempt + 1 < retries:
                    time.sleep(0.2 * (attempt + 1))
                    continue
                raise
        assert last_exc is not None
        raise last_exc

    def apply_defaults(
        self,
        *,
        operator: str = "e2e-defaults",
        use_internal: bool = False,
    ) -> dict[str, Any]:
        """Replace policy with built-in RFC 6890 defaults (enabled=True)."""
        return self.replace_policy(
            enabled=True,
            deny_out=list(DEFAULT_RFC6890_CIDRS),
            allow_out=[],
            auto_allow_default_dns=True,
            auto_deny_node_local=True,
            operator=operator,
            use_internal=use_internal,
        )

    def send_raw(
        self,
        method: str,
        path: str,
        raw_body: bytes | None = None,
        *,
        auth: bool = True,
    ) -> tuple[int, Any]:
        return self._request(method, path, raw_body=raw_body, auth=auth)

    def wait_converged(
        self,
        expected_revision: int | None = None,
        *,
        timeout: float = 45.0,
        interval: float = 1.0,
        require_nodes: bool = True,
    ) -> dict[str, Any]:
        """Poll GET until every online node reports synced at >= expected_revision."""
        deadline = time.monotonic() + timeout
        last: dict[str, Any] = {}
        while True:
            last = self.get_policy()
            desired_rev = (
                expected_revision
                if expected_revision is not None
                else int(last.get("revision") or 0)
            )
            nodes = last.get("nodes") or []
            online_nodes = [n for n in nodes if n.get("online", True)]
            if require_nodes and not online_nodes:
                if time.monotonic() >= deadline:
                    raise AssertionError(
                        f"no online nodes reported convergence within {timeout}s: {last}"
                    )
                time.sleep(interval)
                continue
            if all(
                n.get("status") == "synced"
                and int(n.get("applied_revision") or 0) >= desired_rev
                and not (n.get("last_error") or "")
                for n in online_nodes
            ):
                return last
            if time.monotonic() >= deadline:
                raise AssertionError(
                    f"global egress policy did not converge to revision={desired_rev} "
                    f"within {timeout}s: nodes={online_nodes!r}"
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
        """Restore a previously captured GlobalEgressView, retrying on transient 409 CAS conflicts."""
        spec = snapshot.get("spec") or {}
        last_exc: Exception | None = None
        for attempt in range(retries):
            try:
                view = self.replace_policy(
                    enabled=bool(spec.get("enabled", True)),
                    deny_out=list(spec.get("deny_out") or []),
                    allow_out=list(spec.get("allow_out") or []),
                    auto_allow_default_dns=bool(spec.get("auto_allow_default_dns", True)),
                    auto_deny_node_local=bool(spec.get("auto_deny_node_local", True)),
                    operator=operator,
                )
                return self.wait_converged(
                    view.get("revision"),
                    timeout=converge_timeout,
                    require_nodes=bool(snapshot.get("nodes")),
                )
            except OpsError as exc:
                last_exc = exc
                if exc.status == 409 and attempt + 1 < retries:
                    time.sleep(0.2 * (attempt + 1))
                    continue
                raise
        assert last_exc is not None
        raise last_exc
