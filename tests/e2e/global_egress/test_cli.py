# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Live subprocess checks for ``cubeopscli cluster global-egress``."""

from __future__ import annotations

import json
import shutil
import subprocess
from pathlib import Path
from urllib.parse import urlsplit

import pytest

from ops_client import canonical_allow_target

pytestmark = [pytest.mark.e2e, pytest.mark.global_egress]


def _cli(ops, *args: str) -> subprocess.CompletedProcess[str]:
    binary = shutil.which("cubeopscli")
    if not binary:
        pytest.skip("cubeopscli not found on PATH")
    parsed = urlsplit(ops.base_url)
    host = parsed.hostname or "127.0.0.1"
    port = str(parsed.port or 3010)
    cmd = [
        binary,
        "--address",
        host,
        "--port",
        port,
        "cluster",
        "global-egress",
        *args,
    ]
    return subprocess.run(cmd, capture_output=True, text=True, check=False)


def test_cli_get_and_json_output(ops) -> None:
    plain = _cli(ops, "get")
    assert plain.returncode == 0, plain.stderr
    assert "Revision:" in plain.stdout or "revision" in plain.stdout.lower()

    as_json = _cli(ops, "get", "--json")
    assert as_json.returncode == 0, as_json.stderr
    data = json.loads(as_json.stdout)
    assert "spec" in data and "spec_hash" in data and "revision" in data


def test_cli_allow_deny_patch_and_history(
    ops, e2e_config, restore_global_egress
) -> None:
    allow_entry = "198.51.100.91/32:993:tcp"
    icmp_entry = "198.51.100.92/32:icmp"
    stored_allow = canonical_allow_target(allow_entry)
    stored_icmp = canonical_allow_target(icmp_entry)
    deny_entry = "198.51.100.0/24"

    r1 = _cli(ops, "allow", "add", "--operator", "e2e-cli", allow_entry, icmp_entry)
    assert r1.returncode == 0, r1.stderr
    view = ops.get_policy()
    assert stored_allow in view["spec"]["allow_out"]
    assert stored_icmp in view["spec"]["allow_out"]

    r2 = _cli(ops, "deny", "add", "--operator", "e2e-cli", deny_entry)
    assert r2.returncode == 0, r2.stderr
    assert deny_entry in ops.get_policy()["spec"]["deny_out"]

    r3 = _cli(ops, "patch", "--auto-deny-node-local=false", "--operator", "e2e-cli")
    assert r3.returncode == 0, r3.stderr
    assert ops.get_policy()["spec"]["auto_deny_node_local"] is False

    r4 = _cli(ops, "allow", "remove", "--operator", "e2e-cli", allow_entry, icmp_entry)
    assert r4.returncode == 0, r4.stderr
    remaining = ops.get_policy()["spec"]["allow_out"]
    assert stored_allow not in remaining
    assert stored_icmp not in remaining

    hist = _cli(ops, "history", "--limit", "5")
    assert hist.returncode == 0, hist.stderr
    assert "e2e-cli" in hist.stdout

    ops.wait_converged(timeout=e2e_config.converge_timeout)


def test_cli_set_footgun_guards(
    ops, tmp_path: Path, restore_global_egress
) -> None:
    # 1. Clearing deny_out without --clear-deny must be rejected.
    r_empty = _cli(ops, "set", "--auto-allow-default-dns=true")
    assert r_empty.returncode != 0
    assert "clear-deny" in (r_empty.stderr + r_empty.stdout).lower()

    # 2. Feeding `get --json` wrapper directly to `set --file` must be rejected
    #    by strict JSON decoding (unknown top-level keys `spec`, `revision`, ...).
    wrapper = _cli(ops, "get", "--json")
    assert wrapper.returncode == 0, wrapper.stderr
    bad_file = tmp_path / "get-wrapper.json"
    bad_file.write_text(wrapper.stdout, encoding="utf-8")
    r_wrapper = _cli(ops, "set", "--file", str(bad_file))
    assert r_wrapper.returncode != 0

    # 3. Mixing --file with inline flags must be rejected.
    good_file = tmp_path / "spec.json"
    good_file.write_text(
        json.dumps(
            {
                "deny_out": ["10.0.0.0/8", "169.254.0.0/16"],
                "allow_out": ["10.96.0.10/32:53:udp"],
                "auto_allow_default_dns": True,
                "auto_deny_node_local": True,
            }
        ),
        encoding="utf-8",
    )
    r_mixed = _cli(ops, "set", "--file", str(good_file), "--allow", "10.0.0.1/32")
    assert r_mixed.returncode != 0

    # 4. Valid --file succeeds.
    r_good = _cli(ops, "set", "--file", str(good_file), "--operator", "e2e-cli-set")
    assert r_good.returncode == 0, r_good.stderr
    spec = ops.get_policy()["spec"]
    assert spec["deny_out"] == ["10.0.0.0/8", "169.254.0.0/16"]
    assert spec["allow_out"] == [canonical_allow_target("10.96.0.10/32:53:udp")]
