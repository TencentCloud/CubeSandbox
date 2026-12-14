# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Sandbox-to-sandbox data-plane access (CubeSandbox only).

Pytest counterparts of the quickstart demos
``examples/code-sandbox-quickstart/sandbox-curl-sandbox.py`` and
``sandbox-port-mapping.py``:

- CubeProxy Host routing: sandbox A curls an HTTP service in sandbox B
  through CubeProxy, pinning ``<port>-<sandboxID>.<domain>`` to the proxy
  node IP with ``curl --resolve`` (no wildcard DNS inside the sandbox).
- Node host-port mapping: B is created from a module-provisioned template
  exposing SERVICE_PORT, CubeVS DNATs ``nodeIP:hostPort`` into B, and A curls
  the endpoint resolved by the SDK's exposed-port query. When A and B land on the
  same node the traffic is SNATed in ``from_cube`` and looped back into the
  primary NIC ingress (hairpin); cross-node it traverses the wire. Either
  placement satisfies the same assertion, so no scheduling constraint is
  needed.
- Egress policy is not bypassed by hairpin: a deny-all sandbox A is rejected
  when curling ``nodeIP:hostPort``.
- Pause/resume (requires ``pause_resume``): a paused sandbox has no
  host-port endpoint (404) and publishes a new one on resume; a restricted
  sandbox keeps its traffic-token check across pause/resume; and once a paused
  sandbox's address is handed to a new sandbox, requests for the paused one
  never reach the new one.

