# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""In-place egress policy updates on a running sandbox.

What separates these cases from cases/network/test_policy.py: there the policy is
fixed at create time, so only the initial verdict is under test. Here the policy
changes under a live VM, which adds two things worth proving — new connections
follow the new policy, and connections that already exist are re-evaluated rather
than grandfathered.
"""

from __future__ import annotations

import ipaddress
import os
import time
from concurrent.futures import ThreadPoolExecutor

import pytest
from framework.assertions import assert_command_ok
from framework.capabilities import (
    NETWORK_ALLOW_DENY,
    NETWORK_DNS_ALLOW,
    NETWORK_DYNAMIC_UPDATE,
    NETWORK_L7_EGRESS,
    PAUSE_RESUME,
    ROLLBACK_CLONE,
)
from framework.l7_egress import (
    DOMAIN_PORT,
    DOMAIN_SCHEME,
    L7_HTTP_TIMEOUT,
    MITM_CA_CN,
    assert_domain_blocked,
    domain_grant,
    domain_url,
    http_json_command,
    l7_command_timeout,
)
from framework.lifecycle import (
    wait_until_data_plane_ready,
    wait_until_paused,
    wait_until_running,
)
from framework.network_probe import (
    ALTERNATE_TCP_TARGET_IP,
    TCP_TARGET_IP,
    assert_tcp_blocked,
    assert_tcp_reachable,
    require_conclusive_flow_outcome,
    start_established_flow,
    tcp_probe_command,
    wait_established_flow_outcome,
)

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.network,
    pytest.mark.p1,
    pytest.mark.requires_internet,
    pytest.mark.requires_capability(NETWORK_DYNAMIC_UPDATE),
]


ALLOWED_DOMAIN = os.environ.get("SDK_E2E_DNS_ALLOW_DOMAIN", "example.com")
DNS_ALTERNATE_DOMAIN = os.environ.get("SDK_E2E_DNS_ALLOW_ALTERNATE_DOMAIN", "example.org")
ALLOWED_GRANT = domain_grant(ALLOWED_DOMAIN)
ALTERNATE_GRANT = domain_grant(DNS_ALTERNATE_DOMAIN)


def _assert_domain_reachable(sdk_sandbox, sdk_e2e_config, host: str) -> None:
    timeout = max(sdk_e2e_config.network_probe_timeout, L7_HTTP_TIMEOUT)
    result = sdk_sandbox.run_command(
        http_json_command(
            domain_url(host),
            headers={"User-Agent": "curl/8.0"},
            timeout=timeout,
            attempts=3,
        ),
        timeout=l7_command_timeout(sdk_e2e_config.command_timeout, request_timeout=timeout),
    )
    assert_command_ok(result)
    first_line = result.stdout.splitlines()[0] if result.stdout else ""
    assert first_line.startswith("STATUS:"), (
        f"{domain_url(host)} should succeed; "
        f"stdout={result.stdout[:300]!r} stderr={result.stderr[:200]!r}"
    )
    status = int(first_line.split(":", 1)[1])
    assert status != 403 and status < 500, (
        f"{domain_url(host)} returned unexpected status {status}; "
        f"stdout={result.stdout[:300]!r}"
    )


def probe(sdk_sandbox, sdk_e2e_config, target: str, port: int | None = None):
    kwargs = {"timeout": sdk_e2e_config.network_probe_timeout}
    if port is not None:
        kwargs["port"] = port
    return sdk_sandbox.run_command(
        tcp_probe_command(target, **kwargs),
        timeout=sdk_e2e_config.command_timeout,
    )


@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.sandbox_create_options(allow_internet_access=False)
def test_update_grants_new_destination(sdk_sandbox, sdk_e2e_config):
    """A destination blocked at create time becomes reachable after an update."""
    assert_tcp_blocked(probe(sdk_sandbox, sdk_e2e_config, TCP_TARGET_IP), TCP_TARGET_IP)

    sdk_sandbox.update_network(
        network={"allow_out": [TCP_TARGET_IP], "allow_internet_access": False}
    )

    assert_tcp_reachable(probe(sdk_sandbox, sdk_e2e_config, TCP_TARGET_IP), TCP_TARGET_IP)


@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={"allow_out": [TCP_TARGET_IP]},
)
def test_update_revokes_destination_for_new_connections(sdk_sandbox, sdk_e2e_config):
    """Dropping a target from the allow list blocks subsequent connections."""
    assert_tcp_reachable(probe(sdk_sandbox, sdk_e2e_config, TCP_TARGET_IP), TCP_TARGET_IP)

    # Keep deny-all but omit allow_out to revoke the grant.
    sdk_sandbox.update_network(network={"allow_internet_access": False})

    assert_tcp_blocked(probe(sdk_sandbox, sdk_e2e_config, TCP_TARGET_IP), TCP_TARGET_IP)

    # A truly empty replacement also clears the implicit deny-all.
    sdk_sandbox.update_network(network={})
    assert_tcp_reachable(probe(sdk_sandbox, sdk_e2e_config, TCP_TARGET_IP), TCP_TARGET_IP)


@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={"allow_out": [TCP_TARGET_IP]},
)
def test_update_swaps_allowed_destination(sdk_sandbox, sdk_e2e_config):
    """Replacing the allow list moves access rather than accumulating it."""
    sdk_sandbox.update_network(
        network={"allow_out": [ALTERNATE_TCP_TARGET_IP], "allow_internet_access": False}
    )

    assert_tcp_reachable(
        probe(sdk_sandbox, sdk_e2e_config, ALTERNATE_TCP_TARGET_IP),
        ALTERNATE_TCP_TARGET_IP,
    )
    assert_tcp_blocked(probe(sdk_sandbox, sdk_e2e_config, TCP_TARGET_IP), TCP_TARGET_IP)


@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={"allow_out": [TCP_TARGET_IP]},
)
def test_update_tears_down_established_connection(sdk_sandbox, sdk_e2e_config):
    """The differentiating case: a revoked connection dies instead of surviving.

    Without datapath re-evaluation an established flow keeps its create-time
    verdict, so revocation would only apply to future connections and an already
    open channel would stay usable indefinitely.
    """
    if not start_established_flow(
        sdk_sandbox,
        TCP_TARGET_IP,
        command_timeout=sdk_e2e_config.command_timeout,
    ):
        pytest.skip(f"could not establish a connection to {TCP_TARGET_IP} to hold open")

    sdk_sandbox.update_network(network={"allow_internet_access": False})

    outcome = require_conclusive_flow_outcome(
        wait_established_flow_outcome(
            sdk_sandbox,
            command_timeout=sdk_e2e_config.command_timeout,
        ),
        TCP_TARGET_IP,
    )
    assert outcome == "RESET", (
        f"established connection to {TCP_TARGET_IP} survived after its policy was "
        f"revoked; holder reported {outcome!r}"
    )


@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={"allow_out": [TCP_TARGET_IP]},
)
def test_update_preserves_still_allowed_established_connection(
    sdk_sandbox,
    sdk_e2e_config,
):
    """The other half: an update must not disturb flows it still permits.

    Re-evaluating every flow on every update is only safe if unchanged verdicts
    are left alone. Without this case a datapath that simply killed all sessions
    on any update would pass the revocation test above.
    """
    if not start_established_flow(
        sdk_sandbox,
        TCP_TARGET_IP,
        command_timeout=sdk_e2e_config.command_timeout,
    ):
        pytest.skip(f"could not establish a connection to {TCP_TARGET_IP} to hold open")

    # Still allows TCP_TARGET_IP; only widens the policy with a second target.
    sdk_sandbox.update_network(
        network={"allow_out": [TCP_TARGET_IP, ALTERNATE_TCP_TARGET_IP], "allow_internet_access": False}
    )

    outcome = require_conclusive_flow_outcome(
        wait_established_flow_outcome(
            sdk_sandbox,
            command_timeout=sdk_e2e_config.command_timeout,
        ),
        TCP_TARGET_IP,
    )
    assert outcome == "ALIVE", (
        "an update that still permits this destination tore down its established "
        f"connection; holder reported {outcome!r}"
    )


@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={"allow_out": ["dns.google"]},
)
def test_update_keeps_dns_working_for_domain_policy(sdk_sandbox, sdk_e2e_config):
    """Updating a domain policy must not withdraw resolver access along with it.

    The resolver CIDRs are injected by the runtime when domain rules are
    present, not authored by the caller, so an update carrying only user
    targets could silently drop them and black-hole every domain rule it just
    installed.
    """
    sdk_sandbox.update_network(
        network={"allow_out": ["dns.google", "one.one.one.one"], "allow_internet_access": False}
    )

    result = sdk_sandbox.run_command(
        "getent hosts dns.google >/dev/null && echo RESOLVED || echo UNRESOLVED",
        timeout=sdk_e2e_config.command_timeout,
    )
    assert_command_ok(result)
    assert result.stdout.strip() == "RESOLVED", (
        "DNS resolution failed after the domain policy update; check the guest "
        f"resolver and its TCP/UDP 53 grants. stdout={result.stdout!r}"
    )


@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.requires_capability(NETWORK_DNS_ALLOW)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={
        "allow_out": [ALLOWED_GRANT],
        "deny_out": ["0.0.0.0/0"],
    },
)
def test_update_revokes_removed_domain_grants(sdk_sandbox, sdk_e2e_config):
    """Updating domain allow_out immediately revokes dropped domains in CubeEgress and CubeVS.

    First swaps the allowed domain to a different domain (keeping the port
    steered to CubeEgress so the revocation is proven at CubeEgress's live
    policy store), then clears all domains and confirms port steering is
    removed as well.
    """
    _assert_domain_reachable(sdk_sandbox, sdk_e2e_config, ALLOWED_DOMAIN)

    # Swap to a different domain so the port remains steered while the old
    # domain is dropped from CubeEgress's policy store.
    sdk_sandbox.update_network(
        network={
            "allow_out": [ALTERNATE_GRANT],
            "deny_out": ["0.0.0.0/0"],
            "allow_internet_access": False,
        }
    )

    assert_domain_blocked(sdk_sandbox, sdk_e2e_config, ALLOWED_DOMAIN, DOMAIN_PORT, scheme=DOMAIN_SCHEME)
    _assert_domain_reachable(sdk_sandbox, sdk_e2e_config, DNS_ALTERNATE_DOMAIN)

    # Resolve before removing the final domain: the replacement also revokes
    # implicit DNS. A name lookup failure cannot prove steering was removed.
    resolved = sdk_sandbox.run_command(
        f"python3 - <<'PY'\nimport socket\nprint(socket.gethostbyname({DNS_ALTERNATE_DOMAIN!r}))\nPY",
        timeout=sdk_e2e_config.command_timeout,
    )
    assert_command_ok(resolved)
    destination = str(ipaddress.IPv4Address(resolved.stdout.strip()))
    sdk_sandbox.update_network(
        network={"deny_out": ["0.0.0.0/0"], "allow_internet_access": False}
    )

    assert_tcp_blocked(
        probe(sdk_sandbox, sdk_e2e_config, destination, DOMAIN_PORT),
        destination,
        DOMAIN_PORT,
    )


@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.requires_capability(NETWORK_DNS_ALLOW)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={"allow_out": [ALLOWED_DOMAIN, DNS_ALTERNATE_DOMAIN]},
)
def test_update_revokes_only_removed_https_connection(sdk_sandbox, sdk_e2e_config):
    """Revoke one idle passthrough connection while reusing the other on TCP/443."""
    assert ALLOWED_DOMAIN != DNS_ALTERNATE_DOMAIN
    ready = "/tmp/sdk-e2e-https-ready"
    holder = f"""python3 - <<'PY'
