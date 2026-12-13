# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Cross-worker safe temporary platform global_allow_out exemptions for SDK E2E.

CubeSandbox's default platform global egress policy blocks all 14 RFC 6890
non-public CIDRs and node-local IPs (``auto_deny_node_local: true``), which
takes precedence over sandbox-level ``allow_out``. Tests that intentionally
exercise node-local services or same-host ``nodeIP:hostPort`` hairpin (or a
private-IP CubeProxy) wrap their run in ``temporary_global_allow_out(...)``.
Pass ``only_if_denied=True`` when a destination might be either public or
covered by the cluster's active ``deny_out`` / ``auto_deny_node_local`` rules
so public targets do not cause unnecessary policy revisions.

Coordination across ``pytest -n`` (xdist) workers uses a per-UID ``fcntl.flock``
and a small reference-counted lease file so:
- Entries already present in the cluster policy before any test touched them are
  never removed on teardown.
- Entries added by one worker stay present until the last worker holding a lease
  on that entry exits.
- If CubeOps is unreachable or ``SDK_E2E_AUTO_EXEMPT_GLOBAL_EGRESS=0``, the
  context manager degrades gracefully to a no-op (for clusters where an operator
  pre-configured exemptions externally).
"""

from __future__ import annotations

import contextlib
import ipaddress
import json
import os
import tempfile
import time
from collections.abc import Callable, Iterator, Sequence
from pathlib import Path
from typing import Any
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen

try:
    import fcntl
except ImportError:  # pragma: no cover - non-POSIX fallback
    fcntl = None  # type: ignore[assignment]

_POLICY_PATH = "/api/v1/cluster/network/global-egress-policy"
_UID = getattr(os, "getuid", lambda: "shared")()
_STATE_DIR = Path(tempfile.gettempdir()) / f"cube-sdk-e2e-global-egress-{_UID}"


def _auto_exempt_enabled() -> bool:
    raw = os.environ.get("SDK_E2E_AUTO_EXEMPT_GLOBAL_EGRESS", "1").strip().lower()
    return raw not in {"0", "false", "no", "off"}


def _ops_url() -> str:
    return os.environ.get("CUBEOPS_URL", "http://127.0.0.1:3010").strip().rstrip("/")


def _parse_ipv4_host(raw: str) -> str | None:
    text = raw.strip()
    if not text or ":" in text:
        return None
    if "/" in text:
        addr, prefix = text.split("/", 1)
        if prefix != "32":
            return None
        text = addr
    try:
        return str(ipaddress.IPv4Address(text))
    except ValueError:
        return None


def _normalize_target(raw: str) -> str:
    """Return CubeOps's canonical form for an IPv4 CIDR or port-scoped target.

    Returns ``""`` for empty strings or non-IPv4 targets (e.g. hostnames) so
    callers that pass configurable endpoints do not crash on DNS names.
    """
    text = raw.strip()
    if not text:
        return ""
    if ":" in text:
        parts = text.split(":")
        if len(parts) == 2:
            host = _parse_ipv4_host(parts[0])
            if host is None or parts[1].lower() != "icmp":
                return ""
            return f"{host}:icmp"
        if len(parts) == 3:
            host = _parse_ipv4_host(parts[0])
            proto = parts[2].lower()
            if host is None or proto not in {"tcp", "udp"}:
                return ""
            try:
                port = int(parts[1])
            except ValueError:
                return ""
            if not (1 <= port <= 65535):
                return ""
            return f"{host}:{port}:{proto}"
        return ""
    if "/" in text:
        try:
            return str(ipaddress.IPv4Network(text, strict=False))
        except ValueError:
            return ""
    try:
        return f"{ipaddress.IPv4Address(text)}/32"
    except ValueError:
        return ""


def _target_network(canonical: str) -> ipaddress.IPv4Network | None:
    host = canonical.split(":", 1)[0]
    try:
        if "/" in host:
            return ipaddress.IPv4Network(host, strict=False)
        return ipaddress.IPv4Network(f"{host}/32", strict=False)
    except ValueError:
        return None


def _is_denied_by_view(canonical: str, view: dict[str, Any]) -> bool:
    """Report whether ``canonical`` overlaps the cluster's active deny rules.

    Returns ``False`` immediately when global egress enforcement is disabled
    (``spec.enabled == False``). Otherwise checks both ``spec.deny_out`` CIDRs
    and (when ``auto_deny_node_local`` is enabled) each registered node's
    ``host_ip``.
    """
    spec = view.get("spec") or {}
    if not spec.get("enabled", True):
        return False

    target_net = _target_network(canonical)
    if target_net is None:
        return False

    for cidr in spec.get("deny_out") or []:
        try:
            if target_net.overlaps(ipaddress.IPv4Network(str(cidr), strict=False)):
                return True
        except ValueError:
            continue

    if spec.get("auto_deny_node_local", True):
        for node in view.get("nodes") or []:
            host_ip = str((node or {}).get("host_ip") or "").strip()
            if not host_ip:
                continue
            try:
                node_net = ipaddress.IPv4Network(
                    f"{ipaddress.IPv4Address(host_ip)}/32", strict=False
                )
            except ValueError:
                continue
            if target_net.overlaps(node_net):
                return True

    return False


def _http_json(
    method: str,
    url: str,
    body: dict[str, Any] | None = None,
    *,
    token: str | None = None,
    timeout: float = 15.0,
) -> tuple[int, Any]:
    data = json.dumps(body).encode("utf-8") if body is not None else None
    req = Request(url, data=data, method=method)
    if data is not None:
        req.add_header("Content-Type", "application/json")
    if token:
        req.add_header("Authorization", f"Bearer {token}")
    with urlopen(req, timeout=timeout) as resp:
        raw = resp.read().decode("utf-8")
        return resp.status, (json.loads(raw) if raw else None)


def _login(base_url: str, timeout: float = 10.0) -> str | None:
    username = os.environ.get("CUBEOPS_USERNAME", "admin")
    password = os.environ.get("CUBEOPS_PASSWORD", "admin")
    try:
        status, payload = _http_json(
            "POST",
            f"{base_url}/api/v1/auth/login",
            {"username": username, "password": password},
            timeout=timeout,
        )
    except (HTTPError, URLError, OSError, ValueError):
        return None
    if status != 200 or not isinstance(payload, dict):
        return None
    return payload.get("accessToken") or None


def _get_view_with_auth(
    base_url: str, token: str
) -> tuple[dict[str, Any] | None, str]:
    url = f"{base_url}{_POLICY_PATH}"
    active_token = token
    for attempt in range(2):
        try:
            _, payload = _http_json("GET", url, token=active_token)
            return (payload if isinstance(payload, dict) else None), active_token
        except HTTPError as exc:
            if exc.code == 401 and attempt == 0:
                refreshed = _login(base_url)
                if refreshed:
                    active_token = refreshed
                    continue
            return None, active_token
        except (URLError, OSError, ValueError):
            return None, active_token
    return None, active_token


def _put_allow_out_with_retry(
    base_url: str,
    token: str,
    mutate_allow: Callable[[list[str]], list[str]],
    *,
    initial_view: dict[str, Any] | None = None,
    retries: int = 6,
) -> tuple[dict[str, Any] | None, str]:
    """Read-modify-write ``allow_out`` via GET -> PUT(revision) with 409 retry."""
    put_url = f"{base_url}{_POLICY_PATH}?operator=sdk-e2e"
    active_token = token
    reauthenticated = False
    view = initial_view

    for attempt in range(retries):
        if view is None:
            view, active_token = _get_view_with_auth(base_url, active_token)
            if view is None:
                return None, active_token

        spec = view.get("spec") or {}
        current_allow = [
            c
            for raw_item in (spec.get("allow_out") or [])
            if (c := _normalize_target(str(raw_item)))
        ]
        next_allow = mutate_allow(list(current_allow))
        body: dict[str, Any] = {
            "revision": view.get("revision"),
            "allow_out": next_allow,
        }
        try:
            _, payload = _http_json("PUT", put_url, body, token=active_token)
            return (payload if isinstance(payload, dict) else {}), active_token
        except HTTPError as exc:
            if exc.code == 401 and not reauthenticated:
                refreshed = _login(base_url)
                if refreshed:
                    active_token = refreshed
                    reauthenticated = True
                    continue
            if exc.code == 409 and attempt + 1 < retries:
                view = None  # re-read latest revision before retrying
                time.sleep(0.2 * (attempt + 1))
                continue
            return None, active_token
        except (URLError, OSError, ValueError):
            return None, active_token
    return None, active_token


def _wait_converged(
    base_url: str,
    token: str,
    expected_revision: int,
    *,
    timeout: float = 45.0,
) -> None:
    deadline = time.monotonic() + timeout
    url = f"{base_url}{_POLICY_PATH}"
    active_token = token
    reauthenticated = False
    while time.monotonic() < deadline:
        try:
            _, view = _http_json("GET", url, token=active_token, timeout=10.0)
        except HTTPError as exc:
            if exc.code == 401 and not reauthenticated:
                refreshed = _login(base_url)
                if refreshed:
                    active_token = refreshed
                    reauthenticated = True
                    continue
            time.sleep(0.5)
            continue
        except (URLError, OSError, ValueError):
            time.sleep(0.5)
            continue
        nodes = (view or {}).get("nodes") or []
        online = [n for n in nodes if n.get("online", True)]
        if online and all(
            n.get("status") == "synced"
            and int(n.get("applied_revision") or 0) >= expected_revision
            and not (n.get("last_error") or "")
            for n in online
        ):
            return
        time.sleep(0.5)


@contextlib.contextmanager
def _lease_lock(state_dir: Path) -> Iterator[Path]:
    state_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
    lock_path = state_dir / "leases.lock"
    leases_path = state_dir / "leases.json"
    fd = os.open(lock_path, os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600)
    handle = os.fdopen(fd, "r+")
    try:
        if fcntl is not None:
            fcntl.flock(handle.fileno(), fcntl.LOCK_EX)
        yield leases_path
    finally:
        with contextlib.suppress(Exception):
            if fcntl is not None:
                fcntl.flock(handle.fileno(), fcntl.LOCK_UN)
        with contextlib.suppress(Exception):
            handle.close()


def _read_leases(path: Path) -> dict[str, int]:
    if not path.exists():
        return {}
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
        if isinstance(data, dict):
            return {str(k): int(v) for k, v in data.items() if int(v) > 0}
    except (OSError, ValueError):
        pass
    return {}


def _write_leases(path: Path, leases: dict[str, int]) -> None:
    tmp = path.with_suffix(".tmp")
    tmp.write_text(json.dumps(leases, sort_keys=True), encoding="utf-8")
    os.replace(tmp, path)


@contextlib.contextmanager
def temporary_global_allow_out(
    targets: Sequence[str],
    *,
    only_if_denied: bool = False,
    state_dir: Path | None = None,
    converge_timeout: float = 45.0,
) -> Iterator[bool]:
    """Ensure ``targets`` are exempted in platform ``global_allow_out`` for this block.

    When ``only_if_denied=True``, each target is checked against the cluster's
    live ``deny_out`` CIDRs and (when ``auto_deny_node_local`` is enabled)
    registered node ``host_ip`` addresses; targets not blocked by global deny
    are left untouched.

    Yields ``True`` if CubeOps was contacted and the targets are permitted, or
    ``False`` if auto-exemption is disabled, no valid IPv4 targets were given,
    or CubeOps is unreachable.
    """
    normalized = sorted({n for raw in targets if (n := _normalize_target(raw))})
    if not normalized or not _auto_exempt_enabled():
        yield False
        return

    base_url = _ops_url()
    token = _login(base_url)
    if not token:
        yield False
        return

    lease_dir = state_dir or _STATE_DIR
    leased_by_us: list[str] = []
    expected_revision = 0
    setup_ok = True

    with _lease_lock(lease_dir) as leases_path:
        leases = _read_leases(leases_path)
        view, token = _get_view_with_auth(base_url, token)
        if not isinstance(view, dict):
            setup_ok = False
        else:
            candidates = (
                [entry for entry in normalized if _is_denied_by_view(entry, view)]
                if only_if_denied
                else normalized
            )
            current_allow = {
                c
                for raw_item in ((view.get("spec") or {}).get("allow_out") or [])
                if (c := _normalize_target(str(raw_item)))
            }
            to_add: list[str] = []
            reused: list[str] = []
            for entry in candidates:
                if entry in leases:
                    reused.append(entry)
                elif entry not in current_allow:
                    to_add.append(entry)
                # If entry is already in current_allow and NOT in leases, it was
                # pre-configured by the operator; do not take ownership or remove it.

            if to_add:
                def _add(cur: list[str]) -> list[str]:
                    merged = list(cur)
                    for item in to_add:
                        if item not in merged:
                            merged.append(item)
                    return merged

                updated, token = _put_allow_out_with_retry(
                    base_url, token, _add, initial_view=view
                )
                if updated is None:
                    setup_ok = False
                else:
                    expected_revision = int(updated.get("revision") or 0)
            elif reused:
                # Another worker may still be waiting for this revision to converge.
                expected_revision = int(view.get("revision") or 0)

            if setup_ok:
                for entry in reused:
                    leases[entry] += 1
                    leased_by_us.append(entry)
                for entry in to_add:
                    leases[entry] = 1
                    leased_by_us.append(entry)
                _write_leases(leases_path, leases)

    if not setup_ok:
        yield False
        return

    try:
        if expected_revision > 0:
            _wait_converged(
                base_url, token, expected_revision, timeout=converge_timeout
            )
        yield True
    finally:
        if leased_by_us:
            to_remove: list[str] = []
            removed_revision = 0
            with _lease_lock(lease_dir) as leases_path:
                leases = _read_leases(leases_path)
                for entry in leased_by_us:
                    remaining = leases.get(entry, 0) - 1
                    if remaining <= 0:
                        leases.pop(entry, None)
                        to_remove.append(entry)
                    else:
                        leases[entry] = remaining
                if to_remove:
                    remove_set = set(to_remove)

                    def _remove(cur: list[str]) -> list[str]:
                        return [x for x in cur if x not in remove_set]

                    updated, token = _put_allow_out_with_retry(
                        base_url, token, _remove
                    )
                    if updated is not None:
                        removed_revision = int(updated.get("revision") or 0)
                _write_leases(leases_path, leases)
            if removed_revision > 0:
                _wait_converged(
                    base_url, token, removed_revision, timeout=converge_timeout
                )
