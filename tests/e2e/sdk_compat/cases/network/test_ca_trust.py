# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

"""End-to-end verification of baked CubeEgress CA trust and runtime CA env vars.

Covers:
  1. Strictly verified HTTPS requests (no ``-k`` / ``--insecure`` / unverified SSL
     context) through CubeEgress TLS MITM using ``curl``, Python ``urllib`` with
     ``ssl.create_default_context()``, and ``requests`` (when installed in guest).
  2. Baked runtime CA environment defaults (``SSL_CERT_FILE``, ``CURL_CA_BUNDLE``,
     ``REQUESTS_CA_BUNDLE``, ``NODE_EXTRA_CA_CERTS``, ``CARGO_HTTP_CAINFO``) and
     create-time ``env_vars`` override precedence (#2090).
"""

from __future__ import annotations

import json
import os
import re
import shlex

import pytest
from adapters import create_adapter_with_capacity_retry
from framework.assertions import assert_command_ok
from framework.capabilities import NETWORK_L7_EGRESS
from framework.cleanup import safe_kill
from framework.config import SdkE2EConfig
from framework.l7_egress import L7_ATTEMPTS, L7_HTTP_TIMEOUT, l7_command_timeout

HTTPBUN_HOST = os.environ.get("SDK_E2E_L7_ECHO_HOST", "httpbun.com")
MITM_CA_CN = os.environ.get("SDK_E2E_L7_MITM_CA_CN", "CubeSandbox Egress MITM CA")
RUNTIME_CA_ENV_VARS = (
    "SSL_CERT_FILE",
    "CURL_CA_BUNDLE",
    "REQUESTS_CA_BUNDLE",
    "NODE_EXTRA_CA_CERTS",
    "CARGO_HTTP_CAINFO",
)
OVERRIDE_CA_PATH = "/tmp/custom-ca-override.pem"

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.sdk_compat,
    pytest.mark.network,
    pytest.mark.p1,
    pytest.mark.requires_internet,
    pytest.mark.requires_capability(NETWORK_L7_EGRESS),
]


def _is_cube_egress_ca_text(text: str) -> bool:
    return MITM_CA_CN in text or bool(
        re.search(r"Cube\s*Sandbox\s+Egress", text, re.IGNORECASE)
    )


def _tls_issuer_command(
    host: str, timeout: int = L7_HTTP_TIMEOUT, attempts: int = L7_ATTEMPTS
) -> str:
    return (
        "python3 - <<'PY'\n"
        "import shutil, socket, ssl, subprocess, tempfile, time\n"
        f"host = {host!r}\n"
        f"timeout = {timeout!r}\n"
        f"attempts = {attempts!r}\n"
        "ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)\n"
        "ctx.check_hostname = False\n"
        "ctx.verify_mode = ssl.CERT_NONE\n"
        "der = None\n"
        "last = None\n"
        "for attempt in range(attempts):\n"
        "    try:\n"
        "        with socket.create_connection((host, 443), timeout=timeout) as sock:\n"
        "            with ctx.wrap_socket(sock, server_hostname=host) as ssock:\n"
        "                der = ssock.getpeercert(binary_form=True)\n"
        "        break\n"
        "    except Exception as exc:\n"
        "        last = exc\n"
        "        if attempt + 1 < attempts:\n"
        "            time.sleep(min(2 ** attempt, 5))\n"
        "if not der:\n"
        "    print(f'ISSUER:ERROR:connect_failed:{type(last).__name__}:{last}')\n"
        "    raise SystemExit(0)\n"
        "if shutil.which('openssl') is not None:\n"
        "    with tempfile.NamedTemporaryFile() as tmp:\n"
        "        tmp.write(der)\n"
        "        tmp.flush()\n"
        "        out = subprocess.check_output(\n"
        "            ['openssl', 'x509', '-inform', 'DER', '-in', tmp.name, '-noout', '-issuer'],\n"
        "            text=True,\n"
        "        )\n"
        "    print('ISSUER:' + out.strip())\n"
        "else:\n"
        "    vctx = ssl.create_default_context()\n"
        "    try:\n"
        "        with socket.create_connection((host, 443), timeout=timeout) as sock:\n"
        "            with vctx.wrap_socket(sock, server_hostname=host) as ssock:\n"
        "                cert = ssock.getpeercert()\n"
        "        parts = []\n"
        "        for rdn in cert.get('issuer', ()):\n"
        "            for k, v in rdn:\n"
        "                parts.append(f'{k}={v}')\n"
        "        print('ISSUER:' + ', '.join(parts))\n"
        "    except Exception as exc:\n"
        "        print(f'ISSUER:ERROR:verify_failed:{type(exc).__name__}:{exc}')\n"
        "PY"
    )


