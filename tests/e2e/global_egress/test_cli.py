# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Live subprocess checks for ``cubeopscli cluster global-egress`` (get / set)."""

from __future__ import annotations

import json
import os
import shutil
import subprocess
from pathlib import Path
from urllib.parse import urlsplit

import pytest
from ops_client import canonical_allow_target

pytestmark = [pytest.mark.e2e, pytest.mark.global_egress]


def _online_node_info(online: list[dict]) -> dict[str, tuple[str, bool]]:
    assert online, "expected at least one healthy node in cluster"
    out: dict[str, tuple[str, bool]] = {}
    for n in online:
        node_id = n["nodeID"].strip()
        host_ip = n["hostIP"].strip()
        assert node_id, f"empty nodeID in /api/v1/nodes entry: {n}"
        assert host_ip, f"empty hostIP in /api/v1/nodes entry: {n}"
        ge = n.get("globalEgress") or {}
        assert isinstance(ge.get("denyEnabled"), bool), f"missing boolean globalEgress.denyEnabled: {n}"
        out[node_id] = (host_ip, ge["denyEnabled"])
    return out


def _assert_cli_nodes_converged(
    data: dict, expected_rev: int, expected_nodes: dict[str, tuple[str, bool]]
) -> None:
    cli_nodes = data.get("nodes")
    assert isinstance(cli_nodes, list) and cli_nodes, f"expected non-empty nodes in CLI get --json: {data}"
    by_id: dict[str, dict] = {}
    for entry in cli_nodes:
        nid = str(entry.get("node_id") or "").strip()
        hip = str(entry.get("host_ip") or "").strip()
        assert nid, f"CLI returned empty node_id: {entry}"
        assert hip, f"CLI returned empty host_ip: {entry}"
        by_id[nid] = entry

    for nid, (expected_ip, expected_deny_enabled) in expected_nodes.items():
        assert nid in by_id, f"healthy node {nid} missing from CLI nodes: {cli_nodes}"
        entry = by_id[nid]
        assert entry["host_ip"] == expected_ip, f"node {nid} host_ip mismatch: {entry} vs {expected_ip}"
        assert entry["status"] == "synced", f"node {nid} not synced in CLI output: {entry}"
        assert entry["applied_revision"] == expected_rev, f"node {nid} applied_revision mismatch: {entry}"
        assert entry.get("deny_enabled") is expected_deny_enabled, f"node {nid} deny_enabled mismatch: {entry}"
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


def test_cli_get_and_json_output(ops, wait_converged) -> None:
    policy = ops.get_policy()
    expected_rev = int(policy["revision"])
    converged_nodes = wait_converged(expected_rev)
    expected_nodes = _online_node_info(converged_nodes)

    plain = _cli(ops, "get")
    assert plain.returncode == 0, plain.stderr
    assert "revision" in plain.stdout.lower()
    assert "deny_enabled" in plain.stdout.lower()
    assert "synced" in plain.stdout.lower()
    for nid, (hip, _deny_enabled) in expected_nodes.items():
        assert nid in plain.stdout, f"node_id {nid} missing from plain CLI output:\n{plain.stdout}"
        assert hip in plain.stdout, f"host_ip {hip} missing from plain CLI output:\n{plain.stdout}"

    as_json = _cli(ops, "get", "--json")
    assert as_json.returncode == 0, as_json.stderr
    data = json.loads(as_json.stdout)
    assert data["spec"] == policy["spec"]
    assert data["revision"] == expected_rev
    _assert_cli_nodes_converged(data, expected_rev, expected_nodes)


