# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Hermetic assertions on the E2B SDK create-resources wire contract.

The live round trip lives in ``cases/lifecycle/test_create_resources.py``;
this module pins, offline and without any backend, what the *installed* e2b
SDK actually puts on the wire — the part that CubeAPI's ``cpuCount`` /
``memoryMB`` create support (issue #2873) depends on:

* ``Sandbox.create`` accepts ``cpu_count`` (since SDK 2.64.0) and
  ``memory_mb`` (since SDK 2.66.0).
* ``NewSandbox`` / ``NewSandboxV2`` serialize those kwargs under the E2B
  wire names ``cpuCount`` / ``memoryMB`` with the values passed through
  verbatim — whole vCPUs and MiB, with no unit conversion inside the SDK.

A field rename or unit drift in a future SDK release fails here wherever the
suite runs with e2b installed (one version per virtualenv; see
``e2b-versions.txt``). Without e2b the tests skip, so hermetic gates that
install only ``requirements.txt`` stay green.
"""

from __future__ import annotations

import importlib.metadata

import pytest

from adapters.e2b_adapter import _accepts_keyword

pytestmark = [
    pytest.mark.framework,
    pytest.mark.sdk_compat,
]

# NewSandbox gained cpuCount in SDK 2.64.0 and memoryMB in SDK 2.66.0
# (recorded against the published wheels in e2b-versions.txt).
CPU_COUNT_FLOOR = (2, 64, 0)
MEMORY_MB_FLOOR = (2, 66, 0)
KNOWN_SDK_MAJOR = 2

PROBE_TEMPLATE_ID = "tpl-wire-contract-probe"


def _installed_e2b_version() -> tuple[int, int, int] | None:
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


@pytest.fixture(scope="module")
def e2b_version() -> tuple[int, int, int]:
    version = _installed_e2b_version()
    if version is None:
        pytest.skip("e2b SDK not installed or its version is unparseable here")
    if version[0] != KNOWN_SDK_MAJOR:
        pytest.skip(
            f"e2b SDK {version} is outside the pinned 2.x wire contract; "
            "re-record e2b-versions.txt for the new major first"
        )
    return version


def _create_payload_kwargs(version: tuple[int, int, int]) -> dict:
    kwargs: dict = {}
    if version >= CPU_COUNT_FLOOR:
        kwargs["cpu_count"] = 4
    if version >= MEMORY_MB_FLOOR:
        kwargs["memory_mb"] = 2048
    return kwargs


def _new_sandbox_classes() -> tuple:
    from e2b.api.client.models.new_sandbox import NewSandbox
    from e2b.api.client.models.new_sandbox_v2 import NewSandboxV2

    return (NewSandbox, NewSandboxV2)


def test_sandbox_create_signature_carries_resource_kwargs(e2b_version):
    import e2b

    # "accepted" means a named parameter or a **kwargs passthrough — the
    # suite's own _accepts_keyword() predicate (review of #2874), not a
    # check that the SDK happens to name the parameter explicitly.
    if e2b_version >= CPU_COUNT_FLOOR:
        assert _accepts_keyword(e2b.Sandbox.create, "cpu_count"), (
            f"e2b {e2b_version} Sandbox.create no longer accepts cpu_count "
            "(the >= 2.64.0 wire contract)"
        )
    if e2b_version >= MEMORY_MB_FLOOR:
        assert _accepts_keyword(e2b.Sandbox.create, "memory_mb"), (
            f"e2b {e2b_version} Sandbox.create no longer accepts memory_mb "
            "(the >= 2.66.0 wire contract)"
        )


def test_create_payload_uses_e2b_field_names_and_verbatim_units(e2b_version):
    kwargs = _create_payload_kwargs(e2b_version)
    if not kwargs:
        pytest.skip(f"e2b {e2b_version} predates both create-resource fields")

    for model_class in _new_sandbox_classes():
        payload = model_class(template_id=PROBE_TEMPLATE_ID, **kwargs).to_dict()
        if e2b_version >= CPU_COUNT_FLOOR:
            assert payload.get("cpuCount") == 4, (
                f"{model_class.__name__} serialized cpu_count as "
                f"{payload.get('cpuCount')!r}; expected the wire name "
                "'cpuCount' with the whole-vCPU value 4 passed through "
                "verbatim (no millicore conversion)"
            )
        if e2b_version >= MEMORY_MB_FLOOR:
            assert payload.get("memoryMB") == 2048, (
                f"{model_class.__name__} serialized memory_mb as "
                f"{payload.get('memoryMB')!r}; expected the wire name "
                "'memoryMB' with the MiB value 2048 passed through verbatim"
            )