def _verified_urllib_command(url: str, *, timeout: int = 15) -> str:
    """Strictly verified HTTPS GET via stdlib urllib + ssl.create_default_context()."""
    return (
        "python3 - <<'PY'\n"
        "import json, ssl, time, urllib.error, urllib.request\n"
        f"url = {url!r}\n"
        f"timeout = {timeout!r}\n"
        "ctx = ssl.create_default_context()\n"
        "out = {'status': None, 'body': ''}\n"
        "for attempt in range(3):\n"
        "    try:\n"
        "        with urllib.request.urlopen(url, context=ctx, timeout=timeout) as resp:\n"
        "            out['status'] = resp.status\n"
        "            out['body'] = resp.read().decode('utf-8', errors='replace')\n"
        "        break\n"
        "    except urllib.error.HTTPError as exc:\n"
        "        if exc.code in (502, 504) and attempt < 2:\n"
        "            exc.close()\n"
        "            time.sleep(min(2 ** attempt, 4))\n"
        "            continue\n"
        "        out['status'] = exc.code\n"
        "        out['body'] = exc.read().decode('utf-8', errors='replace')\n"
        "        break\n"
        "    except Exception as exc:\n"
        "        out['error'] = f'{type(exc).__name__}:{exc}'\n"
        "        break\n"
        "print('RESULT:' + json.dumps(out))\n"
        "PY"
    )


def _verified_requests_command(url: str, *, timeout: int = 15) -> str:
    """Strictly verified HTTPS GET via requests (skips cleanly if uninstalled)."""
    return (
        "python3 - <<'PY'\n"
        "import json, time\n"
        f"url = {url!r}\n"
        f"timeout = {timeout!r}\n"
        "try:\n"
        "    import requests\n"
        "except ImportError:\n"
        "    print('RESULT:' + json.dumps({'installed': False}))\n"
        "    raise SystemExit(0)\n"
        "out = {'installed': True, 'status': None, 'body': ''}\n"
        "for attempt in range(3):\n"
        "    try:\n"
        "        resp = requests.get(url, timeout=timeout)\n"
        "        if resp.status_code in (502, 504) and attempt < 2:\n"
        "            time.sleep(min(2 ** attempt, 4))\n"
        "            continue\n"
        "        out['status'] = resp.status_code\n"
        "        out['body'] = resp.text\n"
        "        break\n"
        "    except Exception as exc:\n"
        "        out['error'] = f'{type(exc).__name__}:{exc}'\n"
        "        break\n"
        "print('RESULT:' + json.dumps(out))\n"
        "PY"
    )


