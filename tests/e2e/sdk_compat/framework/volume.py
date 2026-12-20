# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

from __future__ import annotations

import math
import shlex
import sys
import time
import uuid
from contextlib import contextmanager
from dataclasses import dataclass
from typing import Iterator

import requests

from adapters.api_adapter import ApiClient
from framework.config import SdkE2EConfig
from framework.volume_hints import (
    VOLUME_MOUNT_PATH,
    VOLUME_PLUGIN_GUIDE_URL,
    VOLUME_PLUGIN_SKIP_REASON,
    volume_plugin_misconfigured_hint,
)

__all__ = [
    "VOLUME_MOUNT_PATH",
    "VOLUME_PLUGIN_GUIDE_URL",
    "VOLUME_PLUGIN_SKIP_REASON",
    "volume_plugin_misconfigured_hint",
    "VolumePluginProbe",
    "probe_volume_plugin",
    "volume_id_from_payload",
    "volume_in_list",
    "wait_delete_volume_status",
    "safe_delete_volume",
    "managed_volume",
    "wait_external_file_content",
    "wait_external_file_absent",
]


@dataclass(frozen=True)
class VolumePluginProbe:
    available: bool
    reason: str = ""


def probe_volume_plugin(config: SdkE2EConfig) -> VolumePluginProbe:
    """Check that the configured driver exists by creating and deleting a probe volume.

    An absent driver, its absent config file, or an older CubeAPI without the
    volume route is a skip. Authentication, transport, backend, malformed-config,
    and cleanup failures remain test errors so infrastructure regressions are not
    hidden as missing optional functionality.
    """
    api = ApiClient(config)
    name = f"sdk-e2e-volume-probe-{uuid.uuid4().hex[:12]}"
    volume_id: str | None = None
    cleanup_attempted = False
    try:
        try:
            response = api.create_volume_raw(name, driver=config.volume_driver)
        except requests.RequestException as exc:
            raise RuntimeError(
                "volume plugin probe create outcome is unknown; "
                f"inspect volume {name!r} before cleanup"
            ) from exc
        if response.status_code == 201:
            # Named creates use the name as volumeID. Remember it before parsing so
            # a malformed success response still gets a best-effort cleanup.
            volume_id = name
            try:
                payload = response.json()
            except ValueError as exc:
                raise RuntimeError(
                    f"volume plugin probe {name!r} returned invalid JSON"
                ) from exc
            if not isinstance(payload, dict):
                raise RuntimeError(
                    f"volume plugin probe {name!r} returned non-object body: {payload!r}"
                )
            try:
                volume_id = volume_id_from_payload(payload)
            except AssertionError as exc:
                raise RuntimeError(
                    f"volume plugin probe {name!r} returned an invalid volume ID"
                ) from exc
        elif response.status_code == 404:
            # A create can also return a business-level 404 (for example a
            # missing backend resource). Only skip when the list route confirms
            # that this CubeAPI version does not expose the Volume API at all.
            try:
                route_response = api.list_volumes_raw()
            except requests.RequestException as exc:
                raise RuntimeError(
                    "volume plugin probe could not distinguish a missing Volume API "
                    "from a create backend failure"
                ) from exc
            if route_response.status_code == 404:
                return VolumePluginProbe(
                    False,
                    "CubeAPI does not expose the Volume API (HTTP 404)",
                )
            raise RuntimeError(
                "volume plugin probe create returned HTTP 404 while the Volume API "
                f"route returned HTTP {route_response.status_code}: {response.text}. "
                f"{volume_plugin_misconfigured_hint()}"
            )
        else:
            try:
                body = response.json()
            except ValueError:
                body = {}
            message = body.get("message", "") if isinstance(body, dict) else ""
            driver_absent = (
                response.status_code == 400
                and isinstance(message, str)
                and "unknown driver:" in message
            )
            driver_config_absent = (
                response.status_code == 500
                and isinstance(message, str)
                and f'binary plugin "{config.volume_driver}" create:' in message
                and "open config " in message
                and "no such file or directory" in message.lower()
            )
            if driver_absent or driver_config_absent:
                detail = "plugin config file is absent" if driver_config_absent else "driver is absent"
                return VolumePluginProbe(
                    False,
                    f"volume driver {config.volume_driver!r} is not configured ({detail})",
                )
            raise RuntimeError(
                f"volume plugin probe failed: HTTP {response.status_code} {response.text}. "
                f"{volume_plugin_misconfigured_hint()}"
            )

        cleanup_attempted = True
        cleaned, cleanup_errors = _delete_volume_with_retries(api, volume_id)
        if not cleaned:
            raise RuntimeError("volume plugin probe cleanup failed: " + "; ".join(cleanup_errors))
        volume_id = None
        return VolumePluginProbe(True)
    finally:
        try:
            if volume_id is not None and not cleanup_attempted:
                cleaned, cleanup_errors = _delete_volume_with_retries(api, volume_id)
                if not cleaned:
                    active_error = sys.exc_info()[1]
                    cleanup_error = RuntimeError(
                        "volume plugin probe cleanup failed after an invalid create response: "
                        + "; ".join(cleanup_errors)
                    )
                    if active_error is not None:
                        raise cleanup_error from active_error
                    raise cleanup_error
        finally:
            api.close()


