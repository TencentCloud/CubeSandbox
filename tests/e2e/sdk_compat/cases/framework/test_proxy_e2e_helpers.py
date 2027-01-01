# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Pure offline hermetic unit tests for CubeProxy E2E helpers.

Covers:
  - Connect-RPC 5-byte envelope encoder/decoder & StreamInput frame builders
  - Minimal HTTP/2 h2c framing, HPACK encoder/decoder (static/dynamic/Huffman),
    gRPC 5-byte message framing, and a full loopback h2c gRPC echo round-trip
  - E2B 502 error classification/assertions & CubeProxy Prometheus metrics parser
"""

from __future__ import annotations

import base64
import json
import struct
import threading

import pytest

from cases.commands.test_pty_stream_input import (
    CONNECT_END_STREAM_FLAG,
    build_stream_input_data_frame,
    build_stream_input_keepalive_frame,
    build_stream_input_request_head,
    build_stream_input_start_frame,
    decode_connect_envelopes,
    encode_connect_envelope,
    encode_http_chunk,
)
from cases.network.test_grpc_ingress import (
    FLAG_END_HEADERS,
    FLAG_END_STREAM,
    FRAME_DATA,
    FRAME_HEADERS,
    GRPC_ECHO_SERVER_SCRIPT,
    HpackDecoder,
    decode_grpc_message,
    decode_h2_frame_header,
    decode_hpack_int,
    encode_grpc_message,
    encode_h2_frame,
    encode_hpack_headers,
    encode_hpack_int,
    h2c_grpc_unary_call,
    hpack_huffman_decode,
    hpack_huffman_encode,
)
from cases.network.test_proxy_error_matrix import (
    assert_sandbox_not_found_502,
    assert_unexposed_port_502,
    classify_e2b_502,
    parse_prometheus_metrics,
    sum_metric,
)

pytestmark = pytest.mark.framework


# ── Connect-RPC envelope & StreamInput helpers ──────────────────────────────


def test_connect_envelope_encode_and_decode_roundtrip() -> None:
    msg1 = encode_connect_envelope({"hello": "world"})
    msg2 = encode_connect_envelope(b"{}", flags=CONNECT_END_STREAM_FLAG)

    assert msg1[:1] == b"\x00"
    assert struct.unpack(">I", msg1[1:5])[0] == len(b'{"hello":"world"}')

    frames = decode_connect_envelopes(msg1 + msg2)
    assert len(frames) == 2
    assert frames[0] == (0x00, b'{"hello":"world"}')
    assert frames[1] == (CONNECT_END_STREAM_FLAG, b"{}")


def test_connect_envelope_decode_rejects_truncated_input() -> None:
    with pytest.raises(ValueError, match="truncated Connect envelope header"):
        decode_connect_envelopes(b"\x00\x00\x01")

    with pytest.raises(ValueError, match="truncated Connect envelope body"):
        decode_connect_envelopes(struct.pack(">BI", 0, 10) + b"short")


def test_stream_input_frame_builders_match_envd_schema() -> None:
    start_raw = build_stream_input_start_frame(42)
    keepalive_raw = build_stream_input_keepalive_frame()
    stdin_raw = build_stream_input_data_frame(b"chunk-one\n")
    pty_raw = build_stream_input_data_frame(b"ls\n", pty=True)

    frames = decode_connect_envelopes(start_raw + keepalive_raw + stdin_raw + pty_raw)
    decoded = [json.loads(body.decode("utf-8")) for _, body in frames]

    assert decoded[0] == {"start": {"process": {"pid": 42}}}
    assert decoded[1] == {"keepalive": {}}
    assert decoded[2] == {
        "data": {"input": {"stdin": base64.b64encode(b"chunk-one\n").decode("ascii")}}
    }
    assert decoded[3] == {
        "data": {"input": {"pty": base64.b64encode(b"ls\n").decode("ascii")}}
    }


def test_http_chunk_and_request_head_encoding() -> None:
    assert encode_http_chunk(b"hello") == b"5\r\nhello\r\n"
    assert encode_http_chunk(b"") == b"0\r\n\r\n"

    head = build_stream_input_request_head(
        path="/sandbox/abc/49983/process.Process/StreamInput",
        host="10.0.0.1:80",
        access_token="tok-123",
    ).decode("ascii")
    assert head.startswith("POST /sandbox/abc/49983/process.Process/StreamInput HTTP/1.1\r\n")
    assert "Transfer-Encoding: chunked\r\n" in head
    assert "Content-Type: application/connect+json\r\n" in head
    assert "X-Access-Token: tok-123\r\n" in head
    assert head.endswith("\r\n\r\n")


# ── HTTP/2 h2c framing, HPACK, and gRPC framing helpers ─────────────────────


def test_h2_frame_header_pack_and_unpack() -> None:
    payload = b"frame-body"
    raw = encode_h2_frame(FRAME_HEADERS, FLAG_END_HEADERS | FLAG_END_STREAM, 1, payload)
    length, ftype, flags, sid = decode_h2_frame_header(raw[:9])

    assert length == len(payload)
    assert ftype == FRAME_HEADERS
    assert flags == (FLAG_END_HEADERS | FLAG_END_STREAM)
    assert sid == 1
    assert raw[9:] == payload

    # Reserved high bit on stream ID must be masked out.
    masked = encode_h2_frame(FRAME_DATA, 0, 0x80000005, b"x")
    assert decode_h2_frame_header(masked[:9])[3] == 5


def test_grpc_message_framing_roundtrip_and_errors() -> None:
    framed = encode_grpc_message(b"\x01\x02hello\x00world")
    assert framed[:5] == struct.pack(">BI", 0, 13)
    compressed, payload = decode_grpc_message(framed)
    assert compressed is False
    assert payload == b"\x01\x02hello\x00world"

    empty_compressed = encode_grpc_message(b"", compressed=True)
    assert decode_grpc_message(empty_compressed) == (True, b"")

    with pytest.raises(ValueError, match="too short"):
        decode_grpc_message(b"\x00\x00")
    with pytest.raises(ValueError, match="truncated gRPC message"):
        decode_grpc_message(struct.pack(">BI", 0, 20) + b"abc")


@pytest.mark.parametrize("value", [0, 1, 14, 15, 16, 126, 127, 128, 1337, 65535])
def test_hpack_integer_roundtrip(value: int) -> None:
    for prefix_bits in (4, 5, 6, 7):
        encoded = encode_hpack_int(value, prefix_bits)
        decoded, next_offset = decode_hpack_int(encoded, 0, prefix_bits)
        assert decoded == value
        assert next_offset == len(encoded)


@pytest.mark.parametrize(
    ("plaintext", "expected_hex"),
    [
        (b"www.example.com", "f1e3c2e5f23a6ba0ab90f4ff"),
        (b"no-cache", "a8eb10649cbf"),
        (b"custom-key", "25a849e95ba97d7f"),
        (b"custom-value", "25a849e95bb8e8b4bf"),
        (b"grpc-status", None),
        (b"The%20sandbox%20was%20not%20found", None),
        (b"application/grpc", None),
    ],
)
def test_hpack_huffman_encode_and_decode(plaintext: bytes, expected_hex: str | None) -> None:
    encoded = hpack_huffman_encode(plaintext)
    if expected_hex is not None:
        assert encoded.hex() == expected_hex
    assert hpack_huffman_decode(encoded) == plaintext


def test_hpack_decoder_handles_static_dynamic_and_huffman_headers() -> None:
    decoder = HpackDecoder()

    # 1. Literal without indexing round-trip via encode_hpack_headers.
    plain_pairs = [
        (":status", "200"),
        ("content-type", "application/grpc"),
        ("grpc-status", "14"),
        ("grpc-message", "The%20sandbox%20was%20not%20found"),
    ]
    assert decoder.decode(encode_hpack_headers(plain_pairs)) == plain_pairs

    # 2. Static indexed (:status 200 = index 8 -> 0x88) + Huffman literal with
    # incremental indexing (0x40, new name "grpc-status", value "14").
    huff_name = hpack_huffman_encode(b"grpc-status")
    huff_val = hpack_huffman_encode(b"14")
    block1 = (
        b"\x88"
        + b"\x40"
        + encode_hpack_int(len(huff_name), 7, 0x80)
        + huff_name
        + encode_hpack_int(len(huff_val), 7, 0x80)
        + huff_val
    )
    assert decoder.decode(block1) == [(":status", "200"), ("grpc-status", "14")]

    # 3. Dynamic table lookup at index 62 (0x80 | 62 = 0xbe) returns the entry
    # just indexed above, followed by a dynamic table size update to 0 (0x20).
    assert decoder.decode(b"\xbe\x20") == [("grpc-status", "14")]
    with pytest.raises(ValueError, match="out of range"):
        decoder.decode(b"\xbe")


def test_h2c_grpc_client_and_embedded_echo_server_loopback() -> None:
    """Full in-process loopback round-trip between our h2c client and guest echo server."""
    ns: dict = {}
    exec(compile(GRPC_ECHO_SERVER_SCRIPT, "<grpc_echo_server>", "exec"), ns)

    ready = threading.Event()
    stop = threading.Event()
    bound_port: list[int] = []

    def _on_ready(port: int) -> None:
        bound_port.append(port)
        ready.set()

    server_thread = threading.Thread(
        target=ns["serve"],
        kwargs={
            "host": "127.0.0.1",
            "port": 0,
            "ready_cb": _on_ready,
            "stop_event": stop,
        },
        daemon=True,
    )
    server_thread.start()
    try:
        assert ready.wait(timeout=5.0), "loopback h2c echo server did not bind in time"
        resp = h2c_grpc_unary_call(
            "127.0.0.1",
            bound_port[0],
            authority="50051-localtest",
            payload=b"hello-h2c-grpc",
            extra_headers={"e2b-traffic-access-token": "secret-tok"},
            timeout=5.0,
        )
        assert resp.http_status == "200"
        assert resp.grpc_status == "0"
        assert resp.message == b"hello-h2c-grpc"
    finally:
        stop.set()
        server_thread.join(timeout=3.0)


# ── E2B 502 matcher & CubeProxy Prometheus metrics parser ───────────────────


def test_classify_and_assert_e2b_502_variants() -> None:
    not_found_body = '{"sandboxId":"deadbeef","message":"The sandbox was not found","code":502}'
    port_closed_body = (
        '{"sandboxId":"deadbeef","message":"The sandbox is running but port is not open",'
        '"port":59999,"code":502}'
    )
    nginx_502_html = "<html><head><title>502 Bad Gateway</title></head><body><h1>502 Bad Gateway</h1></body></html>"

    assert classify_e2b_502(502, not_found_body, "application/json") == "sandbox_not_found"
    assert classify_e2b_502(502, port_closed_body, "application/json") == "port_not_open"
    assert classify_e2b_502(502, nginx_502_html, "text/html") == "upstream_bad_gateway"
    assert classify_e2b_502(404, not_found_body, "application/json") == "other"
    assert classify_e2b_502(502, '{"code":502,"message":"unexpected"}', "application/json") == "other"

    assert_sandbox_not_found_502(502, not_found_body, content_type="application/json")
    assert assert_unexposed_port_502(
        502, port_closed_body, port=59999, content_type="application/json"
    ) == "port_not_open"
    assert assert_unexposed_port_502(
        502, nginx_502_html, port=59999, content_type="text/html"
    ) == "upstream_bad_gateway"

    with pytest.raises(AssertionError):
        assert_sandbox_not_found_502(502, port_closed_body, content_type="application/json")
    with pytest.raises(AssertionError):
        assert_unexposed_port_502(
            502, not_found_body, port=59999, content_type="application/json"
        )
    with pytest.raises(AssertionError):
        assert_unexposed_port_502(
            502, port_closed_body, port=12345, content_type="application/json"
        )


def test_prometheus_metrics_parser_and_sum_filters() -> None:
    sample_text = """\
