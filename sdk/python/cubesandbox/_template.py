# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any, Dict

import requests

from ._config import SNAPSHOT_REQUEST_TIMEOUT_S, Config, _auth_headers
from ._exceptions import ApiError, AuthenticationError, TemplateNotFoundError
from ._policy import _validate_allow_out_domains_require_deny_all


def _check_response(resp: requests.Response) -> None:
    if resp.ok:
        return
    try:
        msg = resp.json().get("message") or resp.json().get("detail") or resp.text
    except Exception:
        msg = resp.text or f"HTTP {resp.status_code}"
    code = resp.status_code
    if code in (401, 403):
        raise AuthenticationError(msg, code)
    if code == 404:
        raise TemplateNotFoundError(msg, code)
    raise ApiError(msg, code)


@dataclass
class TemplateBuild:
    """A template create/rebuild job or build status record."""

    build_id: str
    status: str
    template_id: str = ""
    phase: str = ""
    progress: int = 0
    error_message: str = ""
    message: str = ""
    created_at: str = ""
    finished_at: str = ""
    logs: list[str] = field(default_factory=list)
    diagnostics: dict[str, Any] | None = None

    @classmethod
    def from_dict(cls, data: dict) -> "TemplateBuild":
        return cls(
            build_id=data.get("buildID") or data.get("jobID") or data.get("build_id", ""),
            template_id=data.get("templateID") or data.get("template_id", ""),
            status=data.get("status", ""),
            phase=data.get("phase", ""),
            progress=data.get("progress", 0),
            error_message=data.get("errorMessage") or data.get("error_message", ""),
            message=data.get("message", ""),
            created_at=data.get("createdAt") or data.get("created_at", ""),
            finished_at=data.get("finishedAt") or data.get("finished_at", ""),
            logs=data.get("logs") or [],
            diagnostics=data.get("diagnostics"),
        )

    @property
    def job_id(self) -> str:
        """Alias for create/rebuild responses that use ``jobID``."""
        return self.build_id


@dataclass
class TemplateInfo:
    """Metadata for a CubeSandbox template."""

    template_id: str
    name: str = ""
    instance_type: str = ""
    version: str = ""
    status: str = ""
    last_error: str = ""
    created_at: str = ""
    image_info: str = ""
    job_id: str = ""
    public: bool = False
    cpu_count: int = 0
    memory_mb: int = 0
    replicas: list[dict] = field(default_factory=list)
    create_request: dict | None = None
    network_type: str | None = None
    allow_internet_access: bool | None = None
    builds: list[TemplateBuild] = field(default_factory=list)
    envd_version: str | None = None

    @classmethod
    def from_dict(cls, data: dict) -> "TemplateInfo":
        builds_raw = data.get("builds") or []
        aliases = data.get("aliases") or []
        return cls(
            template_id=data.get("templateID") or data.get("template_id", ""),
            name=aliases[0] if aliases else "",
            instance_type=data.get("instanceType") or data.get("instance_type", ""),
            version=data.get("version") or "",
            envd_version=data.get("envdVersion"),
            status=data.get("status") or "",
            last_error=data.get("lastError") or data.get("last_error", ""),
            created_at=data.get("createdAt") or data.get("created_at", ""),
            image_info=data.get("imageInfo") or data.get("image_info", ""),
            job_id=data.get("jobID") or data.get("job_id", ""),
            public=bool(data.get("public", False)),
            cpu_count=data.get("cpuCount") or data.get("cpu_count", 0),
            memory_mb=data.get("memoryMB") or data.get("memory_mb", 0),
            replicas=data.get("replicas") or [],
            create_request=data.get("createRequest") or data.get("create_request"),
            network_type=data.get("networkType") or data.get("network_type"),
            allow_internet_access=(
                data.get("allowInternetAccess")
                if "allowInternetAccess" in data
                else data.get("allow_internet_access")
            ),
            builds=[TemplateBuild.from_dict(b) for b in builds_raw],
        )


