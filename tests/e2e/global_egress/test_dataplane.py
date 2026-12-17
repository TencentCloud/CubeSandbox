# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Live dataplane E2E tests for platform-wide global egress policy.

Exercises the complete stack end-to-end:
CubeOps API -> OpsAgent pull -> Cubelet dynamicconf/global-egress.json poll ->
CubeVS eBPF global_allow_out / global_deny_out -> real sandbox traffic.
"""

from __future__ import annotations

import ipaddress
import os
import re
import socketserver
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
    protocol_version = "HTTP/1.1"

    def do_GET(self) -> None:
        self.send_response(200)
        self.send_header("Content-Length", "2")
        self.end_headers()
        self.wfile.write(b"ok")

    def log_message(self, *_args: object) -> None:
        pass


class _UdpEcho(socketserver.BaseRequestHandler):
    def handle(self):
        data, sock = self.request
        if data == b"egress":
            sock.sendto(data, self.client_address)


@contextmanager
def _serve(server) -> Iterator[int]:
    with server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield server.server_address[1]
        finally:
            server.shutdown()


def _local_tcp_listener():
    return _serve(ThreadingHTTPServer(("0.0.0.0", 0), _OkHandler))


@pytest.fixture
def require_global_deny(wait_converged):
    """Check the node switch before changing the cluster policy."""
    if not all(n["globalEgress"]["denyEnabled"] for n in wait_converged(None)):
        pytest.skip("global deny checks require common.global_egress_deny_enabled: true on all test nodes")


@pytest.fixture
def apply_policy(ops, wait_converged, restore_global_egress):
    """Use explicit test rules, independent of the cluster's bootstrap choices."""
    def apply(*, allow=(), deny=()):
        view = ops.update_policy(
            lambda s: s.update(allow_out=list(allow), deny_out=list(deny))
        )
        wait_converged(view["revision"])
        return view["spec"]

    return apply


@pytest.fixture
def node_ip() -> str:
    address = _detect_local_node_ipv4()
    if not address:
        pytest.skip("run on a compute node or set SDK_E2E_NODE_IP to the test host's reachable IP")
    return address


@pytest.mark.usefixtures("require_global_deny")
def test_global_allow_overrides_both_denies(
    apply_policy, sandboxes, node_ip, e2e_config
) -> None:
    deny = [f"{node_ip}/32"]
    apply_policy(deny=deny)

    with _local_tcp_listener() as port_a, _local_tcp_listener() as port_b:
        # Static L4 IP entries no longer have the eight-port domain/L7 cap.
        ports = [*range(8001, 8009), port_a, port_b]
        sb_allow = sandboxes.create(
            allow_internet_access=False,
            network={"allow_out": [f"{node_ip}:{port}:tcp" for port in ports]},
        )
        sb_deny = sandboxes.create(
            allow_internet_access=False,
            network={"deny_out": ["0.0.0.0/0"]},
        )

        _assert_tcp_blocked(sb_allow, node_ip, port_a, e2e_config.probe_timeout)
        _assert_tcp_blocked(sb_allow, node_ip, port_b, e2e_config.probe_timeout)

        allow = [f"{node_ip}/32:{port_a}:tcp"]
        apply_policy(allow=allow, deny=deny)
        _assert_tcp_ok(sb_allow, node_ip, port_a, e2e_config.probe_timeout)
        _assert_tcp_blocked(sb_allow, node_ip, port_b, e2e_config.probe_timeout)
        _assert_tcp_ok(sb_deny, node_ip, port_a, e2e_config.probe_timeout)

        apply_policy(allow=allow, deny=[])
        _assert_tcp_ok(sb_deny, node_ip, port_a, e2e_config.probe_timeout)
        _assert_tcp_ok(sb_allow, node_ip, port_b, e2e_config.probe_timeout)
        _assert_tcp_blocked(sb_deny, node_ip, port_b, e2e_config.probe_timeout)


