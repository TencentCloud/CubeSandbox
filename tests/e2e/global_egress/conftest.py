# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Fixtures for the live platform global egress policy E2E suite.

Live tests are opt-in through ``--run-e2e`` so a plain ``pytest`` run stays
hermetic (only ``test_framework.py`` executes).
"""

from __future__ import annotations

import logging
import os
import sys
from dataclasses import dataclass
from pathlib import Path
from typing import Any

import pytest

logger = logging.getLogger(__name__)


def _find_sdk_path() -> Path | None:
    configured = os.environ.get("CUBE_PYTHON_SDK_PATH")
    if configured:
        candidate = Path(configured)
        return candidate if (candidate / "cubesandbox" / "__init__.py").is_file() else None
    for parent in Path(__file__).resolve().parents:
        candidate = parent / "sdk" / "python"
        if (candidate / "cubesandbox" / "__init__.py").is_file():
            return candidate
    return None


SDK_PATH = _find_sdk_path()
if SDK_PATH is not None:
    sys.path.insert(0, str(SDK_PATH))


def pytest_addoption(parser: pytest.Parser) -> None:
    parser.addoption(
        "--run-e2e",
        action="store_true",
        default=False,
        help="run live platform global egress policy E2E tests",
    )


def pytest_collection_modifyitems(
    config: pytest.Config, items: list[pytest.Item]
) -> None:
    if config.getoption("--run-e2e"):
        return
    skip = pytest.mark.skip(
        reason="live global egress E2E disabled; pass --run-e2e to run"
    )
    for item in items:
        if not item.get_closest_marker("framework"):
            item.add_marker(skip)


@dataclass(frozen=True)
class GlobalEgressE2EConfig:
    ops_url: str
    api_url: str
    username: str
    password: str
    template_id: str
    converge_timeout: float
    probe_timeout: int


@pytest.fixture(scope="session")
def e2e_config() -> GlobalEgressE2EConfig:
    return GlobalEgressE2EConfig(
        ops_url=os.environ.get("CUBEOPS_URL", "http://127.0.0.1:3010").strip().rstrip("/"),
        api_url=os.environ.get("CUBE_API_URL", "http://127.0.0.1:3000").strip().rstrip("/"),
        username=os.environ.get("CUBEOPS_USERNAME", "admin"),
        password=os.environ.get("CUBEOPS_PASSWORD", "admin"),
        template_id=os.environ.get("CUBE_TEMPLATE_ID", "").strip(),
        converge_timeout=float(os.environ.get("GLOBAL_EGRESS_CONVERGE_TIMEOUT", "45")),
        probe_timeout=int(os.environ.get("GLOBAL_EGRESS_PROBE_TIMEOUT", "5")),
    )


@pytest.fixture(scope="session")
def ops(e2e_config: GlobalEgressE2EConfig):
    from ops_client import GlobalEgressOpsClient

    client = GlobalEgressOpsClient(
        e2e_config.ops_url,
        username=e2e_config.username,
        password=e2e_config.password,
    )
    client.login()
    return client


@pytest.fixture
def wait_converged(ops, e2e_config):
    baseline = {n["nodeID"] for n in ops.list_nodes() if n["healthy"]}
    assert baseline, "expected at least one healthy node before the test"

    def wait(revision):
        return ops.wait_converged(
            revision, expected_nodes=baseline, timeout=e2e_config.converge_timeout
        )

    return wait


@pytest.fixture
def restore_global_egress(ops, e2e_config: GlobalEgressE2EConfig):
    """Snapshot the singleton cluster policy before a test and restore it on teardown."""
    before = ops.get_policy()
    yield before
    ops.restore_snapshot(
        before,
        operator="e2e-teardown",
        converge_timeout=e2e_config.converge_timeout,
    )


@dataclass
class SandboxManager:
    config: Any
    template_id: str
    created: list[Any]

    def create(
        self,
        *,
        template_id: str | None = None,
        allow_internet_access: bool = True,
        network: dict[str, Any] | None = None,
        timeout: int = 180,
    ):
        from cubesandbox import Sandbox

        kwargs: dict[str, Any] = {
            "template": template_id or self.template_id,
            "timeout": timeout,
            "allow_internet_access": allow_internet_access,
            "config": self.config,
        }
        if network is not None:
            kwargs["network"] = network
        sandbox = Sandbox.create(**kwargs)
        self.created.append(sandbox)
        return sandbox

    def kill_all(self) -> None:
        for sb in self.created:
            try:
                sb.kill()
            except Exception:
                logger.exception("Could not remove test sandbox %s", sb.sandbox_id)
        self.created.clear()


@pytest.fixture
def sandboxes(e2e_config: GlobalEgressE2EConfig):
    if not e2e_config.template_id:
        pytest.skip("dataplane tests require CUBE_TEMPLATE_ID")

    from cubesandbox import Config

    cfg = Config(
        api_url=e2e_config.api_url,
        template_id=e2e_config.template_id,
        request_timeout=180.0,
    )
    mgr = SandboxManager(config=cfg, template_id=e2e_config.template_id, created=[])
    try:
        yield mgr
    finally:
        mgr.kill_all()
