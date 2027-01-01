# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

from __future__ import annotations

import base64
import codecs
import json
import re
import struct
from collections.abc import Callable, Generator, Iterable
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, Any, Literal, NamedTuple, overload

import httpx

from ._exceptions import CubeSandboxError

if TYPE_CHECKING:
    from .sandbox import Sandbox


ENVD_PORT = 49983
CONNECT_PROTOCOL_VERSION = "1"
CONNECT_CONTENT_TYPE = "application/connect+json"
CONNECT_END_STREAM_FLAG = 0x02
CONNECT_COMPRESSED_FLAG = 0x01
MAX_CONNECT_ENVELOPE_SIZE = 64 * 1024 * 1024
DEFAULT_ENVD_USER = "root"
_SIGNAL_SIGKILL = "SIGNAL_SIGKILL"
_CONNECT_KNOWN_FLAGS = CONNECT_COMPRESSED_FLAG | CONNECT_END_STREAM_FLAG
# Hints shared with the Go SDK (sdk/go/connect.go). The routing hint is for
# HTML pages; a body that is not Connect-framed can also be a compressed
# response, so its hint names that cause too.
_ROUTING_HINT = (
    "check whether CUBE_PROXY_NODE_IP is configured or if the data-plane endpoint "
    "points to a web service"
)
_NOT_AN_ENVELOPE_HINT = (
    "check whether CUBE_PROXY_NODE_IP is configured, the data-plane endpoint "
    "points to a web service, or the response was compressed"
)
# Bounds for reading an HTTP error body on a Connect stream request, as in
# the Go SDK (maxRoutingPagePeekBytes, maxDiagnosticMsgLen, maxErrorBodyBytes).
_MAX_ROUTING_PAGE_PEEK_BYTES = 4096
_MAX_DIAGNOSTIC_BYTES = 200
_MAX_ERROR_BODY_BYTES = 64 * 1024


def _connect_header_error(header: bytes | bytearray) -> str | None:
    """Return a diagnostic when ``header`` cannot start a Connect envelope.

    A misrouted request can get an HTML page, JSON or a gzip body back with
    HTTP 200. Read as an envelope, ``<!DOCTYPE`` becomes flags ``0x3c`` and a
    length of 558124867, which was reported as an oversized message. Reject
    unknown flag bits before the length is interpreted, as the Go SDK does.
    """
    if header[0] & ~_CONNECT_KNOWN_FLAGS:
        return (
            f"response is not a Connect envelope (first 5 bytes: {bytes(header[:5]).hex()}); "
            f"{_NOT_AN_ENVELOPE_HINT}"
        )
    return None


def _media_type(resp: httpx.Response) -> str:
    return str(resp.headers.get("content-type", "")).split(";", 1)[0].strip().lower()


def _html_response_error(resp: httpx.Response) -> str | None:
    """Return a diagnostic for an HTTP 200 ``text/html`` response.

    A Connect stream is never labelled ``text/html``; such a response means
    the request reached a Web UI or portal page instead of CubeProxy. The
    body is not read.
    """
    if resp.status_code != 200 or _media_type(resp) != "text/html":
        return None
    content_type = _sanitize(resp.headers.get("content-type", ""))
    return (
        f'received HTML instead of a Connect response (content-type "{content_type}"); '
        f"{_ROUTING_HINT}"
    )


def _looks_like_json_error_document(body: bytes) -> bool:
    """Whether ``body`` is a JSON object with a non-empty message/detail/error string."""
    trimmed = body.strip()
    if not trimmed.startswith(b"{"):
        return False
    try:
        doc = json.loads(trimmed)
    except ValueError:
        return False
    if not isinstance(doc, dict):
        return False
    fields = [doc.get(key) for key in ("message", "detail", "error")]
    # Go decodes these fields as strings; any other type fails the decode.
    if any(value is not None and not isinstance(value, str) for value in fields):
        return False
    return any(isinstance(value, str) and value.strip() for value in fields)


def _is_routing_page(status_code: int, media_type: str, body: bytes) -> bool:
    """Whether an HTTP error body looks like a Web UI or gateway page.

    Mirrors ``isRoutingPage`` in the Go SDK: an HTML media type or an
    HTML-looking body, or a 404 with a non-empty ``text/*`` body that is not
    JSON (for example Go's ``404 page not found``). A JSON API error document
    keeps the server's message even when it is labelled ``text/html``, and a
    possibly truncated JSON object is left to the API error parser.
    """
    trimmed = body.strip()
    if trimmed.startswith(b"{"):
        try:
            json.loads(trimmed)
        except ValueError:
            return False
    head = trimmed[: len(b"<!doctype")].lower()
    if media_type == "text/html" or head.startswith((b"<!doctype", b"<html")):
        return not _looks_like_json_error_document(trimmed)
    if status_code != 404 or not media_type.startswith("text/") or not trimmed:
        return False
    return not trimmed.startswith(b"{")


