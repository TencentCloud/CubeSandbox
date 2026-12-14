# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""External lifecycle contract for deleting a referenced snapshot."""

from __future__ import annotations

import sys
import time
import uuid

import pytest

from adapters import create_adapter, create_adapter_with_capacity_retry
from framework.assertions import assert_code_ok, assert_command_ok
from framework.capabilities import ROLLBACK_CLONE, RUN_CODE
from framework.cleanup import safe_kill
from framework.lifecycle import wait_until

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.lifecycle,
    pytest.mark.p1,
    pytest.mark.requires_capability(ROLLBACK_CLONE),
]

_SNAPSHOT_CLEANUP_MIN_TIMEOUT = 300.0


def _is_snapshot_not_found(exc: Exception, snapshot_id: str) -> bool:
    message = str(exc).lower()
    resource = snapshot_id.lower()
    status_code = getattr(exc, "status_code", None)
    if status_code is not None:
        return status_code == 404
    if type(exc).__name__ == "TemplateNotFoundError":
        return resource in message
    return resource in message and "not found" in message


def _is_delete_retryable(exc: Exception) -> bool:
    status_code = getattr(exc, "status_code", None)
    if status_code is not None:
        return status_code in (409, 500, 502, 503, 504)
    message = str(exc).lower()
    return "in progress" in message or "already deleting" in message


def _wait_for_physical_cleanup(owner, snapshot_id: str, *, timeout: float) -> None:
    """Observe eventual cleanup through the strongest public SDK signal.

    DELETE is idempotently successful while the tombstone row remains. Once the
    last runtime reference is released and cleanup removes that row, the same
    public SDK call returns not-found. The SDK exposes no tombstone/physical
    status endpoint, so a successful retry may also help start cleanup after a
    lost asynchronous finalizer; either path must converge to not-found.
    """
    started = time.monotonic()
    timeout = max(timeout, _SNAPSHOT_CLEANUP_MIN_TIMEOUT)
    deadline = started + timeout
    last_observation = "DELETE still succeeded for the tombstone"
    while time.monotonic() < deadline:
        try:
            deleted = owner.delete_snapshot(snapshot_id)
        except Exception as exc:  # noqa: BLE001 - normalize SDK/API versions
            if _is_snapshot_not_found(exc, snapshot_id):
                return
            if not _is_delete_retryable(exc):
                raise
            last_observation = f"delete remains retryable: {exc}"
        else:
            # SDKs that return a bool report False once the tombstone row is
            # physically reclaimed (404); None-returning SDKs raise 404 above.
            if deleted is False:
                return
            last_observation = "DELETE still succeeded for the tombstone"
        time.sleep(0.5)
    elapsed = time.monotonic() - started
    raise AssertionError(
        f"snapshot {snapshot_id} was not physically removed within {timeout}s "
        f"after its runtime reference was released (elapsed={elapsed:.1f}s; "
        f"{last_observation})"
    )


def test_delete_referenced_snapshot_retires_new_use_but_keeps_runtime_alive(
    sdk_sandbox,
    sdk_backend,
    sdk_e2e_config,
):
    state_path = f"/tmp/sdk-compat-snapshot-delete-{sdk_sandbox.sandbox_id}.txt"
    restored = None
    unexpected_restore = None
    snapshot_id = None
    cleanup_errors: list[object] = []

    try:
        sdk_sandbox.write_file(state_path, "captured")
        snapshot_id = sdk_sandbox.create_snapshot()
        assert snapshot_id in sdk_sandbox.list_snapshot_ids()

        restored = create_adapter_with_capacity_retry(
            sdk_backend,
            sdk_e2e_config,
            metadata={
                "test_suite": "sdk_compat",
                "test_role": "referenced_snapshot_delete_restore",
            },
            create_options={"template": snapshot_id},
        )
        assert restored.read_file(state_path) == "captured"

        # The public delete call must logically retire (tombstone) the snapshot
        # even though this running sandbox still holds its runtime reference.
        sdk_sandbox.delete_snapshot(snapshot_id)
        wait_until(
            lambda: snapshot_id not in sdk_sandbox.list_snapshot_ids(),
            timeout=sdk_e2e_config.default_timeout,
            interval=0.5,
            description=f"snapshot {snapshot_id} to disappear from SDK listing",
        )

        # A repeat DELETE stays idempotently successful while the runtime
        # reference keeps the tombstone and physical artifacts alive.
        sdk_sandbox.delete_snapshot(snapshot_id)

        # Logical retirement rejects new consumers but must not invalidate the
        # already-running VM that still depends on the snapshot artifacts.
        assert restored.read_file(state_path) == "captured"
        restored.write_file(state_path, "still-running-after-delete")
        assert restored.read_file(state_path) == "still-running-after-delete"
        command = restored.run_command("true", timeout=sdk_e2e_config.command_timeout)
        assert_command_ok(command)

        try:
            unexpected_restore = create_adapter(
                sdk_backend,
                sdk_e2e_config,
                metadata={
                    "test_suite": "sdk_compat",
                    "test_role": "deleted_snapshot_restore_rejected",
                },
                create_options={"template": snapshot_id},
            )
        except Exception as exc:  # noqa: BLE001 - assert SDK-version-neutral error
            assert _is_snapshot_not_found(exc, snapshot_id), (
                "a tombstoned snapshot should reject new restores as not-found, "
                f"got {type(exc).__name__}: {exc}"
            )
        else:
            pytest.fail(
                "a tombstoned snapshot unexpectedly accepted a new restore "
                f"({unexpected_restore.sandbox_id})"
            )

        release_errors = safe_kill(restored, sdk_e2e_config)
        restored = None
        assert not release_errors, f"restored sandbox cleanup failed: {release_errors!r}"

        # Listing proves immediate visibility semantics; a later 404 from the
        # idempotent DELETE proves the hidden tombstone itself was reclaimed.
        _wait_for_physical_cleanup(
            sdk_sandbox,
            snapshot_id,
            timeout=sdk_e2e_config.default_timeout,
        )
        snapshot_id = None
    finally:
        active_failure = sys.exc_info()[0] is not None
        for sandbox in (unexpected_restore, restored):
            if sandbox is not None:
                cleanup_errors.extend(safe_kill(sandbox, sdk_e2e_config))
        if snapshot_id is not None:
            try:
                _wait_for_physical_cleanup(
                    sdk_sandbox,
                    snapshot_id,
                    timeout=sdk_e2e_config.default_timeout,
                )
            except Exception as exc:  # noqa: BLE001 - preserve test diagnostics
                cleanup_errors.append(exc)
        if not active_failure:
            assert not cleanup_errors, cleanup_errors


