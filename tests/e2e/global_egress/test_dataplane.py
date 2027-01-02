# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Live dataplane E2E tests for node-local global egress policy.

Exercises the complete stack end-to-end:
Cubelet dynamicconf/conf.yaml hot-reload ->
CubeVS eBPF global_egress -> real sandbox traffic.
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
def apply_policy(local_policy):
    """Publish the global policy and any node grants in one revision."""
    def apply(*, deny=(), deny_enabled: bool = True, **fields):
        local_policy.apply(
            global_egress_policy={"deny_enabled": deny_enabled, "deny_out": list(deny)},
            **fields,
        )

    return apply


@pytest.fixture
def node_ip() -> str:
    address = _detect_local_node_ipv4()
    if not address:
        pytest.skip("run on a compute node or set SDK_E2E_NODE_IP to the test host's reachable IP")
    return address


def test_global_deny_overrides_sandbox_allow_and_respects_deny_enabled(
    apply_policy, sandboxes, node_ip, e2e_config
) -> None:
    deny = [f"{node_ip}/32"]
    apply_policy(deny=deny, deny_enabled=True)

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

        # A global deny blocks even when sandbox allow_out explicitly grants the target.
        _assert_tcp_blocked(sb_allow, node_ip, port_a, e2e_config.probe_timeout)
        _assert_tcp_blocked(sb_allow, node_ip, port_b, e2e_config.probe_timeout)
        _assert_tcp_blocked(sb_deny, node_ip, port_a, e2e_config.probe_timeout)

        # Turning deny_enabled=false empties global_egress while keeping sandbox policy active.
        apply_policy(deny=deny, deny_enabled=False)
        _assert_tcp_ok(sb_allow, node_ip, port_a, e2e_config.probe_timeout)
        _assert_tcp_ok(sb_allow, node_ip, port_b, e2e_config.probe_timeout)
        _assert_tcp_blocked(sb_deny, node_ip, port_a, e2e_config.probe_timeout)

        # Clearing deny_out with deny_enabled=true also permits sandbox-allowed targets.
        apply_policy(deny=[], deny_enabled=True)
        _assert_tcp_ok(sb_allow, node_ip, port_a, e2e_config.probe_timeout)
        _assert_tcp_blocked(sb_deny, node_ip, port_b, e2e_config.probe_timeout)


@pytest.mark.parametrize("policy", [
    {"deny_enabled": True},
    {"deny_enabled": True, "deny_out": None},
    {"deny_enabled": True, "deny_out": []},
    None,
], ids=["omitted-list", "null-list", "empty-list", "removed-policy"])
def test_global_deny_cleared_on_running_sandbox(
    policy, local_policy, apply_policy, sandboxes, node_ip, e2e_config
) -> None:
    with _local_tcp_listener() as port:
        apply_policy(deny=[f"{node_ip}/32"])
        sb = sandboxes.create(
            allow_internet_access=False,
            network={"allow_out": [f"{node_ip}:{port}:tcp"]},
        )
        _assert_tcp_blocked(sb, node_ip, port, e2e_config.probe_timeout)
        local_policy.apply(global_egress_policy=policy)
        _assert_tcp_ok(sb, node_ip, port, e2e_config.probe_timeout)


def test_invalid_reload_preserves_last_valid_policy(
    local_policy, apply_policy, sandboxes, node_ip
) -> None:
    from local_config import _active_global_egress

    with _local_tcp_listener() as port:
        apply_policy()
        sb = sandboxes.create(allow_internet_access=True)
        _assert_tcp_ok(sb, node_ip, port)
        deny = f"{node_ip}/32"
        apply_policy(deny=[deny])
        before = _active_global_egress()
        local_policy.set_fields(
            global_egress_policy={"deny_enabled": True, "deny_out": ["not-a-cidr"]},
            operator_allow_out=[f"{node_ip}:{port}:tcp"],
            default_dns_servers=[],
        )
        # A single matching read could precede reload. Observe a full file check.
        deadline = time.monotonic() + 12
        while time.monotonic() < deadline:
            assert _active_global_egress() == before
            time.sleep(0.5)
        _assert_tcp_blocked(sb, node_ip, port)
        apply_policy(operator_allow_out=[])
        _assert_tcp_ok(sb, node_ip, port)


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