def _is_routing_page_prefix(status_code: int, media_type: str, prefix: bytes) -> bool:
    """Whether the first bytes of a body already make it a routing page.

    True only when the rest of the body cannot change what
    ``_is_routing_page`` decides: a body that may be JSON needs to be read
    in full, everything else is decided by its media type or first bytes.
    """
    trimmed = prefix.lstrip()
    if not trimmed or trimmed.startswith(b"{"):
        return False
    if media_type == "text/html":
        return True
    if trimmed[: len(b"<!doctype")].lower().startswith((b"<!doctype", b"<html")):
        return True
    return status_code == 404 and media_type.startswith("text/")


def _routing_page_hint(status_code: int) -> str:
    if status_code in (401, 403):
        return (
            "received an HTML/text page instead of a Connect stream; check credentials "
            "or whether a portal is intercepting the request"
        )
    if status_code >= 500:
        return (
            "received an HTML error page instead of a Connect stream; the request may "
            "have reached CubeProxy but the upstream envd or sandbox node is unreachable"
        )
    return f"response may be an HTML/text page instead of a Connect stream; {_ROUTING_HINT}"


def _decode_prefix(raw: bytes) -> str:
    """Decode ``raw``, dropping an incomplete trailing UTF-8 sequence."""
    return codecs.getincrementaldecoder("utf-8")("replace").decode(raw, final=False)


def _truncate_diagnostic(message: str) -> str:
    """Cut ``message`` to 200 UTF-8 bytes on a character boundary, as Go does."""
    raw = message.encode("utf-8")
    if len(raw) <= _MAX_DIAGNOSTIC_BYTES:
        return message
    return _decode_prefix(raw[:_MAX_DIAGNOSTIC_BYTES]) + "..."


def _read_error_body(resp: httpx.Response) -> tuple[bytes, bool] | None:
    """Read at most ``_MAX_ERROR_BODY_BYTES + 1`` bytes of an error body.

    Stops as soon as the bytes read so far identify a routing page, so a
    gateway that sends a short page and keeps the connection open does not
    block the caller (the data client has no read timeout). Returns the
    bytes and whether the whole body was read, or ``None`` if the body
    cannot be read; callers then report the status alone.
    """
    media_type = _media_type(resp)
    raw = bytearray()
    try:
        for chunk in resp.iter_bytes():
            raw.extend(chunk)
            if len(raw) > _MAX_ERROR_BODY_BYTES:
                return bytes(raw[: _MAX_ERROR_BODY_BYTES + 1]), False
            if _is_routing_page_prefix(resp.status_code, media_type, bytes(raw[:_MAX_ROUTING_PAGE_PEEK_BYTES])):
                return bytes(raw), False
    except httpx.HTTPError:
        return None
    return bytes(raw), True


def _stream_http_error_detail(resp: httpx.Response) -> str:
    """Describe an HTTP error response to a Connect stream request.

    Like the Go SDK's ``validateConnectResponse``: at most 64 KiB of the body
    is read. A routing page (a misrouted request landing on a Web UI, gateway
    or portal) is recognised from its first bytes, reported from at most its
    first 4 KiB, truncated to 200 bytes and followed by a status-specific
    hint; the rest of it is not read. Any other body longer than 64 KiB is
    cut and marked ``[truncated]``. A body that cannot be read leaves only
    the status in the caller's message.
    """
    body = _read_error_body(resp)
    if body is None:
        return ""
    raw, complete = body
    peek = raw[:_MAX_ROUTING_PAGE_PEEK_BYTES]
    if _is_routing_page(resp.status_code, _media_type(resp), peek):
        cut = not complete or len(raw) > len(peek)
        text = (_decode_prefix(peek) if cut else peek.decode("utf-8", "replace")).strip()
        hint = _routing_page_hint(resp.status_code)
        return f"{_sanitize(_truncate_diagnostic(text))}; {hint}" if text else hint
    if len(raw) > _MAX_ERROR_BODY_BYTES:
        return _sanitize(_decode_prefix(raw[:_MAX_ERROR_BODY_BYTES]).strip()) + " [truncated]"
    return _sanitize(_error_detail_from_body(raw))


_CONTROL_CHARS = re.compile(r"[\x00-\x08\x0b-\x1f\x7f-\x9f]")


def _sanitize(text: str) -> str:
    """Replace control characters in server text.

    CRLF and CR become a line break first. C0 controls (except tab and line
    feed), DEL and C1 controls, which include the 8-bit CSI that terminals
    treat like ``ESC [``, become U+FFFD.
    """
    return _CONTROL_CHARS.sub("\ufffd", re.sub(r"\r\n?", "\n", text))


@dataclass
class CommandResult:
    stdout: str
    stderr: str
    exit_code: int


