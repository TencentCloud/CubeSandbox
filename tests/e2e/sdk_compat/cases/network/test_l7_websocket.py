# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""End-to-end outbound WebSocket (ws://) through CubeVS TPROXY -> CubeEgress.

Runs a lightweight stdlib-only RFC 6455 WebSocket & HTTP echo listener in the
test process on an ephemeral port and connects from inside the sandbox using a
stdlib-only Python WebSocket client (no external ``websockets`` dependency).

Because the listener binds on the host, the suite must execute on the sandbox
compute node; it skips cleanly when ``cube-dev`` is absent.
"""

from __future__ import annotations

import base64
import hashlib
import json
import os
import socket
import struct
import subprocess
import threading
import uuid
from collections.abc import Callable, Iterator
from contextlib import contextmanager
from typing import Any

import pytest
from adapters import create_adapter_with_capacity_retry
from framework.assertions import assert_command_ok
from framework.capabilities import (
    NETWORK_L7_CUSTOM_PORT,
    NETWORK_NODE_LOCAL,
    require_capabilities,
)
from framework.cleanup import safe_kill
from framework.config import SdkE2EConfig
from framework.network_probe import node_ipv4

WS_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
WS_OP_CONTINUATION = 0x0
WS_OP_TEXT = 0x1
WS_OP_BINARY = 0x2
WS_OP_CLOSE = 0x8
WS_OP_PING = 0x9
WS_OP_PONG = 0xA

INJECT_HEADER = "X-Cube-WS-Inject"

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.network,
    pytest.mark.p1,
    pytest.mark.requires_capability(NETWORK_NODE_LOCAL),
    pytest.mark.requires_capability(NETWORK_L7_CUSTOM_PORT),
]


def ws_accept_key(key: str) -> str:
    """Compute the RFC 6455 Section 1.3 Sec-WebSocket-Accept header value."""
    digest = hashlib.sha1((key.strip() + WS_GUID).encode("ascii")).digest()
    return base64.b64encode(digest).decode("ascii")


def ws_encode_frame(
    payload: bytes,
    *,
    opcode: int = WS_OP_TEXT,
    mask: bool = False,
    fin: bool = True,
    mask_key: bytes | None = None,
) -> bytes:
    """Encode a single RFC 6455 WebSocket frame."""
    first = (0x80 if fin else 0x00) | (opcode & 0x0F)
    length = len(payload)
    mask_bit = 0x80 if mask else 0x00

    header = bytearray([first])
    if length < 126:
        header.append(mask_bit | length)
    elif length < 65536:
        header.append(mask_bit | 126)
        header.extend(struct.pack("!H", length))
    else:
        header.append(mask_bit | 127)
        header.extend(struct.pack("!Q", length))

    if mask:
        key = mask_key if mask_key is not None else os.urandom(4)
        if len(key) != 4:
            raise ValueError(f"RFC 6455 mask_key must be 4 bytes; got {len(key)}")
        header.extend(key)
        masked = bytes(b ^ key[i & 3] for i, b in enumerate(payload))
        return bytes(header) + masked

    return bytes(header) + payload


def ws_recv_exact(sock: socket.socket, n: int) -> bytes:
    """Read exactly *n* bytes from *sock*, raising EOFError on early close."""
    chunks: list[bytes] = []
    remaining = n
    while remaining > 0:
        chunk = sock.recv(remaining)
        if not chunk:
            raise EOFError(f"socket closed with {remaining} of {n} bytes remaining")
        chunks.append(chunk)
        remaining -= len(chunk)
    return b"".join(chunks)


def ws_decode_frame(
    recv_exact: Callable[[int], bytes],
) -> tuple[bool, int, bytes]:
    """Decode one RFC 6455 frame using *recv_exact*, returning ``(fin, opcode, payload)``."""
    b0, b1 = recv_exact(2)
    fin = bool(b0 & 0x80)
    opcode = b0 & 0x0F
    masked = bool(b1 & 0x80)
    length = b1 & 0x7F

    if length == 126:
        (length,) = struct.unpack("!H", recv_exact(2))
    elif length == 127:
        (length,) = struct.unpack("!Q", recv_exact(8))

    mask_key = recv_exact(4) if masked else None
    payload = recv_exact(length) if length else b""
    if mask_key is not None:
        payload = bytes(b ^ mask_key[i & 3] for i, b in enumerate(payload))
    return fin, opcode, payload


class _BufferedSocketReader:
    """Minimal buffered reader so leftover bytes after HTTP headers stay intact."""

    def __init__(self, sock: socket.socket) -> None:
        self._sock = sock
        self._buf = bytearray()

    def read_until(self, delimiter: bytes, *, max_bytes: int = 65536) -> bytes:
        while True:
            idx = self._buf.find(delimiter)
            if idx != -1:
                end = idx + len(delimiter)
                out = bytes(self._buf[:end])
                del self._buf[:end]
                return out
            if len(self._buf) >= max_bytes:
                raise ValueError("HTTP header exceeded maximum length")
            chunk = self._sock.recv(4096)
            if not chunk:
                raise EOFError("socket closed before delimiter")
            self._buf.extend(chunk)

    def read_exact(self, n: int) -> bytes:
        while len(self._buf) < n:
            chunk = self._sock.recv(max(4096, n - len(self._buf)))
            if not chunk:
                raise EOFError(
                    f"socket closed with {n - len(self._buf)} of {n} bytes remaining"
                )
            self._buf.extend(chunk)
        out = bytes(self._buf[:n])
        del self._buf[:n]
        return out


class _WebSocketEchoServer:
    """Minimal stdlib-only HTTP + RFC 6455 WebSocket echo server."""

    def __init__(self, bind_host: str = "0.0.0.0", port: int = 0) -> None:
        self._sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self._sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self._sock.bind((bind_host, port))
        self._sock.listen(16)
        self._sock.settimeout(0.2)
        self.port: int = int(self._sock.getsockname()[1])
        self._stop = threading.Event()
        self._lock = threading.Lock()
        self._requests: list[dict[str, Any]] = []
        self._accept_thread = threading.Thread(target=self._serve, daemon=True)

    @property
    def requests(self) -> list[dict[str, Any]]:
        with self._lock:
            return list(self._requests)

    def start(self) -> None:
        self._accept_thread.start()

    def close(self) -> None:
        self._stop.set()
        try:
            self._sock.close()
        except OSError:
            pass
        self._accept_thread.join(timeout=2)

    def _serve(self) -> None:
        while not self._stop.is_set():
            try:
                conn, addr = self._sock.accept()
            except socket.timeout:
                continue
            except OSError:
                break
            worker = threading.Thread(
                target=self._handle_client, args=(conn, addr), daemon=True
            )
            worker.start()

    def _handle_client(self, conn: socket.socket, _addr: tuple[str, int]) -> None:
        conn.settimeout(10.0)
        reader = _BufferedSocketReader(conn)
        try:
            raw_head = reader.read_until(b"\r\n\r\n")
            head_text = raw_head[:-4].decode("iso-8859-1")
            lines = head_text.split("\r\n")
            if not lines or len(lines[0].split(" ", 2)) < 2:
                return
            method, path = lines[0].split(" ", 2)[:2]
            raw_headers: dict[str, str] = {}
            headers_lower: dict[str, str] = {}
            for line in lines[1:]:
                if ":" not in line:
                    continue
                name, value = line.split(":", 1)
                name_s = name.strip()
                value_s = value.strip()
                raw_headers[name_s] = value_s
                headers_lower[name_s.lower()] = value_s

            with self._lock:
                self._requests.append(
                    {
                        "method": method,
                        "path": path,
                        "headers": headers_lower,
                        "raw_headers": raw_headers,
                    }
                )

            upgrade = headers_lower.get("upgrade", "").lower()
            ws_key = headers_lower.get("sec-websocket-key", "")
            if upgrade == "websocket" and ws_key:
                accept = ws_accept_key(ws_key)
                handshake = (
                    "HTTP/1.1 101 Switching Protocols\r\n"
                    "Upgrade: websocket\r\n"
                    "Connection: Upgrade\r\n"
                    f"Sec-WebSocket-Accept: {accept}\r\n"
                    "\r\n"
                ).encode("ascii")
                conn.sendall(handshake)
                self._ws_echo_loop(conn, reader)
                return

            payload = json.dumps(
                {
                    "method": method,
                    "path": path,
                    "headers": raw_headers,
                }
            ).encode("utf-8")
            response = (
                "HTTP/1.1 200 OK\r\n"
                "Content-Type: application/json\r\n"
                f"Content-Length: {len(payload)}\r\n"
                "Connection: close\r\n"
                "\r\n"
            ).encode("ascii") + payload
            conn.sendall(response)
        except (EOFError, OSError, ValueError):
            pass
        finally:
            try:
                conn.close()
            except OSError:
                pass

    def _ws_echo_loop(
        self, conn: socket.socket, reader: _BufferedSocketReader
    ) -> None:
        while not self._stop.is_set():
            try:
                _fin, opcode, payload = ws_decode_frame(reader.read_exact)
            except (EOFError, OSError):
                break
            if opcode == WS_OP_TEXT:
                conn.sendall(ws_encode_frame(payload, opcode=WS_OP_TEXT, mask=False))
            elif opcode == WS_OP_PING:
                conn.sendall(ws_encode_frame(payload, opcode=WS_OP_PONG, mask=False))
            elif opcode == WS_OP_CLOSE:
                try:
                    conn.sendall(
                        ws_encode_frame(b"", opcode=WS_OP_CLOSE, mask=False)
                    )
                except OSError:
                    pass
                break


@contextmanager
def websocket_echo_server(
    bind_host: str = "0.0.0.0", port: int = 0
) -> Iterator[_WebSocketEchoServer]:
    try:
        server = _WebSocketEchoServer(bind_host=bind_host, port=port)
    except OSError as exc:
        pytest.skip(f"cannot bind node-local WebSocket echo listener ({exc})")
    server.start()
    try:
        yield server
    finally:
        server.close()


def _require_cube_dev() -> None:
    try:
        subprocess.check_output(
            ["ip", "-4", "-o", "addr", "show", "dev", "cube-dev"], text=True
        )
    except (OSError, subprocess.CalledProcessError) as exc:
        pytest.skip(
            "cube-dev is not on this host; node-local WebSocket cases run on "
            f"the sandbox node ({exc})"
        )


def _ws_client_command(
    host: str,
    port: int,
    path: str,
    messages: list[str],
    *,
    timeout: int = 10,
) -> str:
    """Return a guest command that performs an RFC 6455 handshake + text echo."""
    return (
        "python3 - <<'PY'\n"
        "import base64, hashlib, json, os, socket, struct\n"
        f"host = {host!r}\n"
        f"port = {port!r}\n"
        f"path = {path!r}\n"
        f"messages = {messages!r}\n"
        f"timeout = {timeout!r}\n"
        f"GUID = {WS_GUID!r}\n"
        "\n"
        "def encode_frame(data, opcode=0x1):\n"
        "    mask_key = os.urandom(4)\n"
        "    header = bytearray([0x80 | (opcode & 0x0F)])\n"
        "    n = len(data)\n"
        "    if n < 126:\n"
        "        header.append(0x80 | n)\n"
        "    elif n < 65536:\n"
        "        header.append(0x80 | 126)\n"
        "        header.extend(struct.pack('!H', n))\n"
        "    else:\n"
        "        header.append(0x80 | 127)\n"
        "        header.extend(struct.pack('!Q', n))\n"
        "    header.extend(mask_key)\n"
        "    masked = bytes(b ^ mask_key[i & 3] for i, b in enumerate(data))\n"
        "    return bytes(header) + masked\n"
        "\n"
        "class Reader:\n"
        "    def __init__(self, s):\n"
        "        self.s = s\n"
        "        self.buf = bytearray()\n"
        "    def read_until(self, delim):\n"
        "        while True:\n"
        "            i = self.buf.find(delim)\n"
        "            if i != -1:\n"
        "                end = i + len(delim)\n"
        "                out = bytes(self.buf[:end])\n"
        "                del self.buf[:end]\n"
        "                return out\n"
        "            chunk = self.s.recv(4096)\n"
        "            if not chunk:\n"
        "                raise EOFError('closed before header end')\n"
        "            self.buf.extend(chunk)\n"
        "    def read_exact(self, n):\n"
        "        while len(self.buf) < n:\n"
        "            chunk = self.s.recv(max(4096, n - len(self.buf)))\n"
        "            if not chunk:\n"
        "                raise EOFError('closed before frame complete')\n"
        "            self.buf.extend(chunk)\n"
        "        out = bytes(self.buf[:n])\n"
        "        del self.buf[:n]\n"
        "        return out\n"
        "    def read_rest(self):\n"
        "        while True:\n"
        "            try:\n"
        "                chunk = self.s.recv(4096)\n"
        "            except socket.timeout:\n"
        "                break\n"
        "            if not chunk:\n"
        "                break\n"
        "            self.buf.extend(chunk)\n"
        "        return bytes(self.buf)\n"
        "\n"
        "def decode_frame(reader):\n"
        "    b0, b1 = reader.read_exact(2)\n"
        "    opcode = b0 & 0x0F\n"
        "    masked = bool(b1 & 0x80)\n"
        "    length = b1 & 0x7F\n"
        "    if length == 126:\n"
        "        (length,) = struct.unpack('!H', reader.read_exact(2))\n"
        "    elif length == 127:\n"
        "        (length,) = struct.unpack('!Q', reader.read_exact(8))\n"
        "    key = reader.read_exact(4) if masked else None\n"
        "    payload = reader.read_exact(length) if length else b''\n"
        "    if key is not None:\n"
        "        payload = bytes(b ^ key[i & 3] for i, b in enumerate(payload))\n"
        "    return opcode, payload\n"
        "\n"
        "ws_key = base64.b64encode(os.urandom(16)).decode('ascii')\n"
        "expected_accept = base64.b64encode(\n"
        "    hashlib.sha1((ws_key + GUID).encode('ascii')).digest()\n"
        ").decode('ascii')\n"
        "out = {'status': None, 'headers': {}, 'accept_ok': False, 'echoed': [], 'body': ''}\n"
        "try:\n"
        "    with socket.create_connection((host, port), timeout=timeout) as sock:\n"
        "        sock.settimeout(timeout)\n"
        "        req = (\n"
        "            f'GET {path} HTTP/1.1\\r\\n'\n"
        "            f'Host: {host}:{port}\\r\\n'\n"
        "            'Upgrade: websocket\\r\\n'\n"
        "            'Connection: Upgrade\\r\\n'\n"
        "            f'Sec-WebSocket-Key: {ws_key}\\r\\n'\n"
        "            'Sec-WebSocket-Version: 13\\r\\n'\n"
        "            '\\r\\n'\n"
        "        ).encode('ascii')\n"
        "        sock.sendall(req)\n"
        "        reader = Reader(sock)\n"
        "        raw_head = reader.read_until(b'\\r\\n\\r\\n')[:-4].decode('iso-8859-1')\n"
        "        lines = raw_head.split('\\r\\n')\n"
        "        parts = lines[0].split(' ', 2)\n"
        "        status = int(parts[1])\n"
        "        headers = {}\n"
        "        for line in lines[1:]:\n"
        "            if ':' in line:\n"
        "                k, v = line.split(':', 1)\n"
        "                headers[k.strip().lower()] = v.strip()\n"
        "        out['status'] = status\n"
        "        out['headers'] = headers\n"
        "        if status == 101:\n"
        "            out['accept_ok'] = headers.get('sec-websocket-accept') == expected_accept\n"
        "            for msg in messages:\n"
        "                sock.sendall(encode_frame(msg.encode('utf-8'), opcode=0x1))\n"
        "                opcode, payload = decode_frame(reader)\n"
        "                if opcode != 0x1:\n"
        "                    raise RuntimeError(f'unexpected opcode {opcode}')\n"
        "                out['echoed'].append(payload.decode('utf-8'))\n"
        "            sock.sendall(encode_frame(b'', opcode=0x8))\n"
        "            try:\n"
        "                sock.settimeout(2)\n"
        "                decode_frame(reader)\n"
        "            except Exception:\n"
        "                pass\n"
        "        else:\n"
        "            cl = headers.get('content-length')\n"
        "            if cl and cl.isdigit():\n"
        "                body_bytes = reader.read_exact(int(cl))\n"
        "            else:\n"
        "                body_bytes = reader.read_rest()\n"
        "            out['body'] = body_bytes.decode('utf-8', errors='replace')\n"
        "except Exception as exc:\n"
        "    out['error'] = f'{type(exc).__name__}:{exc}'\n"
        "print('RESULT:' + json.dumps(out))\n"
        "PY"
    )


def _raw_http_get_command(
    host: str,
    port: int,
    path: str,
    extra_headers: dict[str, str],
    *,
    timeout: int = 10,
) -> str:
    """Send a raw HTTP/1.1 GET with custom Upgrade/Connection headers."""
    return (
        "python3 - <<'PY'\n"
        "import json, socket\n"
        f"host = {host!r}\n"
        f"port = {port!r}\n"
        f"path = {path!r}\n"
        f"extra_headers = {extra_headers!r}\n"
        f"timeout = {timeout!r}\n"
        "out = {'status': None, 'headers': {}, 'body': ''}\n"
        "try:\n"
        "    with socket.create_connection((host, port), timeout=timeout) as sock:\n"
        "        sock.settimeout(timeout)\n"
        "        lines = [f'GET {path} HTTP/1.1', f'Host: {host}:{port}']\n"
        "        for k, v in extra_headers.items():\n"
        "            lines.append(f'{k}: {v}')\n"
        "        req = ('\\r\\n'.join(lines) + '\\r\\n\\r\\n').encode('ascii')\n"
        "        sock.sendall(req)\n"
        "        raw = b''\n"
        "        while b'\\r\\n\\r\\n' not in raw:\n"
        "            chunk = sock.recv(4096)\n"
        "            if not chunk:\n"
        "                break\n"
        "            raw += chunk\n"
        "        head_bytes, _, body_bytes = raw.partition(b'\\r\\n\\r\\n')\n"
        "        head_lines = head_bytes.decode('iso-8859-1').split('\\r\\n')\n"
        "        out['status'] = int(head_lines[0].split(' ', 2)[1])\n"
        "        headers = {}\n"
        "        for line in head_lines[1:]:\n"
        "            if ':' in line:\n"
        "                k, v = line.split(':', 1)\n"
        "                headers[k.strip().lower()] = v.strip()\n"
        "        cl = headers.get('content-length')\n"
        "        if cl and cl.isdigit():\n"
        "            need = int(cl)\n"
        "            while len(body_bytes) < need:\n"
        "                chunk = sock.recv(4096)\n"
        "                if not chunk:\n"
        "                    break\n"
        "                body_bytes += chunk\n"
        "            body_bytes = body_bytes[:need]\n"
        "        elif headers.get('transfer-encoding', '').lower() == 'chunked':\n"
        "            buf = body_bytes\n"
        "            decoded = bytearray()\n"
        "            while True:\n"
        "                while b'\\r\\n' not in buf:\n"
        "                    chunk = sock.recv(4096)\n"
        "                    if not chunk:\n"
        "                        break\n"
        "                    buf += chunk\n"
        "                size_line, _, rest = buf.partition(b'\\r\\n')\n"
        "                size = int(size_line.split(b';', 1)[0].strip(), 16)\n"
        "                buf = rest\n"
        "                if size == 0:\n"
        "                    break\n"
        "                while len(buf) < size + 2:\n"
        "                    chunk = sock.recv(4096)\n"
        "                    if not chunk:\n"
        "                        break\n"
        "                    buf += chunk\n"
        "                decoded.extend(buf[:size])\n"
        "                buf = buf[size + 2:]\n"
        "            body_bytes = bytes(decoded)\n"
        "        else:\n"
        "            while True:\n"
        "                chunk = sock.recv(4096)\n"
        "                if not chunk:\n"
        "                    break\n"
        "                body_bytes += chunk\n"
        "        out['headers'] = headers\n"
        "        out['body'] = body_bytes.decode('utf-8', errors='replace')\n"
        "except Exception as exc:\n"
        "    out['error'] = f'{type(exc).__name__}:{exc}'\n"
        "print('RESULT:' + json.dumps(out))\n"
        "PY"
    )


def _parse_probe_result(result) -> dict[str, Any]:
    assert_command_ok(result)
    for line in result.stdout.splitlines():
        if line.startswith("RESULT:"):
            payload = json.loads(line[len("RESULT:") :])
            assert "error" not in payload, (
                f"guest probe failed: {payload['error']}; "
                f"stdout={result.stdout!r} stderr={result.stderr!r}"
            )
            return payload
    raise AssertionError(
        f"missing RESULT: line; stdout={result.stdout!r} stderr={result.stderr!r}"
    )


def test_l7_websocket_allow_and_echo(
    sdk_backend: str,
    sdk_e2e_config: SdkE2EConfig,
):
    """Allowed ws:// rule upgrades (101), injects handshake header, and echoes frames."""
    require_capabilities(sdk_backend, NETWORK_NODE_LOCAL, NETWORK_L7_CUSTOM_PORT)
    _require_cube_dev()
    node_ip = node_ipv4()
    ws_secret = f"cube-ws-secret-{uuid.uuid4().hex[:12]}"

    with websocket_echo_server() as server:
        ws_port = server.port
        adapter = None
        try:
            adapter = create_adapter_with_capacity_retry(
                sdk_backend,
                sdk_e2e_config,
                metadata={
                    "test_suite": "sdk_compat",
                    "test_backend": sdk_backend,
                    "test_case": "l7_websocket_allow_and_echo",
                },
                create_options={
                    "allow_internet_access": False,
                    "network": {
                        "rules": [
                            {
                                "name": "allow-ws-echo",
                                "match": {
                                    "scheme": "http",
                                    "host": node_ip,
                                    "port": ws_port,
                                    "path": "/ws",
                                },
                                "action": {
                                    "allow": True,
                                    "inject": [
                                        {
                                            "header": INJECT_HEADER,
                                            "secret": ws_secret,
                                        }
                                    ],
                                },
                            }
                        ],
                    },
                },
            )
            result = adapter.run_command(
                _ws_client_command(
                    node_ip, ws_port, "/ws", ["hello-ws-1", "hello-ws-2"]
                ),
                timeout=sdk_e2e_config.command_timeout,
            )
            payload = _parse_probe_result(result)
            assert payload["status"] == 101, (
                f"expected 101 Switching Protocols; got {payload!r}"
            )
            assert payload["accept_ok"] is True, (
                f"Sec-WebSocket-Accept mismatch; payload={payload!r}"
            )
            assert payload["echoed"] == ["hello-ws-1", "hello-ws-2"], (
                f"WebSocket echo mismatch; payload={payload!r}"
            )

            ws_handshakes = [r for r in server.requests if r["path"] == "/ws"]
            assert ws_handshakes, (
                f"upstream server did not record /ws handshake; requests={server.requests!r}"
            )
            received_headers = ws_handshakes[-1]["headers"]
            assert received_headers.get(INJECT_HEADER.lower()) == ws_secret, (
                f"CubeEgress did not inject {INJECT_HEADER!r} during WebSocket handshake; "
                f"headers={received_headers!r}"
            )
        finally:
            if adapter is not None:
                safe_kill(adapter, sdk_e2e_config)