class Template:
    """Class-level helper for Cube template management.

    All methods are class-methods / static-methods — no instance required.

    Example::

        # List all templates
        templates = Template.list()
        for t in templates:
            print(t.template_id, t.name)

        # Build a new template from a container image (template ID is auto-generated)
        job = Template.build(
            image="python:3.11-slim",
        )
        print(job.job_id, job.status)

        # Query a specific template
        detail = Template.get("tpl-xxxxxxxxxxxxxxxxxxxxxxxx")
        print(detail.status, detail.image_info)

        # Rebuild an existing template
        Template.rebuild("tpl-xxx")

        # Delete a template
        Template.delete("tpl-xxx")
    """


    @classmethod
    def list(cls, *, config: Config | None = None) -> list[TemplateInfo]:
        """GET /templates — List all templates.

        Args:
            config: SDK config.  Uses default (env-based) config if omitted.

        Returns:
            A list of :class:`TemplateInfo` objects.

        Raises:
            ApiError: On unexpected backend error.
        """
        cfg = config or Config()
        s = requests.Session()
        resp = s.get(
            f"{cfg.api_url}/templates",
            headers=_auth_headers(cfg),
            timeout=cfg.request_timeout,
        )
        _check_response(resp)
        data = resp.json() or []
        if isinstance(data, dict):
            # Some implementations wrap the list
            data = data.get("templates") or data.get("items") or []
        return [TemplateInfo.from_dict(d) for d in data]


    @classmethod
    def get(
        cls,
        template_id: str,
        *,
        limit: int | None = None,
        next_token: str | None = None,
        config: Config | None = None,
    ) -> TemplateInfo:
        """GET /templates/:templateID — Get a template and its build history.

        Args:
            template_id: Template identifier.
            limit: Maximum number of builds to return.
            next_token: Pagination cursor for builds.
            config: SDK config.  Uses default (env-based) config if omitted.

        Returns:
            :class:`TemplateInfo` with ``builds`` populated.

        Raises:
            TemplateNotFoundError: If the template does not exist (HTTP 404).
            ApiError: On unexpected backend error.
        """
        cfg = config or Config()
        params: dict = {}
        if limit is not None:
            params["limit"] = limit
        if next_token is not None:
            params["nextToken"] = next_token
        s = requests.Session()
        resp = s.get(
            f"{cfg.api_url}/templates/{template_id}",
            params=params,
            headers=_auth_headers(cfg),
            timeout=cfg.request_timeout,
        )
        _check_response(resp)
        return TemplateInfo.from_dict(resp.json())


    @classmethod
    def build(
        cls,
        *,
        template_id: str | None = None,  # Deprecated: server always auto-generates template IDs with "tpl-" prefix.
        name: str | None = None,  # E2B template name → forwarded as stable alias.
        image: str | None = None,
        dockerfile: str | None = None,
        start_cmd: str | None = None,
        instance_type: str | None = None,
        writable_layer_size: str | None = None,
        exposed_ports: list[int] | None = None,
        probe_port: int | None = None,
        probe_path: str | None = None,
        cpu_count: int | None = None,
        memory_mb: int | None = None,
        max_cpu_count: int | None = None,
        max_memory_mb: int | None = None,
        envs: Dict[str, str] | None = None,
        allow_internet_access: bool | None = None,
        network_type: str | None = None,
        nodes: list[str] | None = None,
        registry_username: str | None = None,
        registry_password: str | None = None,
        command: list[str] | None = None,
        args: list[str] | None = None,
        dns: list[str] | None = None,
        hosts: list[dict[str, Any]] | None = None,
        allow_out: list[str] | None = None,
        deny_out: list[str] | None = None,
        enable_ivshmem: bool | None = None,
        backend: str | None = None,
        user: str | None = None,
        config: Config | None = None,
        **kwargs: Any,
    ) -> TemplateBuild:
        """POST /templates - Build (create) a new template from an image.

        Submits CubeAPI's create-from-image request and returns the async job
        accepted by CubeMaster. Poll :meth:`get_build_status` or :meth:`get`
        to watch the build finish.

        Args:
            template_id: Template ID. Deprecated: the server always auto-generates template IDs
                with the "tpl-" prefix. This parameter is accepted for backward compatibility
                but its value is ignored.
            name: E2B-compatible template name. Forwarded as ``"name"`` in the request body;
                CubeAPI derives a stable alias from it so sandboxes can reference the template
                by this name instead of the auto-generated ``tpl-*`` ID.
            image: Base container image URI (e.g. ``"python:3.11-slim"``).
            dockerfile: Not supported by CubeAPI's current template endpoint.
            start_cmd: Not supported by CubeAPI's current template endpoint.
            instance_type: CubeMaster instance type (defaults server-side).
            writable_layer_size: Writable layer size, e.g. ``"1G"``.
            exposed_ports: Container ports to expose.
            probe_port: HTTP probe port.
            probe_path: HTTP probe path.
            cpu_count: CPU in **millicores** (NOT vCPU count — e.g. ``2000`` =
                2 vCPUs). Sent as CubeAPI ``cpu``.
            memory_mb: Memory limit in MiB for the sandbox.
            max_cpu_count: Maximum hotplug vCPU ceiling in **millicores** (NOT
                vCPU count — e.g. ``8000`` = 8 vCPUs; whole vCPUs, x86_64 only).
                Sent as CubeAPI ``maxCpu``.
            max_memory_mb: Maximum hotplug memory ceiling in MiB (delta above
                ``memory_mb`` must be a multiple of 128 MiB, x86_64 only). Sent as
                CubeAPI ``maxMemory``.
            envs: Environment variables baked into the template.
            allow_internet_access: Whether sandboxes from this template may access internet.
            network_type: Network mode for the generated template, e.g. ``"tap"``.
            nodes: Limit template distribution to these node IDs or host IPs.
            registry_username: Registry username for private source images.
            registry_password: Registry password for private source images.
            command: Override container ENTRYPOINT.
            args: Override container CMD args.
            dns: Container DNS nameservers.
            hosts: Extra ``/etc/hosts`` entries for sandboxes created from this
                template. Each item is ``{"ip": "10.0.0.8", "hostnames":
                ["registry.internal"]}``. Cubelet writes them at start; they
                are not stored in the image.
            allow_out: Allowed outbound targets for CubeVS egress policy: IPv4
                addresses/CIDRs, domains, or port-scoped entries such as
                ``"203.0.113.10:993:tcp"`` / ``"example.com:icmp"``.
            deny_out: Denied outbound CIDRs for CubeVS egress policy.
            enable_ivshmem: Whether the template build sandbox should boot with ivshmem enabled.
            backend: CoW backend for this template (``"xfs"`` | ``"jfs"`` | ``"cubestor"``). Omitted keeps ``xfs``.
            user: Container user for the template build and later sandboxes.
                ``uid``, ``uid:gid``, ``username``, or ``username:gid``. The group
                must be numeric. Omitted keeps the default root user.
            config: SDK config.  Uses default (env-based) config if omitted.
            **kwargs: Extra fields forwarded verbatim to the request body.

        Returns:
            :class:`TemplateBuild` with ``job_id``, ``template_id`` and status fields.

        Raises:
            ValueError: If ``image`` is missing or unsupported fields are used.
            ApiError: On unexpected backend error.
        """
        if dockerfile is not None:
            raise ValueError("dockerfile builds are not supported by CubeAPI /templates")
        if start_cmd is not None:
            raise ValueError("start_cmd is not supported by CubeAPI /templates")
        if not image or not image.strip():
            raise ValueError("image is required")
        _validate_allow_out_domains_require_deny_all(
            allow_out,
            deny_out,
            default_deny_all=allow_internet_access is False,
        )

        cfg = config or Config()
        payload: dict = {"image": image.strip()}
        name = name.strip() if name else ""
        if name:
            payload["name"] = name
        if instance_type is not None:
            payload["instanceType"] = instance_type
        if writable_layer_size is not None:
            payload["writableLayerSize"] = writable_layer_size
        if exposed_ports is not None:
            payload["exposedPorts"] = exposed_ports
        if probe_port is not None:
            payload["probePort"] = probe_port
        if probe_path is not None:
            payload["probePath"] = probe_path
        if cpu_count is not None:
            payload["cpu"] = cpu_count
        if memory_mb is not None:
            payload["memory"] = memory_mb
        if max_cpu_count is not None:
            payload["maxCpu"] = max_cpu_count
        if max_memory_mb is not None:
            payload["maxMemory"] = max_memory_mb
        if envs is not None:
            payload["env"] = [f"{key}={value}" for key, value in envs.items()]
        if allow_internet_access is not None:
            payload["allowInternetAccess"] = allow_internet_access
        if network_type is not None:
            payload["networkType"] = network_type
        if nodes is not None:
            payload["nodes"] = nodes
        if registry_username is not None:
            payload["registryUsername"] = registry_username
        if registry_password is not None:
            payload["registryPassword"] = registry_password
        if command is not None:
            payload["command"] = command
        if args is not None:
            payload["args"] = args
        if dns is not None:
            payload["dns"] = dns
        if hosts is not None:
            payload["hosts"] = hosts
        if allow_out is not None:
            payload["allowOut"] = allow_out
        if deny_out is not None:
            payload["denyOut"] = deny_out
        if enable_ivshmem is not None:
            payload["enableIvshmem"] = enable_ivshmem
        if backend is not None:
            payload["backend"] = backend
        if user is not None:
            payload["user"] = user
        payload.update(kwargs)

        s = requests.Session()
        resp = s.post(
            f"{cfg.api_url}/templates",
            json=payload,
            headers={"Content-Type": "application/json", **_auth_headers(cfg)},
            timeout=cfg.request_timeout,
        )
        _check_response(resp)
        return TemplateBuild.from_dict(resp.json())


    @classmethod
    def rebuild(
        cls,
        template_id: str,
        *,
        config: Config | None = None,
        **extra: Any,
    ) -> TemplateBuild:
        """POST /templates/:templateID - Rebuild an existing template."""
        cfg = config or Config()
        s = requests.Session()
        resp = s.post(
            f"{cfg.api_url}/templates/{template_id}",
            json=extra,
            headers={"Content-Type": "application/json", **_auth_headers(cfg)},
            timeout=cfg.request_timeout,
        )
        _check_response(resp)
        return TemplateBuild.from_dict(resp.json())


    @classmethod
    def get_build_status(
        cls,
        template_id: str,
        build_id: str,
        *,
        config: Config | None = None,
    ) -> TemplateBuild:
        """GET /templates/:templateID/builds/:buildID/status."""
        cfg = config or Config()
        s = requests.Session()
        resp = s.get(
            f"{cfg.api_url}/templates/{template_id}/builds/{build_id}/status",
            headers=_auth_headers(cfg),
            timeout=cfg.request_timeout,
        )
        _check_response(resp)
        return TemplateBuild.from_dict(resp.json())


    @classmethod
    def get_build_logs(
        cls,
        template_id: str,
        build_id: str,
        *,
        since: int | None = None,
        limit: int | None = None,
        component: str | None = None,
        level: str | None = None,
        node: str | None = None,
        config: Config | None = None,
    ) -> dict:
        """Read one page of build events. Pass nextCursor as since to resume."""
        cfg = config or Config()
        filters = dict(since=since, limit=limit, component=component, level=level, node=node)
        s = requests.Session()
        resp = s.get(
            f"{cfg.api_url}/templates/{template_id}/builds/{build_id}/logs",
            params={k: v for k, v in filters.items() if v is not None},
            headers=_auth_headers(cfg),
            timeout=cfg.request_timeout,
        )
        _check_response(resp)
        return resp.json()


    @classmethod
    def update(
        cls,
        template_id: str,
        *,
        name: str | None = None,
        public: bool | None = None,
        cpu_count: int | None = None,
        memory_mb: int | None = None,
        start_cmd: str | None = None,
        config: Config | None = None,
        **kwargs: Any,
    ) -> TemplateInfo:
        """Template metadata updates are not supported by current CubeAPI.

        CubeAPI exposes ``PATCH /templates/:templateID`` but the handler
        returns NotImplemented. Use :meth:`rebuild` to rebuild a template or
        delete and recreate it.
        """
        raise NotImplementedError(
            "CubeAPI does not support template metadata updates; use Template.rebuild() "
            "or delete and recreate the template"
        )


    @classmethod
    def delete(cls, template_id: str, *, config: Config | None = None) -> None:
        """DELETE /templates/:templateID — Delete a template permanently.

        .. note::
            Snapshots are stored as templates.  You can also use
            :meth:`~cubesandbox.Sandbox.delete_snapshot` which calls this same
            endpoint but with slightly different error-handling semantics.

        Args:
            template_id: Template / snapshot identifier.
            config: SDK config.  Uses default (env-based) config if omitted.

        Raises:
            TemplateNotFoundError: If the template does not exist (HTTP 404).
            ApiError: On unexpected backend error.
        """
        cfg = config or Config()
        s = requests.Session()
        resp = s.delete(
            f"{cfg.api_url}/templates/{template_id}",
            headers=_auth_headers(cfg),
            timeout=max(cfg.request_timeout, SNAPSHOT_REQUEST_TIMEOUT_S),
        )
        _check_response(resp)


    @classmethod
    def set_alias(
        cls,
        template_id: str,
        alias: str | None = None,
        *,
        config: Config | None = None,
    ) -> TemplateInfo:
        """PUT /templates/:templateID/alias — Set, reassign, or clear the alias of an existing template.

        Args:
            template_id: Template identifier or current alias.
            alias: New alias. ``None`` or empty string clears the alias.
                Validated server-side against ``^[a-z0-9][a-z0-9-]{0,63}$`` with
                ``tpl-``/``snap-`` prefixes rejected.
            config: SDK config.  Uses default (env-based) config if omitted.

        Returns:
            :class:`TemplateInfo` reflecting the post-update state.

        Raises:
            ApiError: On invalid alias (HTTP 400), template not found (HTTP 404),
                or concurrent alias conflict (HTTP 409).
        """
        cfg = config or Config()
        payload = {"alias": alias or ""}
        s = requests.Session()
        resp = s.put(
            f"{cfg.api_url}/templates/{template_id}/alias",
            json=payload,
            headers={"Content-Type": "application/json", **_auth_headers(cfg)},
            timeout=cfg.request_timeout,
        )
        _check_response(resp)
        return TemplateInfo.from_dict(resp.json())
