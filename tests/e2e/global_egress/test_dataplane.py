# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Live dataplane E2E tests for the node-local global egress denylist.

Exercises the complete stack end-to-end:
Cubelet dynamicconf/conf.yaml hot-reload ->
CubeVS eBPF global_deny_out -> real sandbox traffic.
"""

from __future__ import annotations

import ipaddress
import json
import os
import re
import socketserver
import ssl
import subprocess
import threading
import time
from collections.abc import Iterator
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import pytest
import yaml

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
        marker = self.headers.get("X-Cube-GE-Probe", "")
        body = f"ok:{marker}" if marker else "ok"
        data = body.encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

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
    """Apply node-local global_egress_policy directly via Cubelet dynamicconf/conf.yaml."""
    def apply(*, deny=(), deny_enabled: bool = True):
        local_policy.apply({"deny_enabled": deny_enabled, "deny_out": list(deny)})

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
        # Exercise both live ports after eight other static grants.
        ports = [*range(8001, 8009), port_a, port_b]
        sb_allow = sandboxes.create(
            allow_internet_access=False,
            network={"allow_out": [f"{node_ip}:{port}:tcp" for port in ports]},
        )
        sb_deny = sandboxes.create(
            allow_internet_access=False,
            network={"deny_out": ["0.0.0.0/0"]},
        )

        # global_deny_out blocks even when sandbox allow_out explicitly grants the target.
        _assert_tcp_blocked(sb_allow, node_ip, port_a, e2e_config.probe_timeout)
        _assert_tcp_blocked(sb_allow, node_ip, port_b, e2e_config.probe_timeout)
        _assert_tcp_blocked(sb_deny, node_ip, port_a, e2e_config.probe_timeout)

        # Turning deny_enabled=false disables global_deny_out while keeping sandbox policy active.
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
        local_policy.apply(policy)
        _assert_tcp_ok(sb, node_ip, port, e2e_config.probe_timeout)


def test_invalid_reload_preserves_last_valid_policy(
    local_policy, apply_policy, sandboxes, node_ip
) -> None:
    from local_config import _active_deny

    with _local_tcp_listener() as port:
        apply_policy()
        sb = sandboxes.create(allow_internet_access=True)
        _assert_tcp_ok(sb, node_ip, port)
        deny = f"{node_ip}/32"
        apply_policy(deny=[deny])
        local_policy.set_field("global_egress_policy", {
            "deny_enabled": True, "deny_out": ["not-a-cidr"],
        })
        # A single matching read could precede reload. Observe a full file check.
        deadline = time.monotonic() + 12
        while time.monotonic() < deadline:
            assert _active_deny() == {deny}
            time.sleep(0.5)
        _assert_tcp_blocked(sb, node_ip, port)
        apply_policy()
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


@pytest.mark.skipif(
    not os.environ.get("GLOBAL_EGRESS_RESTART_HOOK"),
    reason="requires an isolated node and a Cubelet restart/readiness hook",
)
def test_operator_grants_on_restart_update_and_l7(
    local_policy, apply_policy, sandboxes, node_ip
) -> None:
    from cubesandbox import Action, Match, Rule

    def restart():
        subprocess.run([os.environ["GLOBAL_EGRESS_RESTART_HOOK"]], check=True, timeout=120)

    baseline = local_policy.snapshot()
    with _local_tcp_listener() as port, _local_tcp_listener() as other:
        try:
            apply_policy()
            local_policy.set_field("operator_allow_out", [f"{node_ip}/32"])
            restart()
            existing = sandboxes.create(allow_internet_access=False, timeout=600)
            _assert_tcp_ok(existing, node_ip, port)
            _assert_tcp_ok(existing, node_ip, other)

            local_policy.set_field("operator_allow_out", [f"{node_ip}:{port}:tcp"])
            restart()
            # Recovery retains the old CIDR. Only a policy install uses the new list.
            _assert_tcp_ok(existing, node_ip, other)
            # Operator grants are node-local, not caller policy carried by a snapshot.
            assert not (existing.get_info().get("network") or {}).get("allowOut")
            clone, = existing.clone(1)
            sandboxes.created.append(clone)
            _assert_tcp_ok(clone, node_ip, port)
            _assert_tcp_blocked(clone, node_ip, other)
            fresh = sandboxes.create(allow_internet_access=False)
            _assert_tcp_ok(fresh, node_ip, port)
            _assert_tcp_blocked(fresh, node_ip, other)
            existing.update_network({"allow_internet_access": False, "deny_out": ["0.0.0.0/0"]})
            _assert_tcp_ok(existing, node_ip, port)
            _assert_tcp_blocked(existing, node_ip, other)

            apply_policy(deny=[f"{node_ip}/32"])
            _assert_tcp_blocked(existing, node_ip, port)
            apply_policy()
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
        finally:
            local_policy.write_bytes_atomic(baseline)
            restart()
            local_policy.wait_for_policy(
                yaml.safe_load(baseline)["common"].get("global_egress_policy")
            )


@pytest.fixture
def recovery_origins(node_ip, tmp_path):
    cert, key = tmp_path / "origin.pem", tmp_path / "origin.key"
    subprocess.run([
        "openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
        "-subj", "/CN=*.example.test", "-addext", "subjectAltName=DNS:*.example.test",
        "-keyout", key, "-out", cert,
    ], check=True, capture_output=True, timeout=30)
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(cert, key)
    origin = ThreadingHTTPServer((node_ip, 0), _OkHandler)
    # Let request threads handle the handshake so shutdown never waits on a client.
    origin.socket = tls.wrap_socket(origin.socket, server_side=True, do_handshake_on_connect=False)
    with _serve(origin) as https_port, _local_tcp_listener() as port:
        yield port, https_port, cert.read_text()


@pytest.mark.skipif(
    not os.environ.get("GLOBAL_EGRESS_RECOVERY_HOOK"),
    reason="requires an isolated compute node and a policy recovery hook",
)
def test_policy_recovery_and_clone(sandboxes, node_ip, recovery_origins) -> None:
    """A failed replacement must not reach bootstrap, the TAP or subsequent clones."""
    import httpx
    from cubesandbox import ApiError

    hook = os.environ["GLOBAL_EGRESS_RECOVERY_HOOK"]
    state_dir = Path(os.getenv("CUBELET_NETWORK_STATE_DIR", "/dev/shm/cubelet/network-runtime/state"))
    admin = os.getenv("CUBE_EGRESS_ADMIN_URL", "http://127.0.0.1:9091").rstrip("/")
    dump = os.getenv("CUBE_EGRESS_BOOTSTRAP_URL", "http://127.0.0.1:9998/v1/policies/dump")
    hosts = ("before.example.test", "after.example.test")
    port, https_port, ca = recovery_origins
    # The extra port switches from an IP grant to an HTTP steering entry.
    old = [f"{hosts[0]}:{https_port}:https", f"{node_ip}:{port}:tcp"]
    new = [f"{hosts[1]}:{https_port}:https", f"{hosts[1]}:{port}:http"]
    parent = sandboxes.create(allow_internet_access=False, network={"allow_out": old}, timeout=600)
    replacement = {"allow_internet_access": False, "allow_out": new}

    def control(action):
        subprocess.run([hook, action, parent.sandbox_id], check=True, timeout=120)

    def check_state(sb, grants, offline):
        info = sb.get_info()
        assert info["allowInternetAccess"] is False
        assert sorted(info["network"]["allowOut"]) == sorted(grants)
        path, = state_dir.glob(f"*/{sb.sandbox_id}.success.json")
        saved = json.loads(path.read_text())
        cfg = saved["cubeNetworkConfig"]
        assert saved["sandboxID"] == sb.sandbox_id and cfg["allowInternetAccess"] is False
        assert sorted(g for g in cfg["allowOut"] if not g.endswith((":53:tcp", ":53:udp"))) == sorted(grants)
        ip, rev, digest = saved["sandboxIP"], saved["policyRevision"], saved["policyDigest"]
        assert rev > 0 and digest
        published = httpx.get(dump, trust_env=False).raise_for_status().json()["policies"][ip]
        assert (published["policy_id"], published["revision"], published["digest"]) == (
            sb.sandbox_id, rev, digest
        )
        if not offline:
            proxy = httpx.get(f"{admin}/admin/v1/policies/{ip}", trust_env=False).raise_for_status().json()
            for prefix in ("", "stream_"):
                assert proxy[prefix + "policy_id"] == sb.sandbox_id
                assert proxy[prefix + "revision"] == rev
                assert proxy[prefix + "digest"] == digest
        maps = json.loads(subprocess.check_output([
            "cubevsmapdump", "-compact", "-map", "allow_out_v3", "-ifindex", str(saved["tapIfIndex"]),
        ], text=True, timeout=10))["maps"]
        tap, = maps["allow_out_v3"]
        steered = {
            (p["port"], p["scheme"]) for e in tap["entries"]
            if e["l7_sentinel"] and e["l7_required"] for p in e["ports"]
        }
        expected = {(https_port, "https")}
        if grants == new:
            expected.add((port, "http"))
        assert steered == expected
        return ip, rev, digest

    def check(sb, grants, *, offline=False):
        version = check_state(sb, grants, offline)
        # Use the same destination throughout. Verify the real origin's certificate
        # and body; a resolver error or a timeout is not proof of a policy denial.
        output = _run_cmd(sb, f"""python3 - <<'PY'