def test_l7_websocket_deny_before_upgrade(
    sdk_backend: str,
    sdk_e2e_config: SdkE2EConfig,
):
    """Denied ws:// path returns HTTP 403 before reaching the upstream server."""
    require_capabilities(sdk_backend, NETWORK_NODE_LOCAL, NETWORK_L7_CUSTOM_PORT)
    _require_cube_dev()
    node_ip = node_ipv4()

    with websocket_echo_server() as server:
        ws_port = server.port
        adapter = None
        try:
            adapter = create_adapter_with_capacity_retry(
                sdk_backend,
                sdk_e2e_config,
                metadata={
                    "test_suite": "sdk_compat",
                    "test_backend": sdk_backend,
                    "test_case": "l7_websocket_deny_before_upgrade",
                },
                create_options={
                    "allow_internet_access": False,
                    "network": {
                        "rules": [
                            {
                                "name": "allow-ws",
                                "match": {
                                    "scheme": "http",
                                    "host": node_ip,
                                    "port": ws_port,
                                    "path": "/ws",
                                },
                                "action": {"allow": True},
                            },
                            {
                                "name": "deny-blocked",
                                "match": {
                                    "scheme": "http",
                                    "host": node_ip,
                                    "port": ws_port,
                                    "path": "/blocked",
                                },
                                "action": {"allow": False},
                            },
                        ],
                    },
                },
            )
            result = adapter.run_command(
                _ws_client_command(node_ip, ws_port, "/blocked", ["should-not-send"]),
                timeout=sdk_e2e_config.command_timeout,
            )
            payload = _parse_probe_result(result)
            assert payload["status"] == 403, (
                f"denied WebSocket path should return 403; got {payload!r}"
            )
            assert server.requests == [], (
                "CubeEgress must reject /blocked before forwarding handshake upstream; "
                f"upstream received={server.requests!r}"
            )
        finally:
            if adapter is not None:
                safe_kill(adapter, sdk_e2e_config)