All cases are scheduler-placement independent: B is always created from the
module-provisioned template that declares SERVICE_PORT, so the CubeProxy
route uniformly dials ``hostIP:hostPort`` on both same-node (via ``from_lo``)
and cross-node (via ``from_world``) paths, and the host-port mapping cases
exercise the same assertions across host-local, same-node hairpin, and
cross-node wire paths. No public internet is needed.
"""

from __future__ import annotations

import ipaddress
import json
import os
import re
import shlex
import socket
import time
from dataclasses import replace
from urllib.parse import urlparse

import pytest
import requests
from adapters import create_adapter_with_capacity_retry
from framework.assertions import assert_command_ok
from framework.auth import auth_headers
from framework.build_throttle import template_build_slot
from framework.capabilities import (
    NETWORK_SANDBOX_TO_SANDBOX,
    PAUSE_RESUME,
    require_capabilities,
)
from framework.cleanup import safe_kill
from framework.config import SdkE2EConfig
from framework.lifecycle import (
    wait_until_data_plane_ready,
    wait_until_paused,
    wait_until_running,
)
from framework.parallel import scale_timeout_for_xdist

SERVICE_PORT = int(os.environ.get("SDK_E2E_S2S_SERVICE_PORT", "8080"))
SERVICE_BODY = "hello-from-sandbox-b"
DEFAULT_TEMPLATE_IMAGE = (
    "cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest"
)
# Keep envd + Jupyter exposed so the image probe and normal SDK data-plane
# paths remain usable on sandboxes created from this template.
TEMPLATE_EXPOSED_PORTS = [49999, 49983, SERVICE_PORT]
TEMPLATE_READY_TIMEOUT = 300
CURL_DEADLINE_SECONDS = 30
ENDPOINT_QUERY_TIMEOUT_SECONDS = 60

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.network,
    pytest.mark.p1,
]


@pytest.fixture(autouse=True)
def _require_sandbox_to_sandbox(sdk_backend: str) -> None:
    """Gate every test here, including ones that create adapters directly
    (the marker-based gate in the sdk_sandbox fixture does not run for them).
    """
    require_capabilities(sdk_backend, NETWORK_SANDBOX_TO_SANDBOX)


def _template_image() -> str:
    return (
        os.environ.get("SDK_E2E_S2S_TEMPLATE_IMAGE")
        or os.environ.get("CUBE_TEMPLATE_E2E_IMAGE")
        or DEFAULT_TEMPLATE_IMAGE
    )


def _wait_for_template_ready(template_id: str, config, timeout: int | None = None):
    from cubesandbox import Template

    # Same-image builds serialize on CubeMaster's per-artifactID lock; widen
    # the budget for parallel (xdist) runs like test_mask_request_host does.
    if timeout is None:
        timeout = scale_timeout_for_xdist(TEMPLATE_READY_TIMEOUT)
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            info = Template.get(template_id, config=config)
            if info.status in ("READY", "FAILED"):
                return info
        except Exception:
            pass
        time.sleep(2)
    pytest.fail(f"template {template_id} did not reach READY within {timeout}s")


def _delete_template(template_id: str, config) -> None:
    from cubesandbox import Template
    from cubesandbox._exceptions import ApiError, TemplateNotFoundError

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


@pytest.fixture(scope="module")
def s2s_expose_template_id(pytestconfig: pytest.Config):
    """Build a template that exposes SERVICE_PORT for host-port mapping."""
    from cubesandbox import Config, Template

    base = SdkE2EConfig.from_env(
        backends=pytestconfig.getoption("--sdk-e2e-backends"),
        cube_api_url=pytestconfig.getoption("--cube-api-url"),
        cube_template_id=pytestconfig.getoption("--cube-template-id"),
    )
    if "cubesandbox" not in base.backends:
        yield None
        return

    sdk_config = Config(api_url=base.cube_api_url)
    created_id: str | None = None
    try:
        # Hold a build slot across build + READY wait so concurrent in-flight
        # template builds stay bounded regardless of the xdist worker count.
        with template_build_slot(label="sandbox_to_sandbox"):
            job = Template.build(
                image=_template_image(),
                writable_layer_size=os.environ.get(
                    "CUBE_TEMPLATE_E2E_WRITABLE_LAYER_SIZE", "1G"
                ),
                exposed_ports=TEMPLATE_EXPOSED_PORTS,
                probe_port=49999,
                config=sdk_config,
            )
            assert job.template_id.startswith("tpl-"), job.template_id
            created_id = job.template_id
            info = _wait_for_template_ready(created_id, sdk_config)
            assert info.status == "READY", (
                f"template {created_id} finished with status={info.status!r}"
            )
        yield created_id
    finally:
        if created_id is not None:
            try:
                _delete_template(created_id, sdk_config)
            except Exception:
                pass


def _create_sandbox(
    sdk_backend: str,
    sdk_e2e_config: SdkE2EConfig,
    request: pytest.FixtureRequest,
    *,
    template_id: str | None = None,
    create_options: dict | None = None,
):
    node_config = replace(
        sdk_e2e_config, cube_template_id=template_id or sdk_e2e_config.cube_template_id
    )
    if not node_config.cube_template_id:
        pytest.skip("CUBE_TEMPLATE_ID or --cube-template-id is required for SDK E2E")
    return create_adapter_with_capacity_retry(
        sdk_backend,
        node_config,
        metadata={
            "test_suite": "sdk_compat",
            "test_backend": sdk_backend,
            "test_case": request.node.name,
        },
        create_options=create_options,
    )


def _first_non_loopback_ipv4() -> str:
    # UDP "connect" picks the egress interface without sending traffic.
    # Correct only when the test runner is co-located with the CubeProxy node;
    # off-node runners must set CUBE_PROXY_NODE_IP explicitly.
    import socket

    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
        s.connect(("192.0.2.1", 80))  # TEST-NET-1, never actually sent
        return s.getsockname()[0]


def _proxy_node_ip(config: SdkE2EConfig) -> str:
    """CubeProxy IP address as seen from INSIDE a sandbox."""
    # A loopback CUBE_PROXY_NODE_IP is meaningful only for host-side clients
    # (e.g. test_mask_request_host); inside a sandbox it points at the sandbox
    # itself, so treat it as unset and fall through to derivation.
    candidate = config.cube_proxy_node_ip or ""
    if candidate in ("127.0.0.1", "localhost", "::1"):
        candidate = ""
    if not candidate:
        host = urlparse(config.cube_api_url).hostname or ""
        if host not in ("127.0.0.1", "localhost", "::1"):
            candidate = host
    if candidate:
        try:
            return str(ipaddress.ip_address(candidate))
        except ValueError:
            try:
                return socket.gethostbyname(candidate)
            except OSError:
                pytest.skip(
                    f"CubeProxy hostname {candidate!r} could not be resolved to "
                    "an IPv4 address for the sandbox egress allow-list"
                )
    # Same fallback as the quickstart scripts: a loopback API URL means the
    # runner is on the node itself, so its egress IP is the proxy address.
    try:
        return _first_non_loopback_ipv4()
    except OSError:
        pytest.skip(
            "CUBE_PROXY_NODE_IP is required: CUBE_API_URL is loopback and the "
            "node IP could not be derived (127.0.0.1 inside a sandbox points "
            "at the sandbox itself)"
        )


def _start_marker_http_server(
    sandbox, config: SdkE2EConfig, body: str = SERVICE_BODY, port: int = SERVICE_PORT
) -> None:
    www_dir = f"/tmp/s2s_www_{port}"
    result = sandbox.run_command(
        f"mkdir -p {www_dir} && echo '{body}' > {www_dir}/index.html",
        timeout=config.command_timeout,
    )
    assert_command_ok(result)
    # Detach stdio so the shell returns while the server keeps running until
    # the sandbox is destroyed (same pattern as test_mask_request_host).
    result = sandbox.run_command(
        f"nohup python3 -m http.server {port} --directory {www_dir} "
        f">/tmp/s2s_www_{port}.log 2>&1 </dev/null &",
        timeout=config.command_timeout,
    )
    assert_command_ok(result)


def _curl_probe(
    sandbox,
    config: SdkE2EConfig,
    url: str,
    *,
    resolve: tuple[str, int, str] | None = None,
    headers: tuple[str, ...] = (),
) -> tuple[int, str, str]:
    """Run curl inside the sandbox; returns (curl exit code, HTTP code, body).

    Never fails the command itself: the curl exit code is captured in stdout
    so callers can assert on refused/timeout outcomes. Do not pass secrets in
    ``headers`` to assertions that echo the command line.
    """
    parts = [
        "curl", "-sS", "--max-time", "10",
        "-o", "/tmp/s2s_body", "-w", "%{http_code}",
    ]
    if resolve is not None:
        host, port, ip = resolve
        parts += ["--resolve", f"{host}:{port}:{ip}"]
    for header in headers:
        parts += ["-H", header]
    parts.append(url)
    command = (
        f"out=$({' '.join(shlex.quote(p) for p in parts)} 2>/tmp/s2s_err); rc=$?; "
        "printf 'rc=%s code=%s\\n' \"$rc\" \"$out\"; cat /tmp/s2s_body; "
        "cat /tmp/s2s_err >&2"
    )
    result = sandbox.run_command(command, timeout=config.command_timeout)
    assert_command_ok(result)
    match = re.match(r"rc=(\d+) code=(\d*)\n", result.stdout)
    assert match, f"unexpected probe output: {result.stdout!r}"
    return int(match.group(1)), match.group(2), result.stdout[match.end():]


def _curl_until_ready(
    sandbox,
    config: SdkE2EConfig,
    url: str,
    *,
    expected_codes: tuple[str, ...] = ("200",),
    **kwargs,
) -> tuple[int, str, str]:
    """Retry while B's service is still coming up.

    Readiness is rc==0 AND an expected HTTP status: CubeProxy answers 502
    while B's server is still binding, so a bare rc==0 would race the
    service startup.
    """
    deadline = time.monotonic() + CURL_DEADLINE_SECONDS
    while True:
        probe = _curl_probe(sandbox, config, url, **kwargs)
        if probe[0] == 0 and probe[1] in expected_codes:
            return probe
        if time.monotonic() > deadline:
            raise AssertionError(
                f"curl to {url} did not yield {'/'.join(expected_codes)} "
                f"within {CURL_DEADLINE_SECONDS}s; "
                f"last rc={probe[0]} code={probe[1]!r} body={probe[2][:120]!r}"
            )
        time.sleep(1)


def _host_port_gate_closed(status_code, text: str) -> bool:
    """Recognize only CubeAPI's feature-gate 403, not an unrelated auth/gateway one."""
    return status_code == 403 and "CUBE_API_ALLOW_GET_HOST_PORT" in text