import http.client, ssl
ctx = ssl.create_default_context(cadata={ca!r})
for name in {hosts!r}:
    for port in {[port] if offline else [port, https_port]!r}:
        conn = http.client.HTTPConnection({node_ip!r}, port, timeout=4)
        conn.connect()
        if port == {https_port}:
            try:
                conn.sock = ctx.wrap_socket(conn.sock, server_hostname=name)
            except (ConnectionResetError, ssl.SSLEOFError):
                print("denied")
                continue
        conn.request("GET", "/", headers={{"Host": f"{{name}}:{{port}}"}})
        res = conn.getresponse()
        if res.status == 200:
            assert res.read() == b"ok"
        print(res.status)
        conn.close()
PY""")
        if offline:
            assert output.splitlines() == ["200", "200"]
        elif grants == new:
            assert output.splitlines() == ["403", "denied", "200", "200"]
        else:
            assert output.splitlines() == ["200", "200", "200", "denied"]
        return version

    def check_clone(grants, digest):
        child, = parent.clone(1)
        sandboxes.created.append(child)
        assert check(child, grants)[2] == digest
        return child

    boot = _run_cmd(parent, "cat /proc/sys/kernel/random/boot_id")
    initial = check(parent, old)
    try:
        control("stop-egress")
        with pytest.raises(ApiError) as exc:
            parent.update_network(replacement)
        assert exc.value.status_code == 500
        assert check(parent, old, offline=True) == initial
    finally:
        control("start-egress")
    assert check(parent, old) == initial
    control("restart-cubelet")
    assert check(parent, old) == initial
    assert _run_cmd(parent, "cat /proc/sys/kernel/random/boot_id") == boot
    first = check_clone(old, initial[2])
    parent.update_network(replacement)
    revised = check(parent, new)
    assert revised[:2] == (initial[0], initial[1] + 1) and revised[2] != initial[2]
    check_clone(new, revised[2])
    parent.update_network(replacement)
    assert check(parent, new) == revised
    assert _run_cmd(parent, "cat /proc/sys/kernel/random/boot_id") == boot
    assert check(first, old)[2] == initial[2]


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
    apply_policy(deny=[])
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
    """Clear global_deny_out and verify the template's baseline resolver."""
    apply_policy()
    control = sandboxes.create(allow_internet_access=True)
    servers = _resolvers(control)
    _resolve(control, servers, phase="internet-enabled baseline with global_deny_out cleared")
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


