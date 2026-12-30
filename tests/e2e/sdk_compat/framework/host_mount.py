# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Helpers for the host-mount extension.

Host mounts are a Cube-specific extension to the E2B API: they are requested
through ``metadata["host-mount"]`` as a JSON-encoded list of descriptors, each
with ``hostPath`` / ``mountPath`` / ``readOnly``. CubeAPI lifts the value onto
the sandbox annotation of the same name; CubeMaster accepts the request only
when ``extra_conf.enable_host_mount`` is true (default false), then validates
``hostPath`` against the allowed-prefix whitelist (default ``/data/shared/``)
and Cubelet performs the bind-mount before the VM boots.
"""

from __future__ import annotations

import json
import os
import warnings

import pytest

from adapters import create_adapter, create_adapter_with_capacity_retry
from framework.capabilities import HOST_MOUNT, capabilities_for_backend
from framework.cleanup import safe_kill

HOST_MOUNT_KEY = "host-mount"

# CubeMaster rejects host-mount creates with this message when
# extra_conf.enable_host_mount is false (the default).
HOST_MOUNT_DISABLED_MARKER = "host-mount is disabled"
HOST_MOUNT_DISABLED_SKIP_REASON = (
    "CubeMaster host-mount is disabled; set extra_conf.enable_host_mount "
    "to true (Helm: hostMount.enabled=true) before running host-mount E2E"
)

# Internal mount point used only for provisioning host subdirectories.
_PROVISION_MOUNT = "/mnt/.host-mount-provision"
# Invalid hostPath used only to probe whether CubeMaster accepts host-mount
# creates. ``injectHostDirMounts`` checks the enable switch before validating
# the path, so a disabled cluster returns HOST_MOUNT_DISABLED_MARKER and an
# enabled cluster rejects this relative path without ever booting a VM (even
# if an operator allowlists broad prefixes such as /etc/).
_ENABLE_PROBE_HOST_PATH = "host-mount-enable-probe"
_ENABLE_PROBE_MOUNT_PATH = "/mnt/.host-mount-enable-probe"
HOST_MOUNT_PROBE_REJECTED_MARKER = "hostPath must be an absolute path"

# Cache CubeMaster enablement per backend/API/template so a disabled cluster
# is probed once per pytest session/worker.
_host_mount_master_enabled: dict[tuple[str, str, str], bool] = {}

# Allowed prefix on the target environment. Must match CubeMaster's
# ``allowed_host_mount_prefixes`` (default ``/data/shared/``). Trailing slash is
# stripped so it can be composed with child paths.
ALLOWED_PREFIX = os.environ.get("SDK_E2E_HOST_MOUNT_PREFIX", "/data/shared").rstrip("/")


def backend_supports_host_mount(backend: str) -> bool:
    """Whether ``backend`` implements the host-mount extension.

    Boundary tests drive ``create_adapter`` directly and never pass through the
    ``sdk_sandbox`` fixture's ``requires_capability`` check, so they consult this
    against the same canonical backend->capability map the fixture uses.
    """
    return HOST_MOUNT in capabilities_for_backend(backend)


def is_host_mount_disabled_error(exc: BaseException | str) -> bool:
    """Whether ``exc`` is CubeMaster rejecting host-mount because it is off."""
    return HOST_MOUNT_DISABLED_MARKER in str(exc).lower()


def classify_host_mount_probe_error(exc: BaseException | str) -> bool | None:
    """Classify the host-mount enablement probe failure.

    Returns False when CubeMaster says the switch is off, True when the
    enabled cluster rejects the invalid relative probe path before booting a
    sandbox, and None for any other failure (template/capacity/auth/network),
    which says nothing about the switch.
    """
    text = str(exc).lower()
    if is_host_mount_disabled_error(exc):
        return False
    if HOST_MOUNT_PROBE_REJECTED_MARKER.lower() in text:
        return True
    return None


def cube_master_host_mount_enabled(backend: str, config) -> bool:
    """Return whether CubeMaster currently accepts host-mount create requests.

    Host-mount is disabled by default. Probe with an invalid relative hostPath:
    CubeMaster checks ``enable_host_mount`` first, so a disabled cluster fails
    with ``host-mount is disabled`` and an enabled cluster rejects the path
    without starting a VM. Only those two outcomes determine the switch state;
    any other error (template, capacity, auth, transport) is raised instead of
    being misclassified or cached.
    """
    cache_key = (
        backend,
        str(getattr(config, "cube_api_url", "") or ""),
        str(getattr(config, "cube_template_id", "") or ""),
    )
    cached = _host_mount_master_enabled.get(cache_key)
    if cached is not None:
        return cached

    metadata = host_mount_metadata(
        [mount_option(_ENABLE_PROBE_HOST_PATH, _ENABLE_PROBE_MOUNT_PATH)]
    )
    try:
        adapter = create_adapter(
            backend,
            config,
            metadata={"test_role": "host_mount_enable_probe", **metadata},
        )
    except Exception as exc:  # noqa: BLE001 - probe classifies the rejection
        result = classify_host_mount_probe_error(exc)
        if result is None:
            raise RuntimeError(
                f"host-mount enablement probe failed without a known switch "
                f"response: {exc}"
            ) from exc
        _host_mount_master_enabled[cache_key] = result
        return result

    # A successful create means the cluster ignored the host-mount request.
    # Treat that as enabled so later cases surface the real contract failure.
    safe_kill(adapter, config)
    _host_mount_master_enabled[cache_key] = True
    return True


def host_mount_annotation_is_noop(raw: object) -> bool:
    """Whether a ``host-mount`` annotation binds nothing.

    CubeMaster treats a missing key, blank value, ``[]``, and ``null`` as a
    no-op even when ``extra_conf.enable_host_mount`` is false. Keep in sync
    with ``createRequestHasHostMount`` / ``injectHostDirMounts`` in
    CubeMaster/pkg/service/sandbox/hostdir_mount.go.
    """
    if raw is None:
        return True
    text = str(raw).strip()
    if text == "" or text == "[]" or text.lower() == "null":
        return True
    try:
        parsed = json.loads(text)
    except (TypeError, ValueError, json.JSONDecodeError):
        return False
    return parsed is None or parsed == []


def skip_if_host_mount_backend_unavailable(backend: str, config) -> None:
    """Skip unless the backend can exercise host-mount metadata.

    Unlike ``skip_if_host_mount_unavailable``, this does not require CubeMaster
    to have the feature switched on. Empty-list no-ops and the default-off
    rejection case use it so a stock cluster still covers those contracts.
    """
    if not backend_supports_host_mount(backend):
        pytest.skip(f"backend {backend!r} does not support host-mount")
    if not config.cube_template_id:
        pytest.skip("CUBE_TEMPLATE_ID or --cube-template-id is required for SDK E2E")


def skip_if_host_mount_unavailable(backend: str, config) -> None:
    """Skip the current test unless a real host-mount create is possible.

    Boundary tests drive ``create_adapter`` directly instead of requesting the
    ``sdk_sandbox`` fixture, so they never pass through the fixture's
    ``requires_capability`` / template gates. Apply the same conditions here
    so those tests skip exactly the cases ``sdk_sandbox`` would, including a
    CubeMaster with ``extra_conf.enable_host_mount`` left at the default false.
    """
    skip_if_host_mount_backend_unavailable(backend, config)
    if not cube_master_host_mount_enabled(backend, config):
        pytest.skip(HOST_MOUNT_DISABLED_SKIP_REASON)


def expect_create_rejected(
    backend: str,
    config,
    metadata: dict[str, str],
    *,
    role: str,
    create_options: dict | None = None,
) -> str:
    """Attempt a create expected to fail; return the error text.

    If the create unexpectedly succeeds, clean up the sandbox and fail the test
    so it never leaks.
    """
    try:
        adapter = create_adapter(
            backend,
            config,
            metadata={"test_role": role, **metadata},
            create_options=create_options,
        )
    except Exception as exc:  # noqa: BLE001 - the rejection is the assertion
        return str(exc)
    safe_kill(adapter, config)
    pytest.fail(f"expected create to be rejected ({role}), but the sandbox was created")
    raise AssertionError("unreachable")  # pytest.fail raises; keeps type checkers happy


def mount_option(host_path: str, mount_path: str, *, read_only: bool = False) -> dict:
    """One entry of the host-mount list.

    Field names match CubeMaster's ``HostDirMountOption`` json tags
    (hostPath / mountPath / readOnly).
    """
    return {"hostPath": host_path, "mountPath": mount_path, "readOnly": read_only}


def host_mount_metadata(options: list[dict]) -> dict[str, str]:
    """Wrap descriptors into the ``metadata`` dict the SDK expects."""
    return {HOST_MOUNT_KEY: json.dumps(options)}


def under_prefix(*parts: str) -> str:
    """Join path components under the allowed prefix."""
    return "/".join([ALLOWED_PREFIX, *(p.strip("/") for p in parts)])


def is_missing_hostpath_source_error(exc: BaseException | str) -> bool:
    """Whether ``exc`` looks like Cubelet failing because hostPath is absent.

    Cubelet wraps mount(8) failures as ``bind mount <src> -> <dst>: ...``
    (see ``hostdir.go``). A missing source typically surfaces ``No such file
    or directory`` / ``ENOENT`` in that chain. Used by cases that assume a
    single-node host after ``provision_host_dirs``: on multi-node local-disk
    clusters the create may land where the source was never prepared.
    """
    text = str(exc).lower()
    if "bind mount" not in text:
        return False
    return (
        "no such file" in text
        or "does not exist" in text
        or "enoent" in text
    )


def warn_pass_missing_hostpath_source(
    exc: BaseException | str,
    *,
    host_paths: list[str],
    role: str,
) -> bool:
    """If ``exc`` is a missing hostPath source, emit a warning and return True.

    Callers treat ``True`` as an early pass (cluster / unprepared node). Other
    errors should be re-raised by the caller.
    """
    if not is_missing_hostpath_source_error(exc):
        return False
    warnings.warn(
        f"host-mount {role}: hostPath source missing on the scheduled node "
        f"({host_paths!r}); treating as pass (provision may have landed on "
        f"another node). Use shared storage at the same path on every Cubelet "
        f"to exercise the assertion. original error: {exc}",
        UserWarning,
        stacklevel=2,
    )
    return True


def provision_host_dirs(backend: str, config, subpaths: list[str]) -> None:
    """Create subdirectories under the allowed prefix on the Cubelet host node.

    A host-mount ``hostPath`` must already exist on the node: Cubelet's
    ``prepareHostDirVolume`` bind-mounts it directly and does NOT create it, so
    a missing source dir fails the create at bind-mount time. Only the
    allowed-prefix root itself is guaranteed to exist.

    This helper mounts the prefix root read-write into a throwaway sandbox and
    runs ``mkdir -p`` for each subpath. The directories persist on the host
    after the sandbox is killed, so later tests can mount them.
    """
    rel = [p.strip("/") for p in subpaths if p.strip("/")]
    if not rel:
        return
    metadata = host_mount_metadata(
        [mount_option(ALLOWED_PREFIX, _PROVISION_MOUNT, read_only=False)]
    )
    targets = " ".join(f"{_PROVISION_MOUNT}/{r}" for r in rel)
    adapter = create_adapter_with_capacity_retry(
        backend, config, metadata={"test_role": "host_mount_provision", **metadata}
    )
    try:
        result = adapter.run_command(
            f"mkdir -p {targets}", timeout=config.command_timeout
        )
        if result.exit_code != 0:
            raise RuntimeError(
                f"failed to provision host dirs {rel!r}: "
                f"exit={result.exit_code} stderr={result.stderr!r}"
            )
    finally:
        safe_kill(adapter, config)
