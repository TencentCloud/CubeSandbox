# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""E2E verification of CubeProxy plaintext gRPC ingress (:9090).

Uses a zero-dependency stdlib HTTP/2 (h2c prior-knowledge) + HPACK + gRPC
implementation so the suite runs without ``h2`` or ``grpcio`` on both the test
runner and minimal guest images.

Covers:
  1. Missing sandbox -> ``grpc-status: 14`` (``UNAVAILABLE``) with
     ``"was not found"`` in ``grpc-message`` (``@grpc_lua_error``).
  2. Native HTTP/2 gRPC unary echo through CubeProxy ``:9090`` with
     ``:authority: <port>-<sandbox_id>`` -> ``grpc-status: 0`` and exact payload
     round-trip.
  3. Restricted sandbox (``allow_public_traffic=False``) -> missing or wrong
     traffic token rejected with ``grpc-status: 7`` (``PERMISSION_DENIED``),
     while both ``e2b-traffic-access-token`` and ``cube-traffic-access-token``
     succeed with ``grpc-status: 0``.
"""

from __future__ import annotations

import os
import socket
import struct
import time
import uuid
from dataclasses import dataclass
from typing import Iterable
from urllib.parse import unquote

import pytest

from framework.assertions import assert_command_ok
from framework.capabilities import NETWORK_PUBLIC_ACCESS
from framework.config import SdkE2EConfig
from framework.network_probe import TRAFFIC_ACCESS_TOKEN_HEADERS

DEFAULT_GRPC_PORT = 9090
DEFAULT_ECHO_PORT = 50051
FALLBACK_EXPOSED_PORTS = (80, 8080, 3000, 49999)

HTTP2_PREFACE = b"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"

FRAME_DATA = 0x0
FRAME_HEADERS = 0x1
FRAME_PRIORITY = 0x2
FRAME_RST_STREAM = 0x3
FRAME_SETTINGS = 0x4
FRAME_PING = 0x6
FRAME_GOAWAY = 0x7
FRAME_WINDOW_UPDATE = 0x8
FRAME_CONTINUATION = 0x9

FLAG_END_STREAM = 0x1
FLAG_ACK = 0x1
FLAG_END_HEADERS = 0x4
FLAG_PADDED = 0x8
FLAG_PRIORITY = 0x20

# RFC 7541 Appendix A: HPACK Static Table (1-indexed).
HPACK_STATIC_TABLE: tuple[tuple[str, str], ...] = (
    ("", ""),  # unused index 0
    (":authority", ""),
    (":method", "GET"),
    (":method", "POST"),
    (":path", "/"),
    (":path", "/index.html"),
    (":scheme", "http"),
    (":scheme", "https"),
    (":status", "200"),
    (":status", "204"),
    (":status", "206"),
    (":status", "304"),
    (":status", "400"),
    (":status", "404"),
    (":status", "500"),
    ("accept-charset", ""),
    ("accept-encoding", "gzip, deflate"),
    ("accept-language", ""),
    ("accept-ranges", ""),
    ("accept", ""),
    ("access-control-allow-origin", ""),
    ("age", ""),
    ("allow", ""),
    ("authorization", ""),
    ("cache-control", ""),
    ("content-disposition", ""),
    ("content-encoding", ""),
    ("content-language", ""),
    ("content-length", ""),
    ("content-location", ""),
    ("content-range", ""),
    ("content-type", ""),
    ("cookie", ""),
    ("date", ""),
    ("etag", ""),
    ("expect", ""),
    ("expires", ""),
    ("from", ""),
    ("host", ""),
    ("if-match", ""),
    ("if-modified-since", ""),
    ("if-none-match", ""),
    ("if-range", ""),
    ("if-unmodified-since", ""),
    ("last-modified", ""),
    ("link", ""),
    ("location", ""),
    ("max-forwards", ""),
    ("proxy-authenticate", ""),
    ("proxy-authorization", ""),
    ("range", ""),
    ("referer", ""),
    ("refresh", ""),
    ("retry-after", ""),
    ("server", ""),
    ("set-cookie", ""),
    ("strict-transport-security", ""),
    ("transfer-encoding", ""),
    ("user-agent", ""),
    ("vary", ""),
    ("via", ""),
    ("www-authenticate", ""),
)

# RFC 7541 Appendix B: canonical Huffman code bit lengths for bytes 0..255 + EOS(256).
_HPACK_HUFFMAN_LENGTHS: tuple[int, ...] = (
    13, 23, 28, 28, 28, 28, 28, 28, 28, 24, 30, 28, 28, 30, 28, 28,
    28, 28, 28, 28, 28, 28, 30, 28, 28, 28, 28, 28, 28, 28, 28, 28,
     6, 10, 10, 12, 13,  6,  8, 11, 10, 10,  8, 11,  8,  6,  6,  6,
     5,  5,  5,  6,  6,  6,  6,  6,  6,  6,  7,  8, 15,  6, 12, 10,
    13,  6,  7,  7,  7,  7,  7,  7,  7,  7,  7,  7,  7,  7,  7,  7,
     7,  7,  7,  7,  7,  7,  7,  7,  8,  7,  8, 13, 19, 13, 14,  6,
    15,  5,  6,  5,  6,  5,  6,  6,  6,  5,  7,  7,  6,  6,  6,  5,
     6,  7,  6,  5,  5,  6,  7,  7,  7,  7,  7, 15, 11, 14, 13, 28,
    20, 22, 20, 20, 22, 22, 22, 23, 22, 23, 23, 23, 23, 23, 24, 23,
    24, 24, 22, 23, 24, 23, 23, 23, 23, 21, 22, 23, 22, 23, 23, 24,
    22, 21, 20, 22, 22, 23, 23, 21, 23, 22, 22, 24, 21, 22, 23, 23,
    21, 21, 22, 21, 23, 22, 23, 23, 20, 22, 22, 22, 23, 22, 22, 23,
    26, 26, 20, 19, 22, 23, 22, 25, 26, 26, 26, 27, 27, 26, 24, 25,
    19, 21, 26, 27, 27, 26, 27, 24, 21, 21, 26, 26, 28, 27, 27, 27,
    20, 24, 20, 21, 22, 21, 21, 23, 22, 22, 25, 25, 24, 24, 26, 23,
    26, 27, 26, 26, 27, 27, 27, 27, 27, 28, 27, 27, 27, 27, 27, 26,
    30,  # EOS
)


def _build_huffman_tables() -> tuple[dict[int, tuple[int, int]], dict[int, list]]:
    """Build canonical RFC 7541 Huffman encode map and binary decode trie."""
    order = sorted(range(len(_HPACK_HUFFMAN_LENGTHS)), key=lambda s: (_HPACK_HUFFMAN_LENGTHS[s], s))
    codes: dict[int, tuple[int, int]] = {}
    code = 0
    prev_len = 0
    for sym in order:
        bit_len = _HPACK_HUFFMAN_LENGTHS[sym]
        code <<= bit_len - prev_len
        codes[sym] = (code, bit_len)
        code += 1
        prev_len = bit_len

    # Binary trie represented as nested [left, right, symbol_or_None] nodes.
    root: list = [None, None, None]
    for sym, (c, bit_len) in codes.items():
        node = root
        for shift in range(bit_len - 1, -1, -1):
            bit = (c >> shift) & 1
            nxt = node[bit]
            if nxt is None:
                nxt = [None, None, None]
                node[bit] = nxt
            node = nxt
        node[2] = sym
    return codes, {0: root}


_HUFFMAN_ENCODE_MAP, _HUFFMAN_TRIE_HOLDER = _build_huffman_tables()
_HUFFMAN_DECODE_ROOT = _HUFFMAN_TRIE_HOLDER[0]


def hpack_huffman_encode(data: bytes) -> bytes:
    """Huffman-encode *data* per RFC 7541 Appendix B."""
    bits = 0
    nbits = 0
    out = bytearray()
    for byte in data:
        code, bit_len = _HUFFMAN_ENCODE_MAP[byte]
        bits = (bits << bit_len) | code
        nbits += bit_len
        while nbits >= 8:
            nbits -= 8
            out.append((bits >> nbits) & 0xFF)
    if nbits > 0:
        pad = 8 - nbits
        out.append(((bits << pad) | ((1 << pad) - 1)) & 0xFF)
    return bytes(out)


def hpack_huffman_decode(data: bytes) -> bytes:
    """Huffman-decode *data* per RFC 7541 Appendix B."""
    out = bytearray()
    node = _HUFFMAN_DECODE_ROOT
    pending_bits = 0
    pending_ones = True
    for byte in data:
        for shift in range(7, -1, -1):
            bit = (byte >> shift) & 1
            nxt = node[bit]
            if nxt is None:
                raise ValueError("invalid HPACK Huffman bit sequence")
            pending_bits += 1
            if bit == 0:
                pending_ones = False
            node = nxt
            sym = node[2]
            if sym is not None:
                if sym == 256:
                    raise ValueError("HPACK Huffman stream contains EOS symbol")
                out.append(sym)
                node = _HUFFMAN_DECODE_ROOT
                pending_bits = 0
                pending_ones = True
    if pending_bits > 7 or (pending_bits > 0 and not pending_ones):
        raise ValueError("invalid HPACK Huffman padding")
    return bytes(out)


def encode_hpack_int(value: int, prefix_bits: int, prefix_mask: int = 0) -> bytes:
    """Encode an HPACK integer (RFC 7541 Section 5.1)."""
    if value < 0:
        raise ValueError(f"HPACK integer must be non-negative, got {value}")
    max_prefix = (1 << prefix_bits) - 1
    if value < max_prefix:
        return bytes([prefix_mask | value])
    out = bytearray([prefix_mask | max_prefix])
    value -= max_prefix
    while value >= 128:
        out.append((value & 0x7F) | 0x80)
        value >>= 7
    out.append(value)
    return bytes(out)


def decode_hpack_int(buf: bytes, offset: int, prefix_bits: int) -> tuple[int, int]:
    """Decode an HPACK integer starting at *offset*, returning ``(value, next_offset)``."""
    if offset >= len(buf):
        raise ValueError("unexpected EOF decoding HPACK integer")
    max_prefix = (1 << prefix_bits) - 1
    value = buf[offset] & max_prefix
    offset += 1
    if value < max_prefix:
        return value, offset
    shift = 0
    while True:
        if offset >= len(buf):
            raise ValueError("truncated HPACK multi-byte integer")
        byte = buf[offset]
        offset += 1
        value += (byte & 0x7F) << shift
        if (byte & 0x80) == 0:
            return value, offset
        shift += 7
        if shift > 63:
            raise ValueError("HPACK integer overflow")


def _encode_hpack_string(text: str) -> bytes:
    raw = text.encode("utf-8")
    return encode_hpack_int(len(raw), 7, 0x00) + raw


def _decode_hpack_string(buf: bytes, offset: int) -> tuple[str, int]:
    if offset >= len(buf):
        raise ValueError("unexpected EOF decoding HPACK string")
    huffman = bool(buf[offset] & 0x80)
    length, offset = decode_hpack_int(buf, offset, 7)
    if offset + length > len(buf):
        raise ValueError(
            f"truncated HPACK string: expected {length} bytes, got {len(buf) - offset}"
        )
    raw = buf[offset : offset + length]
    offset += length
    if huffman:
        raw = hpack_huffman_decode(raw)
    return raw.decode("utf-8", errors="replace"), offset


def encode_hpack_headers(headers: Iterable[tuple[str, str]]) -> bytes:
    """Encode ``(name, value)`` pairs as HPACK literal headers without indexing."""
    out = bytearray()
    for name, value in headers:
        out.append(0x00)  # Literal Header Field without Indexing — New Name
        out.extend(_encode_hpack_string(name.lower()))
        out.extend(_encode_hpack_string(value))
    return bytes(out)


class HpackDecoder:
    """RFC 7541 HPACK decoder supporting static table, dynamic table, and Huffman."""

    def __init__(self, max_size: int = 4096) -> None:
        self._max_size = max_size
        self._size = 0
        self._dynamic: list[tuple[str, str]] = []

    def _entry_size(self, name: str, value: str) -> int:
        return len(name.encode("utf-8")) + len(value.encode("utf-8")) + 32

    def _evict(self) -> None:
        while self._size > self._max_size and self._dynamic:
            old_name, old_val = self._dynamic.pop()
            self._size -= self._entry_size(old_name, old_val)

    def _add(self, name: str, value: str) -> None:
        entry_sz = self._entry_size(name, value)
        if entry_sz > self._max_size:
            self._dynamic.clear()
            self._size = 0
            return
        self._dynamic.insert(0, (name, value))
        self._size += entry_sz
        self._evict()

    def _lookup(self, index: int) -> tuple[str, str]:
        if index <= 0:
            raise ValueError(f"invalid HPACK table index {index}")
        if index < len(HPACK_STATIC_TABLE):
            return HPACK_STATIC_TABLE[index]
        dyn_idx = index - len(HPACK_STATIC_TABLE)
        if dyn_idx >= len(self._dynamic):
            raise ValueError(f"HPACK dynamic table index out of range: {index}")
        return self._dynamic[dyn_idx]

    def decode(self, block: bytes) -> list[tuple[str, str]]:
        headers: list[tuple[str, str]] = []
        offset = 0
        total = len(block)
        while offset < total:
            byte = block[offset]
            if byte & 0x80:
                # Indexed Header Field Representation
                index, offset = decode_hpack_int(block, offset, 7)
                headers.append(self._lookup(index))
            elif byte & 0x40:
                # Literal Header Field with Incremental Indexing
                index, offset = decode_hpack_int(block, offset, 6)
                if index == 0:
                    name, offset = _decode_hpack_string(block, offset)
                else:
                    name = self._lookup(index)[0]
                value, offset = _decode_hpack_string(block, offset)
                self._add(name, value)
                headers.append((name, value))
            elif byte & 0x20:
                # Dynamic Table Size Update
                new_max, offset = decode_hpack_int(block, offset, 5)
                self._max_size = new_max
                self._evict()
            else:
                # Literal Header Field without Indexing (0x00) or Never Indexed (0x10)
                index, offset = decode_hpack_int(block, offset, 4)
                if index == 0:
                    name, offset = _decode_hpack_string(block, offset)
                else:
                    name = self._lookup(index)[0]
                value, offset = _decode_hpack_string(block, offset)
                headers.append((name, value))
        return headers


def encode_h2_frame(frame_type: int, flags: int, stream_id: int, payload: bytes = b"") -> bytes:
    """Pack a single RFC 7540 HTTP/2 frame (9-byte header + payload)."""
    length = len(payload)
    if length >= (1 << 24):
        raise ValueError(f"HTTP/2 frame payload too large: {length}")
    header = bytes(
        [
            (length >> 16) & 0xFF,
            (length >> 8) & 0xFF,
            length & 0xFF,
            frame_type & 0xFF,
            flags & 0xFF,
        ]
    ) + struct.pack(">I", stream_id & 0x7FFFFFFF)
    return header + payload


def decode_h2_frame_header(raw: bytes) -> tuple[int, int, int, int]:
    """Unpack a 9-byte HTTP/2 frame header into ``(length, frame_type, flags, stream_id)``."""
    if len(raw) != 9:
        raise ValueError(f"HTTP/2 frame header must be 9 bytes, got {len(raw)}")
    length = (raw[0] << 16) | (raw[1] << 8) | raw[2]
    frame_type = raw[3]
    flags = raw[4]
    stream_id = struct.unpack(">I", raw[5:9])[0] & 0x7FFFFFFF
    return length, frame_type, flags, stream_id


def encode_grpc_message(payload: bytes, *, compressed: bool = False) -> bytes:
    """Encode a 5-byte length-prefixed gRPC message frame."""
    return struct.pack(">BI", 1 if compressed else 0, len(payload)) + payload


def decode_grpc_message(data: bytes) -> tuple[bool, bytes]:
    """Decode a 5-byte length-prefixed gRPC message frame -> ``(compressed, payload)``."""
    if len(data) < 5:
        raise ValueError(f"gRPC frame too short: {len(data)} bytes")
    compressed_flag, length = struct.unpack(">BI", data[:5])
    if len(data) < 5 + length:
        raise ValueError(
            f"truncated gRPC message: promised {length} bytes, got {len(data) - 5}"
        )
    return bool(compressed_flag), data[5 : 5 + length]


@dataclass(frozen=True)
class GrpcUnaryResponse:
    """Result of a single unary gRPC call over HTTP/2 h2c."""

    headers: dict[str, str]
    trailers: dict[str, str]
    body: bytes
    rst_stream_error: int | None = None

    @property
    def http_status(self) -> str:
        return self.headers.get(":status", "")

    @property
    def grpc_status(self) -> str:
        return self.trailers.get("grpc-status", self.headers.get("grpc-status", ""))

    @property
    def grpc_message(self) -> str:
        raw = self.trailers.get("grpc-message", self.headers.get("grpc-message", ""))
        return unquote(raw)

    @property
    def message(self) -> bytes:
        _, payload = decode_grpc_message(self.body)
        return payload


def _recv_exact(sock: socket.socket, n: int) -> bytes:
    buf = bytearray()
    while len(buf) < n:
        chunk = sock.recv(n - len(buf))
        if not chunk:
            raise EOFError(f"socket closed after {len(buf)}/{n} bytes")
        buf.extend(chunk)
    return bytes(buf)


def _strip_h2_header_payload(flags: int, payload: bytes) -> bytes:
    offset = 0
    pad_len = 0
    if flags & FLAG_PADDED:
        pad_len = payload[0]
        offset += 1
    if flags & FLAG_PRIORITY:
        offset += 5
    end = len(payload) - pad_len if pad_len else len(payload)
    return payload[offset:end]


def _strip_h2_data_payload(flags: int, payload: bytes) -> bytes:
    if flags & FLAG_PADDED:
        pad_len = payload[0]
        end = len(payload) - pad_len if pad_len else len(payload)
        return payload[1:end]
    return payload


def h2c_grpc_unary_call(
    host: str,
    port: int,
    *,
    authority: str,
    path: str = "/echo.EchoService/Echo",
    payload: bytes = b"ping",
    extra_headers: dict[str, str] | None = None,
    timeout: float = 10.0,
) -> GrpcUnaryResponse:
    """Perform a single plaintext HTTP/2 (h2c) unary gRPC call using only stdlib sockets."""
    req_headers: list[tuple[str, str]] = [
        (":method", "POST"),
        (":scheme", "http"),
        (":path", path),
        (":authority", authority),
        ("content-type", "application/grpc"),
        ("te", "trailers"),
    ]
    if extra_headers:
        for key, value in extra_headers.items():
            req_headers.append((key.lower(), value))

    decoder = HpackDecoder()
    resp_headers: dict[str, str] = {}
    resp_trailers: dict[str, str] = {}
    resp_body = bytearray()
    saw_initial_headers = False
    rst_error: int | None = None

    with socket.create_connection((host, port), timeout=timeout) as sock:
        sock.settimeout(timeout)
        sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)

        # Client preface + initial SETTINGS (disable push) + HEADERS + DATA(END_STREAM).
        settings_payload = struct.pack(">HI", 0x0002, 0)  # ENABLE_PUSH = 0
        sock.sendall(
            HTTP2_PREFACE
            + encode_h2_frame(FRAME_SETTINGS, 0, 0, settings_payload)
            + encode_h2_frame(
                FRAME_HEADERS,
                FLAG_END_HEADERS,
                1,
                encode_hpack_headers(req_headers),
            )
            + encode_h2_frame(
                FRAME_DATA,
                FLAG_END_STREAM,
                1,
                encode_grpc_message(payload),
            )
        )

        header_block = bytearray()
        reading_headers_end_stream = False

        while True:
            try:
                raw_hdr = _recv_exact(sock, 9)
            except EOFError:
                break
            length, frame_type, flags, stream_id = decode_h2_frame_header(raw_hdr)
            frame_payload = _recv_exact(sock, length) if length else b""

            if frame_type == FRAME_SETTINGS:
                if not (flags & FLAG_ACK):
                    sock.sendall(encode_h2_frame(FRAME_SETTINGS, FLAG_ACK, 0, b""))
                continue

            if frame_type == FRAME_PING:
                if not (flags & FLAG_ACK):
                    sock.sendall(encode_h2_frame(FRAME_PING, FLAG_ACK, 0, frame_payload))
                continue

            if frame_type in (FRAME_WINDOW_UPDATE, FRAME_PRIORITY):
                continue

            if frame_type == FRAME_GOAWAY:
                if saw_initial_headers and (
                    "grpc-status" in resp_trailers or "grpc-status" in resp_headers
                ):
                    break
                continue

            if stream_id != 1:
                continue

            if frame_type == FRAME_RST_STREAM:
                if len(frame_payload) >= 4:
                    rst_error = struct.unpack(">I", frame_payload[:4])[0]
                break

            if frame_type == FRAME_HEADERS:
                header_block.clear()
                header_block.extend(_strip_h2_header_payload(flags, frame_payload))
                reading_headers_end_stream = bool(flags & FLAG_END_STREAM)
                if flags & FLAG_END_HEADERS:
                    decoded = dict(decoder.decode(bytes(header_block)))
                    if not saw_initial_headers:
                        resp_headers.update(decoded)
                        saw_initial_headers = True
                    else:
                        resp_trailers.update(decoded)
                    if reading_headers_end_stream:
                        break
                continue

            if frame_type == FRAME_CONTINUATION:
                header_block.extend(frame_payload)
                if flags & FLAG_END_HEADERS:
                    decoded = dict(decoder.decode(bytes(header_block)))
                    if not saw_initial_headers:
                        resp_headers.update(decoded)
                        saw_initial_headers = True
                    else:
                        resp_trailers.update(decoded)
                    if reading_headers_end_stream:
                        break
                continue

            if frame_type == FRAME_DATA:
                data_bytes = _strip_h2_data_payload(flags, frame_payload)
                resp_body.extend(data_bytes)
                if flags & FLAG_END_STREAM:
                    break

    return GrpcUnaryResponse(
        headers=resp_headers,
        trailers=resp_trailers,
        body=bytes(resp_body),
        rst_stream_error=rst_error,
    )


# Minimal self-contained stdlib HTTP/2 (h2c) gRPC echo server deployed inside
# the disposable test sandbox (and exercised offline in framework unit tests).
GRPC_ECHO_SERVER_SCRIPT = """\
import socket
import struct
import sys
import threading