class CommandOutput(NamedTuple):
    """Incremental stdout/stderr chunk yielded while iterating a :class:`CommandHandle`."""

    stdout: str | None = None
    stderr: str | None = None


@dataclass
class ProcessInfo:
    """Metadata for a running process returned by :meth:`Commands.list`."""

    pid: int
    cmd: str
    args: list[str] = field(default_factory=list)
    envs: dict[str, str] = field(default_factory=dict)
    cwd: str | None = None
    tag: str | None = None


class CommandHandle:
    """Handle to a running background or reattached command.

    Mirrors :class:`cubesandbox.PtyHandle`: iterate over the handle to stream
    :class:`CommandOutput` chunks, call :meth:`wait` to drain the stream and
    receive a :class:`CommandResult`, or call :meth:`disconnect` to detach
    without killing the process inside the sandbox.
    """

    def __init__(
        self,
        pid: int,
        events: Generator[dict[str, Any], None, None],
        handle_kill: Callable[[float | None], bool],
        handle_send_stdin: Callable[[bytes, float | None], None],
        handle_close_stdin: Callable[[float | None], None],
        *,
        on_stdout: Callable[[str], None] | None = None,
        on_stderr: Callable[[str], None] | None = None,
    ) -> None:
        self._pid = pid
        self._events = events
        self._handle_kill = handle_kill
        self._handle_send_stdin = handle_send_stdin
        self._handle_close_stdin = handle_close_stdin
        self._on_stdout = on_stdout
        self._on_stderr = on_stderr
        self._stdout_chunks: list[str] = []
        self._stderr_chunks: list[str] = []
        self._stdout_decoder = codecs.getincrementaldecoder("utf-8")("replace")
        self._stderr_decoder = codecs.getincrementaldecoder("utf-8")("replace")
        self._exit_code: int | None = None
        self._error: str | None = None
        self._exited: bool = False

    @property
    def pid(self) -> int:
        """Process ID inside the sandbox."""
        return self._pid

    @property
    def stdout(self) -> str:
        """Collected stdout decoded so far."""
        return "".join(self._stdout_chunks)

    @property
    def stderr(self) -> str:
        """Collected stderr decoded so far."""
        return "".join(self._stderr_chunks)

    @property
    def exit_code(self) -> int | None:
        """Exit code once the process has finished, otherwise ``None``."""
        return self._exit_code

    @property
    def error(self) -> str | None:
        """Error message reported by envd for the process, if any."""
        return self._error

    def __iter__(self) -> Generator[CommandOutput, None, None]:
        return self._handle_events()

    def _emit_output(self, stdout_text: str, stderr_text: str) -> CommandOutput | None:
        if stdout_text:
            self._stdout_chunks.append(stdout_text)
            if self._on_stdout is not None:
                self._on_stdout(stdout_text)
        if stderr_text:
            self._stderr_chunks.append(stderr_text)
            if self._on_stderr is not None:
                self._on_stderr(stderr_text)
        if stdout_text or stderr_text:
            return CommandOutput(
                stdout=stdout_text or None,
                stderr=stderr_text or None,
            )
        return None

    def _handle_events(self) -> Generator[CommandOutput, None, None]:
        try:
            for event in self._events:
                data = event.get("data") or {}
                stdout_text = ""
                stderr_text = ""
                if data.get("stdout"):
                    stdout_text = self._stdout_decoder.decode(
                        base64.b64decode(data["stdout"]), final=False
                    )
                if data.get("stderr"):
                    stderr_text = self._stderr_decoder.decode(
                        base64.b64decode(data["stderr"]), final=False
                    )
                chunk = self._emit_output(stdout_text, stderr_text)
                if chunk is not None:
                    yield chunk

                end = event.get("end")
                if end is not None:
                    tail = self._emit_output(
                        self._stdout_decoder.decode(b"", final=True),
                        self._stderr_decoder.decode(b"", final=True),
                    )
                    if tail is not None:
                        yield tail
                    self._exit_code = _extract_exit_code(end)
                    self._error = end.get("error") or None
                    self._exited = True
        finally:
            try:
                self._events.close()
            except Exception:
                pass

    def wait(
        self,
        on_stdout: Callable[[str], None] | None = None,
        on_stderr: Callable[[str], None] | None = None,
    ) -> CommandResult:
        """Block until the process exits and return its :class:`CommandResult`.

        Matches existing :meth:`Commands.run` semantics: a non-zero exit code is
        returned in :attr:`CommandResult.exit_code` rather than raising.
        """
        if not self._exited:
            for chunk in self:
                if chunk.stdout is not None and on_stdout is not None:
                    on_stdout(chunk.stdout)
                if chunk.stderr is not None and on_stderr is not None:
                    on_stderr(chunk.stderr)

        if not self._exited:
            raise CubeSandboxError("process stream ended without EndEvent")
        if self._exit_code is None:
            if self._error:
                raise CubeSandboxError(f"process failed: {self._error}")
            raise CubeSandboxError("process EndEvent missing exit code")
        return CommandResult(
            stdout=self.stdout,
            stderr=self.stderr,
            exit_code=self._exit_code,
        )

    def disconnect(self) -> None:
        """Stop receiving events without killing the process inside the sandbox."""
        try:
            self._events.close()
        except Exception:
            pass

    def kill(self, request_timeout: float | None = None) -> bool:
        """Send ``SIGKILL`` to the process. Returns ``False`` if already exited."""
        return self._handle_kill(request_timeout)

    def send_stdin(
        self,
        data: str | bytes,
        request_timeout: float | None = None,
    ) -> None:
        """Write data to the process stdin (requires ``stdin=True`` on start)."""
        raw = data.encode("utf-8") if isinstance(data, str) else data
        self._handle_send_stdin(raw, request_timeout)

    def close_stdin(self, request_timeout: float | None = None) -> None:
        """Close the process stdin to signal EOF."""
        self._handle_close_stdin(request_timeout)


