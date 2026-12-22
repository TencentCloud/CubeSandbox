# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Live E2E: create-time CPU / memory requests are honored and reported back.

Locks in the create-resources wire contract that the official E2B SDK relies
on (issue #2873: CubeAPI silently dropped the E2B spellings):

* The CubeSandbox SDK sends ``cpu`` (millicores) / ``memory`` (MiB).
* The E2B SDK sends ``cpuCount`` (whole vCPUs) since 2.64.0 and ``memoryMB``
  (MiB) since 2.66.0. Verified against the published e2b wheels and recorded
  in ``e2b-versions.txt``; the hermetic counterpart in
  ``cases/framework/test_e2b_create_wire_contract.py`` re-checks the
  installed SDK offline.

CubeAPI must reconcile both spellings into the same resources override and
report the effective size back as ``cpuCount`` (vCPUs) / ``memoryMB`` (MiB);
otherwise an E2B SDK create silently falls back to the template defaults.

The case plans its request from the target template's own recorded create
request (``TemplateDetail.createRequest``): it asks for a genuine scale-up —
one whole vCPU above boot and/or +128 MiB, on whichever axes the template's
``maxCpu`` / ``maxMemory`` ceilings allow — and asserts the reported sizes
match the request. Templates that cannot serve a scale-up skip up front with
an explicit reason; once the preflight has proven a real scale-up, any create
failure fails the case, because a rejection can no longer be a legitimate
deployment limit.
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

# Per-backend create kwargs differ in units because the SDK kwarg names
# collide with different meanings: the CubeSandbox SDK counts millicores,
# the E2B SDK counts vCPUs (memory is MiB in both).
CPU_STEP_MILLI = 1000
MEMORY_STEP_MIB = 128

# Floors for the e2b backend: NewSandbox carries cpuCount since SDK 2.64.0
# and memoryMB since 2.66.0, so each axis only round-trips from its floor on.
E2B_CPU_COUNT_FLOOR = (2, 64, 0)
E2B_MEMORY_MB_FLOOR = (2, 66, 0)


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


def _fetch_template(sdk_e2e_config) -> dict:
    from adapters.api_adapter import ApiClient

    api = ApiClient(sdk_e2e_config)
    try:
        return api.get_template(sdk_e2e_config.cube_template_id)
    finally:
        api.close()


def _template_resource_bounds(create_request: object) -> dict:
    """Extract boot/ceiling resources from a template's recorded create request.

    ``TemplateDetail.createRequest`` mirrors the ``POST /templates`` body
    (``CreateTemplateRequest``): ``cpu`` and ``maxCpu`` in millicores,
    ``memory`` and ``maxMemory`` in MiB. All fields are optional; a missing
    ceiling means CubeMaster falls back to the boot size as the maximum, so
    the axis has no scale-up headroom.
    """
    if not isinstance(create_request, dict):
        return {}
    bounds: dict = {}

    def _int_value(key: str) -> int | None:
        value = create_request.get(key)
        if isinstance(value, int) and not isinstance(value, bool) and value > 0:
            return value
        return None

    boot_cpu_milli = _int_value("cpu")
    if boot_cpu_milli is not None:
        bounds["boot_cpu_milli"] = boot_cpu_milli
        max_cpu_milli = _int_value("maxCpu")
        if max_cpu_milli is not None:
            bounds["max_cpu_vcpus"] = max_cpu_milli // 1000
    boot_memory_mib = _int_value("memory")
    if boot_memory_mib is not None:
        bounds["boot_memory_mib"] = boot_memory_mib
        max_memory_mib = _int_value("maxMemory")
        if max_memory_mib is not None:
            bounds["max_memory_mib"] = max_memory_mib
    return bounds


def _plan_scale_up(bounds: dict) -> dict:
    """Plan a genuine scale-up: strictly above boot, within ceilings, aligned."""
    request: dict = {}
    boot_cpu_milli = bounds.get("boot_cpu_milli")
    max_cpu_vcpus = bounds.get("max_cpu_vcpus")
    if boot_cpu_milli is not None and max_cpu_vcpus is not None:
        next_vcpus = boot_cpu_milli // CPU_STEP_MILLI + 1
        if next_vcpus <= max_cpu_vcpus:
            request["cpu_vcpus"] = next_vcpus
    boot_memory_mib = bounds.get("boot_memory_mib")
    max_memory_mib = bounds.get("max_memory_mib")
    if boot_memory_mib is not None and max_memory_mib is not None:
        next_memory_mib = boot_memory_mib + MEMORY_STEP_MIB
        if next_memory_mib <= max_memory_mib:
            request["memory_mib"] = next_memory_mib
    return request


def _describe_bounds(bounds: dict) -> str:
    return (
        f"boot cpu {bounds.get('boot_cpu_milli', '?')}m / max "
        f"{bounds.get('max_cpu_vcpus', '?')} vCPUs, boot memory "
        f"{bounds.get('boot_memory_mib', '?')}Mi / max "
        f"{bounds.get('max_memory_mib', '?')}Mi"
    )


def _create_resources_options(backend: str, request: dict) -> dict:
    options: dict = {}
    cpu_vcpus = request.get("cpu_vcpus")
    if cpu_vcpus is not None:
        options["cpu_count"] = cpu_vcpus if backend == "e2b" else cpu_vcpus * 1000
    memory_mib = request.get("memory_mib")
    if memory_mib is not None:
        options["memory_mb"] = memory_mib
    return options


def test_create_resources_reported_in_info(sdk_backend, sdk_e2e_config):
    if not sdk_e2e_config.cube_template_id:
        pytest.skip("CUBE_TEMPLATE_ID or --cube-template-id is required for SDK E2E")

    template = _fetch_template(sdk_e2e_config)
    if not template:
        pytest.skip(
            f"CUBE_TEMPLATE_ID {sdk_e2e_config.cube_template_id!r} not found "
            "via GET /templates/{id}"
        )
    bounds = _template_resource_bounds(template.get("createRequest"))
    request = _plan_scale_up(bounds)
    if not request:
        pytest.skip(
            "target template cannot serve a scale-up to plan a request from "
            f"({_describe_bounds(bounds)}); "
            "a create override would be a no-op or a legitimate range rejection, "
            "so the round trip cannot be exercised here"
        )

    if sdk_backend == "e2b":
        version = _e2b_sdk_version()
        if version is None:
            pytest.skip("e2b SDK not installed or its version is unparseable here")
        if "cpu_vcpus" in request and version < E2B_CPU_COUNT_FLOOR:
            pytest.skip(
                f"installed e2b SDK {version} predates cpuCount "
                f"(since 2.64.0); need >= {E2B_CPU_COUNT_FLOOR}"
            )
        if "memory_mib" in request and version < E2B_MEMORY_MB_FLOOR:
            pytest.skip(
                f"installed e2b SDK {version} predates memoryMB "
                f"(since 2.66.0); need >= {E2B_MEMORY_MB_FLOOR}"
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
                create_options=_create_resources_options(sdk_backend, request),
            )
        except ImportError as exc:
            pytest.skip(f"backend SDK unavailable: {exc}")
        # No skip on create rejections: the preflight proved the request is a
        # real scale-up within [boot, max] with an aligned delta, so a range
        # rejection would be a contract bug (e.g. mis-parsed cpuCount /
        # memoryMB) and must fail rather than skip.
        raw = adapter.info().raw
        cpu_vcpus = request.get("cpu_vcpus")
        if cpu_vcpus is not None:
            reported_cpu = raw.get("cpuCount")
            assert reported_cpu is not None, (
                f"backend {sdk_backend!r} sandbox info does not report cpuCount; "
                "the requested create resources were likely dropped (issue #2873 "
                f"contract); raw={raw!r}"
            )
            assert int(reported_cpu) == cpu_vcpus, (
                f"reported cpuCount={reported_cpu!r} does not match the requested "
                f"{cpu_vcpus} vCPUs (create units drifted); raw={raw!r}"
            )
        memory_mib = request.get("memory_mib")
        if memory_mib is not None:
            reported_memory = raw.get("memoryMB")
            assert reported_memory is not None, (
                f"backend {sdk_backend!r} sandbox info does not report memoryMB; "
                "the requested create resources were likely dropped (issue #2873 "
                f"contract); raw={raw!r}"
            )
            assert int(reported_memory) == memory_mib, (
                f"reported memoryMB={reported_memory!r} does not match the "
                f"requested {memory_mib} MiB (create units drifted); raw={raw!r}"
            )
    finally:
        if adapter is not None:
            safe_kill(adapter, sdk_e2e_config)
