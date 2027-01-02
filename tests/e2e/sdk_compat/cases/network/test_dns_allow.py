# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Domain allow_out + DNS A learning (exact and leading ``*.`` wildcard)."""

from __future__ import annotations

import os
import uuid

import pytest

from framework.assertions import assert_command_ok
from framework.capabilities import (
    NETWORK_ALLOW_DENY,
    NETWORK_DNS_ALLOW,
    NETWORK_L7_EGRESS,
)
from framework.l7_egress import L7_HTTP_TIMEOUT, l7_command_timeout

ALLOWED_DOMAIN = os.environ.get("SDK_E2E_DNS_ALLOW_DOMAIN", "example.com")
ALLOWED_WILDCARD = os.environ.get("SDK_E2E_DNS_ALLOW_WILDCARD", "*.example.com")
WILDCARD_SUBDOMAIN = os.environ.get(
    "SDK_E2E_DNS_ALLOW_WILDCARD_SUBDOMAIN",
    "www.example.com",
)
BLOCKED_DOMAIN = os.environ.get("SDK_E2E_DNS_ALLOW_BLOCKED_DOMAIN", "one.one.one.one")
DOMAIN_TCP_PORT = int(os.environ.get("SDK_E2E_DNS_ALLOW_TCP_PORT", "443"))
IPV6_PROBE_TARGET = os.environ.get(
    "SDK_E2E_IPV6_PROBE_TARGET",
    "2606:4700:4700::1111",
)
L7_QUIC_HOST = os.environ.get("SDK_E2E_L7_QUIC_HOST", "cloudflare.com")

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.network,
    pytest.mark.p1,
    pytest.mark.requires_internet,
    pytest.mark.requires_capability(NETWORK_DNS_ALLOW),
]


def _resolve_and_probe_command(host: str, port: int, timeout: int, attempts: int = 3) -> str:
    """Resolve *host* (retrying transient DNS failures), print addrs, then
    TCP-probe the first IPv4 address.

    Only the resolution step is retried (temporary resolver failure / rate
    limit); the TCP probe verdict (OK / FAIL) is a policy outcome and is never
    retried, so a blocked domain still reports PROBE:FAIL immediately.
    """
    return (
        "python3 - <<'PY'\n"
        "import socket, time\n"
        f"host = {host!r}\n"
        f"port = {port!r}\n"
        f"timeout = {timeout!r}\n"
        f"attempts = {attempts!r}\n"
        "infos = None\n"
        "last = None\n"
        "for attempt in range(attempts):\n"
        "    try:\n"
        "        infos = socket.getaddrinfo(host, port, type=socket.SOCK_STREAM)\n"
        "        break\n"
        "    except Exception as exc:\n"
        "        last = exc\n"
        "        if attempt + 1 < attempts:\n"
        "            time.sleep(min(2 ** attempt, 5))\n"
        "if infos is None:\n"
        "    print(f'RESOLVE:ERROR:{type(last).__name__}:{last}')\n"
        "    raise SystemExit(0)\n"
        "addrs = []\n"
        "for family, _, _, _, sockaddr in infos:\n"
        "    if family not in (socket.AF_INET,):\n"
        "        continue\n"
        "    addrs.append(sockaddr[0])\n"
        "print('RESOLVED:' + ','.join(dict.fromkeys(addrs)))\n"
        "if not addrs:\n"
        "    print('PROBE:ERROR:no_ipv4')\n"
        "    raise SystemExit(0)\n"
        "target = addrs[0]\n"
        "s = socket.socket()\n"
        "try:\n"
        "    s.settimeout(timeout)\n"
        "    rc = s.connect_ex((target, port))\n"
        "    print('PROBE:OK' if rc == 0 else f'PROBE:FAIL:{rc}')\n"
        "except Exception as exc:\n"
        "    print(f'PROBE:ERROR:{type(exc).__name__}:{exc}')\n"
        "finally:\n"
        "    s.close()\n"
        "PY"
    )


def _assert_domain_reachable(result, host: str) -> None:
    assert_command_ok(result)
    lines = [line.strip() for line in result.stdout.splitlines() if line.strip()]
    resolve_err = next((line for line in lines if line.startswith("RESOLVE:ERROR:")), "")
    assert not resolve_err, (
        f"{host} DNS resolve failed inside sandbox (not a policy verdict); "
        f"stdout={result.stdout!r} stderr={result.stderr!r}"
    )
    resolved = next((line for line in lines if line.startswith("RESOLVED:")), "")
    probe = next((line for line in lines if line.startswith("PROBE:")), "")
    assert resolved.startswith("RESOLVED:") and resolved != "RESOLVED:", (
        f"{host} should resolve via DNS learning path; "
        f"stdout={result.stdout!r} stderr={result.stderr!r}"
    )
    assert probe == "PROBE:OK", (
        f"{host}:{DOMAIN_TCP_PORT} should be reachable after DNS A learning; "
        f"stdout={result.stdout!r} stderr={result.stderr!r}"
    )