def test_static_ip_update_grants_ninth_port(apply_policy, sandboxes, node_ip) -> None:
    apply_policy()
    targets = [f"{node_ip}:{p}:tcp" for p in range(8001, 8009)]
    sb = sandboxes.create(allow_internet_access=False, network={"allow_out": targets})
    with _local_tcp_listener() as port:
        _assert_tcp_blocked(sb, node_ip, port)
        sb.update_network({
            "allow_internet_access": False,
            "allow_out": [*targets, f"{node_ip}:{port}:tcp"],
        })
        _assert_tcp_ok(sb, node_ip, port)


@pytest.mark.usefixtures("require_global_deny")
def test_udp_and_tcp_grants_are_protocol_specific(apply_policy, sandboxes, node_ip):
    # A connected UDP client rejects replies sourced from a different interface.
    # Reuse the source port so CubeVS sees the same UDP tuple across revisions.
    with _local_tcp_listener() as port, _serve(socketserver.UDPServer((node_ip, port), _UdpEcho)):
        udp = f"""python3 - <<'PY'
import socket
with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
    s.bind(("", 24153))
    s.settimeout(2)
    s.connect(("{node_ip}", {port}))
    s.send(b"egress")
    try:
        print(s.recv(64).decode())
    except socket.timeout:
        print("timeout")
PY"""
        apply_policy()
        control = sandboxes.create(allow_internet_access=True)
        _assert_tcp_ok(control, node_ip, port)
        assert _run_cmd(control, udp) == "egress", f"UDP echo baseline failed at {node_ip}:{port}"

        deny = [f"{node_ip}/32"]
        apply_policy(deny=deny)
        sb = sandboxes.create(allow_internet_access=False)
        assert _run_cmd(sb, udp) == "timeout"
        apply_policy(deny=deny, allow=[f"{node_ip}:{port}:udp"])
        _assert_tcp_blocked(sb, node_ip, port)
        assert _run_cmd(sb, udp) == "egress"
        apply_policy(allow=[f"{node_ip}:{port}:tcp"])
        assert _run_cmd(sb, udp) == "timeout"
        _assert_tcp_ok(sb, node_ip, port)
        sb.update_network({"allow_internet_access": True})
        assert _run_cmd(sb, udp) == "egress"
        apply_policy(deny=deny)
        assert _run_cmd(sb, udp) == "timeout"


@pytest.mark.usefixtures("require_global_deny")
def test_icmp_echo_rechecks_grant_and_deny(apply_policy, sandboxes, node_ip):
    sb = sandboxes.create(allow_internet_access=False)
    if "-e " not in _run_cmd(sb, "ping -h 2>&1 || true"):
        pytest.skip("ICMP case requires iputils ping with -e (echo identifier)")
    # Reuse the echo identifier. Exit 1 means no reply; errors (2) must fail.
    ping = f"ping -n -e 24154 -c 1 -W 2 {node_ip} >/dev/null; echo $?"
    deny = [f"{node_ip}/32"]
    apply_policy(allow=[f"{node_ip}:icmp"], deny=deny)
    assert _run_cmd(sb, ping) == "0"
    apply_policy()
    assert _run_cmd(sb, ping) == "1"
    sb.update_network({"allow_internet_access": True})
    assert _run_cmd(sb, ping) == "0"
    apply_policy(deny=deny)
    assert _run_cmd(sb, ping) == "1"


@pytest.mark.skipif(
    os.environ.get("GLOBAL_EGRESS_TEST_ALLOW_ALL") != "1",
    reason="allow-all requires an isolated, disposable cluster",
)
@pytest.mark.usefixtures("require_global_deny")
def test_allow_all_overrides_both_denies_until_withdrawn(apply_policy, sandboxes, node_ip):
    deny = [f"{node_ip}/32"]
    apply_policy(deny=deny)
    sb = sandboxes.create(allow_internet_access=False)
    with _local_tcp_listener() as port:
        _assert_tcp_blocked(sb, node_ip, port)
        spec = apply_policy(allow=["0.0.0.0/0"], deny=deny)
        assert spec["allow_out"] == ["0.0.0.0/0"]
        _assert_tcp_ok(sb, node_ip, port)
        apply_policy(deny=deny)
        _assert_tcp_blocked(sb, node_ip, port)


