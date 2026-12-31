# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""E2E tests for the template create-from-image ``hosts`` option.

``hosts`` entries are written to ``/etc/hosts`` by Cubelet when a sandbox
starts; they are never baked into the rootfs, so two templates can share one
rootfs artifact and still render different ``/etc/hosts`` files.

The cases cover three things:
  * the aliases reach the sandbox and resolve locally,
  * an invalid entry is rejected at submission (before a build job exists),
  * two templates sharing one rootfs artifact keep independent aliases.

Each case builds at least one template, so they are throttled through
``template_build_slot`` like the other live template-build cases.
"""

from __future__ import annotations

import time

import pytest
from cubesandbox import Config, Sandbox, Template
from cubesandbox._exceptions import ApiError, TemplateNotFoundError

from cases.templates.test_alias import DEFAULT_IMAGE
from framework.build_throttle import template_build_slot
from framework.capabilities import (
    NETWORK_ALLOW_DENY,
    NETWORK_DNS_ALLOW,
    require_capabilities,
)
from framework.lifecycle import (
    MIN_DATA_PLANE_PROBE_TIMEOUT,
    wait_until_sandbox_data_plane_ready,
)
from framework.network_probe import (
    TCP_TARGET_IP,
    TCP_TARGET_PORT,
    assert_tcp_blocked,
    assert_tcp_reachable,
    tcp_probe_command,
)
from framework.parallel import scale_timeout_for_xdist

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.templates,
    pytest.mark.p1,
]

DEFAULT_WRITABLE_LAYER_SIZE = "1G"
_SANDBOX_TTL_SECONDS = 120

# Annotation stamped on the stored create request with the built artifact id.
_ARTIFACT_ID_ANNOTATION = "cube.master.rootfs.artifact.id"


def _require_cubesandbox(sdk_backend):
    if sdk_backend != "cubesandbox":
        pytest.skip("template operations only support cubesandbox backend")


def _cfg(sdk_e2e_config) -> Config:
    return Config(api_url=sdk_e2e_config.cube_api_url)


def _wait_for_ready(template_id: str, config: Config):
    timeout = scale_timeout_for_xdist(300)
    deadline = time.time() + timeout
    info = None
    while time.time() < deadline:
        try:
            info = Template.get(template_id, config=config)
            if info.status == "READY":
                return info
            if info.status == "FAILED":
                pytest.fail(
                    f"template {template_id} build failed; "
                    f"last_error={info.last_error!r}"
                )
        except TemplateNotFoundError:
            pass
        time.sleep(2)
    pytest.fail(
        f"template {template_id} did not reach READY within {timeout}s; "
        f"last_status={getattr(info, 'status', None)!r}"
    )


def _delete_template(template_id: str, config: Config) -> None:
    deadline = time.time() + 180
    while time.time() < deadline:
        try:
            Template.delete(template_id, config=config)
            return
        except TemplateNotFoundError:
            return
        except ApiError as exc:
            if "attempt is already in progress" in str(exc):
                time.sleep(5)
                continue
            raise
    # Leaving a template behind would silently leak a rootfs artifact, so
    # surface the stuck delete instead of returning as if it had succeeded.
    pytest.fail(
        f"template {template_id} could not be deleted within 180s; "
        "a delete attempt is still in progress"
    )


def _kill(sandbox) -> None:
    try:
        sandbox.kill()
    except Exception:
        pass
    finally:
        try:
            sandbox.close()
        except Exception:
            pass


def _read_etc_hosts(
    sandbox: Sandbox, *, sandbox_ttl: int = _SANDBOX_TTL_SECONDS
) -> str:
    """Read ``/etc/hosts`` within one budget shorter than the sandbox TTL."""
    operation_budget = min(float(sandbox_ttl) - 5.0, scale_timeout_for_xdist(90))
    if operation_budget <= 1.0:
        raise ValueError("sandbox_ttl must exceed 6 seconds to budget readiness and /etc/hosts read")
    deadline = time.monotonic() + operation_budget
    read_reserve = min(30.0, max(1.0, operation_budget / 4.0))
    readiness_timeout = operation_budget - read_reserve
    wait_until_sandbox_data_plane_ready(
        sandbox,
        timeout=readiness_timeout,
        command_timeout=min(10.0, readiness_timeout),
    )
    remaining = deadline - time.monotonic()
    if remaining < MIN_DATA_PLANE_PROBE_TIMEOUT:
        raise AssertionError("sandbox TTL budget expired before reading /etc/hosts")
    result = sandbox.commands.run("cat /etc/hosts", timeout=min(30.0, remaining))
    assert result.exit_code == 0, (
        f"reading /etc/hosts failed (exit={result.exit_code})\n"
        f"stdout={result.stdout!r}\nstderr={result.stderr!r}"
    )
    return result.stdout


def _build_with_hosts(cfg: Config, hosts, *, label: str) -> str:
    with template_build_slot(label=label):
        job = Template.build(
            image=DEFAULT_IMAGE,
            writable_layer_size=DEFAULT_WRITABLE_LAYER_SIZE,
            hosts=hosts,
            config=cfg,
        )
        _wait_for_ready(job.template_id, cfg)
    return job.template_id


def _artifact_id(cfg: Config, template_id: str) -> str:
    detail = Template.get(template_id, config=cfg)
    annotations = (detail.create_request or {}).get("annotations") or {}
    artifact_id = annotations.get(_ARTIFACT_ID_ANNOTATION)
    assert artifact_id, f"no artifact id on {template_id}: {annotations}"
    return artifact_id


def test_template_hosts_land_in_sandbox_etc_hosts(sdk_backend, sdk_e2e_config):
    """Aliases from ``hosts`` reach /etc/hosts and resolve inside the sandbox."""
    _require_cubesandbox(sdk_backend)
    cfg = _cfg(sdk_e2e_config)
    template_id = None
    sandbox = None
    try:
        template_id = _build_with_hosts(
            cfg,
            [
                {"ip": "10.0.0.8", "hostnames": ["registry.internal", "git.internal"]},
                {"ip": "10.0.0.9", "hostnames": ["mirror.internal"]},
            ],
            label="hosts_basic",
        )

        sandbox = Sandbox.create(
            template=template_id, timeout=_SANDBOX_TTL_SECONDS, config=cfg
        )
        hosts = _read_etc_hosts(sandbox)
        assert "10.0.0.8 registry.internal" in hosts, hosts
        assert "10.0.0.8 git.internal" in hosts, hosts
        assert "10.0.0.9 mirror.internal" in hosts, hosts

        # The names must resolve to the configured addresses inside the guest.
        # Assert on the resolver output itself: a fallback to `cat /etc/hosts`
        # would pass even if nothing resolved.
        resolved = sandbox.commands.run("getent hosts registry.internal", timeout=30)
        assert resolved.exit_code == 0, (
            f"registry.internal did not resolve: {resolved.stderr!r}"
        )
        assert "10.0.0.8" in resolved.stdout, resolved.stdout

        via_python = sandbox.commands.run(
            "python3 -c \"import socket;"
            "print(socket.gethostbyname('mirror.internal'))\"",
            timeout=30,
        )
        assert via_python.exit_code == 0, (
            f"mirror.internal did not resolve: {via_python.stderr!r}"
        )
        assert via_python.stdout.strip() == "10.0.0.9", via_python.stdout
    finally:
        if sandbox is not None:
            _kill(sandbox)
        if template_id:
            _delete_template(template_id, cfg)


def test_template_hosts_are_rejected_at_submission(sdk_backend, sdk_e2e_config):
    """An invalid entry fails at submission, so no build job is created.

    CubeAPI does not validate ``hosts`` itself: it forwards the list and
    CubeMaster, which owns the single rule, rejects it before creating a job.
    The client still sees 400.
    """
    _require_cubesandbox(sdk_backend)
    cfg = _cfg(sdk_e2e_config)
    for hosts in (
        [{"ip": "not-an-ip", "hostnames": ["registry.internal"]}],
        [{"ip": "10.0.0.8", "hostnames": []}],
        # A bare line break is what the old checks missed: it has no space, tab
        # or colon, so the entry used to pass and inject a second /etc/hosts
        # line with an attacker-chosen address.
        [{"ip": "10.0.0.8", "hostnames": ["registry.internal\n10.0.0.9"]}],
        [{"ip": "10.0.0.8", "hostnames": ["registry.internal\r10.0.0.9"]}],
        [{"ip": "10.0.0.8", "hostnames": ["registry.internal\x00"]}],
        [{"ip": "10.0.0.8", "hostnames": ["registry.internal #comment"]}],
        [{"ip": "10.0.0.8", "hostnames": ["registry internal"]}],
        [{"ip": "10.0.0.8", "hostnames": ["registry:internal"]}],
    ):
        with pytest.raises(ApiError) as exc:
            Template.build(
                image=DEFAULT_IMAGE,
                writable_layer_size=DEFAULT_WRITABLE_LAYER_SIZE,
                hosts=hosts,
                config=cfg,
            )
        assert exc.value.status_code == 400, (hosts, exc.value.status_code)


def test_template_hosts_survive_a_shared_rootfs_artifact(
    sdk_backend, sdk_e2e_config
):
    """Two templates sharing one rootfs artifact keep independent aliases.

    ``hosts`` is a runtime input: it is not baked into the rootfs and does not
    change ``template_spec_fingerprint``, so both templates reuse the first
    build's artifact. Each sandbox must still render only its own aliases.
    """
    _require_cubesandbox(sdk_backend)
    cfg = _cfg(sdk_e2e_config)
    template_ids: list[str] = []
    sandboxes = []
    try:
        first = _build_with_hosts(
            cfg,
            [{"ip": "10.0.0.8", "hostnames": ["registry.internal"]}],
            label="hosts_shared_a",
        )
        template_ids.append(first)
        second = _build_with_hosts(
            cfg,
            [{"ip": "10.0.0.9", "hostnames": ["mirror.internal"]}],
            label="hosts_shared_b",
        )
        template_ids.append(second)

        assert _artifact_id(cfg, first) == _artifact_id(cfg, second), (
            "the two templates must share one rootfs artifact for this case "
            "to be meaningful"
        )

        for template_id, expect, unexpected in (
            (first, "10.0.0.8 registry.internal", "mirror.internal"),
            (second, "10.0.0.9 mirror.internal", "registry.internal"),
        ):
            sandbox = Sandbox.create(
                template=template_id, timeout=_SANDBOX_TTL_SECONDS, config=cfg
            )
            sandboxes.append(sandbox)
            hosts = _read_etc_hosts(sandbox)
            assert expect in hosts, hosts
            assert unexpected not in hosts, hosts
    finally:
        for sandbox in sandboxes:
            _kill(sandbox)
        for template_id in template_ids:
            _delete_template(template_id, cfg)


@pytest.mark.network
@pytest.mark.requires_internet
@pytest.mark.requires_capability(NETWORK_ALLOW_DENY)
@pytest.mark.requires_capability(NETWORK_DNS_ALLOW)
def test_template_hosts_skip_dns_learning_under_deny_all(
    sdk_backend, sdk_e2e_config
):
    """``/etc/hosts`` resolves locally without DNS, so domain allow_out never learns it.

    With ``allow_internet_access=False`` and ``allow_out=["alias.internal"]``,
    resolving ``alias.internal`` hits ``/etc/hosts`` locally and bypasses the
    DNS query path CubeVS learns from, so connecting to ``alias.internal`` stays
    blocked until the literal IP is allowed.
    """
    _require_cubesandbox(sdk_backend)
    require_capabilities(sdk_backend, NETWORK_ALLOW_DENY, NETWORK_DNS_ALLOW)
    cfg = _cfg(sdk_e2e_config)
    alias = "alias.internal"
    template_id = None
    sandbox_domain = None
    sandbox_ip = None
    try:
        template_id = _build_with_hosts(
            cfg,
            [{"ip": TCP_TARGET_IP, "hostnames": [alias]}],
            label="hosts_skip_dns_learning",
        )

        sandbox_domain = Sandbox.create(
            template=template_id,
            timeout=_SANDBOX_TTL_SECONDS,
            allow_internet_access=False,
            network={"allow_out": [alias], "deny_out": ["0.0.0.0/0"]},
            config=cfg,
        )
        hosts = _read_etc_hosts(sandbox_domain)
        assert f"{TCP_TARGET_IP} {alias}" in hosts, hosts

        resolved = sandbox_domain.commands.run(
            f"python3 -c \"import socket; print(socket.gethostbyname({alias!r}))\"",
            timeout=sdk_e2e_config.command_timeout,
        )
        assert resolved.exit_code == 0, (
            f"{alias} did not resolve locally: {resolved.stderr!r}"
        )
        assert resolved.stdout.strip() == TCP_TARGET_IP, resolved.stdout

        blocked = sandbox_domain.commands.run(
            tcp_probe_command(
                alias,
                port=TCP_TARGET_PORT,
                timeout=sdk_e2e_config.network_probe_timeout,
            ),
            timeout=sdk_e2e_config.command_timeout,
        )
        assert_tcp_blocked(blocked, alias, TCP_TARGET_PORT)

        _kill(sandbox_domain)
        sandbox_domain = None

        sandbox_ip = Sandbox.create(
            template=template_id,
            timeout=_SANDBOX_TTL_SECONDS,
            allow_internet_access=False,
            network={"allow_out": [TCP_TARGET_IP], "deny_out": ["0.0.0.0/0"]},
            config=cfg,
        )
        hosts_ip = _read_etc_hosts(sandbox_ip)
        assert f"{TCP_TARGET_IP} {alias}" in hosts_ip, hosts_ip

        reachable = sandbox_ip.commands.run(
            tcp_probe_command(
                alias,
                port=TCP_TARGET_PORT,
                timeout=sdk_e2e_config.network_probe_timeout,
            ),
            timeout=sdk_e2e_config.command_timeout,
        )
        assert_tcp_reachable(reachable, alias, TCP_TARGET_PORT)
    finally:
        if sandbox_domain is not None:
            _kill(sandbox_domain)
        if sandbox_ip is not None:
            _kill(sandbox_ip)
        if template_id:
            _delete_template(template_id, cfg)
