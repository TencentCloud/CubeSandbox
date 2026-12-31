# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Hermetic unit tests for CubeEgress audit, Prometheus, and WebSocket helpers."""

from __future__ import annotations

import io
import json
import socket
import subprocess

import pytest

from cases.network.test_l7_audit_and_metrics import (
    filter_audit_records,
    find_leaked_secrets,
    parse_audit_jsonl,
    parse_prometheus_text,
    prometheus_counter_delta,
    sum_prometheus_metric,
)
from cases.network.test_l7_websocket import (
    WS_OP_CLOSE,
    WS_OP_PING,
    WS_OP_PONG,
    WS_OP_TEXT,
    _raw_http_get_command,
    _ws_client_command,
    websocket_echo_server,
    ws_accept_key,
    ws_decode_frame,
    ws_encode_frame,
    ws_recv_exact,
)

pytestmark = pytest.mark.framework


# ---------- Audit JSONL parser & secret redaction checker ----------


def test_parse_audit_jsonl_parses_records_and_skips_malformed_by_default() -> None:
    raw = "\n".join(
        [
            "",
            json.dumps(
                {
                    "event": "http_request",
                    "sandbox": {"policy_id": "sbx-1", "src_ip": "192.168.0.10"},
                    "http": {"path": "/allow", "status": 200},
                    "policy": {"matched_rule": "allow_audit_rule", "decision": "allow"},
                }
            ),
            "{truncated json line",
            json.dumps(
                {
                    "event": "security_event",
                    "sandbox": {"policy_id": "sbx-1", "src_ip": "192.168.0.10"},
                    "http": {"path": "/deny", "status": 403},
                    "policy": {
                        "matched_rule": "deny_audit_rule",
                        "decision": "deny",
                        "reason": "rule_deny",
                    },
                }
            ),
            json.dumps(
                {
                    "event": "http_request",
                    "sandbox": {"policy_id": "sbx-2", "src_ip": "192.168.0.11"},
                    "http": {"path": "/headers", "status": 200},
                    "policy": {"decision": "allow", "reason": "l3_fallback"},
                }
            ),
        ]
    )

    records = parse_audit_jsonl(raw)
    assert len(records) == 3

    allows = filter_audit_records(
        records, policy_id="sbx-1", matched_rule="allow_audit_rule", decision="allow"
    )
    assert len(allows) == 1
    assert allows[0]["http"]["path"] == "/allow"

    denies = filter_audit_records(
        records, policy_id="sbx-1", event="security_event", decision="deny", path="/deny"
    )
    assert len(denies) == 1
    assert denies[0]["policy"]["reason"] == "rule_deny"

    fallbacks = filter_audit_records(
        records, policy_id="sbx-2", decision="allow", reason="l3_fallback"
    )
    assert len(fallbacks) == 1


def test_parse_audit_jsonl_strict_mode_raises_on_invalid_json() -> None:
    with pytest.raises(json.JSONDecodeError):
        parse_audit_jsonl('{"ok": true}\nnot-json\n', strict=True)


def test_find_leaked_secrets_detects_leak_and_accepts_redacted_lines() -> None:
    secret = "cube-e2e-secret-9a8b7c6d5e4f"
    clean_lines = [
        json.dumps(
            {
                "event": "http_request",
                "credentials": {"injected": ["X-Cube-Audit-Secret"], "secret_ids": ["fp-1"]},
                "redacted_request_headers": {"X-Cube-Audit-Secret": "<redacted>"},
            }
        ),
        "<html>403 Forbidden</html>",
    ]
    assert find_leaked_secrets(clean_lines, [secret, ""]) == []

    leaked_lines = [
        *clean_lines,
        f'{{"redacted_request_headers": {{"X-Leak": "{secret}"}}}}',
    ]
    assert find_leaked_secrets(leaked_lines, [secret]) == [secret]


# ---------- Prometheus text counter parser ----------


_SAMPLE_PROM_BEFORE = """
# HELP cube_egress_requests_total Total HTTP/HTTPS requests handled by CubeEgress
# TYPE cube_egress_requests_total counter
cube_egress_requests_total{scheme="http",status_class="2xx"} 10
cube_egress_requests_total{scheme="https",status_class="2xx"} 5
# HELP cube_egress_policy_denied_total Total requests denied by CubeEgress policy
# TYPE cube_egress_policy_denied_total counter
cube_egress_policy_denied_total{reason="no_rule_match"} 2
# HELP cube_egress_tls_sign_errors_total Total TLS leaf certificate signing failures
# TYPE cube_egress_tls_sign_errors_total counter
cube_egress_tls_sign_errors_total 0
"""

