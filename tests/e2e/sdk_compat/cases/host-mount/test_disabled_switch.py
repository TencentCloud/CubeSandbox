# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Default-off host-mount switch coverage.

The rest of ``cases/host-mount/`` skips when CubeMaster has
``extra_conf.enable_host_mount`` left at false. These cases run on that
stock cluster: a real mount request must fail with the disabled error, and
an empty list must still create a normal sandbox.
"""

from __future__ import annotations

import pytest

from framework.assertions import assert_command_ok
from framework.capabilities import HOST_MOUNT
from framework.host_mount import (
    cube_master_host_mount_enabled,
    expect_create_rejected,
    host_mount_metadata,
    is_host_mount_disabled_error,
    mount_option,
    skip_if_host_mount_backend_unavailable,
    under_prefix,
)
from framework.lifecycle import managed_control_sandbox

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.p1,
    pytest.mark.requires_capability(HOST_MOUNT),
]


@pytest.fixture(autouse=True)
def _require_disabled_host_mount_cluster(sdk_backend, sdk_e2e_config):
    skip_if_host_mount_backend_unavailable(sdk_backend, sdk_e2e_config)
    if cube_master_host_mount_enabled(sdk_backend, sdk_e2e_config):
        pytest.skip(
            "CubeMaster host-mount is enabled; this module covers the default-off switch"
        )


def test_disabled_switch_rejects_host_mount(sdk_backend, sdk_e2e_config):
    """A real host-mount request fails closed while the CubeMaster switch is off."""
    metadata = host_mount_metadata(
        [mount_option(under_prefix("disabled-probe"), "/mnt/disabled")]
    )
    message = expect_create_rejected(
        sdk_backend,
        sdk_e2e_config,
        metadata,
        role="host_mount_disabled_switch",
    )
    assert is_host_mount_disabled_error(message), (
        "disabled cluster must reject host-mount with the enable_host_mount "
        f"error, got: {message}"
    )


def test_disabled_switch_empty_list_is_noop(sdk_backend, sdk_e2e_config):
    """``host-mount: []`` still creates a sandbox while the switch is off."""
    with managed_control_sandbox(
        sdk_backend,
        sdk_e2e_config,
        metadata={"test_role": "host_mount_empty_list_disabled", **host_mount_metadata([])},
    ) as sandbox:
        result = sandbox.run_command(
            "echo alive",
            timeout=sdk_e2e_config.command_timeout,
        )
        assert_command_ok(result)
        assert result.stdout.strip() == "alive"