PREFACE = b"PRI * HTTP/2.0\\r\\n\\r\\nSM\\r\\n\\r\\n"
FRAME_DATA = 0x0
FRAME_HEADERS = 0x1
FRAME_SETTINGS = 0x4
FRAME_PING = 0x6
FRAME_WINDOW_UPDATE = 0x8
FLAG_END_STREAM = 0x1
FLAG_ACK = 0x1
FLAG_END_HEADERS = 0x4
FLAG_PADDED = 0x8


def _encode_int7(val):
    if val < 127:
        return bytes([val])
    out = bytearray([127])
    val -= 127
    while val >= 128:
        out.append((val & 0x7F) | 0x80)
        val >>= 7
    out.append(val)
    return bytes(out)


def _encode_headers(pairs):
    out = bytearray()
    for name, value in pairs:
        nb = name.encode("utf-8")
        vb = value.encode("utf-8")
        out.append(0x00)
        out.extend(_encode_int7(len(nb)))
        out.extend(nb)
        out.extend(_encode_int7(len(vb)))
        out.extend(vb)
    return bytes(out)


def _pack_frame(ftype, flags, sid, payload=b""):
    n = len(payload)
    return (
        bytes([(n >> 16) & 0xFF, (n >> 8) & 0xFF, n & 0xFF, ftype, flags])
        + struct.pack(">I", sid & 0x7FFFFFFF)
        + payload
    )