class Commands:
    def __init__(self, sandbox: Sandbox) -> None:
        self._sandbox = sandbox

    def _client(self) -> httpx.Client:
        if self._sandbox._client is None:
            self._sandbox._client = self._sandbox._build_data_client()
        return self._sandbox._client

    def _url(self, method: str) -> str:
        return f"http://{self._sandbox.get_host(ENVD_PORT)}/process.Process/{method}"

    def _build_headers(
        self,
        *,
        streaming: bool,
        user: str | None = None,
        timeout: float | None = None,
    ) -> dict[str, str]:
        if streaming:
            headers = {
                "Content-Type": CONNECT_CONTENT_TYPE,
                "Connect-Protocol-Version": CONNECT_PROTOCOL_VERSION,
                "Connect-Content-Encoding": "identity",
            }
        else:
            headers = {
                "Content-Type": "application/json",
                "Connect-Protocol-Version": CONNECT_PROTOCOL_VERSION,
            }
        effective_timeout = _normalize_timeout(timeout)
        if effective_timeout is not None:
            headers["Connect-Timeout-Ms"] = str(int(effective_timeout * 1000))
        access_token = self._sandbox._data.get("envdAccessToken")
        if access_token:
            headers["X-Access-Token"] = access_token
        if user:
            headers.update(_user_headers(user))
        return headers

    def _unary(
        self,
        method: str,
        payload: dict[str, Any],
        *,
        user: str | None = None,
        request_timeout: float | None = None,
        allow_not_found: bool = False,
    ) -> dict[str, Any] | None:
        client = self._client()
        raw_timeout = (
            self._sandbox._config.request_timeout
            if request_timeout is None
            else request_timeout
        )
        effective_timeout = _normalize_timeout(raw_timeout)
        headers = self._build_headers(
            streaming=False,
            user=user,
            timeout=effective_timeout,
        )
        with client.stream(
            "POST",
            self._url(method),
            content=json.dumps(payload).encode("utf-8"),
            headers=headers,
            timeout=effective_timeout,
        ) as resp:
            if resp.status_code >= 400:
                body_info = _read_error_body(resp)
                raw_err = body_info[0] if body_info is not None else b""
                complete = body_info[1] if body_info is not None else True
                media_type = _media_type(resp)
                peek = raw_err[:_MAX_ROUTING_PAGE_PEEK_BYTES]
                if _is_routing_page(resp.status_code, media_type, peek):
                    cut = not complete or len(raw_err) > len(peek)
                    text = (
                        _decode_prefix(peek) if cut else peek.decode("utf-8", "replace")
                    ).strip()
                    hint = _routing_page_hint(resp.status_code)
                    detail = f"{_sanitize(_truncate_diagnostic(text))}; {hint}" if text else hint
                    raise CubeSandboxError(
                        f"{method} failed: HTTP {resp.status_code}: {detail}",
                        resp.status_code,
                    )
                if allow_not_found and _is_connect_not_found_body(resp.status_code, raw_err):
                    return None
                if len(raw_err) > _MAX_ERROR_BODY_BYTES:
                    detail = (
                        _sanitize(_decode_prefix(raw_err[:_MAX_ERROR_BODY_BYTES]).strip())
                        + " [truncated]"
                    )
                else:
                    detail = _sanitize(_error_detail_from_body(raw_err))
                suffix = f": {detail}" if detail else ""
                raise CubeSandboxError(
                    f"{method} failed: HTTP {resp.status_code}{suffix}",
                    resp.status_code,
                )

            html_error = _html_response_error(resp)
            if html_error:
                raise CubeSandboxError(f"{method} failed: {html_error}")

            raw = resp.read()
        if not raw:
            return {}
        try:
            parsed = json.loads(raw.decode("utf-8"))
        except json.JSONDecodeError as exc:
            raise CubeSandboxError(f"{method}: invalid JSON response: {exc}") from exc
        if not isinstance(parsed, dict):
            raise CubeSandboxError(f"{method}: expected JSON object response")
        return parsed

    @overload
    def run(
        self,
        cmd: str,
        *,
        background: Literal[False] = False,
        stdin: bool = False,
        on_stdout: Callable[[str], None] | None = None,
        on_stderr: Callable[[str], None] | None = None,
        timeout: float | None = None,
        cwd: str | None = None,
        envs: dict[str, str] | None = None,
        env: dict[str, str] | None = None,
        user: str | None = None,
        request_timeout: float | None = None,
        **kwargs: Any,
    ) -> CommandResult: ...

    @overload
    def run(
        self,
        cmd: str,
        *,
        background: Literal[True],
        stdin: bool = False,
        on_stdout: Callable[[str], None] | None = None,
        on_stderr: Callable[[str], None] | None = None,
        timeout: float | None = None,
        cwd: str | None = None,
        envs: dict[str, str] | None = None,
        env: dict[str, str] | None = None,
        user: str | None = None,
        request_timeout: float | None = None,
        **kwargs: Any,
    ) -> CommandHandle: ...

    @overload
    def run(
        self,
        cmd: str,
        *,
        background: bool,
        stdin: bool = False,
        on_stdout: Callable[[str], None] | None = None,
        on_stderr: Callable[[str], None] | None = None,
        timeout: float | None = None,
        cwd: str | None = None,
        envs: dict[str, str] | None = None,
        env: dict[str, str] | None = None,
        user: str | None = None,
        request_timeout: float | None = None,
        **kwargs: Any,
    ) -> CommandResult | CommandHandle: ...

    def run(
        self,
        cmd: str,
        *,
        background: bool = False,
        stdin: bool = False,
        on_stdout: Callable[[str], None] | None = None,
        on_stderr: Callable[[str], None] | None = None,
        timeout: float | None = None,
        cwd: str | None = None,
        envs: dict[str, str] | None = None,
        env: dict[str, str] | None = None,
        user: str | None = None,
        request_timeout: float | None = None,
        **kwargs: Any,
    ) -> CommandResult | CommandHandle:
        """Run a shell command inside the sandbox through envd's process API.

        The SDK always uses envd's Connect RPC endpoint directly so it does
        not rely on optional external protobuf/runtime packages.

        Args:
            background: When ``True``, return a :class:`CommandHandle` as soon
                as the process starts instead of waiting for it to exit.
            stdin: Enable stdin on the started process so :meth:`send_stdin`
                and :meth:`close_stdin` can write to it.
            on_stdout: Optional callback invoked with decoded stdout chunks.
            on_stderr: Optional callback invoked with decoded stderr chunks.
            env: Alias for envs, matching the E2B SDK command API.
            user: Sandbox user for envd process auth. Defaults to ``"root"``
                to keep old envd versions from rejecting requests with
                ``"no user specified"``.
            request_timeout: Optional client-side HTTP request timeout in
                seconds.
        """
        process_envs = envs if envs is not None else (env or {})
        effective_user = user or DEFAULT_ENVD_USER
        if background:
            payload: dict[str, Any] = {
                "process": {
                    "cmd": "/bin/bash",
                    "args": ["-l", "-c", cmd],
                    "envs": process_envs,
                    "cwd": cwd or "",
                },
                "stdin": bool(stdin),
            }
            return self._open_stream(
                "Start",
                payload,
                user=effective_user,
                timeout=timeout,
                request_timeout=request_timeout,
                on_stdout=on_stdout,
                on_stderr=on_stderr,
            )
        return self._run_with_connect_api(
            cmd,
            timeout=timeout,
            cwd=cwd,
            envs=process_envs,
            user=effective_user,
            stdin=bool(stdin),
            on_stdout=on_stdout,
            on_stderr=on_stderr,
            request_timeout=request_timeout,
        )

    def list(self, request_timeout: float | None = None) -> list[ProcessInfo]:
        """List currently running processes managed by envd."""
        data = self._unary("List", {}, request_timeout=request_timeout) or {}
        raw_processes = data.get("processes") or []
        processes: list[ProcessInfo] = []
        for item in raw_processes:
            if not isinstance(item, dict) or "pid" not in item:
                continue
            cfg = item.get("config") or {}
            if not isinstance(cfg, dict):
                cfg = {}
            raw_args = cfg.get("args") or []
            raw_envs = cfg.get("envs") or {}
            processes.append(
                ProcessInfo(
                    pid=int(item["pid"]),
                    cmd=str(cfg.get("cmd") or ""),
                    args=[str(a) for a in raw_args] if isinstance(raw_args, list) else [],
                    envs=(
                        {str(k): str(v) for k, v in raw_envs.items()}
                        if isinstance(raw_envs, dict)
                        else {}
                    ),
                    cwd=str(cfg["cwd"]) if cfg.get("cwd") else None,
                    tag=str(item["tag"]) if item.get("tag") else None,
                )
            )
        return processes

    def connect(
        self,
        pid: int,
        *,
        timeout: float | None = None,
        on_stdout: Callable[[str], None] | None = None,
        on_stderr: Callable[[str], None] | None = None,
        request_timeout: float | None = None,
    ) -> CommandHandle:
        """Reattach to a running process managed by envd."""
        return self._open_stream(
            "Connect",
            {"process": {"pid": pid}},
            timeout=timeout,
            request_timeout=request_timeout,
            on_stdout=on_stdout,
            on_stderr=on_stderr,
        )

    def kill(self, pid: int, request_timeout: float | None = None) -> bool:
        """Send ``SIGKILL`` to a process.

        Returns ``True`` if the signal was delivered, or ``False`` if the
        process was not found (e.g. already exited).
        """
        result = self._unary(
            "SendSignal",
            {
                "process": {"pid": pid},
                "signal": _SIGNAL_SIGKILL,
            },
            request_timeout=request_timeout,
            allow_not_found=True,
        )
        return result is not None

    def send_stdin(
        self,
        pid: int,
        data: str | bytes,
        request_timeout: float | None = None,
    ) -> None:
        """Send stdin data to a running process identified by *pid*."""
        raw = data.encode("utf-8") if isinstance(data, str) else data
        self._unary(
            "SendInput",
            {
                "process": {"pid": pid},
                "input": {"stdin": base64.b64encode(raw).decode("ascii")},
            },
            request_timeout=request_timeout,
        )

    def close_stdin(self, pid: int, request_timeout: float | None = None) -> None:
        """Close stdin (send EOF) for a non-PTY process identified by *pid*."""
        self._unary(
            "CloseStdin",
            {"process": {"pid": pid}},
            request_timeout=request_timeout,
        )

    def _open_stream(
        self,
        method: str,
        payload: dict[str, Any],
        *,
        user: str | None = None,
        timeout: float | None = None,
        request_timeout: float | None = None,
        on_stdout: Callable[[str], None] | None = None,
        on_stderr: Callable[[str], None] | None = None,
    ) -> CommandHandle:
        client = self._client()
        effective_timeout = _normalize_timeout(timeout)
        effective_req_timeout = _normalize_timeout(request_timeout)
        headers = self._build_headers(
            streaming=True,
            user=user,
            timeout=effective_timeout,
        )
        body = _encode_connect_envelope(json.dumps(payload).encode("utf-8"))

        httpx_timeout: float | httpx.Timeout | httpx._client.UseClientDefault
        if effective_timeout is not None:
            httpx_timeout = effective_timeout
        elif effective_req_timeout is not None:
            httpx_timeout = httpx.Timeout(
                connect=effective_req_timeout,
                read=None,
                write=effective_req_timeout,
                pool=effective_req_timeout,
            )
        else:
            httpx_timeout = httpx.USE_CLIENT_DEFAULT

        resp_ctx = client.stream(
            "POST",
            self._url(method),
            content=body,
            headers=headers,
            timeout=httpx_timeout,
        )
        resp = resp_ctx.__enter__()
        try:
            if resp.status_code >= 400:
                detail = _stream_http_error_detail(resp)
                suffix = f": {detail}" if detail else ""
                raise CubeSandboxError(
                    f"{method} failed: HTTP {resp.status_code}{suffix}",
                    resp.status_code,
                )
            html_error = _html_response_error(resp)
            if html_error:
                raise CubeSandboxError(f"{method} failed: {html_error}")

            event_iter = _iter_connect_events(resp.iter_raw(), resp_ctx)
            pid: int | None = None
            for event in event_iter:
                start = (event or {}).get("start")
                if start and "pid" in start:
                    pid = int(start["pid"])
                    break
                if isinstance(event, dict) and set(event.keys()) <= {"keepalive"}:
                    continue
                raise CubeSandboxError(
                    f"{method}: expected start event, got {event!r}"
                )
            if pid is None:
                raise CubeSandboxError(f"{method}: stream closed before start event")
        except BaseException:
            try:
                resp_ctx.__exit__(None, None, None)
            except Exception:
                pass
            raise

        return CommandHandle(
            pid=pid,
            events=event_iter,
            handle_kill=lambda rt: self.kill(pid, request_timeout=rt),
            handle_send_stdin=lambda raw, rt: self.send_stdin(pid, raw, request_timeout=rt),
            handle_close_stdin=lambda rt: self.close_stdin(pid, request_timeout=rt),
            on_stdout=on_stdout,
            on_stderr=on_stderr,
        )

    def _run_with_connect_api(
        self,
        cmd: str,
        *,
        timeout: float | None,
        cwd: str | None,
        envs: dict[str, str],
        user: str | None,
        stdin: bool = False,
        on_stdout: Callable[[str], None] | None = None,
        on_stderr: Callable[[str], None] | None = None,
        request_timeout: float | None = None,
    ) -> CommandResult:
        client = self._client()

        payload: dict[str, Any] = {
            "process": {
                "cmd": "/bin/bash",
                "args": ["-l", "-c", cmd],
                "envs": envs,
                "cwd": cwd or "",
            },
            "stdin": stdin,
        }

        # The timeout has two readers that spell "no deadline" differently, so
        # it is normalised once here.
        #
        # envd reads Connect-Timeout-Ms as a hard wall-clock deadline, so a zero
        # or negative one has already passed and the request never gets an
        # answer -- it hangs until the HTTP client gives up on headers, and
        # reports a transport error that says nothing about the cause. The
        # header is therefore omitted rather than sent as zero.
        #
        # httpx reads the same number as a client-side deadline, where only None
        # means "no deadline": 0 makes every socket operation time out at once,
        # and -1 is rejected outright. Forwarding the raw value would trade the
        # hang for an immediate failure, which is not what either value asks
        # for.
        #
        # Both non-positive values arrive in ordinary use: 0 is how the e2b SDK
        # spells "no deadline", and NEVER_TIMEOUT is how this one does. _pty.py
        # and the Go SDK already guard this way.
        effective_timeout = _normalize_timeout(timeout)
        headers = self._build_headers(
            streaming=True,
            user=user,
            timeout=effective_timeout,
        )

        stream_timeout = request_timeout if request_timeout is not None else effective_timeout
        with client.stream(
            "POST",
            self._url("Start"),
            content=_encode_connect_envelope(json.dumps(payload).encode("utf-8")),
            headers=headers,
            timeout=stream_timeout,
        ) as resp:
            if resp.status_code >= 400:
                detail = _stream_http_error_detail(resp)
                suffix = f": {detail}" if detail else ""
                raise RuntimeError(f"command failed: HTTP {resp.status_code}{suffix}")
            html_error = _html_response_error(resp)
            if html_error:
                raise RuntimeError(f"command failed: {html_error}")
            return _parse_process_start_stream(
                resp.iter_raw(),
                on_stdout=on_stdout,
                on_stderr=on_stderr,
            )