def _host_port_lookup_disabled(exc: Exception) -> bool:
    return _host_port_gate_closed(getattr(exc, "status_code", None), str(exc))


@pytest.fixture(scope="module")
def host_port_lookup_enabled(sdk_e2e_config: SdkE2EConfig) -> None:
    """Skip the cases that need the exposed-port lookup, once per module and
    before they build a template or create sandboxes.

    The gate answers before any sandbox lookup, so a made-up ID is enough to
    probe it. List this fixture first so it runs before s2s_expose_template_id.
    """
    if not sdk_e2e_config.cube_api_url:
        return
    try:
        resp = _exposed_port_raw(sdk_e2e_config, "sdk-e2e-host-port-gate-probe", SERVICE_PORT)
    except requests.RequestException:
        return  # let the case itself report the connectivity problem
    if _host_port_gate_closed(resp.status_code, resp.text):
        pytest.skip(
            "host-port endpoint lookup is disabled on this deployment; "
            "set CUBE_API_ALLOW_GET_HOST_PORT=true to run this case"
        )


def _wait_host_port_endpoint(sandbox_b, config: SdkE2EConfig) -> str:
    """Poll the SDK's exposed-port query until the endpoint appears.

    The endpoint is always the hostIP:hostPort form; same-node callers are
    served by CubeVS hairpin, so no caller override is needed.
    """
    deadline = time.monotonic() + ENDPOINT_QUERY_TIMEOUT_SECONDS
    last = "not queried"
    while time.monotonic() < deadline:
        try:
            endpoint = sandbox_b.get_exposed_port_endpoint(SERVICE_PORT)
            if endpoint:
                return endpoint
            last = "empty endpoint"
        except Exception as exc:  # mapping not programmed yet (404), etc.
            if _host_port_lookup_disabled(exc):
                # A deployment setting, not a failure: the lookup is off by
                # default and does not change while we poll.
                pytest.skip(
                    "host-port endpoint lookup is disabled on this deployment; "
                    f"set CUBE_API_ALLOW_GET_HOST_PORT=true to run this case ({exc})"
                )
            last = f"{type(exc).__name__}: {exc}"
        time.sleep(1)
    raise AssertionError(
        f"host-port endpoint for sandbox {sandbox_b.sandbox_id} port "
        f"{SERVICE_PORT} was not published within "
        f"{ENDPOINT_QUERY_TIMEOUT_SECONDS}s: {last}"
    )


def _sandbox_host_id(sandbox) -> str:
    """Return CubeAPI's clientID (the node that currently hosts the sandbox)."""
    info = sandbox.info()
    raw = getattr(info, "raw", info)
    return str(raw.get("clientID", "")).strip()