def _inspect_runtime_ca_envs_command() -> str:
    """Inspect baked runtime CA env vars and validate referenced PEM files."""
    return (
        "python3 - <<'PY'\n"
        "import json, os, re, shutil, subprocess, tempfile\n"
        f"names = {list(RUNTIME_CA_ENV_VARS)!r}\n"
        f"want_cn = {MITM_CA_CN!r}\n"
        "envs = {name: os.environ.get(name, '') for name in names}\n"
        "files = {}\n"
        "has_openssl = shutil.which('openssl') is not None\n"
        "for path in sorted({v for v in envs.values() if v}):\n"
        "    info = {'exists': os.path.isfile(path), 'size': 0, 'has_pem': False, 'has_cube_ca': None}\n"
        "    if info['exists']:\n"
        "        with open(path, 'r', encoding='utf-8', errors='replace') as fh:\n"
        "            data = fh.read()\n"
        "        info['size'] = len(data)\n"
        "        info['has_pem'] = '-----BEGIN CERTIFICATE-----' in data\n"
        "        if has_openssl and info['has_pem']:\n"
        "            found = False\n"
        "            try:\n"
        "                p1 = subprocess.run(\n"
        "                    ['openssl', 'crl2pkcs7', '-nocrl', '-certfile', path],\n"
        "                    capture_output=True,\n"
        "                    check=True,\n"
        "                )\n"
        "                p2 = subprocess.run(\n"
        "                    ['openssl', 'pkcs7', '-print_certs', '-noout'],\n"
        "                    input=p1.stdout,\n"
        "                    capture_output=True,\n"
        "                    check=True,\n"
        "                )\n"
        "                subjects = p2.stdout.decode('utf-8', errors='replace')\n"
        "                found = (want_cn in subjects) or bool(\n"
        "                    re.search(r'Cube\\s*Sandbox\\s+Egress', subjects, re.IGNORECASE)\n"
        "                )\n"
        "            except Exception:\n"
        "                blocks = re.findall(\n"
        "                    r'-----BEGIN CERTIFICATE-----.*?-----END CERTIFICATE-----',\n"
        "                    data,\n"
        "                    flags=re.DOTALL,\n"
        "                )\n"
        "                for block in reversed(blocks):\n"
        "                    with tempfile.NamedTemporaryFile('w', suffix='.pem') as tmp:\n"
        "                        tmp.write(block + '\\n')\n"
        "                        tmp.flush()\n"
        "                        proc = subprocess.run(\n"
        "                            ['openssl', 'x509', '-in', tmp.name, '-noout', '-subject'],\n"
        "                            capture_output=True,\n"
        "                            text=True,\n"
        "                            check=False,\n"
        "                        )\n"
        "                        if proc.returncode == 0 and (\n"
        "                            want_cn in proc.stdout\n"
        "                            or re.search(r'Cube\\s*Sandbox\\s+Egress', proc.stdout, re.IGNORECASE)\n"
        "                        ):\n"
        "                            found = True\n"
        "                            break\n"
        "            info['has_cube_ca'] = found\n"
        "    files[path] = info\n"
        "print('RESULT:' + json.dumps({'envs': envs, 'files': files}))\n"
        "PY"
    )


def _extract_result_json(result) -> dict:
    assert_command_ok(result)
    for line in result.stdout.splitlines():
        if line.startswith("RESULT:"):
            return json.loads(line[len("RESULT:") :])
    raise AssertionError(
        f"missing RESULT: line; stdout={result.stdout!r} stderr={result.stderr!r}"
    )


@pytest.mark.sandbox_create_options(
    allow_internet_access=False,
    network={
        "rules": [
            {
                "name": "allow_httpbun_ca_trust",
                "match": {
                    "scheme": "https",
                    "sni": HTTPBUN_HOST,
                    "host": HTTPBUN_HOST,
                    "path": "/headers",
                    "method": ["GET"],
                },
                "action": {"allow": True},
            }
        ],
    },
)
def test_baked_ca_verified_https_with_curl_and_python(sdk_sandbox, sdk_e2e_config):
    """Verified curl, Python urllib, and requests trust the baked CubeEgress MITM CA."""
    cmd_timeout = l7_command_timeout(sdk_e2e_config.command_timeout)
    url = f"https://{HTTPBUN_HOST}/headers"

    # 1. Confirm TLS is genuinely MITM'd by CubeEgress CA (not plain passthrough).
    issuer_res = sdk_sandbox.run_command(
        _tls_issuer_command(HTTPBUN_HOST, timeout=L7_HTTP_TIMEOUT),
        timeout=cmd_timeout,
    )
    assert_command_ok(issuer_res)
    issuer_line = issuer_res.stdout.strip()
    assert issuer_line.startswith("ISSUER:"), (
        f"expected ISSUER: line; stdout={issuer_res.stdout!r} stderr={issuer_res.stderr!r}"
    )
    issuer = issuer_line[len("ISSUER:") :]
    assert not issuer.startswith("ERROR:"), (
        f"failed to inspect peer certificate issuer: {issuer!r}"
    )
    assert _is_cube_egress_ca_text(issuer), (
        f"expected TLS MITM issuer matching {MITM_CA_CN!r}; got {issuer!r}"
    )

    # 2a. Strictly verified curl (NO -k / --insecure).
    curl_res = sdk_sandbox.run_command(
        f"curl -fsS --max-time 15 -w '\\nHTTP_STATUS:%{{http_code}}' {shlex.quote(url)}",
        timeout=cmd_timeout,
    )
    assert_command_ok(curl_res)
    curl_lines = curl_res.stdout.splitlines()
    assert curl_lines and curl_lines[-1].startswith("HTTP_STATUS:"), (
        f"unexpected curl output; stdout={curl_res.stdout!r} stderr={curl_res.stderr!r}"
    )
    curl_status = int(curl_lines[-1].split(":", 1)[1])
    assert curl_status == 200, (
        f"verified curl expected HTTP 200; got {curl_status} stdout={curl_res.stdout[:200]!r}"
    )
    curl_body = "\n".join(curl_lines[:-1])
    curl_json = json.loads(curl_body)
    assert isinstance(curl_json, dict), (
        f"verified curl did not return JSON object: {curl_json!r}"
    )

    # 2b. Strictly verified Python urllib with ssl.create_default_context().
    urllib_res = sdk_sandbox.run_command(
        _verified_urllib_command(url, timeout=15),
        timeout=cmd_timeout,
    )
    urllib_out = _extract_result_json(urllib_res)
    assert "error" not in urllib_out, (
        f"verified Python urllib failed (CA trust broken?): {urllib_out!r}"
    )
    assert urllib_out["status"] == 200, (
        f"verified Python urllib expected HTTP 200; got {urllib_out!r}"
    )
    urllib_json = json.loads(urllib_out["body"])
    assert isinstance(urllib_json, dict), (
        f"verified Python urllib did not return JSON object: {urllib_json!r}"
    )

    # 2c. Strictly verified Python requests (when installed in the guest).
    requests_res = sdk_sandbox.run_command(
        _verified_requests_command(url, timeout=15),
        timeout=cmd_timeout,
    )
    requests_out = _extract_result_json(requests_res)
    if requests_out.get("installed"):
        assert "error" not in requests_out, (
            f"verified Python requests failed (REQUESTS_CA_BUNDLE broken?): {requests_out!r}"
        )
        assert requests_out["status"] == 200, (
            f"verified Python requests expected HTTP 200; got {requests_out!r}"
        )
        requests_json = json.loads(requests_out["body"])
        assert isinstance(requests_json, dict), (
            f"verified Python requests did not return JSON object: {requests_json!r}"
        )