_FLOW_HOLDER = """
import http.client, sys, time
from pathlib import Path

c = http.client.HTTPConnection(sys.argv[1], int(sys.argv[2]), timeout=5)
c.auto_open = False  # never reconnect after a reset or Connection: close
c.connect()
Path("ready").write_text("READY")
for i in range(int(sys.argv[3])):
    while not Path(f"send{i}").exists():
        time.sleep(0.1)
    try:
        c.request("GET", "/")
        response = c.getresponse()
        result = f"{response.status}:{response.read().decode()}"
    except http.client.RemoteDisconnected:
        result = "EOF"
    except ConnectionResetError:
        result = "RESET"
    Path(f"result{i}").write_text(result)
"""


def _check_flow(sb, host, port, steps, *, proxied=False):
    """Request on one socket after each change, never infer survival from silence."""
    work = _run_cmd(sb, "mktemp -d")
    sb.files.write(f"{work}/hold.py", _FLOW_HOLDER)
    # A proxy can close after a 403. For this one path, hold the connected
    # socket without a request until the policy switches to direct forwarding.
    if not proxied:
        steps = [(None, "200:ok"), *steps]
    _run_cmd(
        sb, f"cd {work} && (nohup python3 hold.py {host} {port} {len(steps)} "
        "</dev/null >log 2>&1 &)",
    )

    def wait_for(filename):
        for _ in range(40):
            output = _run_cmd(sb, f"cd {work} && (cat {filename} 2>/dev/null || cat log)")
            if output:
                return output
            time.sleep(0.25)
        pytest.fail(f"timeout waiting for {filename}: {_run_cmd(sb, f'cat {work}/log')}")

    assert wait_for("ready") == "READY"
    for i, (change, expected) in enumerate(steps):
        if change:
            change()
        _run_cmd(sb, f"touch {work}/send{i}")
        assert wait_for(f"result{i}") == expected


@pytest.mark.usefixtures("require_global_deny")
def test_global_deny_revokes_established_tcp_session(apply_policy, sandboxes, node_ip) -> None:
    apply_policy()
    sb = sandboxes.create(allow_internet_access=True)
    with _local_tcp_listener() as port:
        def deny():
            apply_policy(deny=[f"{node_ip}/32"])

        _check_flow(sb, node_ip, port, [(deny, "RESET")])
        _assert_tcp_blocked(sb, node_ip, port)
        apply_policy()
        _assert_tcp_ok(sb, node_ip, port)


@pytest.mark.parametrize("initial,withdraw", [
    ("global-only", "RESET"),
    ("both", "200:ok"),
    ("sandbox-first", "200:ok"),
    ("sandbox-updated", "RESET"),
])
def test_direct_tcp_rechecks_latest_sandbox_policy(
    apply_policy, sandboxes, node_ip, initial, withdraw
) -> None:
    with _local_tcp_listener() as port:
        grant = [f"{node_ip}:{port}:tcp"]
        apply_policy(allow=[] if initial == "sandbox-first" else grant)
        sb = sandboxes.create(allow_internet_access=initial != "global-only")
        steps = []
        if initial == "sandbox-first":
            steps.append((lambda: apply_policy(allow=grant), "200:ok"))
        if initial == "sandbox-updated":
            steps.append((lambda: sb.update_network({"allow_internet_access": False}), "200:ok"))
        steps.append((apply_policy, withdraw))
        _check_flow(sb, node_ip, port, steps)


def test_global_grant_and_withdrawal_switch_l7_path(
    apply_policy, sandboxes, node_ip
) -> None:
    from cubesandbox import Action, Match, Rule

    apply_policy()
    with _local_tcp_listener() as port:
        rule = Rule(
            name="deny_http", match=Match(host=node_ip, scheme="http", port=port),
            action=Action(allow=False),
        )
        sb = sandboxes.create(allow_internet_access=False, network={"rules": [rule]})
        request = (
            "python3 -c \"import http.client; "
            f"c = http.client.HTTPConnection('{node_ip}', {port}, timeout=5); "
            "c.request('GET', '/'); print(c.getresponse().status)\""
        )
        assert _run_cmd(sb, request) == "403"

        def grant():
            apply_policy(allow=[f"{node_ip}:{port}:tcp"])

        _check_flow(sb, node_ip, port, [(grant, "RESET")], proxied=True)
        assert _run_cmd(sb, request) == "200"
        _check_flow(sb, node_ip, port, [(apply_policy, "RESET")])
        assert _run_cmd(sb, request) == "403"


