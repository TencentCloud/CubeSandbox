"""Synthetic Smart HTTP wire fixtures."""

import hashlib
import struct
import unittest
import zlib
from io import BytesIO

from broker.git_http import authorize

REPO = "example/project"
ROOT = f"/{REPO}.git/"
PUSH = ROOT + "git-receive-pack"
TYPE = "application/x-git-receive-pack-request"
RULES = ["refs/heads/team/*", "refs/heads/main"]
DISCOVERY = ROOT + "info/refs?service=git-receive-pack"
CAPS = b"\0 report-status-v2 side-band-64k quiet object-format=sha1 agent=git/2.44.0"
FLUSH = b"0000"


def packet(data):
    return f"{len(data) + 4:04x}".encode("ascii") + data


def fixture():
    tree = hashlib.sha1(b"tree 0\0").hexdigest().encode()
    who = b"Synthetic <test@example.invalid> 1700000000 +0000\n"
    commit = b"tree " + tree + b"\nauthor " + who + b"committer " + who + b"\nfixture\n"
    oid = hashlib.sha1(b"commit %d\0" % len(commit) + commit).hexdigest().encode()
    pack = struct.pack(">4sII", b"PACK", 2, 2)
    pack += bytes([0x90 | (len(commit) & 15), len(commit) >> 4]) + zlib.compress(commit)
    pack += b"\x20" + zlib.compress(b"")
    return oid, pack + hashlib.sha1(pack).digest()


OID, PACK = fixture()
BASE = b"0" * 40 + b" " + OID + b" "
CREATE = BASE + b"refs/heads/team/dev"
FIRST = packet(CREATE + CAPS)
VALID = FIRST + FLUSH + PACK


class GitHttpTests(unittest.TestCase):
    def check(self, expected, data=b"", method="POST", target=PUSH, mime=TYPE, rules=RULES):
        body = BytesIO(data)
        args = REPO, rules, method, target, mime, body
        with self.subTest(target=target, method=method, data=data[:200]):
            try:
                if expected is None:
                    with self.assertRaises(ValueError):
                        authorize(*args)
                else:
                    self.assertEqual(authorize(*args), expected)
            finally:
                self.assertEqual(body.tell(), 0)

    def test_routes(self):
        upload = "git-upload-pack"
        self.check("fetch", b"", "GET", ROOT + "info/refs?service=" + upload, "", [])
        self.check(
            "fetch",
            b"0014command=ls-refs\n00010009peel\n0000",
            "POST",
            ROOT + upload,
            "application/x-git-upload-pack-request",
            [],
        )
        self.check("push", b"", "GET", DISCOVERY, "")
        self.check(None, VALID, rules=[])
        self.check(None, b"", "GET", DISCOVERY, "", [])
        self.check(None, VALID, "PUT")
        self.check(None, VALID, mime=TYPE + "; charset=utf-8")
        self.check(None, VALID, target=ROOT + upload)
        for path in (
            PUSH + "?",
            PUSH + "/",
            PUSH.replace("project", "%70roject"),
            PUSH.replace("project", "other"),
            "/" + PUSH,
            ROOT + "../git-receive-pack",
        ):
            self.check(None, VALID, target=path)
        for suffix in ("&service=git-upload-pack", "#x", "&", "%00", "?x"):
            self.check(None, b"", "GET", DISCOVERY + suffix)

    def test_valid_pushes(self):
        self.check("push", FLUSH)
        self.check(None, FLUSH, rules=[])
        self.check(None, FLUSH + VALID)
        self.check("push", VALID)
        self.check("push", FIRST + packet(BASE + b"refs/heads/main\n") + FLUSH + PACK)
        update = b"a" * 40 + CREATE[40:] + b"/nested\0report-status\n"
        self.check("push", packet(update) + FLUSH + PACK)
        sha256 = b"0" * 64 + b" " + b"a" * 64 + b" refs/heads/main\0object-format=sha256"
        self.check("push", packet(sha256) + FLUSH)

    def test_every_command_and_rule(self):
        for ref in (
            b"team",
            b"team/",
            b"team2/x",
            b"main/x",
            b"main2",
            b"team/../x",
            b"team/.hidden",
            b"team/a.lock",
            b"team/a//b",
            b"team/a.",
            b"team/a@{b",
            b"team/a\\b",
            b"team/a\r",
            b"team/a\nextra",
            b"team/\xff",
        ):
            bad = BASE + b"refs/heads/" + ref
            self.check(None, packet(bad + CAPS) + FLUSH)
            self.check(None, FIRST + packet(bad) + FLUSH)
        for bad in (
            BASE + b"refs/tags/v1",
            BASE + b"HEAD",
            CREATE,
            CREATE + CAPS,
            OID + b" " + b"0" * 40 + b" refs/heads/main",
        ):
            self.check(None, FIRST + packet(bad) + FLUSH)
        for rule in ("refs/tags/*", "refs/heads/team*", "refs/heads/../*", "*"):
            self.check(None, b"", "GET", DISCOVERY, rules=[rule])

    def test_malformed_packets(self):
        for data in (
            b"",
            FLUSH + b"x",
            b"0001",
            b"0004",
            b"ffff",
            b"0010short",
            FIRST,
            b"+" + FIRST[1:] + FLUSH,
            FIRST + b"0002",
            FIRST + b"00",
        ):
            self.check(None, data)
        for line in (
            CREATE[1:] + CAPS,
            b"g" + CREATE[1:] + CAPS,
            CREATE,
            CREATE + b"\0",
            CREATE + CAPS + b"\0x",
            CREATE + CAPS + b" atomic atomic",
            CREATE + CAPS + b" push-options",
            CREATE + b"\0object-format=sha256",
            CREATE + b"\0push-cert=nonce",
            b"push-cert\0report-status\n",
        ):
            self.check(None, packet(line) + FLUSH)
        many = b"".join(packet(CREATE + str(i).encode()) for i in range(128))
        self.check(None, FIRST + many + FLUSH)