def volume_id_from_payload(payload: dict) -> str:
    volume_id = payload.get("volumeID") or payload.get("volume_id")
    if not isinstance(volume_id, str) or not volume_id.strip():
        raise AssertionError(f"volume response missing volumeID: {payload!r}")
    return volume_id.strip()


def volume_in_list(volumes: list[dict], volume_id: str) -> bool:
    for entry in volumes:
        if not isinstance(entry, dict):
            continue
        entry_id = entry.get("volumeID") or entry.get("volume_id")
        if entry_id == volume_id:
            return True
    return False


def wait_delete_volume_status(
    api: ApiClient,
    volume_id: str,
    expect: int,
    *,
    timeout: float = 60,
    interval: float = 2,
) -> int:
    """Retry DELETE /volumes/{id} until ``expect`` (409 while bound, 204 after unbind)."""
    assert expect in (204, 409), f"wait_delete_volume_status only supports 204/409, got {expect}"
    deadline = time.monotonic() + timeout
    last_status = -1
    while time.monotonic() < deadline:
        last_status = api.delete_volume(volume_id)
        if last_status == expect:
            return last_status
        if expect == 409:
            # Already gone → attach never held a ref; fail fast.
            if last_status in (204, 404):
                break
        else:  # expect == 204
            # Still in use → keep waiting for RefCount to drop.
            if last_status != 409:
                break
        time.sleep(interval)
    hint = ""
    if last_status not in (204, 409, 404):
        hint = f" {volume_plugin_misconfigured_hint()}"
    raise AssertionError(
        f"DELETE /volumes/{volume_id} expected {expect}, last status={last_status}.{hint}"
    )


_DELETE_RETRY_INTERVAL = 2
_DEFAULT_DELETE_ATTEMPTS = 5


def _delete_volume_with_retries(
    api: ApiClient, volume_id: str, *, attempts: int = _DEFAULT_DELETE_ATTEMPTS
) -> tuple[bool, list[str]]:
    errors: list[str] = []
    for attempt in range(attempts):
        try:
            status = api.delete_volume(volume_id)
        except Exception as exc:  # noqa: BLE001 - cleanup must continue
            errors.append(f"DELETE /volumes/{volume_id} failed: {exc}")
            if attempt + 1 < attempts:
                time.sleep(_DELETE_RETRY_INTERVAL)
            continue
        if status in (204, 404):
            return True, errors
        if status == 409:
            if attempt + 1 < attempts:
                time.sleep(_DELETE_RETRY_INTERVAL)
            continue
        errors.append(f"DELETE /volumes/{volume_id} returned HTTP {status}")
        if attempt + 1 < attempts:
            time.sleep(_DELETE_RETRY_INTERVAL)
    errors.append(f"DELETE /volumes/{volume_id} did not reach 204/404")
    return False, errors


def safe_delete_volume(
    api: ApiClient, volume_id: str, *, attempts: int = _DEFAULT_DELETE_ATTEMPTS
) -> list[str]:
    _, errors = _delete_volume_with_retries(api, volume_id, attempts=attempts)
    return errors


def _cleanup_attempts(config: SdkE2EConfig) -> int:
    wait = getattr(config, "volume_refcount_wait", None)
    if wait is None or wait <= 0:
        return _DEFAULT_DELETE_ATTEMPTS
    return max(1, math.ceil(wait / _DELETE_RETRY_INTERVAL))


