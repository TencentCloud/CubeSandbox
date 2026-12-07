# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

from __future__ import annotations

import pytest

LIFECYCLE = "lifecycle"
# Data-plane liveness probe (Sandbox.is_running / isRunning).
IS_RUNNING = "is_running"
COMMANDS = "commands"
FILESYSTEM = "filesystem"
FILESYSTEM_EXTENDED = "filesystem_extended"
RUN_CODE = "run_code"
CODE_INTERPRETER = "code_interpreter"
PAUSE_RESUME = "pause_resume"
SET_TIMEOUT = "set_timeout"
ROLLBACK_CLONE = "rollback_clone"
# E2B added Sandbox.fork in 2.46.4; the suite's validated e2b range
# (2.21.0-2.37.1, see e2b-versions.txt) predates it, so fork stays
# CubeSandbox-only until the range catches up.
FORK = "fork"
NETWORK_ALLOW_DENY = "network_allow_deny"
# In-place egress policy replacement on a running sandbox, including
# re-evaluation of already-established connections.
NETWORK_DYNAMIC_UPDATE = "network_dynamic_update"
NETWORK_PUBLIC_ACCESS = "network_public_access"
NETWORK_MASK_REQUEST_HOST = "network_mask_request_host"
NETWORK_L7_CUSTOM_PORT = "network_l7_custom_port"
# CubeVS domain allow_out + DNS A learning (exact / leading "*.").
NETWORK_DNS_ALLOW = "network_dns_allow"
# Port- and protocol-scoped allow_out entries ("<host>:<port>:tcp|udp",
# "<host>:icmp"), a CubeSandbox extension the E2B SDK passes through.
NETWORK_PORT_SCOPED = "network_port_scoped"
# Built-in deny of sandbox-private / link-local CIDRs when public egress is on.
NETWORK_ALWAYS_DENIED = "network_always_denied"
# CubeEgress L7 rules: inject, first-match, deny, TLS MITM, SNI/host.
NETWORK_L7_EGRESS = "network_l7_egress"
# Sandbox access to a service bound on the node IP (direct and via CubeEgress).
NETWORK_NODE_LOCAL = "network_node_local"
# Template CubeNetworkConfig merged with per-create network options.
NETWORK_TEMPLATE_MERGE = "network_template_merge"
# Sandbox-to-sandbox data plane: CubeProxy Host routing between sandboxes and
# node host-port mapping (same-host hairpin included), with egress policy
# enforced on the hairpin path.
NETWORK_SANDBOX_TO_SANDBOX = "network_sandbox_to_sandbox"
PLATFORM_LIFECYCLE = "platform_lifecycle"
HOST_MOUNT = "host_mount"
VOLUME_PLUGIN = "volume_plugin"
# Attach a plugin volume to a sandbox that is already running, through the
# CubeSandbox SDK (POST /sandboxes/{id}/volumes). There is no E2B equivalent.
VOLUME_RUNTIME_ATTACH = "volume_runtime_attach"
AUTH_SIMPLE_KEY = "auth_simple_key"
# E2B-compatible `mcp` create option served by the in-sandbox mcp-gateway.
MCP_GATEWAY = "mcp_gateway"
# Node-local restart policy (Never / OnFailure / Always) and restartStatus.
RESTART_POLICY = "restart_policy"
# Filesystem-only snapshots (rootfs + metadata, no guest memory) and cold boot
# from them. `Sandbox.create_snapshot(mode=...)` is part of the SDK; `fork` has
# no mode argument yet and the negative cases must read the raw HTTP status, so
# those calls go through the API.
FILESYSTEM_ONLY_SNAPSHOT = "filesystem_only_snapshot"

COMMON_CAPABILITIES = frozenset(
    {LIFECYCLE, COMMANDS, FILESYSTEM, FILESYSTEM_EXTENDED, RUN_CODE}
)

E2B_CAPABILITIES = frozenset(
    {
        *COMMON_CAPABILITIES,
        CODE_INTERPRETER,
        PAUSE_RESUME,
        SET_TIMEOUT,
        IS_RUNNING,
        NETWORK_ALLOW_DENY,
        NETWORK_PUBLIC_ACCESS,
        NETWORK_MASK_REQUEST_HOST,
        NETWORK_PORT_SCOPED,
        MCP_GATEWAY,
    }
)

CUBESANDBOX_CAPABILITIES = frozenset(
    {
        *COMMON_CAPABILITIES,
        CODE_INTERPRETER,
        PAUSE_RESUME,
        SET_TIMEOUT,
        IS_RUNNING,
        ROLLBACK_CLONE,
        FORK,
        NETWORK_ALLOW_DENY,
        NETWORK_PUBLIC_ACCESS,
        NETWORK_MASK_REQUEST_HOST,
        NETWORK_DNS_ALLOW,
        NETWORK_PORT_SCOPED,
        NETWORK_ALWAYS_DENIED,
        NETWORK_L7_EGRESS,
        NETWORK_NODE_LOCAL,
        NETWORK_TEMPLATE_MERGE,
        NETWORK_SANDBOX_TO_SANDBOX,
        NETWORK_DYNAMIC_UPDATE,
        PLATFORM_LIFECYCLE,
        HOST_MOUNT,
        VOLUME_PLUGIN,
        VOLUME_RUNTIME_ATTACH,
        AUTH_SIMPLE_KEY,
        NETWORK_L7_CUSTOM_PORT,
        MCP_GATEWAY,
        RESTART_POLICY,
        FILESYSTEM_ONLY_SNAPSHOT,
    }
)

# Canonical backend -> capability-set map. Single source of truth for the
# sdk_sandbox fixture gate and helpers that drive create_adapter directly
# (framework.host_mount / cases/volume). Unknown backends resolve to empty.
BACKEND_CAPABILITIES = {
    "cubesandbox": CUBESANDBOX_CAPABILITIES,
    "e2b": E2B_CAPABILITIES,
}


def capabilities_for_backend(backend: str) -> frozenset[str]:
    """Return the capability set a backend supports (empty for unknown)."""
    return BACKEND_CAPABILITIES.get(backend, frozenset())


def require_capabilities(backend: str, *capabilities: str) -> None:
    """Skip when ``backend`` lacks any of ``capabilities``; tests that create
    the sandbox themselves must call this first."""
    missing = [
        capability
        for capability in capabilities
        if capability not in capabilities_for_backend(backend)
    ]
    if missing:
        pytest.skip(
            f"backend {backend!r} does not support capability "
            f"{', '.join(repr(capability) for capability in missing)}"
        )
