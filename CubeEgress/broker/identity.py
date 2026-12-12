"""Host-side credentials. The caller persists each returned record."""

import json
import ssl
import time
from base64 import urlsafe_b64encode
from contextlib import closing
from copy import deepcopy
from http.client import HTTPSConnection
from urllib.parse import urlencode, urlsplit

_MAX_RESPONSE = 64 * 1024


def _text(value):
    if not isinstance(value, str) or not value.strip() or not value.isprintable():
        raise ValueError("invalid credential field")
    return value


def _ttl(seconds):
    if type(seconds) is not int or seconds <= 0:
        raise ValueError("invalid token lifetime")
    return min(seconds, 300)


def _renew(oauth):
    url = urlsplit(_text(oauth["token_url"]))
    if (
        url.scheme != "https"
        or not url.hostname
        or url.username is not None
        or url.fragment
        or "\\" in url.netloc
        or url.port == 0
    ):
        raise ValueError("invalid token endpoint")
    fields = {k: _text(oauth[k]) for k in ("client_id", "client_secret", "refresh_token")}
    body = urlencode(dict(fields, grant_type="refresh_token"))
    path = (url.path or "/") + ("?" + url.query if url.query else "")
    headers = {"Content-Type": "application/x-www-form-urlencoded"}
    with closing(
        HTTPSConnection(url.hostname, url.port, timeout=5, context=ssl.create_default_context())
    ) as conn:
        conn.request("POST", path, body, headers)
        with conn.getresponse() as response:
            if response.status != 200:
                raise ValueError("token endpoint rejected request")
            raw = response.read(_MAX_RESPONSE + 1)
    if len(raw) > _MAX_RESPONSE:
        raise ValueError("oversized token response")
    reply = json.loads(raw)
    seconds = reply["expires_in"]
    if "error" in reply or type(seconds) is not int or seconds <= 0:
        raise ValueError("invalid token response")
    oauth["refresh_token"] = _text(reply.get("refresh_token", fields["refresh_token"]))
    return _text(reply["access_token"]), seconds


def refresh(record: dict, *, now: int, subject: str, issue=None) -> dict:
    """Renew OAuth within 60 seconds. WAG requires audience and accepts ttl in seconds."""
    try:
        out = deepcopy(record)
        kind, end = out["kind"], out.get("expires_at")
        if type(now) is not int or ("expires_at" in out and type(end) is not int):
            raise ValueError
        due = end is not None and end <= now + 60
        if kind == "wag":
            ttl = _ttl(out.get("ttl", 300))
            out["value"] = issue(_text(subject), _text(out["audience"]), ttl)
            out["expires_at"] = now + ttl
        elif kind not in ("environment_variable", "mcp_oauth"):
            raise ValueError
        elif "oauth" in out and (not out.get("value") or due):
            out["value"], seconds = _renew(out["oauth"])
            out["expires_at"] = now + seconds
        elif end is not None and end <= now:
            raise ValueError
        _text(out["value"])
        return out
    except Exception:  # noqa: BLE001, S110 - never log a provider error containing credentials
        pass  # Discard exception context that could contain credentials.
    raise ValueError("token unavailable")


def _b64(data):
    return urlsafe_b64encode(data).rstrip(b"=")


def jwt_issuer(private_key, issuer, key_id):
    from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
    from cryptography.hazmat.primitives.serialization import load_pem_private_key

    if isinstance(private_key, str):
        private_key = private_key.encode()
    if isinstance(private_key, bytes):
        private_key = (
            Ed25519PrivateKey.from_private_bytes(private_key)
            if len(private_key) == 32
            else load_pem_private_key(private_key, password=None)
        )
    if not isinstance(private_key, Ed25519PrivateKey):
        raise TypeError("expected Ed25519 private key")
    header = _b64(json.dumps({"alg": "EdDSA", "kid": _text(key_id), "typ": "JWT"}).encode())

    def issue(subject, audience, ttl):
        now = int(time.time())
        claims = {
            "iss": _text(issuer),
            "sub": _text(subject),
            "aud": _text(audience),
            "iat": now,
            "exp": now + _ttl(ttl),
        }
        data = header + b"." + _b64(json.dumps(claims).encode())
        return (data + b"." + _b64(private_key.sign(data))).decode("ascii")

    return issue