def _assert_domain_blocked_after_resolve(result, host: str) -> None:
    """DNS must succeed so we can judge TCP deny; then connect to that IP fails.

    Domain allow-list mode still forwards DNS for unmatched QNAMEs; only the
    later TCP connect is denied. A resolve failure is an environment/DNS issue,
    not a TCP-policy verdict.
    """
    assert_command_ok(result)
    lines = [line.strip() for line in result.stdout.splitlines() if line.strip()]
    resolve_err = next((line for line in lines if line.startswith("RESOLVE:ERROR:")), "")
    assert not resolve_err, (
        f"{host} DNS resolve failed inside sandbox (cannot judge TCP policy); "
        f"stdout={result.stdout!r} stderr={result.stderr!r}"
    )
    probe = next((line for line in lines if line.startswith("PROBE:")), "")
    blocked = probe.startswith("PROBE:FAIL:") or (
        probe.startswith("PROBE:ERROR:")
        and ("Timeout" in probe or "timed out" in probe.lower())
    )
    assert blocked, (
        f"{host}:{DOMAIN_TCP_PORT} should be blocked (no learned allow); "
        f"stdout={result.stdout!r} stderr={result.stderr!r}"
    )


@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={
        "allow_out": [ALLOWED_DOMAIN],
        "deny_out": ["0.0.0.0/0"],
    },
)
def test_domain_allow_out_learns_dns_and_blocks_others(sdk_sandbox, sdk_e2e_config):
    """Exact domain allow_out + DNS learning; other destinations blocked."""
    allowed = sdk_sandbox.run_command(
        _resolve_and_probe_command(
            ALLOWED_DOMAIN,
            DOMAIN_TCP_PORT,
            sdk_e2e_config.network_probe_timeout,
        ),
        timeout=sdk_e2e_config.command_timeout,
    )
    _assert_domain_reachable(allowed, ALLOWED_DOMAIN)

    blocked = sdk_sandbox.run_command(
        _resolve_and_probe_command(
            BLOCKED_DOMAIN,
            DOMAIN_TCP_PORT,
            sdk_e2e_config.network_probe_timeout,
        ),
        timeout=sdk_e2e_config.command_timeout,
    )
    _assert_domain_blocked_after_resolve(blocked, BLOCKED_DOMAIN)


@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={
        "allow_out": [ALLOWED_WILDCARD],
        "deny_out": ["0.0.0.0/0"],
    },
)
def test_wildcard_domain_allow_matches_subdomain_not_apex(sdk_sandbox, sdk_e2e_config):
    """``*.example.com`` matches subdomain; apex does not (probe apex first).

    Apex is probed before the subdomain so a shared A-record cannot be learned
    via the subdomain and then make a later apex TCP probe succeed by IP.
    """
    # Apex resolve + TCP to the learned-or-resolved IP must fail: ``*.`` does
    # not match the apex QNAME, so no allow entry is installed for that IP.
    apex = sdk_sandbox.run_command(
        _resolve_and_probe_command(
            ALLOWED_DOMAIN,
            DOMAIN_TCP_PORT,
            sdk_e2e_config.network_probe_timeout,
        ),
        timeout=sdk_e2e_config.command_timeout,
    )
    _assert_domain_blocked_after_resolve(apex, ALLOWED_DOMAIN)

    subdomain = sdk_sandbox.run_command(
        _resolve_and_probe_command(
            WILDCARD_SUBDOMAIN,
            DOMAIN_TCP_PORT,
            sdk_e2e_config.network_probe_timeout,
        ),
        timeout=sdk_e2e_config.command_timeout,
    )
    _assert_domain_reachable(subdomain, WILDCARD_SUBDOMAIN)

    other = sdk_sandbox.run_command(
        _resolve_and_probe_command(
            BLOCKED_DOMAIN,
            DOMAIN_TCP_PORT,
            sdk_e2e_config.network_probe_timeout,
        ),
        timeout=sdk_e2e_config.command_timeout,
    )
    _assert_domain_blocked_after_resolve(other, BLOCKED_DOMAIN)


