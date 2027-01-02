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


def _active_global_egress() -> set[tuple[str, str]]:
    output = subprocess.check_output(
        ["cubevsmapdump", "--map", "global_egress", "--compact"], timeout=5
    )
    dump = json.loads(output)
    if dump.get("errors"):
        raise RuntimeError(f"cannot read global_egress: {dump['errors']}")
    return {(row["target"], row["action"]) for row in dump["maps"]["global_egress"]}


def _expected_global_egress(common: dict) -> set[tuple[str, str]]:
    policy = common.get("global_egress_policy") or {}
    if not policy.get("deny_enabled"):
        return set()

    skips = set()
    for target in common.get("operator_allow_out") or []:
        target = target.strip().lower()
        if ":" in target:
            skips.add(target.replace("/32:", ":"))
        elif target:
            skips.add(str(ipaddress.IPv4Network(target, strict=False)))
    for server in common.get("default_dns_servers") or []:
        server = server.strip()
        if server and ipaddress.ip_address(server).version == 4:
            skips.update((f"{server}:53:udp", f"{server}:53:tcp"))

    # Keep overlapping prefixes; only an identical key loses its skip.
    denies = {
        str(ipaddress.IPv4Network(cidr.strip(), strict=False))
        for cidr in policy.get("deny_out") or []
    }
    return {(key, "deny") for key in denies} | {(key, "skip") for key in skips - denies}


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
        self.wait_for_policy(common)
        self.wait_for_dns_learn(_expected_dns_learn(common))
        return raw

    def wait_for_policy(self, common: dict) -> None:
        expected = _expected_global_egress(common)
        deadline = time.monotonic() + self.reload_timeout
        while (actual := _active_global_egress()) != expected:
            if time.monotonic() >= deadline:
                raise AssertionError(f"global_egress: expected {sorted(expected)}, got {sorted(actual)}")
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

    def set_fields(self, **fields: dict | list | bool | None) -> dict:
        """Publish all changes in one file revision, without waiting for reload."""
        updated = self.path.read_text(encoding="utf-8")
        for key, value in fields.items():
            updated = patch_common_yaml(updated, key, value)
        self.write_bytes_atomic(updated.encode("utf-8"))
        return yaml.safe_load(updated)["common"]

    def apply(self, **fields: dict | list | None) -> None:
        self.wait_for_policy(self.set_fields(**fields))

    def apply_dns_learn_check(self, enabled: bool) -> None:
        self.set_fields(dns_learn_server_ip_check_enabled=enabled)
        self.wait_for_dns_learn(enabled)

    def restore(self, raw: bytes) -> None:
        self.write_bytes_atomic(raw)
        common = yaml.safe_load(raw)["common"]
        self.wait_for_policy(common)
        self.wait_for_dns_learn(_expected_dns_learn(common))