# HELP cube_proxy_request_total CubeProxy request total by route, method and result
# TYPE cube_proxy_request_total counter
cube_proxy_request_total{method="POST",result="success",route="sandbox_exec"} 7
cube_proxy_request_total{method="POST",result="fail",route="sandbox_exec"} 1
cube_proxy_request_total{method="GET",result="success",route="sandbox_files"} 3
cube_proxy_request_total{method="POST",result="success",route="sandbox_files"} 2
# HELP cube_proxy_route_cache_total CubeProxy route cache lookups by result
# TYPE cube_proxy_route_cache_total counter
cube_proxy_route_cache_total{result="hit"} 11
cube_proxy_route_cache_total{result="miss"} 2
# HELP cube_proxy_redis_errors_total CubeProxy Redis lookup errors
# TYPE cube_proxy_redis_errors_total counter
cube_proxy_redis_errors_total 0
# HELP cube_proxy_upstream_response_seconds Time in seconds until the sandbox starts responding
# TYPE cube_proxy_upstream_response_seconds histogram
cube_proxy_upstream_response_seconds_bucket{le="0.008",method="POST",result="success",route="sandbox_exec"} 5
cube_proxy_upstream_response_seconds_bucket{le="+Inf",method="POST",result="success",route="sandbox_exec"} 7
cube_proxy_upstream_response_seconds_sum{method="POST",result="success",route="sandbox_exec"} 0.042
cube_proxy_upstream_response_seconds_count{method="POST",result="success",route="sandbox_exec"} 7
cube_proxy_upstream_response_seconds_count{method="GET",result="success",route="sandbox_files"} 3
"""
    samples = parse_prometheus_metrics(sample_text)

    assert sum_metric(samples, "cube_proxy_request_total", route="sandbox_exec") == 8.0
    assert sum_metric(samples, "cube_proxy_request_total", route="sandbox_exec", result="success") == 7.0
    assert sum_metric(samples, "cube_proxy_request_total", route="sandbox_files") == 5.0
    assert sum_metric(samples, "cube_proxy_route_cache_total") == 13.0
    assert sum_metric(samples, "cube_proxy_route_cache_total", result="hit") == 11.0
    assert sum_metric(samples, "cube_proxy_redis_errors_total") == 0.0
    assert sum_metric(samples, "cube_proxy_upstream_response_seconds_count", route="sandbox_exec") == 7.0
    assert sum_metric(samples, "cube_proxy_upstream_response_seconds_count", route="sandbox_files") == 3.0
    assert sum_metric(samples, "nonexistent_metric") == 0.0
