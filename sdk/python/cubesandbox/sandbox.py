# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

from __future__ import annotations

import datetime
import email.utils
import json
import math
import shlex
import threading
import time
import uuid
from typing import Any, Callable, Dict
from urllib.parse import quote

import httpx
import requests

from ._commands import ENVD_PORT, CommandResult, Commands
from ._config import (
    PAUSE_RESUME_REQUEST_TIMEOUT_S,
    RESUME_RETRY_BUDGET_S,
    SNAPSHOT_REQUEST_TIMEOUT_S,
    Config,
    _auth_headers,
)
from ._exceptions import ApiError, AuthenticationError, CubeSandboxError, SandboxNotFoundError, TemplateNotFoundError, VolumeNotFoundError
from ._filesystem import Filesystem
from ._models import (
    Execution,
    ExecutionError,
    OutputMessage,
    Result,
    SandboxInfo,
    SandboxState,
    SnapshotInfo,
)
from ._policy import (
    Rule,
    _build_network_payload,
    _build_network_update_body,
)
from ._pty import Pty
from ._stream import _parse_line
from ._transport import build_client
from ._volume import VolumeMountsArg, _resolve_volume_id, _serialize_volume_mounts, _validate_mount_path

JUPYTER_PORT = 49999

#: Port the in-sandbox ``mcp-gateway`` listens on (E2B-compatible).
MCP_PORT = 50005
MCP_TOKEN_PATH = "/etc/mcp-gateway/.token"
#: How long ``mcp-gateway --config`` may take, matching the E2B SDK's default
#: command timeout. Pre-install servers in the template to stay within it.
MCP_STARTUP_TIMEOUT = 60

#: Never-timeout sentinel. See docs/guide/lifecycle.md.
NEVER_TIMEOUT = -1

class _CloneCleanup:
    """Process-local ownership of one clone operation's temporary snapshot."""

    def __init__(self, snapshot_id: str, remaining: int, config: Config) -> None:
        self.snapshot_id = snapshot_id
        self.remaining = remaining
        self.config = config
        self._released: set[str] = set()
        self._cleanup_started = False
        self._lock = threading.Lock()

    def release(self, sandbox_id: str) -> None:
        with self._lock:
            if sandbox_id in self._released:
                return
            self._released.add(sandbox_id)
            self.remaining -= 1
            should_cleanup = self.remaining == 0
        if should_cleanup:
            self.cleanup()

    def cleanup(self) -> None:
        """Start best-effort deletion once, including failure backstops."""
        with self._lock:
            if self._cleanup_started:
                return
            self._cleanup_started = True
        try:
            Sandbox.delete_snapshot(self.snapshot_id, config=self.config)
        except Exception:  # noqa: BLE001 — best-effort snapshot cleanup
            return


#: Delay used when ``Retry-After`` is missing or unusable, and its cap.
_DEFAULT_RETRY_AFTER_S = 2.0
_MAX_RETRY_AFTER_S = 60.0


def _retry_after_seconds(resp: requests.Response, retry_accepted: bool = False) -> float | None:
    """Seconds to wait before calling again, or ``None`` when ``resp`` is final.

    CubeAPI asks for another call with 503 + ``Retry-After`` while a resume
    continues on the server or another lifecycle operation holds the sandbox,
    and with 202 when a resume outlasted the request (``retry_accepted``).
    ``Retry-After`` may be seconds or an HTTP date; it is capped at 60s, and
    a missing, invalid, negative or past value means 2s.
    """
    if not ((retry_accepted and resp.status_code == 202)
            or (resp.status_code == 503 and "Retry-After" in resp.headers)):
        return None
    value = resp.headers.get("Retry-After", "").strip()
    try:
        seconds = float(value)
    except ValueError:
        try:
            at = email.utils.parsedate_to_datetime(value)
        except (TypeError, ValueError):
            return _DEFAULT_RETRY_AFTER_S
        if at.tzinfo is None:
            at = at.replace(tzinfo=datetime.timezone.utc)
        seconds = (at - datetime.datetime.now(datetime.timezone.utc)).total_seconds()
    if not math.isfinite(seconds) or seconds <= 0:
        return _DEFAULT_RETRY_AFTER_S
    return min(seconds, _MAX_RETRY_AFTER_S)


def _post_until_settled(
    send: Callable[[float], requests.Response],
    request_timeout: float,
    *,
    retry_accepted: bool,
) -> tuple[requests.Response, bool]:
    """Call ``send(timeout)`` until CubeAPI's answer is final.

    Retries the answers :func:`_retry_after_seconds` asks for, for up to
    ``RESUME_RETRY_BUDGET_S`` in total; no request runs past that budget.
    When the next wait would not fit, the last answer is returned as is.
    Returns the final response and whether any answer was 202.
    """
    deadline = time.monotonic() + RESUME_RETRY_BUDGET_S
    saw_accepted = False
    while True:
        remaining = deadline - time.monotonic()
        resp = send(max(min(request_timeout, remaining), 0.1))
        if resp.status_code == 202:
            saw_accepted = True
        wait = _retry_after_seconds(resp, retry_accepted)
        if wait is None or time.monotonic() + wait >= deadline:
            return resp, saw_accepted
        time.sleep(wait)


def _check_response(resp: requests.Response) -> None:
    if resp.ok:
        return
    try:
        body = resp.json()
        msg = (
            (body.get("message") or body.get("detail") or resp.text)
            if isinstance(body, dict)
            else resp.text
        )
    except (ValueError, requests.JSONDecodeError):
        msg = resp.text or f"HTTP {resp.status_code}"
    code = resp.status_code
    if code in (401, 403):
        raise AuthenticationError(msg, code)
    if code == 404:
        lower = msg.lower()
        if "template" in lower:
            raise TemplateNotFoundError(msg, code)
        if "volume not found" in lower:
            raise VolumeNotFoundError(msg, code)
        raise SandboxNotFoundError(msg, code)
    raise ApiError(msg, code)


def _is_template_not_found(resp: requests.Response) -> bool:
    # Older CubeAPI builds relay CubeMaster's 130404 without mapping it to 404.
    text = resp.text.lower()
    return (resp.status_code == 404 and "template" in text) or "130404" in text


_VALID_ON_TIMEOUT = ("kill", "pause")

# Fork request budget: CubeAPI's FORK_ROUTE_TIMEOUT (1560 s) plus headroom.
FORK_REQUEST_TIMEOUT_S = 1600.0


def _serialize_lifecycle(lifecycle: Dict[str, Any]) -> Dict[str, Any]:
    """Translate a snake_case ``lifecycle`` dict to the camelCase wire shape
    used by CubeAPI (and by the e2b SDK).

    Validates ``on_timeout`` early so misspellings ("paused", "Pause") raise
    a clean ``ValueError`` at the call site instead of producing an opaque
    HTTP 4xx from the server.
    """
    out: Dict[str, Any] = {}
    on_timeout = lifecycle.get("on_timeout")
    if on_timeout is not None:
        if on_timeout not in _VALID_ON_TIMEOUT:
            raise ValueError(
                f"lifecycle.on_timeout must be one of {_VALID_ON_TIMEOUT!r}, "
                f"got {on_timeout!r}"
            )
        out["onTimeout"] = on_timeout
    if "auto_resume" in lifecycle:
        out["autoResume"] = bool(lifecycle["auto_resume"])
    return out


