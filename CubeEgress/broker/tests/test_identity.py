"""Offline token lifecycle tests."""

import json
import ssl
import unittest
from base64 import urlsafe_b64decode
from io import BytesIO
from unittest.mock import Mock, patch
from urllib.parse import parse_qs

from broker.identity import jwt_issuer, refresh


class IdentityTests(unittest.TestCase):
    def setUp(self):
        self.oauth = {
            "token_url": "https://id.test/token",
            "client_id": "demo",
            "client_secret": "fake+secret",
            "refresh_token": "fake-old",
        }
        self.record = {"kind": "mcp_oauth", "value": "", "oauth": self.oauth}
        self.https = self.enterContext(patch("broker.identity.HTTPSConnection"))
        self.conn = self.https.return_value
        self.reply = self.conn.getresponse.return_value.__enter__.return_value
        self.reply.status = 200

    def test_rotation(self):
        for kind, value in [("mcp_oauth", ""), ("environment_variable", "old")]:
            record = dict(self.record, kind=kind, value=value, expires_at=105 if value else 999)
            payload = {"access_token": "new", "expires_in": 90, "refresh_token": "next"}
            self.reply.read.side_effect = BytesIO(json.dumps(payload).encode()).read
            out = refresh(record, now=100, subject="job")
            self.assertEqual((out["value"], out["expires_at"]), ("new", 190))
            self.assertEqual(out["oauth"]["refresh_token"], "next")
            self.assertEqual((record["value"], self.oauth["refresh_token"]), (value, "fake-old"))
        method, path, body, _ = self.conn.request.call_args.args
        self.assertEqual((method, path), ("POST", "/token"))
        fields = {
            "grant_type": "refresh_token",
            "client_id": "demo",
            "client_secret": "fake+secret",
            "refresh_token": "fake-old",
        }
        self.assertEqual(parse_qs(body), {k: [v] for k, v in fields.items()})
        options = self.https.call_args.kwargs
        self.assertTrue(options["context"].check_hostname)
        self.assertEqual(options["context"].verify_mode, ssl.CERT_REQUIRED)
        self.assertGreater(options["timeout"], 0)

    def test_rejected_responses(self):
        valid = b'{"access_token":"fake","expires_in":90}'
        for status, body in [
            (302, valid),
            (200, valid.replace(b"90", b"0")),
            (200, valid + b" " * 65536),
            (200, b"fake-secret"),
        ]:
            self.reply.status = status
            self.reply.read.side_effect = BytesIO(body).read
            with self.assertRaisesRegex(ValueError, "^token unavailable$"):
                refresh(self.record, now=100, subject="job")
        self.assertEqual(self.conn.request.call_count, 4)

    def test_expiry_and_plain_http(self):
        record = {"kind": "environment_variable", "value": "fake", "expires_at": 100}
        self.assertEqual(refresh(record, now=99, subject="job"), record)
        self.oauth["token_url"] = "http://id.test/token"
        for item in (record, self.record):
            with self.assertRaises(ValueError):
                refresh(item, now=100, subject="job")
        self.https.assert_not_called()

    def test_wag(self):
        issue = Mock(return_value="fake.jwt.token")
        record = {"kind": "wag", "audience": "svc", "ttl": 900}
        out = refresh(record, now=10, subject="job", issue=issue)
        issue.assert_called_once_with("job", "svc", 300)
        self.assertEqual((out["value"], out["expires_at"]), ("fake.jwt.token", 310))

    def test_signature(self):
        try:
            from cryptography.hazmat.primitives.asymmetric.ed25519 import (
                Ed25519PrivateKey,
            )
        except ImportError:
            self.skipTest("cryptography unavailable")
        key = Ed25519PrivateKey.generate()
        with patch("broker.identity.time.time", return_value=100):
            token = jwt_issuer(key, "broker", "k1")("job", "svc", 999)
        msg, sig = token.rsplit(".", 1)
        key.public_key().verify(urlsafe_b64decode(sig + "=="), msg.encode())
        self.assertEqual(
            json.loads(urlsafe_b64decode(msg.split(".")[1] + "==")),
            {"iss": "broker", "sub": "job", "aud": "svc", "iat": 100, "exp": 400},
        )
