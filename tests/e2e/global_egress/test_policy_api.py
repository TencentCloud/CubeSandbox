# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Live CubeOps HTTP API + OpsAgent convergence tests for global egress policy."""

from __future__ import annotations

from concurrent.futures import ThreadPoolExecutor

import json

import pytest

from ops_client import DEFAULT_RFC6890_CIDRS, OpsError, POLICY_PATH, canonical_allow_target

pytestmark = [pytest.mark.e2e, pytest.mark.global_egress]


def test_get_policy_returns_view_and_nodes(ops) -> None:
    view = ops.get_policy()
    assert isinstance(view.get("spec"), dict)
    assert isinstance(view.get("revision"), int) and view["revision"] >= 1
    assert isinstance(view.get("spec_hash"), str) and view["spec_hash"]
    assert view.get("source") in ("bootstrap", "runtime")
    nodes = view.get("nodes") or []
    assert nodes, f"expected at least one registered node in view: {view}"


def test_patch_allow_and_deny_converges_nodes(ops, e2e_config, restore_global_egress) -> None:
    before_rev = restore_global_egress["revision"]
    test_allow = "198.51.100.77/32:8443:tcp"
    test_icmp = "198.51.100.78/32:icmp"

    res = ops.patch_policy(add_allow_out=[test_allow, test_icmp])
    view = res["view"]
    assert view["revision"] == before_rev + 1
    assert view["source"] == "runtime"
    assert canonical_allow_target(test_allow) in view["spec"]["allow_out"]
    assert canonical_allow_target(test_icmp) in view["spec"]["allow_out"]

    converged = ops.wait_converged(
        view["spec_hash"], timeout=e2e_config.converge_timeout
    )
    assert converged["synced_count"] >= 1
    assert converged["drifted_count"] == 0

    res2 = ops.patch_policy(remove_allow_out=[test_allow, test_icmp])
    view2 = res2["view"]
    assert view2["revision"] == before_rev + 2
    assert canonical_allow_target(test_allow) not in view2["spec"]["allow_out"]
    assert canonical_allow_target(test_icmp) not in view2["spec"]["allow_out"]
    ops.wait_converged(view2["spec_hash"], timeout=e2e_config.converge_timeout)


def test_reset_defaults_restores_rfc6890(ops, e2e_config, restore_global_egress) -> None:
    ops.patch_policy(add_allow_out=["10.250.250.10/32:443:tcp"])
    res = ops.reset_defaults()
    view = res["view"]
    assert sorted(view["spec"]["deny_out"]) == sorted(DEFAULT_RFC6890_CIDRS)
    assert view["spec"]["allow_out"] == []
    assert view["spec"]["auto_allow_default_dns"] is True
    assert view["spec"]["auto_deny_node_local"] is True
    ops.wait_converged(view["spec_hash"], timeout=e2e_config.converge_timeout)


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
        ops.patch_policy(add_allow_out=bad_allow)
    assert exc_info.value.status == 400


def test_validation_rejects_over_512_entries_and_oversized_body(
    ops, restore_global_egress
) -> None:
    too_many = [f"10.{(i >> 8) & 0xff}.{i & 0xff}.1/32" for i in range(513)]
    with pytest.raises(OpsError) as exc_info:
        ops.replace_policy(deny_out=too_many, allow_out=[])
    assert exc_info.value.status == 400

    # >1 MiB body must be rejected before decoding unbounded JSON.
    oversized = b'{"allow_out":["' + (b"a" * (1024 * 1024 + 128)) + b'"]}'
    with pytest.raises(OpsError) as body_exc:
        ops.send_raw("PUT", POLICY_PATH, oversized)
    assert body_exc.value.status in (400, 413)


def test_history_records_updates_and_sanitizes_internal_operator(
    ops, restore_global_egress
) -> None:
    dirty_op = "e2e-op\r\nFAKE-LOG"
    res = ops.patch_policy(
        add_allow_out=["198.51.100.88/32:443:tcp"],
        operator=dirty_op,
        use_internal=True,
    )
    rev = res["view"]["revision"]
    entries = ops.history(limit=10)
    assert entries, "expected history entry after global egress update"
    top = entries[0]
    assert "\r" not in (top.get("operator") or "")
    assert "\n" not in (top.get("operator") or "")
    assert top.get("operator") == "e2e-opFAKE-LOG"
    detail = json.loads(top.get("detail") or "{}")
    assert detail.get("revision") == rev
    assert canonical_allow_target("198.51.100.88/32:443:tcp") in detail.get("allow_out", [])


def test_concurrent_patches_never_lose_updates(
    ops, e2e_config, restore_global_egress
) -> None:
    """Concurrent PATCH calls must either succeed serially or return 409 CAS conflict."""
    targets = [f"198.51.100.{100 + i}/32:443:tcp" for i in range(6)]

    def _apply(target: str) -> tuple[str, int]:
        try:
            ops.patch_policy(add_allow_out=[target])
            return target, 200
        except OpsError as exc:
            return target, exc.status

    with ThreadPoolExecutor(max_workers=len(targets)) as pool:
        outcomes = list(pool.map(_apply, targets))

    for target, status in outcomes:
        assert status in (200, 409), f"unexpected status {status} for {target}"

    succeeded = [target for target, status in outcomes if status == 200]
    assert succeeded, "at least one concurrent PATCH should succeed"
    current = ops.get_policy()
    allow_set = set(current["spec"]["allow_out"])
    for target in succeeded:
        stored = canonical_allow_target(target)
        assert stored in allow_set, f"lost update for {stored}; allow_out={allow_set}"
    ops.wait_converged(current["spec_hash"], timeout=e2e_config.converge_timeout)
