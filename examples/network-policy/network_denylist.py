# Copyright (c) 2024 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""
network_denylist.py — Deny specific CIDRs under a sandbox default-allow policy.

Use case:
    The sandbox needs general internet access but should not reach cloud
    metadata endpoints or internal management subnets.

How it works:
    Global allows and enabled global denies take precedence over sandbox policy.
    Sandbox grants, including TCP/UDP 53 for effective IPv4 resolvers, also take
    precedence over network.deny_out.
"""

import os

from e2b_code_interpreter import Sandbox

from env_utils import load_local_dotenv

load_local_dotenv()

template_id = os.environ["CUBE_TEMPLATE_ID"]

# Block cloud provider metadata endpoints and internal management subnets
DENIED_CIDRS = [
    "169.254.0.0/16",       # link-local — AWS/GCP/Tencent Cloud metadata range
    "100.100.100.200/32",   # Alibaba Cloud metadata endpoint
    "10.0.0.0/8",           # internal management subnet
]

with Sandbox.create(
    template=template_id,
    allow_internet_access=True,
    network={
        "deny_out": DENIED_CIDRS,
    },
) as sandbox:
    # Expect success if DNS works and global policy permits this destination.
    result = sandbox.commands.run(
        "curl -s --max-time 5 https://example.com -o /dev/null -w '%{http_code}'"
    )
    print("public internet:", result.stdout.strip())

    # Expect failure unless a higher-priority grant covers the endpoint.
    result = sandbox.commands.run(
        "curl -s --max-time 3 http://169.254.169.254/latest/meta-data/ || echo 'blocked'"
    )
    print("metadata endpoint probe failed:", "blocked" in result.stdout or result.exit_code != 0)

    result = sandbox.commands.run("echo 'denylist network ok'")
    print(result.stdout.strip())