def test_operator_cidr_longest_prefix_and_deny_tie(apply_policy, sandboxes, node_ip) -> None:
    host = f"{node_ip}/32"
    subnet = str(ipaddress.IPv4Network(f"{node_ip}/24", strict=False))
    with _local_tcp_listener() as port:
        apply_policy(deny=[subnet], operator_allow_out=[host])
        sb = sandboxes.create(allow_internet_access=False)
        _assert_tcp_ok(sb, node_ip, port)
        apply_policy(deny=[host])
        _assert_tcp_blocked(sb, node_ip, port)
        apply_policy(deny=[host], operator_allow_out=[subnet])
        _assert_tcp_blocked(sb, node_ip, port)
        apply_policy()
        _assert_tcp_ok(sb, node_ip, port)


def test_operator_grants_on_hot_reload_update_and_l7(
    local_policy, apply_policy, sandboxes, node_ip
) -> None:
    from cubesandbox import Action, Match, Rule

    with _local_tcp_listener() as port, _local_tcp_listener() as other:
        host = f"{node_ip}/32"
        apply_policy(operator_allow_out=[host])
        existing = sandboxes.create(allow_internet_access=False)
        _assert_tcp_ok(existing, node_ip, other)

        # Narrow only the node grant. Existing sandbox rows stay until a policy install.
        local_policy.apply(operator_allow_out=[f"{host}:{port}:tcp"])
        _assert_tcp_ok(existing, node_ip, other)
        fresh = sandboxes.create(allow_internet_access=False)
        _assert_tcp_ok(fresh, node_ip, port)
        _assert_tcp_blocked(fresh, node_ip, other)
        # The /56 skips a /32 deny for one port; the old CIDR cannot bypass it.
        apply_policy(deny=[host])
        _assert_tcp_ok(existing, node_ip, port)
        _assert_tcp_blocked(existing, node_ip, other)
        apply_policy()
        _assert_tcp_ok(existing, node_ip, other)
        existing.update_network({"allow_internet_access": False, "deny_out": ["0.0.0.0/0"]})
        _assert_tcp_ok(existing, node_ip, port)
        _assert_tcp_blocked(existing, node_ip, other)

        apply_policy(deny=[host])
        request = f"""python3 - <<'PY'
import http.client
c = http.client.HTTPConnection("{node_ip}", {port}, timeout=5)
c.request("GET", "/")
print(c.getresponse().status)
PY"""
        assert _run_cmd(existing, request) == "200"
        existing.update_network({
            "allow_internet_access": False,
            "rules": [Rule(
                name="reject",
                match=Match(host=node_ip, port=port, scheme="http"),
                action=Action(allow=False),
            )],
        })
        assert _run_cmd(existing, request) == "403"


def test_udp_and_tcp_blocked_by_global_deny(apply_policy, sandboxes, node_ip):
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
        sb = sandboxes.create(allow_internet_access=True)
        _assert_tcp_ok(sb, node_ip, port)
        assert _run_cmd(sb, udp) == "egress", f"UDP echo baseline failed at {node_ip}:{port}"

        deny = [f"{node_ip}/32"]
        apply_policy(deny=deny)
        _assert_tcp_blocked(sb, node_ip, port)
        assert _run_cmd(sb, udp) == "timeout"

        apply_policy(deny=deny, operator_allow_out=[f"{node_ip}:{port}:udp"])
        assert _run_cmd(sb, udp) == "egress"
        _assert_tcp_blocked(sb, node_ip, port)

        apply_policy(deny=[])
        _assert_tcp_ok(sb, node_ip, port)
        assert _run_cmd(sb, udp) == "egress"


def test_icmp_echo_blocked_by_global_deny(apply_policy, sandboxes, node_ip):
    apply_policy()
    sb = sandboxes.create(allow_internet_access=True)
    if "-e " not in _run_cmd(sb, "ping -h 2>&1 || true"):
        pytest.skip("ICMP case requires iputils ping with -e (echo identifier)")
    # Reuse the echo identifier. Exit 1 means no reply; errors (2) must fail.
    ping = f"ping -n -e 24154 -c 1 -W 2 {node_ip} >/dev/null; echo $?"
    assert _run_cmd(sb, ping) == "0"
    apply_policy(deny=[f"{node_ip}/32"])
    assert _run_cmd(sb, ping) == "1"
    apply_policy(deny=[f"{node_ip}/32"], operator_allow_out=[f"{node_ip}:icmp"])
    assert _run_cmd(sb, ping) == "0"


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


def _check_flow(sb, host, port, steps):
    """Request on one socket after each change, never infer survival from silence."""
    work = _run_cmd(sb, "mktemp -d")
    sb.files.write(f"{work}/hold.py", _FLOW_HOLDER)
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
def default_dns(apply_policy, sandboxes):
    """Clear global denies and verify the template's baseline resolver."""
    apply_policy()
    control = sandboxes.create(allow_internet_access=True)
    servers = _resolvers(control)
    _resolve(control, servers, phase="internet-enabled baseline with global denies cleared")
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


