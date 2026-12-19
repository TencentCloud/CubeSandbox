# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Hermetic coverage for L7 HTTP command retry behavior."""

from __future__ import annotations

import socket
import subprocess
import threading
from collections.abc import Iterator
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from types import SimpleNamespace
from unittest.mock import Mock
from urllib.parse import urlsplit

import pytest
from framework import l7_egress
from framework.l7_egress import (
    L7_ATTEMPTS,
    assert_http_blocked,
    http_json_command,
    is_mitm_ca_issuer,
    l7_command_timeout,
    raw_https_request_command,
)

pytestmark = pytest.mark.framework


@contextmanager
def _scripted_server(
    responses: list[tuple[int | None, str]],
) -> Iterator[tuple[str, list[int]]]:
    request_count = [0]

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self) -> None:
            index = min(request_count[0], len(responses) - 1)
            status, body = responses[index]
            request_count[0] += 1
            if status is None:
                self.close_connection = True
                self.connection.shutdown(socket.SHUT_RDWR)
                self.connection.close()
                return
            payload = body.encode()
            self.send_response(status)
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)

        def log_message(self, *_args: object) -> None:
            pass

    class Server(ThreadingHTTPServer):
        def handle_error(self, *_args: object) -> None:
            pass

    server = Server(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield f"http://127.0.0.1:{server.server_address[1]}/headers", request_count
    finally:
        server.shutdown()
        server.server_close()
        thread.join()


def _run_http_command(
    url: str, *, attempts: int = L7_ATTEMPTS
) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        http_json_command(url, timeout=2, attempts=attempts, backoff_enabled=False),
        shell=True,
        check=False,
        capture_output=True,
        text=True,
        timeout=10,
    )


@pytest.mark.parametrize("gateway_status", [502, 504])
def test_http_command_retries_gateway_failure(gateway_status: int) -> None:
    with _scripted_server([(gateway_status, "temporary"), (200, "recovered")]) as (
        url,
        request_count,
    ):
        result = _run_http_command(url)

    assert result.returncode == 0
    assert result.stdout == "STATUS:200\nrecovered\n"
    assert request_count == [2]


def test_http_command_retries_transport_failure() -> None:
    with _scripted_server([(None, ""), (200, "recovered")]) as (url, request_count):
        result = _run_http_command(url)

    assert result.returncode == 0
    assert result.stdout == "STATUS:200\nrecovered\n"
    assert request_count == [2]


def test_http_command_returns_last_gateway_failure_after_attempt_limit() -> None:
    with _scripted_server([(504, "first"), (502, "second"), (504, "last")]) as (
        url,
        request_count,
    ):
        result = _run_http_command(url)

    assert result.returncode == 0
    assert result.stdout == "STATUS:504\nlast\n"
    assert request_count == [3]


def test_http_command_does_not_retry_policy_denial() -> None:
    with _scripted_server([(403, "denied"), (200, "should not run")]) as (
        url,
        request_count,
    ):
        result = _run_http_command(url)

    assert result.returncode == 0
    assert result.stdout == "STATUS:403\ndenied\n"
    assert request_count == [1]


def test_l7_command_timeout_uses_requested_retry_budget() -> None:
    assert l7_command_timeout(10, request_timeout=2, attempts=4) == 44
    assert l7_command_timeout(10, request_timeout=10, attempts=2) == 91
    assert l7_command_timeout(100, request_timeout=10, attempts=2) == 100


def test_http_command_does_not_retry_successful_response() -> None:
    with _scripted_server([(200, "missing header"), (200, "should not run")]) as (
        url,
        request_count,
    ):
        result = _run_http_command(url)

    assert result.returncode == 0
    assert result.stdout == "STATUS:200\nmissing header\n"
    assert request_count == [1]


def test_assert_http_blocked_accepts_403_and_tls_error_and_rejects_200() -> None:
    ok_403 = SimpleNamespace(exit_code=0, stdout="STATUS:403\nforbidden\n", stderr="")
    assert_http_blocked(ok_403, "403-deny")

    ok_tls_reject = SimpleNamespace(
        exit_code=0, stdout="TLS_HANDSHAKE_ERROR:TLSV1_ALERT_INTERNAL_ERROR\n", stderr=""
    )
    assert_http_blocked(ok_tls_reject, "tls-precheck-reject")

    bad_200 = SimpleNamespace(exit_code=0, stdout="STATUS:200\nok\n", stderr="")
    with pytest.raises(AssertionError):
        assert_http_blocked(bad_200, "unexpected-200")

    assert is_mitm_ca_issuer("issuer=CN = CubeSandbox Egress MITM CA")
    assert is_mitm_ca_issuer("issuer=O=Tencent, CN=Cube Sandbox Egress CA")
    assert not is_mitm_ca_issuer("issuer=C = US, O = DigiCert Inc, CN = DigiCert Global G2 TLS RSA SHA256 2020 CA1")


