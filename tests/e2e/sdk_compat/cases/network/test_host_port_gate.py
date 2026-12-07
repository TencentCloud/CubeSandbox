# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Unit tests for the host-port feature-gate error classification."""

import pytest

from cases.network.test_sandbox_to_sandbox import (
    _host_port_gate_closed,
    _host_port_lookup_disabled,
)

pytestmark = pytest.mark.framework


@pytest.mark.parametrize(
    ("status", "message", "expected"),
    [
        (403, "host-port lookup (CUBE_API_ALLOW_GET_HOST_PORT=false)", True),
        (403, "request forbidden by gateway", False),
        (401, "CUBE_API_ALLOW_GET_HOST_PORT=false", False),
        (404, "sandbox not found", False),
    ],
)
def test_host_port_lookup_disabled_requires_gate_error(status, message, expected):
    error = Exception(message)
    error.status_code = status
    assert _host_port_lookup_disabled(error) is expected

@pytest.mark.parametrize(
    ("status", "body", "expected"),
    [
        (403, '{"message":"... (CUBE_API_ALLOW_GET_HOST_PORT=false)"}', True),
        (403, "<html>403 Forbidden</html>", False),
        (404, '{"message":"sandbox not found"}', False),
    ],
)
def test_module_probe_recognizes_only_the_gate(status, body, expected):
    assert _host_port_gate_closed(status, body) is expected