def _nxdomain_probe_command(host: str, port: int) -> str:
    """Resolve a non-existent host and report gaierror details + elapsed time."""
    return (
        "python3 - <<'PY'\n"
        "import socket, time\n"
        f"host = {host!r}\n"
        f"port = {port!r}\n"
        "start = time.monotonic()\n"
        "try:\n"
        "    infos = socket.getaddrinfo(host, port, socket.AF_INET, socket.SOCK_STREAM)\n"
        "    elapsed = time.monotonic() - start\n"
        "    print(f'UNEXPECTED_OK:{elapsed:.3f}:{infos!r}')\n"
        "except socket.gaierror as exc:\n"
        "    elapsed = time.monotonic() - start\n"
        "    print(f'GAIERROR:{exc.errno}:{elapsed:.3f}:{exc}')\n"
        "except Exception as exc:\n"
        "    elapsed = time.monotonic() - start\n"
        "    print(f'OTHER_ERROR:{type(exc).__name__}:{elapsed:.3f}:{exc}')\n"
        "PY"
    )


def _ipv6_egress_probe_command(target: str, tcp_port: int, udp_port: int, timeout: int) -> str:
    """Attempt IPv6 TCP connect and IPv6 UDP DNS query under IPv4 deny-all."""
    return (
        "python3 - <<'PY'\n"
        "import socket\n"
        f"target = {target!r}\n"
        f"tcp_port = {tcp_port!r}\n"
        f"udp_port = {udp_port!r}\n"
        f"timeout = {timeout!r}\n"
        "try:\n"
        "    s = socket.socket(socket.AF_INET6, socket.SOCK_STREAM)\n"
        "except OSError as exc:\n"
        "    print(f'TCP:BLOCKED:SOCKET:{exc.errno}:{exc}')\n"
        "else:\n"
        "    try:\n"
        "        s.settimeout(timeout)\n"
        "        rc = s.connect_ex((target, tcp_port))\n"
        "        print('TCP:OK' if rc == 0 else f'TCP:BLOCKED:FAIL:{rc}')\n"
        "    except socket.timeout:\n"
        "        print('TCP:BLOCKED:TIMEOUT')\n"
        "    except OSError as exc:\n"
        "        print(f'TCP:BLOCKED:OSERROR:{exc.errno}:{exc}')\n"
        "    finally:\n"
        "        s.close()\n"
        "# Minimal DNS query for example.com A (ID=0x1234, RD=1)\n"
        "dns_query = (\n"
        "    b'\\x12\\x34\\x01\\x00\\x00\\x01\\x00\\x00\\x00\\x00\\x00\\x00'\n"
        "    b'\\x07example\\x03com\\x00\\x00\\x01\\x00\\x01'\n"
        ")\n"
        "try:\n"
        "    u = socket.socket(socket.AF_INET6, socket.SOCK_DGRAM)\n"
        "except OSError as exc:\n"
        "    print(f'UDP:BLOCKED:SOCKET:{exc.errno}:{exc}')\n"
        "else:\n"
        "    try:\n"
        "        u.settimeout(timeout)\n"
        "        u.sendto(dns_query, (target, udp_port))\n"
        "        data, _ = u.recvfrom(2048)\n"
        "        print(f'UDP:OK:{len(data)}')\n"
        "    except socket.timeout:\n"
        "        print('UDP:BLOCKED:TIMEOUT')\n"
        "    except OSError as exc:\n"
        "        print(f'UDP:BLOCKED:OSERROR:{exc.errno}:{exc}')\n"
        "    finally:\n"
        "        u.close()\n"
        "PY"
    )