def _udp_dns_a(sb, resolver: str, name: str = "dns.google") -> str:
    """Resolve *name* at one resolver and return the first A record."""
    labels = b"".join(bytes([len(part)]) + part.encode() for part in name.split(".")) + b"\x00"
    result = _run_cmd(sb, f"""python3 - <<'PY'
import socket, struct
name = {labels!r}
with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
    s.settimeout(2)
    s.connect(("{resolver}", 53))
    s.send(struct.pack("!6H", 42, 0x0100, 1, 0, 0, 0) + name + b"\\x00\\x01\\x00\\x01")
    try:
        response = s.recv(4096)
    except socket.timeout:
        print("timeout")
        raise SystemExit
ident, flags, questions, answers = struct.unpack("!4H", response[:8])
assert ident == 42 and flags & 0x8000 and not flags & 15 and questions == 1 and answers > 0
off = 12
while response[off]:
    off += 1 + response[off]
off += 5
for _ in range(answers):
    if response[off] & 0xC0 == 0xC0:
        off += 2
    else:
        while response[off]:
            off += 1 + response[off]
        off += 1
    rtype, _, _, rdlen = struct.unpack("!HHIH", response[off:off+10])
    off += 10
    if rtype == 1 and rdlen == 4:
        print(socket.inet_ntoa(response[off:off+4]))
        break
    off += rdlen
else:
    print("FAILED: no A record")
PY""")
    if result == "timeout" or result.startswith("FAILED:"):
        pytest.fail(f"expected {name} A record from {resolver}, got {result!r}")
    return str(ipaddress.IPv4Address(result))


def _unauthorized_resolver(servers: list[str], sb) -> str:
    override = os.environ.get("GLOBAL_EGRESS_UNAUTHORIZED_DNS", "").strip()
    candidates = [override] if override else ["1.1.1.1", "8.8.8.8", "9.9.9.9"]
    for resolver in candidates:
        if resolver in servers:
            continue
        ipaddress.IPv4Address(resolver)
        if _udp_dns(sb, resolver) == "resolved":
            return resolver
    pytest.skip(
        "no unauthorized resolver answered dns.google; set GLOBAL_EGRESS_UNAUTHORIZED_DNS"
    )


def test_unauthorized_resolver_does_not_learn_when_ip_check_is_on(
    default_dns, apply_policy, local_policy, sandboxes
) -> None:
    apply_policy()
    control = sandboxes.create(allow_internet_access=True)
    unauthorized = _unauthorized_resolver(default_dns, control)
    policy = {"allow_out": ["dns.google", f"{unauthorized}/32"]}

    local_policy.apply_dns_learn_check(True)
    allowed = sandboxes.create(
        allow_internet_access=False, network={"allow_out": ["dns.google"]}
    )
    authorized_ip = _resolve(allowed, default_dns, phase="platform DNS still learns with the switch on")
    _assert_tcp_ok(allowed, authorized_ip, 443)

    blocked = sandboxes.create(allow_internet_access=False, network=policy)
    learned_ip = _udp_dns_a(blocked, unauthorized)
    # /32 restores UDP/53, but the switch requires a static /56 to learn.
    _assert_tcp_blocked(blocked, learned_ip, 443)

    local_policy.apply_dns_learn_check(False)
    learned = sandboxes.create(allow_internet_access=False, network=policy)
    legacy_ip = _udp_dns_a(learned, unauthorized)
    _assert_tcp_ok(learned, legacy_ip, 443)


def test_offline_default_dns_gated_by_domain_rules_and_learning(
    default_dns, apply_policy, sandboxes
) -> None:
    apply_policy()
    sb = sandboxes.create(allow_internet_access=False)
    servers = _resolvers(sb)
    assert servers == default_dns, "offline sandbox and DNS baseline use different resolvers"
    # Pure offline sandbox without domain rules does not open UDP/TCP 53.
    _resolve(sb, servers, phase="pure offline sandbox blocks DNS without domain rules", blocked=True)
    # Adding a domain rule folds the recorded resolver into allow_out_v3.
    sb.update_network({"allow_internet_access": False, "allow_out": ["dns.google"]})
    learned = _resolve(sb, servers, phase="sandbox default DNS enabled when domain rule added")
    _assert_tcp_ok(sb, learned, 443)
    # Removing domain rules revokes both the learned IP and implicit DNS access.
    sb.update_network({"allow_internet_access": False})
    _resolve(sb, servers, phase="domain rule removed, DNS revoked again", blocked=True)
    _assert_tcp_blocked(sb, learned, 443)


