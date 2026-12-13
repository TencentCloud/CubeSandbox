# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Live CubeOps HTTP API + OpsAgent pull convergence tests for global egress policy."""

from __future__ import annotations

from concurrent.futures import ThreadPoolExecutor

import pytest

from ops_client import OpsError, POLICY_PATH, canonical_allow_target

pytestmark = [pytest.mark.e2e, pytest.mark.global_egress]


def test_get_policy_returns_view_and_nodes(ops) -> None:
    view = ops.get_policy()
    assert isinstance(view.get("spec"), dict)
    assert isinstance(view["spec"].get("enabled"), bool)
    assert isinstance(view.get("revision"), int) and view["revision"] >= 1
    assert view.get("source") in ("bootstrap", "runtime")
    nodes = view.get("nodes") or []
    assert nodes, f"expected at least one registered node in view: {view}"


def test_put_allow_out_and_enabled_toggle_converges_nodes(
    ops, e2e_config, restore_global_egress
) -> None:
    before_rev = restore_global_egress["revision"]
    test_allow = "198.51.100.77/32:8443:tcp"
    test_icmp = "198.51.100.78/32:icmp"

    view = ops.update_policy(
        lambda s: s["allow_out"].extend([test_allow, test_icmp])
    )
    assert view["revision"] == before_rev + 1
    assert view["source"] == "runtime"
    assert canonical_allow_target(test_allow) in view["spec"]["allow_out"]
    assert canonical_allow_target(test_icmp) in view["spec"]["allow_out"]

    converged = ops.wait_converged(
        view["revision"], timeout=e2e_config.converge_timeout
    )
    assert converged["synced_count"] >= 1
    assert converged["drifted_count"] == 0

    # Disabling global egress clears BPF maps on nodes while preserving stored rules.
    disabled = ops.replace_policy(revision=view["revision"], enabled=False)
    assert disabled["spec"]["enabled"] is False
    assert canonical_allow_target(test_allow) in disabled["spec"]["allow_out"]
    disabled_converged = ops.wait_converged(
        disabled["revision"], timeout=e2e_config.converge_timeout
    )
    for node in disabled_converged["nodes"]:
        assert node["deny_count"] == 0
        assert node["allow_count"] == 0

    # Re-enabling restores enforcement without losing rules.
    reenabled = ops.replace_policy(revision=disabled["revision"], enabled=True)
    assert reenabled["spec"]["enabled"] is True
    ops.wait_converged(reenabled["revision"], timeout=e2e_config.converge_timeout)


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
    with pytest.raises(OpsError) as exc_info:
        ops.replace_policy(allow_out=bad_allow)
    assert exc_info.value.status == 400


def test_validation_rejects_over_512_entries_and_oversized_body(
    ops, restore_global_egress
) -> None:
    too_many = [f"10.{(i >> 8) & 0xff}.{i & 0xff}.1/32" for i in range(513)]
    with pytest.raises(OpsError) as exc_info:
        ops.replace_policy(deny_out=too_many, allow_out=[])
    assert exc_info.value.status == 400

    oversized = b'{"allow_out":["' + (b"a" * (1024 * 1024 + 128)) + b'"]}'
    with pytest.raises(OpsError) as body_exc:
        ops.send_raw("PUT", POLICY_PATH, oversized)
    assert body_exc.value.status in (400, 413)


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
    base_allow = list(current["spec"]["allow_out"])
    targets = [f"198.51.100.{100 + i}/32:443:tcp" for i in range(5)]

    def _put(target: str) -> tuple[str, int]:
        try:
            ops.replace_policy(
                revision=base_rev,
                allow_out=[*base_allow, target],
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