def test_cli_set_replaces_lists_with_revision(
    ops, wait_converged, restore_global_egress
) -> None:
    initial = ops.get_policy()
    rev = initial["revision"]

    r1 = _cli(
        ops, "set", "--deny", "192.0.2.0/24",
        "--allow", "192.0.2.1:53:udp", "--revision", str(rev), "--operator", "e2e-cli",
    )
    assert r1.returncode == 0, r1.stderr
    v1 = ops.get_policy()
    assert v1["spec"] == {
        "deny_out": ["192.0.2.0/24"], "allow_out": ["192.0.2.1:53:udp"],
    }
    assert v1["revision"] == rev + 1

    # Stale revision must fail with 409.
    r_stale = _cli(ops, "set", "--deny", "198.51.100.0/24", "--revision", str(rev))
    assert r_stale.returncode != 0
    assert "http 409" in r_stale.stderr.lower(), r_stale.stderr

    r2 = _cli(
        ops,
        "set",
        "--deny",
        "198.51.100.0/24",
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
    assert "DNS" in r2.stderr and "192.0.2.1:53:udp" in r2.stderr
    v2 = ops.get_policy()
    assert v2["spec"]["deny_out"] == ["198.51.100.0/24"]
    assert sorted(v2["spec"]["allow_out"]) == ["198.51.100.91:993:tcp", "198.51.100.92:icmp"]

    converged_nodes = wait_converged(v2["revision"])
    expected_nodes = _online_node_info(converged_nodes)
    after = _cli(ops, "get", "--json")
    assert after.returncode == 0, after.stderr
    after_data = json.loads(after.stdout)
    _assert_cli_nodes_converged(after_data, int(v2["revision"]), expected_nodes)
    for entry in after_data["nodes"]:
        if entry["node_id"] in expected_nodes:
            assert entry["allow_count"] == 2
            assert entry["deny_count"] == (1 if entry["deny_enabled"] else 0)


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
                "deny_out": ["10.0.0.0/8", "169.254.0.0/16"],
                "allow_out": ["10.96.0.10/32:53:udp"],
            }
        ),
        encoding="utf-8",
    )
    r_mixed = _cli(ops, "set", "--file", str(good_file), "--allow", "10.0.0.1/32")
    assert r_mixed.returncode != 0

    # 4. Combining --deny and --clear-deny must be rejected.
    r_conflict = _cli(ops, "set", "--deny", "10.0.0.0/8", "--clear-deny")
    assert r_conflict.returncode != 0

    # 4b. Removed cluster-wide --deny-enabled flag and spec field must be rejected.
    r_removed_flag = _cli(ops, "set", "--deny-enabled=true")
    assert r_removed_flag.returncode != 0
    legacy_file = tmp_path / "legacy-spec.json"
    legacy_file.write_text(
        json.dumps({"deny_enabled": True, "deny_out": [], "allow_out": []}),
        encoding="utf-8",
    )
    r_removed_field = _cli(ops, "set", "--file", str(legacy_file))
    assert r_removed_field.returncode != 0

    # 5. Valid --file succeeds.
    r_good = _cli(ops, "set", "--file", str(good_file), "--operator", "e2e-cli-set")
    assert r_good.returncode == 0, r_good.stderr
    spec = ops.get_policy()["spec"]
    assert spec["deny_out"] == ["10.0.0.0/8", "169.254.0.0/16"]
    assert spec["allow_out"] == [canonical_allow_target("10.96.0.10/32:53:udp")]

    for field in ("allow", "deny"):
        cleared = _cli(ops, "set", f"--clear-{field}")
        assert cleared.returncode == 0, cleared.stderr
        spec[f"{field}_out"] = []
        assert ops.get_policy()["spec"] == spec

    backup = json.loads(wrapper.stdout)["spec"]
    good_file.write_text(json.dumps(backup), encoding="utf-8")
    restored = _cli(ops, "set", "--file", str(good_file))
    assert restored.returncode == 0, restored.stderr
    assert ops.get_policy()["spec"] == restore_global_egress["spec"]


@pytest.mark.skipif(
    os.environ.get("GLOBAL_EGRESS_TEST_ALLOW_ALL") != "1",
    reason="allow-all requires an isolated, disposable cluster",
)
def test_cli_warns_on_allow_all(ops, restore_global_egress) -> None:
    result = _cli(ops, "set", "--allow", "0.0.0.0/0")
    assert result.returncode == 0, result.stderr
    assert "WARNING: allow_out contains 0.0.0.0/0" in result.stderr