def _recv_exact(conn, n):
    buf = bytearray()
    while len(buf) < n:
        chunk = conn.recv(n - len(buf))
        if not chunk:
            raise EOFError()
        buf.extend(chunk)
    return bytes(buf)


def _respond(conn, sid, body):
    if len(body) >= 5:
        _, length = struct.unpack(">BI", body[:5])
        msg = body[5 : 5 + length]
    else:
        msg = body
    framed = struct.pack(">BI", 0, len(msg)) + msg
    conn.sendall(
        _pack_frame(
            FRAME_HEADERS,
            FLAG_END_HEADERS,
            sid,
            _encode_headers([(":status", "200"), ("content-type", "application/grpc")]),
        )
        + _pack_frame(FRAME_DATA, 0, sid, framed)
        + _pack_frame(
            FRAME_HEADERS,
            FLAG_END_HEADERS | FLAG_END_STREAM,
            sid,
            _encode_headers([("grpc-status", "0")]),
        )
    )


def _handle_conn(conn):
    with conn:
        conn.settimeout(30.0)
        try:
            preface = _recv_exact(conn, len(PREFACE))
        except (EOFError, OSError):
            return
        if preface != PREFACE:
            return
        conn.sendall(_pack_frame(FRAME_SETTINGS, 0, 0, b""))
        streams = {}
        while True:
            try:
                hdr = _recv_exact(conn, 9)
            except (EOFError, OSError):
                return
            length = (hdr[0] << 16) | (hdr[1] << 8) | hdr[2]
            ftype = hdr[3]
            flags = hdr[4]
            sid = struct.unpack(">I", hdr[5:9])[0] & 0x7FFFFFFF
            payload = _recv_exact(conn, length) if length else b""

            if ftype == FRAME_SETTINGS:
                if not (flags & FLAG_ACK):
                    conn.sendall(_pack_frame(FRAME_SETTINGS, FLAG_ACK, 0, b""))
            elif ftype == FRAME_PING:
                if not (flags & FLAG_ACK):
                    conn.sendall(_pack_frame(FRAME_PING, FLAG_ACK, 0, payload))
            elif ftype == FRAME_HEADERS and sid:
                streams.setdefault(sid, bytearray())
                if flags & FLAG_END_STREAM:
                    _respond(conn, sid, bytes(streams.pop(sid)))
            elif ftype == FRAME_DATA and sid:
                data = payload
                if flags & FLAG_PADDED and data:
                    pad = data[0]
                    data = data[1 : len(data) - pad if pad else len(data)]
                streams.setdefault(sid, bytearray()).extend(data)
                if payload:
                    inc = struct.pack(">I", len(payload))
                    conn.sendall(
                        _pack_frame(FRAME_WINDOW_UPDATE, 0, 0, inc)
                        + _pack_frame(FRAME_WINDOW_UPDATE, 0, sid, inc)
                    )
                if flags & FLAG_END_STREAM:
                    _respond(conn, sid, bytes(streams.pop(sid)))


