# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Unit tests for background commands and process control in ``cubesandbox._commands``."""

from __future__ import annotations

import base64
import json
from unittest.mock import patch

import httpx
import pytest
from test_sandbox import connect_envelope, make_sandbox

from cubesandbox import (
    CommandHandle,
    CommandOutput,
    CommandResult,
    CubeSandboxError,
    ProcessInfo,
)


def _data_frame(**fields: bytes) -> bytes:
    payload = {k: base64.b64encode(v).decode("ascii") for k, v in fields.items()}
    return connect_envelope(0, json.dumps({"event": {"data": payload}}))


def _start_frame(pid: int) -> bytes:
    return connect_envelope(0, json.dumps({"event": {"start": {"pid": pid}}}))


def _end_frame(**fields: object) -> bytes:
    return connect_envelope(0, json.dumps({"event": {"end": fields}}))


def _eos_frame(error: dict[str, str] | None = None) -> bytes:
    body = json.dumps({"error": error}) if error else "{}"
    return connect_envelope(0x02, body)


def _stream_response(*frames: bytes) -> httpx.Response:
    return httpx.Response(
        200,
        headers={"content-type": "application/connect+json"},
        stream=httpx.ByteStream(b"".join(frames)),
    )


def _decode_connect_request_body(content: bytes) -> dict:
    assert len(content) >= 5
    flags = content[0]
    size = int.from_bytes(content[1:5], "big")
    assert flags == 0
    assert len(content) == 5 + size
    return json.loads(content[5:].decode("utf-8"))