def _https_and_quic_udp_probe_command(
    host: str,
    *,
    http_timeout: int,
    udp_timeout: int,
) -> str:
    """Learn *host* via HTTPS TCP/443, then probe QUIC UDP/443 and re-check TCP/443."""
    return (
        "python3 - <<'PY'\n"
        "import os, socket, ssl, time\n"
        f"host = {host!r}\n"
        f"http_timeout = {http_timeout!r}\n"
        f"udp_timeout = {udp_timeout!r}\n"
        "def resolve_ipv4():\n"
        "    last = None\n"
        "    for attempt in range(3):\n"
        "        try:\n"
        "            infos = socket.getaddrinfo(host, 443, socket.AF_INET, socket.SOCK_STREAM)\n"
        "            return infos[0][4][0]\n"
        "        except Exception as exc:\n"
        "            last = exc\n"
        "            if attempt + 1 < 3:\n"
        "                time.sleep(min(2 ** attempt, 5))\n"
        "    raise RuntimeError(f'resolve failed: {type(last).__name__}:{last}')\n"
        "def https_head_or_get(ip):\n"
        "    ctx = ssl._create_unverified_context()\n"
        "    last = None\n"
        "    for attempt in range(3):\n"
        "        try:\n"
        "            with socket.create_connection((ip, 443), timeout=http_timeout) as sock:\n"
        "                with ctx.wrap_socket(sock, server_hostname=host) as ssock:\n"
        "                    req = (\n"
        "                        'GET / HTTP/1.1\\r\\n'\n"
        "                        f'Host: {host}\\r\\n'\n"
        "                        'Connection: close\\r\\n\\r\\n'\n"
        "                    )\n"
        "                    ssock.sendall(req.encode())\n"
        "                    head = b''\n"
        "                    while b'\\r\\n\\r\\n' not in head:\n"
        "                        chunk = ssock.recv(4096)\n"
        "                        if not chunk:\n"
        "                            break\n"
        "                        head += chunk\n"
        "            first = head.split(b'\\r\\n', 1)[0].decode('utf-8', errors='replace')\n"
        "            parts = first.split()\n"
        "            if len(parts) >= 2 and parts[1].isdigit():\n"
        "                status = int(parts[1])\n"
        "                if status in (502, 504) and attempt + 1 < 3:\n"
        "                    time.sleep(min(2 ** attempt, 5))\n"
        "                    continue\n"
        "                return status\n"
        "            raise RuntimeError(f'unexpected status line: {first!r}')\n"
        "        except Exception as exc:\n"
        "            last = exc\n"
        "            if attempt + 1 < 3:\n"
        "                time.sleep(min(2 ** attempt, 5))\n"
        "    raise RuntimeError(f'https failed: {type(last).__name__}:{last}')\n"
        "try:\n"
        "    ip = resolve_ipv4()\n"
        "    print('RESOLVED:' + ip)\n"
        "    first_status = https_head_or_get(ip)\n"
        "    print(f'HTTPS_BEFORE:{first_status}')\n"
        "except Exception as exc:\n"
        "    print(f'ERROR:{exc}')\n"
        "    raise SystemExit(0)\n"
        "# RFC 9000 Section 6 QUIC Version Negotiation trigger: long header + reserved\n"
        "# version 0x0a0a0a0a + 8-byte DCID/SCID, padded to 1200 bytes.\n"
        "quic_probe = (\n"
        "    b'\\xc0\\x0a\\x0a\\x0a\\x0a'\n"
        "    b'\\x08' + os.urandom(8)\n"
        "    + b'\\x08' + os.urandom(8)\n"
        ")\n"
        "quic_probe = quic_probe.ljust(1200, b'\\x00')\n"
        "u = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)\n"
        "try:\n"
        "    u.settimeout(udp_timeout)\n"
        "    u.sendto(quic_probe, (ip, 443))\n"
        "    data, _ = u.recvfrom(2048)\n"
        "    print(f'UDP443:REPLY:{len(data)}')\n"
        "except socket.timeout:\n"
        "    print('UDP443:TIMEOUT')\n"
        "except OSError as exc:\n"
        "    print(f'UDP443:OSERROR:{exc.errno}:{exc}')\n"
        "finally:\n"
        "    u.close()\n"
        "try:\n"
        "    second_status = https_head_or_get(ip)\n"
        "    print(f'HTTPS_AFTER:{second_status}')\n"
        "except Exception as exc:\n"
        "    print(f'ERROR_AFTER:{exc}')\n"
        "PY"
    )


@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={
        "allow_out": [ALLOWED_DOMAIN, ALLOWED_WILDCARD],
        "deny_out": ["0.0.0.0/0"],
    },
)
def test_domain_allow_out_passes_through_nxdomain(sdk_sandbox, sdk_e2e_config):
    """Tracked NXDOMAIN replies are forwarded promptly instead of timing out."""
    nxdomain_host = f"nonexistent-{uuid.uuid4().hex[:12]}.{ALLOWED_DOMAIN}"
    nx_result = sdk_sandbox.run_command(
        _nxdomain_probe_command(nxdomain_host, DOMAIN_TCP_PORT),
        timeout=sdk_e2e_config.command_timeout,
    )
    assert_command_ok(nx_result)
    line = nx_result.stdout.strip()
    assert line.startswith("GAIERROR:"), (
        f"{nxdomain_host} should return NXDOMAIN gaierror promptly; "
        f"stdout={nx_result.stdout!r} stderr={nx_result.stderr!r}"
    )
    _, raw_errno, raw_elapsed, detail = line.split(":", 3)
    err_no = int(raw_errno)
    elapsed = float(raw_elapsed)
    assert err_no != -3, (
        f"{nxdomain_host} returned EAI_AGAIN (timeout/dropped reply) instead of NXDOMAIN; "
        f"errno={err_no} elapsed={elapsed:.3f}s detail={detail!r}"
    )
    assert elapsed < 10.0, (
        f"{nxdomain_host} resolution took too long ({elapsed:.3f}s), "
        f"suggesting NXDOMAIN was swallowed instead of forwarded; detail={detail!r}"
    )

    allowed = sdk_sandbox.run_command(
        _resolve_and_probe_command(
            ALLOWED_DOMAIN,
            DOMAIN_TCP_PORT,
            sdk_e2e_config.network_probe_timeout,
        ),
        timeout=sdk_e2e_config.command_timeout,
    )
    _assert_domain_reachable(allowed, ALLOWED_DOMAIN)


