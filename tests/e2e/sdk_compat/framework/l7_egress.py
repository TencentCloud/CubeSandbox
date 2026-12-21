# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""Shared L7 egress command helpers."""

from __future__ import annotations

import os
import re

from framework.assertions import assert_command_ok

L7_HTTP_TIMEOUT = int(os.environ.get("SDK_E2E_L7_HTTP_TIMEOUT", "15"))
L7_ATTEMPTS = 3
L7_BLOCKING_PHASES_PER_ATTEMPT = 4
L7_COMMAND_MARGIN = 5
ALLOWED_DOMAIN = os.environ.get("SDK_E2E_DNS_ALLOW_DOMAIN", "example.com")
DOMAIN_PORT = int(os.environ.get("SDK_E2E_DNS_ALLOW_TCP_PORT", "443"))
DOMAIN_SCHEME = os.environ.get("SDK_E2E_DNS_ALLOW_SCHEME", "http" if DOMAIN_PORT == 80 else "https")
if DOMAIN_SCHEME not in ("http", "https") or not 1 <= DOMAIN_PORT <= 65535:
    raise ValueError(
        "SDK_E2E_DNS_ALLOW_SCHEME must be http or https and SDK_E2E_DNS_ALLOW_TCP_PORT must be 1..65535"
    )
# An unavailable upstream can also close the connection during the handshake.
BLOCKED_DOMAIN = os.environ.get("SDK_E2E_DNS_ALLOW_BLOCKED_DOMAIN", "example.org")
# Default CN from one-click and the Kubernetes chart.
MITM_CA_CN = os.environ.get("SDK_E2E_L7_MITM_CA_CN", "CubeSandbox Egress MITM CA")


def domain_grant(host: str) -> str:
    """Keep bare-domain coverage unless the probe needs a custom binding."""
    if (DOMAIN_SCHEME, DOMAIN_PORT) in (("http", 80), ("https", 443)):
        return host
    return f"{host}:{DOMAIN_PORT}:{DOMAIN_SCHEME}"


def domain_url(host: str) -> str:
    return f"{DOMAIN_SCHEME}://{host}:{DOMAIN_PORT}/"


def resolve_ipv4_script(host: str, port: int) -> str:
    """Guest Python prelude: populate addrs or stop before the policy probe."""
    return f"""import socket, time
for attempt in range({L7_ATTEMPTS}):
    try:
        infos = socket.getaddrinfo({host!r}, {port}, socket.AF_INET, socket.SOCK_STREAM)
        break
    except Exception as exc:
        if attempt + 1 == {L7_ATTEMPTS}:
            print(f'RESOLVE:ERROR:{{type(exc).__name__}}:{{exc}}')
            raise SystemExit(0)
        time.sleep(min(2 ** attempt, 5))
addrs = list(dict.fromkeys(info[4][0] for info in infos if info[0] == socket.AF_INET))
print('RESOLVED:' + ','.join(addrs))
if not addrs:
    print('PROBE:ERROR:no_ipv4')
    raise SystemExit(0)
"""


def is_mitm_ca_issuer(issuer: str, expected_cn: str = MITM_CA_CN) -> bool:
    """Return True when *issuer* identifies CubeEgress's MITM CA."""
    return expected_cn in issuer or bool(
        re.search(r"Cube\s*Sandbox\s+Egress", issuer, re.IGNORECASE)
    )


def l7_command_timeout(
    configured_timeout: int,
    *,
    request_timeout: int = L7_HTTP_TIMEOUT,
    attempts: int = L7_ATTEMPTS,
) -> int:
    backoff_budget = sum(min(2**attempt, 5) for attempt in range(attempts - 1))
    request_budget = request_timeout * L7_BLOCKING_PHASES_PER_ATTEMPT * attempts
    margin = max(L7_COMMAND_MARGIN, request_timeout)
    retry_budget = request_budget + backoff_budget + margin
    return max(configured_timeout, retry_budget)


