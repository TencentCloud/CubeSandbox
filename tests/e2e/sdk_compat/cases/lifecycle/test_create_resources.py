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

The requested sizes sit deliberately above the suite's 2C/1G template
baseline (``BOOT_CPU_MCORES = 2000`` / ``BOOT_MEMORY_MB = 1024`` in
``cases/templates/test_dynamic_resize.py``): if CubeAPI dropped
``cpuCount`` / ``memoryMB`` again, the sandbox would boot at the template
baseline and the assertions below would fail on the mismatch instead of
passing on coincidentally equal values.

The requested sizes may still fall outside the target template's
``[cpu, maxCpu]`` / ``[memory, maxMemory]`` range on a given deployment.
Only CubeMaster's resource-range rejections skip the case — and only when
the rejection message echoes the value this case actually requested; any
other 4xx (including a 400 caused by ``cpuCount`` / ``memoryMB`` being
mis-parsed) fails it. The acceptance rules are deployment-specific and
asserted by the CubeAPI unit tests, while this case locks the names and
units of the round trip.
"""

from __future__ import annotations

import importlib.metadata
import re

import pytest
from adapters import create_adapter_with_capacity_retry
from framework.cleanup import safe_kill

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.lifecycle,
    pytest.mark.p1,
]

# The locked pair: 4 vCPUs and 2048 MiB, reported back as cpuCount=4 and
# memoryMB=2048. Deliberately above the suite's 2C/1G template baseline
# (BOOT_CPU_MCORES = 2000 / BOOT_MEMORY_MB = 1024 in
# cases/templates/test_dynamic_resize.py) so a dropped create override boots
# at baseline and fails the assertions below instead of coinciding with the
# request. Per-backend create kwargs differ in units because the SDK kwarg
# names collide with different meanings: the CubeSandbox SDK counts
# millicores, the E2B SDK counts vCPUs (memory is MiB in both).
REQUESTED_VCPUS = 4
REQUESTED_MEMORY_MIB = 2048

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


# CubeMaster's resource-range rejection messages echo the requested value,
# e.g. "requested cpu (4) must be >= template cpu (2)", "requested cpu (9)
# exceeds template max_cpu (8)" or "requested memory (3072Mi) exceeds
# template max_memory (2048Mi)". A 4xx therefore only counts as the known
# deployment-capability skip when such a range echo is present AND the
# echoed number is the value this case actually requested — otherwise a 400
# raised by a mis-parsed cpuCount/memoryMB (whose echo would name a
# different magnitude) or any unrelated 4xx fails the case instead of
# silently skipping it.
_RANGE_ECHOES = (
    (re.compile(r"requested cpu \((\d+)\)"), REQUESTED_VCPUS),
    (re.compile(r"requested memory \((\d+)Mi\)"), REQUESTED_MEMORY_MIB),
)


def _is_template_range_rejection(exc: BaseException) -> bool:
    """True only for CubeMaster resource-range rejections of *this* request."""
    status_code = getattr(exc, "status_code", None)
    text = str(exc)
    is_client_error = (
        isinstance(status_code, int) and 400 <= status_code < 500
    ) or "400" in text
    if not is_client_error:
        return False
    echoes = [
        int(match.group(1)) == expected
        for pattern, expected in _RANGE_ECHOES
        for match in pattern.finditer(text)
    ]
    # A 4xx without any range echo is not a deployment-capability skip.
    return bool(echoes) and all(echoes)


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
            if _is_template_range_rejection(exc):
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
