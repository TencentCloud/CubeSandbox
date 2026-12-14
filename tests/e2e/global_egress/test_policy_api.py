# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Live CubeOps HTTP API + OpsAgent pull convergence tests for global egress policy."""

from __future__ import annotations

from concurrent.futures import ThreadPoolExecutor

import pytest

from ops_client import OpsError, POLICY_PATH, canonical_allow_target, node_global_egress

pytestmark = [pytest.mark.e2e, pytest.mark.global_egress]


def test_get_policy_and_nodes_status(ops) -> None:
    policy = ops.get_policy()
    assert isinstance(policy.get("spec"), dict)
    assert isinstance(policy["spec"].get("enabled"), bool)
    assert isinstance(policy.get("revision"), int) and policy["revision"] >= 1
    assert "nodes" not in policy
    nodes = ops.list_nodes()
    assert nodes, "expected at least one registered node from /api/v1/nodes"


def test_put_allow_out_and_enabled_toggle_converges_nodes(
    ops, e2e_config, restore_global_egress
) -> None:
    before_rev = restore_global_egress["revision"]
    test_allow = "198.51.100.77/32:8443:tcp"
    test_icmp = "198.51.100.78/32:icmp"

    def _enable_and_add_allow(spec: dict) -> None:
        spec["enabled"] = True
        spec["allow_out"].extend([test_allow, test_icmp])

    policy = ops.update_policy(_enable_and_add_allow)
    assert policy["revision"] == before_rev + 1
    assert policy["spec"]["enabled"] is True
    assert canonical_allow_target(test_allow) in policy["spec"]["allow_out"]
    assert canonical_allow_target(test_icmp) in policy["spec"]["allow_out"]

    converged_nodes = ops.wait_converged(
        policy["revision"], timeout=e2e_config.converge_timeout
    )
    assert len(converged_nodes) >= 1
    min_deny = len(policy["spec"]["deny_out"])
    for node in converged_nodes:
        ge = node_global_egress(node)
        assert ge["allow_count"] >= 2, f"expected allow_count >= 2 while enabled: {node}"
        assert ge["deny_count"] >= min_deny, f"expected deny_count >= {min_deny} while enabled: {node}"

    # Disabling global egress clears BPF maps on nodes while preserving stored rules.
    disabled = ops.update_policy(lambda s: s.__setitem__("enabled", False))
    assert disabled["spec"]["enabled"] is False
    assert canonical_allow_target(test_allow) in disabled["spec"]["allow_out"]
    disabled_nodes = ops.wait_converged(
        disabled["revision"], timeout=e2e_config.converge_timeout
    )
    for node in disabled_nodes:
        ge = node_global_egress(node)
        assert ge["deny_count"] == 0
        assert ge["allow_count"] == 0

    # Re-enabling restores enforcement without losing rules.
    reenabled = ops.update_policy(lambda s: s.__setitem__("enabled", True))
    assert reenabled["spec"]["enabled"] is True
    reenabled_nodes = ops.wait_converged(
        reenabled["revision"], timeout=e2e_config.converge_timeout
    )
    for node in reenabled_nodes:
        ge = node_global_egress(node)
        assert ge["allow_count"] >= 2, f"expected allow_count >= 2 after re-enable: {node}"
        assert ge["deny_count"] >= min_deny, f"expected deny_count >= {min_deny} after re-enable: {node}"


@pytest.mark.parametrize(
    "bad_allow",
    [
        ["0.0.0.0/0"],
        ["::ffff:10.0.0.0/104"],
        ["10.0.0.1:080:tcp"],
        ["10.0.0.1:70000:tcp"],
        ["10.0.0.0/24:443:tcp"],
    ],
)
def test_validation_rejects_unsafe_or_malformed_allow_out(
    ops, restore_global_egress, bad_allow: list[str]
) -> None:
    current = ops.get_policy()
    spec = current["spec"]
    with pytest.raises(OpsError) as exc_info:
        ops.replace_policy(
            revision=current["revision"],
            enabled=spec["enabled"],
            deny_out=spec["deny_out"],
            allow_out=bad_allow,
            auto_allow_default_dns=spec["auto_allow_default_dns"],
            auto_deny_node_local=spec["auto_deny_node_local"],
        )
    assert exc_info.value.status == 400


def test_validation_rejects_partial_put_and_over_512_entries(
    ops, restore_global_egress
) -> None:
    current = ops.get_policy()
    spec = current["spec"]

    # Partial PUT (missing required fields) is rejected with 400.
    with pytest.raises(OpsError) as partial_exc:
        ops.replace_policy(revision=current["revision"], enabled=False)
    assert partial_exc.value.status == 400

    too_many = [f"10.{(i >> 8) & 0xff}.{i & 0xff}.1/32" for i in range(513)]
    with pytest.raises(OpsError) as exc_info:
        ops.replace_policy(
            revision=current["revision"],
            enabled=spec["enabled"],
            deny_out=too_many,
            allow_out=[],
            auto_allow_default_dns=spec["auto_allow_default_dns"],
            auto_deny_node_local=spec["auto_deny_node_local"],
        )
    assert exc_info.value.status == 400


def test_removed_endpoints_return_404_or_405(ops) -> None:
    for method, path in (
        ("PATCH", POLICY_PATH),
        ("POST", f"{POLICY_PATH}/reset-defaults"),
        ("GET", f"{POLICY_PATH}/history"),
    ):
        with pytest.raises(OpsError) as exc_info:
            ops.send_raw(method, path, b"{}" if method != "GET" else None)
        assert exc_info.value.status in (404, 405)


def test_concurrent_puts_with_same_revision_enforce_optimistic_lock(
    ops, e2e_config, restore_global_egress
) -> None:
    """When multiple callers PUT the same revision, exactly one wins and the rest get 409."""
    current = ops.get_policy()
    base_rev = current["revision"]
    base_spec = current["spec"]
    base_allow = list(base_spec["allow_out"])
    targets = [f"198.51.100.{100 + i}/32:443:tcp" for i in range(5)]

    def _put(target: str) -> tuple[str, int]:
        try:
            ops.replace_policy(
                revision=base_rev,
                enabled=base_spec["enabled"],
                deny_out=base_spec["deny_out"],
                allow_out=[*base_allow, target],
                auto_allow_default_dns=base_spec["auto_allow_default_dns"],
                auto_deny_node_local=base_spec["auto_deny_node_local"],
            )
            return target, 200
        except OpsError as exc:
            return target, exc.status

    with ThreadPoolExecutor(max_workers=len(targets)) as pool:
        outcomes = list(pool.map(_put, targets))

    statuses = [status for _, status in outcomes]
    assert statuses.count(200) == 1, f"expected exactly 1 winner, got {outcomes}"
    assert statuses.count(409) == len(targets) - 1, f"expected 409 for losers, got {outcomes}"

    winner = next(target for target, status in outcomes if status == 200)
    after = ops.get_policy()
    assert after["revision"] == base_rev + 1
    assert canonical_allow_target(winner) in after["spec"]["allow_out"]
    ops.wait_converged(after["revision"], timeout=e2e_config.converge_timeout)
