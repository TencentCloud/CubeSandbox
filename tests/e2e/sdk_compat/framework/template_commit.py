# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Helpers for lifecycle cases that commit a sandbox into a template.

Commit drives CubeMaster's HTTP endpoint through ``cubemastercli``, so these
helpers only work where the CLI is installed and the control-plane port is
reachable (``CUBEMASTERCLI`` / ``CUBE_MASTER_ADDR`` / ``CUBE_MASTER_PORT``).
Callers skip cleanly when that environment is absent, e.g. on a remote
CubeAPI-only runner.
"""

from __future__ import annotations

import json
import os
import shutil
import socket
import subprocess

import pytest

DEFAULT_COMMIT_ADDR = "127.0.0.1"
DEFAULT_COMMIT_PORT = "8089"
CLI_SKIP_REASON = (
    "cubemastercli is not available on this host; set CUBEMASTERCLI to run "
    "template-commit cases"
)


def resolve_cubemastercli(env: dict[str, str] | None = None) -> str | None:
    values = os.environ if env is None else env
    explicit = (values.get("CUBEMASTERCLI") or "").strip()
    if explicit:
        return explicit if shutil.which(explicit) else None
    return shutil.which("cubemastercli")


def commit_endpoint(env: dict[str, str] | None = None) -> tuple[str, str]:
    values = os.environ if env is None else env
    addr = (values.get("CUBE_MASTER_ADDR") or DEFAULT_COMMIT_ADDR).strip() or DEFAULT_COMMIT_ADDR
    port = (values.get("CUBE_MASTER_PORT") or DEFAULT_COMMIT_PORT).strip() or DEFAULT_COMMIT_PORT
    return addr, port


def require_template_commit() -> tuple[str, str, str]:
    """Return ``(cli, addr, port)`` or skip when the local commit path is absent."""
    cli = resolve_cubemastercli()
    if not cli:
        pytest.skip(CLI_SKIP_REASON)
    addr, port = commit_endpoint()
    try:
        with socket.create_connection((addr, int(port)), timeout=2):
            pass
    except (OSError, ValueError) as exc:
        pytest.skip(f"CubeMaster commit endpoint {addr}:{port} is unreachable: {exc}")
    return cli, addr, port


def _cli(cli: str, addr: str, port: str, *args: str, timeout: int) -> subprocess.CompletedProcess:
    return subprocess.run(
        [cli, "-a", addr, "-p", port, *args],
        capture_output=True,
        text=True,
        timeout=timeout,
        check=False,
    )


def commit_sandbox_to_template(sandbox_id: str, *, timeout: int = 900) -> str:
    """Commit a live sandbox into a template via CubeMaster's Commit path.

    The SDK snapshot API takes a full AppSnapshot image and does not preserve
    the restart policy/probe request fields under test here; ``tpl commit``
    drives CubeMaster Commit instead. ``--json`` returns before the async build
    finishes, so follow the reported build ID with ``tpl build-watch``.
    """
    cli, addr, port = require_template_commit()
    proc = _cli(cli, addr, port, "tpl", "commit", "--sandbox-id", sandbox_id, "--json", timeout=timeout)
    output = (proc.stdout or "") + (proc.stderr or "")
    if proc.returncode != 0:
        raise AssertionError(f"commit failed rc={proc.returncode}: {output[:800]}")
    try:
        payload = json.loads(proc.stdout)
    except json.JSONDecodeError:
        raise AssertionError(f"commit returned non-JSON output: {output[:800]}")
    template_id = payload.get("template_id") or payload.get("templateID")
    build_id = payload.get("build_id") or payload.get("buildID")
    if build_id:
        watched = _cli(cli, addr, port, "tpl", "build-watch", "--build-id", str(build_id), timeout=timeout)
        if watched.returncode != 0:
            watch_output = (watched.stdout or "") + (watched.stderr or "")
            raise AssertionError(f"commit build {build_id} failed: {watch_output[-800:]}")
    if not template_id:
        raise AssertionError(f"commit response has no template_id: {payload!r}")
    return str(template_id)


def delete_template(template_id: str | None, *, timeout: int = 300) -> None:
    """Best-effort cleanup for a committed template."""
    if not template_id:
        return
    cli = resolve_cubemastercli()
    if not cli:
        return
    addr, port = commit_endpoint()
    try:
        _cli(cli, addr, port, "tpl", "delete", template_id, timeout=timeout)
    except (OSError, subprocess.TimeoutExpired):
        pass
