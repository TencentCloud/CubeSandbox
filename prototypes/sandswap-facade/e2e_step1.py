#!/usr/bin/env python3
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Step 1 end-to-end check: unchanged SDK -> CubeAPI -> CubeMaster -> Cubelet
-> Sandswap, with the facade serving commands and files.

This is the prototype deployment check, not a CI test: it expects the local
stack described in prototypes/sandswap-facade/README.md (CubeSandbox v0.8.0
with the patched cubelet/cubemaster, the sandswap-facade service, and a
Sandswap gateway whose human API is at $SANDSWAP_HUMAN_URL).

Environment (same variables the SDK reads):
  CUBE_API_URL          default http://127.0.0.1:3000
  CUBE_TEMPLATE_ID      required, the template registered by reference
  CUBE_PROXY_NODE_IP    required for data-plane calls
  CUBE_PROXY_PORT_HTTP  default 80
  SANDSWAP_HUMAN_URL    default http://127.0.0.1:13100

Usage:
  CUBE_TEMPLATE_ID=tpl-tinyvm-p0 CUBE_PROXY_NODE_IP=10.0.0.1 \
      python3 e2e_step1.py [--no-restart]
"""

from __future__ import annotations

import argparse
import json
import os
import socket
import statistics
import subprocess
import sys
import time

REPO = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
sys.path.insert(0, os.path.join(REPO, "sdk", "python"))

import requests  # noqa: E402

from cubesandbox import Sandbox  # noqa: E402
from cubesandbox._exceptions import ApiError  # noqa: E402

FAILED: list[str] = []


def check(name: str, cond: bool, detail: str = "") -> None:
    print(f"  [{'ok' if cond else 'FAIL'}] {name}" + (f" — {detail}" if detail else ""))
    if not cond:
        FAILED.append(name)


def human(path: str) -> dict:
    base = os.environ.get("SANDSWAP_HUMAN_URL", "http://127.0.0.1:13100")
    resp = requests.get(base + path, timeout=10)
    resp.raise_for_status()
    return resp.json()


def all_items(path: str) -> list[dict]:
    items: list[dict] = []
    cursor = ""
    for _ in range(50):
        suffix = "?limit=1000" + (f"&cursor={cursor}" if cursor else "")
        page = human(path + suffix)
        items.extend(page.get("items") or [])
        cursor = page.get("next_cursor") or ""
        if not cursor:
            break
    return items


def sandswap_objects(sandbox_id: str) -> tuple[bool, bool]:
    agents = any(a.get("name") == f"cubelet-{sandbox_id}" for a in all_items("/human/agent"))
    sandfses = any(s.get("name") == sandbox_id for s in all_items("/human/sandfs"))
    return agents, sandfses


def tinyvm_addresses() -> set[str]:
    try:
        out = subprocess.check_output(
            ["ip", "-j", "addr", "show", "cube-tinyvm0"], text=True, stderr=subprocess.DEVNULL
        )
    except (subprocess.CalledProcessError, FileNotFoundError):
        return set()
    addrs: set[str] = set()
    for link in json.loads(out):
        for info in link.get("addr_info", []):
            if info.get("family") == "inet":
                addrs.add(info.get("local"))
    return addrs


def wait_gone(predicate, timeout: float, interval: float = 0.5) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return True
        time.sleep(interval)
    return predicate()


def wait_facade_ready(timeout: float = 30) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            if requests.get("http://127.0.0.1:49983/health", timeout=1).status_code == 200:
                return True
        except requests.RequestException:
            pass
        time.sleep(0.2)
    return False


def list_ids() -> set[str]:
    """CubeAPI v1 items use camelCase sandboxID; accept both spellings."""
    ids = set()
    for item in Sandbox.list():
        ids.add(item.get("sandboxID") or item.get("sandbox_id"))
    return ids


def retry(fn, timeout: float = 30.0, interval: float = 0.5):
    """Retry while Cubelet is still finishing its restart.

    Cubelet's operation socket accepts before its main gRPC service is ready,
    so a control-plane call right after a restart can return
    ReqCubeAPIFailed for a moment.
    """
    deadline = time.monotonic() + timeout
    while True:
        try:
            return fn()
        except Exception:  # noqa: BLE001 - retried until the deadline
            if time.monotonic() >= deadline:
                raise
            time.sleep(interval)


def systemctl(*args: str) -> None:
    subprocess.run(["systemctl", *args], check=True, capture_output=True, text=True)


def wait_unix_socket(path: str, timeout: float = 60) -> bool:
    """True once something accepts connections on the Unix socket."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            sock.connect(path)
            return True
        except OSError:
            pass
        finally:
            sock.close()
        time.sleep(0.2)
    return False


def restart_control_plane() -> None:
    """Restart Cubelet and the facade: the sandbox must survive both.

    Restarting the facade also empties its binding cache, so the next command
    comes from Cubelet's operation socket against the recovered store.
    """
    print("  restarting cubelet and sandswap-facade ...")
    systemctl("restart", "cube-sandbox-cubelet.service")
    if not wait_unix_socket("/data/cubelet/cubelet-operation.sock"):
        raise RuntimeError("cubelet operation socket did not come back")
    systemctl("restart", "sandswap-facade.service")
    deadline = time.monotonic() + 60
    while time.monotonic() < deadline:
        active = subprocess.run(
            ["systemctl", "is-active", "cube-sandbox-cubelet.service", "sandswap-facade.service"],
            capture_output=True, text=True,
        ).stdout.split()
        if active == ["active", "active"]:
            return
        time.sleep(1)
    raise RuntimeError("cubelet/facade did not come back after restart")


