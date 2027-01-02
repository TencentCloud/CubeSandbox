# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

from __future__ import annotations

import json
import struct
from typing import TYPE_CHECKING, Any, Iterator, Literal, overload
from weakref import finalize

import httpx

from ._commands import (
    CONNECT_COMPRESSED_FLAG,
    DEFAULT_ENVD_USER,
    ENVD_PORT,
    MAX_CONNECT_ENVELOPE_SIZE,
    _MAX_ERROR_BODY_BYTES,
    _connect_header_error,
    _decode_prefix,
    _html_response_error,
    _read_error_body,
    _stream_http_error_detail,
    _user_headers,
)
from ._exceptions import FilesystemNotFoundError, PartialWriteError, SandboxNotFoundError

if TYPE_CHECKING:
    from .sandbox import Sandbox

CONNECT_PROTOCOL_VERSION = "1"
CONNECT_CONTENT_TYPE = "application/connect+json"


class FileStream(Iterator[bytes]):
    """Download a file one chunk at a time. Use ``with`` to close on early exit."""

    def __init__(self, response: httpx.Response) -> None:
        self._chunks = response.iter_bytes()
        self._close = finalize(self, response.close)
        if (
            response.headers.get("content-length") == "0"
            and "transfer-encoding" not in response.headers
        ):
            # Consume the HTTP/1.1 end-of-message event so the connection can be reused.
            try:
                response.read()
            finally:
                self.close()

    def __enter__(self) -> FileStream:
        return self

    def __exit__(self, *exc: Any) -> None:
        self.close()

    def __next__(self) -> bytes:
        try:
            return next(self._chunks)
        except BaseException:  # Includes StopIteration and interrupted downloads.
            self.close()
            raise

    def close(self) -> None:
        """Release the response without downloading any remaining chunks."""
        self._chunks = iter(())
        self._close()


def _file_stream_error_text(resp: httpx.Response) -> str:
    """Bound the error body without adding Connect-specific hints to GET /files."""
    try:
        body = _read_error_body(resp)
    finally:
        resp.close()
    if body is None:
        return ""
    raw, _ = body
    if len(raw) > _MAX_ERROR_BODY_BYTES:
        return _decode_prefix(raw[:_MAX_ERROR_BODY_BYTES]).strip() + " [truncated]"
    return raw.decode("utf-8", "replace")


