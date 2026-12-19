# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Port- and protocol-scoped allow_out entries under deny-all.

IP targets use L4 syntax (``"<ip>:<port>:tcp"``, ``"<ip>:<port>:udp"``,
``"<ip>:icmp"``) and open exactly that port/protocol directly via CubeVS NAT.
Domain targets use L7 scheme syntax (``"<domain>:<port>:http|https"``)
and steer that TCP port to CubeEgress for HTTP Host or TLS SNI enforcement.
"""

from __future__ import annotations

import os
import socket
from contextlib import contextmanager

import pytest
from adapters import create_adapter, create_adapter_with_capacity_retry
from framework.assertions import assert_command_ok
from framework.capabilities import NETWORK_DNS_ALLOW, NETWORK_PORT_SCOPED
from framework.cleanup import safe_kill
from framework.l7_egress import (
    BLOCKED_DOMAIN,
    DOMAIN_PORT,
    DOMAIN_SCHEME,
    L7_HTTP_TIMEOUT,
    assert_domain_blocked,
    http_json_command,
    is_mitm_ca_issuer,
    l7_command_timeout,
    tls_issuer_command,
)
from framework.network_probe import (
    ALTERNATE_TCP_TARGET_IP,
    assert_tcp_blocked,
    assert_tcp_reachable,
    node_ipv4,
    tcp_probe_command,
    udp_echo_server,
    udp_probe_command,
)

DOMAIN = os.environ.get("SDK_E2E_DNS_ALLOW_DOMAIN", "example.com")
# The issuer check always needs HTTPS, even when general domain probes use HTTP.
DOMAIN_HTTPS_PORT = DOMAIN_PORT if DOMAIN_SCHEME == "https" else 443
DOMAIN_OTHER_TCP_PORT = int(os.environ.get(
    "SDK_E2E_PORT_SCOPED_DOMAIN_OTHER_PORT", "443" if DOMAIN_HTTPS_PORT == 80 else "80"
))

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.network,
    pytest.mark.p1,
    pytest.mark.requires_capability(NETWORK_PORT_SCOPED),
]


@contextmanager
def _restricted(backend, config, *targets):
    sb = create_adapter_with_capacity_retry(
        backend,
        config,
        metadata={"test_suite": "sdk_compat", "test_backend": backend, "test_case": "port_scoped"},
        create_options={"network": {"allow_out": list(targets), "deny_out": ["0.0.0.0/0"]}},
    )
    try:
        yield sb
    finally:
        safe_kill(sb, config)


def _icmp_echo_probe_command(host: str, timeout: int) -> str:
    """Send one ICMP echo over a raw socket and report whether the reply came back.

    Uses Python instead of ``ping`` so the case needs nothing from the template
    image and nothing installed at run time (a deny-all sandbox could not reach a
    package mirror anyway). Raw sockets need root, which run_command defaults to.
    """
    return (
        "python3 - <<'PY'\n"
        "import os, socket, struct, time\n"
        f"host, timeout = {host!r}, {timeout!r}\n"
        "def csum(b):\n"
        "    if len(b) % 2:\n"
        "        b += b'\\0'\n"
        "    s = sum(struct.unpack('!%dH' % (len(b) // 2), b))\n"
        "    s = (s >> 16) + (s & 0xFFFF)\n"
        "    s += s >> 16\n"
        "    return ~s & 0xFFFF\n"
        "ident = os.getpid() & 0xFFFF\n"
        "payload = b'cube-icmp-probe!'\n"
        "hdr = struct.pack('!BBHHH', 8, 0, 0, ident, 1)\n"
        "pkt = struct.pack('!BBHHH', 8, 0, csum(hdr + payload), ident, 1) + payload\n"
        "try:\n"
        "    s = socket.socket(socket.AF_INET, socket.SOCK_RAW, socket.IPPROTO_ICMP)\n"
        "except Exception as exc:\n"
        "    print(f'SETUP:{type(exc).__name__}:{exc}')\n"
        "    raise SystemExit(0)\n"
        "s.settimeout(timeout)\n"
        "deadline = time.monotonic() + timeout\n"
        "try:\n"
        "    s.sendto(pkt, (host, 0))\n"
        "    while True:\n"
        "        s.settimeout(max(deadline - time.monotonic(), 0.01))\n"
        "        data, addr = s.recvfrom(2048)\n"
        "        ihl = (data[0] & 0x0F) * 4\n"
        "        typ, _, _, rid, _ = struct.unpack('!BBHHH', data[ihl:ihl + 8])\n"
        "        if addr[0] == host and typ == 0 and rid == ident:\n"
        "            print('OK')\n"
        "            break\n"
        "except socket.timeout:\n"
        "    print('timeout')\n"
        "finally:\n"
        "    s.close()\n"
        "PY"
    )


def _assert_icmp(result, host: str, *, reachable: bool) -> None:
    assert_command_ok(result)
    out = result.stdout.strip()
    assert not out.startswith("SETUP:"), f"cannot open a raw ICMP socket in the sandbox: {out!r}"
    if reachable:
        assert out == "OK", f"ICMP echo to {host} should be answered; stdout={result.stdout!r}"
    else:
        assert out == "timeout", f"ICMP echo to {host} should be blocked; stdout={result.stdout!r}"


def _run(sandbox, config, command: str):
    return sandbox.run_command(command, timeout=config.command_timeout)


def _resolve_command(host: str) -> str:
    return (
        "python3 - <<'PY'\n"
        "import socket\n"
        "try:\n"
        f"    infos = socket.getaddrinfo({host!r}, None, socket.AF_INET, socket.SOCK_STREAM)\n"
        "    print(infos[0][4][0])\n"
        "except Exception as exc:\n"
        "    print(f'ERROR:{type(exc).__name__}:{exc}')\n"
        "PY"
    )


def _tcp(sb, config, host, port):
    return _run(sb, config, tcp_probe_command(host, port, config.network_probe_timeout))


def _assert_udp(sb, config, host, port, *, reachable: bool):
    cmd = udp_probe_command(host, port, "egress", config.network_probe_timeout)
    result = _run(sb, config, cmd)
    assert_command_ok(result)
    expected = "egress" if reachable else "timeout"
    assert result.stdout.strip() == expected, (
        f"UDP {host}:{port} expected {expected!r}, got {result.stdout!r}"
    )


@pytest.fixture
def port_target(sdk_sandbox, sdk_e2e_config):
    """Use a known-live TCP/UDP pair independent of any resolver grants."""
    host = node_ipv4()
    with socket.create_server((host, 0)) as tcp:
        port = tcp.getsockname()[1]
        with udp_echo_server(host, port, "egress"):
            assert_tcp_reachable(_tcp(sdk_sandbox, sdk_e2e_config, host, port), host, port)
            _assert_udp(sdk_sandbox, sdk_e2e_config, host, port, reachable=True)
            yield host, port


def test_ip_tcp_port_entry_opens_only_that_port(
    port_target, sdk_sandbox, sdk_backend, sdk_e2e_config
):
    host, port = port_target
    config = sdk_e2e_config
    icmp = _icmp_echo_probe_command(host, config.network_probe_timeout)
    _assert_icmp(_run(sdk_sandbox, config, icmp), host, reachable=True)
    with socket.create_server((host, 0)) as other:
        other_port = other.getsockname()[1]
        assert_tcp_reachable(_tcp(sdk_sandbox, config, host, other_port), host, other_port)
        # The /32 form names the same single address as the bare IP.
        with _restricted(sdk_backend, config, f"{host}/32:{port}:tcp") as sb:
            assert_tcp_reachable(_tcp(sb, config, host, port), host, port)
            assert_tcp_blocked(_tcp(sb, config, host, other_port), host, other_port)
            _assert_icmp(_run(sb, config, icmp), host, reachable=False)
            _assert_udp(sb, config, host, port, reachable=False)


def test_ip_udp_port_entry_opens_udp_only(port_target, sdk_backend, sdk_e2e_config):
    host, port = port_target
    with _restricted(sdk_backend, sdk_e2e_config, f"{host}:{port}:udp") as sb:
        _assert_udp(sb, sdk_e2e_config, host, port, reachable=True)
        assert_tcp_blocked(_tcp(sb, sdk_e2e_config, host, port), host, port)


def test_ip_icmp_entry_opens_icmp_only(port_target, sdk_backend, sdk_e2e_config):
    host, port = port_target
    with _restricted(sdk_backend, sdk_e2e_config, f"{host}:icmp") as sb:
        icmp = _icmp_echo_probe_command(host, sdk_e2e_config.network_probe_timeout)
        _assert_icmp(_run(sb, sdk_e2e_config, icmp), host, reachable=True)
        assert_tcp_blocked(_tcp(sb, sdk_e2e_config, host, port), host, port)
        _assert_udp(sb, sdk_e2e_config, host, port, reachable=False)


def test_ip_entries_do_not_grant_another_host(
    port_target, sdk_sandbox, sdk_backend, sdk_e2e_config
):
    # Grant a different IP, then probe the known-live host, never a public server.
    host, port = port_target
    other = ALTERNATE_TCP_TARGET_IP
    assert other != host, "SDK_E2E_ALTERNATE_TCP_TARGET_IP must differ from SDK_E2E_NODE_IP"
    config = sdk_e2e_config
    icmp = _icmp_echo_probe_command(host, config.network_probe_timeout)
    _assert_icmp(_run(sdk_sandbox, config, icmp), host, reachable=True)
    with _restricted(sdk_backend, config, f"{other}:{port}:tcp", f"{other}:icmp") as sb:
        assert_tcp_blocked(_tcp(sb, config, host, port), host, port)
        _assert_icmp(_run(sb, config, icmp), host, reachable=False)


def _assert_https_reachable(sdk_sandbox, sdk_e2e_config, host: str, port: int) -> None:
    timeout = max(sdk_e2e_config.network_probe_timeout, L7_HTTP_TIMEOUT)
    url = f"https://{host}/" if port == 443 else f"https://{host}:{port}/"
    result = sdk_sandbox.run_command(
        http_json_command(url, timeout=timeout, attempts=3),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout, request_timeout=timeout),
    )
    assert_command_ok(result)
    first_line = result.stdout.splitlines()[0] if result.stdout else ""
    assert first_line.startswith("STATUS:"), (
        f"{url} should succeed; stdout={result.stdout[:300]!r} stderr={result.stderr[:200]!r}"
    )
    status = int(first_line.split(":", 1)[1])
    assert status != 403 and status < 500, (
        f"{url} returned unexpected status {status}; stdout={result.stdout[:300]!r}"
    )


@pytest.mark.requires_internet
@pytest.mark.requires_capability(NETWORK_DNS_ALLOW)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={"allow_out": [f"{DOMAIN}:{DOMAIN_HTTPS_PORT}:https"]},
)
def test_domain_https_port_entry_opens_only_that_port(sdk_sandbox, sdk_e2e_config):
    """``<domain>:<port>:https`` grants only that port and matching SNI."""
    timeout = sdk_e2e_config.network_probe_timeout

    _assert_https_reachable(sdk_sandbox, sdk_e2e_config, DOMAIN, DOMAIN_HTTPS_PORT)

    # Confirm the leaf cert is NOT issued by CubeEgress MITM CA (passthrough).
    issuer_res = sdk_sandbox.run_command(
        tls_issuer_command(DOMAIN, port=DOMAIN_HTTPS_PORT, timeout=L7_HTTP_TIMEOUT),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    assert_command_ok(issuer_res)
    line = issuer_res.stdout.strip()
    assert line.startswith("ISSUER:") and not line.startswith("ISSUER:ERROR:"), (
        f"expected peer leaf issuer from {DOMAIN}:{DOMAIN_HTTPS_PORT}; "
        f"stdout={issuer_res.stdout!r} stderr={issuer_res.stderr!r}"
    )
    issuer = line[len("ISSUER:") :]
    assert not is_mitm_ca_issuer(issuer), (
        f"HTTPS domain grants must pass through the upstream cert; got issuer={issuer!r}"
    )

    assert_domain_blocked(sdk_sandbox, sdk_e2e_config, BLOCKED_DOMAIN, DOMAIN_HTTPS_PORT)

    resolved = _run(sdk_sandbox, sdk_e2e_config, _resolve_command(DOMAIN))
    assert_command_ok(resolved)
    ip = resolved.stdout.strip()
    assert ip and not ip.startswith("ERROR:"), (
        f"{DOMAIN} should resolve; stdout={resolved.stdout!r}"
    )
    assert_tcp_blocked(
        _run(
            sdk_sandbox,
            sdk_e2e_config,
            tcp_probe_command(host=ip, port=DOMAIN_OTHER_TCP_PORT, timeout=timeout),
        ),
        ip,
        DOMAIN_OTHER_TCP_PORT,
    )


@pytest.mark.parametrize(
    "target",
    [
        "0.0.0.0",
        "0.0.0.0/32",
        "0.0.0.0:80:tcp",
        "0.0.0.0/32:53:udp",
        "0.0.0.0:icmp",
        "183.60.83.19:53",
        "183.60.83.19:tcp",
        "183.60.83.19:0:icmp",
        "183.60.83.0/24:53:udp",
        "183.60.83.19:99999:tcp",
        "183.60.83.19:443:https",
        "183.60.83.19:80:http",
        "example.com:443:tcp",
        "example.com:53:udp",
        "example.com:icmp",
    ],
)
def test_invalid_allow_out_entry_is_rejected_at_create(sdk_backend, sdk_e2e_config, target):
    if not sdk_e2e_config.cube_template_id:
        pytest.skip("a CubeSandbox template is required for SDK E2E create")

    adapter = None
    try:
        with pytest.raises(Exception) as exc_info:
            adapter = create_adapter(
                sdk_backend,
                sdk_e2e_config,
                metadata={
                    "test_suite": "sdk_compat",
                    "test_backend": sdk_backend,
                    "test_case": "invalid_allow_out_entry",
                },
                create_options={
                    "network": {"allow_out": [target], "deny_out": ["0.0.0.0/0"]},
                },
            )
        message = str(exc_info.value)
        assert "allow_out" in message or "invalid" in message.lower(), (
            f"create failure should mention the allow_out target; got={message!r}"
        )
    finally:
        if adapter is not None:
            safe_kill(adapter, sdk_e2e_config)