class TestCommandsBackground:
    def test_run_background_returns_handle_and_wait_collects_output(self):
        sb = make_sandbox()
        sb._data["envdAccessToken"] = "tok-test"
        captured: list[httpx.Request] = []

        def handler(request: httpx.Request) -> httpx.Response:
            captured.append(request)
            return _stream_response(
                _start_frame(4242),
                _data_frame(stdout=b"hello "),
                _data_frame(stderr=b"warn\n"),
                _data_frame(stdout=b"world\n"),
                _end_frame(exitCode=0, exited=True),
                _eos_frame(),
            )

        client = httpx.Client(transport=httpx.MockTransport(handler))
        stdout_cb: list[str] = []
        stderr_cb: list[str] = []
        wait_stdout: list[str] = []

        with patch.object(sb, "_build_data_client", return_value=client):
            handle = sb.commands.run(
                "echo hello world",
                background=True,
                stdin=True,
                cwd="/workspace",
                envs={"FOO": "bar"},
                on_stdout=stdout_cb.append,
                on_stderr=stderr_cb.append,
            )
            assert isinstance(handle, CommandHandle)
            assert handle.pid == 4242
            assert handle.exit_code is None

            result = handle.wait(on_stdout=wait_stdout.append)

        assert isinstance(result, CommandResult)
        assert result.stdout == "hello world\n"
        assert result.stderr == "warn\n"
        assert result.exit_code == 0
        assert handle.stdout == "hello world\n"
        assert handle.stderr == "warn\n"
        assert handle.exit_code == 0
        assert stdout_cb == ["hello ", "world\n"]
        assert wait_stdout == ["hello ", "world\n"]
        assert stderr_cb == ["warn\n"]

        # Calling wait() again returns the cached result cleanly.
        assert handle.wait() == result

        assert len(captured) == 1
        req = captured[0]
        assert req.url.path == "/process.Process/Start"
        assert "Connect-Timeout-Ms" not in req.headers
        assert req.headers["X-Access-Token"] == "tok-test"
        body = _decode_connect_request_body(req.content)
        assert body["stdin"] is True
        assert body["process"]["cmd"] == "/bin/bash"
        assert body["process"]["args"] == ["-l", "-c", "echo hello world"]
        assert body["process"]["cwd"] == "/workspace"
        assert body["process"]["envs"] == {"FOO": "bar"}

    def test_run_background_non_zero_exit_returns_result_without_raising(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return _stream_response(
                _start_frame(77),
                _data_frame(stderr=b"boom\n"),
                _end_frame(exitCode=2, exited=True, error="exit status 2"),
                _eos_frame(),
            )

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            handle = sb.commands.run("exit 2", background=True)
            result = handle.wait()

        assert result.exit_code == 2
        assert result.stderr == "boom\n"
        assert handle.error == "exit status 2"

    def test_run_background_iteration_supports_namedtuple_and_unpacking(self):
        sb = make_sandbox()
        # Split a multi-byte UTF-8 character ("中" = e4 b8 ad) across two frames.
        utf8_bytes = "中文".encode()

        def handler(request: httpx.Request) -> httpx.Response:
            return _stream_response(
                _start_frame(101),
                _data_frame(stdout=utf8_bytes[:2]),
                _data_frame(stdout=utf8_bytes[2:]),
                _data_frame(stderr=b"err"),
                _end_frame(exitCode=0, exited=True),
                _eos_frame(),
            )

        client = httpx.Client(transport=httpx.MockTransport(handler))
        chunks: list[CommandOutput] = []
        unpacked: list[tuple[str | None, str | None]] = []

        with patch.object(sb, "_build_data_client", return_value=client):
            handle = sb.commands.run("echo 中文", background=True)
            for item in handle:
                chunks.append(item)
                out, err = item
                unpacked.append((out, err))

        assert "".join(c.stdout or "" for c in chunks) == "中文"
        assert "".join(c.stderr or "" for c in chunks) == "err"
        assert unpacked[-1] == (None, "err")
        assert handle.exit_code == 0

    def test_run_foreground_invokes_streaming_callbacks_and_forwards_stdin(self):
        sb = make_sandbox()
        captured: list[httpx.Request] = []

        def handler(request: httpx.Request) -> httpx.Response:
            captured.append(request)
            return _stream_response(
                _start_frame(9),
                _data_frame(stdout=b"line1\n"),
                _data_frame(stderr=b"err1\n"),
                _end_frame(exitCode=0, exited=True),
                _eos_frame(),
            )

        client = httpx.Client(transport=httpx.MockTransport(handler))
        outs: list[str] = []
        errs: list[str] = []

        with patch.object(sb, "_build_data_client", return_value=client):
            res = sb.commands.run(
                "echo line1",
                stdin=True,
                on_stdout=outs.append,
                on_stderr=errs.append,
            )

        assert res == CommandResult(stdout="line1\n", stderr="err1\n", exit_code=0)
        assert outs == ["line1\n"]
        assert errs == ["err1\n"]
        assert _decode_connect_request_body(captured[0].content)["stdin"] is True

    def test_list_connect_send_stdin_close_stdin_kill(self):
        sb = make_sandbox()
        requests_seen: list[tuple[str, dict, dict[str, str]]] = []

        def handler(request: httpx.Request) -> httpx.Response:
            path = request.url.path
            if path == "/process.Process/List":
                requests_seen.append((path, json.loads(request.content.decode()), dict(request.headers)))
                return httpx.Response(
                    200,
                    json={
                        "processes": [
                            {
                                "pid": 500,
                                "tag": "web",
                                "config": {
                                    "cmd": "/bin/bash",
                                    "args": ["-l", "-c", "python -m http.server"],
                                    "envs": {"PORT": "8000"},
                                    "cwd": "/app",
                                },
                            }
                        ]
                    },
                )
            if path == "/process.Process/Connect":
                requests_seen.append((path, _decode_connect_request_body(request.content), dict(request.headers)))
                return _stream_response(
                    _start_frame(500),
                    _data_frame(stdout=b"serving\n"),
                    _end_frame(exitCode=0, exited=True),
                    _eos_frame(),
                )
            if path in (
                "/process.Process/SendInput",
                "/process.Process/CloseStdin",
                "/process.Process/SendSignal",
            ):
                requests_seen.append((path, json.loads(request.content.decode()), dict(request.headers)))
                return httpx.Response(200, json={})
            raise AssertionError(f"unexpected path: {path}")

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            procs = sb.commands.list()
            assert procs == [
                ProcessInfo(
                    pid=500,
                    cmd="/bin/bash",
                    args=["-l", "-c", "python -m http.server"],
                    envs={"PORT": "8000"},
                    cwd="/app",
                    tag="web",
                )
            ]

            handle = sb.commands.connect(500)
            assert handle.pid == 500
            handle.send_stdin("hello\n")
            handle.close_stdin()
            assert handle.kill() is True
            result = handle.wait()
            assert result == CommandResult(stdout="serving\n", stderr="", exit_code=0)

        paths = [p for p, _, _ in requests_seen]
        assert paths == [
            "/process.Process/List",
            "/process.Process/Connect",
            "/process.Process/SendInput",
            "/process.Process/CloseStdin",
            "/process.Process/SendSignal",
        ]

        # Verify unary Content-Type and payloads
        list_req = requests_seen[0]
        assert list_req[2]["content-type"] == "application/json"

        connect_req = requests_seen[1]
        assert connect_req[1] == {"process": {"pid": 500}}
        assert "connect-timeout-ms" not in connect_req[2]

        send_req = requests_seen[2]
        assert send_req[1] == {
            "process": {"pid": 500},
            "input": {"stdin": base64.b64encode(b"hello\n").decode("ascii")},
        }

        close_req = requests_seen[3]
        assert close_req[1] == {"process": {"pid": 500}}

        kill_req = requests_seen[4]
        assert kill_req[1] == {"process": {"pid": 500}, "signal": "SIGNAL_SIGKILL"}

    def test_kill_returns_false_on_not_found(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(
                404,
                json={"code": "not_found", "message": "process 999 not found"},
            )

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            assert sb.commands.kill(999) is False

    def test_kill_raises_on_server_error(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(500, json={"message": "internal failure"})

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            with pytest.raises(CubeSandboxError, match="SendSignal failed: HTTP 500: internal failure"):
                sb.commands.kill(999)

    def test_disconnect_closes_stream_without_killing(self):
        sb = make_sandbox()
        closed = False

        class _TrackingStream(httpx.SyncByteStream):
            def __iter__(self):
                yield _start_frame(88)
                yield _data_frame(stdout=b"tick\n")

            def close(self) -> None:
                nonlocal closed
                closed = True

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(
                200,
                headers={"content-type": "application/connect+json"},
                stream=_TrackingStream(),
            )

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            handle = sb.commands.run("sleep 60", background=True)
            assert handle.pid == 88
            handle.disconnect()

        assert closed is True

    def test_background_start_errors_without_start_event(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return _stream_response(_eos_frame())

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            with pytest.raises(CubeSandboxError, match="stream closed before start event"):
                sb.commands.run("echo hi", background=True)

    def test_background_timeout_sets_connect_timeout_header(self):
        sb = make_sandbox()
        captured: list[httpx.Request] = []

        def handler(request: httpx.Request) -> httpx.Response:
            captured.append(request)
            return _stream_response(
                _start_frame(12),
                _end_frame(exitCode=0, exited=True),
                _eos_frame(),
            )

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            handle = sb.commands.run("sleep 1", background=True, timeout=15)
            handle.wait()

        assert captured[0].headers["Connect-Timeout-Ms"] == "15000"

    def test_kill_does_not_treat_misrouted_404_html_as_not_found(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(
                404,
                headers={"content-type": "text/html; charset=utf-8"},
                content=b"<!DOCTYPE html><html><body>404 Not Found</body></html>",
            )

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            with pytest.raises(CubeSandboxError, match="CUBE_PROXY_NODE_IP"):
                sb.commands.kill(999)

    def test_list_rejects_misrouted_200_html_page(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return httpx.Response(
                200,
                headers={"content-type": "text/html; charset=utf-8"},
                content=b"<!DOCTYPE html><html><body>Cube Web UI</body></html>",
            )

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            with pytest.raises(CubeSandboxError, match="received HTML instead of a Connect response"):
                sb.commands.list()

    def test_unary_uses_config_request_timeout_by_default(self):
        sb = make_sandbox()
        sb._config.request_timeout = 12.0
        captured: list[httpx.Request] = []

        def handler(request: httpx.Request) -> httpx.Response:
            captured.append(request)
            return httpx.Response(200, json={"processes": []})

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            assert sb.commands.list() == []

        assert captured[0].headers["Connect-Timeout-Ms"] == "12000"

    def test_background_start_skips_leading_keepalive_frames(self):
        sb = make_sandbox()

        def handler(request: httpx.Request) -> httpx.Response:
            return _stream_response(
                connect_envelope(0, '{"event":{"keepalive":{}}}'),
                _start_frame(321),
                _data_frame(stdout=b"ok\n"),
                _end_frame(exitCode=0, exited=True),
                _eos_frame(),
            )

        client = httpx.Client(transport=httpx.MockTransport(handler))
        with patch.object(sb, "_build_data_client", return_value=client):
            handle = sb.commands.run("echo ok", background=True)
            assert handle.pid == 321
            res = handle.wait()

        assert res == CommandResult(stdout="ok\n", stderr="", exit_code=0)

    def test_foreground_run_forwards_request_timeout(self):
        sb = make_sandbox()
        seen_timeouts: list[object] = []

        def handler(request: httpx.Request) -> httpx.Response:
            return _stream_response(
                _start_frame(10),
                _data_frame(stdout=b"fg\n"),
                _end_frame(exitCode=0, exited=True),
                _eos_frame(),
            )

        client = httpx.Client(transport=httpx.MockTransport(handler))
        orig_stream = client.stream

        def spy_stream(*args, **kwargs):
            seen_timeouts.append(kwargs.get("timeout"))
            return orig_stream(*args, **kwargs)

        with (
            patch.object(sb, "_build_data_client", return_value=client),
            patch.object(client, "stream", side_effect=spy_stream),
        ):
            res = sb.commands.run("echo fg", timeout=30, request_timeout=7.5)

        assert res == CommandResult(stdout="fg\n", stderr="", exit_code=0)
        assert seen_timeouts == [7.5]
