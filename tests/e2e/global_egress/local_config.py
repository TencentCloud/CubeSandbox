# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Node-local Cubelet dynamicconf/conf.yaml helper for global egress E2E tests."""

from __future__ import annotations

import ipaddress
import json
import os
import re
import subprocess
import tempfile
import time
from pathlib import Path

import yaml


def _common_span(lines: list[str]) -> tuple[int, int, str]:
    start = None
    end = len(lines)
    for i, line in enumerate(lines):
        if re.match(r"^common:[ \t]*(#.*)?\r?\n?$", line):
            start = i
            break
    if start is None:
        raise ValueError("missing top-level 'common:' section in conf.yaml")
    indent = None
    for i in range(start + 1, len(lines)):
        line = lines[i]
        if re.match(r"^[^ \t#\r\n]", line):
            end = i
            break
        m = re.match(r"^( +)[^ #\r\n]", line)
        if m and indent is None:
            indent = m.group(1)
    return start, end, indent or "  "


def patch_common_yaml(content: str, key: str, value: dict | list | bool | None) -> str:
    """Edit only the target field. None removes the field, not its parent."""
    lines = content.splitlines(keepends=True)
    if lines and not lines[-1].endswith("\n"):
        lines[-1] += "\n"
    start, end, indent = _common_span(lines)
    block = [] if value is None else [f"{indent}{key}: {json.dumps(value)}\n"]
    block_start = block_end = end
    for i in range(start + 1, end):
        if lines[i].startswith(f"{indent}{key}:"):
            block_start = i
            block_end = i + 1
            for j in range(i + 1, end):
                if not lines[j].strip() or lines[j].lstrip().startswith("#"):
                    continue
                if not lines[j].startswith(indent + " "):
                    break
                block_end = j + 1
            break

    updated = "".join(lines[:block_start] + block + lines[block_end:])
    expected = yaml.safe_load(content)
    if value is None:
        expected["common"].pop(key, None)
    else:
        expected["common"][key] = value
    if yaml.safe_load(updated) != expected:
        raise ValueError(f"unexpected config change while editing common.{key}")
    return updated


def _active_deny() -> set[str]:
    output = subprocess.check_output(
        ["cubevsmapdump", "--map", "global_deny_out", "--compact"], timeout=5
    )
    dump = json.loads(output)
    if dump.get("errors"):
        raise RuntimeError(f"cannot read global_deny_out: {dump['errors']}")
    return set(dump["maps"]["global_deny_out"])


def _expected_deny(policy: dict | None) -> set[str]:
    if not policy or not policy.get("deny_enabled"):
        return set()
    return {str(ipaddress.IPv4Network(cidr.strip(), strict=False)) for cidr in policy.get("deny_out") or []}


def _active_dns_learn() -> bool:
    output = subprocess.check_output(
        ["cubevsmapdump", "--map", "dns_learn_ipchk", "--compact"], timeout=5
    )
    dump = json.loads(output)
    if dump.get("errors"):
        raise RuntimeError(f"cannot read dns_learn_ipchk: {dump['errors']}")
    return bool(dump["maps"]["dns_learn_ipchk"]["dns_learn_server_ip_check_enabled"])


def _expected_dns_learn(common: dict | None) -> bool:
    return bool((common or {}).get("dns_learn_server_ip_check_enabled"))


class LocalGlobalEgressConfig:
    """Atomically edits Cubelet's dynamicconf/conf.yaml and waits for hot-reload."""

    def __init__(self, path: str | Path, *, reload_timeout: float = 30) -> None:
        self.path = Path(path)
        self.reload_timeout = reload_timeout

    def snapshot(self) -> bytes:
        raw = self.path.read_bytes()
        common = yaml.safe_load(raw)["common"]
        self.wait_for_policy(common.get("global_egress_policy"))
        self.wait_for_dns_learn(_expected_dns_learn(common))
        return raw

    def wait_for_policy(self, policy: dict | None) -> None:
        expected = _expected_deny(policy)
        deadline = time.monotonic() + self.reload_timeout
        while (actual := _active_deny()) != expected:
            if time.monotonic() >= deadline:
                raise AssertionError(f"global_deny_out: expected {sorted(expected)}, got {sorted(actual)}")
            time.sleep(0.25)

    def wait_for_dns_learn(self, enabled: bool) -> None:
        deadline = time.monotonic() + self.reload_timeout
        while (actual := _active_dns_learn()) != enabled:
            if time.monotonic() >= deadline:
                raise AssertionError(f"dns_learn_ipchk: expected {enabled}, got {actual}")
            time.sleep(0.25)

    def write_bytes_atomic(self, data: bytes) -> None:
        original = self.path.stat()
        with tempfile.NamedTemporaryFile(dir=self.path.parent, delete=False) as tmp:
            try:
                tmp.write(data)
                tmp.flush()
                os.fchown(tmp.fileno(), original.st_uid, original.st_gid)
                os.fchmod(tmp.fileno(), original.st_mode)
                os.replace(tmp.name, self.path)
            finally:
                Path(tmp.name).unlink(missing_ok=True)

    def set_field(self, key: str, value: dict | list | bool | None) -> None:
        updated = patch_common_yaml(self.path.read_text(encoding="utf-8"), key, value)
        self.write_bytes_atomic(updated.encode("utf-8"))

    def apply(self, policy: dict | None) -> None:
        self.set_field("global_egress_policy", policy)
        self.wait_for_policy(policy)

    def apply_dns_learn_check(self, enabled: bool) -> None:
        self.set_field("dns_learn_server_ip_check_enabled", enabled)
        self.wait_for_dns_learn(enabled)

    def restore(self, raw: bytes) -> None:
        self.write_bytes_atomic(raw)
        common = yaml.safe_load(raw)["common"]
        self.wait_for_policy(common.get("global_egress_policy"))
        self.wait_for_dns_learn(_expected_dns_learn(common))