def _normalize_timeout(timeout: float | None) -> float | None:
    return timeout if timeout is not None and timeout > 0 else None


def _extract_exit_code(end: dict[str, Any]) -> int | None:
    if "exitCode" in end:
        return int(end["exitCode"])
    if "exit_code" in end:
        return int(end["exit_code"])
    parsed = _exit_code_from_status(end.get("status"))
    if parsed is not None:
        return parsed
    if end.get("exited"):
        return 0
    return None


def _is_connect_not_found_body(status_code: int, raw: bytes) -> bool:
    if status_code == 404:
        return True
    if not raw:
        return False
    try:
        body = json.loads(raw.decode("utf-8"))
    except Exception:
        return False
    if isinstance(body, dict):
        code = body.get("code")
        if isinstance(code, str) and code.lower() == "not_found":
            return True
    return False


def _iter_connect_events(
    chunks: Iterable[bytes],
    resp_ctx: Any,
) -> Generator[dict[str, Any], None, None]:
    buffer = bytearray()
    try:
        for chunk in chunks:
            if not chunk:
                continue
            buffer.extend(chunk)
            while len(buffer) >= 5:
                header_error = _connect_header_error(buffer)
                if header_error:
                    raise CubeSandboxError(header_error)
                flags = buffer[0]
                size = struct.unpack(">I", buffer[1:5])[0]
                if size > MAX_CONNECT_ENVELOPE_SIZE:
                    raise CubeSandboxError(
                        f"Connect stream message too large: {size} bytes"
                    )
                if len(buffer) < 5 + size:
                    break

                raw = bytes(buffer[5 : 5 + size])
                del buffer[: 5 + size]

                if flags & CONNECT_COMPRESSED_FLAG:
                    raise CubeSandboxError("unsupported compressed Connect stream message")
                if flags & CONNECT_END_STREAM_FLAG:
                    _raise_connect_end_stream(raw)
                    return

                message = json.loads(raw.decode("utf-8"))
                event = message.get("event")
                if event is not None:
                    yield event

        if buffer:
            raise CubeSandboxError("Connect stream ended with a partial message")
    finally:
        try:
            resp_ctx.__exit__(None, None, None)
        except Exception:
            pass


