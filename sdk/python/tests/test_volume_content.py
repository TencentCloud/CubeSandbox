# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

from __future__ import annotations

import json
import threading
from email.utils import formatdate
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, quote, urlencode, urlsplit
from xml.sax.saxutils import escape

import pytest

from cubesandbox import (
    AuthenticationException,
    Volume,
    VolumeException,
    VolumeFileType,
    VolumeNotFoundError,
    VolumePathNotFoundException,
)
from cubesandbox._config import Config

PREFIX = "volumes/vol/"
MODIFIED = 1_700_000_000
DEFAULTED = frozenset({"mode", "uid", "gid", "atime", "ctime"})


class _Fake(BaseHTTPRequestHandler):
    """CubeAPI's content-url endpoint and a path-style object store in one server."""

    objects: dict = {}
    signed: list = []
    sign_status = 200
    store_status = 200
    empty_pages = False

    def log_message(self, *args):
        pass

    def _send(self, status, body=b"", headers=None):
        self.send_response(status)
        for k, v in (headers or {}).items():
            self.send_header(k, v)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.signed.append(req)
        if self.sign_status != 200:
            return self._send(self.sign_status, json.dumps({"code": self.sign_status, "message": "nope"}).encode())
        rel = req["path"].strip("/")
        key = PREFIX + rel
        base = f"http://{self.headers['Host']}/bucket"

        def listing(prefix, max_keys):
            q = {"list-type": "2", "prefix": prefix, "max-keys": max_keys}
            if not req.get("recursive"):
                q["delimiter"] = "/"
            if req.get("continuation"):
                q["continuation-token"] = req["continuation"]
            return f"{base}?{urlencode(q)}&X-Amz-Signature=sig"

        obj = lambda k: f"{base}/{quote(k)}?X-Amz-Signature=sig"
        resp = {"expiresAt": MODIFIED * 2}
        if req["op"] == "read":
            resp["urls"] = {"file": obj(key)}
        elif req["op"] == "stat":
            resp["urls"] = {"dir": obj(PREFIX)} if not rel else {"file": obj(key), "dir": obj(key + "/"), "list": listing(key + "/", "1")}
        else:
            resp["prefix"] = key + "/" if rel else PREFIX
            resp["urls"] = {"list": listing(resp["prefix"], "2")}
        self._send(200, json.dumps(resp).encode())

    def do_HEAD(self):
        self.do_GET()

    def do_GET(self):
        url = urlsplit(self.path)
        if self.store_status != 200:
            return self._send(self.store_status, b"<Error><Message>Request has expired</Message></Error>")
        if url.path == "/volumes":
            return self._send(200, json.dumps([{"volumeID": "vol", "name": "vol"}]).encode())
        if url.path.endswith("/truncated.bin"):
            self.send_response(200)
            self.send_header("Content-Length", "1000")
            self.end_headers()
            self.wfile.write(b"x" * 10)
            return
        if url.path != "/bucket":
            key = url.path[len("/bucket/"):]
            if key not in self.objects:
                return self._send(404, b"<Error><Message>The specified key does not exist.</Message></Error>")
            data, meta = self.objects[key]
            headers = {"Last-Modified": formatdate(MODIFIED, usegmt=True), **{f"x-amz-meta-{k}": v for k, v in meta.items()}}
            return self._send(200, data, headers)
        q = {k: v[0] for k, v in parse_qs(url.query).items()}
        prefix, delimiter = q["prefix"], q.get("delimiter")
        items, seen = [], set()
        for key in sorted(self.objects):
            if not key.startswith(prefix):
                continue
            rest = key[len(prefix):]
            if delimiter and "/" in rest:
                common = prefix + rest[: rest.index("/") + 1]
                if common not in seen:
                    seen.add(common)
                    items.append(("p", common))
                continue
            items.append(("k", key))
        start = int(q.get("continuation-token", 0))
        if self.empty_pages:
            token = 1 if self.empty_pages == "repeat" else start + 1
            return self._send(200, f"<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>{token}</NextContinuationToken></ListBucketResult>".encode())
        page = items[start:start + int(q["max-keys"])]
        more = start + len(page) < len(items)
        xml = ["<ListBucketResult xmlns='http://s3.amazonaws.com/doc/2006-03-01/'>", f"<IsTruncated>{str(more).lower()}</IsTruncated>"]
        if more:
            xml.append(f"<NextContinuationToken>{start + len(page)}</NextContinuationToken>")
        for kind, value in page:
            if kind == "p":
                xml.append(f"<CommonPrefixes><Prefix>{escape(value)}</Prefix></CommonPrefixes>")
            else:
                xml.append(f"<Contents><Key>{escape(value)}</Key><Size>{len(self.objects[value][0])}</Size>"
                           "<LastModified>2023-11-14T22:13:20.000Z</LastModified></Contents>")
        self._send(200, "".join(xml + ["</ListBucketResult>"]).encode())


@pytest.fixture
def vol():
    _Fake.objects = {
        PREFIX: (b"", {"mode": str(0o40755), "uid": "0", "gid": "0", "mtime": str(MODIFIED)}),
        PREFIX + "note.txt": ("héllo".encode(), {"mode": str(0o100644), "uid": "1000", "gid": "1000", "mtime": "1600000000", "atime": "1600000001", "ctime": "1600000002"}),
        PREFIX + "plain.bin": (b"\x00\x01", {}),
        PREFIX + "dir/": (b"", {}),
        PREFIX + "dir/a.txt": (b"a", {}),
        PREFIX + "dir/sub/b.txt": (b"bb", {}),
        PREFIX + "implicit/c.txt": (b"c", {}),
    }
    _Fake.signed, _Fake.sign_status, _Fake.store_status, _Fake.empty_pages = [], 200, 200, False
    server = ThreadingHTTPServer(("127.0.0.1", 0), _Fake)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    yield Volume("vol", "vol", config=Config(api_url=f"http://127.0.0.1:{server.server_address[1]}"))
    server.shutdown()