def test_offline_default_dns_gated_by_domain_rules(
    default_dns, apply_policy, sandboxes
) -> None:
    apply_policy()
    sb = sandboxes.create(allow_internet_access=False)
    servers = _resolvers(sb)
    assert servers == default_dns, "offline sandbox and DNS baseline use different resolvers"
    # Pure offline sandbox without domain rules does not open UDP/TCP 53.
    _resolve(sb, servers, phase="pure offline sandbox blocks DNS without domain rules", blocked=True)
    _assert_tcp_blocked(sb, servers[0], 53)
    # Adding a domain rule folds the recorded resolver into allow_out_v3.
    https_host = "example.com"
    sb.update_network({"allow_internet_access": False, "allow_out": [https_host]})
    _resolve(sb, servers, phase="domain rule enables DNS")
    assert _udp_dns(sb, servers[0]) == "resolved"
    _assert_tcp_ok(sb, servers[0], 53)
    # A TCP connection alone only proves the proxy is listening. Send
    # SNI and check that the domain grant reaches the upstream service.
    # Use the guest's actual HTTPS peer for the revocation check, not the DNS probe target.
    peer_ip, status = _run_cmd(sb, f"""python3 - <<'PY'
import http.client
conn = http.client.HTTPSConnection({https_host!r}, timeout=8)
conn.request("GET", "/")
peer_ip = conn.sock.getpeername()[0]
print(peer_ip, conn.getresponse().status)
conn.close()
PY""").split()
    assert 200 <= int(status) < 400, f"{https_host} returned {status!r}"
    sb.update_network({"allow_internet_access": False})
    _resolve(sb, servers, phase="domain rule removed, DNS revoked again", blocked=True)
    _assert_tcp_blocked(sb, servers[0], 53)
    _assert_tcp_blocked(sb, str(ipaddress.IPv4Address(peer_ip)), 443)


