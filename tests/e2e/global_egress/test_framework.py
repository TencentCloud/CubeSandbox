# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Hermetic unit tests for LocalGlobalEgressConfig (run without --run-e2e)."""

from __future__ import annotations

from pathlib import Path

import pytest
import yaml

import local_config
from local_config import LocalGlobalEgressConfig, patch_common_yaml

pytestmark = [pytest.mark.framework, pytest.mark.global_egress]

_SAMPLE_CONF = """common:
  default_dns_servers:
    - 119.29.29.29
  operator_allow_out: []
  global_egress_policy:
    deny_enabled: false
host:
  scheduler_label: worker-a
"""


def test_packaged_config_apply_and_restore(tmp_path, monkeypatch) -> None:
    path = Path(__file__).resolve().parents[3] / "Cubelet/dynamicconf/conf.yaml"
    conf = tmp_path / "conf.yaml"
    conf.write_bytes(path.read_bytes())
    conf.chmod(0o640)
    packaged = yaml.safe_load(conf.read_bytes())["common"]["global_egress_policy"]
    assert packaged["deny_enabled"] is True
    initial = {(cidr, "deny") for cidr in packaged["deny_out"]}
    assert len(initial) == 14
    initial.update({("119.29.29.29:53:udp", "skip"), ("119.29.29.29:53:tcp", "skip")})
    # Initial map, delayed application, then delayed rollback.
    applied = {
        ("10.0.0.0/8", "deny"), ("10.0.0.1:443:tcp", "skip"),
        ("10.0.0.2:53:udp", "skip"), ("10.0.0.2:53:tcp", "skip"),
    }
    reads = iter([initial, initial, applied, applied, initial])
    monkeypatch.setattr(local_config, "_active_global_egress", lambda: next(reads))
    monkeypatch.setattr(local_config, "_active_dns_learn", lambda: True)
    monkeypatch.setattr(local_config.time, "sleep", lambda _: None)
    mgr = LocalGlobalEgressConfig(conf)
    original = mgr.snapshot()
    changes = {
        "global_egress_policy": {"deny_enabled": True, "deny_out": ["10.0.0.1/8", "10.0.0.0/8"]},
        "operator_allow_out": ["10.0.0.1/32:443:TCP"],
        "default_dns_servers": ["10.0.0.2"],
    }
    mgr.apply(**changes)
    expected = yaml.safe_load(original)
    expected["common"].update(changes)
    assert yaml.safe_load(conf.read_bytes()) == expected
    assert b"# Node-local allowlist" in conf.read_bytes()
    mgr.restore(original)
    assert next(reads, None) is None
    assert conf.read_bytes() == path.read_bytes()
    assert conf.stat().st_mode & 0o777 == 0o640


def test_patch_skips_blank_lines_inside_policy_but_not_siblings() -> None:
    original = (
        "common:\n"
        "  global_egress_policy:\n"
        "    deny_enabled: true\n\n"
        "    # Old rules\n"
        "    deny_out: [10.0.0.0/8]\n"
        "  operator_allow_out: []\n"
    )
    assert patch_common_yaml(original, "global_egress_policy", None) == (
        "common:\n  operator_allow_out: []\n"
    )


@pytest.mark.parametrize("policy", [
    {"deny_enabled": True},
    {"deny_enabled": True, "deny_out": None},
    {"deny_enabled": True, "deny_out": []},
    {"deny_enabled": False, "deny_out": ["10.0.0.0/8"]},
    {"deny_out": ["10.0.0.0/8"]},
])
def test_patch_preserves_policy_forms_and_operator_list(policy) -> None:
    key = "global_egress_policy"
    targets = ["10.0.0.1:443:tcp", "192.0.2.0/24"]
    updated = patch_common_yaml(_SAMPLE_CONF, "operator_allow_out", targets)
    updated = patch_common_yaml(updated, key, None)
    assert key not in yaml.safe_load(updated)["common"]
    assert local_config._expected_global_egress(yaml.safe_load(updated)["common"]) == set()
    updated = patch_common_yaml(updated, key, policy)
    common = yaml.safe_load(updated)["common"]
    assert common[key] == policy
    assert common["operator_allow_out"] == targets
    skips = {
        ("10.0.0.1:443:tcp", "skip"), ("192.0.2.0/24", "skip"),
        ("119.29.29.29:53:udp", "skip"), ("119.29.29.29:53:tcp", "skip"),
    }
    assert local_config._expected_global_egress(common) == (skips if policy.get("deny_enabled") else set())


def test_global_egress_normalizes_and_keeps_distinct_prefixes() -> None:
    common = {
        "global_egress_policy": {"deny_enabled": True, "deny_out": ["10.0.0.0/8", "10.1.2.3/32"]},
        "operator_allow_out": [
            "10.1.0.1/8", "10.1.2.3/24", "10.1.2.3/32", " 10.1.2.3/32:ICMP ",
            "10.1.2.3/32:443:TCP", "10.1.2.3:53:UDP", "",
        ],
        "default_dns_servers": [" 10.1.2.3 ", "10.1.2.3", "2001:db8::1", ""],
    }
    assert local_config._expected_global_egress(common) == {
        ("10.0.0.0/8", "deny"), ("10.1.2.0/24", "skip"), ("10.1.2.3/32", "deny"),
        ("10.1.2.3:icmp", "skip"), ("10.1.2.3:443:tcp", "skip"),
        ("10.1.2.3:53:udp", "skip"), ("10.1.2.3:53:tcp", "skip"),
    }


def test_patch_raises_without_common_section() -> None:
    with pytest.raises(ValueError, match="common:"):
        patch_common_yaml("host:\n  id: 1\n", "global_egress_policy", None)


def test_wait_rejects_stale_action_and_extra_skip(tmp_path, monkeypatch) -> None:
    def dump(cmd, **_kwargs):
        assert cmd == ["cubevsmapdump", "--map", "global_egress", "--compact"]
        return b'{"maps":{"global_egress":[{"target":"10.0.0.0/8","action":"skip"}]}}'

    monkeypatch.setattr(local_config.subprocess, "check_output", dump)
    mgr = LocalGlobalEgressConfig(tmp_path / "conf.yaml", reload_timeout=0)
    with pytest.raises(AssertionError, match="global_egress.*deny.*skip"):
        mgr.wait_for_policy({"global_egress_policy": {"deny_enabled": True, "deny_out": ["10.0.0.0/8"]}})
    with pytest.raises(AssertionError, match="global_egress.*10.0.0.0/8.*skip"):
        mgr.wait_for_policy({})


def test_map_dump_errors_are_not_an_empty_map(monkeypatch) -> None:
    monkeypatch.setattr(local_config.subprocess, "check_output", lambda *_a, **_kw: (
        b'{"maps":{}, "errors":[{"map":"global_egress","error":"permission denied"}]}'
    ))
    with pytest.raises(RuntimeError, match="permission denied"):
        local_config._active_global_egress()