@pytest.mark.requires_capability(RUN_CODE)
@pytest.mark.requires_code_interpreter
@pytest.mark.sandbox_create_options(timeout=900)
@pytest.mark.parametrize(
    "release",
    [pytest.param("destroy", marks=pytest.mark.slow), "rollback"],
)
def test_rollback_backing_survives_commit_and_delete(sdk_sandbox, sdk_e2e_config, release):
    """Commit moves the incremental base to B, but the VM still reads A."""
    snapshots = []
    timeout = sdk_e2e_config.default_timeout

    def run(code):
        assert_code_ok(sdk_sandbox.run_code(code, timeout=sdk_e2e_config.run_code_timeout))

    def retire(snapshot_id):
        assert sdk_sandbox.delete_snapshot(snapshot_id) is not False
        wait_until(
            lambda: snapshot_id not in sdk_sandbox.list_snapshot_ids(),
            timeout=timeout,
            interval=0.5,
            description=f"rollback snapshot {snapshot_id} to be logically retired",
        )

    try:
        # Leave the bulk of the captured pages untouched until after deletion.
        run("backing_pages = bytearray(b'A' * (8 << 20)); generation = 'A'")
        base = sdk_sandbox.create_snapshot()
        snapshots.append(base)
        run("generation = 'uncaptured'")
        assert sdk_sandbox.rollback(base)["snapshotID"] == base
        run("assert generation == 'A'; generation = 'B'")
        later = sdk_sandbox.create_snapshot()
        snapshots.append(later)
        run("generation = 'live'")

        retire(base)
        if release == "destroy":
            # Span CubeMaster's five-minute snapshot reconciliation interval.
            # The SDK has no API to trigger or observe individual passes.
            deadline = time.monotonic() + 315
            while (remaining := deadline - time.monotonic()) > 0:
                time.sleep(min(30, remaining))
                assert_command_ok(sdk_sandbox.run_command("true", timeout=sdk_e2e_config.command_timeout))

        # A repeat DELETE returns not-found if the tombstone vanished early.
        assert sdk_sandbox.delete_snapshot(base) is not False
        run("assert generation == 'live' and backing_pages == b'A' * (8 << 20)")

        if release == "rollback":
            assert sdk_sandbox.rollback(later)["snapshotID"] == later
            _wait_for_physical_cleanup(sdk_sandbox, base, timeout=timeout)
            snapshots.remove(base)
            retire(later)
            run("assert generation == 'B' and backing_pages == b'A' * (8 << 20)")
            assert sdk_sandbox.delete_snapshot(later) is not False
    finally:
        active_failure = sys.exc_info()[0] is not None
        cleanup_errors = safe_kill(sdk_sandbox, sdk_e2e_config)
        for snapshot_id in reversed(snapshots):
            try:
                _wait_for_physical_cleanup(sdk_sandbox, snapshot_id, timeout=timeout)
            except Exception as exc:  # noqa: BLE001 - preserve the original failure
                cleanup_errors.append(exc)
        if not active_failure:
            assert not cleanup_errors, cleanup_errors