_SAMPLE_PROM_AFTER = """
# HELP cube_egress_requests_total Total HTTP/HTTPS requests handled by CubeEgress
# TYPE cube_egress_requests_total counter
cube_egress_requests_total{scheme="http",status_class="2xx"} 12
cube_egress_requests_total{scheme="http",status_class="4xx"} 1
cube_egress_requests_total{scheme="https",status_class="2xx"} 5
# HELP cube_egress_policy_denied_total Total requests denied by CubeEgress policy
# TYPE cube_egress_policy_denied_total counter
cube_egress_policy_denied_total{reason="no_rule_match"} 2
cube_egress_policy_denied_total{reason="rule_deny"} 1
# HELP cube_egress_tls_sign_errors_total Total TLS leaf certificate signing failures
# TYPE cube_egress_tls_sign_errors_total counter
cube_egress_tls_sign_errors_total 0
"""


def test_parse_prometheus_text_and_delta_calculation() -> None:
    before = parse_prometheus_text(_SAMPLE_PROM_BEFORE)
    after = parse_prometheus_text(_SAMPLE_PROM_AFTER)

    assert sum_prometheus_metric(before, "cube_egress_requests_total", {"scheme": "http", "status_class": "2xx"}) == 10.0
    assert sum_prometheus_metric(before, "cube_egress_requests_total", {"scheme": "http", "status_class": "4xx"}) == 0.0
    assert sum_prometheus_metric(before, "cube_egress_tls_sign_errors_total") == 0.0

    assert (
        prometheus_counter_delta(
            before, after, "cube_egress_requests_total", {"scheme": "http", "status_class": "2xx"}
        )
        == 2.0
    )
    assert (
        prometheus_counter_delta(
            before, after, "cube_egress_requests_total", {"scheme": "http", "status_class": "4xx"}
        )
        == 1.0
    )
    # Summing without reason label aggregates across all denial reasons.
    assert (
        prometheus_counter_delta(before, after, "cube_egress_policy_denied_total")
        == 1.0
    )
    assert (
        prometheus_counter_delta(
            before, after, "cube_egress_policy_denied_total", {"reason": "rule_deny"}
        )
        == 1.0
    )


def test_parse_prometheus_text_unescapes_label_values_and_handles_timestamps() -> None:
    raw = r'custom_metric{msg="line1\n\"quoted\"\\end"} 7 1700000000000'
    samples = parse_prometheus_text(raw)
    assert len(samples) == 1
    assert samples[0].name == "custom_metric"
    assert samples[0].labels == {"msg": 'line1\n"quoted"\\end'}
    assert samples[0].value == 7.0


# ---------- RFC 6455 WebSocket accept-key & frame codec ----------


def test_ws_accept_key_matches_rfc6455_test_vector() -> None:
    # RFC 6455 Section 1.3 canonical handshake example.
    assert (
        ws_accept_key("dGhlIHNhbXBsZSBub25jZQ==")
        == "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="
    )


def _decode_from_bytes(wire: bytes) -> tuple[bool, int, bytes]:
    stream = io.BytesIO(wire)

    def read_exact(n: int) -> bytes:
        chunk = stream.read(n)
        if len(chunk) < n:
            raise EOFError("short read")
        return chunk

    return ws_decode_frame(read_exact)


@pytest.mark.parametrize(
    ("payload", "opcode", "mask"),
    [
        (b"hello-ws-1", WS_OP_TEXT, False),
        (b"hello-ws-2", WS_OP_TEXT, True),
        (b"x" * 126, WS_OP_TEXT, True),
        (b"y" * 300, WS_OP_TEXT, False),
        (b"z" * 70000, WS_OP_TEXT, True),
        (b"", WS_OP_CLOSE, True),
        (b"ping-body", WS_OP_PING, True),
        (b"pong-body", WS_OP_PONG, False),
    ],
    ids=[
        "short-unmasked",
        "short-masked",
        "len-126-masked",
        "len-300-unmasked",
        "len-70000-masked",
        "close-empty-masked",
        "ping-masked",
        "pong-unmasked",
    ],
)
def test_ws_frame_encode_decode_roundtrip(
    payload: bytes, opcode: int, mask: bool
) -> None:
    fixed_key = b"\x37\xfa\x21\x3d" if mask else None
    wire = ws_encode_frame(payload, opcode=opcode, mask=mask, mask_key=fixed_key)
    if mask and payload:
        assert payload not in wire
    fin, decoded_opcode, decoded_payload = _decode_from_bytes(wire)
    assert fin is True
    assert decoded_opcode == opcode
    assert decoded_payload == payload


