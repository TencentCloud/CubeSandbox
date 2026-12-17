# Copyright (c) 2024 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""
network_allowlist.py — Allow specific CIDRs under a sandbox default-deny policy.

Use case:
    The sandbox needs to reach specific internal services (databases, object
    storage, internal APIs) without enabling general internet access.

How it works:
    Global allows and enabled global denies take precedence over network.allow_out
    and the sandbox default. Both default and custom IPv4 resolvers get
    sandbox TCP/UDP 53 exceptions, subject to global policy.
"""

import os

from e2b_code_interpreter import Sandbox

from env_utils import load_local_dotenv

load_local_dotenv()

template_id = os.environ["CUBE_TEMPLATE_ID"]

# A /32 grants all ports on this host, not just DNS on port 53.
ALLOWED_CIDRS = [
    "10.0.0.53/32",  # internal DNS server
    "10.0.1.0/24",   # internal object-storage subnet
]

with Sandbox.create(
    template=template_id,
    allow_internet_access=False,
    network={
        "allow_out": ALLOWED_CIDRS,
    },
) as sandbox:
    # This probes HTTP on the listed host, not its DNS service.
    result = sandbox.commands.run(
        "curl -s --max-time 3 http://10.0.0.53 -o /dev/null -w '%{http_code}' || echo 'unreachable'"
    )
    print("HTTP probe to 10.0.0.53:", result.stdout.strip())

    # Expect failure unless another grant covers this HTTPS destination.
    result = sandbox.commands.run(
        "curl -s --max-time 3 https://8.8.8.8 -o /dev/null -w '%{http_code}' || echo 'blocked'"
    )
    print("HTTPS probe to 8.8.8.8:", result.stdout.strip())

    result = sandbox.commands.run("echo 'allowlist network ok'")
    print(result.stdout.strip())