def test_cubeproxy_host_routing_between_sandboxes(
    sdk_backend, sdk_e2e_config, s2s_expose_template_id, request
):
    """A reaches B's HTTP service through CubeProxy Host-header routing."""
    if not s2s_expose_template_id:
        pytest.skip("CubeProxy cases require a CubeSandbox template build")
    proxy_ip = _proxy_node_ip(sdk_e2e_config)
    # The proxy node IP may fall inside the built-in always-denied private
    # ranges, so make this test independent of the deployment's address space.
    sandbox_a = _create_sandbox(
        sdk_backend,
        sdk_e2e_config,
        request,
        create_options={"network": {"allow_out": [proxy_ip]}},
    )
    try:
        # B carries SERVICE_PORT in --expose-port so the route also resolves
        # when A and B land on different nodes (CubeProxy's cross-host path
        # dials the host-port mapping, which only exists for declared ports).
        sandbox_b = _create_sandbox(
            sdk_backend, sdk_e2e_config, request, template_id=s2s_expose_template_id
        )
        try:
            _start_marker_http_server(sandbox_b, sdk_e2e_config)

            host = sandbox_b.get_host(SERVICE_PORT)
            url = f"http://{host}:{sdk_e2e_config.cube_proxy_port_http}/"
            rc, code, body = _curl_until_ready(
                sandbox_a,
                sdk_e2e_config,
                url,
                resolve=(host, sdk_e2e_config.cube_proxy_port_http, proxy_ip),
            )
            assert code == "200", (
                f"CubeProxy should route {host} to B's service; rc={rc} "
                f"code={code!r} body={body[:120]!r}"
            )
            assert SERVICE_BODY in body, (
                f"response should come from B's service; body={body[:120]!r}"
            )
        finally:
            safe_kill(sandbox_b, sdk_e2e_config)
    finally:
        safe_kill(sandbox_a, sdk_e2e_config)


def test_cubeproxy_host_routing_requires_token_when_public_access_restricted(
    sdk_backend, sdk_e2e_config, s2s_expose_template_id, request
):
    """B with allow_public_traffic=False: no token gets 403, B's token gets 200."""
    if not s2s_expose_template_id:
        pytest.skip("CubeProxy cases require a CubeSandbox template build")
    proxy_ip = _proxy_node_ip(sdk_e2e_config)
    sandbox_a = _create_sandbox(
        sdk_backend,
        sdk_e2e_config,
        request,
        create_options={"network": {"allow_out": [proxy_ip]}},
    )
    try:
        sandbox_b = _create_sandbox(
            sdk_backend,
            sdk_e2e_config,
            request,
            template_id=s2s_expose_template_id,
            create_options={"network": {"allow_public_traffic": False}},
        )
        try:
            token = sandbox_b.traffic_access_token()
            assert token, "restricted public access should issue a traffic token"
            _start_marker_http_server(sandbox_b, sdk_e2e_config)

            host = sandbox_b.get_host(SERVICE_PORT)
            url = f"http://{host}:{sdk_e2e_config.cube_proxy_port_http}/"
            resolve = (host, sdk_e2e_config.cube_proxy_port_http, proxy_ip)

            # Retry until the proxy's token gate answers 403 (a 502 would mean
            # B's service is still starting and says nothing about auth).
            rc, code, _ = _curl_until_ready(
                sandbox_a,
                sdk_e2e_config,
                url,
                resolve=resolve,
                expected_codes=("403",),
            )
            assert code == "403", (
                f"request without a traffic token should be rejected with 403; "
                f"rc={rc} code={code!r}"
            )

            rc, code, body = _curl_until_ready(
                sandbox_a,
                sdk_e2e_config,
                url,
                resolve=resolve,
                headers=(f"e2b-traffic-access-token: {token}",),
            )
            assert rc == 0 and code == "200" and SERVICE_BODY in body, (
                f"request with B's traffic token should succeed; "
                f"rc={rc} code={code!r} body={body[:120]!r}"
            )
        finally:
            safe_kill(sandbox_b, sdk_e2e_config)
    finally:
        safe_kill(sandbox_a, sdk_e2e_config)


def test_cubeproxy_rejects_unexposed_port_with_502(
    sdk_backend, sdk_e2e_config, s2s_expose_template_id, request
):
    """CubeProxy uniformly rejects unexposed ports with 502 (even on the same host).

    Even when a process is actively listening on an unexposed port inside the
    sandbox, CubeProxy dials only declared host-port mappings and must return
    502 "The sandbox is running but port is not open".
    """
    if not s2s_expose_template_id:
        pytest.skip("CubeProxy cases require a CubeSandbox template build")
    unexposed_port = SERVICE_PORT + 1
    while unexposed_port in TEMPLATE_EXPOSED_PORTS:
        unexposed_port += 1

    proxy_ip = _proxy_node_ip(sdk_e2e_config)
    proxy_port = sdk_e2e_config.cube_proxy_port_http
    sandbox_b = _create_sandbox(
        sdk_backend, sdk_e2e_config, request, template_id=s2s_expose_template_id
    )
    try:
        # Start a listener on the unexposed port inside B to prove rejection
        # comes from CubeProxy routing rather than a refused guest port.
        _start_marker_http_server(
            sandbox_b, sdk_e2e_config, body="secret-unexposed", port=unexposed_port
        )

        host_header = sandbox_b.get_host(unexposed_port)
        resp = requests.get(
            f"http://{proxy_ip}:{proxy_port}/",
            headers={"Host": host_header},
            timeout=10,
        )
        assert resp.status_code == 502, (
            f"unexposed port {unexposed_port} must return 502 via CubeProxy; "
            f"status={resp.status_code} body={resp.text[:200]!r}"
        )
        error = resp.json()
        assert error == {
            "sandboxId": sandbox_b.sandbox_id,
            "message": "The sandbox is running but port is not open",
            "port": unexposed_port,
            "code": 502,
        }, f"unexpected 502 payload: {error!r}"
    finally:
        safe_kill(sandbox_b, sdk_e2e_config)