def _parse_process_start_stream(
    chunks: Iterable[bytes],
    *,
    on_stdout: Callable[[str], None] | None = None,
    on_stderr: Callable[[str], None] | None = None,
) -> CommandResult:
    stdout_parts: list[str] = []
    stderr_parts: list[str] = []
    stdout_decoder = codecs.getincrementaldecoder("utf-8")("replace")
    stderr_decoder = codecs.getincrementaldecoder("utf-8")("replace")
    exit_code: int | None = None
    buffer = bytearray()

    for chunk in chunks:
        if not chunk:
            continue
        buffer.extend(chunk)
        while len(buffer) >= 5:
            header_error = _connect_header_error(buffer)
            if header_error:
                raise RuntimeError(header_error)
            flags = buffer[0]
            size = struct.unpack(">I", buffer[1:5])[0]
            if size > MAX_CONNECT_ENVELOPE_SIZE:
                raise RuntimeError(f"Connect stream message too large: {size} bytes")
            if len(buffer) < 5 + size:
                break

            raw = bytes(buffer[5 : 5 + size])
            del buffer[: 5 + size]

            if flags & CONNECT_COMPRESSED_FLAG:
                raise RuntimeError("unsupported compressed Connect stream message")
            if flags & CONNECT_END_STREAM_FLAG:
                _raise_connect_end_stream(raw)
                continue

            event = json.loads(raw.decode("utf-8")).get("event") or {}
            data = event.get("data") or {}
            if data.get("stdout"):
                text = stdout_decoder.decode(base64.b64decode(data["stdout"]), final=False)
                if text:
                    stdout_parts.append(text)
                    if on_stdout is not None:
                        on_stdout(text)
            if data.get("stderr"):
                text = stderr_decoder.decode(base64.b64decode(data["stderr"]), final=False)
                if text:
                    stderr_parts.append(text)
                    if on_stderr is not None:
                        on_stderr(text)
            end = event.get("end")
            if end is not None:
                if "exitCode" in end:
                    exit_code = int(end["exitCode"])
                elif "exit_code" in end:
                    exit_code = int(end["exit_code"])
                elif _exit_code_from_status(end.get("status")) is not None:
                    exit_code = _exit_code_from_status(end.get("status"))
                elif end.get("error"):
                    raise RuntimeError(f"process failed: {end['error']}")
                elif end.get("exited"):
                    exit_code = 0
                else:
                    raise RuntimeError("process EndEvent missing exit code")

    if buffer:
        raise RuntimeError("Connect stream ended with a partial message")
    if exit_code is None:
        raise RuntimeError("process stream ended without EndEvent")

    tail_out = stdout_decoder.decode(b"", final=True)
    if tail_out:
        stdout_parts.append(tail_out)
        if on_stdout is not None:
            on_stdout(tail_out)
    tail_err = stderr_decoder.decode(b"", final=True)
    if tail_err:
        stderr_parts.append(tail_err)
        if on_stderr is not None:
            on_stderr(tail_err)

    return CommandResult(
        stdout="".join(stdout_parts),
        stderr="".join(stderr_parts),
        exit_code=exit_code,
    )