@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.sandbox_create_options(allow_internet_access=False)
def test_deny_all_blocks_ipv6_egress(sdk_sandbox, sdk_e2e_config):
    """IPv6 TCP and UDP packets cannot bypass IPv4 allow_internet_access=False."""
    result = sdk_sandbox.run_command(
        _ipv6_egress_probe_command(
            IPV6_PROBE_TARGET,
            443,
            53,
            sdk_e2e_config.network_probe_timeout,
        ),
        timeout=sdk_e2e_config.command_timeout,
    )
    assert_command_ok(result)
    lines = [line.strip() for line in result.stdout.splitlines() if line.strip()]
    tcp_line = next((line for line in lines if line.startswith("TCP:")), "")
    udp_line = next((line for line in lines if line.startswith("UDP:")), "")
    assert tcp_line.startswith("TCP:BLOCKED:"), (
        f"IPv6 TCP to [{IPV6_PROBE_TARGET}]:443 should be blocked under deny-all; "
        f"stdout={result.stdout!r} stderr={result.stderr!r}"
    )
    assert udp_line.startswith("UDP:BLOCKED:"), (
        f"IPv6 UDP to [{IPV6_PROBE_TARGET}]:53 should be blocked under deny-all; "
        f"stdout={result.stdout!r} stderr={result.stderr!r}"
    )


@pytest.mark.requires_capability(NETWORK_L7_EGRESS)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={
        "rules": [
            {
                "name": "allow_quic_host_https",
                "match": {
                    "scheme": "https",
                    "sni": L7_QUIC_HOST,
                    "host": L7_QUIC_HOST,
                },
                "action": {"allow": True},
            },
        ],
    },
)
def test_l7_https_rule_blocks_udp_443_quic(sdk_sandbox, sdk_e2e_config):
    """An L7 HTTPS rule learns TCP/443 only and must not open UDP/443 QUIC (#2478)."""
    result = sdk_sandbox.run_command(
        _https_and_quic_udp_probe_command(
            L7_QUIC_HOST,
            http_timeout=L7_HTTP_TIMEOUT,
            udp_timeout=sdk_e2e_config.network_probe_timeout,
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout),
    )
    assert_command_ok(result)
    lines = [line.strip() for line in result.stdout.splitlines() if line.strip()]
    assert not any(
        line.startswith(("ERROR:", "ERROR_AFTER:")) for line in lines
    ), f"HTTPS probe failed inside sandbox; stdout={result.stdout!r} stderr={result.stderr!r}"

    before_line = next((line for line in lines if line.startswith("HTTPS_BEFORE:")), "")
    udp_line = next((line for line in lines if line.startswith("UDP443:")), "")
    after_line = next((line for line in lines if line.startswith("HTTPS_AFTER:")), "")

    assert before_line, f"missing HTTPS_BEFORE status; stdout={result.stdout!r}"
    before_status = int(before_line.split(":", 1)[1])
    assert 200 <= before_status < 400, (
        f"initial HTTPS request to {L7_QUIC_HOST} should succeed via L7 rule; "
        f"status={before_status} stdout={result.stdout!r}"
    )

    assert udp_line in ("UDP443:TIMEOUT",) or udp_line.startswith("UDP443:OSERROR:"), (
        f"UDP/443 (QUIC) to learned L7 IP for {L7_QUIC_HOST} must be blocked; "
        f"got {udp_line!r} stdout={result.stdout!r}"
    )

    assert after_line, f"missing HTTPS_AFTER status; stdout={result.stdout!r}"
    after_status = int(after_line.split(":", 1)[1])
    assert 200 <= after_status < 400, (
        f"TCP/443 HTTPS to {L7_QUIC_HOST} should remain allowed after UDP probe; "
        f"status={after_status} stdout={result.stdout!r}"
    )
