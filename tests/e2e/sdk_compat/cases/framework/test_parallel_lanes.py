# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Hermetic checks for xdist fixture isolation and exclusive lane tagging."""

from __future__ import annotations

from configparser import ConfigParser
from pathlib import Path

import pytest
from framework.parallel import exclusive_global_state_skip_reason

from cases.lifecycle import test_restart_policy
from cases.network.test_mask_request_host import _mask_host_fixture_envs
from cases.templates.test_dynamic_resize import _resize_fixture_identity
from cases.volume import test_node_restart_refcount

pytestmark = pytest.mark.framework

SDK_COMPAT_ROOT = Path(__file__).resolve().parents[2]


def test_resize_fixture_identity_is_unique_per_worker():
    name0, env0 = _resize_fixture_identity("gw0")
    name1, env1 = _resize_fixture_identity("gw1")

    assert name0.startswith("e2e-resize-gw0-")
    assert name1.startswith("e2e-resize-gw1-")
    assert name0 != name1
    assert env0 == {"SDK_E2E_RESIZE_FIXTURE_WORKER": "gw0"}
    assert env1 == {"SDK_E2E_RESIZE_FIXTURE_WORKER": "gw1"}
    assert env0 != env1


def test_resize_fixture_identity_is_unique_within_worker():
    first, first_env = _resize_fixture_identity("gw0")
    second, second_env = _resize_fixture_identity("gw0")

    assert first != second
    assert first_env == second_env


@pytest.mark.parametrize("raw_worker", [None, ""])
def test_resize_fixture_identity_defaults_to_serial_when_worker_unset_or_blank(
    monkeypatch: pytest.MonkeyPatch,
    raw_worker: str | None,
):
    if raw_worker is None:
        monkeypatch.delenv("PYTEST_XDIST_WORKER", raising=False)
    else:
        monkeypatch.setenv("PYTEST_XDIST_WORKER", raw_worker)

    name, env = _resize_fixture_identity()
    assert name.startswith("e2e-resize-serial-")
    assert env == {"SDK_E2E_RESIZE_FIXTURE_WORKER": "serial"}


def test_node_restart_module_is_in_exclusive_lane():
    marker_names = {mark.name for mark in test_node_restart_refcount.pytestmark}
    assert "exclusive_global_state" in marker_names


def test_exclusive_global_state_marker_is_registered_in_pytest_ini():
    parser = ConfigParser()
    parser.read(SDK_COMPAT_ROOT / "pytest.ini", encoding="utf-8")
    markers = parser.get("pytest", "markers")
    assert any(
        line.strip().startswith("exclusive_global_state:")
        for line in markers.splitlines()
    )


def test_exclusive_global_state_skips_under_multiple_xdist_workers(
    monkeypatch: pytest.MonkeyPatch,
):
    monkeypatch.setenv("PYTEST_XDIST_WORKER_COUNT", "4")
    monkeypatch.setenv("PYTEST_XDIST_WORKER", "gw0")

    reason = exclusive_global_state_skip_reason(
        run_e2e=True,
        has_exclusive_marker=True,
    )
    assert reason is not None
    assert "exclusive_global_state" in reason

    # Unmarked tests and non-e2e runs are never skipped by the exclusive gate.
    assert (
        exclusive_global_state_skip_reason(run_e2e=True, has_exclusive_marker=False)
        is None
    )
    assert (
        exclusive_global_state_skip_reason(run_e2e=False, has_exclusive_marker=True)
        is None
    )


@pytest.mark.parametrize("worker_count", [None, "1"])
def test_exclusive_global_state_allows_serial_runs(
    monkeypatch: pytest.MonkeyPatch,
    worker_count: str | None,
):
    monkeypatch.delenv("PYTEST_XDIST_WORKER", raising=False)
    if worker_count is None:
        monkeypatch.delenv("PYTEST_XDIST_WORKER_COUNT", raising=False)
    else:
        monkeypatch.setenv("PYTEST_XDIST_WORKER_COUNT", worker_count)

    assert (
        exclusive_global_state_skip_reason(run_e2e=True, has_exclusive_marker=True)
        is None
    )


def test_mask_host_fixture_envs_is_unique_per_worker():
    env0 = _mask_host_fixture_envs("gw0")
    env1 = _mask_host_fixture_envs("gw1")

    assert env0 == {"SDK_E2E_MASK_HOST_WORKER": "gw0"}
    assert env1 == {"SDK_E2E_MASK_HOST_WORKER": "gw1"}
    assert env0 != env1


@pytest.mark.parametrize("raw_worker", [None, ""])
def test_mask_host_fixture_envs_defaults_to_serial_when_worker_unset_or_blank(
    monkeypatch: pytest.MonkeyPatch,
    raw_worker: str | None,
):
    if raw_worker is None:
        monkeypatch.delenv("PYTEST_XDIST_WORKER", raising=False)
    else:
        monkeypatch.setenv("PYTEST_XDIST_WORKER", raw_worker)

    assert _mask_host_fixture_envs() == {"SDK_E2E_MASK_HOST_WORKER": "serial"}


def test_liveness_probe_single_restart_case_is_in_exclusive_lane():
    marks = getattr(
        test_restart_policy.test_liveness_probe_failure_recovers_in_one_restart,
        "pytestmark",
        [],
    )
    assert "exclusive_global_state" in {mark.name for mark in marks}