def test_global_deny_overrides_default_dns(default_dns, apply_policy, sandboxes):
    apply_policy()
    sb = sandboxes.create(allow_internet_access=False, network={"allow_out": ["dns.google"]})
    servers = _resolvers(sb)
    assert servers == default_dns
    _resolve(sb, servers, phase="platform DNS reachable before applying global deny")
    _assert_tcp_ok(sb, servers[0], 53)
    deny_dns = [f"{ip}/32" for ip in servers]
    apply_policy(deny=deny_dns)
    _resolve(sb, servers, phase="globally denied platform DNS", blocked=True)
    _assert_tcp_blocked(sb, servers[0], 53)
    apply_policy(deny=[])
    destination = _resolve(sb, servers, phase="platform DNS restored after clearing global deny")
    _assert_tcp_ok(sb, servers[0], 53)
    # This checks connectivity to the steered port, not upstream authorization.
    _assert_tcp_ok(sb, destination, 443)


def test_implicit_dns_grant_preserves_l7_domain_deny(default_dns, apply_policy, sandboxes):
    from cubesandbox import Action, Match, Rule

    apply_policy()
    rule = Rule(
        name="deny_dns_google", match=Match(host="dns.google", scheme="http", port=80),
        action=Action(allow=False),
    )
    sb = sandboxes.create(allow_internet_access=False, network={"rules": [rule]})
    servers = _resolvers(sb)
    assert servers == default_dns
    _resolve(sb, servers, phase="implicit DNS grant for L7 domain")
    result = _run_cmd(sb, _http_probe("http://dns.google/"))
    assert result.startswith("STATUS:403:"), result


@pytest.fixture
def custom_dns_template():
    template = os.environ.get("CUBE_CUSTOM_DNS_TEMPLATE_ID", "").strip()
    if not template:
        pytest.skip("set CUBE_CUSTOM_DNS_TEMPLATE_ID to a template with explicit DNS")
    return template


