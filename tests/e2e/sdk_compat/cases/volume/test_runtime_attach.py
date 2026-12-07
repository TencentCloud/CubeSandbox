# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Attach a plugin volume to a sandbox that is already running.

Create-time volumeMounts are covered by the other volume cases. These cases
cover the CubeMaster attach call: the mount is merged into the cold-start
spec, so pause/resume, snapshot, rollback, create-from-snapshot, and an
OnFailure restart bring it back without attaching again. The volume's own
bytes are not part of the sandbox snapshot, so rollback must not revert them.

A shim that does not declare the hotplug capability is not covered. That
check needs the node binary swapped out from under Cubelet.
"""

from __future__ import annotations

import os
import time
import uuid

import pytest
import requests

from adapters import connect_adapter, create_adapter_with_capacity_retry
from framework.assertions import assert_command_ok
from framework.capabilities import (
    PAUSE_RESUME,
    RESTART_POLICY,
    ROLLBACK_CLONE,
    VOLUME_RUNTIME_ATTACH,
    require_capabilities,
)
from framework.cleanup import delete_snapshot_after_runtime_release, safe_kill
from framework.lifecycle import wait_until_data_plane_ready
from framework.restart_policy import crash_guest, wait_for_restart_status
from framework.volume import managed_volume

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.volume,
    pytest.mark.requires_capability(VOLUME_RUNTIME_ATTACH),
]

MOUNT = "/mnt/runtime-attach"
OTHER_MOUNT = "/mnt/runtime-attach-other"
SUCCESS = 200
CONFLICT = 130409
_MASTER_ADDR = os.environ.get("CUBE_MASTER_ADDR", "127.0.0.1")
_MASTER_PORT = os.environ.get("CUBE_MASTER_PORT", "8089")
_RESTART_OPTIONS = {
    "restartPolicy": "OnFailure",
    "restartBackoff": {"initialIntervalSecond": 1, "multiplier": 1, "maxRestarts": 3},
    "livenessProbe": {
        "httpGet": {"path": "/health", "port": 49983},
        "initialDelaySecond": 1,
        "periodSecond": 1,
        "failureThreshold": 1,
        "probeTimeoutSecond": 1,
    },
    "timeout": 1800,
}


def _attach(sandbox_id: str, volume_id: str, path: str, *, readonly: bool = False) -> tuple[int, str]:
    response = requests.post(
        f"http://{_MASTER_ADDR}:{_MASTER_PORT}/cube/sandbox/volume/attach",
        json={
            "requestID": str(uuid.uuid4()),
            "sandboxID": sandbox_id,
            "volumeID": volume_id,
            "containerPath": path,
            "readonly": readonly,
        },
        timeout=180,
    )
    body = response.json()
    ret = body.get("ret") or {}
    return int(ret.get("ret_code")), str(ret.get("ret_msg") or "")


def _create(sdk_backend, config, *, role: str, create_options: dict | None = None):
    return create_adapter_with_capacity_retry(
        sdk_backend,
        config,
        metadata={"test_suite": "sdk_compat", "test_role": role},
        create_options=create_options,
    )


def _ready(sandbox, config) -> None:
    wait_until_data_plane_ready(
        sandbox,
        timeout=config.default_timeout,
        command_timeout=config.command_timeout,
    )


def _write(sandbox, config, text: str) -> None:
    result = sandbox.run_command(
        f"mkdir -p {MOUNT} && printf %s {text} > {MOUNT}/marker && sync",
        timeout=config.command_timeout,
    )
    assert_command_ok(result)


def _read(sandbox, config) -> str:
    result = sandbox.run_command(f"cat {MOUNT}/marker", timeout=config.command_timeout)
    assert_command_ok(result)
    return result.stdout


def _assert_virtiofs(sandbox, config, volume_id: str) -> None:
    result = sandbox.run_command(
        f"grep -F ' {MOUNT} ' /proc/mounts",
        timeout=config.command_timeout,
    )
    assert_command_ok(result)
    line = result.stdout.strip()
    assert "virtiofs" in line and volume_id in line, (
        f"sandbox {sandbox.sandbox_id} mount {line!r} is not virtiofs tag {volume_id}"
    )


def _wait_snapshot_ready(config, snapshot_id: str) -> None:
    from adapters.api_adapter import ApiClient

    api = ApiClient(config)
    deadline = time.monotonic() + config.default_timeout
    last = None
    try:
        while time.monotonic() < deadline:
            for row in api.list_snapshots():
                sid = row.get("snapshotID") or row.get("snapshot_id")
                if sid != snapshot_id:
                    continue
                last = row
                status = str(row.get("status") or "").lower()
                remote = str(
                    row.get("remoteStatus") or row.get("remote_status") or ""
                ).lower()
                if status == "ready" and remote in ("", "ready"):
                    return
            time.sleep(2)
    finally:
        api.close()
    raise AssertionError(f"snapshot {snapshot_id} not ready: {last!r}")


@pytest.mark.p1
def test_runtime_attach_is_idempotent_and_rejects_a_different_mount(
    sdk_backend, sdk_e2e_config
):
    """The same mount attaches again. A different path or read-only is rejected."""
    require_capabilities(sdk_backend, VOLUME_RUNTIME_ATTACH)
    with managed_volume(sdk_e2e_config) as (volume_id, _api):
        sandbox = _create(sdk_backend, sdk_e2e_config, role="runtime_attach_conflict")
        try:
            _ready(sandbox, sdk_e2e_config)
            code, msg = _attach(sandbox.sandbox_id, volume_id, MOUNT)
            assert code == SUCCESS, msg
            _write(sandbox, sdk_e2e_config, "v1")
            _assert_virtiofs(sandbox, sdk_e2e_config, volume_id)

            code, msg = _attach(sandbox.sandbox_id, volume_id, MOUNT)
            assert code == SUCCESS, msg
            assert _read(sandbox, sdk_e2e_config) == "v1"

            code, msg = _attach(sandbox.sandbox_id, volume_id, OTHER_MOUNT)
            assert code == CONFLICT, f"{code} {msg}"
            assert "already mounted" in msg

            code, msg = _attach(sandbox.sandbox_id, volume_id, MOUNT, readonly=True)
            assert code == CONFLICT, f"{code} {msg}"
            assert "already mounted" in msg
        finally:
            safe_kill(sandbox, sdk_e2e_config)


@pytest.mark.p2
@pytest.mark.slow
@pytest.mark.requires_capability(PAUSE_RESUME)
def test_runtime_attach_is_rejected_while_paused_and_kept_on_resume(
    sdk_backend, sdk_e2e_config
):
    """A paused sandbox cannot gain a mount. Resume still has the one from before."""
    require_capabilities(sdk_backend, VOLUME_RUNTIME_ATTACH, PAUSE_RESUME)
    with managed_volume(sdk_e2e_config) as (volume_id, _api), managed_volume(
        sdk_e2e_config
    ) as (other_id, _other_api):
        sandbox = _create(sdk_backend, sdk_e2e_config, role="runtime_attach_pause")
        try:
            _ready(sandbox, sdk_e2e_config)
            code, msg = _attach(sandbox.sandbox_id, volume_id, MOUNT)
            assert code == SUCCESS, msg
            _write(sandbox, sdk_e2e_config, "v1")
            sandbox.pause(timeout=180)

            code, msg = _attach(sandbox.sandbox_id, volume_id, MOUNT)
            assert code == CONFLICT and msg == "sandbox is paused", f"{code} {msg}"
            code, msg = _attach(sandbox.sandbox_id, other_id, OTHER_MOUNT)
            assert code == CONFLICT and msg == "sandbox is paused", f"{code} {msg}"

            resumed = connect_adapter(sdk_backend, sandbox.sandbox_id, sdk_e2e_config)
            _ready(resumed, sdk_e2e_config)
            _assert_virtiofs(resumed, sdk_e2e_config, volume_id)
            assert _read(resumed, sdk_e2e_config) == "v1"
        finally:
            safe_kill(sandbox, sdk_e2e_config)


@pytest.mark.p2
@pytest.mark.slow
@pytest.mark.requires_capability(ROLLBACK_CLONE)
def test_runtime_attach_survives_snapshot_rollback_and_from_snapshot(
    sdk_backend, sdk_e2e_config
):
    """The mount is in the spec. Rollback does not roll the volume's bytes back."""
    require_capabilities(sdk_backend, VOLUME_RUNTIME_ATTACH, ROLLBACK_CLONE)
    with managed_volume(sdk_e2e_config) as (volume_id, _api):
        sandbox = _create(sdk_backend, sdk_e2e_config, role="runtime_attach_snapshot")
        snapshot_id = ""
        child = None
        try:
            _ready(sandbox, sdk_e2e_config)
            code, msg = _attach(sandbox.sandbox_id, volume_id, MOUNT)
            assert code == SUCCESS, msg
            _write(sandbox, sdk_e2e_config, "v1")
            snapshot_id = sandbox.create_snapshot()
            _wait_snapshot_ready(sdk_e2e_config, snapshot_id)
            _write(sandbox, sdk_e2e_config, "v2")
            sandbox.rollback(snapshot_id)
            _ready(sandbox, sdk_e2e_config)
            _assert_virtiofs(sandbox, sdk_e2e_config, volume_id)
            assert _read(sandbox, sdk_e2e_config) == "v2"
            safe_kill(sandbox, sdk_e2e_config)

            child = _create(
                sdk_backend,
                sdk_e2e_config,
                role="runtime_attach_fromsnap",
                create_options={"template": snapshot_id},
            )
            _ready(child, sdk_e2e_config)
            _assert_virtiofs(child, sdk_e2e_config, volume_id)
            assert _read(child, sdk_e2e_config) == "v2"
        finally:
            if child is not None:
                safe_kill(child, sdk_e2e_config)
            safe_kill(sandbox, sdk_e2e_config)
            if snapshot_id:
                delete_snapshot_after_runtime_release(
                    sandbox, snapshot_id, timeout=sdk_e2e_config.default_timeout
                )


