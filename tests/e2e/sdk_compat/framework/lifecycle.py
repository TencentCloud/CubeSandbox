# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

from __future__ import annotations

import time
from collections.abc import Callable
from contextlib import contextmanager
from typing import Any

import httpx
from adapters import (
    connect_adapter,
    create_adapter_with_capacity_retry,
    list_sandboxes,
)
from adapters.api_adapter import ApiClient
from adapters.base import SandboxAdapter

from framework.cleanup import safe_kill
from framework.config import SdkE2EConfig
from framework.models import state_from_raw

PAUSED_STATES = frozenset({"paused"})
RUNNING_STATES = frozenset({"running"})
IDLE_WAIT_MARGIN = 20


def wait_until(
    predicate: Callable[[], bool],
    *,
    timeout: float = 90,
    interval: float = 1,
    description: str = "condition",
) -> None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return
        time.sleep(interval)
    raise AssertionError(f"timed out waiting for {description} within {timeout}s")


def wait_until_state(
    adapter: SandboxAdapter,
    states: frozenset[str],
    *,
    timeout: float = 90,
    interval: float = 1,
) -> str:
    observed = "not polled"
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        observed = fetch_state(adapter)
        if observed in states:
            return observed
        time.sleep(interval)
    raise AssertionError(
        f"sandbox {adapter.sandbox_id} did not reach {sorted(states)} "
        f"within {timeout}s (last={observed!r})"
    )


def wait_until_paused(adapter: SandboxAdapter, *, timeout: float = 90) -> str:
    return wait_until_state(adapter, PAUSED_STATES, timeout=timeout)


def wait_until_running(adapter: SandboxAdapter, *, timeout: float = 90) -> str:
    return wait_until_state(adapter, RUNNING_STATES, timeout=timeout)


def wait_until_data_plane_ready(
    adapter: SandboxAdapter,
    *,
    timeout: float = 90,
    command_timeout: float = 10,
) -> None:
    """Wait until guest command/file path is usable after create/resume.

    Control-plane ``running`` can precede CubeProxy/envd readiness; callers that
    hit the data plane immediately after resume should use this helper.
    """
    last_error = "not attempted"

    def _ready() -> bool:
        nonlocal last_error
        try:
            result = adapter.run_command("true", timeout=int(command_timeout))
            if getattr(result, "exit_code", 0) == 0:
                return True
            last_error = (
                f"exit_code={getattr(result, 'exit_code', None)} "
                f"stdout={getattr(result, 'stdout', '')!r} "
                f"stderr={getattr(result, 'stderr', '')!r}"
            )
        except Exception as exc:  # noqa: BLE001 - probe until ready or timeout
            last_error = f"{type(exc).__name__}: {exc}"
        return False

    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if _ready():
            return
        time.sleep(1)
    raise AssertionError(
        f"timed out waiting for data-plane ready within {timeout}s "
        f"(last={last_error})"
    )


_TRANSIENT_DATA_PLANE_MARKERS = (
    "http 502",
    "http 503",
    "http 504",
    "unavailable",
    "connection refused",
    "connect stream ended with a partial message",
    "process stream ended without endevent",
)
# Keep per-probe timeouts safely above 1ms so cubesandbox._commands never
# truncates Connect-Timeout-Ms to 0 or normalizes <= 0 to an infinite timeout.
MIN_DATA_PLANE_PROBE_TIMEOUT = 0.1


def is_transient_data_plane_error(exc: BaseException) -> bool:
    """Return True when ``exc`` indicates a transient envd/proxy startup error."""
    if isinstance(exc, httpx.TransportError):
        return True
    if isinstance(exc, RuntimeError):
        message = str(exc).lower()
        return any(marker in message for marker in _TRANSIENT_DATA_PLANE_MARKERS)
    return False