import http.client, ssl
from pathlib import Path

def check(conn):
    original = conn.sock
    conn.request("HEAD", "/")
    response = conn.getresponse()
    response.read()
    assert 200 <= response.status < 400, (conn.host, response.status)
    assert original is not None and conn.sock is original, (conn.host, "not persistent")

def connect(host):
    conn = http.client.HTTPSConnection(host, timeout={L7_HTTP_TIMEOUT}, context=ssl.create_default_context())
    conn.connect()
    assert {MITM_CA_CN!r} not in str(conn.sock.getpeercert()["issuer"]), "unexpected MITM"
    check(conn)
    return conn

revoked = connect({ALLOWED_DOMAIN!r})
retained = connect({DNS_ALTERNATE_DOMAIN!r})
Path({ready!r}).touch()
# Do not send another request on the revoked stream to trigger a lazy close.
revoked.sock.settimeout(5)
try:
    assert revoked.sock.recv(1) == b"", "unexpected data on idle connection"
except ConnectionResetError:
    pass
check(retained)
print("REVOKED_AND_REUSED")
PY"""
    timeout = l7_command_timeout(sdk_e2e_config.command_timeout, attempts=2)
    with ThreadPoolExecutor(max_workers=1) as executor:
        held = executor.submit(sdk_sandbox.run_command, holder, timeout=timeout)
        updated = False
        deadline = time.monotonic() + timeout
        while not held.done() and time.monotonic() < deadline:
            state = sdk_sandbox.run_command(f"test -f {ready} && echo READY || echo WAIT")
            assert_command_ok(state)
            if state.stdout.strip() == "READY" and not held.done():
                sdk_sandbox.update_network(
                    network={"allow_internet_access": False, "allow_out": [DNS_ALTERNATE_DOMAIN]}
                )
                updated = True
                break
            time.sleep(0.2)
        result = held.result()
    assert_command_ok(result)
    assert updated and result.stdout.strip() == "REVOKED_AND_REUSED", result.stdout
    assert_domain_blocked(sdk_sandbox, sdk_e2e_config, ALLOWED_DOMAIN, 443)


@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.requires_capability(NETWORK_DNS_ALLOW)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={
        "allow_out": [ALLOWED_GRANT],
        "deny_out": ["0.0.0.0/0"],
    },
)
def test_update_preserves_unchanged_domain_grant(
    sdk_sandbox,
    sdk_e2e_config,
):
    """An update that keeps a domain grant preserves access to that domain."""
    _assert_domain_reachable(sdk_sandbox, sdk_e2e_config, ALLOWED_DOMAIN)

    # Still names the domain; only widens the policy with an unrelated IP target.
    sdk_sandbox.update_network(
        network={
            "allow_out": [ALLOWED_GRANT, ALTERNATE_TCP_TARGET_IP],
            "deny_out": ["0.0.0.0/0"],
            "allow_internet_access": False,
        }
    )

    _assert_domain_reachable(sdk_sandbox, sdk_e2e_config, ALLOWED_DOMAIN)


@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.requires_capability(ROLLBACK_CLONE)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={"allow_out": [TCP_TARGET_IP]},
)
def test_clone_after_update_inherits_the_new_policy(sdk_sandbox, sdk_e2e_config):
    """A clone must carry the policy the sandbox has now, not the one it was born with.

    Clone is a snapshot plus a create from that snapshot, and the create replays
    the spec Master has stored. So this also covers read-your-writes: the update
    returns only after the spec is written, and the snapshot here is taken
    immediately afterwards.
    """
    sdk_sandbox.update_network(
        network={"allow_out": [ALTERNATE_TCP_TARGET_IP], "allow_internet_access": False}
    )

    clones = sdk_sandbox.clone(1)
    try:
        clone = clones[0]
        assert_tcp_reachable(
            probe(clone, sdk_e2e_config, ALTERNATE_TCP_TARGET_IP),
            ALTERNATE_TCP_TARGET_IP,
        )
        assert_tcp_blocked(probe(clone, sdk_e2e_config, TCP_TARGET_IP), TCP_TARGET_IP)
    finally:
        for clone in clones:
            clone.kill()


@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.requires_capability(ROLLBACK_CLONE)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={"allow_out": [TCP_TARGET_IP, ALTERNATE_TCP_TARGET_IP]},
)
def test_clone_after_tightening_update_is_not_more_permissive(sdk_sandbox, sdk_e2e_config):
    """The dangerous direction: a stale spec would hand the clone wider access.

    If Master's spec lagged behind the node, a clone of a sandbox whose policy was
    just narrowed would come up with the older, broader allow list — a silent
    privilege escalation for every descendant of that sandbox.
    """
    sdk_sandbox.update_network(
        network={"allow_out": [TCP_TARGET_IP], "allow_internet_access": False}
    )

    clones = sdk_sandbox.clone(1)
    try:
        clone = clones[0]
        assert_tcp_blocked(
            probe(clone, sdk_e2e_config, ALTERNATE_TCP_TARGET_IP),
            ALTERNATE_TCP_TARGET_IP,
        )
        assert_tcp_reachable(probe(clone, sdk_e2e_config, TCP_TARGET_IP), TCP_TARGET_IP)
    finally:
        for clone in clones:
            clone.kill()


@pytest.mark.requires_capability(NETWORK_DNS_ALLOW)
@pytest.mark.requires_capability(NETWORK_L7_EGRESS)
@pytest.mark.requires_capability(ROLLBACK_CLONE)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={"allow_out": [ALLOWED_GRANT, ALTERNATE_GRANT]},
)
def test_clone_inherits_domain_rule_and_clears_it_on_replacement(sdk_sandbox, sdk_e2e_config):
    """An exact deny beats the identical grant until the rule is removed."""
    policy = {"allow_internet_access": False, "allow_out": [ALLOWED_GRANT, ALTERNATE_GRANT]}
    rule = {
        "name": "deny_exact",
        "match": {"host": ALLOWED_DOMAIN, "port": DOMAIN_PORT, "scheme": DOMAIN_SCHEME},
        "action": {"allow": False},
    }
    sdk_sandbox.update_network(network={**policy, "rules": [rule]})
    clone, = sdk_sandbox.clone(1)
    try:
        info = clone.info().raw
        assert info["allowInternetAccess"] is False
        assert info["network"]["rulesPresent"] is True
        assert set(info["network"]["allowOut"]) == set(policy["allow_out"])
        _assert_domain_reachable(clone, sdk_e2e_config, DNS_ALTERNATE_DOMAIN)
        assert_domain_blocked(clone, sdk_e2e_config, ALLOWED_DOMAIN, DOMAIN_PORT, scheme=DOMAIN_SCHEME)
        clone.update_network(network=policy)
        _assert_domain_reachable(clone, sdk_e2e_config, ALLOWED_DOMAIN)
    finally:
        clone.kill()


@pytest.mark.requires_capability(PAUSE_RESUME)
@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={"allow_out": [TCP_TARGET_IP]},
)
def test_update_survives_pause_resume(sdk_sandbox, sdk_e2e_config):
    """Resume must restore the updated policy, not the create-time one.

    Pause packages the sandbox from Cubelet's own store rather than from the
    network runtime's state file, so an update has to reach that store too or the
    policy silently reverts on resume.
    """
    sdk_sandbox.update_network(
        network={"allow_out": [ALTERNATE_TCP_TARGET_IP], "allow_internet_access": False}
    )

    sdk_sandbox.pause(timeout=sdk_e2e_config.default_timeout)
    wait_until_paused(sdk_sandbox, timeout=sdk_e2e_config.default_timeout)
    resumed = sdk_sandbox.resume_or_connect(timeout=sdk_e2e_config.default_timeout)
    try:
        wait_until_running(resumed, timeout=sdk_e2e_config.default_timeout)
        wait_until_data_plane_ready(
            resumed,
            timeout=sdk_e2e_config.default_timeout,
            command_timeout=sdk_e2e_config.command_timeout,
        )
        assert_tcp_reachable(
            probe(resumed, sdk_e2e_config, ALTERNATE_TCP_TARGET_IP),
            ALTERNATE_TCP_TARGET_IP,
        )
        assert_tcp_blocked(probe(resumed, sdk_e2e_config, TCP_TARGET_IP), TCP_TARGET_IP)
    finally:
        resumed.close()


@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.sandbox_create_options(allow_internet_access=False)
def test_repeated_updates_converge(sdk_sandbox, sdk_e2e_config):
    """Replaying updates is safe: the control plane diffs against live state.

    Guards the incremental map programming — a diff that leaked or double-freed
    entries would drift after a few rounds instead of landing on the same policy.
    """
    for _ in range(3):
        sdk_sandbox.update_network(
            network={"allow_out": [TCP_TARGET_IP], "allow_internet_access": False}
        )
        sdk_sandbox.update_network(
            network={"allow_out": [ALTERNATE_TCP_TARGET_IP], "allow_internet_access": False}
        )

    assert_tcp_reachable(
        probe(sdk_sandbox, sdk_e2e_config, ALTERNATE_TCP_TARGET_IP),
        ALTERNATE_TCP_TARGET_IP,
    )
    assert_tcp_blocked(probe(sdk_sandbox, sdk_e2e_config, TCP_TARGET_IP), TCP_TARGET_IP)