def test_l7_non_websocket_upgrade_header_is_stripped(
    sdk_backend: str,
    sdk_e2e_config: SdkE2EConfig,
):
    """Non-WebSocket Upgrade header (e.g. h2c) is stripped by CubeEgress."""
    require_capabilities(sdk_backend, NETWORK_NODE_LOCAL, NETWORK_L7_CUSTOM_PORT)
    _require_cube_dev()
    node_ip = node_ipv4()

    with websocket_echo_server() as server:
        ws_port = server.port
        adapter = None
        try:
            adapter = create_adapter_with_capacity_retry(
                sdk_backend,
                sdk_e2e_config,
                metadata={
                    "test_suite": "sdk_compat",
                    "test_backend": sdk_backend,
                    "test_case": "l7_non_websocket_upgrade_stripped",
                },
                create_options={
                    "allow_internet_access": False,
                    "network": {
                        "rules": [
                            {
                                "name": "allow-probe",
                                "match": {
                                    "scheme": "http",
                                    "host": node_ip,
                                    "port": ws_port,
                                    "path": "/probe",
                                    "method": ["GET"],
                                },
                                "action": {"allow": True},
                            }
                        ],
                    },
                },
            )
            result = adapter.run_command(
                _raw_http_get_command(
                    node_ip,
                    ws_port,
                    "/probe",
                    {
                        "Upgrade": "h2c",
                        "Connection": "Upgrade",
                    },
                ),
                timeout=sdk_e2e_config.command_timeout,
            )
            payload = _parse_probe_result(result)
            assert payload["status"] == 200, (
                f"expected HTTP 200 for /probe; got {payload!r}"
            )
            body = json.loads(payload["body"])
            echoed_headers = {
                str(k).lower(): str(v) for k, v in body.get("headers", {}).items()
            }
            assert not echoed_headers.get("upgrade"), (
                "CubeEgress must strip non-WebSocket Upgrade header ($websocket_upgrade); "
                f"echoed_headers={echoed_headers!r}"
            )
            probe_requests = [r for r in server.requests if r["path"] == "/probe"]
            assert probe_requests, (
                f"upstream server did not record /probe; requests={server.requests!r}"
            )
            upstream_headers = probe_requests[-1]["headers"]
            assert not upstream_headers.get("upgrade"), (
                "upstream server received non-empty Upgrade header; "
                f"upstream_headers={upstream_headers!r}"
            )
        finally:
            if adapter is not None:
                safe_kill(adapter, sdk_e2e_config)