def test_host_port_mapping_from_host_client(
    host_port_lookup_enabled, sdk_backend, sdk_e2e_config, s2s_expose_template_id, request
):
    """Host client reaches B directly via nodeIP:hostPort (from_lo on same node, from_world off-node).

    Also transfers a 128 KiB payload to cover multi-segment / GSO packets on
    the lo -> TAP -> lo ingress datapath.
    """
    if not s2s_expose_template_id:
        pytest.skip("host-port mapping cases require a CubeSandbox template build")
    sandbox_b = _create_sandbox(
        sdk_backend, sdk_e2e_config, request, template_id=s2s_expose_template_id
    )
    try:
        _start_marker_http_server(sandbox_b, sdk_e2e_config)
        big_size = 128 * 1024
        result = sandbox_b.run_command(
            f"python3 -c \"open('/tmp/s2s_www_{SERVICE_PORT}/big.bin','wb').write(b'C'*{big_size})\"",
            timeout=sdk_e2e_config.command_timeout,
        )
        assert_command_ok(result)

        endpoint = _wait_host_port_endpoint(sandbox_b, sdk_e2e_config)
        deadline = time.monotonic() + CURL_DEADLINE_SECONDS
        last_err: str | None = None
        while True:
            try:
                resp = requests.get(f"http://{endpoint}/", timeout=5)
                if resp.status_code == 200 and SERVICE_BODY in resp.text:
                    break
                last_err = f"status={resp.status_code} body={resp.text[:120]!r}"
            except requests.RequestException as exc:
                last_err = str(exc)
            if time.monotonic() > deadline:
                raise AssertionError(
                    f"host client could not reach B via {endpoint} within "
                    f"{CURL_DEADLINE_SECONDS}s; last={last_err}"
                )
            time.sleep(1)

        big_resp = requests.get(f"http://{endpoint}/big.bin", timeout=10)
        assert big_resp.status_code == 200, (
            f"big payload via {endpoint}: status={big_resp.status_code}"
        )
        assert len(big_resp.content) == big_size and big_resp.content == b"C" * big_size, (
            f"big payload mismatch: len={len(big_resp.content)}, want {big_size}"
        )
    finally:
        safe_kill(sandbox_b, sdk_e2e_config)


def test_host_port_mapping_between_sandboxes(
    host_port_lookup_enabled, sdk_backend, sdk_e2e_config, s2s_expose_template_id, request
):
    """A reaches B's service via the node-level hostIP:hostPort DNAT."""
    if not s2s_expose_template_id:
        pytest.skip("host-port mapping cases require a CubeSandbox template build")
    sandbox_b = _create_sandbox(
        sdk_backend, sdk_e2e_config, request, template_id=s2s_expose_template_id
    )
    try:
        _start_marker_http_server(sandbox_b, sdk_e2e_config)
        endpoint = _wait_host_port_endpoint(sandbox_b, sdk_e2e_config)
        node_ip = endpoint.split(":")[0]

        # The node IP may fall inside the built-in always-denied private
        # ranges; an explicit allow_out keeps the case environment-independent.
        sandbox_a = _create_sandbox(
            sdk_backend,
            sdk_e2e_config,
            request,
            create_options={"network": {"allow_out": [node_ip]}},
        )
        try:
            rc, code, body = _curl_until_ready(
                sandbox_a, sdk_e2e_config, f"http://{endpoint}/"
            )
            assert code == "200" and SERVICE_BODY in body, (
                f"A should reach B via {endpoint}; "
                f"rc={rc} code={code!r} body={body[:120]!r}"
            )
        finally:
            safe_kill(sandbox_a, sdk_e2e_config)
    finally:
        safe_kill(sandbox_b, sdk_e2e_config)


def test_host_port_mapping_same_node_hairpin(
    host_port_lookup_enabled, sdk_backend, sdk_e2e_config, s2s_expose_template_id, request
):
    """Co-located A/B must reach B through the same-node hairpin path.

    Unlike the placement-independent case above, this case explicitly checks
    the two clientIDs and only runs when A and B share a node.
    """
    if not s2s_expose_template_id:
        pytest.skip("host-port mapping cases require a CubeSandbox template build")
    sandbox_b = _create_sandbox(
        sdk_backend, sdk_e2e_config, request, template_id=s2s_expose_template_id
    )
    try:
        _start_marker_http_server(sandbox_b, sdk_e2e_config)
        endpoint = _wait_host_port_endpoint(sandbox_b, sdk_e2e_config)
        node_ip = endpoint.split(":")[0]
        sandbox_a = _create_sandbox(
            sdk_backend,
            sdk_e2e_config,
            request,
            # Private node address spaces are denied by default.
            create_options={"network": {"allow_out": [node_ip]}},
        )
        try:
            a_host = _sandbox_host_id(sandbox_a)
            b_host = _sandbox_host_id(sandbox_b)
            if not a_host or not b_host:
                pytest.skip("clientID is unavailable for same-node placement assertion")
            if a_host != b_host:
                pytest.skip(
                    f"same-node hairpin requires co-located A/B; got A={a_host} B={b_host}"
                )

            rc, code, body = _curl_until_ready(
                sandbox_a, sdk_e2e_config, f"http://{endpoint}/"
            )
            assert rc == 0 and code == "200" and SERVICE_BODY in body, (
                f"co-located A should reach B through hairpin at {endpoint}; "
                f"rc={rc} code={code!r} body={body[:120]!r}"
            )
        finally:
            safe_kill(sandbox_a, sdk_e2e_config)
    finally:
        safe_kill(sandbox_b, sdk_e2e_config)


