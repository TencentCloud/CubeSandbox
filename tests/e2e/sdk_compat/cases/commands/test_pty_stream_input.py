# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""E2E verification of envd StreamInput unbuffered request streaming (#2823).

CubeProxy disables ``proxy_request_buffering`` exclusively on the two
``process.Process/StreamInput`` locations (Host routing and Path routing) so
interactive PTY / stdin callers can stream input frames over a single open
HTTP/1.1 chunked POST without waiting for client EOF.

This module verifies:
  1. Interactive PTY stdin round-trips through the CubeSandbox SDK while the
     PTY stream stays open across multiple commands.
  2. Raw chunked HTTP/1.1 ``POST`` requests to ``/process.Process/StreamInput``
     (Host routing) and ``/sandbox/<id>/49983/process.Process/StreamInput``
     (Path routing) deliver Connect-framed stdin chunks to the running guest
     process *before* the HTTP request body is closed.
"""

from __future__ import annotations

import base64
import json
import socket
import ssl
import struct
import threading
import time
import uuid
from typing import Any
from urllib.parse import urlsplit

import httpx
import pytest

from framework.capabilities import COMMANDS
from framework.config import SdkE2EConfig

ENVD_PORT = 49983
CONNECT_CONTENT_TYPE = "application/connect+json"
CONNECT_PROTOCOL_VERSION = "1"
CONNECT_COMPRESSED_FLAG = 0x01
CONNECT_END_STREAM_FLAG = 0x02

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.commands,
    pytest.mark.p1,
    pytest.mark.requires_cubeproxy,
    pytest.mark.requires_capability(COMMANDS),
]


def encode_connect_envelope(payload: dict[str, Any] | bytes, *, flags: int = 0) -> bytes:
    """Encode a Connect-RPC streaming frame (1-byte flags + BE uint32 length + body)."""
    if isinstance(payload, dict):
        raw = json.dumps(payload, separators=(",", ":")).encode("utf-8")
    elif isinstance(payload, (bytes, bytearray)):
        raw = bytes(payload)
    else:
        raise TypeError(f"unsupported Connect payload type: {type(payload).__name__}")
    if not 0 <= flags <= 0xFF:
        raise ValueError(f"Connect flags must be a uint8, got {flags}")
    return struct.pack(">BI", flags, len(raw)) + raw


def decode_connect_envelopes(raw: bytes) -> list[tuple[int, bytes]]:
    """Decode one or more concatenated Connect-RPC 5-byte envelopes."""
    frames: list[tuple[int, bytes]] = []
    offset = 0
    total = len(raw)
    while offset < total:
        if total - offset < 5:
            raise ValueError(
                f"truncated Connect envelope header at byte {offset}: "
                f"{total - offset} trailing byte(s)"
            )
        flags, length = struct.unpack(">BI", raw[offset : offset + 5])
        offset += 5
        if total - offset < length:
            raise ValueError(
                f"truncated Connect envelope body: promised {length} bytes, "
                f"got {total - offset}"
            )
        frames.append((flags, raw[offset : offset + length]))
        offset += length
    return frames


def encode_http_chunk(data: bytes) -> bytes:
    """Wrap *data* as a single HTTP/1.1 chunked-transfer-encoding chunk."""
    if not data:
        return b"0\r\n\r\n"
    return f"{len(data):x}\r\n".encode("ascii") + data + b"\r\n"


def build_stream_input_start_frame(pid: int) -> bytes:
    """Build the initial Connect frame binding StreamInput to *pid*."""
    return encode_connect_envelope({"start": {"process": {"pid": int(pid)}}})


def build_stream_input_data_frame(data: bytes, *, pty: bool = False) -> bytes:
    """Build a StreamInput data frame carrying base64-encoded stdin or pty bytes."""
    encoded = base64.b64encode(data).decode("ascii")
    field = "pty" if pty else "stdin"
    return encode_connect_envelope({"data": {"input": {field: encoded}}})


def build_stream_input_keepalive_frame() -> bytes:
    """Build a StreamInput keepalive frame."""
    return encode_connect_envelope({"keepalive": {}})


def build_stream_input_request_head(
    *,
    path: str,
    host: str,
    access_token: str | None = None,
    user: str = "root",
) -> bytes:
    """Render HTTP/1.1 chunked POST headers for ``process.Process/StreamInput``."""
    auth_token = base64.b64encode(f"{user}:".encode("utf-8")).decode("ascii")
    lines = [
        f"POST {path} HTTP/1.1",
        f"Host: {host}",
        f"Content-Type: {CONNECT_CONTENT_TYPE}",
        f"Connect-Protocol-Version: {CONNECT_PROTOCOL_VERSION}",
        "Connect-Content-Encoding: identity",
        "Accept-Encoding: identity",
        "Transfer-Encoding: chunked",
        "Connection: close",
        f"Authorization: Basic {auth_token}",
    ]
    if access_token:
        lines.append(f"X-Access-Token: {access_token}")
    return ("\r\n".join(lines) + "\r\n\r\n").encode("ascii")


def _envd_access_token(sdk_sandbox) -> str | None:
    raw = getattr(sdk_sandbox, "raw_sandbox", None)
    if raw is None:
        return None
    for attr in ("_envd_access_token", "envd_access_token"):
        val = getattr(raw, attr, None)
        if val:
            return str(val)
    data = getattr(raw, "_data", None)
    if isinstance(data, dict):
        val = data.get("envdAccessToken") or data.get("envd_access_token")
        if val:
            return str(val)
    return None


def _resolve_proxy_target(
    sdk_sandbox,
    config: SdkE2EConfig,
    route_style: str,
) -> tuple[str, int, bool, str, str]:
    """Return ``(dial_host, dial_port, use_tls, host_header, request_path)``."""
    sandbox_id = sdk_sandbox.sandbox_id
    if config.cube_proxy_node_ip:
        dial_host = config.cube_proxy_node_ip
        dial_port = config.cube_proxy_port_http
        use_tls = False
        if route_style == "host":
            host_header = f"{ENVD_PORT}-{sandbox_id}.{config.cube_sandbox_domain}"
            path = "/process.Process/StreamInput"
        else:
            host_header = f"{dial_host}:{dial_port}"
            path = f"/sandbox/{sandbox_id}/{ENVD_PORT}/process.Process/StreamInput"
        return dial_host, dial_port, use_tls, host_header, path

    raw_host = sdk_sandbox.get_host(ENVD_PORT).rstrip("/")
    url = raw_host if raw_host.startswith(("http://", "https://")) else f"http://{raw_host}"
    parts = urlsplit(url)
    use_tls = parts.scheme == "https"
    dial_host = parts.hostname or ""
    if not dial_host:
        pytest.skip(f"cannot determine CubeProxy host from {raw_host!r}")
    dial_port = parts.port or (443 if use_tls else 80)
    host_header = parts.netloc
    path = (
        "/process.Process/StreamInput"
        if route_style == "host"
        else f"/sandbox/{sandbox_id}/{ENVD_PORT}/process.Process/StreamInput"
    )
    return dial_host, dial_port, use_tls, host_header, path


def _open_tcp_connection(host: str, port: int, *, use_tls: bool, timeout: float = 10.0):
    sock = socket.create_connection((host, port), timeout=timeout)
    sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
    if use_tls:
        ctx = ssl.create_default_context()
        sock = ctx.wrap_socket(sock, server_hostname=host)
    return sock


def _start_stdin_sink_process(
    sdk_sandbox,
    config: SdkE2EConfig,
    probe_path: str,
    access_token: str | None,
) -> tuple[int, Any, Any]:
    """Start a stdin-enabled guest process via envd ``Start`` that flushes each line to *probe_path*.

    Returns ``(pid, response_ctx, client)``; caller must close both in ``finally``.
    """
    sandbox_id = sdk_sandbox.sandbox_id
    if config.cube_proxy_node_ip:
        base_url = f"http://{config.cube_proxy_node_ip}:{config.cube_proxy_port_http}"
        host_header = f"{ENVD_PORT}-{sandbox_id}.{config.cube_sandbox_domain}"
    else:
        raw_host = sdk_sandbox.get_host(ENVD_PORT).rstrip("/")
        base_url = raw_host if raw_host.startswith(("http://", "https://")) else f"http://{raw_host}"
        host_header = None

    script = (
        "import sys\n"
        f"with open({probe_path!r}, 'a', buffering=1) as fh:\n"
        "    for line in sys.stdin:\n"
        "        fh.write(line)\n"
        "        fh.flush()\n"
    )
    payload = {
        "process": {
            "cmd": "python3",
            "args": ["-u", "-c", script],
        },
        "stdin": True,
    }
    auth_token = base64.b64encode(b"root:").decode("ascii")
    headers = {
        "Content-Type": CONNECT_CONTENT_TYPE,
        "Connect-Protocol-Version": CONNECT_PROTOCOL_VERSION,
        "Connect-Content-Encoding": "identity",
        "Accept-Encoding": "identity",
        "Authorization": f"Basic {auth_token}",
    }
    if host_header:
        headers["Host"] = host_header
    if access_token:
        headers["X-Access-Token"] = access_token

    client = httpx.Client(timeout=config.command_timeout)
    resp_ctx = client.stream(
        "POST",
        f"{base_url}/process.Process/Start",
        content=encode_connect_envelope(payload),
        headers=headers,
    )
    resp = resp_ctx.__enter__()
    try:
        assert resp.status_code == 200, (
            f"envd Process.Start failed: HTTP {resp.status_code}"
        )
        buf = bytearray()
        for chunk in resp.iter_raw():
            if not chunk:
                continue
            buf.extend(chunk)
            while len(buf) >= 5:
                flags, length = struct.unpack(">BI", buf[:5])
                if len(buf) < 5 + length:
                    break
                body = bytes(buf[5 : 5 + length])
                del buf[: 5 + length]
                if flags & CONNECT_END_STREAM_FLAG:
                    raise AssertionError(
                        f"envd Process.Start ended before start event: {body!r}"
                    )
                event = json.loads(body.decode("utf-8")).get("event") or {}
                start = event.get("start") or {}
                if "pid" in start:
                    return int(start["pid"]), resp_ctx, client
        raise AssertionError("envd Process.Start stream closed without start event")
    except BaseException:
        try:
            resp_ctx.__exit__(None, None, None)
        finally:
            client.close()
        raise


def _wait_for_file_substring(
    sdk_sandbox,
    path: str,
    needle: str,
    *,
    timeout: float = 5.0,
) -> str:
    deadline = time.monotonic() + timeout
    last_content = ""
    while time.monotonic() < deadline:
        try:
            last_content = sdk_sandbox.read_file(path)
        except Exception:  # noqa: BLE001 - file may not be created yet
            last_content = ""
        if needle in last_content:
            return last_content
        time.sleep(0.2)
    raise AssertionError(
        f"expected {needle!r} in {path!r} within {timeout}s while StreamInput "
        f"request remained open; last content={last_content!r}"
    )


def _read_http_response(sock, *, timeout: float = 5.0) -> bytes:
    sock.settimeout(timeout)
    chunks: list[bytes] = []
    while True:
        try:
            data = sock.recv(4096)
        except socket.timeout:
            break
        if not data:
            break
        chunks.append(data)
    return b"".join(chunks)


def test_pty_interactive_stdin_streams_without_waiting_for_eof(
    sdk_sandbox,
    sdk_e2e_config: SdkE2EConfig,
):
    """CubeSandbox SDK PTY delivers interactive stdin prompts before EOF."""
    if sdk_sandbox.backend != "cubesandbox":
        pytest.skip(f"SDK PTY handle test is specific to cubesandbox backend (got {sdk_sandbox.backend!r})")
    raw_sandbox = sdk_sandbox.raw_sandbox
    pty = getattr(raw_sandbox, "pty", None)
    if pty is None:
        pytest.skip("sandbox backend does not expose .pty interface")

    from cubesandbox import PtySize

    handle = pty.create(
        PtySize(rows=24, cols=80),
        timeout=sdk_e2e_config.command_timeout,
    )
    output = bytearray()
    cond = threading.Condition()
    reader_error: list[BaseException] = []

    def _drain() -> None:
        try:
            for chunk in handle:
                with cond:
                    output.extend(chunk)
                    cond.notify_all()
        except BaseException as exc:  # noqa: BLE001
            with cond:
                reader_error.append(exc)
                cond.notify_all()

    def _wait_output(needle: bytes, timeout: float = 10.0) -> None:
        deadline = time.monotonic() + timeout
        with cond:
            while needle not in output:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise AssertionError(
                        f"did not observe {needle!r} in PTY output within {timeout}s; "
                        f"output={bytes(output)!r} reader_error={reader_error!r}"
                    )
                cond.wait(timeout=min(remaining, 0.5))

    reader = threading.Thread(target=_drain, daemon=True)
    reader.start()
    try:
        # Format the markers with printf so the typed command line itself does
        # not contain the literal target token; seeing the marker proves bash
        # received, executed, and emitted the command while the PTY stayed open.
        handle.send_stdin("printf '%s_%s\\n' PTY_MARKER 1\n")
        _wait_output(b"PTY_MARKER_1")

        handle.send_stdin("printf '%s_%s\\n' PTY_MARKER 2\n")
        _wait_output(b"PTY_MARKER_2")
    finally:
        try:
            handle.kill()
        except Exception:  # noqa: BLE001
            pass
        handle.disconnect()
        reader.join(timeout=5.0)


@pytest.mark.parametrize("route_style", ["host", "path"])
def test_stream_input_unbuffered_over_host_and_path_routes(
    sdk_sandbox,
    sdk_e2e_config: SdkE2EConfig,
    route_style: str,
):
    """Chunked StreamInput frames reach envd immediately while POST stays open.

    Proves CubeProxy keeps ``proxy_request_buffering off`` on both:
      - Host routing: ``POST /process.Process/StreamInput``
      - Path routing: ``POST /sandbox/<id>/49983/process.Process/StreamInput``
    """
    dial_host, dial_port, use_tls, host_header, request_path = _resolve_proxy_target(
        sdk_sandbox,
        sdk_e2e_config,
        route_style,
    )
    access_token = _envd_access_token(sdk_sandbox)
    probe_path = f"/tmp/stream_in_probe_{route_style}_{uuid.uuid4().hex[:8]}.txt"
    pid, start_ctx, start_client = _start_stdin_sink_process(
        sdk_sandbox,
        sdk_e2e_config,
        probe_path,
        access_token,
    )
    sock = None
    try:
        sock = _open_tcp_connection(dial_host, dial_port, use_tls=use_tls, timeout=10.0)
        sock.sendall(
            build_stream_input_request_head(
                path=request_path,
                host=host_header,
                access_token=access_token,
            )
        )
        # Send start + keepalive + chunk 1 WITHOUT closing the chunked HTTP body.
        sock.sendall(encode_http_chunk(build_stream_input_start_frame(pid)))
        sock.sendall(encode_http_chunk(build_stream_input_keepalive_frame()))
        sock.sendall(encode_http_chunk(build_stream_input_data_frame(b"chunk-one\n")))

        content_after_first = _wait_for_file_substring(
            sdk_sandbox, probe_path, "chunk-one", timeout=5.0
        )
        assert "chunk-one" in content_after_first

        # Send chunk 2 on the same still-open StreamInput request body.
        sock.sendall(encode_http_chunk(build_stream_input_data_frame(b"chunk-two\n")))
        content_after_second = _wait_for_file_substring(
            sdk_sandbox, probe_path, "chunk-two", timeout=5.0
        )
        assert "chunk-one" in content_after_second
        assert "chunk-two" in content_after_second

        # Now cleanly terminate the chunked request body and inspect envd's reply.
        sock.sendall(encode_http_chunk(b""))
        raw_response = _read_http_response(sock, timeout=5.0)
        status_line = raw_response.split(b"\r\n", 1)[0]
        assert b" 200 " in status_line, (
            f"StreamInput ({route_style}) expected HTTP 200; "
            f"got {status_line!r} full={raw_response[:300]!r}"
        )
        assert b'"error"' not in raw_response, (
            f"StreamInput ({route_style}) returned Connect error: {raw_response[:300]!r}"
        )
    finally:
        if sock is not None:
            try:
                sock.close()
            except Exception:  # noqa: BLE001
                pass
        try:
            start_ctx.__exit__(None, None, None)
        except Exception:  # noqa: BLE001
            pass
        try:
            start_client.close()
        except Exception:  # noqa: BLE001
            pass
        try:
            sdk_sandbox.run_command(
                f"kill -9 {pid} 2>/dev/null || true; rm -f {probe_path}",
                timeout=sdk_e2e_config.command_timeout,
            )
        except Exception:  # noqa: BLE001
            pass