@contextmanager
def managed_volume(
    config: SdkE2EConfig,
    *,
    name: str | None = None,
    driver: str | None = None,
) -> Iterator[tuple[str, ApiClient]]:
    """Create a volume and delete it on exit, failing if cleanup cannot remove it.

    Callers must kill any sandboxes referencing the volume before exiting the
    context so a leaked refcount (HTTP 409) fails the test instead of being
    silently ignored. When the test body already raised, cleanup remains
    best-effort so the original failure is never masked.
    """
    api = ApiClient(config)
    volume_name = name or f"vol-e2e-{uuid.uuid4().hex[:12]}"
    volume_driver = driver if driver is not None else config.volume_driver
    created: str | None = None
    body_failed = False
    try:
        # create_volume raises with a plugin-misconfigured hint on failure.
        payload = api.create_volume(volume_name, driver=volume_driver or None)
        created = volume_id_from_payload(payload)
        yield created, api
    except BaseException:
        body_failed = True
        raise
    finally:
        cleanup_errors: list[str] = []
        if created is not None:
            attempts = (
                _DEFAULT_DELETE_ATTEMPTS if body_failed else _cleanup_attempts(config)
            )
            cleanup_errors = safe_delete_volume(api, created, attempts=attempts)
        api.close()
        if cleanup_errors and not body_failed:
            raise AssertionError(
                f"managed_volume cleanup failed for {created}: {'; '.join(cleanup_errors)}"
            )


def _is_file_not_found(exc: Exception) -> bool:
    if isinstance(exc, FileNotFoundError):
        return True
    if getattr(exc, "status_code", None) == 404:
        return True
    msg = str(exc).lower()
    return (
        "notfound" in type(exc).__name__.lower()
        or "no such file" in msg
        or "not found" in msg
    )


def wait_external_file_content(
    sandbox,
    path: str,
    expected: str,
    *,
    command_timeout: int,
    via_file_api: bool = False,
    timeout: float = 5.0,
    interval: float = 0.25,
) -> None:
    """Poll an externally mutated virtiofs file until its content matches.

    Default virtiofs cache="auto" caches dentries and inode attributes for 1s
    (in guest jiffies, including right after a memory-snapshot rollback or
    clone), so a reader on another sandbox or mount can transiently observe
    ENOENT or the prior i_size until that TTL expires. Under cache="none" the
    first read succeeds immediately.
    """
    deadline = time.monotonic() + timeout
    last_observed = "not attempted"
    while True:
        if via_file_api:
            try:
                got = sandbox.read_file(path)
                if got == expected:
                    return
                last_observed = f"content={got!r}"
            except Exception as exc:  # noqa: BLE001 - retry past 1s dentry TTL
                if not _is_file_not_found(exc):
                    raise
                last_observed = f"{type(exc).__name__}: {exc}"
        else:
            result = sandbox.run_command(
                f"cat {shlex.quote(path)}",
                timeout=command_timeout,
            )
            if result.exit_code == 0 and result.stdout.strip() == expected:
                return
            last_observed = (
                f"exit_code={result.exit_code} stdout={result.stdout!r} "
                f"stderr={result.stderr!r}"
            )
        if time.monotonic() >= deadline:
            raise AssertionError(
                f"external file {path!r} in sandbox {sandbox.sandbox_id} did not "
                f"converge to {expected!r} within {timeout}s (last: {last_observed})"
            )
        time.sleep(interval)


def wait_external_file_absent(
    sandbox,
    path: str,
    *,
    command_timeout: int,
    timeout: float = 5.0,
    interval: float = 0.25,
) -> None:
    """Poll until an externally deleted virtiofs path is no longer visible."""
    deadline = time.monotonic() + timeout
    last_observed = "not attempted"
    while True:
        result = sandbox.run_command(
            f"test ! -e {shlex.quote(path)}",
            timeout=command_timeout,
        )
        if result.exit_code == 0:
            return
        last_observed = (
            f"exit_code={result.exit_code} stdout={result.stdout!r} "
            f"stderr={result.stderr!r}"
        )
        if time.monotonic() >= deadline:
            raise AssertionError(
                f"external path {path!r} in sandbox {sandbox.sandbox_id} still "
                f"existed after {timeout}s (last: {last_observed})"
            )
        time.sleep(interval)
