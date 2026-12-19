# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Live sandbox updates across more than eight steered ports."""

import pytest

pytestmark = [pytest.mark.e2e, pytest.mark.global_egress]


def _assert_steered(sb, ports: range) -> None:
    # A 403 proves every port was steered rather than dropped at L4. The IP
    # Host is unlisted under the domain policy and explicitly denied by rules.
    result = sb.commands.run(f"""python3 - <<'PY'
import http.client
for port in {ports!r}:
    conn = http.client.HTTPConnection("203.0.113.10", port, timeout=3)
    conn.request("GET", "/")
    print(port, conn.getresponse().status)
    conn.close()
PY""", timeout=35)
    assert result.exit_code == 0, result.stderr
    assert result.stdout.splitlines() == [f"{port} 403" for port in ports]


def test_domain_and_l7_update_steer_nine_ports(sandboxes) -> None:
    from cubesandbox import Action, Match, Rule

    ports = range(8001, 8010)
    targets = [f"api.example.com:{port}:http" for port in ports]
    sb = sandboxes.create(allow_internet_access=False, network={"allow_out": targets[:8]})
    sb.update_network({"allow_internet_access": False, "allow_out": targets})
    _assert_steered(sb, ports)

    ports = range(9001, 9010)
    rules = [
        Rule(
            name=f"http-{port}",
            match=Match(host=f"203.0.113.10:{port}", port=port, scheme="http"),
            action=Action(allow=False),
        )
        for port in ports
    ]
    sb.update_network({"allow_internet_access": False, "rules": rules})
    _assert_steered(sb, ports)
