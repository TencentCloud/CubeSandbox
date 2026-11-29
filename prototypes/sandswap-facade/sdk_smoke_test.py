#!/usr/bin/env python3
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Phase 0 smoke test: drive a Sandswap-backed sandbox with the UNCHANGED
CubeSandbox Python SDK through the envd-compatible facade.

The SDK is not modified and CubeProxy is not involved: the SDK's
``proxy_node_ip``/``proxy_port`` transport routes every data-plane request to
the facade while keeping the ``Host: 49983-<sandboxID>.<domain>`` header, which
is exactly what CubeProxy does today for an envd sandbox. The sandbox object is
built client-side (the control-plane half, CubeAPI/CubeMaster, is out of Phase 0
scope); the SandFS and the agent behind it are created through the Sandswap
human API.

Usage (facade running, bindings file writable by this script):

    python3 sdk_smoke_test.py --gateway http://127.0.0.1:3000 \
        --human http://127.0.0.1:3100 --facade 127.0.0.1:49984 \
        --bindings /tmp/sandswap-facade/bindings.json --template p0:v1

Every step prints its wall time so the run doubles as a latency sample.
"""

from __future__ import annotations

import argparse
import json
import statistics
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path

from cubesandbox import Config, PtySize, Sandbox
from cubesandbox._exceptions import CubeSandboxError

ENVD_PORT = 49983


def http_json(method: str, url: str, body: dict | None = None, headers: dict | None = None):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method)
    req.add_header("Content-Type", "application/json")
    for k, v in (headers or {}).items():
        req.add_header(k, v)
    try:
        with urllib.request.urlopen(req, timeout=60) as resp:
            raw = resp.read()
            return resp.status, (json.loads(raw) if raw else {})
    except urllib.error.HTTPError as e:
        raw = e.read()
        raise SystemExit(f"{method} {url} -> HTTP {e.code}: {raw.decode(errors='replace')}") from None


class Step:
    def __init__(self) -> None:
        self.rows: list[tuple[str, str, float]] = []

    def run(self, name: str, fn, expect=None, expect_error=None):
        """Run one step. ``expect`` checks the return value; ``expect_error``
        is (ExceptionType, substring) for steps that MUST fail (unsupported
        features), so a silently-successful unsupported call is a failure."""
        t0 = time.perf_counter()
        result = None
        exc: Exception | None = None
        try:
            result = fn()
        except Exception as e:  # noqa: BLE001 - the point is to report it
            exc = e
        dt = (time.perf_counter() - t0) * 1000
        ok, err = True, ""
        if expect_error is not None:
            exp_type, needle = expect_error
            if exc is None:
                ok, err = False, f"expected {exp_type.__name__} containing {needle!r}, got success: {result!r}"
            elif not isinstance(exc, exp_type) or needle not in str(exc):
                ok, err = False, f"expected {exp_type.__name__} containing {needle!r}, got {type(exc).__name__}: {exc}"
        elif exc is not None:
            ok, err = False, f"{type(exc).__name__}: {exc}"
        elif expect is not None and not expect(result):
            ok, err = False, f"unexpected result: {result!r}"
        status = "ok" if ok else "FAIL"
        self.rows.append((name, status, dt))
        detail = "" if ok else f"  <- {err}"
        print(f"[{status:>4}] {name:<48} {dt:8.2f} ms{detail}")
        return result

    def summary(self) -> int:
        print()
        print("| Step | result | ms |")
        print("|---|---|---:|")
        for name, status, dt in self.rows:
            print(f"| {name} | {status} | {dt:.2f} |")
        failed = [r for r in self.rows if r[1] != "ok"]
        return 1 if failed else 0


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--gateway", default="http://127.0.0.1:3000")
    ap.add_argument("--human", default="http://127.0.0.1:3100")
    ap.add_argument("--facade", default="127.0.0.1:49984")
    ap.add_argument("--bindings", default="/tmp/sandswap-facade/bindings.json")
    ap.add_argument("--template", default="p0:v1")
    ap.add_argument("--domain", default="p0.local")
    ap.add_argument("--warm-n", type=int, default=20, help="back-to-back commands for the warm series")
    ap.add_argument("--keep", action="store_true", help="keep the agent + SandFS on exit")
    args = ap.parse_args()

    host, _, port = args.facade.partition(":")
    steps = Step()

    # --- Sandswap identity + SandFS (what Cubelet would do at create time) ---
    _, agent = http_json("POST", f"{args.human}/human/agent", {"name": "sdk-smoke"})
    api_key, agent_id = agent["api_key"], agent["agent_id"]
    t0 = time.perf_counter()
    _, sf = http_json(
        "POST",
        f"{args.human}/human/sandfs",
        {"agent_id": agent_id, "name": "sdk-smoke", "template": args.template, "mode": "overlay"},
    )
    create_ms = (time.perf_counter() - t0) * 1000
    sandfs_id = sf["sandfs_id"]
    print(f"agent {agent_id}, sandfs {sandfs_id} ({sf.get('pull_status')}) created in {create_ms:.2f} ms")

    sandbox_id = "sdksmoke" + sf["sandfs_id"].removeprefix("sandfs-")
    token = "phase0-access-token"
    Path(args.bindings).write_text(json.dumps({sandbox_id: {"sandfs_id": sandfs_id, "api_key": api_key, "envd_access_token": token}}) + "\n")
    time.sleep(0.2)  # let the facade reload the bindings file

    cfg = Config(
        api_key=None,
        proxy_node_ip=host,
        proxy_port=int(port),
        sandbox_domain=args.domain,
        request_timeout=60.0,
    )
    # Built client-side exactly like a create response would be parsed.
    sbx = Sandbox(
        {"sandboxID": sandbox_id, "templateID": args.template, "domain": args.domain, "envdAccessToken": token},
        cfg,
    )

    warm: list[float] = []
    try:
        r = steps.run("commands.run: echo", lambda: sbx.commands.run("echo hello from sandswap"),
                      lambda r: r.stdout.strip() == "hello from sandswap" and r.exit_code == 0)
        steps.run("commands.run: stderr + exit code", lambda: sbx.commands.run("echo out; echo err >&2; exit 3"),
                  lambda r: r.stdout == "out\n" and r.stderr == "err\n" and r.exit_code == 3)
        steps.run("commands.run: envs", lambda: sbx.commands.run("echo $GREETING-$N", envs={"GREETING": "hi there", "N": "7"}),
                  lambda r: r.stdout.strip() == "hi there-7")
        steps.run("commands.run: cwd", lambda: sbx.commands.run("pwd", cwd="/home/agent"),
                  lambda r: r.stdout.strip() == "/home/agent")
        steps.run("commands.run: python-free template is fine (uname)", lambda: sbx.commands.run("uname -r"),
                  lambda r: r.exit_code == 0 and len(r.stdout.strip()) > 0)
        steps.run("commands.run: timeout -> RuntimeError", lambda: sbx.commands.run("sleep 20", timeout=1),
                  expect_error=(RuntimeError, "timed out"))
        steps.run("commands.run: 200 KiB stdout", lambda: sbx.commands.run("head -c 204800 /dev/zero | base64 | wc -c"),
                  lambda r: r.exit_code == 0 and int(r.stdout.strip()) > 270000)
        steps.run("commands.run: unicode + quotes", lambda: sbx.commands.run("printf '%s\\n' \"it's \\\"ok\\\" ✓\""),
                  lambda r: r.stdout == "it's \"ok\" ✓\n")

        steps.run("files.write /workspace", lambda: sbx.files.write("/workspace/sdk/hello.txt", "héllo phase0\n"))
        steps.run("files.read", lambda: sbx.files.read("/workspace/sdk/hello.txt"), lambda s: s == "héllo phase0\n")
        steps.run("files.read(format=bytes)", lambda: sbx.files.read("/workspace/sdk/hello.txt", format="bytes"),
                  lambda b: bytes(b) == "héllo phase0\n".encode())
        steps.run("files.stat", lambda: sbx.files.stat("/workspace/sdk/hello.txt"),
                  lambda e: e.get("type") == "FILE_TYPE_FILE" and e.get("path") == "/workspace/sdk/hello.txt")
        steps.run("files.exists (missing -> False)", lambda: sbx.files.exists("/workspace/sdk/nope.txt"), lambda v: v is False)
        steps.run("files.make_dir", lambda: sbx.files.make_dir("/workspace/sdk/dir"),
                  lambda e: e.get("type") == "FILE_TYPE_DIRECTORY")
        steps.run("files.write into new dir", lambda: sbx.files.write("/workspace/sdk/dir/a.txt", "A"))
        steps.run("files.list", lambda: sbx.files.list("/workspace/sdk"),
                  lambda entries: {e["name"] for e in entries} == {"hello.txt", "dir"})
        steps.run("files.rename", lambda: sbx.files.rename("/workspace/sdk/dir/a.txt", "/workspace/sdk/dir/b.txt"),
                  lambda e: e.get("path") == "/workspace/sdk/dir/b.txt")
        steps.run("files.remove", lambda: sbx.files.remove("/workspace/sdk/dir"))
        # R2: a file past the warden's 16 MiB single-read cap must come back
        # whole (the first facade returned the first chunk silently).
        big_mb = 20
        steps.run(f"commands.run: create {big_mb} MiB file", lambda: sbx.commands.run(
            f"head -c {big_mb * 1024 * 1024} /dev/urandom > /workspace/big.bin && stat -c %s /workspace/big.bin"),
            lambda r: r.stdout.strip() == str(big_mb * 1024 * 1024))
        steps.run(f"files.read {big_mb} MiB file whole (format=bytes)", lambda: sbx.files.read("/workspace/big.bin", format="bytes"),
                  lambda b: len(b) == big_mb * 1024 * 1024)
        steps.run("files.read outside /workspace -> IOError", lambda: sbx.files.read("/etc/os-release"),
                  expect_error=(IOError, "only /workspace paths"))
        steps.run("pty.create -> Unimplemented (HTTP 501)", lambda: sbx.pty.create(PtySize(cols=80, rows=24)),
                  expect_error=(CubeSandboxError, "HTTP 501"))

        # warm series: back-to-back calls, inside the sticky lease window
        def warm_series():
            for _ in range(args.warm_n):
                t0 = time.perf_counter()
                sbx.commands.run("true")
                warm.append((time.perf_counter() - t0) * 1000)
        steps.run(f"warm series x{args.warm_n} (back-to-back)", warm_series)

        rc = steps.summary()
        if warm:
            warm.sort()
            print()
            print(f"warm series via SDK: p50 {statistics.median(warm):.2f} ms, min {warm[0]:.2f} ms, "
                  f"p95 {warm[int(len(warm)*0.95)-1]:.2f} ms, max {warm[-1]:.2f} ms (n={len(warm)})")
        return rc
    finally:
        if args.keep:
            print(f"kept agent {agent_id}, sandfs {sandfs_id}, binding {sandbox_id}")
        else:
            try:
                http_json("DELETE", f"{args.human}/human/sandfs/{sandfs_id}")
                http_json("DELETE", f"{args.human}/human/agent/{agent_id}")
            except SystemExit as e:
                print(f"cleanup: {e}")
            try:
                Path(args.bindings).unlink(missing_ok=True)
            except OSError:
                pass


if __name__ == "__main__":
    sys.exit(main())