def test_default_dns_skip_tracks_node_config_and_requires_domain_rule(
    default_dns, local_policy, apply_policy, sandboxes
) -> None:
    resolver = default_dns[0]
    apply_policy(deny=[f"{resolver}/32"])
    sb = sandboxes.create(allow_internet_access=False, network={"allow_out": ["dns.google"]})
    assert _resolvers(sb) == default_dns
    assert _udp_dns(sb, resolver) == "resolved"
    _assert_tcp_ok(sb, resolver, 53)

    # The recorded sandbox grant remains, but its global skip disappears immediately.
    local_policy.apply(default_dns_servers=[])
    assert _udp_dns(sb, resolver) == "timeout"
    _assert_tcp_blocked(sb, resolver, 53)
    local_policy.apply(default_dns_servers=default_dns)
    assert _udp_dns(sb, resolver) == "resolved"
    _assert_tcp_ok(sb, resolver, 53)

    # The node skip alone must not grant an offline sandbox DNS access.
    sb.update_network({"allow_internet_access": False})
    assert _udp_dns(sb, resolver) == "timeout"
    _assert_tcp_blocked(sb, resolver, 53)


@pytest.fixture
def custom_dns(sandboxes):
    template = os.environ.get("CUBE_CUSTOM_DNS_TEMPLATE_ID", "").strip()
    if not template:
        pytest.skip("set CUBE_CUSTOM_DNS_TEMPLATE_ID to a template with explicit DNS")
    sb = sandboxes.create(
        template_id=template,
        allow_internet_access=False,
        network={"allow_out": ["dns.google"]},
    )
    return sb, _resolvers(sb)[0]


def _assert_dns_survives_domain_replacement(sb, resolver: str) -> None:
    assert _udp_dns(sb, resolver) == "resolved"
    _assert_tcp_ok(sb, resolver, 53)
    sb.update_network({"allow_internet_access": False, "allow_out": ["dns.google"], "deny_out": ["0.0.0.0/0"]})
    assert _udp_dns(sb, resolver) == "resolved"
    _assert_tcp_ok(sb, resolver, 53)


def test_custom_dns_gated_by_domain_rules_on_replacement(apply_policy, custom_dns) -> None:
    apply_policy()
    sb, resolver = custom_dns
    _assert_dns_survives_domain_replacement(sb, resolver)
    sb.update_network({"allow_internet_access": False, "deny_out": ["0.0.0.0/0"]})
    assert _udp_dns(sb, resolver) == "timeout"
    _assert_tcp_blocked(sb, resolver, 53)


@pytest.mark.skipif(
    not os.environ.get("GLOBAL_EGRESS_LEGACY_SANDBOX_ID"),
    reason="requires a disposable pre-upgrade sandbox with a recorded IPv4 resolver",
)
def test_pre_upgrade_dns_survives_network_replacement(apply_policy, sandboxes) -> None:
    from cubesandbox import Sandbox

    apply_policy()
    sb = Sandbox.connect(os.environ["GLOBAL_EGRESS_LEGACY_SANDBOX_ID"], config=sandboxes.config)
    _assert_dns_survives_domain_replacement(sb, _resolvers(sb)[0])


def test_custom_dns_never_creates_global_skip(apply_policy, custom_dns, local_policy) -> None:
    sb, resolver = custom_dns
    # Isolate the tenant resolver even if the node originally listed the same IP.
    apply_policy(default_dns_servers=[])
    assert _udp_dns(sb, resolver) == "resolved"
    _assert_tcp_ok(sb, resolver, 53)
    apply_policy(deny=[f"{resolver}/32"])
    assert _udp_dns(sb, resolver) == "timeout"
    _assert_tcp_blocked(sb, resolver, 53)
    local_policy.apply(default_dns_servers=[resolver])
    assert _udp_dns(sb, resolver) == "resolved"
    _assert_tcp_ok(sb, resolver, 53)


def test_eight_static_ports_coexist_with_explicit_dns(apply_policy, custom_dns) -> None:
    sb, resolver = custom_dns
    apply_policy()
    targets = [f"{resolver}:{port}:tcp" for port in range(8001, 8009)]
    sb.update_network({"allow_internet_access": False, "allow_out": ["dns.google", *targets]})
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
    apply_policy()
    # Positive control: verify the port is actually listening when explicitly allowed.
    sb.update_network({"allow_internet_access": False, "allow_out": ["dns.google", f"{resolver}:{port}:tcp"]})
    _assert_tcp_ok(sb, resolver, port)
    sb.update_network({"allow_internet_access": False, "allow_out": ["dns.google"]})
    _assert_tcp_blocked(sb, resolver, port)
    _assert_tcp_ok(sb, resolver, 53)