def test_host_port_mapping_respects_egress_policy(
    host_port_lookup_enabled, sdk_backend, sdk_e2e_config, s2s_expose_template_id, request
):
    """Hairpin traffic is not exempt from egress policy: deny-all A is rejected."""
    if not s2s_expose_template_id:
        pytest.skip("host-port mapping cases require a CubeSandbox template build")
    sandbox_b = _create_sandbox(
        sdk_backend, sdk_e2e_config, request, template_id=s2s_expose_template_id
    )
    try:
        _start_marker_http_server(sandbox_b, sdk_e2e_config)
        endpoint = _wait_host_port_endpoint(sandbox_b, sdk_e2e_config)

        sandbox_a = _create_sandbox(
            sdk_backend,
            sdk_e2e_config,
            request,
            create_options={"network": {"deny_out": ["0.0.0.0/0"]}},
        )
        try:
            rc, code, _ = _curl_probe(
                sandbox_a, sdk_e2e_config, f"http://{endpoint}/"
            )
            assert rc != 0, (
                f"deny-all egress policy should reject the nodeIP:hostPort "
                f"(hairpin) connection; rc={rc} code={code!r}"
            )
        finally:
            safe_kill(sandbox_a, sdk_e2e_config)
    finally:
        safe_kill(sandbox_b, sdk_e2e_config)


def _exposed_port_raw(config: SdkE2EConfig, sandbox_id: str, port: int) -> requests.Response:
    """GET /sandboxes/{id}/exposed-ports/{port} without the SDK, to pin the
    wire contract (status code and body)."""
    return requests.get(
        f"{config.cube_api_url.rstrip('/')}/sandboxes/{sandbox_id}/exposed-ports/{port}",
        headers=auth_headers(),
        timeout=30,
    )


def _pause_and_resume(sandbox, config: SdkE2EConfig, *, while_paused=None):
    """Pause sandbox, run while_paused(), then resume and restart its service.

    Returns the resumed adapter; the caller owns its cleanup.
    """
    sandbox.pause(timeout=config.default_timeout)
    wait_until_paused(sandbox, timeout=config.default_timeout)
    if while_paused is not None:
        while_paused()
    resumed = sandbox.resume_or_connect(timeout=config.default_timeout)
    if sandbox.traffic_access_token():
        # connect() never returns the traffic token (it is only delivered on
        # create), so a connected handle is rejected by a restricted sandbox's
        # CubeProxy gate. Keep driving the sandbox through the original handle.
        resumed = sandbox
    wait_until_running(resumed, timeout=config.default_timeout)
    wait_until_data_plane_ready(
        resumed, timeout=config.default_timeout, command_timeout=config.command_timeout
    )
    # The memory snapshot normally keeps the server alive; starting it again
    # is harmless (a second bind just fails in the background) and keeps the
    # case independent of that.
    _start_marker_http_server(resumed, config)
    return resumed


def test_host_port_endpoint_unavailable_while_paused_and_renewed_on_resume(
    host_port_lookup_enabled, sdk_backend, sdk_e2e_config, s2s_expose_template_id, request
):
    """A paused sandbox has no host-port endpoint; resume publishes a new one.

    Pause releases the sandbox's host ports and sandbox IP and strips them from
    its route, so the exposed-port API must answer 404 (the SDK raises its
    not-found error) rather than hand out an address another sandbox may now
    own, keep 404 for a port the sandbox never exposed, and publish a working
    endpoint again after resume.
    """
    require_capabilities(sdk_backend, PAUSE_RESUME)
    if not s2s_expose_template_id:
        pytest.skip("host-port mapping cases require a CubeSandbox template build")
    unexposed_port = SERVICE_PORT + 1
    while unexposed_port in TEMPLATE_EXPOSED_PORTS:
        unexposed_port += 1

    sandbox_b = _create_sandbox(
        sdk_backend, sdk_e2e_config, request, template_id=s2s_expose_template_id
    )
    resumed_b = None
    try:
        _start_marker_http_server(sandbox_b, sdk_e2e_config)
        endpoint = _wait_host_port_endpoint(sandbox_b, sdk_e2e_config)
        node_ip = endpoint.split(":")[0]
        sandbox_a = _create_sandbox(
            sdk_backend,
            sdk_e2e_config,
            request,
            create_options={"network": {"allow_out": [node_ip]}},
        )
        try:
            rc, code, body = _curl_until_ready(
                sandbox_a, sdk_e2e_config, f"http://{endpoint}/"
            )
            assert code == "200" and SERVICE_BODY in body, (
                f"A should reach B via {endpoint} before pause; "
                f"rc={rc} code={code!r} body={body[:120]!r}"
            )

            def check_paused_endpoint() -> None:
                resp = _exposed_port_raw(sdk_e2e_config, sandbox_b.sandbox_id, SERVICE_PORT)
                assert resp.status_code == 404, (
                    f"a paused sandbox has no endpoint and must answer 404; "
                    f"status={resp.status_code} body={resp.text[:200]!r}"
                )

                with pytest.raises(Exception) as excinfo:
                    sandbox_b.get_exposed_port_endpoint(SERVICE_PORT)
                assert getattr(excinfo.value, "status_code", None) == 404, (
                    f"the SDK must raise its not-found error for a paused sandbox, "
                    f"got {type(excinfo.value).__name__}: {excinfo.value}"
                )

                resp = _exposed_port_raw(sdk_e2e_config, sandbox_b.sandbox_id, unexposed_port)
                assert resp.status_code == 404, (
                    f"port {unexposed_port} is not exposed and must stay 404 while "
                    f"paused; status={resp.status_code} body={resp.text[:200]!r}"
                )

            resumed_b = _pause_and_resume(
                sandbox_b, sdk_e2e_config, while_paused=check_paused_endpoint
            )

            new_endpoint = _wait_host_port_endpoint(resumed_b, sdk_e2e_config)
            rc, code, body = _curl_until_ready(
                sandbox_a, sdk_e2e_config, f"http://{new_endpoint}/"
            )
            assert code == "200" and SERVICE_BODY in body, (
                f"A should reach resumed B via {new_endpoint} (was {endpoint}); "
                f"rc={rc} code={code!r} body={body[:120]!r}"
            )
        finally:
            safe_kill(sandbox_a, sdk_e2e_config)
    finally:
        safe_kill(resumed_b or sandbox_b, sdk_e2e_config)


