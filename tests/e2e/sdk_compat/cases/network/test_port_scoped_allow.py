# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Port- and protocol-scoped allow_out entries under deny-all.

``"<ip>:<port>:tcp"`` / ``"<ip>:<port>:udp"`` open exactly that port and
protocol to the host; every other port and protocol stays denied. A domain
entry does the same for each address DNS learning resolves it to.
"""

from __future__ import annotations

import errno
import os
import socket
import socketserver
import threading
import time
from contextlib import ExitStack, contextmanager
from dataclasses import dataclass

import httpx
import pytest
from adapters import create_adapter, create_adapter_with_capacity_retry
from framework.assertions import assert_command_ok
from framework.capabilities import (
    NETWORK_DNS_ALLOW,
    NETWORK_PORT_SCOPED,
    require_capabilities,
)
from framework.cleanup import safe_kill
from framework.lifecycle import (
    MIN_DATA_PLANE_PROBE_TIMEOUT,
    is_transient_data_plane_error,
)
from framework.network_probe import (
    ALTERNATE_TCP_TARGET_IP,
    assert_tcp_blocked,
    assert_tcp_reachable,
    node_answers_icmp,
    node_ipv4,
    tcp_probe_command,
    udp_echo_server,
    udp_probe_command,
)
from framework.trace import reset_current_trace, set_current_trace

DOMAIN = os.environ.get("SDK_E2E_DNS_ALLOW_DOMAIN", "example.com")
DOMAIN_TCP_PORT = int(os.environ.get("SDK_E2E_DNS_ALLOW_TCP_PORT", "443"))
DOMAIN_OTHER_TCP_PORT = int(os.environ.get("SDK_E2E_PORT_SCOPED_DOMAIN_OTHER_PORT", "80"))
_POSITIVE_TCP_RETRY_SECONDS = 3.0
_POSITIVE_TCP_RETRY_INTERVAL = 0.25
_POSITIVE_TCP_COMMAND_OVERHEAD = 0.5
_RETRYABLE_POSITIVE_TCP_RESULTS = frozenset({"FAIL:111", "FAIL:110"})

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.network,
    pytest.mark.p1,
    pytest.mark.requires_capability(NETWORK_PORT_SCOPED),
]


@pytest.fixture(autouse=True)
def _gate_port_scoped_case(sdk_backend: str, sdk_e2e_config, sdk_e2e_trace):
    """Enforce capability, template, and trace setup for non-sdk_sandbox cases."""
    require_capabilities(sdk_backend, NETWORK_PORT_SCOPED)
    if not sdk_e2e_config.cube_template_id:
        pytest.skip("CUBE_TEMPLATE_ID or --cube-template-id is required for SDK E2E")
    trace_token = set_current_trace(sdk_e2e_trace)
    try:
        yield
    finally:
        reset_current_trace(trace_token)


@contextmanager
def _restricted(backend, config, *targets):
    try:
        sb = create_adapter_with_capacity_retry(
            backend,
            config,
            metadata={"test_suite": "sdk_compat", "test_backend": backend, "test_case": "port_scoped"},
            create_options={"network": {"allow_out": list(targets), "deny_out": ["0.0.0.0/0"]}},
        )
    except ImportError as exc:
        pytest.skip(str(exc))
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


def _run(sandbox, config, command: str, timeout: float | None = None):
    if timeout is None:
        timeout = config.command_timeout
    return sandbox.run_command(command, timeout=timeout)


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


def _tcp(
    sb,
    config,
    host,
    port,
    *,
    timeout: float | None = None,
    command_timeout: float | None = None,
):
    if timeout is None:
        timeout = config.network_probe_timeout
    if command_timeout is None:
        command_timeout = config.command_timeout
    return _run(
        sb,
        config,
        tcp_probe_command(host, port, timeout),
        timeout=command_timeout,
    )


def _assert_local_tcp_listener(host: str, port: int) -> None:
    try:
        with socket.create_connection((host, port), timeout=0.5):
            pass
    except OSError as exc:
        raise AssertionError(
            f"host-local TCP listener {host}:{port} died during positive probe retry: {exc}"
        ) from exc


def _assert_tcp_reachable_with_retry(sb, config, host: str, port: int) -> None:
    """Retry transient positive-probe refusals and data-plane errors within one bounded deadline."""
    deadline = time.monotonic() + _POSITIVE_TCP_RETRY_SECONDS
    last_result = None
    last_error: BaseException | None = None
    while True:
        remaining = deadline - time.monotonic()
        if remaining < MIN_DATA_PLANE_PROBE_TIMEOUT:
            if last_error is not None:
                raise last_error
            assert last_result is not None
            assert_tcp_reachable(last_result, host, port)
        cmd_timeout = max(
            MIN_DATA_PLANE_PROBE_TIMEOUT,
            min(float(config.command_timeout), remaining),
        )
        socket_timeout = min(
            float(config.network_probe_timeout),
            cmd_timeout,
            max(
                MIN_DATA_PLANE_PROBE_TIMEOUT,
                cmd_timeout - _POSITIVE_TCP_COMMAND_OVERHEAD,
            ),
        )
        try:
            result = _tcp(
                sb,
                config,
                host,
                port,
                timeout=socket_timeout,
                command_timeout=cmd_timeout,
            )
        except (httpx.TransportError, RuntimeError) as exc:
            if not is_transient_data_plane_error(exc):
                raise
            last_result = None
            last_error = exc
            remaining = deadline - time.monotonic()
            if remaining <= MIN_DATA_PLANE_PROBE_TIMEOUT:
                raise
            time.sleep(
                min(
                    _POSITIVE_TCP_RETRY_INTERVAL,
                    remaining - MIN_DATA_PLANE_PROBE_TIMEOUT,
                )
            )
            continue

        last_result = result
        last_error = None
        assert_command_ok(result)
        output = result.stdout.strip()
        if output == "OK":
            return
        if output not in _RETRYABLE_POSITIVE_TCP_RESULTS:
            assert_tcp_reachable(result, host, port)
        _assert_local_tcp_listener(host, port)
        remaining = deadline - time.monotonic()
        if remaining <= MIN_DATA_PLANE_PROBE_TIMEOUT:
            assert_tcp_reachable(result, host, port)
        time.sleep(
            min(
                _POSITIVE_TCP_RETRY_INTERVAL,
                remaining - MIN_DATA_PLANE_PROBE_TIMEOUT,
            )
        )


def _assert_udp(sb, config, host, port, *, reachable: bool):
    cmd = udp_probe_command(host, port, "egress", config.network_probe_timeout)
    result = _run(sb, config, cmd)
    assert_command_ok(result)
    expected = "egress" if reachable else "timeout"
    assert result.stdout.strip() == expected, (
        f"UDP {host}:{port} expected {expected!r}, got {result.stdout!r}"
    )


_PORT_PAIR_BIND_ATTEMPTS = 16


@contextmanager
def _tcp_accept_server(host: str):
    """Run a TCP listener that drains successful readiness connections."""

    class CloseConnection(socketserver.BaseRequestHandler):
        def handle(self):
            pass

    class AcceptServer(socketserver.TCPServer):
        request_queue_size = 64

    with AcceptServer((host, 0), CloseConnection) as server:
        thread = threading.Thread(
            target=server.serve_forever,
            kwargs={"poll_interval": 0.05},
            daemon=True,
        )
        thread.start()
        try:
            yield server.server_address[1]
        finally:
            server.shutdown()
            thread.join(timeout=2)


@pytest.fixture(scope="module")
def port_target():
    """Use a known-live TCP/UDP pair independent of sandbox network policy."""
    host = node_ipv4()
    last_err: OSError | None = None
    for _ in range(_PORT_PAIR_BIND_ATTEMPTS):
        with ExitStack() as stack:
            port = stack.enter_context(_tcp_accept_server(host))
            try:
                stack.enter_context(udp_echo_server(host, port, "egress"))
            except OSError as exc:
                if exc.errno == errno.EADDRINUSE:
                    last_err = exc
                    continue
                raise
            # Validate both host listeners locally first. The default sandbox
            # policy intentionally denies private node addresses, so sandbox-
            # side reachability is preflighted separately via exact
            # protocol-and-port allow_out rules rather than a default sandbox.
            with socket.create_connection((host, port), timeout=2):
                pass
            with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as probe:
                probe.settimeout(2)
                probe.sendto(b"egress", (host, port))
                reply, _ = probe.recvfrom(64)
                assert reply == b"egress", f"local UDP echo probe failed: {reply!r}"
            yield host, port
            return
    raise RuntimeError(
        f"failed to bind a matched TCP/UDP ephemeral port on {host} "
        f"after {_PORT_PAIR_BIND_ATTEMPTS} attempts: {last_err}"
    ) from last_err


@dataclass(frozen=True)
class _PortTargetPreflight:
    icmp_available: bool
    tcp_udp_error: BaseException | None = None
    icmp_error: BaseException | None = None


@pytest.fixture(scope="module")
def _verified_port_targets() -> dict[tuple[str, str, int], _PortTargetPreflight]:
    return {}


def _ensure_port_target_preflight(
    port_target: tuple[str, int],
    verified_cache: dict[tuple[str, str, int], _PortTargetPreflight],
    sdk_backend: str,
    sdk_e2e_config,
) -> _PortTargetPreflight:
    """Preflight sandbox-to-node TCP, UDP, and optional ICMP once per backend.

    Uses protocol-scoped rules for only the temporary test target because the
    default sandbox policy intentionally denies private node addresses.
    Optional ICMP preflight errors are cached separately so an ICMP-only
    failure cannot poison TCP/UDP-only cases.
    """
    host, port = port_target
    key = (sdk_backend, host, port)
    if key not in verified_cache:
        icmp_available = node_answers_icmp(host)
        targets = [f"{host}:{port}:tcp", f"{host}:{port}:udp"]
        if icmp_available:
            targets.append(f"{host}:icmp")
        icmp_error: BaseException | None = None
        try:
            with _restricted(sdk_backend, sdk_e2e_config, *targets) as control:
                _assert_tcp_reachable_with_retry(control, sdk_e2e_config, host, port)
                _assert_udp(control, sdk_e2e_config, host, port, reachable=True)
                if icmp_available:
                    icmp = _icmp_echo_probe_command(
                        host, sdk_e2e_config.network_probe_timeout
                    )
                    try:
                        _assert_icmp(
                            _run(control, sdk_e2e_config, icmp),
                            host,
                            reachable=True,
                        )
                    except Exception as exc:  # noqa: BLE001 - isolate ICMP failure from TCP/UDP tests
                        icmp_error = exc
        except Exception as exc:  # noqa: BLE001 - cache TCP/UDP preflight failure once per backend
            verified_cache[key] = _PortTargetPreflight(
                icmp_available=icmp_available,
                tcp_udp_error=exc,
            )
            raise
        verified_cache[key] = _PortTargetPreflight(
            icmp_available=icmp_available,
            icmp_error=icmp_error,
        )

    entry = verified_cache[key]
    if entry.tcp_udp_error is not None:
        raise RuntimeError(
            f"port_target sandbox preflight failed for {host}:{port}: {entry.tcp_udp_error}"
        ) from entry.tcp_udp_error
    return entry


@pytest.fixture
def verified_tcp_udp_target(
    port_target,
    _verified_port_targets,
    sdk_backend,
    sdk_e2e_config,
):
    """Return a TCP/UDP-preflighted target independent of optional ICMP status."""
    _ensure_port_target_preflight(
        port_target, _verified_port_targets, sdk_backend, sdk_e2e_config
    )
    return port_target


@pytest.fixture
def verified_port_target(
    port_target,
    _verified_port_targets,
    sdk_backend,
    sdk_e2e_config,
):
    """Return a preflighted TCP/UDP/ICMP target, failing explicitly on ICMP errors."""
    host, port = port_target
    entry = _ensure_port_target_preflight(
        port_target, _verified_port_targets, sdk_backend, sdk_e2e_config
    )
    if entry.icmp_error is not None:
        raise RuntimeError(
            f"port_target ICMP sandbox preflight failed for {host}: {entry.icmp_error}"
        ) from entry.icmp_error
    return host, port, entry.icmp_available


def test_ip_tcp_port_entry_opens_only_that_port(
    verified_port_target, sdk_backend, sdk_e2e_config
):
    host, port, icmp_available = verified_port_target
    config = sdk_e2e_config
    icmp = _icmp_echo_probe_command(host, config.network_probe_timeout)
    with _tcp_accept_server(host) as other_port:
        with socket.create_connection((host, other_port), timeout=2):
            pass
        # The /32 form names the same single address as the bare IP.
        with _restricted(sdk_backend, config, f"{host}/32:{port}:tcp") as sb:
            _assert_tcp_reachable_with_retry(sb, config, host, port)
            assert_tcp_blocked(_tcp(sb, config, host, other_port), host, other_port)
            if icmp_available:
                _assert_icmp(_run(sb, config, icmp), host, reachable=False)
            _assert_udp(sb, config, host, port, reachable=False)


def test_ip_udp_port_entry_opens_udp_only(verified_tcp_udp_target, sdk_backend, sdk_e2e_config):
    host, port = verified_tcp_udp_target
    with _restricted(sdk_backend, sdk_e2e_config, f"{host}:{port}:udp") as sb:
        _assert_udp(sb, sdk_e2e_config, host, port, reachable=True)
        assert_tcp_blocked(_tcp(sb, sdk_e2e_config, host, port), host, port)


def test_ip_icmp_entry_opens_icmp_only(verified_port_target, sdk_backend, sdk_e2e_config):
    host, port, icmp_available = verified_port_target
    if not icmp_available:
        pytest.skip(
            f"node does not answer ICMP echo on {host}; "
            "enable echo replies to cover the ICMP path"
        )
    with _restricted(sdk_backend, sdk_e2e_config, f"{host}:icmp") as sb:
        icmp = _icmp_echo_probe_command(host, sdk_e2e_config.network_probe_timeout)
        _assert_icmp(_run(sb, sdk_e2e_config, icmp), host, reachable=True)
        assert_tcp_blocked(_tcp(sb, sdk_e2e_config, host, port), host, port)
        _assert_udp(sb, sdk_e2e_config, host, port, reachable=False)


def test_ip_entries_do_not_grant_another_host(
    verified_port_target, sdk_backend, sdk_e2e_config
):
    # Grant a different IP, then probe the known-live host, never a public server.
    host, port, icmp_available = verified_port_target
    other = ALTERNATE_TCP_TARGET_IP
    assert other != host, "SDK_E2E_ALTERNATE_TCP_TARGET_IP must differ from SDK_E2E_NODE_IP"
    config = sdk_e2e_config
    icmp = _icmp_echo_probe_command(host, config.network_probe_timeout)
    with _restricted(sdk_backend, config, f"{other}:{port}:tcp", f"{other}:icmp") as sb:
        assert_tcp_blocked(_tcp(sb, config, host, port), host, port)
        if icmp_available:
            _assert_icmp(_run(sb, config, icmp), host, reachable=False)


@pytest.mark.requires_internet
@pytest.mark.requires_capability(NETWORK_DNS_ALLOW)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={"allow_out": [f"{DOMAIN}:{DOMAIN_TCP_PORT}:tcp"]},
)
def test_domain_tcp_port_entry_opens_only_that_port(sdk_sandbox, sdk_e2e_config):
    timeout = sdk_e2e_config.network_probe_timeout

    resolved = _run(sdk_sandbox, sdk_e2e_config, _resolve_command(DOMAIN))
    assert_command_ok(resolved)
    ip = resolved.stdout.strip()
    assert ip and not ip.startswith("ERROR:"), (
        f"{DOMAIN} should resolve; stdout={resolved.stdout!r}"
    )

    allowed = _run(
        sdk_sandbox,
        sdk_e2e_config,
        tcp_probe_command(host=ip, port=DOMAIN_TCP_PORT, timeout=timeout),
    )
    assert_tcp_reachable(allowed, ip, DOMAIN_TCP_PORT)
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
        "183.60.83.19:53",
        "183.60.83.19:tcp",
        "183.60.83.19:0:icmp",
        "183.60.83.0/24:53:udp",
        "183.60.83.19:99999:tcp",
    ],
)
def test_malformed_port_scoped_entry_is_rejected_at_create(sdk_backend, sdk_e2e_config, target):
    adapter = None
    try:
        with pytest.raises(Exception) as exc_info:
            adapter = create_adapter(
                sdk_backend,
                sdk_e2e_config,
                metadata={
                    "test_suite": "sdk_compat",
                    "test_backend": sdk_backend,
                    "test_case": "malformed_port_scoped_entry",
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
