# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Validation e2e cases for custom-port CubeEgress rules.

These complement ``test_l7_custom_port_e2e.py`` (which covers the happy
paths: custom HTTP inject, custom HTTPS allow/deny). Here we assert:

* different schemes for one sandbox port conflict even across hosts;
* one host may use more than eight distinct ports.

(The client-side "port requires scheme" contract is covered
unconditionally by ``tests/test_policy.py``;
both cases below drive a real ``Sandbox.create`` and therefore require a
live cluster.)

Required opt-in (same as the happy-path e2e):

- ``CUBE_E2E=1`` or pytest ``--run-e2e``
- ``CUBE_TEMPLATE_ID`` or pytest ``--cube-template-id``
"""

from __future__ import annotations

import pytest

from cubesandbox import Action, Config, Match, Rule, Sandbox
from cubesandbox._exceptions import ApiError

pytestmark = pytest.mark.e2e


@pytest.mark.parametrize("https_host", ["api.example.com", "other.example.com"])
def test_l7_custom_scheme_conflict_rejected(
    l7_e2e_env: tuple[str, Config],
    https_host: str,
) -> None:
    # One sandbox port can only steer to one scheme, regardless of host.
    template_id, config = l7_e2e_env
    rules = [
        Rule(
            name="custom-8080-http",
            match=Match(host="api.example.com", port=8080, scheme="http"),
            action=Action(allow=True),
        ),
        Rule(
            name="custom-8080-https",
            match=Match(host=https_host, port=8080, scheme="https"),
            action=Action(allow=True),
        ),
    ]
    # Assert the *policy* rejection specifically (ApiError mentioning the
    # conflict), not just any failure — a connection error or unrelated 500
    # must not satisfy this.
    with pytest.raises(ApiError, match="conflict"):
        with Sandbox.create(
            template=template_id,
            timeout=120,
            allow_internet_access=False,
            network={"rules": rules},
            config=config,
        ):
            pass


def test_l7_nine_custom_ports_accepted(
    l7_e2e_env: tuple[str, Config],
) -> None:
    template_id, config = l7_e2e_env
    rules = [
        Rule(
            name=f"custom-{i}",
            match=Match(host="api.example.com", port=8000 + i, scheme="http"),
            action=Action(allow=True),
        )
        for i in range(9)
    ]
    with Sandbox.create(
        template=template_id,
        timeout=120,
        allow_internet_access=False,
        network={"rules": rules},
        config=config,
    ) as sb:
        assert sb.sandbox_id
