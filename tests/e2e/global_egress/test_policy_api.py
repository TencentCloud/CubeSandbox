# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Live CubeOps HTTP API + OpsAgent pull convergence tests for global egress policy."""

from __future__ import annotations

from concurrent.futures import ThreadPoolExecutor

import pytest
from ops_client import (
    DEFAULT_RFC6890_CIDRS,
    POLICY_PATH,
    OpsError,
    canonical_allow_target,
)

pytestmark = [pytest.mark.e2e, pytest.mark.global_egress]


def test_get_policy_and_nodes_status(ops, wait_converged) -> None:
    policy = ops.get_policy()
    assert isinstance(policy.get("spec"), dict)
    assert set(policy["spec"]) == {"deny_out", "allow_out"}
    assert isinstance(policy.get("revision"), int) and policy["revision"] >= 1
    assert "nodes" not in policy
    for node in wait_converged(policy["revision"]):
        ge = node["globalEgress"]
        assert ge["allowCount"] == len(policy["spec"]["allow_out"]), node
        assert ge["denyCount"] == (len(policy["spec"]["deny_out"]) if ge["denyEnabled"] else 0), node


def test_put_lists_and_verify_node_counts(
    ops, wait_converged, restore_global_egress
) -> None:
    before_rev = restore_global_egress["revision"]
    test_allow = "198.51.100.77/32:8443:tcp"
    test_icmp = "198.51.100.78/32:icmp"

    policy = ops.replace_policy(
        revision=before_rev,
        deny_out=list(DEFAULT_RFC6890_CIDRS),
        allow_out=[test_allow, test_icmp],
    )
    assert policy["revision"] == before_rev + 1
    assert canonical_allow_target(test_allow) in policy["spec"]["allow_out"]
    assert canonical_allow_target(test_icmp) in policy["spec"]["allow_out"]

    nodes = wait_converged(policy["revision"])
    for node in nodes:
        ge = node["globalEgress"]
        assert ge["allowCount"] == 2, node
        expected_deny = 14 if ge["denyEnabled"] else 0
        assert ge["denyCount"] == expected_deny, node


@pytest.mark.parametrize(
    "bad_allow",
    [
        ["::ffff:10.0.0.0/104"],
        ["10.0.0.1:080:tcp"],
        ["10.0.0.1:70000:tcp"],
        ["10.0.0.0/24:443:tcp"],
    ],
)
def test_validation_rejects_malformed_allow_out(
    ops, restore_global_egress, bad_allow: list[str]
) -> None:
    current = ops.get_policy()
    spec = current["spec"]
    with pytest.raises(OpsError) as exc_info:
        ops.replace_policy(
            revision=current["revision"],
            deny_out=spec["deny_out"],
            allow_out=bad_allow,
        )
    assert exc_info.value.status == 400


def test_validation_requires_full_put_and_limits_both_lists(
    ops, wait_converged, restore_global_egress
) -> None:
    current = ops.get_policy()
    # Partial PUT (missing required fields) is rejected with 400.
    with pytest.raises(OpsError) as partial_exc:
        ops.replace_policy(revision=current["revision"], deny_out=[])
    assert partial_exc.value.status == 400

    # Removed cluster-wide deny_enabled field must be rejected by strict decoding (400).
    with pytest.raises(OpsError) as unknown_exc:
        ops._request(
            "PUT",
            POLICY_PATH,
            body={
                "revision": current["revision"],
                "deny_enabled": True,
                "deny_out": [],
                "allow_out": [],
            },
        )
    assert unknown_exc.value.status == 400

    too_many = [f"10.{(i >> 8) & 0xff}.{i & 0xff}.1/32" for i in range(513)]
    for field in ("allow_out", "deny_out"):
        with pytest.raises(OpsError) as exc_info:
            ops.replace_policy(revision=current["revision"], **{**current["spec"], field: too_many})
        assert exc_info.value.status == 400

    at_limit = ops.replace_policy(
        revision=current["revision"],
        deny_out=too_many[:512], allow_out=too_many[:512],
    )
    assert len(at_limit["spec"]["deny_out"]) == len(at_limit["spec"]["allow_out"]) == 512
    for node in wait_converged(at_limit["revision"]):
        status = node["globalEgress"]
        assert status["allowCount"] == 512, node
        assert status["denyCount"] == (512 if status["denyEnabled"] else 0), node


def test_concurrent_puts_with_same_revision_enforce_optimistic_lock(
    ops, wait_converged, restore_global_egress
) -> None:
    """When multiple callers PUT the same revision, exactly one wins and the rest get 409."""
    current = ops.get_policy()
    base_rev = current["revision"]
    base_spec = current["spec"]
    targets = [f"198.51.100.{100 + i}/32:443:tcp" for i in range(5)]

    def _put(target: str) -> tuple[str, int]:
        try:
            ops.replace_policy(
                revision=base_rev,
                deny_out=base_spec["deny_out"],
                allow_out=[target],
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
    wait_converged(after["revision"])