def _resolvers(sb) -> list[str]:
    addresses = _run_cmd(sb, "awk '$1 == \"nameserver\" {print $2}' /etc/resolv.conf")
    servers = [str(ipaddress.IPv4Address(ip)) for ip in addresses.split() if ":" not in ip]
    assert servers, "test template needs an IPv4 DNS server"
    return servers


def _resolve(sb, servers, *, phase: str, blocked: bool = False) -> str:
    result = _run_cmd(
        sb,
        "RES_OPTIONS='attempts:1 timeout:2' python3 - <<'PY'\n"
        "import socket\n"
        "try: print(socket.gethostbyname('dns.google'))\n"
        "except socket.gaierror as exc: print(f'FAILED: {exc}')\n"
        "PY",
    )
    detail = f"{phase}: dns.google via {servers}: {result}"
    if blocked:
        assert result.startswith("FAILED:"), f"expected DNS to be blocked; {detail}"
        return result
    assert not result.startswith("FAILED:"), f"expected DNS to resolve; {detail}"
    return str(ipaddress.IPv4Address(result))


@pytest.fixture
def default_dns(sandboxes):
    """Check the template's actual resolver before replacing the cluster policy."""
    control = sandboxes.create(allow_internet_access=True)
    servers = _resolvers(control)
    _resolve(control, servers, phase="internet-enabled baseline before policy changes")
    return servers


def _udp_dns(sb, resolver: str) -> str:
    """Query one resolver directly; libc may silently fall back to another."""
    return _run_cmd(sb, f"""python3 - <<'PY'
import socket, struct
with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
    s.settimeout(2)
    s.connect(("{resolver}", 53))
    query = struct.pack("!6H", 42, 0x0100, 1, 0, 0, 0)
    s.send(query + b"\\x03dns\\x06google\\x00\\x00\\x01\\x00\\x01")
    try:
        response = s.recv(4096)
    except socket.timeout:
        print("timeout")
    else:
        ident, flags, _, answers = struct.unpack("!4H", response[:8])
        assert ident == 42 and flags & 0x8000 and not flags & 15 and answers > 0
        print("resolved")
PY""")


def test_offline_default_dns_survives_replacement_and_learning(
    default_dns, apply_policy, sandboxes
) -> None:
    apply_policy()
    sb = sandboxes.create(allow_internet_access=False)
    servers = _resolvers(sb)
    assert servers == default_dns, "offline sandbox and DNS baseline use different resolvers"
    # Platform DNS is appended to sandbox allow_out, so it resolves and survives
    # network policy replacement even without global allow_out entries.
    _resolve(sb, servers, phase="sandbox default DNS allow_out without global deny")
    sb.update_network({"allow_internet_access": False, "allow_out": ["dns.google"]})
    learned = _resolve(sb, servers, phase="sandbox default DNS survives update_network")
    _assert_tcp_ok(sb, learned, 443)
    sb.update_network({"allow_internet_access": False})
    _resolve(sb, servers, phase="domain rule removed, DNS still granted")
    _assert_tcp_blocked(sb, learned, 443)


@pytest.mark.usefixtures("require_global_deny")
def test_global_deny_and_exemption_for_default_dns(default_dns, apply_policy, sandboxes):
    sb = sandboxes.create(allow_internet_access=False, network={"allow_out": ["dns.google"]})
    servers = _resolvers(sb)
    assert servers == default_dns
    deny_dns = [f"{ip}/32" for ip in servers]
    apply_policy(deny=deny_dns)
    _resolve(sb, servers, phase="globally denied platform DNS without global allow", blocked=True)
    apply_policy(
        deny=deny_dns,
        allow=[f"{ip}:53:{proto}" for ip in servers for proto in ("tcp", "udp")],
    )
    learned = _resolve(sb, servers, phase="global DNS exemption overrides global deny")
    _assert_tcp_ok(sb, learned, 443)
    apply_policy(deny=deny_dns)
    _resolve(sb, servers, phase="global DNS exemption withdrawn under global deny", blocked=True)


