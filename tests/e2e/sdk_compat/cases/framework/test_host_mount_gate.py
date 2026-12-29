# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Pure-logic unit tests for the host-mount enablement gate."""

from __future__ import annotations

import pytest

from framework.host_mount import (
    HOST_MOUNT_DISABLED_MARKER,
    host_mount_annotation_is_noop,
    is_host_mount_disabled_error,
)

pytestmark = pytest.mark.framework


def test_disabled_error_matches_cubemaster_message():
    message = (
        "host-mount is disabled: set extra_conf.enable_host_mount "
        "to true in CubeMaster configuration"
    )
    assert is_host_mount_disabled_error(message)
    assert is_host_mount_disabled_error(RuntimeError(message))
    assert HOST_MOUNT_DISABLED_MARKER in message


def test_other_create_errors_are_not_treated_as_disabled():
    assert not is_host_mount_disabled_error(
        'host-mount entry[0]: hostPath "/etc/passwd" is not within an allowed mount prefix'
    )
    assert not is_host_mount_disabled_error("template is not ready")


@pytest.mark.parametrize(
    "raw",
    [None, "", "  ", "[]", " [] ", "null", "NULL", "[ ]"],
)
def test_empty_host_mount_annotations_are_noops(raw):
    assert host_mount_annotation_is_noop(raw)


@pytest.mark.parametrize(
    "raw",
    [
        '[{"hostPath":"/data/shared/data","mountPath":"/mnt/data"}]',
        "not-json",
        "{}",
    ],
)
def test_nonempty_or_malformed_host_mount_annotations_are_requests(raw):
    assert not host_mount_annotation_is_noop(raw)