def wait_until_sandbox_data_plane_ready(
    sandbox: Any,
    *,
    timeout: float = 60.0,
    command_timeout: float = 10.0,
) -> None:
    """Wait until a raw ``cubesandbox.Sandbox`` answers a trivial command.

    Retries transient ``httpx.TransportError`` and gateway/startup
    ``RuntimeError`` responses with capped exponential backoff while clamping
    every attempt timeout to the remaining budget. Non-transient errors
    (for example HTTP 400/401/403/404) are re-raised immediately.
    """
    if command_timeout <= 0:
        raise ValueError("command_timeout must be > 0")
    deadline = time.monotonic() + timeout
    interval = 0.25
    last_error = "not attempted"

    while True:
        remaining = deadline - time.monotonic()
        if remaining < MIN_DATA_PLANE_PROBE_TIMEOUT:
            break
        attempt_timeout = max(
            MIN_DATA_PLANE_PROBE_TIMEOUT,
            min(float(command_timeout), remaining),
        )
        try:
            result = sandbox.commands.run("true", timeout=attempt_timeout)
            if getattr(result, "exit_code", None) == 0:
                return
            last_error = (
                f"exit_code={getattr(result, 'exit_code', None)} "
                f"stdout={getattr(result, 'stdout', '')!r} "
                f"stderr={getattr(result, 'stderr', '')!r}"
            )
        except (httpx.TransportError, RuntimeError) as exc:
            if not is_transient_data_plane_error(exc):
                raise
            last_error = f"{type(exc).__name__}: {exc}"

        remaining_after = deadline - time.monotonic()
        if remaining_after <= MIN_DATA_PLANE_PROBE_TIMEOUT:
            break
        sleep_for = min(interval, remaining_after - MIN_DATA_PLANE_PROBE_TIMEOUT)
        time.sleep(sleep_for)
        interval = min(interval * 2, 4.0)

    sandbox_id = getattr(sandbox, "sandbox_id", None) or "<unknown>"
    raise AssertionError(
        f"sandbox {sandbox_id} data plane did not become ready within "
        f"{timeout}s (last={last_error})"
    )


def idle_past_timeout(idle_timeout: int, *, margin: int = IDLE_WAIT_MARGIN) -> None:
    time.sleep(idle_timeout + margin)


def wait_for_platform_pause(
    adapter: SandboxAdapter,
    config: SdkE2EConfig,
) -> None:
    wait_until_paused(adapter, timeout=_platform_wait_timeout(config))


def wait_for_platform_destroy(sandbox_id: str, backend: str, config: SdkE2EConfig) -> None:
    # A failed transport or a paused sandbox missing from a running-only list
    # is not evidence of deletion. Require both the per-ID 404 and list removal.
    api = ApiClient(config)
    try:
        wait_until(
            lambda: api.get_sandbox(sandbox_id) == {}
            and sandbox_listed(sandbox_id, backend, config) is False,
            timeout=_platform_wait_timeout(config),
            description=f"sandbox {sandbox_id} deleted and absent from list",
        )
    finally:
        api.close()


def sandbox_listed(sandbox_id: str, backend: str, config: SdkE2EConfig) -> bool | None:
    try:
        entries = list_sandboxes(backend, config)
    except Exception:
        return None
    for entry in entries:
        if not isinstance(entry, dict):
            continue
        entry_id = entry.get("sandboxID")
        if entry_id is None:
            entry_id = entry.get("sandbox_id")
        if entry_id == sandbox_id:
            return True
    return False


def fetch_state(adapter: SandboxAdapter) -> str:
    try:
        info = adapter.info()
        state = state_from_raw(info.raw) or info.state
        return str(state or "unknown")
    except Exception as exc:
        return f"unreachable ({type(exc).__name__})"


def assert_connect_fails(
    sandbox_id: str,
    backend: str,
    config: SdkE2EConfig,
) -> str:
    try:
        connected = connect_adapter(backend, sandbox_id, config)
    except Exception as exc:
        return f"{type(exc).__name__}: {exc}"
    try:
        try:
            connected.run_command("true", timeout=config.command_timeout)
        except Exception as exc:
            return f"{type(exc).__name__}: {exc}"
        raise AssertionError("expected connect or command to fail for killed sandbox")
    finally:
        connected.close()


def is_terminal_failure(exc: Exception) -> bool:
    message = str(exc).lower()
    terminal_markers = (
        "404",
        "not found",
        "terminated",
        "terminal",
        "killed",
        "stopped",
        "does not exist",
        "already",
    )
    return any(marker in message for marker in terminal_markers)


def create_control_sandbox(
    backend: str,
    config: SdkE2EConfig,
    *,
    metadata: dict[str, str] | None = None,
) -> SandboxAdapter:
    return create_adapter_with_capacity_retry(
        backend,
        config,
        metadata={
            "test_suite": "sdk_compat",
            "test_role": "lifecycle_control",
            **(metadata or {}),
        },
    )


@contextmanager
def managed_control_sandbox(
    backend: str,
    config: SdkE2EConfig,
    *,
    metadata: dict[str, str] | None = None,
):
    control = create_control_sandbox(backend, config, metadata=metadata)
    try:
        yield control
    finally:
        safe_kill(control, config)


def metadata_from_info(raw: dict[str, Any]) -> dict[str, Any]:
    metadata = raw.get("metadata")
    return metadata if isinstance(metadata, dict) else {}


def _platform_wait_timeout(config: SdkE2EConfig) -> int:
    return (
        config.platform_lifecycle_idle_timeout
        + config.platform_lifecycle_wait_margin
        + config.platform_lifecycle_poll_timeout
    )