def test_read_file_formats(vol):
    assert vol.read_file("/note.txt") == "héllo"
    assert vol.read_file("/plain.bin", "bytes") == b"\x00\x01"
    stream = vol.read_file("/dir/sub/b.txt", "stream")
    assert _Fake.signed[-1]["path"] == "/plain.bin"
    assert b"".join(stream) == b"bb"
    assert _Fake.signed[-1] == {"op": "read", "path": "/dir/sub/b.txt"}
    with pytest.raises(VolumePathNotFoundException):
        vol.read_file("/missing.txt")


def test_stream_cut_mid_transfer_hides_the_signed_url(vol):
    with pytest.raises(VolumeException) as e:
        b"".join(vol.read_file("/truncated.bin", "stream"))
    assert "127.0.0.1" in str(e.value) and "Signature" not in str(e.value)


def test_class_methods_manage_volumes_and_instance_methods_read_content(vol):
    assert [v.volume_id for v in Volume.list(config=vol._config)] == ["vol"]
    assert [e.path for e in vol.list("/")][:1] == ["/dir"]
    with pytest.raises(TypeError):
        vol.list()


def test_get_info_uses_s3fs_metadata_and_names_defaults(vol):
    note = vol.get_info("/note.txt")
    assert (note.type, note.size, note.mode, note.uid, note.defaulted) == (VolumeFileType.FILE, 6, 0o644, 1000, frozenset())
    assert note.mtime.timestamp() == 1600000000 and note.ctime.timestamp() == 1600000002

    plain = vol.get_info("/plain.bin")
    assert (plain.mode, plain.uid, plain.defaulted) == (0o640, 0, DEFAULTED)
    assert plain.mtime.timestamp() == MODIFIED == plain.atime.timestamp()

    root = vol.get_info("/")
    assert (root.name, root.path, root.type, root.mode, root.defaulted) == ("/", "/", VolumeFileType.DIRECTORY, 0o755, frozenset({"atime", "ctime"}))
    assert vol.get_info("/dir").type == VolumeFileType.DIRECTORY
    implicit = vol.get_info("/implicit")
    assert (implicit.type, implicit.mode, implicit.defaulted) == (VolumeFileType.DIRECTORY, 0o750, DEFAULTED | {"mtime"})
    assert vol.exists("/dir/a.txt") and not vol.exists("/nope")


def test_list_pages_and_depth(vol):
    top = vol.list("/")
    assert [(e.path, e.type) for e in top] == [
        ("/dir", VolumeFileType.DIRECTORY),
        ("/implicit", VolumeFileType.DIRECTORY),
        ("/note.txt", VolumeFileType.FILE),
        ("/plain.bin", VolumeFileType.FILE),
    ]
    assert top[2].defaulted == DEFAULTED and top[2].size == 6
    assert sum(1 for r in _Fake.signed if r["op"] == "list") == 3

    deep = vol.list("/dir", depth=2)
    assert [e.path for e in deep] == ["/dir/a.txt", "/dir/sub", "/dir/sub/b.txt"]
    assert _Fake.signed[-1]["recursive"] is True

    assert vol.list("/implicit")[0].path == "/implicit/c.txt"
    with pytest.raises(VolumeException, match="not a directory"):
        vol.list("/note.txt")
    with pytest.raises(VolumePathNotFoundException):
        vol.list("/nope")
    with pytest.raises(VolumeException, match="depth"):
        vol.list("/", depth=4)


def test_list_stops_on_empty_truncated_pages(vol):
    _Fake.empty_pages = True
    with pytest.raises(VolumeException, match="listing pages"):
        vol.list("/")
    assert sum(1 for r in _Fake.signed if r["op"] == "list") == 20

    _Fake.empty_pages, _Fake.signed = "repeat", []
    with pytest.raises(VolumeException, match="repeated"):
        vol.list("/")
    assert len(_Fake.signed) == 2


def test_errors(vol):
    _Fake.sign_status = 404
    with pytest.raises(VolumeNotFoundError):
        vol.read_file("/note.txt")
    with pytest.raises(VolumePathNotFoundException):
        vol.get_info("/note.txt")
    _Fake.sign_status = 501
    with pytest.raises(VolumeException) as e:
        vol.read_file("/note.txt")
    assert e.value.status_code == 501

    _Fake.sign_status, _Fake.store_status = 200, 403
    with pytest.raises(AuthenticationException, match="Request has expired"):
        vol.read_file("/note.txt")

    _Fake.store_status = 200
    original = _Fake.do_POST

    def unreachable_store(self):
        self.headers.replace_header("Host", "127.0.0.1:1")
        original(self)

    _Fake.do_POST = unreachable_store
    try:
        with pytest.raises(VolumeException) as e:
            vol.read_file("/note.txt")
    finally:
        _Fake.do_POST = original
    assert "127.0.0.1:1" in str(e.value) and "Signature" not in str(e.value)

    for call in (lambda: vol.write_file("/a", b""), lambda: vol.make_dir("/d"), lambda: vol.remove("/a")):
        with pytest.raises(NotImplementedError):
            call()