def test_global_dns_grant_preserves_l7_domain_learning(default_dns, apply_policy, sandboxes):
    from cubesandbox import Action, Match, Rule

    rule = Rule(
        name="deny_dns_google", match=Match(host="dns.google", scheme="http", port=80),
        action=Action(allow=False),
    )
    sb = sandboxes.create(allow_internet_access=False, network={"rules": [rule]})
    servers = _resolvers(sb)
    assert servers == default_dns, "L7 sandbox and DNS baseline use different resolvers"
    apply_policy(allow=[f"{ip}:53:{proto}" for ip in servers for proto in ("tcp", "udp")])
    # A DNS reply must still program the L7 path. Without learning the
    # sandbox's default deny would reject the TCP connection before HTTP.
    status = _run_cmd(sb, """python3 - <<'PY'
import http.client, socket
c = http.client.HTTPConnection("dns.google", 80, timeout=5)
try:
    c.request("GET", "/")
    print(c.getresponse().status)
except socket.gaierror as exc:
    print(f"DNS lookup failed: {exc}")
PY""")
    assert status == "403", f"expected HTTP 403 for dns.google via {servers}, got {status!r}"


@pytest.fixture
def custom_dns(sandboxes):
    template = os.environ.get("CUBE_CUSTOM_DNS_TEMPLATE_ID", "").strip()
    if not template:
        pytest.skip("set CUBE_CUSTOM_DNS_TEMPLATE_ID to a template with explicit DNS")
    sb = sandboxes.create(template_id=template, allow_internet_access=False)
    return sb, _resolvers(sb)[0]


def test_custom_dns_survives_network_replacement_without_domains(apply_policy, custom_dns) -> None:
    sb, resolver = custom_dns
    apply_policy()
    assert _udp_dns(sb, resolver) == "resolved"
    _assert_tcp_ok(sb, resolver, 53)
    sb.update_network({"allow_internet_access": False, "deny_out": ["0.0.0.0/0"]})
    assert _udp_dns(sb, resolver) == "resolved"
    _assert_tcp_ok(sb, resolver, 53)


@pytest.mark.usefixtures("require_global_deny")
def test_global_deny_overrides_custom_dns(apply_policy, custom_dns) -> None:
    sb, resolver = custom_dns
    apply_policy()
    assert _udp_dns(sb, resolver) == "resolved"
    _assert_tcp_ok(sb, resolver, 53)
    apply_policy(deny=[f"{resolver}/32"])
    assert _udp_dns(sb, resolver) == "timeout"
    _assert_tcp_blocked(sb, resolver, 53)


def test_eight_static_ports_coexist_with_explicit_dns(apply_policy, custom_dns) -> None:
    sb, resolver = custom_dns
    apply_policy()
    targets = [f"{resolver}:{port}:tcp" for port in range(8001, 8009)]
    sb.update_network({"allow_internet_access": False, "allow_out": targets})
    assert _udp_dns(sb, resolver) == "resolved"
    _assert_tcp_ok(sb, resolver, 53)


@pytest.mark.skipif(
    not os.environ.get("GLOBAL_EGRESS_DNS_CONTROL_PORT"),
    reason="set GLOBAL_EGRESS_DNS_CONTROL_PORT to a listening non-DNS TCP port",
)
def test_custom_dns_does_not_grant_other_ports(apply_policy, custom_dns):
    port = int(os.environ["GLOBAL_EGRESS_DNS_CONTROL_PORT"])
    assert 0 < port <= 65535 and port != 53
    sb, resolver = custom_dns
    # Positive control: a closed service would also look blocked.
    apply_policy(allow=[f"{resolver}:{port}:tcp"])
    _assert_tcp_ok(sb, resolver, port)
    apply_policy()
    _assert_tcp_blocked(sb, resolver, port)
    _assert_tcp_ok(sb, resolver, 53)
