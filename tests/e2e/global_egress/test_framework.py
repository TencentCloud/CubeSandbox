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
    # Initial map, delayed application, then delayed rollback.
    applied = {"10.0.0.0/8"}
    reads = iter([set(), set(), applied, applied, set()])
    monkeypatch.setattr(local_config, "_active_deny", lambda: next(reads))
    monkeypatch.setattr(local_config, "_active_dns_learn", lambda: True)
    monkeypatch.setattr(local_config.time, "sleep", lambda _: None)
    mgr = LocalGlobalEgressConfig(conf)
    original = mgr.snapshot()
    policy = {"deny_enabled": True, "deny_out": ["10.0.0.1/8", "10.0.0.0/8"]}
    mgr.apply(policy)
    expected = yaml.safe_load(original)
    expected["common"]["global_egress_policy"] = policy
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
])
def test_patch_preserves_policy_forms_and_operator_list(policy) -> None:
    key = "global_egress_policy"
    targets = ["10.0.0.1:443:tcp", "192.0.2.0/24"]
    updated = patch_common_yaml(_SAMPLE_CONF, "operator_allow_out", targets)
    updated = patch_common_yaml(updated, key, None)
    assert key not in yaml.safe_load(updated)["common"]
    updated = patch_common_yaml(updated, key, policy)
    common = yaml.safe_load(updated)["common"]
    assert common[key] == policy
    assert common["operator_allow_out"] == targets
    assert local_config._expected_deny(common[key]) == set()


def test_patch_raises_without_common_section() -> None:
    with pytest.raises(ValueError, match="common:"):
        patch_common_yaml("host:\n  id: 1\n", "global_egress_policy", None)


def test_wait_reports_map_mismatch(tmp_path, monkeypatch) -> None:
    monkeypatch.setattr(local_config, "_active_deny", lambda: {"10.0.0.0/8"})
    mgr = LocalGlobalEgressConfig(tmp_path / "conf.yaml", reload_timeout=0)
    with pytest.raises(AssertionError, match="global_deny_out.*10.0.0.0/8"):
        mgr.wait_for_policy(None)


def test_patch_dns_learn_switch(tmp_path) -> None:
    updated = patch_common_yaml(_SAMPLE_CONF, "dns_learn_server_ip_check_enabled", True)
    assert yaml.safe_load(updated)["common"]["dns_learn_server_ip_check_enabled"] is True
    updated = patch_common_yaml(updated, "dns_learn_server_ip_check_enabled", False)
    assert yaml.safe_load(updated)["common"]["dns_learn_server_ip_check_enabled"] is False
    assert local_config._expected_dns_learn({}) is False
    assert local_config._expected_dns_learn({"dns_learn_server_ip_check_enabled": True}) is True


def test_wait_reports_dns_learn_mismatch(tmp_path, monkeypatch) -> None:
    monkeypatch.setattr(local_config, "_active_dns_learn", lambda: False)
    mgr = LocalGlobalEgressConfig(tmp_path / "conf.yaml", reload_timeout=0)
    with pytest.raises(AssertionError, match="dns_learn_ipchk: expected True, got False"):
        mgr.wait_for_dns_learn(True)


def test_map_dump_errors_are_not_an_empty_map(monkeypatch) -> None:
    monkeypatch.setattr(local_config.subprocess, "check_output", lambda *_a, **_kw: (
        b'{"maps":{}, "errors":[{"map":"global_deny_out","error":"permission denied"}]}'
    ))
    with pytest.raises(RuntimeError, match="permission denied"):
        local_config._active_deny()


def test_dns_learn_dump_errors_are_not_false(monkeypatch) -> None:
    monkeypatch.setattr(local_config.subprocess, "check_output", lambda *_a, **_kw: (
        b'{"maps":{}, "errors":[{"map":"dns_learn_ipchk","error":"permission denied"}]}'
    ))
    with pytest.raises(RuntimeError, match="permission denied"):
        local_config._active_dns_learn()