def _normalize_rootfs_size(rootfs_size: str | None) -> str | None:
    """Validate and trim an optional rootfs size Kubernetes quantity string."""
    if rootfs_size is None:
        return None
    if not isinstance(rootfs_size, str):
        raise ValueError(f"rootfs_size must be a string, got {type(rootfs_size).__name__}")
    trimmed = rootfs_size.strip()
    if not trimmed:
        raise ValueError("rootfs_size must not be empty")
    return trimmed


class Sandbox:
    """A CubeSandbox code execution environment.

    Example::

        with Sandbox.create() as sb:
            sb.run_code("x = 1")
            result = sb.run_code("x + 1")
            print(result.text)   # "2"
    """

    def __init__(self, data: dict, config: Config) -> None:
        self._data = data
        self._config = config or Config()
        self._session = self._build_session()
        self._client: httpx.Client | None = None
        self._commands = Commands(self)
        self._files = Filesystem(self)
        self._pty = Pty(self)
        self._clone_cleanup: _CloneCleanup | None = None
        self._mcp_token: str | None = None


    @property
    def sandbox_id(self) -> str:
        return self._data["sandboxID"]

    @property
    def template_id(self) -> str:
        return self._data["templateID"]

    @property
    def domain(self) -> str:
        return self._data.get("domain") or self._config.sandbox_domain

    @property
    def traffic_access_token(self) -> str | None:
        """Per-sandbox token returned when ``network.allow_public_traffic=False``.

        Send it as either the ``e2b-traffic-access-token`` (E2B-compatible)
        or ``cube-traffic-access-token`` header on every request to the
        sandbox's public URL — CubeProxy rejects unauthenticated traffic
        with HTTP 403 when the sandbox was created with public access
        restricted.

        ``None`` for sandboxes with the default (publicly reachable)
        configuration, including instances obtained via :meth:`connect` /
        :meth:`resume` (the token is only delivered on the original create
        response). Persist it client-side at create time if you need it
        later.
        """
        token = self._data.get("trafficAccessToken")
        return token or None

    def get_host(self, port: int) -> str:
        """Return the virtual hostname for a sandbox port.

        e.g. ``49999-<sandboxID>.cube.app``
        """
        return f"{port}-{self.sandbox_id}.{self.domain}"

    def get_exposed_port_endpoint(self, port: int) -> str:
        """Return the hostIP:hostPort endpoint of a template-declared exposed port.

        The port must be declared via the template's ``--expose-port``. The
        returned endpoint works identically for off-node, host-side, and
        in-sandbox callers (same-node sandbox callers are served by CubeVS
        hairpin; requires nodes running the hairpin-capable CubeVS).

        The deployment must enable host-port endpoint lookup
        (``CUBE_API_ALLOW_GET_HOST_PORT=true``); it is off by default.

        The endpoint changes on every pause/resume and after a node restart,
        so query it right before use and do not cache it. Dialing it directly
        bypasses CubeProxy's routing and traffic-token checks; authenticate at
        the application layer.

        Raises:
            AuthenticationError: HTTP 403 when the deployment has host-port
                endpoint lookup disabled (or 401/403 from authentication).
            SandboxNotFoundError: If the sandbox does not exist, the port is
                not exposed, or the sandbox has no endpoint right now (it is
                paused, or its address was reassigned).
            ApiError: On unexpected backend error.
        """
        resp = self._session.get(
            f"{self._config.api_url}/sandboxes/{self.sandbox_id}/exposed-ports/{port}",
        )
        _check_response(resp)
        return resp.json()["endpoint"]

    def get_mcp_url(self) -> str:
        """Return the streamable-HTTP URL of the sandbox MCP gateway.

        Send ``Authorization: Bearer <get_mcp_token()>`` with every request.
        """
        return f"http://{self.get_host(MCP_PORT)}/mcp"

    def get_mcp_token(self) -> str | None:
        """Return the MCP gateway bearer token, or ``None`` if MCP is not enabled.

        The token is cached on the instance that started the gateway; other
        instances (e.g. from :meth:`connect`) read it from the sandbox.
        """
        if self._mcp_token is None and self.files.exists(MCP_TOKEN_PATH, user="root"):
            self._mcp_token = self.files.read(MCP_TOKEN_PATH, user="root").strip()
        return self._mcp_token

    def _start_mcp_gateway(self, mcp: Dict[str, Any]) -> None:
        token = str(uuid.uuid4())
        result = self.commands.run(
            f"mcp-gateway --config {shlex.quote(json.dumps(mcp))}",
            user="root",
            envs={"GATEWAY_ACCESS_TOKEN": token},
            timeout=MCP_STARTUP_TIMEOUT,
        )
        if result.exit_code != 0:
            detail = (result.stderr or result.stdout).strip()
            if result.exit_code == 127:
                detail = (
                    f"template {self.template_id!r} does not provide mcp-gateway "
                    f"(see docs/guide/mcp-gateway.md): {detail}"
                )
            raise CubeSandboxError(f"Failed to start MCP gateway: {detail}")
        self._mcp_token = token

    @property
    def commands(self) -> "Commands":
        return self._commands

    @property
    def files(self) -> "Filesystem":
        return self._files

    @property
    def pty(self) -> "Pty":
        return self._pty


    @classmethod
    def create(
        cls,
        template: str | None = None,
        *,
        timeout: int | None = None,
        env_vars: Dict[str, str] | None = None,
        envs: Dict[str, str] | None = None,
        metadata: Dict[str, str] | None = None,
        distribution_scope: list[str] | None = None,
        allow_internet_access: bool = True,
        network: Dict[str, Any] | None = None,
        lifecycle: Dict[str, Any] | None = None,
        volume_mounts: VolumeMountsArg | None = None,
        mcp: Dict[str, Any] | None = None,
        cpu_count: int | None = None,
        memory_mb: int | None = None,
        rootfs_size: str | None = None,
        config: Config | None = None,
        **kwargs: Any,
    ) -> "Sandbox":
        """POST /sandboxes - Create a new sandbox.

        Args:
            template: Template ID or alias. Falls back to ``CUBE_TEMPLATE_ID``.
                When ``mcp`` is set, ``Config.mcp_template_id`` (``mcp-gateway``
                by default) is tried first and ``CUBE_TEMPLATE_ID`` is used only
                if that template does not exist.
            timeout: Sandbox idle timeout in seconds (``None`` omits the field).
                See ``docs/guide/lifecycle.md``.
            env_vars: Environment variables injected into the sandbox.
            envs: E2B-compatible alias for ``env_vars``. When both aliases are
                provided, they must contain the same values.
            metadata: Arbitrary key-value metadata (e.g. network-policy, host-mount).
            distribution_scope: Compute node IDs or host IPs eligible to run the
                sandbox. Pass a single entry to pin the sandbox to one node.
            allow_internet_access: When ``False``, the sandbox is blocked from
                making outbound traffic to the public internet.
            network: Egress network policy. Accepts keys:
                - ``allow_out`` / ``deny_out``: lists of CIDRs or hostnames (L3/L4).
                  ``allow_out`` entries may also be limited to one port and protocol:
                  ``"<ip|domain>:<port>:tcp"``, ``"<ip|domain>:<port>:udp"`` or
                  ``"<ip|domain>:icmp"`` (a CubeSandbox extension). Domains,
                  port-scoped ones included, require deny-all.
                - ``mask_request_host``: Host authority forwarded to user services;
                  ``${PORT}`` expands to the requested sandbox port.
                - ``rules``: list of :class:`~cubesandbox.Rule` dataclasses (or
                  equivalent dicts with snake_case keys) for L7 host/path/SNI
                  matching, audit, and credential injection. For E2B parity,
                  a host-keyed mapping of per-host request transforms (e.g.
                  ``{"api.example.com": [{"transform": {"headers": {...}}}]}``)
                  is also accepted and converted into equivalent CubeEgress
                  inject rules.
            lifecycle: Optional dict mirroring the e2b SDK's ``lifecycle``
                object (https://e2b.dev/docs/sandbox/auto-resume). Accepts
                two keys:

                - ``on_timeout``: ``"kill"`` (default) or ``"pause"``. When
                  ``"pause"``, an idle sandbox is suspended instead of
                  deleted; its memory snapshot survives across the pause.
                - ``auto_resume``: ``bool``, default ``False``. Only
                  meaningful when ``on_timeout="pause"``. When ``True``, the
                  next request hitting the paused sandbox transparently
                  wakes it back up. When ``False`` you must call
                  :meth:`connect` to resume manually.

                Absent ``lifecycle`` keeps today's behaviour (idle sandboxes
                are killed).
            volume_mounts: Optional dict mapping mount paths to volumes
                (e2b-compatible). Key is the sandbox mount path, value is a
                :class:`~cubesandbox.Volume`,
                :class:`~cubesandbox.VolumeInfo`, or plain ``volumeID`` string.
                Wrap any of those in :class:`~cubesandbox.VolumeMount` to set
                Cube-specific attachment options such as ``read_only``::

                    Sandbox.create(volume_mounts={"/workspace": vol})
                    Sandbox.create(volume_mounts={"/workspace": "vol-123"})
                    Sandbox.create(
                        volume_mounts={"/dataset": VolumeMount(vol, read_only=True)}
                    )

                Each value must resolve to an existing ``volumeID`` created via
                :meth:`cubesandbox.Volume.create`. ``read_only`` applies to this
                sandbox attachment; it does not make the volume an immutable
                snapshot.
            mcp: E2B-compatible MCP servers keyed by server name, e.g.
                ``{"duckduckgo": {}, "arxiv": {"storagePath": "/"}}`` or
                ``{"github/<owner>/<repo>": {"runCmd": ..., "installCmd": ...,
                "envs": {...}}}``. When set, ``mcp-gateway`` is started inside
                the sandbox after creation; use :meth:`get_mcp_url` and
                :meth:`get_mcp_token` to connect. The template must ship the
                ``mcp-gateway`` binary.
            cpu_count: Optional requested CPU in **millicores** (NOT vCPU
                count — e.g. ``4000`` = 4 vCPUs; must be a positive multiple of
                ``1000`` within template ``[cpu, maxCpu]``, x86_64 only). Sent as
                CubeAPI ``cpu``.
            memory_mb: Optional requested memory in MiB (within template
                ``[memory, maxMemory]`` in 128 MiB steps, x86_64 only). Sent as
                CubeAPI ``memory``.
            rootfs_size: Optional target rootfs size as a Kubernetes quantity
                string in 512 MiB steps, up to 1 PiB (e.g. ``"2560Mi"``,
                ``"20Gi"``). Scale-up only against the template or snapshot
                baseline; shrinking is rejected. Sent as CubeAPI ``rootfsSize``.
            config: SDK config. Uses default (env-based) config if omitted.

        Returns:
            A running :class:`Sandbox` instance.

        Raises:
            ValueError: If no template ID is provided, or if ``lifecycle``
                contains an unsupported ``on_timeout`` value.
            ApiError: On unexpected backend error (HTTP 500), or HTTP 400 for
                an invalid ``mcp`` shape.
            TemplateNotFoundError: If ``mcp`` is set without ``template`` and
                none of the candidate templates exists.
            CubeSandboxError: If the MCP gateway fails to start. The sandbox
                is killed before the error is raised.
        """
        cfg = config or Config()
        # A templateID in kwargs is an explicit choice: it is sent verbatim,
        # without the MCP template fallback.
        fallback = not template and mcp is not None and "templateID" not in kwargs
        if template:
            templates = [template]
        elif fallback:
            templates = list(dict.fromkeys(t for t in (cfg.mcp_template_id, cfg.template_id) if t))
        else:
            templates = [cfg.template_id] if cfg.template_id else []
        if not templates:
            raise ValueError("template is required. Set CUBE_TEMPLATE_ID or pass template=")

        if env_vars is not None and envs is not None and env_vars != envs:
            raise ValueError("env_vars and envs must match when both are provided")
        sandbox_env_vars = env_vars if env_vars is not None else envs

        # Omitted when None; see docs/guide/lifecycle.md.
        payload: dict = {"templateID": templates[0]}
        if timeout is not None:
            payload["timeout"] = timeout
        if sandbox_env_vars:
            payload["envVars"] = sandbox_env_vars
        if metadata:
            payload["metadata"] = metadata
        if distribution_scope:
            payload["distributionScope"] = distribution_scope
        if not allow_internet_access:
            payload["allow_internet_access"] = False
        if network:
            net = _build_network_payload(network, allow_internet_access=allow_internet_access)
            if net:
                payload["network"] = net
        # Lifecycle: opt-in. Wire shape mirrors e2b
        # (https://e2b.dev/docs/sandbox/auto-resume) — a nested object with
        # camelCase keys. Absent => server-side default ("kill" on timeout).
        if lifecycle:
            payload["lifecycle"] = _serialize_lifecycle(lifecycle)
        if volume_mounts:
            payload["volumeMounts"] = _serialize_volume_mounts(volume_mounts)
        if mcp is not None:
            payload["mcp"] = mcp
        if cpu_count is not None:
            payload["cpu"] = cpu_count
        if memory_mb is not None:
            payload["memory"] = memory_mb
        normalized_rootfs_size = _normalize_rootfs_size(rootfs_size)
        if normalized_rootfs_size is not None:
            payload["rootfsSize"] = normalized_rootfs_size
        s = requests.Session()
        for tpl in templates:
            resp = s.post(
                f"{cfg.api_url}/sandboxes",
                json={**payload, "templateID": tpl, **kwargs},
                headers={"Content-Type": "application/json", **_auth_headers(cfg)},
                timeout=cfg.request_timeout,
            )
            if not (fallback and _is_template_not_found(resp)):
                break
        else:
            raise TemplateNotFoundError(
                f"no template for mcp: tried {', '.join(repr(t) for t in templates)}. "
                "Build a template that provides mcp-gateway (see docs/guide/mcp-gateway.md), "
                "then pass template= or set CUBE_MCP_TEMPLATE_ID",
                resp.status_code,
            )
        _check_response(resp)
        sandbox = cls(resp.json(), config=cfg)
        if mcp is not None:
            try:
                sandbox._start_mcp_gateway(mcp)
            except BaseException:
                try:
                    sandbox.kill()
                except Exception:  # noqa: BLE001 — surface the gateway error
                    pass
                raise
        return sandbox

    @classmethod
    def connect(
        cls,
        sandbox_id: str,
        timeout: int | None = None,
        *,
        distribution_scope: list[str] | None = None,
        config: Config | None = None,
    ) -> "Sandbox":
        """POST /sandboxes/:sandboxID/connect - Connect to an existing sandbox.

        Resumes the sandbox if it is currently paused.

        Args:
            sandbox_id: Sandbox identifier.
            timeout: Sandbox idle timeout in seconds after connecting. ``None``
                keeps the current timeout, ``-1`` disables idle expiry, and a
                positive value ensures at least that much remaining lifetime
                (running and paused sandboxes are never shortened). ``0`` and
                values below ``-1`` are rejected.
            distribution_scope: Compute node IDs or host IPs eligible to host
                the sandbox when resuming a paused sandbox (ignored if the
                sandbox is already running).
            config: SDK config. Uses default (env-based) config if omitted.

        Returns:
            A :class:`Sandbox` instance connected to the existing sandbox.

        A resume that takes longer than one request continues on the server;
        CubeAPI then answers 503 with ``Retry-After``, and ``connect`` keeps
        calling for up to about 12 minutes before raising.

        Raises:
            SandboxNotFoundError: If the sandbox does not exist (HTTP 404).
            ApiError: If the timeout is ``0`` or below ``-1`` (HTTP 400), an
                overlapping lifecycle transition prevents the connection
                (HTTP 409), the sandbox's container has already exited
                (HTTP 409, permanent — do not retry), or an unexpected backend
                error occurs.
        """
        cfg = config or Config()
        s = requests.Session()
        body: dict[str, object] = {}
        if timeout is not None:
            body["timeout"] = timeout
        if distribution_scope:
            body["distributionScope"] = distribution_scope
        resp, _ = _post_until_settled(
            lambda request_timeout: s.post(
                f"{cfg.api_url}/sandboxes/{sandbox_id}/connect",
                json=body,
                headers={"Content-Type": "application/json", **_auth_headers(cfg)},
                timeout=request_timeout,
            ),
            max(cfg.request_timeout, PAUSE_RESUME_REQUEST_TIMEOUT_S),
            retry_accepted=False,
        )
        _check_response(resp)
        return cls(resp.json(), config=cfg)


    @classmethod
    def list(cls, config: Config | None = None) -> list[dict]:
        """GET /sandboxes - List all running sandboxes (v1).

        Args:
            config: SDK config. Uses default (env-based) config if omitted.

        Returns:
            A list of sandbox info dicts, each containing at least
            ``sandboxID``, ``templateID``, and ``state`` keys.
        """
        cfg = config or Config()
        s = requests.Session()
        resp = s.get(
            f"{cfg.api_url}/sandboxes",
            headers=_auth_headers(cfg),
            timeout=cfg.request_timeout,
        )
        _check_response(resp)
        return resp.json()

    @classmethod
    def list_v2(cls, config: Config | None = None) -> list[dict]:
        """GET /v2/sandboxes - List sandboxes in the E2B view (v2).

        Returns running and paused sandboxes; ``unknown`` (exited, still
        creating) is omitted unless the server is asked for it, which this
        method does not do. Use :meth:`list` for the Cube-native view that
        includes ``unknown``.

        The endpoint answers one page at a time (``limit``, 100 by default) and
        reports the next page's position in the ``x-next-token`` response
        header. This method follows that cursor until it is absent, so the
        returned list is every matching sandbox rather than only the first
        page.

        Args:
            config: SDK config. Uses default (env-based) config if omitted.

        Returns:
            A list of sandbox info dicts.
        """
        cfg = config or Config()
        s = requests.Session()
        collected: list[dict] = []
        # `nextToken` is the query parameter the endpoint declares; the empty
        # first request is what fetches page one.
        params: dict[str, str] = {}
        while True:
            resp = s.get(
                f"{cfg.api_url}/v2/sandboxes",
                headers=_auth_headers(cfg),
                params=params,
                timeout=cfg.request_timeout,
            )
            _check_response(resp)
            collected.extend(resp.json())
            # Absent (or blank) header means the last page has been returned.
            next_token = resp.headers.get("x-next-token", "")
            if not next_token:
                return collected
            params = {"nextToken": next_token}

    @classmethod
    def health(cls, config: Config | None = None) -> dict:
        """GET /health - Check the health of the CubeAPI service.

        Args:
            config: SDK config. Uses default (env-based) config if omitted.

        Returns:
            A dict with at least a ``status`` key, e.g.
            ``{"status": "ok"}``.
        """
        cfg = config or Config()
        s = requests.Session()
        resp = s.get(
            f"{cfg.api_url}/health",
            headers=_auth_headers(cfg),
            timeout=cfg.request_timeout,
        )
        _check_response(resp)
        return resp.json()


    def run_code(
        self,
        code: str,
        *,
        language: str | None = None,
        on_stdout: Callable[[OutputMessage], None] | None = None,
        on_stderr: Callable[[OutputMessage], None] | None = None,
        on_result: Callable[[Result], None] | None = None,
        on_error: Callable[[ExecutionError], None] | None = None,
        envs: Dict[str, str] | None = None,
        timeout: float | None = None,
    ) -> Execution:
        """POST /execute - Execute code inside the sandbox.

        Streams the ndjson response from the sandbox's envd process via
        CubeProxy. When ``CUBE_PROXY_NODE_IP`` is set, connections bypass
        DNS resolution using :class:`IPOverrideTransport`.

        Args:
            code: Python code to execute.
            language: Kernel language override (default: ``"python"``).
                pass ``None`` (or omit) to use the sandbox's global namespace.
            on_stdout: Callback invoked for each stdout event.
            on_stderr: Callback invoked for each stderr event.
            on_result: Callback invoked for each result event.
            on_error: Callback invoked on execution error.
            envs: Per-execution environment variables.
            timeout: Read timeout in seconds (default: no timeout).

        Returns:
            :class:`Execution` with ``.text``, ``.logs``, and ``.error``.

        Raises:
            ApiError: If the execute endpoint returns HTTP 4xx/5xx.
        """
        if self._client is None:
            self._client = self._build_data_client()

        url = f"http://{self.get_host(JUPYTER_PORT)}/execute"
        payload = {
            "code": code,
            "language": language,
            "env_vars": envs,
        }
        execution = Execution()

        with self._client.stream(
            "POST", url,
            json=payload,
            headers={"Content-Type": "application/json"},
            timeout=httpx.Timeout(
                connect=self._config.request_timeout,
                read=timeout,
                write=30,
                pool=30,
            ),
        ) as resp:
            if resp.status_code >= 400:
                raise ApiError(f"execute failed: HTTP {resp.status_code}", resp.status_code)
            for line in resp.iter_lines():
                _parse_line(execution, line,
                            on_stdout=on_stdout, on_stderr=on_stderr,
                            on_result=on_result, on_error=on_error)

        return execution


    def pause(self, *, wait: bool = True, timeout: float = 30, interval: float = 1.0) -> None:
        """POST /sandboxes/:sandboxID/pause - Pause a sandbox.

        Preserves the sandbox memory snapshot. The sandbox can be resumed
        later via :meth:`connect`.

        Args:
            wait: If ``True`` (default), poll :meth:`get_info` until the sandbox
                state becomes ``"paused"`` before returning.
            timeout: Maximum seconds to wait when ``wait=True`` (default: 30).
            interval: Polling interval in seconds (default: 1.0).

        Raises:
            SandboxNotFoundError: If the sandbox does not exist (HTTP 404).
            ApiError: If the sandbox cannot be paused (HTTP 409) or on
                unexpected backend error (HTTP 500).
            TimeoutError: If ``wait=True`` and sandbox does not reach
                ``"paused"`` state within ``timeout`` seconds.
        """
        import time
        resp = self._session.post(
            f"{self._config.api_url}/sandboxes/{self.sandbox_id}/pause",
            timeout=max(self._config.request_timeout, PAUSE_RESUME_REQUEST_TIMEOUT_S),
        )
        _check_response(resp)
        if wait:
            deadline = time.monotonic() + timeout
            while time.monotonic() < deadline:
                if self.get_info().get("state") == "paused":
                    return
                time.sleep(interval)
            raise TimeoutError(
                f"Sandbox {self.sandbox_id!r} did not reach 'paused' state within {timeout}s"
            )

    def wait_pause_remote_ready(
        self,
        *,
        timeout: float = 300.0,
        interval: float = 1.0,
    ) -> SandboxInfo:
        """Poll :meth:`get_info` until the paused sandbox's ``pause_remote_status`` is ``"ready"``.

        Args:
            timeout: Maximum seconds to wait (default: 300.0).
            interval: Polling interval in seconds (default: 1.0).

        Returns:
            The latest :class:`SandboxInfo` once ``pause_remote_status == "ready"``.

        Raises:
            RuntimeError: If the sandbox is not paused/pausing, has no
                ``pause_remote_status`` (e.g. local-only backend), or reports
                ``pause_remote_status == "failed"``.
            TimeoutError: If ``pause_remote_status`` does not reach ``"ready"``
                within ``timeout`` seconds.
        """
        import time

        if timeout <= 0:
            timeout = 300.0
        if interval <= 0:
            interval = 1.0
        deadline = time.monotonic() + timeout
        last_status: str | None = None
        while True:
            info = self.get_info()
            raw_state = info.state
            state = (
                raw_state.value
                if isinstance(raw_state, SandboxState)
                else str(raw_state or "").strip().lower()
            )
            if state == "paused":
                status = (info.pause_remote_status or "").strip().lower()
                if not status:
                    raise RuntimeError(
                        f"Sandbox {self.sandbox_id!r} is paused without pauseRemoteStatus "
                        f"(backend={info.backend!r}); remote pause replication may be unavailable"
                    )
                if status == "ready":
                    return info
                if status == "failed":
                    raise RuntimeError(
                        f"Sandbox {self.sandbox_id!r} pause remote upload failed "
                        f"(pauseSnapshotID={info.pause_snapshot_id!r})"
                    )
                last_status = status
            elif state == "pausing":
                last_status = "pausing"
            else:
                raise RuntimeError(
                    f"Sandbox {self.sandbox_id!r} is in state {state!r}, expected 'paused' or 'pausing'"
                )
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError(
                    f"Sandbox {self.sandbox_id!r} pauseRemoteStatus did not reach 'ready' "
                    f"within {timeout}s (last status: {last_status!r})"
                )
            time.sleep(min(interval, remaining))

    def resume(self, timeout: int | None = None) -> None:
        """POST /sandboxes/:sandboxID/resume - Resume a paused sandbox.

        .. deprecated::
            Use :meth:`connect` instead, which auto-resumes paused sandboxes
            and returns a fresh :class:`Sandbox` instance.

        Args:
            timeout: Sandbox TTL in seconds after resume (``None`` omits the field).
                See ``docs/guide/lifecycle.md``.

        A resume that takes longer than one request is answered 202 and
        continues on the server; ``resume`` keeps calling (each call waits
        for that resume) for up to about 12 minutes.

        Raises:
            SandboxNotFoundError: If the sandbox does not exist (HTTP 404).
            ApiError: If the sandbox is already running (HTTP 409), the
                resume is still in progress when the retry budget runs out
                (HTTP 202), or on unexpected backend error (HTTP 500).
        """
        body: dict = {}
        if timeout is not None:
            body["timeout"] = timeout
        resp, saw_accepted = _post_until_settled(
            lambda request_timeout: self._session.post(
                f"{self._config.api_url}/sandboxes/{self.sandbox_id}/resume",
                json=body,
                timeout=request_timeout,
            ),
            max(self._config.request_timeout, PAUSE_RESUME_REQUEST_TIMEOUT_S),
            retry_accepted=True,
        )
        if resp.status_code == 202:
            raise ApiError(f"sandbox {self.sandbox_id} is still resuming on the server", 202)
        if resp.status_code == 409 and saw_accepted:
            # After a 202, another caller may have collected the background
            # result first, so this call sees "already running". 409 also
            # means no capacity, so it only counts when the sandbox runs.
            try:
                running = self.get_info().get("state") == "running"
            except CubeSandboxError:
                running = False
            if running:
                return
        _check_response(resp)

    def attach_volume(self, volume, path: str, *, read_only: bool = False) -> None:
        """POST /sandboxes/:sandboxID/volumes - Mount a volume into this sandbox.

        The volume must already exist. The same volume, path, and read-only
        flag can be sent again and succeeds. A different path or flag for a
        volume that is already mounted is rejected.

        Args:
            volume: A :class:`~cubesandbox.Volume`, :class:`~cubesandbox.VolumeInfo`,
                or volume id string.
            path: Absolute path inside the sandbox, below ``/``.
            read_only: Mount the volume read-only. Defaults to ``False``.

        Raises:
            ValueError: If ``volume`` or ``path`` is not usable.
            SandboxNotFoundError: If the sandbox does not exist (HTTP 404).
            VolumeNotFoundError: If the volume does not exist (HTTP 404).
            ApiError: If the sandbox is paused, not running, the shim cannot
                hot-plug, or the volume is already mounted differently (HTTP 409).
        """
        volume_id = _resolve_volume_id(volume)
        mount_path = _validate_mount_path(path)
        if mount_path == "/":
            raise ValueError("volume mount path must be below '/'")
        resp = self._session.post(
            f"{self._config.api_url}/sandboxes/{self.sandbox_id}/volumes",
            json={"volumeID": volume_id, "path": mount_path, "readOnly": read_only},
            timeout=max(self._config.request_timeout, PAUSE_RESUME_REQUEST_TIMEOUT_S),
        )
        _check_response(resp)

    def set_timeout(self, timeout: int) -> None:
        """POST /sandboxes/:sandboxID/timeout - Set sandbox idle timeout.

        Args:
            timeout: New idle timeout in seconds. ``0`` requests immediate
                timeout; positive values set a normal TTL; ``NEVER_TIMEOUT``
                (-1) disables idle timeout entirely.

        Raises:
            SandboxNotFoundError: If the sandbox does not exist (HTTP 404).
            ApiError: If the timeout is invalid or on unexpected backend error.
        """
        resp = self._session.post(
            f"{self._config.api_url}/sandboxes/{self.sandbox_id}/timeout",
            json={"timeout": timeout},
            timeout=self._config.request_timeout,
        )
        _check_response(resp)

    def update_network(self, network: Dict[str, Any] | None = None) -> None:
        """PUT /sandboxes/:sandboxID/network - Replace the egress policy.

        Takes the whole policy as one object, including
        ``allow_internet_access``, matching E2B's ``SandboxNetworkUpdate``. The
        create path keeps ``allow_internet_access`` as a separate argument
        because E2B's create does too; the asymmetry is upstream's, and matching
        it is what lets code written against either SDK work unchanged.

        Takes effect on established connections too, not just new ones: a
        connection the new policy no longer allows is reset rather than left
        running until it closes.

        Args:
            network: The complete desired policy. A replacement, not a patch —
                an omitted key is cleared, and ``None`` clears everything.
                Accepts ``allow_out``, ``deny_out``, ``rules``,
                ``allow_internet_access``, plus the CubeSandbox extensions
                ``allow_public_traffic`` and ``mask_request_host``. ``rules``
                takes either CubeEgress's list of rules or E2B's
                ``{host: [{transform: ...}]}`` mapping.

        Raises:
            SandboxNotFoundError: If the sandbox does not exist (HTTP 404).
            ApiError: If the policy is invalid (HTTP 400), the sandbox is not
                running (HTTP 409), or on unexpected backend error.
        """
        resp = self._session.put(
            f"{self._config.api_url}/sandboxes/{self.sandbox_id}/network",
            json=_build_network_update_body(network or {}),
            timeout=self._config.request_timeout,
        )
        _check_response(resp)

    def kill(self) -> None:
        """DELETE /sandboxes/:sandboxID - Destroy a sandbox.

        Raises:
            SandboxNotFoundError: If the sandbox does not exist (HTTP 404).
            ApiError: On unexpected backend error (HTTP 500).
        """
        resp = self._session.delete(
            f"{self._config.api_url}/sandboxes/{self.sandbox_id}",
            timeout=self._config.request_timeout,
        )
        _check_response(resp)
        if self._clone_cleanup is not None:
            self._clone_cleanup.release(self.sandbox_id)

    def get_info(self) -> SandboxInfo:
        """GET /sandboxes/:sandboxID - Get sandbox detail.

        Returns:
            A :class:`SandboxInfo` exposing E2B-compatible ``snake_case``
            attributes (``sandbox_id``, ``template_id``, ``sandbox_domain``,
            ``started_at`` / ``end_at`` as ``datetime``, ``state`` as
            ``SandboxState | str | None``, ``cpu_count``, ``memory_mb``,
            ``envd_version``, ``metadata``, ``name`` ...), plus the
            CubeSandbox-specific ``disk_size_mb`` attribute. For backward
            compatibility the object is also a dict containing the raw CubeAPI
            JSON snapshot (excluding the sensitive ``envdAccessToken``), e.g.
            ``info["sandboxID"]`` or ``info.get("state")``.

        Raises:
            SandboxNotFoundError: If the sandbox does not exist (HTTP 404).
            ApiError: On unexpected backend error (HTTP 500).
        """
        resp = self._session.get(
            f"{self._config.api_url}/sandboxes/{self.sandbox_id}",
            timeout=self._config.request_timeout,
        )
        _check_response(resp)
        return SandboxInfo.from_dict(resp.json())


    def is_running(self, request_timeout: float | None = None) -> bool:
        """Report whether the sandbox is currently running (matches E2B's API).

        Checks the control-plane state first so a paused sandbox is answered
        without a data-plane probe (which could wake it). The
        envd /health probe runs only for running/unknown states.
        """
        try:
            state = self.get_info().state
        except SandboxNotFoundError:
            return False
        if state in ("paused", "pausing"):
            return False

        if self._client is None:
            self._client = self._build_data_client()
        timeout = request_timeout if request_timeout is not None else self._config.request_timeout
        # envd /health is unauthenticated, so no X-Access-Token is sent.
        try:
            resp = self._client.get(
                f"http://{self.get_host(ENVD_PORT)}/health",
                timeout=timeout,
            )
        except httpx.TransportError:
            # Unreachable proxy / stale socket / timeout — sandbox not reachable.
            return False
        if resp.status_code in (404, 502, 503, 410):
            return False
        if resp.status_code >= 400:
            raise ApiError(f"is_running failed: HTTP {resp.status_code}", resp.status_code)
        return True


    def __enter__(self) -> "Sandbox":
        return self

    def __exit__(self, *_: Any) -> None:
        try:
            self.kill()
        except CubeSandboxError:
            pass
        self.close()

    def close(self) -> None:
        """Close cached HTTP clients without destroying the sandbox."""
        self._reset_connections()

    def __del__(self) -> None:
        try:
            self.close()
        except Exception:
            pass

    def __repr__(self) -> str:
        return f"Sandbox(id={self.sandbox_id!r}, domain={self.domain!r})"


    def create_snapshot(
        self,
        name: str | None = None,
        *,
        mode: str | None = None,
        ttl_seconds: int | None = None,
    ) -> SnapshotInfo:
        """POST /sandboxes/:sandboxID/snapshots — Create a snapshot (1.1).

        A ``full`` snapshot (the default) briefly pauses the sandbox and saves
        guest memory with the filesystem.  An ``fs-only`` snapshot saves the
        filesystem alone: the guest is never paused, and a sandbox created from
        it cold-boots with the same files but fresh processes.

        The snapshot persists independently of the sandbox lifecycle;
        it remains valid even after the sandbox is killed.

        Args:
            name: Optional template name for the snapshot.  When a template
                with this name already exists the new build is attached to it
                rather than creating a new template.  Must not start with
                ``tpl-`` or ``snap-`` (HTTP 400).
            ttl_seconds: Lifetime in seconds from READY; omitted or zero means
                no expiration. Expiration refuses new use while existing
                instances retain their storage references.
            mode: ``"full"`` (default) or ``"fs-only"``.  ``"filesystem"`` is
                accepted as an alias for compatibility with E2B clients.
                Whether the cluster can produce an fs-only artifact is decided
                by the control plane and the target node, never guessed by the
                SDK; when it cannot, the call fails with
                ``snapshot_filesystem_only_unsupported_node`` (409) or a more
                specific ``snapshot_filesystem_only_*`` code.

        Returns:
            :class:`SnapshotInfo` with ``snapshot_id``, ``names``, ``mode``,
            ``backend``, and ``remote_status``.

        Raises:
            SandboxNotFoundError: If the sandbox does not exist (HTTP 404).
            ApiError: On unexpected backend error, including a control plane
                that recorded a different mode than the one requested.
        """
        payload: dict = {}
        if name is not None:
            payload["name"] = name
        if mode is not None:
            payload["mode"] = mode
        if ttl_seconds is not None:
            if type(ttl_seconds) is not int or not 0 <= ttl_seconds <= 9_223_372_036:
                raise ValueError("ttl_seconds must be an integer between 0 and 9223372036")
            payload["ttlSeconds"] = ttl_seconds
        resp = self._session.post(
            f"{self._config.api_url}/sandboxes/{self.sandbox_id}/snapshots",
            json=payload,
            timeout=max(self._config.request_timeout, SNAPSHOT_REQUEST_TIMEOUT_S),
        )
        _check_response(resp)
        return SnapshotInfo.from_dict(resp.json())

    @classmethod
    def get_snapshot(
        cls,
        snapshot_id: str,
        *,
        config: Config | None = None,
    ) -> SnapshotInfo | None:
        """Look up a single snapshot by its snapshot ID via ``GET /snapshots``."""
        sid = (snapshot_id or "").strip()
        if not sid:
            return None
        items, _ = cls.list_snapshots(name=sid, limit=100, config=config)
        for item in items:
            if item.snapshot_id == sid:
                return item
        return None

    @classmethod
    def wait_snapshot_remote_ready(
        cls,
        snapshot_id: str,
        *,
        timeout: float = 300.0,
        poll_interval: float = 1.0,
        config: Config | None = None,
    ) -> SnapshotInfo:
        """Poll :meth:`get_snapshot` until ``remote_status`` reaches ``"ready"``.

        Args:
            snapshot_id: Snapshot ID returned by :meth:`create_snapshot`.
            timeout: Maximum seconds to wait (default: 300.0).
            poll_interval: Polling interval in seconds (default: 1.0).
            config: SDK config. Uses default (env-based) config if omitted.

        Returns:
            The latest :class:`SnapshotInfo` once ``remote_status == "ready"``.

        Raises:
            RuntimeError: If the snapshot is not found, has no ``remote_status``
                (e.g. local-only backend), or reports ``remote_status == "failed"``.
            TimeoutError: If ``remote_status`` does not reach ``"ready"`` within
                ``timeout`` seconds.
        """
        import time

        if timeout <= 0:
            timeout = 300.0
        if poll_interval <= 0:
            poll_interval = 1.0
        deadline = time.monotonic() + timeout
        last_status: str | None = None
        while True:
            info = cls.get_snapshot(snapshot_id, config=config)
            if info is None:
                raise RuntimeError(f"Snapshot {snapshot_id!r} not found")
            status = (info.remote_status or "").strip().lower()
            if not status:
                raise RuntimeError(
                    f"Snapshot {snapshot_id!r} has no remoteStatus "
                    f"(backend={info.backend!r}); remote snapshot replication may be unavailable"
                )
            if status == "ready":
                return info
            if status == "failed":
                raise RuntimeError(f"Snapshot {snapshot_id!r} remote upload failed")
            last_status = status
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError(
                    f"Snapshot {snapshot_id!r} remoteStatus did not reach 'ready' "
                    f"within {timeout}s (last status: {last_status!r})"
                )
            time.sleep(min(poll_interval, remaining))

    @classmethod
    def list_snapshots(
        cls,
        *,
        sandbox_id: str | None = None,
        limit: int | None = None,
        next_token: str | None = None,
        name: str | None = None,
        config: Config | None = None,
    ) -> tuple[list[SnapshotInfo], str | None]:
        """GET /snapshots — List snapshots (1.2).

        Args:
            sandbox_id: Filter by source sandbox ID.
            limit: Page size (default: 100).
            next_token: Pagination cursor from a previous call.
            name: Filter by snapshot name or ID.
            config: SDK config.  Uses default (env-based) config if omitted.

        Returns:
            A 2-tuple of ``(snapshots, next_token)`` where *next_token* is
            ``None`` when there are no more pages.
        """
        cfg = config or Config()
        params: dict = {}
        if sandbox_id is not None:
            params["sandboxID"] = sandbox_id
        if limit is not None:
            params["limit"] = limit
        if next_token is not None:
            params["nextToken"] = next_token
        if name is not None:
            params["name"] = name
        with requests.Session() as s:
            resp = s.get(
                f"{cfg.api_url}/snapshots",
                params=params,
                headers=_auth_headers(cfg),
                timeout=cfg.request_timeout,
            )
        _check_response(resp)
        items = [SnapshotInfo.from_dict(d) for d in (resp.json() or [])]
        nt = resp.headers.get("x-next-token") or None
        return items, nt

    @classmethod
    def delete_snapshot(cls, snapshot_id: str, *, config: Config | None = None) -> bool:
        """DELETE /templates/:templateID — Delete a snapshot (1.3).

        Accepts either a snapshot ID or a snapshot name and only ever matches
        snapshots (``snapshot_only``), never templates.  Deleting the
        originating sandbox does **not** cascade-delete its snapshots.

        Args:
            snapshot_id: The ``snapshotID`` (= templateID) or snapshot name to
                delete.
            config: SDK config.  Uses default (env-based) config if omitted.

        Returns:
            ``True`` when the snapshot was deleted, ``False`` when it did not
            exist.

        Raises:
            ApiError: HTTP 409 when the name matches several snapshots (use
                the ``snap-`` ID instead); or on an unexpected error.
        """
        cfg = config or Config()
        s = requests.Session()
        resp = s.delete(
            f"{cfg.api_url}/templates/{quote(snapshot_id, safe='')}",
            params={"snapshot_only": "true"},
            headers=_auth_headers(cfg),
            timeout=max(cfg.request_timeout, SNAPSHOT_REQUEST_TIMEOUT_S),
        )
        if resp.status_code == 404:
            return False
        _check_response(resp)
        return True

    # 1.4 — create_from_snapshot is covered by Sandbox.create(template=snapshot_id).
    # See docstring of :meth:`create` for details.

    def rollback(self, snapshot_id: str) -> dict:
        """POST /sandboxes/:sandboxID/rollback — Roll back a sandbox to a snapshot (1.5).

        Reverts the sandbox's filesystem and memory to the state captured in
        *snapshot_id*.  The snapshot must belong to (or be compatible with)
        this sandbox.

        After a successful rollback the sandbox process is restarted from the
        snapshot image, which invalidates any TCP connections previously held
        open against it (jupyter-server inside the sandbox + the cube-api
        keep-alive pool). To prevent the next call (e.g. :meth:`run_code`)
        from racing against a half-closed socket, this method proactively
        closes the underlying HTTP clients so they are rebuilt lazily on
        demand. Callers don't need to do anything — ``sb.run_code(...)`` after
        ``sb.rollback(...)`` Just Works.

        Args:
            snapshot_id: Target snapshot ID.

        Returns:
            Response dict, e.g. ``{"sandboxID": ..., "snapshotID": ...,
            "status": "success"}``.

        Raises:
            SandboxNotFoundError: If the sandbox does not exist (HTTP 404).
            ApiError: On unexpected backend error.
        """
        resp = self._session.post(
            f"{self._config.api_url}/sandboxes/{self.sandbox_id}/rollback",
            json={"snapshotID": snapshot_id},
            timeout=max(self._config.request_timeout, SNAPSHOT_REQUEST_TIMEOUT_S),
        )
        _check_response(resp)
        result = resp.json()
        # Rollback restarts the sandbox VM/process — old keep-alive sockets
        # are now pointing at a torn-down kernel. Drop both client pools so
        # the next request opens a fresh connection.
        self._reset_connections()
        return result

    def _reset_connections(self) -> None:
        """Close pooled HTTP connections so they are rebuilt on next use.

        Idempotent and best-effort. Used after operations that invalidate
        the sandbox's network identity (currently :meth:`rollback`; future
        callers may include ``resume``).
        """
        if self._client is not None:
            try:
                self._client.close()
            except Exception:  # noqa: BLE001 — best-effort
                pass
            self._client = None
        # ``_session`` is a requests.Session reused for the cube-api control
        # plane. rollback responses come from cube-api (not the sandbox VM)
        # so its sockets are usually fine, but resetting is cheap insurance
        # against any intermediate proxy that drops idle conns on rollback.
        try:
            self._session.close()
        except Exception:  # noqa: BLE001
            pass
        self._session = self._build_session()

    def clone(self, n: int = 1, *, concurrency: int = 1) -> list["Sandbox"]:
        """Clone this sandbox *n* times (1.6).

        Internally this executes three steps:

        1. :meth:`create_snapshot` — capture the current state.
        2. :func:`Sandbox.create` × n — spin up *n* sandboxes from the snapshot.
        3. Attach shared cleanup state to the clones. The temporary snapshot
           is deleted after the last clone is killed through this SDK process.

        If any sandbox creation fails, **all sibling sandboxes that did
        succeed are killed** before the exception propagates. This prevents
        leaked sandboxes when a partial failure happens halfway through a
        concurrent fan-out — the alternative (returning a partial list and
        raising) loses one or the other in any caller that doesn't carefully
        wrap the call in try/except. Snapshot cleanup is best-effort and is
        process-local; server-side timeout or deletion by another process is
        not observable by this SDK instance.

        Args:
            n: Number of clones to create (default: 1).
            concurrency: Maximum number of parallel ``Sandbox.create`` calls
                (default: 1, i.e. sequential). When > 1 the calls are dispatched
                via :class:`concurrent.futures.ThreadPoolExecutor`. The effective
                worker count is ``min(n, concurrency)`` so passing a value larger
                than ``n`` is harmless. Useful for fan-out scenarios where a
                single ``create`` round-trip dominates wall time. When set to 1
                no threads are spawned and behaviour is byte-identical to the
                sequential code path.

        Returns:
            List of *n* new :class:`Sandbox` instances. Order is unspecified
            when ``concurrency > 1`` (instances appear in the order their
            backend create call returned). When ``concurrency == 1`` the
            list preserves submission order.

        Raises:
            CubeSandboxError: If snapshot creation fails, or if any
                sandbox creation fails (the first error is re-raised after
                killing every sibling that did succeed).
            ApiError: On unexpected backend error.
        """
        snapshot = self.create_snapshot()
        snap_id = snapshot.snapshot_id
        cfg = self._config

        def _create_one() -> Sandbox:
            return Sandbox.create(template=snap_id, config=cfg)

        sandboxes: list[Sandbox] = []
        first_error: BaseException | None = None
        if concurrency <= 1 or n <= 1:
            # Sequential: short-circuit on first failure to preserve the
            # historical fail-fast behaviour.
            for _ in range(n):
                try:
                    sandboxes.append(_create_one())
                except BaseException as exc:  # noqa: BLE001
                    first_error = exc
                    break
        else:
            # Local import: keeps the default (sequential) path free of
            # threading machinery for callers that never opt-in.
            from concurrent.futures import ThreadPoolExecutor, as_completed

            workers = min(n, concurrency)
            with ThreadPoolExecutor(max_workers=workers) as pool:
                futures = [pool.submit(_create_one) for _ in range(n)]
                # Drain every future — never leak a Sandbox just because
                # an earlier sibling raised. We collect successes and the
                # first exception, then decide what to do once all futures
                # have settled.
                for fut in as_completed(futures):
                    try:
                        sandboxes.append(fut.result())
                    except BaseException as exc:  # noqa: BLE001
                        if first_error is None:
                            first_error = exc
                        # Keep draining: another in-flight create may
                        # still succeed and we must not drop its result.

        cleanup = _CloneCleanup(snap_id, len(sandboxes), cfg)
        for sb in sandboxes:
            sb._clone_cleanup = cleanup

        if first_error is not None:
            # We hit at least one failure. The caller asked for *n* clones
            # and got fewer — there is no clean way to return both partial
            # successes and an exception, so kill the orphans and propagate.
            # This is "all-or-nothing" semantics for the failure case.
            for sb in sandboxes:
                try:
                    sb.kill()
                except Exception:  # noqa: BLE001 — best-effort cleanup
                    pass
            # A failed kill cannot release its ownership. Force the idempotent
            # backstop after every surviving sibling has been attempted.
            cleanup.cleanup()
            raise first_error

        if not sandboxes:
            try:
                Sandbox.delete_snapshot(snap_id, config=cfg)
            except Exception:  # noqa: BLE001 — best-effort cleanup
                pass
        return sandboxes

    def fork(
        self,
        count: int = 1,
        *,
        timeout: int | None = None,
        request_timeout: float | None = None,
    ) -> list["Sandbox" | BaseException]:
        """Fork this sandbox *count* times (server-side).

        Delegates the fork to the backend: ``POST /sandboxes/{id}/fork`` asks
        CubeMaster to snapshot this sandbox once and derive ``count`` copies in
        a single round-trip. Each fork succeeds or fails independently: the
        returned list has one entry per requested fork — a :class:`Sandbox`, or
        the ``BaseException`` that prevented it from starting. Successful forks
        are kept even when siblings fail (unlike :meth:`clone`, which is
        all-or-nothing). The temporary snapshot is managed by the server, so no
        client-side cleanup is needed. Fork concurrency is bounded server-side.

        Args:
            count: Number of forks to create, 1..100 (default: 1).
            timeout: Idle timeout in seconds per new fork (``None`` = server
                default); only affects the forks.
            request_timeout: Client-side request budget in seconds (default
                1600, sized to the server's fork budget).

        Returns:
            A list with exactly *count* entries, in request order.

        Raises:
            ValueError: If ``count`` is outside ``1..100``.
            ApiError: If the whole fork request fails before any fork was
                attempted (e.g. sandbox not found). Per-fork failures are not
                raised — they appear as exception entries in the result list.
        """
        if count < 1 or count > 100:
            raise ValueError("count must be between 1 and 100")

        payload: dict[str, Any] = {"count": count}
        if timeout is not None:
            payload["timeout"] = timeout

        resp = self._session.post(
            f"{self._config.api_url}/sandboxes/{self.sandbox_id}/fork",
            json=payload,
            timeout=request_timeout if request_timeout is not None else FORK_REQUEST_TIMEOUT_S,
        )
        _check_response(resp)

        # Body is an array with one entry per fork: {sandbox}|{error}.
        entries = resp.json() or []
        if len(entries) != count:
            raise ApiError(f"fork returned {len(entries)} results, expected {count}")

        out: list["Sandbox" | BaseException] = []
        for entry in entries:
            if isinstance(entry, dict) and entry.get("sandbox"):
                out.append(Sandbox(entry["sandbox"], config=self._config))
            else:
                err = entry.get("error", {}) if isinstance(entry, dict) else {}
                out.append(
                    ApiError(
                        err.get("message", "fork failed"),
                        ret_code=err.get("code"),
                    )
                )
        return out


    def _build_session(self) -> requests.Session:
        s = requests.Session()
        s.headers.update({"Content-Type": "application/json", **_auth_headers(self._config)})
        return s

    def _build_data_client(self) -> httpx.Client:
        """Build an HTTP client for CubeProxy-routed sandbox data-plane APIs."""
        return build_client(self._config, headers=self._traffic_token_headers())

    def _traffic_token_headers(self) -> dict[str, str]:
        """Headers that must accompany every CubeProxy data-plane request.

        When the sandbox was created with ``network.allow_public_traffic=False``,
        CubeProxy rejects unauthenticated traffic with 403. Attaching the token
        as a default header on the httpx client covers run_code, the Connect
        commands path, and filesystem read/write in one place.

        Data-plane requests are also routed through CubeAPI's auth middleware,
        which requires ``X-API-Key`` (or ``Authorization: Bearer``) whenever the
        backend is started with an auth-callback URL. We therefore attach the
        API key here as well so run_code / commands / filesystem / pty all
        authenticate. When no key is configured ``_auth_headers`` returns ``{}``
        and behavior is unchanged.
        """
        headers = _auth_headers(self._config)
        token = self.traffic_access_token
        if token:
            headers["e2b-traffic-access-token"] = token
        return headers