@pytest.mark.p2
@pytest.mark.slow
@pytest.mark.requires_capability(RESTART_POLICY)
def test_runtime_attach_survives_onfailure_restart(sdk_backend, sdk_e2e_config):
    """A guest crash rebuilds from the spec that attach already updated."""
    require_capabilities(sdk_backend, VOLUME_RUNTIME_ATTACH, RESTART_POLICY)
    with managed_volume(sdk_e2e_config) as (volume_id, _api):
        sandbox = _create(
            sdk_backend,
            sdk_e2e_config,
            role="runtime_attach_restart",
            create_options=_RESTART_OPTIONS,
        )
        try:
            _ready(sandbox, sdk_e2e_config)
            code, msg = _attach(sandbox.sandbox_id, volume_id, MOUNT)
            assert code == SUCCESS, msg
            _write(sandbox, sdk_e2e_config, "v1")
            crash_guest(sandbox, timeout=sdk_e2e_config.command_timeout)
            status = wait_for_restart_status(
                sandbox,
                lambda item: bool(item)
                and item.get("restartState") == "Running"
                and int(item.get("restartCount") or 0) >= 1,
                timeout=sdk_e2e_config.restart_policy_wait,
            )
            assert status is not None, f"sandbox {sandbox.sandbox_id} did not restart"
            _ready(sandbox, sdk_e2e_config)
            _assert_virtiofs(sandbox, sdk_e2e_config, volume_id)
            assert _read(sandbox, sdk_e2e_config) == "v1"
        finally:
            safe_kill(sandbox, sdk_e2e_config)
