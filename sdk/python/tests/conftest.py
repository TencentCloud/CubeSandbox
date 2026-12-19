# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

from __future__ import annotations

import os

import pytest

from cubesandbox import Config


def pytest_addoption(parser):
    e2e = parser.getgroup("cubesandbox e2e")
    e2e.addoption(
        "--run-e2e",
        action="store_true",
        default=False,
        help="run tests that hit a live CubeAPI instance",
    )
    e2e.addoption(
        "--cube-api-url",
        default=None,
        help="CubeAPI URL for e2e tests; defaults to CUBE_API_URL or http://127.0.0.1:3000",
    )
    e2e.addoption(
        "--cube-template-id",
        default=None,
        help="existing template ID for read-only e2e tests; defaults to CUBE_TEMPLATE_ID",
    )
    e2e.addoption(
        "--cube-template-image",
        default=None,
        help="image used by template create e2e; defaults to CUBE_TEMPLATE_E2E_IMAGE",
    )


@pytest.fixture
def l7_e2e_env(pytestconfig: pytest.Config) -> tuple[str, Config]:
    if not pytestconfig.getoption("--run-e2e") and os.environ.get("CUBE_E2E") != "1":
        pytest.skip("use --run-e2e or set CUBE_E2E=1")
    template = pytestconfig.getoption("--cube-template-id") or os.environ.get("CUBE_TEMPLATE_ID")
    if not template:
        pytest.skip("set CUBE_TEMPLATE_ID or --cube-template-id")
    url = pytestconfig.getoption("--cube-api-url") or os.environ.get("CUBE_API_URL")
    return template, Config(api_url=url or "http://127.0.0.1:3000")