def test_cubeproxy_token_still_required_after_pause_resume(
    sdk_backend, sdk_e2e_config, s2s_expose_template_id, request
):
    """Pause strips only the route's dial fields; access control survives.

    A restricted sandbox (allow_public_traffic=False) must keep rejecting
    token-less requests after pause/resume, and its original token must keep
    working. Losing the route's access fields on pause would make the resumed
    sandbox publicly reachable.
    """
    require_capabilities(sdk_backend, PAUSE_RESUME)
    if not s2s_expose_template_id:
        pytest.skip("CubeProxy cases require a CubeSandbox template build")
    proxy_ip = _proxy_node_ip(sdk_e2e_config)
    sandbox_a = _create_sandbox(
        sdk_backend,
        sdk_e2e_config,
        request,
        create_options={"network": {"allow_out": [proxy_ip]}},
    )
    try:
        sandbox_b = _create_sandbox(
            sdk_backend,
            sdk_e2e_config,
            request,
            template_id=s2s_expose_template_id,
            create_options={"network": {"allow_public_traffic": False}},
        )
        resumed_b = None
        try:
            token = sandbox_b.traffic_access_token()
            assert token, "restricted public access should issue a traffic token"
            _start_marker_http_server(sandbox_b, sdk_e2e_config)
            host = sandbox_b.get_host(SERVICE_PORT)
            url = f"http://{host}:{sdk_e2e_config.cube_proxy_port_http}/"
            resolve = (host, sdk_e2e_config.cube_proxy_port_http, proxy_ip)

            def assert_gate(label: str) -> None:
                rc, code, _ = _curl_until_ready(
                    sandbox_a, sdk_e2e_config, url, resolve=resolve, expected_codes=("403",)
                )
                assert code == "403", (
                    f"{label}: request without a traffic token should be rejected; "
                    f"rc={rc} code={code!r}"
                )
                rc, code, body = _curl_until_ready(
                    sandbox_a,
                    sdk_e2e_config,
                    url,
                    resolve=resolve,
                    headers=(f"e2b-traffic-access-token: {token}",),
                )
                assert code == "200" and SERVICE_BODY in body, (
                    f"{label}: B's own token should reach its service; "
                    f"rc={rc} code={code!r} body={body[:120]!r}"
                )

            assert_gate("before pause")
            resumed_b = _pause_and_resume(sandbox_b, sdk_e2e_config)
            assert_gate("after pause/resume")
        finally:
            safe_kill(resumed_b or sandbox_b, sdk_e2e_config)
    finally:
        safe_kill(sandbox_a, sdk_e2e_config)

def _route_addresses(config: SdkE2EConfig, sandbox_id: str) -> tuple[str, int]:
    """(hostIP, hostPort of SERVICE_PORT) of a running sandbox."""
    resp = _exposed_port_raw(config, sandbox_id, SERVICE_PORT)
    assert resp.status_code == 200, (
        f"exposed-port of {sandbox_id}: status={resp.status_code} body={resp.text[:200]!r}"
    )
    payload = resp.json()
    return payload.get("hostIP") or "", int(payload.get("hostPort") or 0)


