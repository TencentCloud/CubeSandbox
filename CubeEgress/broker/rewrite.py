"""Substitute authorized egress secrets without reprocessing replacement text."""

import json
import re
from base64 import b64decode, b64encode
from collections.abc import Callable, Iterable, Iterator
from itertools import chain
from urllib.parse import quote_plus

Resolve = Callable[[str], str | None]
_TOKEN = re.compile(r"cube_ph_[0-9a-f]{64}")
_CONTROL = re.compile(r"[\x00-\x1f\x7f-\x9f]")
_BASIC = re.compile(r" *basic +", re.ASCII | re.IGNORECASE)
_BLOCKED = frozenset(
    [
        "host",
        "authority",
        "connection",
        "keep-alive",
        "te",
        "trailer",
        "transfer-encoding",
        "upgrade",
        "content-length",
        "content-encoding",
        "content-type",
        "content-range",
        "expect",
        "http2-settings",
        "via",
        "max-forwards",
        "forwarded",
        "x-forwarded",
        "x-real-ip",
        "x-host",
        "x-http-host-override",
        "x-http-method-override",
        "x-method-override",
        "origin",
        "referer",
        "destination",
        "location",
        "content-location",
        "alt-used",
        "alt-svc",
        "true-client-ip",
        "cf-connecting-ip",
    ]
)
_BLOCKED_PREFIXES = (
    ":",
    "proxy-",
    "forwarded-",
    "x-forwarded-",
    "x-original-",
    "x-rewrite-",
    "x-envoy-",
)


def _field(name: str) -> str:
    return name.strip().lower().replace("_", "-")


def _checked(text: str) -> str:
    if _CONTROL.search(text):
        raise ValueError("Control character in HTTP header or credentials")
    return text


def headers(pairs: list[tuple[str, str]], resolve: Resolve) -> list[tuple[str, str]]:
    """Preserve field order, duplicates and destination-specific restrictions."""
    blocked = set(_BLOCKED)
    for name, value in pairs:
        _checked(name)
        _checked(value)
        if _field(name) in ("connection", "proxy-connection"):
            blocked.update(_field(item) for item in value.split(","))

    def replace(match: re.Match[str]) -> str:
        secret = resolve(match[0])
        return match[0] if secret is None else _checked(secret)

    def rewrite(name: str, value: str) -> str:
        if name in blocked or name.startswith(_BLOCKED_PREFIXES):
            return value
        scheme = _BASIC.match(value) if name == "authorization" else None
        if not scheme:
            return _TOKEN.sub(replace, value)

        start = scheme.end()
        encoded = value[start:].rstrip(" ")
        try:
            raw = b64decode(encoded, validate=True)
        except ValueError:
            return value
        credentials = _checked(raw.decode("utf-8", "surrogateescape"))
        updated = _TOKEN.sub(replace, credentials)
        if updated == credentials:
            return value
        result = b64encode(updated.encode("utf-8", "surrogateescape")).decode("ascii")
        return value[:start] + result + value[start + len(encoded) :]

    return [(name, rewrite(_field(name), value)) for name, value in pairs]


_BODY_TOKEN = b"(" + _TOKEN.pattern.encode("ascii") + b")"
_JSON = re.compile(rb'"|\\u[0-9a-fA-F]{4}|\\.|' + _BODY_TOKEN, re.DOTALL)
_FORM = re.compile(rb"[=&]|%[0-9a-fA-F]{2}|" + _BODY_TOKEN)
_OVERLAP = len("cube_ph_") + 64 - 1


def body(chunks: Iterable[bytes], content_type: str, resolve: Resolve) -> Iterator[bytes]:
    """Rewrite literal tokens in JSON strings and URL-encoded form values."""
    media = content_type.partition(";")[0].strip().lower()
    is_json = media == "application/json" or ("/" in media and media.endswith("+json"))
    if not is_json and media != "application/x-www-form-urlencoded":
        yield from chunks
        return

    scan = _JSON if is_json else _FORM
    active = False
    pending = b""
    for chunk in chain(chunks, (None,)):
        data = pending + (chunk or b"")
        # Keep enough input for a split token. Consume crossing matches atomically.
        stop = len(data) if chunk is None else max(0, len(data) - _OVERLAP)
        start = 0
        for match in scan.finditer(data):
            if match.start() >= stop:
                break
            stop = max(stop, match.end())
            item = match[0]
            if item == b'"':
                active = not active
            elif item in (b"=", b"&"):
                active = item == b"="
            elif active and match[1] is not None:
                secret = resolve(item.decode("ascii"))
                if secret is None:
                    continue
                if start < match.start():
                    yield data[start : match.start()]
                if secret:
                    escaped = json.dumps(secret)[1:-1] if is_json else quote_plus(secret)
                    yield escaped.encode("ascii")
                start = match.end()
        if start < stop:
            yield data[start:stop]
        pending = data[stop:]