def http_json_command(
    url: str,
    *,
    method: str = "GET",
    headers: dict[str, str] | None = None,
    timeout: int = L7_HTTP_TIMEOUT,
    attempts: int = L7_ATTEMPTS,
    backoff_enabled: bool = True,
) -> str:
    """Fetch a URL, retrying transport failures and non-policy 502/504 responses."""
    return (
        "python3 - <<'PY'\n"
        "import ssl, time, urllib.error, urllib.request\n"
        f"url = {url!r}\n"
        f"method = {method!r}\n"
        f"headers = {dict(headers or {})!r}\n"
        f"timeout = {timeout!r}\n"
        f"attempts = {attempts!r}\n"
        f"backoff_enabled = {backoff_enabled!r}\n"
        "ctx = ssl._create_unverified_context()\n"
        "last = None\n"
        "for attempt in range(attempts):\n"
        "    try:\n"
        "        req = urllib.request.Request(url, method=method, headers=headers)\n"
        "        with urllib.request.urlopen(req, context=ctx, timeout=timeout) as resp:\n"
        "            body = resp.read().decode('utf-8', errors='replace')\n"
        "            print(f'STATUS:{resp.status}')\n"
        "            print(body)\n"
        "        break\n"
        "    except urllib.error.HTTPError as exc:\n"
        "        if exc.code in (502, 504) and attempt + 1 < attempts:\n"
        "            exc.close()\n"
        "        else:\n"
        "            try:\n"
        "                body = exc.read().decode('utf-8', errors='replace')\n"
        "            except Exception as body_exc:\n"
        "                body = f'<failed to read response body: {body_exc}>'\n"
        "            print(f'STATUS:{exc.code}')\n"
        "            print(body)\n"
        "            break\n"
        "    except Exception as exc:\n"
        "        last = exc\n"
        "    if attempt + 1 < attempts and backoff_enabled:\n"
        "        time.sleep(min(2 ** attempt, 5))\n"
        "else:\n"
        "    print(f'ERROR:{type(last).__name__}:{last}')\n"
        "PY"
    )


def assert_http_reachable(sandbox, config, url: str, *, headers: dict[str, str] | None = None) -> None:
    """A domain grant must reach the origin, not a policy denial or gateway error."""
    timeout = max(config.network_probe_timeout, L7_HTTP_TIMEOUT)
    result = sandbox.run_command(
        http_json_command(url, headers=headers, timeout=timeout),
        timeout=l7_command_timeout(config.command_timeout, request_timeout=timeout),
    )
    assert_command_ok(result)
    line = result.stdout.partition("\n")[0]
    detail = f"stdout={result.stdout[:300]!r} stderr={result.stderr[:200]!r}"
    assert line.startswith("STATUS:"), f"{url} should succeed; {detail}"
    status = int(line.split(":", 1)[1])
    assert status != 403 and status < 500, f"{url} returned unexpected status {status}; {detail}"


def raw_https_request_command(
    connect_host: str,
    port: int = 443,
    *,
    sni: str | None = None,
    host_header: str,
    raw_target: str = "/",
    method: str = "GET",
    timeout: int = L7_HTTP_TIMEOUT,
) -> str:
    """Send a raw HTTP/1.1 request over TLS without URL normalization or Host/SNI coupling.

    Useful for security regression probes (Host != SNI, trailing-dot SNI/Host,
    ambiguous raw request-targets like ``/a/../b`` or ``/a;b``) where high-level
    HTTP clients would rewrite the request before it hits CubeEgress.
    """
    return (
        "python3 - <<'PY'\n"
        "import socket, ssl\n"
        f"connect_host = {connect_host!r}\n"
        f"port = {port!r}\n"
        f"sni = {sni!r}\n"
        f"host_header = {host_header!r}\n"
        f"raw_target = {raw_target!r}\n"
        f"method = {method!r}\n"
        f"timeout = {timeout!r}\n"
        "ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)\n"
        "ctx.check_hostname = False\n"
        "ctx.verify_mode = ssl.CERT_NONE\n"
        "try:\n"
        "    with socket.create_connection((connect_host, port), timeout=timeout) as sock:\n"
        "        sock.settimeout(timeout)\n"
        "        with ctx.wrap_socket(sock, server_hostname=sni, do_handshake_on_connect=False) as ssock:\n"
        "            try:\n"
        "                ssock.do_handshake()\n"
        "            except (ssl.SSLError, ConnectionResetError) as exc:\n"
        "                reason = getattr(exc, 'reason', None) or type(exc).__name__\n"
        "                print('TLS_HANDSHAKE_ERROR:' + reason)\n"
        "                raise SystemExit(0)\n"
        "            req = (\n"
        "                f'{method} {raw_target} HTTP/1.1\\r\\n'\n"
        "                f'Host: {host_header}\\r\\n'\n"
        "                'Connection: close\\r\\n\\r\\n'\n"
        "            ).encode('ascii')\n"
        "            ssock.sendall(req)\n"
        "            chunks = []\n"
        "            while True:\n"
        "                data = ssock.recv(4096)\n"
        "                if not data:\n"
        "                    break\n"
        "                chunks.append(data)\n"
        "            raw = b''.join(chunks).decode('utf-8', errors='replace')\n"
        "            first_line = raw.splitlines()[0] if raw else ''\n"
        "            parts = first_line.split()\n"
        "            if len(parts) >= 2 and parts[1].isdigit():\n"
        "                print(f'STATUS:{parts[1]}')\n"
        "                print(raw)\n"
        "            else:\n"
        "                print(f'ERROR:BadResponse:{first_line!r}')\n"
        "except Exception as exc:\n"
        "    print(f'ERROR:{type(exc).__name__}:{exc}')\n"
        "PY"
    )