def serve(host="0.0.0.0", port=50051, ready_cb=None, stop_event=None):
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind((host, port))
    srv.listen(64)
    srv.settimeout(0.2)
    actual_port = srv.getsockname()[1]
    if ready_cb is not None:
        ready_cb(actual_port)
    try:
        while stop_event is None or not stop_event.is_set():
            try:
                conn, _ = srv.accept()
            except socket.timeout:
                continue
            threading.Thread(target=_handle_conn, args=(conn,), daemon=True).start()
    finally:
        srv.close()


if __name__ == "__main__":
    serve("0.0.0.0", int(sys.argv[1]))
"""

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.network,
    pytest.mark.p1,
    pytest.mark.requires_cubeproxy,
    pytest.mark.requires_capability(NETWORK_PUBLIC_ACCESS),
]


def _grpc_proxy_endpoint(config: SdkE2EConfig) -> tuple[str, int]:
    """Return reachable ``(proxy_ip, grpc_port)`` or skip cleanly if unavailable."""
    proxy_ip = config.cube_proxy_node_ip
    if not proxy_ip:
        pytest.skip("CUBE_PROXY_NODE_IP is required for CubeProxy plaintext gRPC ingress tests")
    grpc_port = int(
        os.environ.get("SDK_E2E_PROXY_GRPC_PORT")
        or os.environ.get("CUBE_PROXY_GRPC_PORT")
        or str(DEFAULT_GRPC_PORT)
    )
    try:
        with socket.create_connection((proxy_ip, grpc_port), timeout=3.0):
            pass
    except OSError as exc:
        pytest.skip(
            f"CubeProxy plaintext gRPC port {proxy_ip}:{grpc_port} is not reachable: {exc}"
        )
    return proxy_ip, grpc_port


def _stop_listener_on_port(sdk_sandbox, port: int, timeout: int) -> None:
    """Stop any non-PID-1 listener bound to *port* inside this disposable sandbox."""
    if port == 49983:
        raise ValueError("refusing to stop envd on port 49983")
    cmd = (
        "python3 - <<'PY'\n"
        "import os, signal, subprocess\n"
        f"port = {port}\n"
        "pids = set()\n"
        "for cmd in (\n"
        "    ['fuser', f'{port}/tcp'],\n"
        "    ['sh', '-c', f'ss -tlnp \"sport = :{port}\" 2>/dev/null'],\n"
        "):\n"
        "    try:\n"
        "        out = subprocess.check_output(cmd, text=True, stderr=subprocess.DEVNULL)\n"
        "    except Exception:\n"
        "        continue\n"
        "    import re\n"
        "    for m in re.findall(r'pid=(\\d+)', out):\n"
        "        pids.add(int(m))\n"
        "    for tok in out.split():\n"
        "        if tok.isdigit():\n"
        "            pids.add(int(tok))\n"
        "for pid in sorted(pids):\n"
        "    if pid > 1 and pid != os.getpid():\n"
        "        try:\n"
        "            os.kill(pid, signal.SIGKILL)\n"
        "        except ProcessLookupError:\n"
        "            pass\n"
        "PY"
    )
    sdk_sandbox.run_command(cmd, timeout=timeout)


def _start_echo_server_on_port(
    sdk_sandbox,
    port: int,
    *,
    command_timeout: int,
    free_if_busy: bool = False,
) -> bool:
    """Start ``GRPC_ECHO_SERVER_SCRIPT`` on *port* and wait until it accepts TCP."""
    script_path = "/tmp/cube_e2e_grpc_echo.py"
    sdk_sandbox.write_file(script_path, GRPC_ECHO_SERVER_SCRIPT)
    if free_if_busy:
        _stop_listener_on_port(sdk_sandbox, port, command_timeout)
        time.sleep(0.3)

    res = sdk_sandbox.run_command(
        f"nohup python3 {script_path} {port} >/tmp/cube_e2e_grpc_echo_{port}.log 2>&1 & echo started",
        timeout=command_timeout,
    )
    assert_command_ok(res)

    probe_cmd = (
        "python3 - <<'PY'\n"
        "import socket, time\n"
        "deadline = time.time() + 5.0\n"
        "while time.time() < deadline:\n"
        "    s = socket.socket()\n"
        "    s.settimeout(0.5)\n"
        f"    if s.connect_ex(('127.0.0.1', {port})) == 0:\n"
        "        s.close()\n"
        "        print('READY')\n"
        "        raise SystemExit(0)\n"
        "    s.close()\n"
        "    time.sleep(0.1)\n"
        "print('TIMEOUT')\n"
        "PY"
    )
    probe = sdk_sandbox.run_command(probe_cmd, timeout=command_timeout)
    return probe.exit_code == 0 and "READY" in probe.stdout


def _start_reachable_grpc_echo_server(
    sdk_sandbox,
    proxy_ip: str,
    grpc_port: int,
    *,
    command_timeout: int,
    extra_headers: dict[str, str] | None = None,
) -> int:
    """Start the guest h2c gRPC echo server on a port routable through CubeProxy.

    Prefers ``SDK_E2E_GRPC_TARGET_PORT`` (or ``50051`` on same-node deployments
    where CubeProxy dials ``SandboxIP:<port>`` directly). On cross-node
    deployments where CubeProxy requires a template-exposed host-port mapping,
    falls back to the first exposed non-envd port (freeing it inside this
    disposable test sandbox if occupied).
    """
    override = os.environ.get("SDK_E2E_GRPC_TARGET_PORT", "").strip()
    if override:
        target = int(override)
        assert _start_echo_server_on_port(
            sdk_sandbox, target, command_timeout=command_timeout, free_if_busy=True
        ), f"failed to start gRPC echo server on configured port {target}"
        return target

    sandbox_id = sdk_sandbox.sandbox_id

    # Fast path: bind an unprivileged port without touching any container service.
    if _start_echo_server_on_port(
        sdk_sandbox, DEFAULT_ECHO_PORT, command_timeout=command_timeout, free_if_busy=False
    ):
        probe = h2c_grpc_unary_call(
            proxy_ip,
            grpc_port,
            authority=f"{DEFAULT_ECHO_PORT}-{sandbox_id}",
            payload=b"port-probe",
            extra_headers=extra_headers,
            timeout=5.0,
        )
        if probe.grpc_status == "0":
            return DEFAULT_ECHO_PORT
        if "port is not open" not in probe.grpc_message:
            # Port is routable (error was not missing mapping); return it so caller asserts directly.
            return DEFAULT_ECHO_PORT

    # Cross-node fallback: find an exposed non-envd port mapped by CubeProxy.
    for candidate in FALLBACK_EXPOSED_PORTS:
        probe = h2c_grpc_unary_call(
            proxy_ip,
            grpc_port,
            authority=f"{candidate}-{sandbox_id}",
            payload=b"exposed-check",
            extra_headers=extra_headers,
            timeout=5.0,
        )
        if "port is not open" in probe.grpc_message:
            continue
        if _start_echo_server_on_port(
            sdk_sandbox, candidate, command_timeout=command_timeout, free_if_busy=True
        ):
            return candidate

    pytest.skip(
        "no routable non-envd port found for gRPC echo server; "
        "set SDK_E2E_GRPC_TARGET_PORT to an exposed template port"
    )


def test_grpc_ingress_missing_sandbox_returns_unavailable(
    sdk_e2e_config: SdkE2EConfig,
):
    """Unknown 32-hex sandbox ID on :9090 returns gRPC UNAVAILABLE (14) + 'was not found'."""
    proxy_ip, grpc_port = _grpc_proxy_endpoint(sdk_e2e_config)
    missing_id = uuid.uuid4().hex

    resp = h2c_grpc_unary_call(
        proxy_ip,
        grpc_port,
        authority=f"80-{missing_id}",
        payload=b"missing-check",
        timeout=sdk_e2e_config.network_probe_timeout,
    )

    assert resp.http_status == "200", (
        f"gRPC error must still carry HTTP :status 200; headers={resp.headers!r}"
    )
    assert resp.grpc_status == "14", (
        f"missing sandbox must return grpc-status 14 (UNAVAILABLE); "
        f"got {resp.grpc_status!r} message={resp.grpc_message!r} "
        f"headers={resp.headers!r} trailers={resp.trailers!r}"
    )
    assert "was not found" in resp.grpc_message, (
        f"grpc-message must carry E2B 'was not found' text; got {resp.grpc_message!r}"
    )


def test_grpc_ingress_native_http2_echo(
    sdk_sandbox,
    sdk_e2e_config: SdkE2EConfig,
):
    """Native h2c gRPC unary request echoes payload through CubeProxy :9090."""
    proxy_ip, grpc_port = _grpc_proxy_endpoint(sdk_e2e_config)
    target_port = _start_reachable_grpc_echo_server(
        sdk_sandbox,
        proxy_ip,
        grpc_port,
        command_timeout=sdk_e2e_config.command_timeout,
    )

    payload = f"grpc-echo-{uuid.uuid4().hex}".encode("utf-8")
    resp = h2c_grpc_unary_call(
        proxy_ip,
        grpc_port,
        authority=f"{target_port}-{sdk_sandbox.sandbox_id}",
        payload=payload,
        timeout=sdk_e2e_config.network_probe_timeout,
    )

    assert resp.http_status == "200", f"expected HTTP 200; headers={resp.headers!r}"
    assert resp.grpc_status == "0", (
        f"expected grpc-status 0; got {resp.grpc_status!r} "
        f"message={resp.grpc_message!r} headers={resp.headers!r} trailers={resp.trailers!r}"
    )
    assert resp.message == payload, (
        f"echoed gRPC payload mismatch: got {resp.message!r}, want {payload!r}"
    )


@pytest.mark.sandbox_create_options(network={"allow_public_traffic": False})
def test_grpc_ingress_restricted_traffic_requires_token(
    sdk_sandbox,
    sdk_e2e_config: SdkE2EConfig,
):
    """Restricted sandbox on :9090 rejects missing/wrong tokens with PERMISSION_DENIED (7)."""
    proxy_ip, grpc_port = _grpc_proxy_endpoint(sdk_e2e_config)
    token = sdk_sandbox.traffic_access_token()
    assert token, "restricted public access should issue a traffic access token"

    target_port = _start_reachable_grpc_echo_server(
        sdk_sandbox,
        proxy_ip,
        grpc_port,
        command_timeout=sdk_e2e_config.command_timeout,
        extra_headers={TRAFFIC_ACCESS_TOKEN_HEADERS[0]: token},
    )
    authority = f"{target_port}-{sdk_sandbox.sandbox_id}"

    # 1. Missing token -> @grpc_lua_error maps HTTP 403 to gRPC status 7 (PERMISSION_DENIED).
    unauth = h2c_grpc_unary_call(
        proxy_ip,
        grpc_port,
        authority=authority,
        payload=b"no-token",
        timeout=sdk_e2e_config.network_probe_timeout,
    )
    assert unauth.grpc_status == "7", (
        f"missing token on restricted gRPC sandbox must return grpc-status 7 "
        f"(PERMISSION_DENIED); got {unauth.grpc_status!r} msg={unauth.grpc_message!r}"
    )
    assert "forbidden" in unauth.grpc_message.lower(), (
        f"expected 'forbidden' in grpc-message; got {unauth.grpc_message!r}"
    )

    # 2. Wrong token in either E2B or CubeSandbox header -> PERMISSION_DENIED (7).
    for header_name in TRAFFIC_ACCESS_TOKEN_HEADERS:
        bad = h2c_grpc_unary_call(
            proxy_ip,
            grpc_port,
            authority=authority,
            payload=b"wrong-token",
            extra_headers={header_name: "invalid-token"},
            timeout=sdk_e2e_config.network_probe_timeout,
        )
        assert bad.grpc_status == "7", (
            f"wrong token in {header_name} must return grpc-status 7; "
            f"got {bad.grpc_status!r} msg={bad.grpc_message!r}"
        )

    # 3. Valid token in both e2b-traffic-access-token and cube-traffic-access-token -> OK (0).
    for header_name in TRAFFIC_ACCESS_TOKEN_HEADERS:
        payload = f"authed-{header_name}-{uuid.uuid4().hex[:8]}".encode("utf-8")
        ok = h2c_grpc_unary_call(
            proxy_ip,
            grpc_port,
            authority=authority,
            payload=payload,
            extra_headers={header_name: token},
            timeout=sdk_e2e_config.network_probe_timeout,
        )
        assert ok.grpc_status == "0", (
            f"valid token in {header_name} must succeed with grpc-status 0; "
            f"got {ok.grpc_status!r} msg={ok.grpc_message!r}"
        )
        assert ok.message == payload