def test_runtime_ca_env_vars_and_create_envs_override(
    sdk_sandbox,
    sdk_backend: str,
    sdk_e2e_config: SdkE2EConfig,
):
    """Baked runtime CA env vars point to PEM containing CubeEgress CA and can be overridden."""
    inspect_res = sdk_sandbox.run_command(
        _inspect_runtime_ca_envs_command(),
        timeout=sdk_e2e_config.command_timeout,
    )
    data = _extract_result_json(inspect_res)
    envs: dict[str, str] = data["envs"]
    files: dict[str, dict] = data["files"]

    if not any(envs.values()):
        pytest.skip(
            "template has no baked runtime CA env defaults "
            f"({', '.join(RUNTIME_CA_ENV_VARS)}); rebuild template with v0.9.0+/v1.0 (#2090)"
        )

    missing = [name for name in RUNTIME_CA_ENV_VARS if not envs.get(name)]
    assert not missing, (
        f"expected all runtime CA env vars to be set when baked; missing={missing!r} envs={envs!r}"
    )

    for name, path in envs.items():
        file_info = files.get(path) or {}
        assert file_info.get("exists"), (
            f"{name}={path!r} does not exist inside the sandbox; files={files!r}"
        )
        assert file_info.get("has_pem"), (
            f"{name}={path!r} does not contain PEM certificate blocks; info={file_info!r}"
        )
        if file_info.get("has_cube_ca") is not None:
            assert file_info["has_cube_ca"] is True, (
                f"{name}={path!r} does not contain CubeEgress CA cert ({MITM_CA_CN!r}); "
                f"info={file_info!r}"
            )

    # Verify explicit create-time env_vars override the template default.
    override_adapter = None
    try:
        override_adapter = create_adapter_with_capacity_retry(
            sdk_backend,
            sdk_e2e_config,
            metadata={
                "test_suite": "sdk_compat",
                "test_backend": sdk_backend,
                "test_case": "ca_trust_env_override",
            },
            create_options={
                "env_vars": {
                    "SSL_CERT_FILE": OVERRIDE_CA_PATH,
                }
            },
        )
        override_res = override_adapter.run_command(
            'printf "%s" "$SSL_CERT_FILE"',
            timeout=sdk_e2e_config.command_timeout,
        )
        assert_command_ok(override_res)
        assert override_res.stdout == OVERRIDE_CA_PATH, (
            f"create-time env_vars should override template default SSL_CERT_FILE; "
            f"want {OVERRIDE_CA_PATH!r}, got {override_res.stdout!r}"
        )
    finally:
        if override_adapter is not None:
            safe_kill(override_adapter, sdk_e2e_config)