def tls_issuer_command(
    host: str,
    *,
    port: int = 443,
    sni: str | None = None,
    timeout: int = L7_HTTP_TIMEOUT,
    attempts: int = L7_ATTEMPTS,
) -> str:
    """Connect over TLS with *sni* (defaults to *host*) and print the peer leaf cert issuer."""
    server_name = host if sni is None else sni
    return (
        "python3 - <<'PY'\n"
        "import shutil, socket, ssl, subprocess, tempfile, time\n"
        f"host = {host!r}\n"
        f"port = {port!r}\n"
        f"server_name = {server_name!r}\n"
        f"timeout = {timeout!r}\n"
        f"attempts = {attempts!r}\n"
        "if shutil.which('openssl') is None:\n"
        "    print('ISSUER:ERROR:openssl_not_found')\n"
        "    raise SystemExit(0)\n"
        "ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)\n"
        "ctx.check_hostname = False\n"
        "ctx.verify_mode = ssl.CERT_NONE\n"
        "der = None\n"
        "last = None\n"
        "for attempt in range(attempts):\n"
        "    try:\n"
        "        with socket.create_connection((host, port), timeout=timeout) as sock:\n"
        "            with ctx.wrap_socket(sock, server_hostname=server_name) as ssock:\n"
        "                der = ssock.getpeercert(binary_form=True)\n"
        "        break\n"
        "    except Exception as exc:\n"
        "        last = exc\n"
        "        if attempt + 1 < attempts:\n"
        "            time.sleep(min(2 ** attempt, 5))\n"
        "if not der:\n"
        "    print(f'ISSUER:ERROR:connect_failed:{type(last).__name__}:{last}')\n"
        "    raise SystemExit(0)\n"
        "try:\n"
        "    with tempfile.NamedTemporaryFile() as tmp:\n"
        "        tmp.write(der)\n"
        "        tmp.flush()\n"
        "        out = subprocess.check_output(\n"
        "            ['openssl', 'x509', '-inform', 'DER', '-in', tmp.name, '-noout', '-issuer'],\n"
        "            text=True,\n"
        "        )\n"
        "except Exception as exc:\n"
        "    print(f'ISSUER:ERROR:openssl_failed:{type(exc).__name__}:{exc}')\n"
        "    raise SystemExit(0)\n"
        "print('ISSUER:' + out.strip())\n"
        "PY"
    )


def read_tls_issuer(sandbox, config, host: str, *, port: int = 443, sni: str | None = None) -> str:
    """Fail on probe errors before deciding whether a connection was intercepted."""
    result = sandbox.run_command(
        tls_issuer_command(host, port=port, sni=sni),
        timeout=l7_command_timeout(config.command_timeout),
    )
    assert_command_ok(result)
    line = result.stdout.strip()
    assert line.startswith("ISSUER:") and not line.startswith("ISSUER:ERROR:"), (
        f"expected ISSUER: from {host}:{port} (SNI={sni or host}, openssl missing or failed?); "
        f"stdout={result.stdout!r} stderr={result.stderr!r}"
    )
    return line[len("ISSUER:") :]


def assert_http_blocked(result, label: str) -> None:
    """Assert an HTTP/HTTPS request was blocked by policy (TLS handshake rejection or HTTP 403)."""
    assert_command_ok(result)
    text = result.stdout.strip()
    first_line = text.splitlines()[0] if text else ""
    # Only accept known outcomes in the handshake phase. DNS/IDNA errors,
    # timeouts and later disconnects do not demonstrate a policy denial.
    blocked = first_line in {
        "STATUS:403",
        "TLS_HANDSHAKE_ERROR:SSLEOFError",
        "TLS_HANDSHAKE_ERROR:UNEXPECTED_EOF_WHILE_READING",
        "TLS_HANDSHAKE_ERROR:ConnectionResetError",
        "TLS_HANDSHAKE_ERROR:TLSV1_ALERT_INTERNAL_ERROR",
        "TLS_HANDSHAKE_ERROR:TLSV1_ALERT_ACCESS_DENIED",
        "TLS_HANDSHAKE_ERROR:TLSV1_UNRECOGNIZED_NAME",
    }
    assert blocked, (
        f"{label} should be blocked by egress policy (TLS reject or HTTP 403); "
        f"stdout={result.stdout[:300]!r} stderr={result.stderr[:200]!r}"
    )


def assert_domain_blocked(
    sandbox, config, host: str, port: int, *, scheme: str = "https", path: str = "/"
) -> None:
    """Check a steered port. A connection failure before TLS is not an L7 verdict."""
    if scheme == "http":
        command = http_json_command(f"http://{host}:{port}{path}", attempts=1)
    else:
        authority = host if port == 443 else f"{host}:{port}"
        command = raw_https_request_command(host, port, sni=host, host_header=authority, raw_target=path)
    result = sandbox.run_command(
        command, timeout=l7_command_timeout(config.command_timeout, attempts=1)
    )
    assert_http_blocked(result, f"{host}:{port}{path}")