@pytest.fixture
def custom_dns(sandboxes, custom_dns_template):
    sb = sandboxes.create(
        template_id=custom_dns_template,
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


def test_global_deny_overrides_custom_dns(apply_policy, custom_dns) -> None:
    sb, resolver = custom_dns
    apply_policy()
    assert _udp_dns(sb, resolver) == "resolved"
    _assert_tcp_ok(sb, resolver, 53)
    apply_policy(deny=[f"{resolver}/32"])
    assert _udp_dns(sb, resolver) == "timeout"
    _assert_tcp_blocked(sb, resolver, 53)


def test_eight_static_ports_coexist_with_explicit_dns(
    apply_policy, sandboxes, custom_dns_template
) -> None:
    apply_policy()
    # The custom resolver must be recorded even when the initial IP-only
    # policy does not need it. Adding a scoped domain must activate it.
    sb = sandboxes.create(
        template_id=custom_dns_template, allow_internet_access=False,
        network={"allow_out": ["203.0.113.10"]},
    )
    resolver = _resolvers(sb)[0]
    assert _udp_dns(sb, resolver) == "timeout"
    _assert_tcp_blocked(sb, resolver, 53)
    targets = [f"{resolver}:{port}:tcp" for port in range(8001, 8009)]
    sb.update_network({"allow_internet_access": False, "allow_out": ["dns.google:443:https", *targets]})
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
    # A TCP connect to a steered port only reaches the proxy listener.
    domain = "dns.google:80:http" if port == 443 else "dns.google:443:https"
    # Positive control: verify the port is actually listening when explicitly allowed.
    sb.update_network({"allow_internet_access": False, "allow_out": [domain, f"{resolver}:{port}:tcp"]})
    _assert_tcp_ok(sb, resolver, port)
    sb.update_network({"allow_internet_access": False, "allow_out": [domain]})
    _assert_tcp_blocked(sb, resolver, port)
    _assert_tcp_ok(sb, resolver, 53)


def _http_probe(url: str, timeout: int = 8) -> str:
    return (
        "python3 - <<'PY'\n"
        "import urllib.error, urllib.request\n"
        f"url = {url!r}\n"
        f"timeout = {timeout!r}\n"
        "try:\n"
        "    with urllib.request.urlopen(url, timeout=timeout) as resp:\n"
        "        body = resp.read().decode('utf-8', errors='replace')\n"
        "        print(f'STATUS:{resp.status}:{body}')\n"
        "except urllib.error.HTTPError as exc:\n"
        "    print(f'STATUS:{exc.code}:')\n"
        "except Exception as exc:\n"
        "    print(f'ERROR:{type(exc).__name__}:{exc}')\n"
        "PY"
    )


def test_steered_http_injects_until_global_deny(
    apply_policy, sandboxes, node_ip, e2e_config
) -> None:
    apply_policy()
    marker = "cube-ge-l7-marker"
    with _local_tcp_listener() as http_port:
        sb = sandboxes.create(
            allow_internet_access=False,
            network={
                "rules": [
                    {
                        "name": "allow_node_http_l7",
                        "match": {"scheme": "http", "host": node_ip, "port": http_port},
                        "action": {
                            "allow": True,
                            "inject": [{"header": "X-Cube-GE-Probe", "secret": marker}],
                        },
                    }
                ]
            },
        )
        url = f"http://{node_ip}:{http_port}/"
        injected = _run_cmd(sb, _http_probe(url, e2e_config.probe_timeout))
        assert injected == f"STATUS:200:ok:{marker}", (
            f"expected CubeEgress to inject on {url}, got {injected!r}"
        )

        deny = [f"{node_ip}/32"]
        apply_policy(deny=deny, deny_enabled=True)
        blocked = _run_cmd(sb, _http_probe(url, e2e_config.probe_timeout))
        assert blocked.startswith(("ERROR:", "STATUS:403:")), (
            f"expected {url} blocked while deny_enabled, got {blocked!r}"
        )

        apply_policy(deny=[])
        restored = _run_cmd(sb, _http_probe(url, e2e_config.probe_timeout))
        assert restored == f"STATUS:200:ok:{marker}"
