# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Live subprocess checks for ``cubeopscli cluster global-egress`` (get / set)."""

from __future__ import annotations

import json
import shutil
import subprocess
from pathlib import Path
from urllib.parse import urlsplit

import pytest

from ops_client import canonical_allow_target, node_host_ip

pytestmark = [pytest.mark.e2e, pytest.mark.global_egress]


def _online_node_ips(ops) -> dict[str, str]:
    nodes = ops.list_nodes()
    online = [n for n in nodes if n.get("healthy", n.get("online", True))]
    assert online, "expected at least one healthy node in cluster"
    out: dict[str, str] = {}
    for n in online:
        node_id = str(n.get("nodeID") or n.get("node_id") or n.get("id") or "").strip()
        host_ip = node_host_ip(n)
        assert node_id, f"missing node_id in /api/v1/nodes entry: {n}"
        assert host_ip, f"missing host_ip in /api/v1/nodes entry: {n}"
        out[node_id] = host_ip
    return out


def _assert_cli_nodes_converged(data: dict, expected_rev: int, expected_nodes: dict[str, str]) -> None:
    cli_nodes = data.get("nodes")
    assert isinstance(cli_nodes, list) and cli_nodes, f"expected non-empty nodes in CLI get --json: {data}"
    by_id: dict[str, dict] = {}
    for entry in cli_nodes:
        nid = str(entry.get("node_id") or "").strip()
        hip = str(entry.get("host_ip") or "").strip()
        assert nid, f"CLI returned empty node_id: {entry}"
        assert hip, f"CLI returned empty host_ip: {entry}"
        by_id[nid] = entry

    for nid, expected_ip in expected_nodes.items():
        assert nid in by_id, f"healthy node {nid} missing from CLI nodes: {cli_nodes}"
        entry = by_id[nid]
        assert entry["host_ip"] == expected_ip, f"node {nid} host_ip mismatch: {entry} vs {expected_ip}"
        assert entry["status"] == "synced", f"node {nid} not synced in CLI output: {entry}"
        assert entry["applied_revision"] == expected_rev, f"node {nid} applied_revision mismatch: {entry}"
        assert not entry.get("last_error"), f"node {nid} reported last_error: {entry}"

    assert data.get("synced_count", 0) >= len(expected_nodes), f"synced_count too low: {data}"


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


def test_cli_get_and_json_output(ops, e2e_config) -> None:
    policy = ops.get_policy()
    expected_rev = int(policy["revision"])
    ops.wait_converged(expected_rev, timeout=e2e_config.converge_timeout)
    expected_nodes = _online_node_ips(ops)

    plain = _cli(ops, "get")
    assert plain.returncode == 0, plain.stderr
    assert "revision" in plain.stdout.lower()
    assert "enabled" in plain.stdout.lower()
    assert "synced" in plain.stdout.lower()
    for nid, hip in expected_nodes.items():
        assert nid in plain.stdout, f"node_id {nid} missing from plain CLI output:\n{plain.stdout}"
        assert hip in plain.stdout, f"host_ip {hip} missing from plain CLI output:\n{plain.stdout}"

    as_json = _cli(ops, "get", "--json")
    assert as_json.returncode == 0, as_json.stderr
    data = json.loads(as_json.stdout)
    assert "spec" in data and "revision" in data and "enabled" in data["spec"]
    _assert_cli_nodes_converged(data, expected_rev, expected_nodes)


def test_cli_set_inline_and_enabled_toggle_with_revision(
    ops, e2e_config, restore_global_egress
) -> None:
    initial = ops.get_policy()
    rev = initial["revision"]

    r1 = _cli(ops, "set", "--enabled=false", "--revision", str(rev), "--operator", "e2e-cli")
    assert r1.returncode == 0, r1.stderr
    v1 = ops.get_policy()
    assert v1["spec"]["enabled"] is False
    assert v1["revision"] == rev + 1

    # Stale revision must fail with 409.
    r_stale = _cli(ops, "set", "--enabled=true", "--revision", str(rev))
    assert r_stale.returncode != 0

    r2 = _cli(
        ops,
        "set",
        "--enabled=true",
        "--allow",
        "198.51.100.91/32:993:tcp",
        "--allow",
        "198.51.100.92/32:icmp",
        "--revision",
        str(v1["revision"]),
        "--operator",
        "e2e-cli",
    )
    assert r2.returncode == 0, r2.stderr
    v2 = ops.get_policy()
    assert v2["spec"]["enabled"] is True
    assert canonical_allow_target("198.51.100.91/32:993:tcp") in v2["spec"]["allow_out"]
    assert canonical_allow_target("198.51.100.92/32:icmp") in v2["spec"]["allow_out"]

    ops.wait_converged(v2["revision"], timeout=e2e_config.converge_timeout)
    expected_nodes = _online_node_ips(ops)
    after = _cli(ops, "get", "--json")
    assert after.returncode == 0, after.stderr
    after_data = json.loads(after.stdout)
    _assert_cli_nodes_converged(after_data, int(v2["revision"]), expected_nodes)
    for entry in after_data["nodes"]:
        if entry["node_id"] in expected_nodes:
            assert entry["allow_count"] >= 2, f"expected allow_count >= 2 after set: {entry}"


def test_cli_set_footgun_guards(
    ops, tmp_path: Path, restore_global_egress
) -> None:
    # 1. Empty invocation must be rejected.
    r_empty = _cli(ops, "set")
    assert r_empty.returncode != 0

    # 2. Feeding `get --json` wrapper directly to `set --file` must be rejected.
    wrapper = _cli(ops, "get", "--json")
    assert wrapper.returncode == 0, wrapper.stderr
    bad_file = tmp_path / "get-wrapper.json"
    bad_file.write_text(wrapper.stdout, encoding="utf-8")
    r_wrapper = _cli(ops, "set", "--file", str(bad_file))
    assert r_wrapper.returncode != 0

    # 3. Mixing --file with inline spec flags must be rejected.
    good_file = tmp_path / "spec.json"
    good_file.write_text(
        json.dumps(
            {
                "enabled": True,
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

    # 4. Combining --deny and --clear-deny must be rejected.
    r_conflict = _cli(ops, "set", "--deny", "10.0.0.0/8", "--clear-deny")
    assert r_conflict.returncode != 0

    # 5. Valid --file succeeds.
    r_good = _cli(ops, "set", "--file", str(good_file), "--operator", "e2e-cli-set")
    assert r_good.returncode == 0, r_good.stderr
    spec = ops.get_policy()["spec"]
    assert spec["enabled"] is True
    assert spec["deny_out"] == ["10.0.0.0/8", "169.254.0.0/16"]
    assert spec["allow_out"] == [canonical_allow_target("10.96.0.10/32:53:udp")]
