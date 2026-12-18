# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Live sandbox port limits for DNS-learned and L7 rules."""

import pytest

pytestmark = [pytest.mark.e2e, pytest.mark.global_egress]


def test_domain_allows_eight_port_rules_not_nine(sandboxes) -> None:
    from cubesandbox import ApiError

    targets = [f"api.example.com:{port}:tcp" for port in range(8001, 8010)]
    sb = sandboxes.create(allow_internet_access=False, network={"allow_out": targets[:8]})
    reason = r"allow_out host api\.example\.com has more than 8 port rules"
    with pytest.raises(ApiError, match=reason):
        sb.update_network({"allow_internet_access": False, "allow_out": targets})


def test_l7_ip_host_allows_eight_port_tuples_not_nine(sandboxes) -> None:
    from cubesandbox import Action, ApiError, Match, Rule

    rules = [
        Rule(
            name=f"http-{port}",
            match=Match(host="203.0.113.10", port=port, scheme="http"),
            action=Action(allow=True),
        )
        for port in range(8001, 8010)
    ]
    sb = sandboxes.create(allow_internet_access=False, network={"rules": rules[:8]})
    # CubeEgress says "L7 port tuples"; CubeVS says "port tuples".
    with pytest.raises(ApiError, match=r"exceeds 8 (?:L7 )?port tuples for"):
        sb.update_network({"allow_internet_access": False, "rules": rules})