def expect_api_error(fn, label: str) -> None:
    try:
        fn()
    except ApiError as err:
        check(f"{label} refused", err.status_code == 400,
              f"status={err.status_code} msg={str(err)[:120]}")
    except Exception as err:  # noqa: BLE001 - surface the unexpected shape
        check(f"{label} refused", False, f"{type(err).__name__}: {err}")
    else:
        check(f"{label} refused", False, "call unexpectedly succeeded")


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--no-restart", action="store_true",
                        help="skip the Cubelet/facade restart-survival step")
    parser.add_argument("--commands", type=int, default=10,
                        help="warm commands used for the latency sample")
    args = parser.parse_args()

    template_id = os.environ.get("CUBE_TEMPLATE_ID", "")
    if not template_id:
        print("CUBE_TEMPLATE_ID is required", file=sys.stderr)
        return 2
    if not os.environ.get("CUBE_PROXY_NODE_IP"):
        print("CUBE_PROXY_NODE_IP is required", file=sys.stderr)
        return 2

    print(f"template={template_id} api={os.environ.get('CUBE_API_URL', 'http://127.0.0.1:3000')}")

    # ---- create / info / list -------------------------------------------
    before_addrs = tinyvm_addresses()
    t0 = time.perf_counter()
    sb = Sandbox.create()
    create_s = time.perf_counter() - t0
    sid = sb.sandbox_id
    print(f"  sandbox={sid} create={create_s * 1000:.1f} ms")
    new_addrs = tinyvm_addresses() - before_addrs
    check("sandbox has one node-local address", len(new_addrs) == 1, str(sorted(new_addrs)))
    sandbox_ip = next(iter(new_addrs), "")

    info = sb.get_info()
    check("get_info reports running", info.get("state") == "running", str(info.get("state")))

    listed = list_ids()
    check("sandbox is listed", sid in listed, str(sorted(listed)))

    # ---- commands -------------------------------------------------------
    res = sb.commands.run("echo $GREETING from $PWD", envs={"GREETING": "hello"}, cwd="/workspace")
    check("envs and cwd are applied", res.exit_code == 0 and res.stdout.strip() == "hello from /workspace",
          repr(res.stdout))

    res = sb.commands.run("exit 7")
    check("exit code is propagated", res.exit_code == 7, f"exit={res.exit_code}")

    res = sb.commands.run("printf 'a\\nb\\n'")
    check("stdout is captured", res.stdout == "a\nb\n", repr(res.stdout))

    # ---- files ----------------------------------------------------------
    sb.files.make_dir("/workspace/e2e")
    sb.files.write("/workspace/e2e/note.txt", "persisted!")
    check("file read returns the write", sb.files.read("/workspace/e2e/note.txt") == "persisted!")
    entries = {e.get("name") for e in sb.files.list("/workspace/e2e")}
    check("file is listed", "note.txt" in entries, str(entries))
    stat = sb.files.stat("/workspace/e2e/note.txt")
    check("file stat has size", int(stat.get("size", 0)) == len("persisted!"), str(stat))
    check("file exists", sb.files.exists("/workspace/e2e/note.txt") is True)

    # ---- timeout (metadata only, supported) -----------------------------
    # Generous: the restart step below must not let the sandbox expire.
    sb.set_timeout(1800)
    check("set_timeout succeeds", True)

    # ---- capability refusals --------------------------------------------
    expect_api_error(lambda: sb.pause(wait=False), "pause")
    expect_api_error(lambda: sb.create_snapshot(name="e2e-tinyvm-snap"), "snapshot")
    check("sandbox still runs after refusals",
          sb.commands.run("true").exit_code == 0)

    # ---- restart survival ----------------------------------------------
    if not args.no_restart:
        restart_control_plane()
        check("facade answers /health after restart", wait_facade_ready())
        res = retry(lambda: sb.commands.run("cat /workspace/e2e/note.txt"))
        check("sandbox survives cubelet+facade restart",
              res.exit_code == 0 and res.stdout.strip() == "persisted!", repr(res.stdout))
        check("binding lookup works after restart",
              retry(lambda: sb.get_info().get("state")) == "running")

    # ---- repeated command latency ---------------------------------------
    # Two untimed commands warm the pool/VM page cache after the restart
    # above; the sample then measures steady state, not the cold tail.
    for _ in range(2):
        if sb.commands.run("true").exit_code != 0:
            check("warm-up command succeeded", False)
            break
    samples = []
    for _ in range(args.commands):
        t0 = time.perf_counter()
        res = sb.commands.run("true")
        samples.append((time.perf_counter() - t0) * 1000)
        if res.exit_code != 0:
            check("warm command succeeded", False, repr(res))
            break
    else:
        samples.sort()
        print("  warm commands: n=%d p50=%.1f ms p90=%.1f ms min=%.1f ms"
              % (len(samples), statistics.median(samples), samples[int(len(samples) * 0.9) - 1], samples[0]))

    # ---- delete and cleanup --------------------------------------------
    sb.kill()
    check("sandbox is gone from the API", wait_gone(lambda: sid not in list_ids(), 30))
    if sandbox_ip:
        check("address leaves the node",
              wait_gone(lambda: sandbox_ip not in tinyvm_addresses(), 30), sandbox_ip)
    check("Sandswap agent and SandFS are removed",
          wait_gone(lambda: sandswap_objects(sid) == (False, False), 30),
          str(sandswap_objects(sid)))

    print()
    if FAILED:
        print(f"FAILED ({len(FAILED)}): " + ", ".join(FAILED))
        return 1
    print("PASS")
    return 0


if __name__ == "__main__":
    sys.exit(main())
