import json
import ssl
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

import aiohttp
import trustme
from aiohttp import web
from cryptography.hazmat.primitives.keywrap import aes_key_unwrap, aes_key_wrap

from broker.kms import Envelope
from broker.proxy import application
from broker.session import Session
from broker.vault import LIMITS, Vault


class FixtureKey:
    def wrap(self, value):
        return aes_key_wrap(bytes(32), value)

    def unwrap(self, value):
        return aes_key_unwrap(bytes(32), value)


class ProxyTests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        tmp = Path(self.enterContext(tempfile.TemporaryDirectory(dir="/tmp")))
        self.vault = Vault(tmp / "db", Envelope(FixtureKey()))
        self.create("one", "first-test")
        self.create("two", "second-test", {"body": True})
        self.session = Session("ws", {"A": "one", "B": "two"})
        self.session.bind(self.vault, "vm", 120)
        self.a, self.b = self.session.envs.values()
        self.seen = []
        ca = trustme.CA()
        server = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ca.issue_cert("api.test", "public.test", "github.com").configure_cert(server)
        client = ssl.create_default_context()
        ca.configure_trust(client)

        async def capture(req):
            self.seen.append((req.headers, await req.read()))
            if req.host == "github.com":
                raise web.HTTPFound("/other.git/")
            return web.Response(body=b"ok")

        app = web.Application()
        app.router.add_route("*", "/{tail:.*}", capture)
        receiver = web.AppRunner(app)
        await receiver.setup()
        self.addAsyncCleanup(receiver.cleanup)
        await web.TCPSite(receiver, "127.0.0.1", 0, ssl_context=server).start()
        broker = web.AppRunner(
            application(self.vault, tls=client, upstream_port=receiver.addresses[0][1])
        )
        await broker.setup()
        self.addAsyncCleanup(broker.cleanup)
        await web.UnixSite(broker, str(tmp / "s")).start()
        self.client = await self.enterAsyncContext(
            aiohttp.ClientSession(connector=aiohttp.UnixConnector(path=str(tmp / "s")))
        )

    def create(self, name, value, locations=None):
        self.vault.put(
            "ws",
            name,
            {
                "kind": "environment_variable",
                "allowed_hosts": ["api.test"],
                "value": value,
                "injection_location": locations or {"header": True},
            },
        )

    async def send(self, host="api.test", sandbox="vm", path="/", **kwargs):
        headers = {
            "X-Cube-Sandbox": sandbox,
            "X-Cube-Generation": self.session.generation,
            "X-Cube-Destination": "127.0.0.1",
            **kwargs.pop("headers", {}),
        }
        async with self.client.request(
            "POST" if "data" in kwargs else "GET",
            "http://" + host + path,
            headers=headers,
            allow_redirects=False,
            **kwargs,
        ) as result:
            await result.read()
            return result.status

    async def test_receiver(self):
        self.assertEqual(await self.send(), 200)
        self.assertNotIn("Authorization", self.seen[-1][0])
        data = json.dumps(["x" * 16370 + self.a, self.b]).encode()
        headers = {
            "Authorization": "Bearer " + self.a,
            "X-Test": self.b,
            "Content-Type": "application/json",
        }
        self.assertEqual(await self.send(headers=headers, data=data), 200)
        h, sent = self.seen[-1]
        self.assertEqual(h["Authorization"], "Bearer first-test")
        self.assertEqual(h["X-Test"], self.b)
        self.assertNotIn("X-Cube-Sandbox", h)
        self.assertEqual(json.loads(sent), ["x" * 16370 + self.a, "second-test"])
        self.assertEqual(int(h["Content-Length"]), len(sent))
        self.assertEqual(await self.send("public.test", headers=headers, data=data), 200)
        h, sent = self.seen[-1]
        self.assertEqual((h["Authorization"], sent), ("Bearer " + self.a, data))
        self.assertEqual(await self.send("wrong.test", headers=headers), 502)
        self.assertEqual(len(self.seen), 3)

    async def test_rotation_and_archive(self):
        h = {"X-Api-Key": self.a}
        self.create("one", "rotated-test")
        self.assertEqual(await self.send(headers=h), 200)
        self.assertEqual(self.seen[-1][0]["X-Api-Key"], "rotated-test")
        self.assertEqual(await self.send(sandbox="clone", headers=h), 403)
        self.vault.put("ws", "one", None)
        self.assertEqual(await self.send(headers=h), 403)
        self.assertEqual(len(self.seen), 1)
        self.assertNotIn("rotated-test", Path(self.vault.path).read_bytes().decode(errors="ignore"))
        self.assertEqual(self.vault.events("other"), [])
        self.assertNotIn("rotated-test", str(self.vault.events("ws")))

    async def test_git_redirect_and_accounting(self):
        self.vault.put(
            "ws",
            "repo",
            {
                "kind": "github_repository",
                "repo": "example/project",
                "allowed_hosts": ["github.com"],
                "value": "synthetic",
            },
        )
        self.session = Session("ws", github_repository="repo")
        self.session.bind(self.vault, "gitvm", 60)
        path = "/example/project.git/info/refs?service=git-"
        self.assertEqual(await self.send("github.com", "gitvm", path + "receive-pack"), 403)
        self.assertEqual(await self.send("github.com", "gitvm", path + "upload-pack"), 403)
        self.assertEqual(len(self.seen), 1)
        self.assertTrue(self.seen[0][0]["Authorization"].startswith("Basic "))
        for direction, limit in LIMITS.items():
            self.vault.charge("gitvm", self.session.generation, direction, limit)
            with self.assertRaises(PermissionError):
                self.vault.charge("gitvm", self.session.generation, direction, 1)

    async def test_snapshot_fences_generation(self):
        vm = SimpleNamespace(sandbox_id="vm", create_snapshot=Mock())
        self.session.snapshot(self.vault, vm)
        self.assertEqual(await self.send(), 403)
        self.session = Session("ws", {"A": "one"}, allow_package_managers=True)
        self.session.bind(self.vault, "vm", 120)
        self.assertNotEqual(self.a, self.session.envs["A"])
        self.assertEqual(await self.send(headers={"X-Test": self.a}), 200)
        self.assertEqual(self.seen[-1][0]["X-Test"], self.a)
        rules = self.session.network(["*"], denied=["blocked.test"])["rules"]
        self.assertFalse(rules[0]["action"]["allow"])
        self.assertIn("pypi.org", [r["match"]["host"] for r in rules])
        self.vault.archive("ws")
        self.assertEqual(await self.send(), 403)

    async def test_failed_request_does_not_undo_refresh(self):
        self.vault.put(
            "ws",
            "one",
            {
                "kind": "mcp_oauth",
                "allowed_hosts": ["api.test"],
                "oauth": {"refresh_token": "fixture"},
                "value": "",
            },
        )
        with patch("broker.identity._renew", return_value=("renewed", 3600)) as renew:
            with (
                self.assertRaises(ValueError),
                self.vault.request("vm", self.session.generation, "api.test") as resolve,
            ):
                self.assertEqual(resolve(self.a, "header"), "renewed")
                raise ValueError("later field rejected")
            self.assertEqual(await self.send(headers={"X-Test": self.a}), 200)
            self.assertEqual(self.seen[0][0]["X-Test"], "renewed")
            renew.assert_called_once()

    async def test_git_fetch_encoding_and_expiry(self):
        record = {
            "kind": "github_repository",
            "repo": "example/project",
            "allowed_hosts": ["github.com"],
            "value": "fixture",
        }
        self.vault.put("ws", "repo", record)
        self.session = Session("ws", github_repository="repo")
        self.session.bind(self.vault, "gitvm", 60)
        import gzip

        data = gzip.compress(b"0000")
        headers = {
            "Content-Type": "application/x-git-upload-pack-request",
            "Content-Encoding": "gzip",
        }
        for expired in (False, True):
            if expired:
                self.vault.put("ws", "repo", {**record, "expires_at": 1})
            self.assertEqual(
                await self.send(
                    "github.com",
                    "gitvm",
                    "/example/project.git/git-upload-pack",
                    headers=headers,
                    data=data,
                ),
                403,
            )
            # The fixture upstream always redirects. Expiry must prevent a second upstream request.
            self.assertEqual(len(self.seen), 1)