def test_paused_sandbox_route_never_reaches_sandbox_reusing_its_address(
    host_port_lookup_enabled, sdk_backend, sdk_e2e_config, s2s_expose_template_id, request
):
    """A paused sandbox's host port goes to B; requests for A must be refused, not reach B.

    Pause releases A's host ports on the node. When Cubelet hands one of them
    to a new sandbox B, a route still naming the old host port would send A's
    CubeProxy traffic to B (cross-tenant access). Pause strips A's dial fields,
    so CubeProxy must answer 502 "The sandbox was not found" for A while B
    serves its own traffic, and A must get fresh addresses on resume.
    """
    require_capabilities(sdk_backend, PAUSE_RESUME)
    if not s2s_expose_template_id:
        pytest.skip("CubeProxy cases require a CubeSandbox template build")
    proxy_ip = _proxy_node_ip(sdk_e2e_config)
    port = sdk_e2e_config.cube_proxy_port_http
    body_a = "hello-from-sandbox-a"
    body_b = "hello-from-sandbox-b-reused"

    # Client first so it does not take the address A is about to release.
    client = _create_sandbox(
        sdk_backend,
        sdk_e2e_config,
        request,
        create_options={"network": {"allow_out": [proxy_ip]}},
    )
    sandbox_a = None
    resumed_a = None
    candidates = []
    try:
        sandbox_a = _create_sandbox(
            sdk_backend, sdk_e2e_config, request, template_id=s2s_expose_template_id
        )
        _start_marker_http_server(sandbox_a, sdk_e2e_config, body=body_a)
        host_a = sandbox_a.get_host(SERVICE_PORT)
        url_a = f"http://{host_a}:{port}/"
        resolve_a = (host_a, port, proxy_ip)
        rc, code, body = _curl_until_ready(client, sdk_e2e_config, url_a, resolve=resolve_a)
        assert code == "200" and body_a in body, (
            f"A should be reachable through CubeProxy before pause; "
            f"rc={rc} code={code!r} body={body[:120]!r}"
        )
        _wait_host_port_endpoint(sandbox_a, sdk_e2e_config)
        node_a, hostport_a = _route_addresses(sdk_e2e_config, sandbox_a.sandbox_id)

        sandbox_a.pause(timeout=sdk_e2e_config.default_timeout)
        wait_until_paused(sandbox_a, timeout=sdk_e2e_config.default_timeout)

        # Find a B that Cubelet gave A's released host port.
        sandbox_b = None
        for _ in range(4):
            candidate = _create_sandbox(
                sdk_backend, sdk_e2e_config, request, template_id=s2s_expose_template_id
            )
            candidates.append(candidate)
            _wait_host_port_endpoint(candidate, sdk_e2e_config)
            node_b, hostport_b = _route_addresses(sdk_e2e_config, candidate.sandbox_id)
            if node_b == node_a and hostport_b == hostport_a:
                sandbox_b = candidate
                break
        if sandbox_b is None:
            pytest.skip(
                f"no new sandbox reused A's released host port "
                f"(hostPort={hostport_a} on {node_a}) within "
                f"{len(candidates)} creates; the allocator did not recycle it"
            )

        _start_marker_http_server(sandbox_b, sdk_e2e_config, body=body_b)
        host_b = sandbox_b.get_host(SERVICE_PORT)
        url_b = f"http://{host_b}:{port}/"
        rc, code, body = _curl_until_ready(
            client, sdk_e2e_config, url_b, resolve=(host_b, port, proxy_ip)
        )
        assert code == "200" and body_b in body, (
            f"B should serve its own traffic; rc={rc} code={code!r} body={body[:120]!r}"
        )

        rc, code, body = _curl_probe(client, sdk_e2e_config, url_a, resolve=resolve_a)
        assert body_b not in body, (
            f"request for paused A reached B, which now owns A's former host port "
            f"(hostPort={hostport_a}); code={code!r}"
        )
        # Without auto-resume, the cold route must reject A instead of
        # dialing the address that now belongs to B.
        assert (rc, code) == (0, "502"), (
            f"paused A should return sandbox-not-found rather than an upstream error; "
            f"rc={rc} code={code!r} body={body[:120]!r}"
        )
        error = json.loads(body)
        assert error["sandboxId"] == sandbox_a.sandbox_id
        assert error["message"] == "The sandbox was not found"
        assert error["code"] == 502
        resp = _exposed_port_raw(sdk_e2e_config, sandbox_a.sandbox_id, SERVICE_PORT)
        assert resp.status_code == 404, (
            f"paused A must not publish an address now owned by B; "
            f"status={resp.status_code} body={resp.text[:200]!r}"
        )

        # Resume gives A fresh addresses; A and B each serve their own traffic.
        resumed_a = sandbox_a.resume_or_connect(timeout=sdk_e2e_config.default_timeout)
        wait_until_running(resumed_a, timeout=sdk_e2e_config.default_timeout)
        wait_until_data_plane_ready(
            resumed_a,
            timeout=sdk_e2e_config.default_timeout,
            command_timeout=sdk_e2e_config.command_timeout,
        )
        _start_marker_http_server(resumed_a, sdk_e2e_config, body=body_a)
        rc, code, body = _curl_until_ready(client, sdk_e2e_config, url_a, resolve=resolve_a)
        assert code == "200" and body_a in body and body_b not in body, (
            f"resumed A should serve its own traffic; rc={rc} code={code!r} body={body[:120]!r}"
        )
        rc, code, body = _curl_probe(
            client, sdk_e2e_config, url_b, resolve=(host_b, port, proxy_ip)
        )
        assert code == "200" and body_b in body, (
            f"B must keep its traffic after A resumes; rc={rc} code={code!r} body={body[:120]!r}"
        )
    finally:
        for candidate in candidates:
            safe_kill(candidate, sdk_e2e_config)
        if resumed_a is not None or sandbox_a is not None:
            safe_kill(resumed_a or sandbox_a, sdk_e2e_config)
        safe_kill(client, sdk_e2e_config)