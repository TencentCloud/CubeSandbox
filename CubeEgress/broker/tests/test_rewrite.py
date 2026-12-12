"""Synthetic fixtures for destination-bound egress substitution."""

import json
import unittest
from base64 import b64encode

from broker.rewrite import body, headers

A = "cube_ph_" + "0123456789abcdef" * 4
B = "cube_ph_" + "b" * 64
UNKNOWN = "cube_ph_" + "0" * 64
FORM = "application/x-www-form-urlencoded"
JSON = "application/json"


def basic(raw: bytes) -> str:
    return "bAsIc  " + b64encode(raw).decode("ascii") + " "


class RewriteTests(unittest.TestCase):
    def assert_streamed(self, media, data, expected, resolve):
        for split in range(len(data) + 1):
            with self.subTest(media=media, split=split):
                chunks = [data[:split], b"", data[split:]]
                self.assertEqual(b"".join(body(chunks, media, resolve)), expected)
        chunks = (data[i : i + 1] for i in range(len(data)))
        self.assertEqual(b"".join(body(chunks, media, resolve)), expected)

    def test_headers_are_literal_ordered_and_single_pass(self):
        pairs = [
            ("X-Key", "pre" + A + A + "face"),
            ("X-Key", B + "/" + UNKNOWN),
            ("Authorization", "Bearer " + A),
            (A, "unchanged"),
        ]
        values = {A: B, B: ""}
        self.assertEqual(
            headers(pairs, values.get),
            [
                ("X-Key", "pre" + B + B + "face"),
                ("X-Key", "/" + UNKNOWN),
                ("Authorization", "Bearer " + B),
                (A, "unchanged"),
            ],
        )
        self.assertEqual(pairs[0][1], "pre" + A + A + "face")

    def test_exact_lowercase_pattern(self):
        invalid = " ".join((A[:-1], "cube_ph_" + "A" * 64, "cube_ph_" + "g" * 64, A.upper()))
        pairs = [("X-Key", invalid)]
        self.assertEqual(headers(pairs, self.fail), pairs)
        raw = json.dumps(invalid).encode()
        self.assert_streamed(JSON, raw, raw, self.fail)

    def test_routing_framing_and_hop_fields_are_never_resolved(self):
        names = [
            "HoSt",
            ":authority",
            ":path",
            "Content-Length",
            "Content-Type",
            "Transfer-Encoding",
            "Content-Encoding",
            "Upgrade",
            "TE",
            "Trailer",
            "Keep-Alive",
            "Proxy-Authorization",
            "Proxy-Authenticate",
            "Forwarded",
            "X-Forwarded-Host",
            "X-Forwarded-For",
            "X_Forwarded_Proto",
            "X-Original-URL",
            "X-Real-IP",
            "Via",
            "X-First",
            "X-Second",
            "X-Third",
        ]
        pairs = [(name, A) for name in names]
        pairs += [
            ("Connection", "x-FIRST, X-Second"),
            ("connection", "keep-alive"),
            ("Proxy-Connection", "x-third"),
        ]
        self.assertEqual(headers(pairs, self.fail), pairs)

    def test_basic_credentials_preserve_unrelated_octets(self):
        raw = b"\xff" + A.encode() + b":prefix-" + A.encode() + b"/" + UNKNOWN.encode()
        secret = "synthetic-\u2603"
        pairs = [("aUtHoRiZaTiOn", basic(raw))]
        expected = basic(raw.replace(A.encode(), secret.encode()))
        self.assertEqual(headers(pairs, {A: secret}.get), [("aUtHoRiZaTiOn", expected)])
        self.assertEqual(headers(pairs, {}.get), pairs)
        malformed = [("Authorization", "Basic " + A)]
        self.assertEqual(headers(malformed, self.fail), malformed)

    def test_header_controls_are_rejected(self):
        for control in ("\x00", "\t", "\r", "\n", "\x1f", "\x7f", "\x85"):
            with self.subTest(control=repr(control)):
                for pair in [
                    ("X" + control, "value"),
                    ("Host", "a" + control),
                    ("Authorization", basic(("user:" + control).encode())),
                ]:
                    with self.assertRaises(ValueError):
                        headers([pair], {}.get)
                for pair in [("X-Key", A), ("Authorization", basic(("user:" + A).encode()))]:
                    with self.assertRaises(ValueError):
                        headers([pair], {A: "value" + control}.get)

    def test_blocked_destination_keeps_all_placeholders(self):
        grants = {("allowed.invalid", A): "synthetic-secret"}

        def resolve(token):
            self.assertEqual(token, A)
            return grants.get(("blocked.invalid", token))

        pairs = [
            ("Host", "blocked.invalid"),
            ("X-Key", A),
            ("Authorization", basic(("user:" + A).encode())),
        ]
        self.assertEqual(headers(pairs, resolve), pairs)
        for media, raw in [(JSON, json.dumps([A, A]).encode()), (FORM, ("key=" + A).encode())]:
            self.assert_streamed(media, raw, raw, resolve)

    def test_json_strings_escapes_and_original_formatting(self):
        secret = 'x"},"extra":0,' + "\\\n\x00\u2603" + B
        value = 'quoted "text"' + "\\" + A + "/" + A
        template = '{ "%s" : [%s, "%s", 1.20e+03, "\\u0061"] }\n'
        raw = (template % (A, json.dumps(value), UNKNOWN)).encode()
        expected = raw.replace(A.encode(), json.dumps(secret)[1:-1].encode())
        values = {A: secret, B: "must-never-expand"}
        self.assert_streamed("Application/Vnd.demo+JSON; charset=UTF-8", raw, expected, values.get)
        self.assertEqual(
            json.loads(expected), {secret: [value.replace(A, secret), UNKNOWN, 1200, "a"]}
        )

    def test_json_outside_strings_and_encoded_fragments_are_untouched(self):
        token = A.encode()
        raw = b"[" + token + b', "\\u006' + token + b'", "\\u0063' + token[1:] + b'"]'
        self.assert_streamed(JSON, raw, raw, self.fail)
        form = b"x=%2" + token + b"&y=%63" + token[1:]
        self.assert_streamed(FORM, form, form, self.fail)

    def test_json_top_level_string_and_empty_secret(self):
        raw = json.dumps("before" + A + "after").encode()
        self.assert_streamed(JSON, raw, b'"beforeafter"', {A: ""}.get)

    def test_form_only_changes_values_and_escapes_delimiters(self):
        secret = "a b+c/%=&?#\n\u2603" + B
        encoded = "a+b%2Bc%2F%25%3D%26%3F%23%0A%E2%98%83" + B
        raw = (
            A + "=pre%2f+" + A + "=" + A + "&flag&again=" + UNKNOWN + "&" + A + "&&z=" + B + "%20"
        ).encode()
        expected = (
            A
            + "=pre%2f+"
            + encoded
            + "="
            + encoded
            + "&flag&again="
            + UNKNOWN
            + "&"
            + A
            + "&&z=%20"
        ).encode()
        self.assert_streamed(FORM + "; charset=utf-8", raw, expected, {A: secret, B: ""}.get)

    def test_large_keys_and_incremental_output(self):
        key = b"k" * 131072
        secret = "synthetic-line\n" * 10000
        consumed = []

        def chunks():
            yield b'{"' + key
            consumed.append(True)
            yield b'":"' + A.encode() + b'"}'

        stream = body(chunks(), JSON, {A: secret}.get)
        first = next(stream)
        self.assertFalse(consumed)
        self.assertTrue(first.startswith(b'{"kk'))
        expected = b'{"' + key + b'":' + json.dumps(secret).encode() + b"}"
        self.assertEqual(first + b"".join(stream), expected)

    def test_other_media_and_empty_streams(self):
        chunks = [b"\x00\xff", b"", b'"' + A.encode(), b'"&key=' + A.encode()]
        for media in (
            "",
            "text/plain",
            "application/jsonp",
            "application/octet-stream",
            "multipart/form-data; boundary=synthetic",
        ):
            self.assertEqual(list(body(iter(chunks), media, self.fail)), chunks)
        for media in (JSON, FORM):
            self.assertEqual(list(body([], media, self.fail)), [])
            self.assertEqual(list(body([b"", b""], media, self.fail)), [])


if __name__ == "__main__":
    unittest.main()
