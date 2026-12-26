# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

from __future__ import annotations

import ssl

import httpx

from ._config import Config


class IPOverrideTransport(httpx.HTTPTransport):
    """Routes all TCP connections to a fixed IP:port while preserving the Host header.

    Equivalent to ``curl --resolve host:port:ip``.
    Used when ``CUBE_PROXY_NODE_IP`` is set to bypass DNS resolution of ``*.cube.app``.
    For HTTPS requests, the virtual hostname is also forwarded as ``sni_hostname``
    so TLS SNI and certificate verification match the sandbox host rather than the
    proxy IP.
    """

    def __init__(self, ip: str, port: int, ssl_context: ssl.SSLContext | None = None, **kw):
        super().__init__(verify=ssl_context or True, **kw)
        self._ip = ip
        self._port = port

    def handle_request(self, request: httpx.Request) -> httpx.Response:
        original_raw_host = request.url.raw_host
        url = request.url.copy_with(host=self._ip, port=self._port)
        # Buffer streaming request bodies before copying, otherwise
        # request.content may raise RequestNotRead for multipart uploads.
        request.read()
        extensions = dict(request.extensions)
        if request.url.scheme == "https" and original_raw_host and "sni_hostname" not in extensions:
            # Pin TLS SNI and certificate hostname verification to the virtual
            # sandbox host rather than self._ip (mirrors Node/Go SDKs).
            extensions["sni_hostname"] = original_raw_host.decode("ascii")
        raw_headers = list(request.headers.raw)
        if original_raw_host and not any(k.lower() == b"host" for k, _ in raw_headers):
            raw_headers.append((b"Host", original_raw_host))
        proxied = httpx.Request(
            method=request.method,
            url=url,
            headers=raw_headers,
            content=request.content,
            # httpx carries per-request timeouts (and TLS SNI) in extensions;
            # without this the rebuilt request has none and proxied calls can
            # block forever or fail TLS verification against the proxy IP.
            extensions=extensions,
        )
        return super().handle_request(proxied)


def build_client(config: Config, headers: dict[str, str] | None = None) -> httpx.Client:
    """Build an httpx client for sandbox stream requests.

    When ``config.proxy_node_ip`` is set, all connections are routed directly
    to that IP, bypassing DNS. The ``Host`` header retains the virtual hostname
    so CubeProxy can route to the correct sandbox.

    ``headers`` are set as default headers on the client so they apply to every
    request without each call site having to pass them. Used to attach the
    per-sandbox ``e2b-traffic-access-token`` header when the sandbox restricts
    public traffic.
    """
    if config.proxy_node_ip:
        transport = IPOverrideTransport(config.proxy_node_ip, config.proxy_port)
    else:
        transport = httpx.HTTPTransport()

    return httpx.Client(
        transport=transport,
        timeout=httpx.Timeout(connect=config.request_timeout, read=None, write=30, pool=30),
        follow_redirects=True,
        headers=headers,
    )
