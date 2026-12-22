# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Live E2E: create-time CPU / memory requests are honored and reported back.

Locks in the create-resources wire contract that the official E2B SDK relies
on (issue #2873: CubeAPI silently dropped the E2B spellings):

* The CubeSandbox SDK sends ``cpu`` (millicores) / ``memory`` (MiB).
* The E2B SDK sends ``cpuCount`` (whole vCPUs) since 2.64.0 and ``memoryMB``
  (MiB) since 2.66.0. Verified against the published e2b wheels: 2.63.0 has
  neither field on ``NewSandbox``, 2.64.0 adds ``cpu_count`` -> ``cpuCount``,
  and 2.66.0 adds ``memory_mb`` -> ``memoryMB``.

CubeAPI must reconcile both spellings into the same resources override and
report the effective size back as ``cpuCount`` (vCPUs) / ``memoryMB`` (MiB);
otherwise an E2B SDK create silently falls back to the template defaults.

The requested sizes may fall outside the target template's
``[cpu, maxCpu]`` / ``[memory, maxMemory]`` range on a given deployment. Such
create rejections skip the case: the acceptance rules are deployment-specific
and asserted by the CubeAPI unit tests, while this case locks the names and
units of the round trip.
"""

from __future__ import annotations

import importlib.metadata

import pytest
from adapters import create_adapter_with_capacity_retry
from framework.cleanup import safe_kill

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.lifecycle,
    pytest.mark.p1,
]

# The locked pair: 2 vCPUs and 1024 MiB, reported back as cpuCount=2 and
# memoryMB=1024. Per-backend create kwargs differ in units because the SDK
# kwarg names collide with different meanings: the CubeSandbox SDK counts
# millicores, the E2B SDK counts vCPUs (memory is MiB in both).
REQUESTED_VCPUS = 2
REQUESTED_MEMORY_MIB = 1024

# Floor for the e2b backend: NewSandbox carries cpuCount since SDK 2.64.0 and
# memoryMB since 2.66.0, so the pair only round-trips from 2.66.0 on.
E2B_CREATE_RESOURCES_FLOOR = (2, 66, 0)


def _e2b_sdk_version() -> tuple[int, int, int] | None:
    """Parse the installed ``e2b`` version as (major, minor, patch)."""
    try:
        raw = importlib.metadata.version("e2b")
    except importlib.metadata.PackageNotFoundError:
        return None
    parts: list[int] = []
    for chunk in raw.split(".")[:3]:
        digits = ""
        for char in chunk:
            if not char.isdigit():
                break
            digits += char
        if not digits:
            return None
        parts.append(int(digits))
    if len(parts) < 3:
        return None
    return parts[0], parts[1], parts[2]


def _create_resources_options(backend: str) -> dict:
    if backend == "e2b":
        return {"cpu_count": REQUESTED_VCPUS, "memory_mb": REQUESTED_MEMORY_MIB}
    return {
        "cpu_count": REQUESTED_VCPUS * 1000,
        "memory_mb": REQUESTED_MEMORY_MIB,
    }


def _is_create_rejection(exc: BaseException) -> bool:
    status_code = getattr(exc, "status_code", None)
    if isinstance(status_code, int) and 400 <= status_code < 500:
        return True
    return "400" in str(exc)


def test_create_resources_reported_in_info(sdk_backend, sdk_e2e_config):
    if not sdk_e2e_config.cube_template_id:
        pytest.skip("CUBE_TEMPLATE_ID or --cube-template-id is required for SDK E2E")

    if sdk_backend == "e2b":
        version = _e2b_sdk_version()
        if version is None:
            pytest.skip("e2b SDK not installed or its version is unparseable here")
        if version < E2B_CREATE_RESOURCES_FLOOR:
            pytest.skip(
                f"installed e2b SDK {version} predates cpuCount/memoryMB "
                f"(cpuCount since 2.64.0, memoryMB since 2.66.0); need >= "
                f"{E2B_CREATE_RESOURCES_FLOOR}"
            )

    adapter = None
    try:
        try:
            adapter = create_adapter_with_capacity_retry(
                sdk_backend,
                sdk_e2e_config,
                metadata={
                    "test_suite": "sdk_compat",
                    "test_role": "create_resources",
                    "test_backend": sdk_backend,
                },
                create_options=_create_resources_options(sdk_backend),
            )
        except ImportError as exc:
            pytest.skip(f"backend SDK unavailable: {exc}")
        except Exception as exc:
            if _is_create_rejection(exc):
                pytest.skip(
                    "target template rejected the requested "
                    f"{REQUESTED_VCPUS} vCPU / {REQUESTED_MEMORY_MIB} MiB "
                    f"create override: {exc}"
                )
            raise

        raw = adapter.info().raw
        reported_cpu = raw.get("cpuCount")
        reported_memory = raw.get("memoryMB")
        assert reported_cpu is not None, (
            f"backend {sdk_backend!r} sandbox info does not report cpuCount; "
            "the requested create resources were likely dropped (issue #2873 "
            f"contract); raw={raw!r}"
        )
        assert reported_memory is not None, (
            f"backend {sdk_backend!r} sandbox info does not report memoryMB; "
            "the requested create resources were likely dropped (issue #2873 "
            f"contract); raw={raw!r}"
        )
        assert int(reported_cpu) == REQUESTED_VCPUS, (
            f"reported cpuCount={reported_cpu!r} does not match the requested "
            f"{REQUESTED_VCPUS} vCPUs (create units drifted); raw={raw!r}"
        )
        assert int(reported_memory) == REQUESTED_MEMORY_MIB, (
            f"reported memoryMB={reported_memory!r} does not match the "
            f"requested {REQUESTED_MEMORY_MIB} MiB (create units drifted); "
            f"raw={raw!r}"
        )
    finally:
        if adapter is not None:
            safe_kill(adapter, sdk_e2e_config)