def test_delete_snapshot_by_name(sdk_sandbox, sdk_e2e_config):
    """A snapshot can be deleted by its name (E2B-compatible delete semantics)."""
    name = f"e2e-snap-{uuid.uuid4().hex[:8]}"
    snapshot_id = sdk_sandbox.create_snapshot(name=name)
    assert snapshot_id in sdk_sandbox.list_snapshot_ids()

    deleted = sdk_sandbox.delete_snapshot(name)
    if deleted is not None:
        assert deleted is True, "delete by name should report success"

    wait_until(
        lambda: snapshot_id not in sdk_sandbox.list_snapshot_ids(),
        timeout=sdk_e2e_config.default_timeout,
        interval=0.5,
        description=f"snapshot {snapshot_id} to disappear after delete by name",
    )


def test_list_snapshots_by_name_and_id(sdk_sandbox, sdk_e2e_config):
    """A snapshot is discoverable via `name=` by its name and by its ID."""
    name = f"e2e-snap-{uuid.uuid4().hex[:8]}"
    snapshot_id = sdk_sandbox.create_snapshot(name=name)
    try:
        by_name = sdk_sandbox.list_snapshot_ids_by_name(name)
        assert snapshot_id in by_name, (
            f"list by name {name!r} should include {snapshot_id}, got {by_name!r}"
        )
        by_id = sdk_sandbox.list_snapshot_ids_by_name(snapshot_id)
        assert snapshot_id in by_id, (
            f"list by ID {snapshot_id!r} should include itself, got {by_id!r}"
        )
    finally:
        sdk_sandbox.delete_snapshot(snapshot_id)


@pytest.mark.requires_capability(RUN_CODE)
@pytest.mark.requires_code_interpreter
@pytest.mark.parametrize("delete_before_capture", [False, True], ids=["incremental", "missing-base-fallback"])
def test_later_snapshot_survives_physical_base_cleanup(
    sdk_sandbox, sdk_backend, sdk_e2e_config, delete_before_capture
):
    """Check inherited memory, changed memory and filesystem after base removal."""
    path = f"/tmp/sdk-snapshot-chain-{sdk_sandbox.sandbox_id}.txt"
    snapshots = []
    restored = None
    source_released = False
    cleanup_errors = []
    try:
        sdk_sandbox.write_file(path, "base-filesystem")
        assert_code_ok(sdk_sandbox.run_code(
            "snapshot_chain_pages = [b'A' * 4096, b'B' * 4096]",
            timeout=sdk_e2e_config.run_code_timeout,
        ))
        base = sdk_sandbox.create_snapshot()
        snapshots.append(base)
        sdk_sandbox.write_file(path, "later-filesystem")
        assert_code_ok(sdk_sandbox.run_code(
            "snapshot_chain_pages[1] = b'C' * 4096",
            timeout=sdk_e2e_config.run_code_timeout,
        ))
        if delete_before_capture:
            _wait_for_physical_cleanup(sdk_sandbox, base, timeout=sdk_e2e_config.default_timeout)
            snapshots.remove(base)
        later = sdk_sandbox.create_snapshot()
        snapshots.append(later)
        # Further changes must not leak into the captured memory or filesystem.
        sdk_sandbox.write_file(path, "uncaptured-filesystem")
        assert_code_ok(sdk_sandbox.run_code(
            "snapshot_chain_pages[:] = [b'X' * 4096, b'Y' * 4096]",
            timeout=sdk_e2e_config.run_code_timeout,
        ))
        assert not safe_kill(sdk_sandbox, sdk_e2e_config)
        source_released = True
        if not delete_before_capture:
            _wait_for_physical_cleanup(sdk_sandbox, base, timeout=sdk_e2e_config.default_timeout)
            snapshots.remove(base)
        restored = create_adapter_with_capacity_retry(
            sdk_backend, sdk_e2e_config,
            metadata={"test_suite": "sdk_compat", "test_role": "incremental_after_base_cleanup"},
            create_options={"template": later},
        )
        assert restored.read_file(path) == "later-filesystem"
        assert_code_ok(restored.run_code(
            "assert snapshot_chain_pages == [b'A' * 4096, b'C' * 4096]",
            timeout=sdk_e2e_config.run_code_timeout,
        ))
    finally:
        active_failure = sys.exc_info()[0] is not None
        for sandbox in (restored, None if source_released else sdk_sandbox):
            if sandbox is not None:
                cleanup_errors.extend(safe_kill(sandbox, sdk_e2e_config))
        for snapshot_id in reversed(snapshots):
            try:
                _wait_for_physical_cleanup(sdk_sandbox, snapshot_id, timeout=sdk_e2e_config.default_timeout)
            except Exception as exc:  # noqa: BLE001 - preserve the original failure
                cleanup_errors.append(exc)
        if not active_failure:
            assert not cleanup_errors, cleanup_errors