def _encode_connect_envelope(data: bytes, flags: int = 0) -> bytes:
    return bytes([flags]) + struct.pack(">I", len(data)) + data


def _raise_connect_end_stream(raw: bytes) -> None:
    if not raw:
        return
    payload = json.loads(raw.decode("utf-8"))
    error = payload.get("error")
    if not error:
        return
    message = (error.get("message") or "Connect stream error").strip()
    code = error.get("code")
    if code:
        raise RuntimeError(f"{code}: {message}")
    raise RuntimeError(message)


def _http_error_detail(resp) -> str:
    # Only called on HTTP error responses. Reading the body here is safe because
    # successful command streams are parsed incrementally by iter_raw().
    return _error_detail_from_body(resp.read())


def _error_detail_from_body(raw: bytes) -> str:
    if not raw:
        return ""
    text = raw.decode("utf-8", "replace").strip()
    try:
        payload = json.loads(text)
    except Exception:
        return text
    if isinstance(payload, dict):
        message = payload.get("message")
        if isinstance(message, str) and message.strip():
            return message.strip()
        error = payload.get("error")
        if isinstance(error, dict):
            message = error.get("message")
            if isinstance(message, str) and message.strip():
                return message.strip()
    return text


def _exit_code_from_status(status: object) -> int | None:
    if not isinstance(status, str):
        return None
    match = re.search(r"(?:exit status|exited with code)\s+(-?\d+)", status)
    if match:
        return int(match.group(1))
    signal_match = re.search(r"(?:signal|terminated by signal)\s+(\d+)", status)
    if signal_match:
        return 128 + int(signal_match.group(1))
    if status == "exited":
        return 0
    return None


def _basic_auth_user(user: str) -> str:
    token = base64.b64encode(f"{user}:".encode("utf-8")).decode("utf-8")
    return f"Basic {token}"


def _user_headers(user: str | None) -> dict[str, str]:
    return {"Authorization": _basic_auth_user(user)} if user else {}
