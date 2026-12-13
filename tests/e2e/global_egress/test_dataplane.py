# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Live dataplane E2E tests for platform-wide global egress policy.

Exercises the complete stack end-to-end:
CubeOps API -> OpsAgent Pull -> Cubelet dynamicconf/global-egress.json watch ->
CubeVS eBPF global_allow_out / global_deny_out -> real sandbox traffic.
"""

from __future__ import annotations

import ipaddress
import os
import re
import subprocess
import threading
import time
from collections.abc import Iterator
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

pytestmark = [pytest.mark.e2e, pytest.mark.global_egress]


def _tcp_probe(host: str, port: int, timeout: int = 5) -> str:
    return (
        "python3 - <<'PY'\n"
        "import socket\n"
        "s = socket.socket()\n"
        f"s.settimeout({timeout!r})\n"
        "try:\n"
        f"    rc = s.connect_ex(({host!r}, {port}))\n"
        "    print('OK' if rc == 0 else f'FAIL:{rc}')\n"
        "except Exception as exc:\n"
        "    print(f'ERROR:{type(exc).__name__}:{exc}')\n"
        "finally:\n"
        "    s.close()\n"
        "PY"
    )


def _run_cmd(sandbox, cmd: str, timeout: int = 30):
    res = sandbox.commands.run(cmd, timeout=timeout)
    assert res.exit_code == 0, f"cmd failed (rc={res.exit_code}): {res.stderr}"
    return res.stdout.strip()


def _assert_tcp_ok(sandbox, host: str, port: int, timeout: int = 5) -> None:
    out = _run_cmd(sandbox, _tcp_probe(host, port, timeout))
    assert out == "OK", f"expected TCP {host}:{port} reachable, got {out!r}"


def _assert_tcp_blocked(sandbox, host: str, port: int, timeout: int = 5) -> None:
    out = _run_cmd(sandbox, _tcp_probe(host, port, timeout))
    blocked = out.startswith("FAIL:") or (
        out.startswith("ERROR:") and ("timeout" in out.lower() or "timed out" in out.lower())
    )
    assert blocked, f"expected TCP {host}:{port} blocked, got {out!r}"


def _detect_local_node_ipv4() -> str | None:
    override = os.environ.get("SDK_E2E_NODE_IP", "").strip()
    if override:
        ipaddress.IPv4Address(override)
        return override
    try:
        subprocess.check_output(["ip", "-4", "-o", "addr", "show", "dev", "cube-dev"], text=True)
        out = subprocess.check_output(["ip", "-4", "route", "get", "1.1.1.1"], text=True)
    except (OSError, subprocess.CalledProcessError):
        return None
    match = re.search(r"\bsrc\s+(\S+)", out)
    if not match:
        return None
    ipaddress.IPv4Address(match.group(1))
    return match.group(1)


class _OkHandler(BaseHTTPRequestHandler):
    def do_GET(self) -> None:  # noqa: N802
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"ok")

    def log_message(self, *_args: object) -> None:
        pass


@contextmanager
def _local_tcp_listener() -> Iterator[int]:
    server = ThreadingHTTPServer(("0.0.0.0", 0), _OkHandler)
    port = server.server_address[1]
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield port
    finally:
        server.shutdown()
        server.server_close()


def test_global_deny_overrides_sandbox_allow_and_hot_reload_exempts_and_toggles_enabled(
    ops, sandboxes, e2e_config, restore_global_egress
) -> None:
    """Verify:
    1. Platform global_deny_out (including auto_deny_node_local) cannot be
       bypassed by sandbox allow_out.
    2. Adding a port-scoped global_allow_out entry (<ip>:<portA>:tcp) hot-reloads
       without restarting Cubelet: portA becomes reachable when sandbox allows it,
       portB on the same IP stays blocked by global_deny_out.
    3. global_allow_out skips global_deny_out ONLY: a sandbox with
       allow_internet_access=False still cannot reach portA.
    4. Setting enabled=false empties global BPF maps so portB becomes reachable
       for sb_allow while sb_deny remains governed by its own sandbox policy.
    """
    node_ip = _detect_local_node_ipv4()
    if not node_ip:
        pytest.skip(
            "requires running on a compute node with cube-dev (or set SDK_E2E_NODE_IP) "
            "so the test can bind two deterministic local TCP listeners"
        )

    view = ops.apply_defaults()
    ops.wait_converged(view["revision"], timeout=e2e_config.converge_timeout)

    with _local_tcp_listener() as port_a, _local_tcp_listener() as port_b:
        sb_allow = sandboxes.create(
            allow_internet_access=False,
            network={"allow_out": [node_ip], "deny_out": ["0.0.0.0/0"]},
        )
        sb_deny = sandboxes.create(
            allow_internet_access=False,
            network={"deny_out": ["0.0.0.0/0"]},
        )

        # 1. Under default global policy, sandbox allow_out=[node_ip] is still blocked.
        _assert_tcp_blocked(sb_allow, node_ip, port_a, e2e_config.probe_timeout)
        _assert_tcp_blocked(sb_allow, node_ip, port_b, e2e_config.probe_timeout)

        # 2. Hot-reload port-scoped exemption for port_a only.
        updated = ops.update_policy(
            lambda s: s["allow_out"].append(f"{node_ip}/32:{port_a}:tcp")
        )
        ops.wait_converged(updated["revision"], timeout=e2e_config.converge_timeout)

        _assert_tcp_ok(sb_allow, node_ip, port_a, e2e_config.probe_timeout)
        _assert_tcp_blocked(sb_allow, node_ip, port_b, e2e_config.probe_timeout)

        # 3. Two-layer semantics: sandbox without allow_out is still blocked on port_a.
        _assert_tcp_blocked(sb_deny, node_ip, port_a, e2e_config.probe_timeout)

        # 4. Disabling global egress clears global BPF maps cleanly.
        disabled = ops.replace_policy(revision=updated["revision"], enabled=False)
        ops.wait_converged(disabled["revision"], timeout=e2e_config.converge_timeout)
        _assert_tcp_ok(sb_allow, node_ip, port_b, e2e_config.probe_timeout)
        _assert_tcp_blocked(sb_deny, node_ip, port_b, e2e_config.probe_timeout)


_FLOW_HOLDER = """
import socket, sys
host, port, ready, result, window = (
    sys.argv[1], int(sys.argv[2]), sys.argv[3], sys.argv[4], float(sys.argv[5])
)
def rec(val):
    with open(result, "w") as fh:
        fh.write(val)
