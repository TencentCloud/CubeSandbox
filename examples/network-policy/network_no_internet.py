# Copyright (c) 2024 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""
network_no_internet.py — Deny outbound traffic by default at the sandbox layer.

Use case:
    Tasks that do not require external network access (code execution, data
    processing, etc.).

How it works:
    allow_internet_access=False sets a sandbox default, not complete isolation.
    Global grants (including platform DNS) still apply. Explicit custom DNS
    gets sandbox TCP/UDP 53 exceptions, subject to global policy.
"""

import os

from e2b_code_interpreter import Sandbox

from env_utils import load_local_dotenv

load_local_dotenv()

template_id = os.environ["CUBE_TEMPLATE_ID"]

with Sandbox.create(
    template=template_id,
    allow_internet_access=False,
) as sandbox:
    # A failed probe can also mean DNS or the upstream service is unavailable.
    result = sandbox.commands.run(
        "curl -s --max-time 3 https://example.com -o /dev/null -w '%{http_code}' || echo 'blocked'"
    )
    print("example.com HTTPS probe failed:", "blocked" in result.stdout or result.exit_code != 0)

    # Internal sandbox logic still works normally
    result = sandbox.commands.run("echo 'local execution ok'")
    print(result.stdout.strip())