def test_ws_decode_frame_raises_eof_on_truncated_stream() -> None:
    wire = ws_encode_frame(b"complete-payload", opcode=WS_OP_TEXT, mask=True)
    with pytest.raises(EOFError):
        _decode_from_bytes(wire[:-3])


def test_websocket_echo_server_loopback_handshake_echo_and_http() -> None:
    with websocket_echo_server(bind_host="127.0.0.1", port=0) as server:
        # 1. WebSocket upgrade + text frame echo + close.
        ws_key = "dGhlIHNhbXBsZSBub25jZQ=="
        with socket.create_connection(("127.0.0.1", server.port), timeout=5) as sock:
            sock.settimeout(5)
            sock.sendall(
                (
                    "GET /ws HTTP/1.1\r\n"
                    f"Host: 127.0.0.1:{server.port}\r\n"
                    "Upgrade: websocket\r\n"
                    "Connection: Upgrade\r\n"
                    f"Sec-WebSocket-Key: {ws_key}\r\n"
                    "Sec-WebSocket-Version: 13\r\n"
                    "X-Cube-WS-Inject: test-secret\r\n"
                    "\r\n"
                ).encode("ascii")
            )
            head = b""
            while b"\r\n\r\n" not in head:
                chunk = sock.recv(4096)
                assert chunk
                head += chunk
            assert head.startswith(b"HTTP/1.1 101 Switching Protocols\r\n")
            assert f"Sec-WebSocket-Accept: {ws_accept_key(ws_key)}".encode("ascii") in head

            sock.sendall(ws_encode_frame(b"hello-ws-1", opcode=WS_OP_TEXT, mask=True))
            fin, opcode, data = ws_decode_frame(lambda n: ws_recv_exact(sock, n))
            assert (fin, opcode, data) == (True, WS_OP_TEXT, b"hello-ws-1")

            sock.sendall(ws_encode_frame(b"", opcode=WS_OP_CLOSE, mask=True))
            _fin, close_op, _ = ws_decode_frame(lambda n: ws_recv_exact(sock, n))
            assert close_op == WS_OP_CLOSE

        # 2. Ordinary HTTP GET without Upgrade: websocket returns 200 JSON.
        with socket.create_connection(("127.0.0.1", server.port), timeout=5) as sock:
            sock.settimeout(5)
            sock.sendall(
                (
                    "GET /probe HTTP/1.1\r\n"
                    f"Host: 127.0.0.1:{server.port}\r\n"
                    "Connection: close\r\n"
                    "\r\n"
                ).encode("ascii")
            )
            raw = b""
            while True:
                chunk = sock.recv(4096)
                if not chunk:
                    break
                raw += chunk
            head_b, _, body_b = raw.partition(b"\r\n\r\n")
            assert head_b.startswith(b"HTTP/1.1 200 OK\r\n")
            body = json.loads(body_b.decode("utf-8"))
            assert body["path"] == "/probe"

        assert [r["path"] for r in server.requests] == ["/ws", "/probe"]
        assert server.requests[0]["headers"]["x-cube-ws-inject"] == "test-secret"


def test_ws_guest_client_and_raw_http_commands_loopback() -> None:
    with websocket_echo_server(bind_host="127.0.0.1", port=0) as server:
        ws_proc = subprocess.run(
            _ws_client_command(
                "127.0.0.1", server.port, "/ws", ["hello-ws-1", "hello-ws-2"]
            ),
            shell=True,
            capture_output=True,
            text=True,
            timeout=10,
            check=False,
        )
        assert ws_proc.returncode == 0, ws_proc.stdout + ws_proc.stderr
        ws_line = next(
            line for line in ws_proc.stdout.splitlines() if line.startswith("RESULT:")
        )
        ws_payload = json.loads(ws_line[len("RESULT:") :])
        assert ws_payload["status"] == 101
        assert ws_payload["accept_ok"] is True
        assert ws_payload["echoed"] == ["hello-ws-1", "hello-ws-2"]

        http_proc = subprocess.run(
            _raw_http_get_command(
                "127.0.0.1",
                server.port,
                "/probe",
                {"Upgrade": "h2c", "Connection": "Upgrade"},
            ),
            shell=True,
            capture_output=True,
            text=True,
            timeout=10,
            check=False,
        )
        assert http_proc.returncode == 0, http_proc.stdout + http_proc.stderr
        http_line = next(
            line for line in http_proc.stdout.splitlines() if line.startswith("RESULT:")
        )
        http_payload = json.loads(http_line[len("RESULT:") :])
        assert http_payload["status"] == 200
        echoed = json.loads(http_payload["body"])
        assert echoed["path"] == "/probe"
        assert echoed["headers"]["Upgrade"] == "h2c"