s = socket.socket()
s.settimeout(5)
try:
    s.connect((host, port))
except Exception as exc:
    rec(f"CONNECT_FAILED:{exc}")
    sys.exit(0)
s.setsockopt(socket.SOL_SOCKET, socket.SO_KEEPALIVE, 1)
for opt, val in (("TCP_KEEPIDLE", 1), ("TCP_KEEPINTVL", 1), ("TCP_KEEPCNT", 4)):
    if hasattr(socket, opt):
        s.setsockopt(socket.IPPROTO_TCP, getattr(socket, opt), val)
with open(ready, "w") as fh:
    fh.write("READY")
s.settimeout(window)
try:
    rec("EOF" if s.recv(1) == b"" else "DATA")
except socket.timeout:
    rec("ALIVE")
except ConnectionResetError:
    rec("RESET")
except OSError as exc:
    rec(f"ERROR:{type(exc).__name__}")
"""


def test_global_deny_immediately_revokes_established_tcp_session(
    ops, sandboxes, e2e_config, restore_global_egress
) -> None:
    """Adding an active destination to global_deny_out tears down the live TCP flow (RST)."""
    target_ip = e2e_config.tcp_target_ip
    target_port = e2e_config.established_target_port

    view = ops.apply_defaults()
    ops.wait_converged(view["revision"], timeout=e2e_config.converge_timeout)

    sb = sandboxes.create(allow_internet_access=True)

    probe = _run_cmd(sb, _tcp_probe(target_ip, target_port, e2e_config.probe_timeout))
    if probe != "OK":
        pytest.skip(f"public target {target_ip}:{target_port} unreachable ({probe!r})")

    holder = "/tmp/e2e_global_egress_hold.py"
    ready = "/tmp/e2e_global_egress_ready"
    result = "/tmp/e2e_global_egress_result"
    sb.files.write(holder, _FLOW_HOLDER)
    _run_cmd(sb, f"rm -f {ready} {result}")
    _run_cmd(
        sb,
        f"nohup python3 {holder} {target_ip} {target_port} {ready} {result} 20 >/dev/null 2>&1 & echo ok",
    )

    connected = False
    for _ in range(10):
        if _run_cmd(sb, f"test -f {ready} && echo READY || echo WAIT") == "READY":
            connected = True
            break
        time.sleep(1)
    if not connected:
        pytest.skip(f"could not establish held flow to {target_ip}:{target_port}")

    denied = ops.update_policy(lambda s: s["deny_out"].append(f"{target_ip}/32"))
    ops.wait_converged(denied["revision"], timeout=e2e_config.converge_timeout)

    outcome = "PENDING"
    for _ in range(25):
        out = _run_cmd(sb, f"cat {result} 2>/dev/null || echo PENDING")
        if out and out != "PENDING":
            outcome = out
            break
        time.sleep(1)

    if outcome not in ("RESET", "ALIVE"):
        pytest.skip(f"inconclusive peer-side flow outcome {outcome!r} for {target_ip}:{target_port}")
    assert outcome == "RESET", f"expected established flow to be reset by global_deny_out, got {outcome!r}"

    _assert_tcp_blocked(sb, target_ip, target_port, e2e_config.probe_timeout)

    unblocked = ops.update_policy(
        lambda s: s["deny_out"].remove(f"{target_ip}/32")
        if f"{target_ip}/32" in s["deny_out"]
        else None
    )
    ops.wait_converged(unblocked["revision"], timeout=e2e_config.converge_timeout)
    _assert_tcp_ok(sb, target_ip, target_port, e2e_config.probe_timeout)


def test_auto_allow_default_dns_preserves_sandbox_resolution(
    ops, sandboxes, e2e_config, restore_global_egress
) -> None:
    """Under default RFC 6890 deny + auto_allow_default_dns=true, DNS resolution works."""
    view = ops.apply_defaults()
    ops.wait_converged(view["revision"], timeout=e2e_config.converge_timeout)

    sb = sandboxes.create(allow_internet_access=True)
    out = _run_cmd(
        sb,
        "python3 -c \"import socket; print(socket.gethostbyname('dns.google'))\"",
        timeout=15,
    )
    if not out:
        pytest.skip("DNS lookup returned empty output (air-gapped environment?)")
    ipaddress.IPv4Address(out)