class Filesystem:
    def __init__(self, sandbox: "Sandbox") -> None:
        self._sandbox = sandbox

    def _ensure_client(self):
        if self._sandbox._client is None:
            self._sandbox._client = self._sandbox._build_data_client()

    def _base_headers(self) -> dict[str, str]:
        headers: dict[str, str] = {}
        access_token = self._sandbox._data.get("envdAccessToken")
        if access_token:
            headers["X-Access-Token"] = access_token
        return headers

    def _filesystem_rpc(
        self,
        method: str,
        payload: dict[str, Any],
        *,
        user: str | None = None,
    ) -> dict[str, Any]:
        self._ensure_client()
        headers = self._base_headers()
        headers["Content-Type"] = "application/json"
        headers["Connect-Protocol-Version"] = CONNECT_PROTOCOL_VERSION

        req_payload = dict(payload)
        headers.update(_user_headers(user))

        resp = self._sandbox._client.post(
            f"http://{self._sandbox.get_host(ENVD_PORT)}/filesystem.Filesystem/{method}",
            json=req_payload,
            headers=headers,
        )
        if resp.status_code >= 400:
            message = resp.text or f"HTTP {resp.status_code}"
            try:
                body = resp.json()
            except (ValueError, json.JSONDecodeError):
                body = {}
            code = body.get("code", "")
            message = body.get("message") or body.get("detail") or message
            if code:
                message = f"{code}: {message}"
            if code == "not_found":
                raise FilesystemNotFoundError(f"Filesystem {method} failed: {message}", status_code=resp.status_code)
            if resp.status_code == 502 and "was not found" in message:
                raise SandboxNotFoundError(f"Filesystem {method} failed: {message}", status_code=resp.status_code)
            raise IOError(f"Filesystem {method} failed: {message}")
        if not resp.text:
            return {}
        return resp.json()

    @overload
    def read(
        self,
        path: str,
        *,
        format: Literal["text"] = "text",
        user: str | None = None,
    ) -> str: ...

    @overload
    def read(
        self,
        path: str,
        *,
        format: Literal["bytes"],
        user: str | None = None,
    ) -> bytearray: ...

    @overload
    def read(
        self,
        path: str,
        *,
        format: Literal["stream"],
        user: str | None = None,
    ) -> FileStream: ...

    def read(
        self,
        path: str,
        *,
        format: Literal["text", "bytes", "stream"] = "text",
        user: str | None = None,
    ) -> str | bytearray | FileStream:
        """Read a file through envd's HTTP file API.

        Matches the e2b Python SDK surface: ``format`` is ``text`` (default),
        ``bytes`` (``bytearray``), or ``stream`` (``FileStream``). Use
        ``bytes`` or ``stream`` for binary files to avoid UTF-8 decoding.

        Stream reads check the HTTP status immediately and download the body
        during iteration. Use ``with`` or call ``close()`` if you stop before EOF.
        """
        self._ensure_client()
        effective_user = user or DEFAULT_ENVD_USER

        headers = self._base_headers()

        client = self._sandbox._client
        request = client.build_request(
            "GET",
            f"http://{self._sandbox.get_host(ENVD_PORT)}/files",
            params={"path": path, "username": effective_user},
            headers=headers,
        )
        resp = client.send(request, stream=format == "stream")
        if resp.status_code != 200:
            message = _file_stream_error_text(resp) if format == "stream" else resp.text
            try:
                body = json.loads(message) if format == "stream" else resp.json()
            except ValueError:
                body = {}
            if isinstance(body, dict):
                message = body.get("message") or body.get("detail") or message
            message = message or f"HTTP {resp.status_code}"
            raise OSError(f"Failed to read {path}: {message}")

        if format == "stream":
            return FileStream(resp)

        # Mirror e2b: an explicit zero-length response short-circuits.
        if resp.headers.get("content-length") == "0":
            return bytearray() if format == "bytes" else ""

        if format == "bytes":
            return bytearray(resp.content)
        return resp.text

    def write(self, path: str, data: str | bytes, *, user: str | None = None) -> None:
        """Write a file through envd's HTTP file API."""
        self._ensure_client()
        effective_user = user or DEFAULT_ENVD_USER

        headers = {"Content-Type": "application/octet-stream"}
        headers.update(self._base_headers())

        body = data.encode("utf-8") if isinstance(data, str) else data
        params = {"path": path, "username": effective_user}
        resp = self._sandbox._client.post(
            f"http://{self._sandbox.get_host(ENVD_PORT)}/files",
            params=params,
            headers=headers,
            content=body,
        )
        if resp.status_code >= 400:
            multipart_headers = self._base_headers()
            resp = self._sandbox._client.post(
                f"http://{self._sandbox.get_host(ENVD_PORT)}/files",
                params=params,
                headers=multipart_headers,
                files={"file": (path, body)},
            )
        if resp.status_code >= 400:
            message = resp.text or f"HTTP {resp.status_code}"
            try:
                payload = resp.json()
            except (ValueError, json.JSONDecodeError):
                payload = {}
            message = payload.get("message") or payload.get("detail") or message
            raise IOError(f"Failed to write {path}: {message}")

    def write_files(
        self,
        files: list[tuple[str, str | bytes]],
        *,
        user: str | None = None,
    ) -> int:
        """Write multiple files. Returns the number of files written.

        On an I/O or transport error, stop and raise ``PartialWriteError``.
        Its ``written`` count includes only confirmed writes. If the response
        was lost, the server may have saved the current file.
        """
        for i, (path, data) in enumerate(files):
            try:
                self.write(path, data, user=user)
            except (OSError, httpx.TransportError) as e:
                raise PartialWriteError(
                    f"write_files failed at {path} ({i+1}/{len(files)}): {e}",
                    written=i,
                ) from e
        return len(files)

    def list(self, path: str, *, user: str | None = None) -> list[dict[str, Any]]:
        """List entries in a directory."""
        result = self._filesystem_rpc("ListDir", {"path": path}, user=user)
        return result.get("entries", [])

    def stat(self, path: str, *, user: str | None = None) -> dict[str, Any]:
        """Return metadata for a file or directory."""
        result = self._filesystem_rpc("Stat", {"path": path}, user=user)
        return result.get("entry", {})

    def exists(self, path: str, *, user: str | None = None) -> bool:
        """Return True if the path exists inside the sandbox."""
        try:
            self.stat(path, user=user)
            return True
        except FilesystemNotFoundError:
            return False

    def remove(self, path: str, *, user: str | None = None) -> None:
        """Delete a file or directory inside the sandbox."""
        self._filesystem_rpc("Remove", {"path": path}, user=user)

    def rename(self, old_path: str, new_path: str, *, user: str | None = None) -> dict[str, Any]:
        """Move or rename a file or directory."""
        result = self._filesystem_rpc("Move", {"source": old_path, "destination": new_path}, user=user)
        return result.get("entry", {})

    def make_dir(self, path: str, *, user: str | None = None) -> dict[str, Any]:
        """Create a directory inside the sandbox."""
        result = self._filesystem_rpc("MakeDir", {"path": path}, user=user)
        return result.get("entry", {})

    def watch_dir(self, path: str) -> Watcher:
        """Watch a directory for filesystem changes.

        Returns a Watcher that yields WatchEvent dicts. Use as a context
        manager or call close() when done::

            with sb.files.watch_dir("/tmp") as w:
                for event in w:
                    print(event["name"], event["type"])
        """
        self._ensure_client()
        payload = json.dumps({"path": path}).encode()
        envelope = struct.pack(">bI", 0, len(payload)) + payload

        headers = self._base_headers()
        headers["Content-Type"] = CONNECT_CONTENT_TYPE
        headers["Connect-Protocol-Version"] = CONNECT_PROTOCOL_VERSION

        resp = self._sandbox._client.send(
            self._sandbox._client.build_request(
                "POST",
                f"http://{self._sandbox.get_host(ENVD_PORT)}/filesystem.Filesystem/WatchDir",
                content=envelope,
                headers=headers,
            ),
            stream=True,
        )
        if resp.status_code >= 400:
            try:
                detail = _stream_http_error_detail(resp)
            finally:
                resp.close()
            suffix = f": {detail}" if detail else ""
            raise IOError(f"WatchDir failed: HTTP {resp.status_code}{suffix}")
        html_error = _html_response_error(resp)
        if html_error:
            resp.close()
            raise IOError(f"WatchDir failed: {html_error}")
        return Watcher(resp)


