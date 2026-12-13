# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Lightweight temporary platform global_allow_out exemptions for SDK E2E.

Tests that modify platform global egress policy are grouped into
``@pytest.mark.xdist_group("global_egress")`` so pytest-xdist serializes them
without needing cross-process file locks or lease files.

When global egress enforcement is disabled (the default on fresh installs),
``temporary_global_allow_out`` returns immediately with zero CubeOps writes.
When enabled, it adds any missing targets, waits for node convergence, and
removes only the targets it added on exit.
"""

from __future__ import annotations

import contextlib
import importlib.util
import ipaddress
import os
import sys
from collections.abc import Iterator, Sequence
from pathlib import Path
from typing import Any
from urllib.error import URLError


def _load_shared_ops_client():
    mod_name = "_cubesandbox_shared_global_egress_ops_client"
    existing = sys.modules.get(mod_name)
    if existing is not None:
        return existing
    ops_path = Path(__file__).resolve().parents[2] / "global_egress" / "ops_client.py"
    spec = importlib.util.spec_from_file_location(mod_name, ops_path)
    if spec is None or spec.loader is None:
        raise ImportError(f"cannot load shared ops_client from {ops_path}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[mod_name] = module
    spec.loader.exec_module(module)
    return module


_ops_client = _load_shared_ops_client()
GlobalEgressOpsClient = _ops_client.GlobalEgressOpsClient
OpsError = _ops_client.OpsError
_node_host_ip = _ops_client.node_host_ip


def _auto_exempt_enabled() -> bool:
    raw = os.environ.get("SDK_E2E_AUTO_EXEMPT_GLOBAL_EGRESS", "1").strip().lower()
    return raw not in {"0", "false", "no", "off"}


def _new_ops_client() -> Any:
    return GlobalEgressOpsClient(
        os.environ.get("CUBEOPS_URL", "http://127.0.0.1:3010").strip().rstrip("/"),
        username=os.environ.get("CUBEOPS_USERNAME", "admin"),
        password=os.environ.get("CUBEOPS_PASSWORD", "admin"),
        timeout=15.0,
    )


def _normalize_target(raw: str) -> str:
    text = raw.strip()
    if not text:
        return ""
    if ":" in text:
        parts = text.split(":")
        host = parts[0].removesuffix("/32")
        try:
            host = str(ipaddress.IPv4Address(host))
        except ValueError:
            return ""
        if len(parts) == 2 and parts[1].lower() == "icmp":
            return f"{host}:icmp"
        if len(parts) == 3 and parts[2].lower() in {"tcp", "udp"}:
            try:
                port = int(parts[1])
            except ValueError:
                return ""
            if 1 <= port <= 65535:
                return f"{host}:{port}:{parts[2].lower()}"
        return ""
    try:
        if "/" in text:
            return str(ipaddress.IPv4Network(text, strict=False))
        return f"{ipaddress.IPv4Address(text)}/32"
    except ValueError:
        return ""


def _is_denied_by_policy(
    canonical: str, policy: dict[str, Any], nodes: list[dict[str, Any]]
) -> bool:
    spec = policy.get("spec") or {}
    if not spec.get("enabled", False):
        return False
    host = canonical.split(":", 1)[0]
    try:
        target_net = ipaddress.IPv4Network(host if "/" in host else f"{host}/32", strict=False)
    except ValueError:
        return False
    for cidr in spec.get("deny_out") or []:
        with contextlib.suppress(ValueError):
            if target_net.overlaps(ipaddress.IPv4Network(str(cidr), strict=False)):
                return True
    if spec.get("auto_deny_node_local", True):
        for node in nodes:
            if hip := _node_host_ip(node or {}):
                with contextlib.suppress(ValueError):
                    if target_net.overlaps(ipaddress.IPv4Network(f"{hip}/32", strict=False)):
                        return True
    return False


@contextlib.contextmanager
def temporary_global_allow_out(
    targets: Sequence[str],
    *,
    only_if_denied: bool = False,
    converge_timeout: float = 45.0,
) -> Iterator[bool]:
    """Ensure ``targets`` are exempted in platform ``global_allow_out`` when enabled."""
    normalized = sorted({n for raw in targets if (n := _normalize_target(raw))})
    if not normalized or not _auto_exempt_enabled():
        yield False
        return

    client = _new_ops_client()
    try:
        client.login()
        policy = client.get_policy()
    except (OpsError, URLError, OSError, ValueError):
        yield False
        return

    spec = (policy or {}).get("spec") or {}
    if not spec.get("enabled", False):
        yield False
        return

    candidates = normalized
    if only_if_denied:
        nodes: list[dict[str, Any]] = []
        if spec.get("auto_deny_node_local", True):
            with contextlib.suppress(OpsError, URLError, OSError, ValueError):
                nodes = client.list_nodes()
        candidates = [e for e in normalized if _is_denied_by_policy(e, policy, nodes)]

    existing = {c for item in (spec.get("allow_out") or []) if (c := _normalize_target(str(item)))}
    added = [e for e in candidates if e not in existing]
    if added:
        try:
            updated = client.update_policy(
                lambda s: s["allow_out"].extend(added),
                operator="sdk-e2e",
                initial_policy=policy,
            )
            with contextlib.suppress(AssertionError, OpsError, URLError, OSError, ValueError):
                client.wait_converged(int(updated["revision"]), timeout=converge_timeout, interval=0.5)
        except (OpsError, URLError, OSError, ValueError):
            yield False
            return

    try:
        yield True
    finally:
        if added:
            remove_set = set(added)
            with contextlib.suppress(AssertionError, OpsError, URLError, OSError, ValueError):
                restored = client.update_policy(
                    lambda s: s.__setitem__(
                        "allow_out",
                        [x for x in (s.get("allow_out") or []) if _normalize_target(str(x)) not in remove_set],
                    ),
                    operator="sdk-e2e",
                )
                client.wait_converged(int(restored["revision"]), timeout=converge_timeout, interval=0.5)


def ensure_global_allow_out(
    request: Any,
    targets: Sequence[str],
    *,
    only_if_denied: bool = False,
    converge_timeout: float = 45.0,
) -> bool:
    """Enter ``temporary_global_allow_out`` and bind cleanup to pytest ``request``."""
    cm = temporary_global_allow_out(
        targets, only_if_denied=only_if_denied, converge_timeout=converge_timeout
    )
    active = cm.__enter__()
    request.addfinalizer(lambda: cm.__exit__(None, None, None))
    return active