@pytest.mark.parametrize(
    "out",
    [
        "ERROR:UnicodeError:label empty or too long",
        "ERROR:gaierror:Temporary failure in name resolution",
        "ERROR:TimeoutError:timed out",
        "ERROR:ConnectionResetError:connection reset after handshake",
        "ERROR:BadResponse:''",
        "TLS_HANDSHAKE_ERROR:WRONG_VERSION_NUMBER",
        "TLS_HANDSHAKE_ERROR:CERTIFICATE_VERIFY_FAILED",
        "STATUS:502",
        "",
    ],
)
def test_inconclusive_l7_errors_are_not_denials(out):
    with pytest.raises(AssertionError):
        assert_http_blocked(SimpleNamespace(exit_code=0, stdout=out, stderr=""), "inconclusive")


def test_local_idna_failure_is_not_a_tls_rejection():
    with _scripted_server([(200, "")]) as (url, _):
        port = urlsplit(url).port
        assert port is not None
        cmd = raw_https_request_command("127.0.0.1", port, sni="example..", host_header="example")
        result = subprocess.run(cmd, shell=True, check=True, capture_output=True, text=True, timeout=5)
    assert result.stdout.startswith("ERROR:UnicodeError:")


def test_dns_update_rejects_unresolved_output():
    from cases.network.test_policy_update import test_update_keeps_dns_working_for_domain_policy

    sandbox = Mock()
    sandbox.run_command.return_value = SimpleNamespace(exit_code=0, stdout="UNRESOLVED\n", stderr="")
    with pytest.raises(AssertionError, match="DNS resolution failed"):
        test_update_keeps_dns_working_for_domain_policy(sandbox, SimpleNamespace(command_timeout=5))


@pytest.mark.parametrize(
    "scheme,port,grant",
    [
        ("http", 80, "example.com"),
        ("https", 443, "example.com"),
        ("http", 8080, "example.com:8080:http"),
        ("https", 8443, "example.com:8443:https"),
    ],
)
def test_domain_grant_and_probes_agree(monkeypatch, scheme, port, grant):
    monkeypatch.setattr(l7_egress, "DOMAIN_SCHEME", scheme)
    monkeypatch.setattr(l7_egress, "DOMAIN_PORT", port)
    host = "example.com"
    assert l7_egress.domain_grant(host) == grant
    assert l7_egress.domain_grant("*." + host) == "*." + grant
    assert l7_egress.domain_url(host) == f"{scheme}://{host}:{port}/"

    sandbox = Mock()
    sandbox.run_command.return_value = SimpleNamespace(exit_code=0, stdout="STATUS:403", stderr="")
    l7_egress.assert_domain_blocked(sandbox, SimpleNamespace(command_timeout=5), host, port, scheme=scheme)
    command = sandbox.run_command.call_args.args[0]
    if scheme == "http":
        assert l7_egress.domain_url(host) in command
    else:
        assert f"port = {port}\n" in command and f"sni = {host!r}" in command


def test_custom_https_fresh_attempts_and_diagnostics(monkeypatch):
    from cases.network import test_l7_custom_port as custom

    monkeypatch.setattr(custom.time, "sleep", lambda _: None)
    adapter = Mock()
    config = SimpleNamespace(command_timeout=10)
    url = "https://example.com:1012/"
    transport = SimpleNamespace(exit_code=52, stdout="000 0", stderr="empty reply")
    gateway = SimpleNamespace(exit_code=0, stdout="502 150", stderr="")
    success = SimpleNamespace(exit_code=0, stdout="200 502", stderr="")
    adapter.run_command.side_effect = [transport, gateway, success]
    custom._assert_custom_https_response(adapter, config, url)
    assert adapter.run_command.call_count == 3
    assert "--retry" not in adapter.run_command.call_args.args[0]

    adapter.run_command.side_effect = [
        transport,
        SimpleNamespace(exit_code=0, stdout="403 150", stderr=""),
        success,
    ]
    with pytest.raises(pytest.fail.Exception, match="curl=52.*empty reply.*HTTP=403"):
        custom._assert_custom_https_response(adapter, config, url)