class WatchEvent(dict):
    """A filesystem change event with ``name`` and ``type`` keys."""

    @property
    def name(self) -> str:
        return self.get("name", "")

    @property
    def type(self) -> str:
        return self.get("type", "")


class Watcher:
    """Iterates over WatchEvent items from a streaming WatchDir response."""

    def __init__(self, response: httpx.Response) -> None:
        self._response = response
        self._iter = response.stream.__iter__()
        self._closed = False
        self._buf = b""
        self._eof = False

    def __enter__(self) -> Watcher:
        return self

    def __exit__(self, *exc: Any) -> None:
        self.close()

    def close(self) -> None:
        if not self._closed:
            self._closed = True
            self._response.close()

    def __iter__(self) -> Iterator[WatchEvent]:
        return self

    def __next__(self) -> WatchEvent:
        while True:
            event = self._read_frame()
            if event is None:
                raise StopIteration
            if event is not _SKIP:
                return event

    def _fill(self, need: int) -> bool:
        while len(self._buf) < need and not self._eof:
            try:
                chunk = next(self._iter)
            except StopIteration:
                self._eof = True
                return len(self._buf) >= need
            if chunk:
                self._buf += chunk
        return len(self._buf) >= need

    def _read_frame(self) -> WatchEvent | None | object:
        try:
            if not self._fill(5):
                if self._buf:
                    raise IOError("Connect stream ended with a partial message")
                return None

            header_error = _connect_header_error(self._buf)
            if header_error:
                raise IOError(header_error)
            flags = self._buf[0]
            size = struct.unpack(">I", self._buf[1:5])[0]

            if size > MAX_CONNECT_ENVELOPE_SIZE:
                raise IOError(f"frame too large: {size} bytes")
            if flags & CONNECT_COMPRESSED_FLAG:
                raise IOError("unsupported compressed Connect stream message")

            if not self._fill(5 + size):
                raise IOError("Connect stream ended with a partial message")

            payload = self._buf[5 : 5 + size]
            self._buf = self._buf[5 + size :]

            if flags & 0x02:
                data = json.loads(payload) if payload else {}
                err = data.get("error")
                if err:
                    msg = err.get("message", "watch stream error")
                    raise IOError(msg)
                return None

            data = json.loads(payload)
            if not isinstance(data, dict):
                raise IOError("invalid WatchDir frame")
            if "filesystem" in data:
                return WatchEvent(data["filesystem"])
            return _SKIP
        except IOError:
            raise
        except (ValueError, TypeError, AttributeError) as exc:
            raise IOError(f"invalid WatchDir frame: {exc}") from exc


_SKIP = object()
