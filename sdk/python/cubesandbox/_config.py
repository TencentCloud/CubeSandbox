# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

from __future__ import annotations

import os
import warnings
from dataclasses import dataclass, field
from urllib.parse import urlsplit


def _normalize_proxy_scheme(scheme: str | None, port: int) -> str:
    """Normalize data-plane scheme to ``"http"`` or ``"https"``.

    Mirrors the Go and Node SDKs' ``normalizeProxyScheme``: an empty or
    unrecognized value falls back to ``"https"`` when ``port == 443`` and
    ``"http"`` otherwise.
    """
    normalized = scheme.strip().lower() if isinstance(scheme, str) else ""
    if normalized in ("http", "https"):
        return normalized
    return "https" if port == 443 else "http"


@dataclass
class Config:
    """SDK configuration. All fields can be set via environment variables."""

    api_url: str = field(
        default_factory=lambda: os.environ.get("CUBE_API_URL", "http://127.0.0.1:3000")
    )
    api_key: str | None = field(
        default_factory=lambda: os.environ.get("CUBE_API_KEY"),
        repr=False,
    )
    template_id: str | None = field(
        default_factory=lambda: os.environ.get("CUBE_TEMPLATE_ID")
    )
    #: Template (ID or alias) used when ``Sandbox.create(mcp=...)`` is called
    #: without an explicit template. Mirrors E2B's ``mcp-gateway`` default.
    mcp_template_id: str = field(
        default_factory=lambda: os.environ.get("CUBE_MCP_TEMPLATE_ID", "mcp-gateway")
    )
    proxy_node_ip: str | None = field(
        default_factory=lambda: os.environ.get("CUBE_PROXY_NODE_IP")
    )
    proxy_port: int = field(
        default_factory=lambda: int(os.environ.get("CUBE_PROXY_PORT_HTTP", "80"))
    )
    proxy_scheme: str = field(
        default_factory=lambda: os.environ.get("CUBE_PROXY_SCHEME", "")
    )
    sandbox_domain: str = field(
        default_factory=lambda: os.environ.get("CUBE_SANDBOX_DOMAIN", "cube.app")
    )
    timeout: int = 300
    #: Per-call HTTP timeout (s) for control-plane requests. Fast routes pass
    #: this straight; the 7 long routes (pause/resume/connect, snapshot
    #: create/rollback, template+snapshot delete) floor it via
    #: ``max(request_timeout, BUDGET)`` so lowering it fail-fasts only the 16
    #: fast routes (long routes stay at their CubeAPI budgets 160 s/280 s).
    request_timeout: float = 30.0

    def __post_init__(self) -> None:
        self.api_url = self.api_url.rstrip("/")
        self.proxy_scheme = _normalize_proxy_scheme(self.proxy_scheme, self.proxy_port)
        self._warn_if_api_key_sent_in_cleartext()

    def _warn_if_api_key_sent_in_cleartext(self) -> None:
        """Warn when an API key would be sent over plain HTTP to a remote host.

        Sending ``X-API-Key`` over ``http://`` to a non-loopback address exposes
        the key to anyone on the network path. Local development against
        ``http://127.0.0.1`` is the common case and stays silent; only a remote
        cleartext endpoint triggers the warning (we warn rather than raise so the
        SDK keeps working against a plain-HTTP backend when the caller accepts
        the risk).
        """
        if not self.api_key or not self.api_url.startswith("http://"):
            return
        host = urlsplit(self.api_url).hostname or ""
        is_loopback = (
            host in ("localhost", "127.0.0.1", "::1") or host.startswith("127.")
        )
        if not is_loopback:
            warnings.warn(
                f"CUBE_API_KEY is being sent over plain HTTP to a non-loopback "
                f"host ({host!r}); use an https:// CUBE_API_URL to avoid "
                f"transmitting the API key in cleartext.",
                stacklevel=3,
            )

    def __repr__(self) -> str:
        # Mask api_key so it never leaks into logs / REPL / exception text.
        masked = "***" if self.api_key else None
        return (
            f"Config(api_url={self.api_url!r}, api_key={masked!r}, "
            f"template_id={self.template_id!r}, "
            f"mcp_template_id={self.mcp_template_id!r}, "
            f"proxy_node_ip={self.proxy_node_ip!r}, proxy_port={self.proxy_port!r}, "
            f"proxy_scheme={self.proxy_scheme!r}, "
            f"sandbox_domain={self.sandbox_domain!r}, timeout={self.timeout!r}, "
            f"request_timeout={self.request_timeout!r})"
        )


# Long-route HTTP budgets mirroring CubeAPI's per-router timeouts
# (CubeAPI/src/routes.rs): PAUSE_RESUME_ROUTE_TIMEOUT (120 s) for
# pause/resume/connect, SNAPSHOT_LONG_ROUTE_TIMEOUT (240 s) for snapshot
# create/rollback and template/snapshot deletes. Each is the route budget
# plus headroom, and floors the per-call timeout via
# max(cfg.request_timeout, BUDGET) so the default 30 s never preempts a
# legitimately-slow op while a raised request_timeout wins. Mirrors
# Sandbox.fork's FORK_REQUEST_TIMEOUT_S (1560 s + headroom).
PAUSE_RESUME_REQUEST_TIMEOUT_S = 160.0
SNAPSHOT_REQUEST_TIMEOUT_S = 280.0


def _auth_headers(cfg: "Config") -> dict[str, str]:
    """Return the ``X-API-Key`` header when an API key is configured.

    CubeAPI only enforces auth when it is started with an auth-callback URL;
    in the default deployment no callback is set and every request passes
    through unauthenticated. So the key is optional here: when
    ``CUBE_API_KEY`` / ``Config.api_key`` is unset we send no
    auth header and behavior is unchanged; when set we attach
    ``X-API-Key: <key>`` so the SDK also works against an auth-enabled backend.

    This is the single source of truth shared by the control plane
    (``sandbox``/``template`` REST calls to CubeAPI) and the data plane
    (envd requests routed through CubeProxy).
    """
    if cfg.api_key:
        return {"X-API-Key": cfg.api_key}
    return {}
